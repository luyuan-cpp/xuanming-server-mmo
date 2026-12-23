//go:build integration

package inbox

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"player_inbox/internal/constants"
	inboxpb "proto/player_inbox"
	"shared/generated/pb/table"
)

// 好友赠礼台账与渠道拒付撤回(gift_ledger.go,docs/design/fair-monetization-v2-asset-seams.md §7)的真库用例。

const giftRevoke = inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REVOKE

// allowGiftRevoke 打开赠礼的到账、退款与撤回(生产配置三者必须一起开)。
func (e *itEnv) allowGiftRevoke() {
	e.allowGiftTypes()
	e.store.allowed[giftRevoke] = struct{}{}
}

// creditGift 经生产入口 EnqueueCosmeticGiftCredit 入一条到账(台账在同一事务里记),签发时刻取测试时钟。
func (e *itEnv) creditGift(t *testing.T, recipient, sender, giftID, paid uint64) *inboxpb.CosmeticGiftCreditInboxResponse {
	t.Helper()
	p := e.giftCreditParams(t, recipient, sender, giftID, paid, uint64(e.clock.ms.Load()))
	resp, err := e.store.EnqueueCosmeticGiftCredit(itCtx(t), &inboxpb.CosmeticGiftCreditInboxRequest{RecipientPlayerId: recipient,
		IssuedAtMs: p.IssuedAtMs, CreditPayload: p.Payload})
	if err != nil || resp.GetErrorMessage() != nil {
		t.Fatalf("gift credit recipient=%d gift=%d: %+v %v", recipient, giftID, resp, err)
	}
	return resp
}

