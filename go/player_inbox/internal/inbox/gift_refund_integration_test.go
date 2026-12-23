//go:build integration

package inbox

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"player_inbox/internal/constants"
	inboxpb "proto/player_inbox"
	rfpb "proto/role_fence"
	"shared/generated/pb/table"
	"shared/rolefence"
	"shared/serviceauth"
)

// 好友赠礼退款发件表(gift_refund.go,docs/design/fair-monetization-v2-asset-seams.md §2.5 第 2 条)的真库用例。

const (
	giftDomain = inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT
	giftCredit = inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT
	giftRefund = inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REFUND
)

// allowGiftTypes 打开赠礼到账与退款的入箱(生产配置 PlayerInbox.EnqueueTypes 接线时同样要列上这两类)。
func (e *itEnv) allowGiftTypes() {
	e.store.allowed[giftCredit] = struct{}{}
	e.store.allowed[giftRefund] = struct{}{}
}

// giftCreditParams 是 scene 生产方给受赠方的一条到账,请求号 = 礼单号;同样的参数每次给出同一份字节(重投用)。
func (e *itEnv) giftCreditParams(t *testing.T, recipient, sender, giftID, paid, issuedAt uint64) EnqueueParams {
	t.Helper()
	payload := marshal(t, &inboxpb.CosmeticGiftCreditPayload{GiftId: giftID, SenderPlayerId: sender, SenderName: "sender",
		TargetKind: 3, TargetIdU32: 7, PaidDiamond: paid})
	return EnqueueParams{PlayerID: recipient, Type: giftCredit,
		Producer: inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_SCENE, RequestID: giftID,
		IssuedAtMs: issuedAt, Payload: payload, Operator: "scene"}
}

// enqueueGiftCredit 以 scene 生产方给受赠方入一条到账,请求号 = 礼单号。
func (e *itEnv) enqueueGiftCredit(t *testing.T, recipient, sender, giftID, paid uint64) EnqueueResult {
	t.Helper()
	res, err := e.store.Enqueue(itCtx(t), e.giftCreditParams(t, recipient, sender, giftID, paid, uint64(e.clock.ms.Load())), nil)
	if err != nil || res.Code != 0 || !res.Created {
		t.Fatalf("gift credit recipient=%d gift=%d: %+v %v", recipient, giftID, res, err)
	}
	return res
}

// insertGiftRefund 直接写一行欠 sender 的退款(授予被拒),到期时刻 = 签发时刻。
func (e *itEnv) insertGiftRefund(t *testing.T, sender, giftID, recipient, amount, issuedAt uint64) {
	t.Helper()
	e.insertGiftRefundWithReason(t, sender, giftID, recipient, amount, issuedAt, giftRefundReasonGrantRejected)
}

func (e *itEnv) insertGiftRefundWithReason(t *testing.T, sender, giftID, recipient, amount, issuedAt uint64, reason string) {
	t.Helper()
	if _, err := e.db.ExecContext(itCtx(t), "INSERT INTO "+giftRefundTable+" ("+giftRefundColumns+") VALUES ("+placeholders(10)+")",
		RowShard(sender), sender, giftID, recipient, amount, reason, issuedAt, issuedAt, uint32(0), issuedAt); err != nil {
		t.Fatal(err)
	}
}

