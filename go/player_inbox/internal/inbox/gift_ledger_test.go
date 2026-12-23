package inbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"player_inbox/internal/constants"
	"player_inbox/internal/metrics"

	inboxpb "proto/player_inbox"
)

// 好友赠礼撤回(gift_ledger.go,docs/design/fair-monetization-v2-asset-seams.md §7)的纯函数用例。

// TestDecideGiftRevokeCredit 钉住按到账条目的处置:只有收下了才投撤回;还没执行的等;拒收、作废的礼已退款,不用撤;
// 收据缺失、结局未知、读失败分别转人工、转人工、重试。
func TestDecideGiftRevokeCredit(t *testing.T) {
	credit := func(state inboxpb.PlayerInboxItemState) *inboxpb.PlayerInboxItemRow {
		return &inboxpb.PlayerInboxItemRow{MsgType: uint32(inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT), State: uint32(state)}
	}
	manual := inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_MANUAL
	notNeeded := inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NOT_NEEDED
	cases := []struct {
		name    string
		row     *inboxpb.PlayerInboxItemRow
		err     error
		want    giftRevokeDecision
		proceed bool
	}{
		{"读失败", nil, errors.New("i/o timeout"), giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeError}, false},
		{"收据缺失", nil, nil, giftRevokeDecision{giftRevokeSettle, manual, giftRevokeCreditMissing, true}, false},
		{"同号是别的类型", &inboxpb.PlayerInboxItemRow{MsgType: uint32(inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REFUND),
			State: uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED)}, nil, giftRevokeDecision{giftRevokeSettle, manual, giftRevokeCreditMissing, true}, false},
		{"已收下", credit(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED), nil, giftRevokeDecision{}, true},
		{"还没执行", credit(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING), nil, giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeWaitingCredit}, false},
		{"拒收", credit(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED), nil, giftRevokeDecision{giftRevokeSettle, notNeeded, giftRevokeNotNeeded, false}, false},
		{"作废", credit(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED), nil, giftRevokeDecision{giftRevokeSettle, notNeeded, giftRevokeNotNeeded, false}, false},
		{"结局未知", credit(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_SETTLED_UNKNOWN), nil, giftRevokeDecision{giftRevokeSettle, manual, giftRevokeCreditUnknown, true}, false},
		{"不认识的状态", credit(inboxpb.PlayerInboxItemState(99)), nil, giftRevokeDecision{giftRevokeSettle, manual, giftRevokeCreditUnknown, true}, false},
	}
	for _, c := range cases {
		got, proceed := decideGiftRevokeCredit(c.row, c.err)
		if got != c.want || proceed != c.proceed {
			t.Errorf("%s: got %+v proceed=%t, want %+v proceed=%t", c.name, got, proceed, c.want, c.proceed)
		}
	}
}