// giftLedger 读 sender 的全部台账行,按礼单号排序。
func (e *itEnv) giftLedger(t *testing.T, sender uint64) []*inboxpb.PlayerInboxGiftLedgerRow {
	t.Helper()
	rows, err := e.db.QueryContext(itCtx(t), "SELECT "+giftLedgerColumns+" FROM "+giftLedgerTable+
		" WHERE `shard` = ? AND `sender_player_id` = ? ORDER BY `gift_id`", RowShard(sender), sender)
	if err != nil {
		t.Fatal(err)
	}
	out, err := scanGiftLedgerRows(rows)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// relayRevoke 取 sender 那一行到期的撤回处理一次,回结果。
func (e *itEnv) relayRevoke(t *testing.T, sender uint64) string {
	t.Helper()
	due, err := e.store.DueGiftRevokes(itCtx(t), RowShard(sender), uint64(e.clock.ms.Load()), giftRevokePerShardLimit)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range due {
		if row.GetSenderPlayerId() == sender {
			return e.store.RelayGiftRevoke(itCtx(t), row)
		}
	}
	t.Fatalf("sender=%d 没有到期的撤回: %+v", sender, due)
	return ""
}

func (e *itEnv) revokeReceipt(t *testing.T, recipient, giftID uint64) *inboxpb.PlayerInboxItemRow {
	t.Helper()
	it, err := readItemByRequest(itCtx(t), e.db, RowShard(recipient), recipient, inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_INBOX_GIFT_REVOKE, giftID)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

// ackGift 让受赠方拉取并按 outcome 确认一条赠礼条目。
func (e *itEnv) ackGift(t *testing.T, recipient, seq, giftID uint64, outcome inboxpb.PlayerInboxOutcome, reason uint32) {
	t.Helper()
	e.epochs.set(recipient, 1)
	ctx := itCtx(t)
	if _, err := e.store.Fetch(ctx, &inboxpb.FetchPlayerInboxRequest{PlayerId: recipient, Domain: giftDomain, OwnerEpoch: 1, MaxItems: 16,
		Admission: e.admission(t, recipient, 1)}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if _, err := e.store.Ack(ctx, &inboxpb.AckPlayerInboxRequest{PlayerId: recipient, Domain: giftDomain, OwnerEpoch: 1, Admission: e.admission(t, recipient, 1),
		Decisions: []*inboxpb.PlayerInboxDecisionReport{dec(seq, outcome, reason, giftID)}}); err != nil {
		t.Fatalf("Ack: %v", err)
	}
}

// 付了灵石的到账与台账同一事务写下,重投不重记,没付的不记。运维先演练拿计划摘要,摘要不对回冲突、一行不改;
// 对上了把礼单标成「已发起」,同号重放不再改。到账还没执行时撤回等着;收下之后撤回投进受赠方收件箱(生产方 INBOX_GIFT_REVOKE,
// 请求号 = 礼单号),落定之前进程退出、按旧行再投,收件箱回 DUPLICATE,只撤一次。
func TestIntegrationGiftLedgerRecordsCreditsAndRevokeIsRelayedExactlyOnce(t *testing.T) {
	e := openIntegration(t)
	e.allowGiftRevoke()
	const sender, recipient = uint64(8501), uint64(8502)
	paid := e.creditGift(t, recipient, sender, 9501, 120)
	if again := e.creditGift(t, recipient, sender, 9501, 120); again.GetCreated() || again.GetSeq() != paid.GetSeq() {
		t.Fatalf("重投应回 DUPLICATE: %+v", again)
	}
	e.creditGift(t, recipient, sender, 9502, 0)
	ledger := e.giftLedger(t, sender)
	if len(ledger) != 1 || ledger[0].GetGiftId() != 9501 || ledger[0].GetRecipientPlayerId() != recipient || ledger[0].GetPaidDiamond() != 120 ||
		ledger[0].GetTargetKind() != 3 || ledger[0].GetTargetIdU32() != 7 || ledger[0].GetCreditIssuedAtMs() != testNowMs ||
		ledger[0].GetCreditedMs() != testNowMs || ledger[0].GetRevokeState() != uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NONE) {
		t.Fatalf("台账应只有付费的礼单 9501 一行: %+v", ledger)
	}

	ctx := itCtx(t)
	dry, err := e.store.RevokeGifts(ctx, RevokeGiftsParams{SenderPlayerID: sender, DryRun: true})
	if err != nil || dry.GetErrorMessage() != nil || len(dry.GetGifts()) != 1 || len(dry.GetPlannedGiftIds()) != 1 ||
		dry.GetGifts()[0].GetCreditState() != statePending || dry.GetPlanDigest() == "" {
		t.Fatalf("演练: %+v %v", dry, err)
	}
	execute := RevokeGiftsParams{SenderPlayerID: sender, ExpectedPlan: "stale", RequestID: 7001, Reason: "工单 #88 渠道拒付",
		Operator: "ops_alice", Approver: "ops_reviewer", PeerAddr: "10.0.0.1:1"}
	stale, err := e.store.RevokeGifts(ctx, execute)
	if err != nil || stale.GetErrorMessage().GetId() != constants.ErrItemStateConflict || stale.GetPlanDigest() != dry.GetPlanDigest() {
		t.Fatalf("摘要不对应回冲突并附上新计划: %+v %v", stale, err)
	}
	if row := e.giftLedger(t, sender)[0]; row.GetRevokeState() != uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NONE) {
		t.Fatalf("摘要不对不该改行: %+v", row)
	}
	execute.ExpectedPlan = dry.GetPlanDigest()
	for round, want := range []uint32{1, 0} { // 第二次是同号重放
		resp, err := e.store.RevokeGifts(ctx, execute)
		if err != nil || resp.GetErrorMessage() != nil || resp.GetNewlyRequested() != want || resp.GetPlanDigest() != dry.GetPlanDigest() {
			t.Fatalf("第 %d 次发起: %+v %v", round+1, resp, err)
		}
	}
	row := e.giftLedger(t, sender)[0]
	if row.GetRevokeState() != uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_REQUESTED) || row.GetRevokeRequestId() != 7001 ||
		row.GetRevokeOperator() != "ops_alice" || row.GetRevokeApprover() != "ops_reviewer" || row.GetRevokeReason() != execute.Reason ||
		row.GetRevokeIssuedAtMs() != testNowMs || row.GetRevokeDueMs() != testNowMs {
		t.Fatalf("应标成已发起: %+v", row)
	}

	// 到账还没执行:等,不投撤回。
	if got := e.relayRevoke(t, sender); got != giftRevokeWaitingCredit {
		t.Fatalf("到账没执行时 = %s", got)
	}
	if row = e.giftLedger(t, sender)[0]; row.GetRevokeAttempts() != 1 || row.GetRevokeDueMs() != testNowMs+2000 || e.revokeReceipt(t, recipient, 9501) != nil {
		t.Fatalf("应推迟 2s、不入箱: %+v", row)
	}

	e.ackGift(t, recipient, paid.GetSeq(), 9501, inboxpb.PlayerInboxOutcome_PLAYER_INBOX_OUTCOME_APPLIED, 0)
	e.clock.advance(2000)
	if got := e.relayRevoke(t, sender); got != giftRevokeDelivered {
		t.Fatalf("收下之后 = %s", got)
	}
	receipt := e.revokeReceipt(t, recipient, 9501)
	if receipt == nil || receipt.GetMsgType() != uint32(giftRevoke) || receipt.GetDomain() != uint32(giftDomain) ||
		receipt.GetState() != uint32(statePending) || receipt.GetIssuedAtMs() != testNowMs || receipt.GetOperatorName() != "ops_alice" {
		t.Fatalf("受赠方收件箱应有一条待执行的撤回: %+v", receipt)
	}
	payload := &inboxpb.CosmeticGiftRevokePayload{}
	if err = proto.Unmarshal(receipt.GetPayload(), payload); err != nil || payload.GetGiftId() != 9501 || payload.GetSenderPlayerId() != sender ||
		payload.GetTargetKind() != 3 || payload.GetTargetIdU32() != 7 || payload.GetReason() != giftRevokeReasonPaymentReversed {
		t.Fatalf("撤回载荷: %+v %v", payload, err)
	}
	if row = e.giftLedger(t, sender)[0]; row.GetRevokeState() != uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_ISSUED) ||
		row.GetRevokeDueMs() != 0 || row.GetRevokeSettledMs() != testNowMs+2000 {
		t.Fatalf("应落定为已投出: %+v", row)
	}

	// 落定之前进程退出:把行退回已发起,下一轮按同一行再投,收件箱按礼单号回 DUPLICATE,受赠方只有一条撤回。
	if _, err = e.db.ExecContext(ctx, "UPDATE "+giftLedgerTable+" SET `revoke_state` = ?, `revoke_due_ms` = ?, `revoke_settled_ms` = 0 WHERE "+giftLedgerPK,
		uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_REQUESTED), testNowMs, RowShard(sender), sender, uint64(9501)); err != nil {
		t.Fatal(err)
	}
	if got := e.relayRevoke(t, sender); got != giftRevokeDuplicate {
		t.Fatalf("重投 = %s, want duplicate", got)
	}
	if n := e.countGiftItems(t, recipient); n != 3 { // 两条到账 + 一条撤回
		t.Fatalf("重投不该多建撤回: items=%d", n)
	}
	view, err := e.store.RevokeGifts(ctx, RevokeGiftsParams{SenderPlayerID: sender, DryRun: true})
	if err != nil || len(view.GetGifts()) != 1 || view.GetGifts()[0].GetRevokeItemState() != statePending ||
		view.GetGifts()[0].GetCreditState() != inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED || len(view.GetPlannedGiftIds()) != 0 {
		t.Fatalf("演练视图应显示到账已收下、撤回待执行,计划为空: %+v %v", view, err)
	}
}