// giftRefunds 读欠 sender 的全部退款发件行,按礼单号排序。
func (e *itEnv) giftRefunds(t *testing.T, sender uint64) []*inboxpb.PlayerInboxGiftRefundRow {
	t.Helper()
	rows, err := e.db.QueryContext(itCtx(t), "SELECT "+giftRefundColumns+" FROM "+giftRefundTable+
		" WHERE `shard` = ? AND `sender_player_id` = ? ORDER BY `gift_id`", RowShard(sender), sender)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []*inboxpb.PlayerInboxGiftRefundRow
	for rows.Next() {
		r, err := scanGiftRefund(rows)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// relayOwed 取欠 sender 的那一笔到期退款投一次,回结果与投之前读到的行。
func (e *itEnv) relayOwed(t *testing.T, sender uint64) (string, *inboxpb.PlayerInboxGiftRefundRow) {
	t.Helper()
	due, err := e.store.DueGiftRefunds(itCtx(t), RowShard(sender), uint64(e.clock.ms.Load()), giftRefundPerShardLimit)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range due {
		if row.GetSenderPlayerId() == sender {
			return e.store.RelayGiftRefund(itCtx(t), row), row
		}
	}
	t.Fatalf("sender=%d 没有到期的退款: %+v", sender, due)
	return "", nil
}

func (e *itEnv) giftItem(t *testing.T, player, seq uint64) *inboxpb.PlayerInboxItemRow {
	t.Helper()
	it, err := readItem(itCtx(t), e.db, RowShard(player), player, giftDomain, seq)
	if err != nil || it == nil {
		t.Fatalf("gift item player=%d seq=%d: %+v %v", player, seq, it, err)
	}
	return it
}

func (e *itEnv) refundReceipt(t *testing.T, sender, giftID uint64) *inboxpb.PlayerInboxItemRow {
	t.Helper()
	it, err := readItemByRequest(itCtx(t), e.db, RowShard(sender), sender, inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_INBOX_GIFT_REFUND, giftID)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func (e *itEnv) countGiftItems(t *testing.T, player uint64) int {
	t.Helper()
	var n int
	if err := e.db.QueryRowContext(itCtx(t), "SELECT COUNT(*) FROM "+itemTable+" WHERE `shard` = ? AND `player_id` = ? AND `domain` = ?",
		RowShard(player), player, uint32(giftDomain)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// 受赠方拒收(已拥有)的到账:退款义务和终结同一事务落进发件表;确认重放不重记,确认收下的那条不记。
// 退款循环把它投进送礼方收件箱(生产方 INBOX_GIFT_REFUND,请求号 = 礼单号)后删行;删行之前进程退出、按旧行再投,收件箱回 DUPLICATE,不多退。
func TestIntegrationGiftRefundIsOwedInTheAckTxAndRelayedExactlyOnce(t *testing.T) {
	e := openIntegration(t)
	e.allowGiftTypes()
	const sender, recipient = uint64(8401), uint64(8402)
	e.directory.ensure(sender)
	rejected := e.enqueueGiftCredit(t, recipient, sender, 9001, 120)
	applied := e.enqueueGiftCredit(t, recipient, sender, 9002, 80)
	e.epochs.set(recipient, 1)
	ctx := itCtx(t)
	fetched, err := e.store.Fetch(ctx, &inboxpb.FetchPlayerInboxRequest{PlayerId: recipient, Domain: giftDomain, OwnerEpoch: 1, MaxItems: 16,
		Admission: e.admission(t, recipient, 1)})
	if err != nil || len(fetched.GetItems()) != 2 {
		t.Fatalf("Fetch: %+v %v", fetched, err)
	}
	owned := uint32(table.AppearanceError_kCosmeticGiftTargetAlreadyOwned)
	ack := &inboxpb.AckPlayerInboxRequest{PlayerId: recipient, Domain: giftDomain, OwnerEpoch: 1, Admission: e.admission(t, recipient, 1),
		Decisions: []*inboxpb.PlayerInboxDecisionReport{
			dec(rejected.Seq, inboxpb.PlayerInboxOutcome_PLAYER_INBOX_OUTCOME_REJECTED, owned, 9001),
			dec(applied.Seq, inboxpb.PlayerInboxOutcome_PLAYER_INBOX_OUTCOME_APPLIED, 0, 9002),
		}}
	for round := 1; round <= 2; round++ { // 第二次是确认重放:ALREADY_SAME,不再记
		resp, err := e.store.Ack(ctx, ack)
		if err != nil || len(resp.GetResults()) != 2 {
			t.Fatalf("第 %d 次 Ack: %+v %v", round, resp, err)
		}
	}
	owed := e.giftRefunds(t, sender)
	if len(owed) != 1 || owed[0].GetGiftId() != 9001 || owed[0].GetRecipientPlayerId() != recipient || owed[0].GetRefundDiamond() != 120 ||
		owed[0].GetReason() != giftRefundReasonAlreadyOwned || owed[0].GetIssuedAtMs() != testNowMs || owed[0].GetAttempts() != 0 {
		t.Fatalf("应只欠礼单 9001 一笔 120: %+v", owed)
	}

	if got, _ := e.relayOwed(t, sender); got != giftRefundDelivered {
		t.Fatalf("补投 = %s", got)
	}
	if left := e.giftRefunds(t, sender); len(left) != 0 {
		t.Fatalf("收下之后应删行: %+v", left)
	}
	receipt := e.refundReceipt(t, sender, 9001)
	if receipt == nil || receipt.GetMsgType() != uint32(giftRefund) || receipt.GetState() != uint32(statePending) ||
		receipt.GetDomain() != uint32(giftDomain) || receipt.GetIssuedAtMs() != testNowMs {
		t.Fatalf("送礼方收件箱应有一条待执行的退款: %+v", receipt)
	}
	payload := &inboxpb.CosmeticGiftRefundPayload{}
	if err = proto.Unmarshal(receipt.GetPayload(), payload); err != nil || payload.GetGiftId() != 9001 ||
		payload.GetRecipientPlayerId() != recipient || payload.GetRefundDiamond() != 120 || payload.GetReason() != giftRefundReasonAlreadyOwned {
		t.Fatalf("退款载荷: %+v %v", payload, err)
	}

	// 删行之前进程退出:下一轮按同一行再投,收件箱按礼单号回 DUPLICATE,送礼方只有一条退款。
	e.insertGiftRefundWithReason(t, sender, 9001, recipient, 120, testNowMs, giftRefundReasonAlreadyOwned)
	if got, _ := e.relayOwed(t, sender); got != giftRefundDuplicate {
		t.Fatalf("重投 = %s, want duplicate", got)
	}
	if n := e.countGiftItems(t, sender); n != 1 || len(e.giftRefunds(t, sender)) != 0 {
		t.Fatalf("重投不该多建退款: items=%d", n)
	}
}

// 送礼方已删角:无人可退,删行、不建条目。送礼方冻结(过户在途):留行,按 2s 起的退避推迟。
// 签发过了 7 天窗、送礼方没收过:先把签发时刻换成现在落库,下一轮按新时刻投进去。
func TestIntegrationGiftRefundRelayDropsRetriesAndReissues(t *testing.T) {
	e := openIntegration(t)
	e.allowGiftTypes()
	const removed, frozen, late, recipient = uint64(8411), uint64(8412), uint64(8413), uint64(8499)

	e.directory.ensure(removed)
	e.push(t, removed, "", 2, 0)
	e.insertGiftRefund(t, removed, 9101, recipient, 50, testNowMs)
	if got, _ := e.relayOwed(t, removed); got != giftRefundSenderRemoved {
		t.Fatalf("已删除的送礼方 = %s", got)
	}
	if len(e.giftRefunds(t, removed)) != 0 || e.countGiftItems(t, removed) != 0 {
		t.Fatal("送礼方已删除:应删行,不建条目")
	}

	e.directory.ensure(frozen)
	e.push(t, frozen, "inbox-fixture-8412", 1, 901)
	e.insertGiftRefund(t, frozen, 9102, recipient, 50, testNowMs)
	if got, _ := e.relayOwed(t, frozen); got != giftRefundRoleUnverified {
		t.Fatalf("冻结的送礼方 = %s", got)
	}
	if kept := e.giftRefunds(t, frozen); len(kept) != 1 || kept[0].GetAttempts() != 1 || kept[0].GetNextAttemptMs() != testNowMs+2000 ||
		kept[0].GetIssuedAtMs() != testNowMs {
		t.Fatalf("冻结时应留行并推迟 2s: %+v", kept)
	}

	e.directory.ensure(late)
	old := testNowMs - uint64((8 * 24 * time.Hour).Milliseconds())
	e.insertGiftRefund(t, late, 9103, recipient, 50, old)
	if got, _ := e.relayOwed(t, late); got != giftRefundReissued {
		t.Fatalf("过窗 = %s", got)
	}
	if kept := e.giftRefunds(t, late); len(kept) != 1 || kept[0].GetIssuedAtMs() != testNowMs || kept[0].GetNextAttemptMs() != testNowMs ||
		kept[0].GetAttempts() != 0 || e.countGiftItems(t, late) != 0 {
		t.Fatalf("应先落新签发时刻、不入箱: %+v", kept)
	}
	if got, _ := e.relayOwed(t, late); got != giftRefundDelivered {
		t.Fatalf("按新时刻补投 = %s", got)
	}
	if receipt := e.refundReceipt(t, late, 9103); receipt == nil || receipt.GetIssuedAtMs() != testNowMs {
		t.Fatalf("退款应按新签发时刻入箱: %+v", receipt)
	}
}

// 删角收尾(墓碑之后):赠礼域还没终结的条目改 VOIDED / ROLE_REMOVAL;付了灵石的到账同事务记退款退回送礼方,
// 没付的不记;欠他本人的退款随账号作废、不再记;还没执行的拒付撤回也只作废。收尾重跑幂等,发件表仍只有一行。
func TestIntegrationRemovalPurgeSettlesOpenGiftItems(t *testing.T) {
	e := openIntegration(t)
	e.allowGiftRevoke()
	const removed, sender, other = uint64(8421), uint64(8422), uint64(8423)
	e.directory.ensure(sender)
	paid := e.enqueueGiftCredit(t, removed, sender, 9201, 300)
	free := e.enqueueGiftCredit(t, removed, sender, 9202, 0)
	// 欠他本人的一笔退款:他送给 other 的礼被拒,退款已投进他的收件箱、还没执行。
	e.insertGiftRefund(t, removed, 9203, other, 40, testNowMs)
	if got, _ := e.relayOwed(t, removed); got != giftRefundDelivered {
		t.Fatalf("准备欠他的退款: %s", got)
	}
	refund := e.refundReceipt(t, removed, 9203)
	revoke, err := e.store.Enqueue(itCtx(t), EnqueueParams{PlayerID: removed, Type: giftRevoke,
		Producer: inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_INBOX_GIFT_REVOKE, RequestID: 9204, IssuedAtMs: testNowMs,
		Payload: marshal(t, &inboxpb.CosmeticGiftRevokePayload{GiftId: 9204, SenderPlayerId: sender, TargetKind: 3, TargetIdU32: 7,
			Reason: giftRevokeReasonPaymentReversed}), Operator: "ops_alice"}, nil)
	if err != nil || !revoke.Created {
		t.Fatalf("准备还没执行的撤回: %+v %v", revoke, err)
	}

	server, err := rolefence.NewParticipantServer(e.db, RolePending, RolePurge, inboxFenceCoordinatorSecret)
	if err != nil {
		t.Fatal(err)
	}
	tombstone := e.directory.set(removed, "", 2, 0)
	for round := 1; round <= 2; round++ {
		in := &rfpb.PurgeRemovedRoleRequest{State: tombstone}
		if err = serviceauth.Sign(rfpb.RoleFenceParticipant_PurgeRemovedRole_FullMethodName, in, rolefence.CoordinatorCaller,
			inboxFenceCoordinatorSecret, uint64(time.Now().UnixMilli())); err != nil {
			t.Fatal(err)
		}
		if out, err := server.PurgeRemovedRole(itCtx(t), in); err != nil || out.GetRetry() {
			t.Fatalf("第 %d 次收尾: %+v %v", round, out, err)
		}
		for _, seq := range []uint64{paid.Seq, free.Seq, refund.GetSeq(), revoke.Seq} {
			it := e.giftItem(t, removed, seq)
			if it.GetState() != uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED) ||
				it.GetFinalizedBy() != uint32(inboxpb.PlayerInboxFinalizer_PLAYER_INBOX_FINALIZER_ROLE_REMOVAL) || len(it.GetPayload()) != 0 {
				t.Fatalf("第 %d 次收尾: seq=%d 应作废并去标识: %+v", round, seq, it)
			}
		}
		owed := e.giftRefunds(t, sender)
		if len(owed) != 1 || owed[0].GetGiftId() != 9201 || owed[0].GetRecipientPlayerId() != removed || owed[0].GetRefundDiamond() != 300 ||
			owed[0].GetReason() != giftRefundReasonRemoved {
			t.Fatalf("第 %d 次收尾: 应只退礼单 9201 的 300: %+v", round, owed)
		}
		if mine := e.giftRefunds(t, removed); len(mine) != 0 {
			t.Fatalf("第 %d 次收尾: 欠他本人的退款随账号作废,不再记: %+v", round, mine)
		}
	}
	// 删角收尾是 PurgeFunc,按墙钟记签发时刻;补投前把测试时钟拨到墙钟,签发窗按真实时间判。
	e.clock.set(uint64(time.Now().UnixMilli()))
	if got, _ := e.relayOwed(t, sender); got != giftRefundDelivered {
		t.Fatalf("退回送礼方 = %s", got)
	}
}

// 受赠方收下并执行完礼单之后角色过户,送礼方这时才重投同一张礼单(第一次的回包丢了):按收据回 DUPLICATE,不回 ErrOriginalRole,
// 也不给新主人再建一条;同号换了正文回冲突。过户之后才第一次到的礼单照常入箱、记新主人。
// GM 域的旧请求过户之后照旧拒绝(TestIntegrationInboxPermanentRequestCannotRebindAfterTransfer)。
func TestIntegrationGiftRedeliveryAfterRecipientTransferAnswersFromReceipt(t *testing.T) {
	e := openIntegration(t)
	e.allowGiftTypes()
	const sender, recipient = uint64(8431), uint64(8432)
	issuedAt := uint64(e.clock.ms.Load())
	first := e.enqueueGiftCredit(t, recipient, sender, 9401, 120)
	e.epochs.set(recipient, 1)
	ctx := itCtx(t)
	if fetched, err := e.store.Fetch(ctx, &inboxpb.FetchPlayerInboxRequest{PlayerId: recipient, Domain: giftDomain, OwnerEpoch: 1, MaxItems: 16,
		Admission: e.admission(t, recipient, 1)}); err != nil || len(fetched.GetItems()) != 1 {
		t.Fatalf("Fetch: %+v %v", fetched, err)
	}
	if _, err := e.store.Ack(ctx, &inboxpb.AckPlayerInboxRequest{PlayerId: recipient, Domain: giftDomain, OwnerEpoch: 1, Admission: e.admission(t, recipient, 1),
		Decisions: []*inboxpb.PlayerInboxDecisionReport{dec(first.Seq, inboxpb.PlayerInboxOutcome_PLAYER_INBOX_OUTCOME_APPLIED, 0, 9401)}}); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	e.push(t, recipient, "gift-buyer-8432", 2, 0)

	again, err := e.store.Enqueue(ctx, e.giftCreditParams(t, recipient, sender, 9401, 120, issuedAt), nil)
	if err != nil || again.Code != 0 || again.Created || again.Seq != first.Seq ||
		again.State != inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED {
		t.Fatalf("过户之后重投已收下的礼单应回 DUPLICATE: %+v %v", again, err)
	}
	changed, err := e.store.Enqueue(ctx, e.giftCreditParams(t, recipient, sender, 9401, 999, issuedAt), nil)
	if err != nil || changed.Code != constants.ErrIdempotencyConflict {
		t.Fatalf("同号换了正文应回冲突: %+v %v", changed, err)
	}
	if n := e.countGiftItems(t, recipient); n != 1 {
		t.Fatalf("重投不该给新主人建条目: items=%d", n)
	}
	if it := e.giftItem(t, recipient, first.Seq); it.GetOwnerRevision() != 1 || it.GetOwnerAccount() == "gift-buyer-8432" {
		t.Fatalf("收据的原归属不该被改成新主人: %+v", it)
	}

	fresh := e.enqueueGiftCredit(t, recipient, sender, 9402, 80)
	if it := e.giftItem(t, recipient, fresh.Seq); it.GetOwnerRevision() != 2 || it.GetOwnerAccount() != "gift-buyer-8432" {
		t.Fatalf("过户之后才到的礼单记新主人: %+v", it)
	}
}

func (e *itEnv) insertRawGiftItem(t *testing.T, player, seq uint64) {
	t.Helper()
	_, err := e.db.Exec("INSERT INTO "+itemTable+" ("+itemColumns+") VALUES ("+placeholders(25)+")",
		RowShard(player), player, uint32(giftDomain), seq, uint32(giftCredit), uint32(inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_SCENE), seq,
		make([]byte, 32), []byte{}, uint32(statePending), 0, 0, 0, 0, 0, 0, 0, 0, testNowMs, testNowMs, testNowMs, "", "", "seller", 1)
	if err != nil {
		t.Fatal(err)
	}
}

// 挂起全集:赠礼域还没终结的条目、欠他的退款发件行都挡过户,不挡删角(含申请注销时的试探用的删角令牌);别的域照旧挡删角。
func TestIntegrationGiftItemsAndOwedRefundsBlockTransferButNotRemoval(t *testing.T) {
	e := openIntegration(t)
	e.insertRawGiftItem(t, 21, 1)
	if out := e.prepareFreeze(t, 21, 88); out.Clean || out.Blocker != roleBlockerItem {
		t.Fatalf("赠礼条目应挡过户: %+v", out)
	}
	if out := e.prepareFreeze(t, 21, rolefence.RemovalToken(21)); !out.Clean {
		t.Fatalf("赠礼条目不挡删角: %+v", out)
	}

	e.insertGiftRefund(t, 22, 9301, 23, 10, testNowMs)
	if out := e.prepareFreeze(t, 22, 88); out.Clean || out.Blocker != roleBlockerGiftRefund {
		t.Fatalf("欠他的退款应挡过户: %+v", out)
	}
	if out := e.prepareFreeze(t, 22, rolefence.RemovalToken(22)); !out.Clean {
		t.Fatalf("欠他的退款不挡删角: %+v", out)
	}

	e.insertRawItem(t, 24, 1, uint32(statePending))
	if out := e.prepareFreeze(t, 24, rolefence.RemovalToken(24)); out.Clean || out.Blocker != roleBlockerItem {
		t.Fatalf("GM 域条目照旧挡删角: %+v", out)
	}
}
