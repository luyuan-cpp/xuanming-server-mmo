package inbox

import (
	"testing"

	inboxpb "proto/player_inbox"
)

// TestDecideFenceTable 钉住设计 §7.8 的围栏表(NO_STREAM 由调用方在没有流行时直接给出)。
func TestDecideFenceTable(t *testing.T) {
	const (
		required = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_EPOCH_REQUIRED
		first    = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_FIRST
		match    = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_MATCH
		advance  = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_ADVANCE
		stale    = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_STALE
	)
	cases := []struct {
		name           string
		req, fence     uint64
		want           inboxpb.PlayerInboxFenceVerdict
		allows, writes bool
	}{
		{"req 为 0:拒绝(fail-closed)", 0, 0, required, false, false},
		{"req 为 0 且已有围栏:仍是 EPOCH_REQUIRED", 0, 3, required, false, false},
		{"首次:fence 为 0", 4, 0, first, true, true},
		{"相等:MATCH", 7, 7, match, true, false},
		{"推进", 8, 7, advance, true, true},
		{"旧 owner:req < fence", 6, 7, stale, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DecideFence(tc.req, tc.fence)
			if got != tc.want {
				t.Fatalf("DecideFence(req=%d, fence=%d) = %v, want %v", tc.req, tc.fence, got, tc.want)
			}
			if FenceAllows(got) != tc.allows {
				t.Errorf("FenceAllows(%v) = %v, want %v", got, !tc.allows, tc.allows)
			}
			if FenceWrites(got) != tc.writes {
				t.Errorf("FenceWrites(%v) = %v, want %v", got, !tc.writes, tc.writes)
			}
		})
	}
}

// TestClassifyStale 钉住 STALE 的两种分类:R > req 是僵尸;R ≤ req 是计数器倒退(critical)。
func TestClassifyStale(t *testing.T) {
	cases := []struct {
		req, r uint64
		want   StaleKind
	}{
		{5, 9, StaleZombie},         // 旧 owner 迟到,新 owner 已铸出更大的 epoch
		{5, 5, StaleFenceRegressed}, // 设计原文:R == req
		{5, 3, StaleFenceRegressed}, // R 比请求方还小:同样只可能是倒退
	}
	for _, tc := range cases {
		if got := ClassifyStale(tc.req, tc.r); got != tc.want {
			t.Errorf("ClassifyStale(req=%d, R=%d) = %v, want %v", tc.req, tc.r, got, tc.want)
		}
	}
	if StaleUnclassified.String() != "unclassified" || StaleZombie.String() != "zombie" ||
		StaleFenceRegressed.String() != "fence_regressed" {
		t.Error("StaleKind 的标签被改了:日志 / runbook 按这些字面量检索")
	}
}

// TestAdvanceThenOldEpochIsStale:ADVANCE 之后旧 epoch 的请求一律 STALE(设计 §7.8、§11.4 验收「ADVANCE 之后旧 Ack 被拒」)。
func TestAdvanceThenOldEpochIsStale(t *testing.T) {
	fence := uint64(3)
	v := DecideFence(4, fence)
	if v != inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_ADVANCE {
		t.Fatalf("want ADVANCE, got %v", v)
	}
	fence = 4 // 调用方在锁内写回
	if got := DecideFence(3, fence); got != inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_STALE {
		t.Fatalf("旧 epoch 应判 STALE,got %v", got)
	}
}