// 一次批准只管它第一次定下的那几张:其间又送出的礼单不让同号重放变成冲突,也不会被顺带撤掉;
// 拿同一请求号去撤别的礼单回冲突;没有可撤的礼单时发起被拒。被拒的几次都一行不改。
func TestIntegrationGiftRevokeReplayKeepsItsFirstPlan(t *testing.T) {
	e := openIntegration(t)
	e.allowGiftRevoke()
	const sender, recipient = uint64(8521), uint64(8522)
	ctx := itCtx(t)
	dryRun := func() *inboxpb.RevokeCosmeticGiftsResponse {
		t.Helper()
		resp, err := e.store.RevokeGifts(ctx, RevokeGiftsParams{SenderPlayerID: sender, DryRun: true})
		if err != nil || resp.GetErrorMessage() != nil {
			t.Fatalf("演练: %+v %v", resp, err)
		}
		return resp
	}
	execute := func(plan string) *inboxpb.RevokeCosmeticGiftsResponse {
		t.Helper()
		resp, err := e.store.RevokeGifts(ctx, RevokeGiftsParams{SenderPlayerID: sender, ExpectedPlan: plan, RequestID: 7201,
			Reason: "工单 #90 渠道拒付", Operator: "ops_alice"})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := execute(dryRun().GetPlanDigest()); resp.GetErrorMessage().GetId() != constants.ErrInvalidParameter {
		t.Fatalf("没有可撤的礼单应拒: %+v", resp)
	}
	e.creditGift(t, recipient, sender, 9521, 60)
	first := dryRun().GetPlanDigest()
	if resp := execute(first); resp.GetErrorMessage() != nil || resp.GetNewlyRequested() != 1 {
		t.Fatalf("第一次发起: %+v", resp)
	}
	e.creditGift(t, recipient, sender, 9522, 60) // 发起之后又送出一张
	if resp := execute(first); resp.GetErrorMessage() != nil || resp.GetNewlyRequested() != 0 || resp.GetPlanDigest() != first ||
		!slices.Equal(resp.GetPlannedGiftIds(), []uint64{9521}) {
		t.Fatalf("同号重放应回第一次的计划、一行不改: %+v", resp)
	}
	second := dryRun()
	if !slices.Equal(second.GetPlannedGiftIds(), []uint64{9522}) {
		t.Fatalf("新一次演练只该剩 9522: %+v", second)
	}
	if resp := execute(second.GetPlanDigest()); resp.GetErrorMessage().GetId() != constants.ErrItemStateConflict || resp.GetPlanDigest() != first {
		t.Fatalf("同一请求号撤别的礼单应回冲突: %+v", resp)
	}
	ledger := e.giftLedger(t, sender)
	if len(ledger) != 2 || ledger[0].GetRevokeRequestId() != 7201 || ledger[1].GetRevokeRequestId() != 0 ||
		ledger[1].GetRevokeState() != uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NONE) {
		t.Fatalf("9522 不该被 7201 碰到: %+v", ledger)
	}
}

