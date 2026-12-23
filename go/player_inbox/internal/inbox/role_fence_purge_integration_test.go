//go:build integration

package inbox

import (
	"bytes"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	inboxpb "proto/player_inbox"
	rfpb "proto/role_fence"
	"shared/rolefence"
	"shared/rolefence/fencetest"
	"shared/serviceauth"
)

// 删角收尾(docs/design/account-deletion.md §6.2):他的流行删掉;条目行去标识后留作永久收据(唯一键、seq、摘要、终态不变,
// 载荷、操作者、备注、原账号清空);运维审计留着;别人的一行不动。第二次调用照样成功、什么都不变。
func TestIntegrationInboxPurgeRemovedRoleDeidentifiesItemsDeletesStreamsKeepsAudit(t *testing.T) {
	e := openIntegration(t)
	const removed, other = uint64(8301), uint64(8302)
	items := []EnqueueResult{e.mustEnqueue(t, removed, 1), e.mustEnqueue(t, removed, 2)}
	otherSeq := e.mustEnqueue(t, other, 1).Seq
	// 删角前挂起判定挡住未终结的条目:走到清理时条目都已终结。
	for _, item := range items {
		if _, err := e.store.Void(itCtx(t), VoidParams{PlayerID: removed, Domain: gmDomain, Seq: item.Seq, Reason: inboxpb.PlayerInboxVoidReason_PLAYER_INBOX_VOID_CANCELLED, Operator: "fixture"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	count := func(table string, player uint64) int {
		t.Helper()
		var n int
		if err := e.db.QueryRowContext(itCtx(t), "SELECT COUNT(*) FROM "+table+" WHERE `shard` = ? AND `player_id` = ?", RowShard(player), player).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	audits := count(auditTable, removed)
	if audits == 0 {
		t.Fatal("入箱与作废都该留下审计")
	}
	before := make([]*inboxpb.PlayerInboxItemRow, len(items))
	for i, item := range items {
		before[i] = e.item(t, removed, item.Seq)
	}
	otherItem, otherItems, otherStreams, otherAudits := e.item(t, other, otherSeq), count(itemTable, other), count(streamTable, other), count(auditTable, other)

	server, err := rolefence.NewParticipantServer(e.db, RolePending, RolePurge, inboxFenceCoordinatorSecret)
	if err != nil {
		t.Fatal(err)
	}
	tombstone := e.directory.set(removed, "", 2, 0)
	for round := 1; round <= 2; round++ {
		in := &rfpb.PurgeRemovedRoleRequest{State: tombstone}
		if err = serviceauth.Sign(rfpb.RoleFenceParticipant_PurgeRemovedRole_FullMethodName, in, rolefence.CoordinatorCaller, inboxFenceCoordinatorSecret, uint64(time.Now().UnixMilli())); err != nil {
			t.Fatal(err)
		}
		out, err := server.PurgeRemovedRole(itCtx(t), in)
		if err != nil || out.GetRetry() {
			t.Fatalf("第 %d 次清理应成功: %+v %v", round, out, err)
		}
		if got := count(itemTable, removed); got != len(items) {
			t.Fatalf("第 %d 次清理之后条目收据应原数保留: %d", round, got)
		}
		for i, item := range items {
			kept, was := e.item(t, removed, item.Seq), before[i]
			if kept == nil || kept.ProducerKind != was.ProducerKind || kept.RequestId != was.RequestId || kept.State != was.State ||
				kept.MsgType != was.MsgType || kept.IssuedAtMs != was.IssuedAtMs || !bytes.Equal(kept.ContentSha256, was.ContentSha256) {
				t.Fatalf("第 %d 次清理改了收据的唯一键、摘要或终态: %+v -> %+v", round, was, kept)
			}
			if len(kept.Payload) != 0 || kept.OperatorName != "" || kept.Note != "" || kept.OwnerAccount != "" {
				t.Fatalf("第 %d 次清理之后条目仍带个人内容: %+v", round, kept)
			}
			if kept.UpdatedMs != was.UpdatedMs {
				t.Fatalf("去标识不改 updated_ms,免得对账把旧行重新读进窗口: %d -> %d", was.UpdatedMs, kept.UpdatedMs)
			}
		}
		if got := count(streamTable, removed); got != 0 {
			t.Fatalf("第 %d 次清理之后还剩 %d 条流行", round, got)
		}
		if got := count(auditTable, removed); got != audits {
			t.Fatalf("审计必须保留: %d -> %d", audits, got)
		}
		if count(itemTable, other) != otherItems || count(streamTable, other) != otherStreams || count(auditTable, other) != otherAudits {
			t.Fatal("别人的条目、流行、审计被动了")
		}
		if !proto.Equal(otherItem, e.item(t, other, otherSeq)) {
			t.Fatal("别人的条目内容被动了")
		}
	}
}

// 收据永久留着,玩得越久越多:没终结的到账和旧收据都超过一批时分几批清,一次调用清完。
// 每笔付过灵石的到账恰好退一次:分批不漏退、不重退,也没有在退款之前先清掉载荷。
func TestIntegrationInboxPurgeRemovedRoleWorksInBatches(t *testing.T) {
	e := openIntegration(t)
	const removed, sender = uint64(8311), uint64(8312)
	const openGifts, receipts = rolePurgeItemsPerBatch + 1, rolefence.PurgeBatchRows + 1
	row := func(domain inboxpb.PlayerInboxDomain, msgType inboxpb.PlayerInboxMessageType, seq, requestID uint64, payload []byte, state inboxpb.PlayerInboxItemState) []any {
		return []any{RowShard(removed), removed, uint32(domain), seq, uint32(msgType), uint32(inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_SCENE), requestID,
			make([]byte, 32), payload, uint32(state), 0, 0, 0, 0, 0, 0, 0, 0, testNowMs, testNowMs, testNowMs, "gm", "note", "seller", 1}
	}
	fencetest.InsertRows(t, itCtx(t), e.db, itemTable, itemColumns, openGifts, func(i uint64) []any {
		payload := marshal(t, &inboxpb.CosmeticGiftCreditPayload{GiftId: 9600 + i, SenderPlayerId: sender, PaidDiamond: 5})
		return row(giftDomain, giftCredit, 1+i, 1+i, payload, statePending)
	})
	fencetest.InsertRows(t, itCtx(t), e.db, itemTable, itemColumns, receipts, func(i uint64) []any {
		return row(gmDomain, gmBlock, 1+i, 10001+i, gainPayload(t, 1), inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED)
	})

	server, err := rolefence.NewParticipantServer(e.db, RolePending, RolePurge, inboxFenceCoordinatorSecret)
	if err != nil {
		t.Fatal(err)
	}
	in := &rfpb.PurgeRemovedRoleRequest{State: e.directory.set(removed, "", 2, 0)}
	if err = serviceauth.Sign(rfpb.RoleFenceParticipant_PurgeRemovedRole_FullMethodName, in, rolefence.CoordinatorCaller, inboxFenceCoordinatorSecret, uint64(time.Now().UnixMilli())); err != nil {
		t.Fatal(err)
	}
	if out, err := server.PurgeRemovedRole(itCtx(t), in); err != nil || out.GetRetry() {
		t.Fatalf("清理应一次成功: %+v %v", out, err)
	}
	var kept, dirty int
	if err = e.db.QueryRowContext(itCtx(t), "SELECT COUNT(*), COALESCE(SUM(`state` = ? OR `payload` <> '' OR `operator_name` <> '' OR `note` <> '' OR `owner_account` <> ''), 0) FROM "+itemTable+
		" WHERE `shard` = ? AND `player_id` = ?", uint32(statePending), RowShard(removed), removed).Scan(&kept, &dirty); err != nil {
		t.Fatal(err)
	}
	if kept != openGifts+receipts || dirty != 0 {
		t.Fatalf("收据应原数保留、全部终结并去标识: 共 %d 条,没清的 %d 条", kept, dirty)
	}
	if owed := e.giftRefunds(t, sender); len(owed) != openGifts {
		t.Fatalf("每笔付过灵石的到账退一次: %d,应为 %d", len(owed), openGifts)
	}
}