// TestDecideGiftRevokeRelay 钉住撤回入箱每种结局的处置,与退款补投同一套规则(TestDecideGiftRefundRelay)。
func TestDecideGiftRevokeRelay(t *testing.T) {
	const day = uint64(24 * time.Hour / time.Millisecond)
	now := 100 * day
	tooOld := now - 7*day - 1
	issued := inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_ISSUED
	cases := []struct {
		name     string
		res      EnqueueResult
		err      error
		issuedAt uint64
		want     giftRevokeDecision
	}{
		{"新建", EnqueueResult{Created: true, Seq: 9}, nil, now, giftRevokeDecision{giftRevokeSettle, issued, giftRevokeDelivered, false}},
		{"DUPLICATE", EnqueueResult{Seq: 9}, nil, now, giftRevokeDecision{giftRevokeSettle, issued, giftRevokeDuplicate, false}},
		{"受赠方已删除", EnqueueResult{Code: constants.ErrRoleRemoved}, nil, now,
			giftRevokeDecision{giftRevokeSettle, inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NOT_NEEDED, giftRevokeRecipientRemoved, false}},
		{"同号冲突", EnqueueResult{Code: constants.ErrIdempotencyConflict}, nil, now,
			giftRevokeDecision{giftRevokeSettle, inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_MANUAL, giftRevokeConflict, true}},
		{"签发过窗且没收据", EnqueueResult{Code: constants.ErrIssuedOutOfWindow}, nil, tooOld, giftRevokeDecision{action: giftRevokeReissue, result: giftRevokeReissued}},
		{"签发在未来:时钟差,不换", EnqueueResult{Code: constants.ErrIssuedOutOfWindow}, nil, now + 10*60*1000,
			giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeRejected, alarm: true}},
		{"签发刚好在窗口下沿:不换", EnqueueResult{Code: constants.ErrIssuedOutOfWindow}, nil, now - 7*day,
			giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeRejected, alarm: true}},
		{"满箱", EnqueueResult{Code: constants.ErrFull}, nil, now, giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeFull}},
		{"类型没开", EnqueueResult{Code: constants.ErrDisabled}, nil, now, giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeRejected, alarm: true}},
		{"冻结", EnqueueResult{}, fmt.Errorf("lock: %w", ErrOriginalRole), now, giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeRoleUnverified}},
		{"故障", EnqueueResult{}, errors.New("i/o timeout"), now, giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeError}},
	}
	for _, c := range cases {
		if got := decideGiftRevokeRelay(c.res, c.err, c.issuedAt, now); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// 每个结果常量都在 metrics 里预建了零值序列,两边不多不少。
func TestGiftRevokeRelayLabelsArePreregistered(t *testing.T) {
	all := []string{giftRevokeDelivered, giftRevokeDuplicate, giftRevokeNotNeeded, giftRevokeRecipientRemoved, giftRevokeCreditMissing,
		giftRevokeCreditUnknown, giftRevokeConflict, giftRevokeWaitingCredit, giftRevokeReissued, giftRevokeRoleUnverified,
		giftRevokeFull, giftRevokeError, giftRevokeRejected}
	pre := map[string]bool{}
	for _, l := range metrics.GiftRevokeRelayResultLabels() {
		pre[l] = true
	}
	for _, l := range all {
		if !pre[l] {
			t.Errorf("结果 %q 没有在 metrics.GiftRevokeRelayResultLabels 里预建", l)
		}
	}
	if len(pre) != len(all) {
		t.Errorf("预建标签 %v 与结果常量 %v 数目不一致", pre, all)
	}
}

// 第一次发起时计划 = 选中的行里还没发起过撤回的,礼单号升序;摘要与行序无关,换送礼方、换礼单都变。
// 本请求号发起过之后只认它自己的那几行:其间又送出的礼单(40)不进来,重放的计划与第一次相同,一次批准不会多撤。
func TestGiftRevokePlan(t *testing.T) {
	none := uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NONE)
	requested := uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_REQUESTED)
	issued := uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_ISSUED)
	before := []*inboxpb.PlayerInboxGiftLedgerRow{
		{GiftId: 30, RevokeState: none},
		{GiftId: 10, RevokeState: none},
		{GiftId: 20, RevokeState: issued, RevokeRequestId: 555}, // 别的请求发起过
	}
	ids, digest := giftRevokePlan(7, before, nil)
	if !slices.Equal(ids, []uint64{10, 30}) || len(digest) != 64 {
		t.Fatalf("演练计划 = %v %q", ids, digest)
	}
	if _, again := giftRevokePlan(7, []*inboxpb.PlayerInboxGiftLedgerRow{before[1], before[0], before[2]}, nil); again != digest {
		t.Fatal("摘要不该随行序变")
	}
	if _, other := giftRevokePlan(8, before, nil); other == digest {
		t.Fatal("换送礼方摘要应变")
	}
	if _, fewer := giftRevokePlan(7, before[:1], nil); fewer == digest {
		t.Fatal("少一张礼单摘要应变")
	}
	mine := []*inboxpb.PlayerInboxGiftLedgerRow{
		{GiftId: 30, RevokeState: requested, RevokeRequestId: 777},
		{GiftId: 10, RevokeState: issued, RevokeRequestId: 777},
	}
	after := append(slices.Clone(mine), before[2], &inboxpb.PlayerInboxGiftLedgerRow{GiftId: 40, RevokeState: none})
	if replayIDs, replay := giftRevokePlan(7, after, mine); replay != digest || !slices.Equal(replayIDs, []uint64{10, 30}) {
		t.Fatalf("同号重放应得同一计划: %v %q", replayIDs, replay)
	}
	if otherIDs, other := giftRevokePlan(7, after, nil); other == digest || !slices.Equal(otherIDs, []uint64{40}) {
		t.Fatalf("别的请求号只该看到还没发起的 40: %v", otherIDs)
	}
}