// 同一请求号的两次并发发起,哪怕选的礼单不同也要排队:发起锁的是这名送礼方的全部台账行,不只是选中的。
// 只锁选中的话,后到的那次看不见先到的还没提交的结果,一次批准就撤了两份计划。
func TestIntegrationConcurrentGiftRevokesOfOneRequestQueueUp(t *testing.T) {
	e := openIntegration(t)
	e.allowGiftRevoke()
	const sender, recipient = uint64(8531), uint64(8532)
	ctx := itCtx(t)
	e.creditGift(t, recipient, sender, 9531, 60)
	e.creditGift(t, recipient, sender, 9532, 60)
	p := RevokeGiftsParams{SenderPlayerID: sender, GiftIDs: []uint64{9532}, DryRun: true}
	preview, err := e.store.RevokeGifts(ctx, p)
	if err != nil || preview.GetErrorMessage() != nil {
		t.Fatalf("演练: %+v %v", preview, err)
	}
	// 先到的那次:9531 已记到请求号 7301 名下,事务还没提交。
	first, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback() }()
	if _, err = first.ExecContext(ctx, "UPDATE "+giftLedgerTable+" SET `revoke_state` = ?, `revoke_request_id` = ? WHERE "+giftLedgerPK,
		uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_REQUESTED), 7301, RowShard(sender), sender, 9531); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		resp *inboxpb.RevokeCosmeticGiftsResponse
		err  error
	}
	second := make(chan outcome, 1)
	p.DryRun, p.ExpectedPlan, p.RequestID, p.Reason, p.Operator = false, preview.GetPlanDigest(), 7301, "工单 #91 渠道拒付", "ops_alice"
	go func() {
		resp, err := e.store.RevokeGifts(ctx, p)
		second <- outcome{resp, err}
	}()
	select {
	case got := <-second:
		t.Fatalf("先到的还没提交,后到的不该先完成: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	if err = first.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := <-second; got.err != nil || got.resp.GetErrorMessage().GetId() != constants.ErrItemStateConflict {
		t.Fatalf("同一请求号只认先提交的那份计划: %+v", got)
	}
	if ledger := e.giftLedger(t, sender); len(ledger) != 2 || ledger[1].GetRevokeRequestId() != 0 {
		t.Fatalf("9532 不该被撤: %+v", ledger)
	}
}

