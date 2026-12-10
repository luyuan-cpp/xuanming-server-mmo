package inbox

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"player_inbox/internal/constants"
	"player_inbox/internal/metrics"

	inboxpb "proto/player_inbox"
	"shared/generated/pb/table"
)

// TestDecideGiftRefundRelay 钉住退款补投每种入箱结局对发件行的处置(fair-monetization-v2-asset-seams.md §2.5 第 2 条):
// 只有收下、送礼方已删除、同号冲突删行;签发早于 now − 7d 且没收据才换签发时刻;其余一律留行重试,意外的业务码打 ERROR。
func TestDecideGiftRefundRelay(t *testing.T) {
	const day = uint64(24 * time.Hour / time.Millisecond)
	now := 100 * day
	tooOld := now - 7*day - 1
	cases := []struct {
		name     string
		res      EnqueueResult
		err      error
		issuedAt uint64
		want     giftRefundDecision
	}{
		{"新建", EnqueueResult{Created: true, Seq: 9}, nil, now, giftRefundDecision{giftRefundDelete, giftRefundDelivered, false}},
		{"DUPLICATE", EnqueueResult{Seq: 9}, nil, now, giftRefundDecision{giftRefundDelete, giftRefundDuplicate, false}},
		{"送礼方已删除", EnqueueResult{Code: constants.ErrRoleRemoved}, nil, now, giftRefundDecision{giftRefundDelete, giftRefundSenderRemoved, false}},
		{"同号冲突", EnqueueResult{Code: constants.ErrIdempotencyConflict}, nil, now, giftRefundDecision{giftRefundDelete, giftRefundConflict, true}},
		{"签发过窗且没收据", EnqueueResult{Code: constants.ErrIssuedOutOfWindow}, nil, tooOld, giftRefundDecision{giftRefundReissue, giftRefundReissued, false}},
		{"签发在未来:时钟差,不换", EnqueueResult{Code: constants.ErrIssuedOutOfWindow}, nil, now + 10*60*1000, giftRefundDecision{giftRefundRetry, giftRefundRejected, true}},
		{"签发刚好在窗口下沿:不换", EnqueueResult{Code: constants.ErrIssuedOutOfWindow}, nil, now - 7*day, giftRefundDecision{giftRefundRetry, giftRefundRejected, true}},
		{"满箱", EnqueueResult{Code: constants.ErrFull}, nil, now, giftRefundDecision{giftRefundRetry, giftRefundFull, false}},
		{"类型没开", EnqueueResult{Code: constants.ErrDisabled}, nil, now, giftRefundDecision{giftRefundRetry, giftRefundRejected, true}},
		{"玩家不存在", EnqueueResult{Code: constants.ErrPlayerNotFound}, nil, now, giftRefundDecision{giftRefundRetry, giftRefundRejected, true}},
		{"冻结", EnqueueResult{}, fmt.Errorf("lock: %w", ErrOriginalRole), now, giftRefundDecision{giftRefundRetry, giftRefundRoleUnverified, false}},
		{"故障", EnqueueResult{}, errors.New("i/o timeout"), now, giftRefundDecision{giftRefundRetry, giftRefundError, false}},
	}
	for _, c := range cases {
		if got := decideGiftRefundRelay(c.res, c.err, c.issuedAt, now); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestGiftRefundBackoffDoublesAndCaps(t *testing.T) {
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second,
		64 * time.Second, 128 * time.Second, 256 * time.Second, 5 * time.Minute, 5 * time.Minute}
	for attempts, w := range want {
		if got := giftRefundBackoff(uint32(attempts)); got != w {
			t.Errorf("attempts=%d: got %v, want %v", attempts, got, w)
		}
	}
	if got := giftRefundBackoff(^uint32(0)); got != giftRefundBackoffCap {
		t.Errorf("移位不能溢出: %v", got)
	}
}

// 已拥有单列原因;其余拒收和作废都是授予不了。只有拒收、作废产生退款,结局未知不退。
func TestGiftRefundReasonAndTrigger(t *testing.T) {
	owned := uint32(table.AppearanceError_kCosmeticGiftTargetAlreadyOwned)
	if got := giftRefundReasonForAck(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED, owned); got != giftRefundReasonAlreadyOwned {
		t.Errorf("已拥有: %s", got)
	}
	if got := giftRefundReasonForAck(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED, owned+1); got != giftRefundReasonGrantRejected {
		t.Errorf("授予被拒: %s", got)
	}
	if got := giftRefundReasonForAck(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED, owned); got != giftRefundReasonGrantRejected {
		t.Errorf("作废跳过不是已拥有: %s", got)
	}
	for state, want := range map[inboxpb.PlayerInboxItemState]bool{
		inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED:         false,
		inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED:        true,
		inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED:          true,
		inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_SETTLED_UNKNOWN: false,
		inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING:         false,
	} {
		if refundsGiftCredit(state) != want {
			t.Errorf("state=%v: refunds=%t", state, !want)
		}
	}
}

// 每个结果常量都在 metrics 里预建了零值序列,两边不多不少。
func TestGiftRefundRelayLabelsArePreregistered(t *testing.T) {
	all := []string{giftRefundDelivered, giftRefundDuplicate, giftRefundSenderRemoved, giftRefundConflict, giftRefundReissued,
		giftRefundRoleUnverified, giftRefundFull, giftRefundError, giftRefundRejected}
	pre := map[string]bool{}
	for _, l := range metrics.GiftRefundRelayResultLabels() {
		pre[l] = true
	}
	for _, l := range all {
		if !pre[l] {
			t.Errorf("结果 %q 没有在 metrics.GiftRefundRelayResultLabels 里预建", l)
		}
	}
	if len(pre) != len(all) {
		t.Errorf("预建标签 %v 与结果常量 %v 数目不一致", pre, all)
	}
}