// 选中 = 签发时间窗内的(两端都含,止为 0 不设上限);给了礼单号就只在其中选。
func TestSelectGifts(t *testing.T) {
	rows := []*inboxpb.PlayerInboxGiftLedgerRow{{GiftId: 1, CreditIssuedAtMs: 100}, {GiftId: 2, CreditIssuedAtMs: 200}, {GiftId: 3, CreditIssuedAtMs: 300}}
	for _, c := range []struct {
		name string
		p    RevokeGiftsParams
		want []uint64
	}{
		{"不限", RevokeGiftsParams{}, []uint64{1, 2, 3}},
		{"时间窗两端都含", RevokeGiftsParams{IssuedSinceMs: 100, IssuedUntilMs: 200}, []uint64{1, 2}},
		{"只限礼单号", RevokeGiftsParams{GiftIDs: []uint64{3, 9}}, []uint64{3}},
		{"时间窗与礼单号都要满足", RevokeGiftsParams{IssuedSinceMs: 200, GiftIDs: []uint64{1, 3}}, []uint64{3}},
	} {
		var got []uint64
		for _, r := range selectGifts(rows, c.p) {
			got = append(got, r.GetGiftId())
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// 退款、撤回被 scene 拒收才要人工处理:到账被拒收是正常业务(同事务记退款),执行成功、重复确认、和原结局冲突都不算。
func TestRejectedGiftItemLabel(t *testing.T) {
	const finalized = inboxpb.PlayerInboxAckResult_PLAYER_INBOX_ACK_FINALIZED
	const rejected = inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED
	const credit = inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT
	const refund = inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REFUND
	const revoke = inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REVOKE
	cases := []struct {
		name    string
		msgType inboxpb.PlayerInboxMessageType
		result  inboxpb.PlayerInboxAckResult
		state   inboxpb.PlayerInboxItemState
		want    string
	}{
		{"退款被拒收", refund, finalized, rejected, metrics.GiftItemRefund},
		{"撤回被拒收", revoke, finalized, rejected, metrics.GiftItemRevoke},
		{"到账被拒收", credit, finalized, rejected, ""},
		{"撤回已执行", revoke, finalized, inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED, ""},
		{"重复确认不重复计", revoke, inboxpb.PlayerInboxAckResult_PLAYER_INBOX_ACK_ALREADY_SAME, rejected, ""},
		{"与原结局冲突另有告警", revoke, inboxpb.PlayerInboxAckResult_PLAYER_INBOX_ACK_CONFLICT, rejected, ""},
	}
	for _, c := range cases {
		got := rejectedGiftItemLabel(&inboxpb.PlayerInboxAckItem{Result: c.result, State: c.state}, &inboxpb.PlayerInboxItemRow{MsgType: uint32(c.msgType)})
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// 指标标签与 enqueue_total 的 type 同一写法:看板按类型对得上。
	if TypeLabel(refund) != metrics.GiftItemRefund || TypeLabel(revoke) != metrics.GiftItemRevoke {
		t.Errorf("type 标签与 TypeLabel 不一致: %q %q", TypeLabel(refund), TypeLabel(revoke))
	}
}

func TestValidateRevokeGifts(t *testing.T) {
	ok := RevokeGiftsParams{SenderPlayerID: 7, IssuedSinceMs: 1, IssuedUntilMs: 2, ExpectedPlan: "ab", RequestID: 9, Reason: "chargeback #1", Operator: "ops"}
	tooMany := make([]uint64, giftRevokeMaxSelected+1)
	for i := range tooMany {
		tooMany[i] = uint64(i + 1)
	}
	cases := []struct {
		name string
		edit func(*RevokeGiftsParams)
		want uint32
	}{
		{"齐全", func(*RevokeGiftsParams) {}, 0},
		{"上限 0 = 不设", func(p *RevokeGiftsParams) { p.IssuedUntilMs = 0 }, 0},
		{"没有送礼方", func(p *RevokeGiftsParams) { p.SenderPlayerID = 0 }, constants.ErrInvalidParameter},
		{"时间窗倒置", func(p *RevokeGiftsParams) { p.IssuedSinceMs = 3 }, constants.ErrInvalidParameter},
		{"礼单号为 0", func(p *RevokeGiftsParams) { p.GiftIDs = []uint64{5, 0} }, constants.ErrInvalidParameter},
		{"礼单号太多", func(p *RevokeGiftsParams) { p.GiftIDs = tooMany }, constants.ErrInvalidParameter},
		{"发起没带请求号", func(p *RevokeGiftsParams) { p.RequestID = 0 }, constants.ErrInvalidParameter},
		{"发起没带摘要", func(p *RevokeGiftsParams) { p.ExpectedPlan = "" }, constants.ErrInvalidParameter},
		{"发起没带操作人", func(p *RevokeGiftsParams) { p.Operator = "" }, constants.ErrInvalidParameter},
		{"发起没带原因", func(p *RevokeGiftsParams) { p.Reason = "" }, constants.ErrInvalidParameter},
		{"原因超长", func(p *RevokeGiftsParams) { p.Reason = string(make([]byte, constants.MaxReasonBytes+1)) }, constants.ErrTextTooLong},
		{"演练不要请求号、摘要、原因", func(p *RevokeGiftsParams) { *p = RevokeGiftsParams{SenderPlayerID: 7, DryRun: true} }, 0},
	}
	for _, c := range cases {
		p := ok
		c.edit(&p)
		if got := validateRevokeGifts(p); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

// 收件箱没开撤回类型时,发起在碰库之前就拒(Store 零值就够:走不到 SQL)。
func TestRevokeGiftsRefusesWhenRevokeTypeDisabled(t *testing.T) {
	resp, err := (&Store{}).RevokeGifts(context.Background(), RevokeGiftsParams{SenderPlayerID: 7, ExpectedPlan: "ab", RequestID: 9,
		Reason: "chargeback #1", Operator: "ops"})
	if err != nil || resp.GetErrorMessage().GetId() != constants.ErrDisabled || resp.GetNewlyRequested() != 0 {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}