// 到账被拒收的礼已退款,撤回落定为不需要、不入箱;台账有而到账收据缺失,转人工。
func TestIntegrationGiftRevokeSettlesRejectedAndMissingCredits(t *testing.T) {
	e := openIntegration(t)
	e.allowGiftRevoke()
	const sender, recipient = uint64(8511), uint64(8512)
	rejected := e.creditGift(t, recipient, sender, 9511, 60)
	e.ackGift(t, recipient, rejected.GetSeq(), 9511, inboxpb.PlayerInboxOutcome_PLAYER_INBOX_OUTCOME_REJECTED,
		uint32(table.AppearanceError_kCosmeticGiftTargetAlreadyOwned))
	// 台账有、到账没有:库被动过时才会出现,直接插一行模拟。
	if _, err := e.db.ExecContext(itCtx(t), "INSERT INTO "+giftLedgerTable+" ("+giftLedgerColumns+") VALUES ("+placeholders(21)+")",
		RowShard(sender), sender, uint64(9512), recipient, uint32(3), uint32(7), "", uint64(60), testNowMs, testNowMs,
		uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NONE), uint64(0), "", "", "", "",
		uint64(0), uint64(0), uint64(0), uint32(0), uint64(0)); err != nil {
		t.Fatal(err)
	}
	ctx := itCtx(t)
	dry, err := e.store.RevokeGifts(ctx, RevokeGiftsParams{SenderPlayerID: sender, DryRun: true})
	if err != nil || len(dry.GetPlannedGiftIds()) != 2 {
		t.Fatalf("演练: %+v %v", dry, err)
	}
	if resp, err := e.store.RevokeGifts(ctx, RevokeGiftsParams{SenderPlayerID: sender, ExpectedPlan: dry.GetPlanDigest(), RequestID: 7101,
		Reason: "工单 #89", Operator: "ops_alice"}); err != nil || resp.GetNewlyRequested() != 2 {
		t.Fatalf("发起: %+v %v", resp, err)
	}
	results := map[string]bool{}
	for range 2 {
		results[e.relayRevoke(t, sender)] = true
	}
	if !results[giftRevokeNotNeeded] || !results[giftRevokeCreditMissing] {
		t.Fatalf("结果 = %v, want not_needed 与 credit_missing", results)
	}
	ledger := e.giftLedger(t, sender)
	if ledger[0].GetRevokeState() != uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NOT_NEEDED) ||
		ledger[1].GetRevokeState() != uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_MANUAL) ||
		ledger[0].GetRevokeDueMs() != 0 || ledger[1].GetRevokeDueMs() != 0 || e.revokeReceipt(t, recipient, 9511) != nil {
		t.Fatalf("拒收的落定为不需要、缺收据的转人工,都不入箱: %+v", ledger)
	}
}
