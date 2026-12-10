//go:build integration

package inbox

import (
	"bytes"
	"testing"

	inboxpb "proto/player_inbox"
)

// 终态载荷置空(docs/design/player-data-capacity-and-slimming-audit.md「收件箱终态载荷」):只清窗口内的终态行,
// PENDING 与窗口外的行不动;唯一收据、摘要、终态、updated_ms 都不变;再跑一次改 0 行(幂等)。
// 最早终态行按 updated_ms 取,与 PENDING 无关。
func TestIntegrationClearTerminalPayloadsKeepsReceiptsAndPending(t *testing.T) {
	e := openIntegration(t)
	const player = uint64(8401)
	inWindow := e.mustEnqueue(t, player, 1)
	outWindow := e.mustEnqueue(t, player, 2)
	pending := e.mustEnqueue(t, player, 3)
	for _, item := range []EnqueueResult{inWindow, outWindow} {
		if _, err := e.store.Void(itCtx(t), VoidParams{PlayerID: player, Domain: gmDomain, Seq: item.Seq,
			Reason: inboxpb.PlayerInboxVoidReason_PLAYER_INBOX_VOID_CANCELLED, Operator: "fixture"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// 把三行的 updated_ms 摆到已知位置:窗口 [1000, 2000) 里一条终态、一条 PENDING,窗口外一条终态。
	setUpdated := func(seq, ms uint64) {
		t.Helper()
		if _, err := e.db.ExecContext(itCtx(t), "UPDATE "+itemTable+" SET `updated_ms` = ? WHERE "+itemPK,
			ms, RowShard(player), player, uint32(gmDomain), seq); err != nil {
			t.Fatal(err)
		}
	}
	setUpdated(inWindow.Seq, 1500)
	setUpdated(pending.Seq, 1600)
	setUpdated(outWindow.Seq, 2500)
	before := map[uint64]*inboxpb.PlayerInboxItemRow{}
	for _, seq := range []uint64{inWindow.Seq, outWindow.Seq, pending.Seq} {
		before[seq] = e.item(t, player, seq)
		if len(before[seq].GetPayload()) == 0 {
			t.Fatalf("夹具条目 seq=%d 的载荷不该是空的", seq)
		}
	}

	shard := RowShard(player)
	oldest, found, err := e.store.OldestTerminalUpdatedMs(itCtx(t), shard)
	if err != nil || !found || oldest != 1500 {
		t.Fatalf("最早终态行应为 1500(PENDING 的 1600 不算): oldest=%d found=%v err=%v", oldest, found, err)
	}
	n, err := e.store.ClearTerminalPayloads(itCtx(t), shard, 1000, 2000, payloadClearBatch)
	if err != nil || n != 1 {
		t.Fatalf("窗口内只有一条终态行该被置空: n=%d err=%v", n, err)
	}
	cleared := e.item(t, player, inWindow.Seq)
	was := before[inWindow.Seq]
	if len(cleared.GetPayload()) != 0 || cleared.GetState() != was.GetState() || cleared.GetUpdatedMs() != was.GetUpdatedMs() ||
		cleared.GetRequestId() != was.GetRequestId() || cleared.GetProducerKind() != was.GetProducerKind() ||
		!bytes.Equal(cleared.GetContentSha256(), was.GetContentSha256()) {
		t.Fatalf("只该清空载荷,收据、摘要、终态与 updated_ms 都不变: %+v -> %+v", was, cleared)
	}
	for _, seq := range []uint64{outWindow.Seq, pending.Seq} {
		if got := e.item(t, player, seq); !bytes.Equal(got.GetPayload(), before[seq].GetPayload()) {
			t.Fatalf("窗口外的终态行与 PENDING 行不该动: seq=%d", seq)
		}
	}
	if n, err = e.store.ClearTerminalPayloads(itCtx(t), shard, 1000, 2000, payloadClearBatch); err != nil || n != 0 {
		t.Fatalf("再跑一次应改 0 行: n=%d err=%v", n, err)
	}
	// 重投同一请求仍按摘要判重(载荷已置空也认得出是同一条)。
	res, err := e.enqueue(t, player, 1, was.GetIssuedAtMs(), gainPayload(t, 1))
	if err != nil || res.Created || res.Seq != inWindow.Seq || res.Code != 0 {
		t.Fatalf("载荷置空后重投同一请求应回 DUPLICATE 原 seq: res=%+v err=%v", res, err)
	}
}
