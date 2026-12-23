package inbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"player_inbox/internal/constants"
	"player_inbox/internal/metrics"

	"google.golang.org/protobuf/proto"
	inboxpb "proto/player_inbox"
	"shared/generated/pb/table"

	"github.com/zeromicro/go-zero/core/logx"
)

// 好友赠礼退款发件表(事务发件箱,docs/design/fair-monetization-v2-asset-seams.md §2.3 第 4 条、§2.5 第 2 条)。
//
// 退款义务只在两处产生,都和「这条到账终结」在同一个事务里落库:
//   - 消费方确认到账条目为 REJECTED(受赠方已拥有、授予不了)或 VOIDED(作废指令下跳过):Ack;
//   - 删角收尾在墓碑之后作废受赠方还没终结的到账条目:RolePurge。
//
// 一行 = 欠一名送礼方的一笔退款,主键 (shard, sender_player_id, gift_id),shard 按送礼方算。维护领导者上的退款循环
// 把行投进送礼方的收件箱(生产方 INBOX_GIFT_REFUND,请求号 = 礼单号):收下(新建或 DUPLICATE)或送礼方已删除才删行;
// 冻结、满箱、故障按退避重试;签发过了收件箱的时间窗而收件箱没有收据时换成现在的签发时刻,先落行、下一轮按新时刻投。
// 恰好一次靠送礼方收件箱的永久收据:同一礼单号只入箱一次,内容摘要含签发时刻;scene 再按收件箱 seq 只执行一次。
//
// 锁序:这张表的写只在两处。终结到账的事务里,本行排在副本 → 流行 → 条目之后(插入);退款循环的删改是单语句自动提交,
// 不和任何别的行锁同持;入箱走送礼方自己的事务,不持本行锁。加锁读只有送礼方的冻结准备(RolePending),它手里只有送礼方自己的
// 副本行和条目行,记退款的事务从不要这些行。所以不会和本库别的事务成环。
const (
	giftRefundTable   = "player_inbox_gift_refund"
	giftRefundColumns = "`shard`,`sender_player_id`,`gift_id`,`recipient_player_id`,`refund_diamond`,`reason`," +
		"`issued_at_ms`,`next_attempt_ms`,`attempts`,`created_ms`"
	giftRefundPK = "`shard` = ? AND `sender_player_id` = ? AND `gift_id` = ?"

	// 退款载荷里的 reason,送礼方按它说明这笔灵石为什么回来。
	giftRefundReasonAlreadyOwned  = "recipient_already_owned"  // 受赠方已经拥有这件外观 / 这一季手记典藏
	giftRefundReasonGrantRejected = "recipient_grant_rejected" // 受赠方授予不了(标的下架、配表对不上),或这一条被作废跳过
	giftRefundReasonRemoved       = "recipient_removed"        // 受赠方删角时这一条还没终结

	// giftRefundOperator 写进送礼方退款条目的 operator_name。
	giftRefundOperator = "player_inbox"
	// giftRefundPerShardLimit:退款循环每个分片每轮最多投 100 笔(和提醒补发同一口径)。
	giftRefundPerShardLimit = 100
	// 投不进时的退避:2s 起翻倍,5 分钟封顶,不设次数上限(欠的钱不能放弃)。
	giftRefundBackoffBase = 2 * time.Second
	giftRefundBackoffCap  = 5 * time.Minute
)

// gift_refund_relay_total{result} 的取值,与 metrics.GiftRefundRelayResultLabels 逐一对应。
const (
	giftRefundDelivered      = "delivered"       // 新建了送礼方的退款条目
	giftRefundDuplicate      = "duplicate"       // 送礼方收件箱早已收下同一礼单号的退款
	giftRefundSenderRemoved  = "sender_removed"  // 送礼方已删角,无人可退
	giftRefundConflict       = "conflict"        // 同一礼单号下收件箱已有另一份内容:缺陷,删行并打 ERROR
	giftRefundReissued       = "reissued"        // 签发过了时间窗且没有收据:换成现在的签发时刻
	giftRefundRoleUnverified = "role_unverified" // 送礼方冻结(过户、删角准备在途)或归属核不过:重试
	giftRefundFull           = "full"            // 送礼方赠礼域满:重试
	giftRefundError          = "error"           // 故障,结局未知:重试
	giftRefundRejected       = "rejected"        // 意外的业务码(类型没开、载荷不过、玩家不存在、签发时刻在未来):重试并打 ERROR
)

// refundsGiftCredit:到账条目终结成这两种状态时,礼没有落到受赠方身上,要退回送礼方。
// SETTLED_UNKNOWN 不退:消费方说不清有没有授予,结局未知不退款(§2.3 第 3 条)。
func refundsGiftCredit(state inboxpb.PlayerInboxItemState) bool {
	return state == inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED ||
		state == inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED
}

// giftRefundReasonForAck 按消费方的结局给退款原因:拒收原因是「已拥有」的单列,其余都是授予不了。
func giftRefundReasonForAck(state inboxpb.PlayerInboxItemState, outcomeReason uint32) string {
	if state == inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED &&
		outcomeReason == uint32(table.AppearanceError_kCosmeticGiftTargetAlreadyOwned) {
		return giftRefundReasonAlreadyOwned
	}
	return giftRefundReasonGrantRejected
}

// giftRefundOwedTx 在终结一条条目的同一事务里记下欠送礼方的退款。只处理好友赠礼到账,别的类型、没付灵石的赠礼什么也不做。
//
// 载荷入箱时校验过,这里解不开或身份不全说明库里的行坏了:回错误让整个事务回滚,宁可这次确认 / 删角收尾失败重试,
// 也不能把条目终结了却没记退款。同一礼单号只记一行:撞上已有的行(INSERT IGNORE 影响 0 行)说明这张礼单被记过,
// 按已记处理、打 ERROR(正常流程里一个礼单号只有一条到账,只终结一次);送礼方收件箱按礼单号的收据再兜一层,不会退两次。
func giftRefundOwedTx(ctx context.Context, tx *sql.Tx, row *inboxpb.PlayerInboxItemRow, reason string, nowMs uint64) error {
	if row == nil || row.GetMsgType() != uint32(inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT) {
		return nil
	}
	credit := &inboxpb.CosmeticGiftCreditPayload{}
	if err := proto.Unmarshal(row.GetPayload(), credit); err != nil {
		return fmt.Errorf("inbox: decode gift credit player=%d seq=%d: %w", row.GetPlayerId(), row.GetSeq(), err)
	}
	if credit.GetPaidDiamond() == 0 {
		return nil
	}
	sender, giftID := credit.GetSenderPlayerId(), credit.GetGiftId()
	if sender == 0 || giftID == 0 || credit.GetPaidDiamond() > math.MaxInt64 {
		return fmt.Errorf("inbox: gift credit player=%d seq=%d has no sender, no gift id or an amount over int64", row.GetPlayerId(), row.GetSeq())
	}
	res, err := tx.ExecContext(ctx, "INSERT IGNORE INTO "+giftRefundTable+" ("+giftRefundColumns+") VALUES ("+placeholders(10)+")",
		RowShard(sender), sender, giftID, row.GetPlayerId(), credit.GetPaidDiamond(), reason, nowMs, nowMs, uint32(0), nowMs)
	if err != nil {
		return fmt.Errorf("inbox: record gift refund sender=%d gift=%d: %w", sender, giftID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("inbox: record gift refund sender=%d gift=%d: %w", sender, giftID, err)
	}
	if n == 0 {
		logx.WithContext(ctx).Errorf("[player_inbox] Gift refund already recorded for this gift id sender=%d gift=%d recipient=%d seq=%d; "+
			"kept the first record (one credit per gift id is expected; check the gift id source)", sender, giftID, row.GetPlayerId(), row.GetSeq())
	}
	return nil
}

// DueGiftRefunds 读一个分片里到期的退款:next_attempt_ms ≤ nowMs,最早到期的在前,最多 limit 行(走 (shard, next_attempt_ms) 索引)。
func (s *Store) DueGiftRefunds(ctx context.Context, shard uint32, nowMs uint64, limit int) ([]*inboxpb.PlayerInboxGiftRefundRow, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+giftRefundColumns+" FROM "+giftRefundTable+
		" WHERE `shard` = ? AND `next_attempt_ms` <= ? ORDER BY `next_attempt_ms` LIMIT ?", shard, nowMs, limit)
	if err != nil {
		return nil, fmt.Errorf("inbox: scan due gift refunds shard=%d: %w", shard, err)
	}
	defer rows.Close()
	var out []*inboxpb.PlayerInboxGiftRefundRow
	for rows.Next() {
		r, err := scanGiftRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// scanGiftRefund 按 giftRefundColumns 的列序读一行,并断言 shard 按送礼方算(同 scanItem)。
func scanGiftRefund(sc rowScanner) (*inboxpb.PlayerInboxGiftRefundRow, error) {
	r := &inboxpb.PlayerInboxGiftRefundRow{}
	if err := sc.Scan(&r.Shard, &r.SenderPlayerId, &r.GiftId, &r.RecipientPlayerId, &r.RefundDiamond, &r.Reason,
		&r.IssuedAtMs, &r.NextAttemptMs, &r.Attempts, &r.CreatedMs); err != nil {
		return nil, err
	}
	if err := checkRowShard(r.GetShard(), r.GetSenderPlayerId()); err != nil {
		return nil, err
	}
	return r, nil
}

// RelayGiftRefund 把一笔退款投进送礼方的收件箱,再按结局删行、推迟或换签发时刻;返回 gift_refund_relay_total 的 result。
// 投递和落定是两步:落定失败时行原样留着,下一轮再投,收件箱按礼单号回 DUPLICATE,不会多退。
func (s *Store) RelayGiftRefund(ctx context.Context, r *inboxpb.PlayerInboxGiftRefundRow) string {
	// 载荷逐字段由行重建,确定性序列化:同一行每次投的字节相同,内容摘要不变,重投判 DUPLICATE。
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(&inboxpb.CosmeticGiftRefundPayload{
		GiftId: r.GetGiftId(), RecipientPlayerId: r.GetRecipientPlayerId(), RefundDiamond: r.GetRefundDiamond(), Reason: r.GetReason(),
	})
	var res EnqueueResult
	if err == nil {
		res, err = s.Enqueue(ctx, EnqueueParams{
			PlayerID:   r.GetSenderPlayerId(),
			Type:       inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REFUND,
			Producer:   inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_INBOX_GIFT_REFUND,
			RequestID:  r.GetGiftId(),
			IssuedAtMs: r.GetIssuedAtMs(),
			Payload:    payload,
			Operator:   giftRefundOperator,
		}, nil)
	}
	nowMs := s.nowMs()
	d := decideGiftRefundRelay(res, err, r.GetIssuedAtMs(), nowMs)
	metrics.ObserveGiftRefundRelay(d.result)
	log := logx.WithContext(ctx)
	if settleErr := s.settleGiftRefundRelay(ctx, r, d, nowMs); settleErr != nil {
		log.Errorf("[player_inbox] Gift refund relay result=%s but updating the outbox row failed sender=%d gift=%d: %v "+
			"(the row is relayed again next round; the sender inbox answers DUPLICATE)", d.result, r.GetSenderPlayerId(), r.GetGiftId(), settleErr)
	}
	switch {
	case d.alarm:
		log.Errorf("[player_inbox] Gift refund not delivered sender=%d gift=%d recipient=%d refund_diamond=%d result=%s code=%d err=%v; %s",
			r.GetSenderPlayerId(), r.GetGiftId(), r.GetRecipientPlayerId(), r.GetRefundDiamond(), d.result, res.Code, err, giftRefundAdvice(d))
	case d.result == giftRefundError:
		log.Errorf("[player_inbox] Gift refund relay failed sender=%d gift=%d attempts=%d: %v (retried with backoff)",
			r.GetSenderPlayerId(), r.GetGiftId(), r.GetAttempts(), err)
	default:
		log.Infof("[player_inbox] Gift refund relay sender=%d gift=%d recipient=%d refund_diamond=%d reason=%s result=%s attempts=%d",
			r.GetSenderPlayerId(), r.GetGiftId(), r.GetRecipientPlayerId(), r.GetRefundDiamond(), r.GetReason(), d.result, r.GetAttempts())
	}
	return d.result
}

func giftRefundAdvice(d giftRefundDecision) string {
	if d.action == giftRefundDelete {
		return "row dropped: the sender inbox already holds a different refund under this gift id (defect); check both records by hand"
	}
	return "row kept and retried with backoff; check PlayerInbox.EnqueueTypes (must include COSMETIC_GIFT_REFUND) and the clocks"
}

// giftRefundAction 是一次投递之后对发件行的处置。
type giftRefundAction uint8

const (
	giftRefundRetry   giftRefundAction = iota + 1 // 没有结局,或暂时进不去:按退避推迟
	giftRefundDelete                              // 有了终局:收下、送礼方已删除、同号冲突
	giftRefundReissue                             // 签发过了时间窗而收件箱没有收据:换成现在的签发时刻
)

type giftRefundDecision struct {
	action giftRefundAction
	result string
	alarm  bool // 打 ERROR:只可能是缺陷、配置没开或时钟错乱
}

// decideGiftRefundRelay 按入箱结局决定发件行怎么处置(纯函数,单测见 gift_refund_test.go)。
//
// 「已过时间窗」只在签发早于 now − 7 天时换签发时刻:入箱判重排在时间窗之前、收据永久,回它就证明送礼方没收过这张礼单;
// 而且旧时刻从此永远在窗外,不会有另一次按旧时刻的投递再进得去,所以换新时刻不会多退。签发时刻在未来(两边时钟差超过
// 5 分钟)不换,等时钟追上。
func decideGiftRefundRelay(res EnqueueResult, err error, issuedAtMs, nowMs uint64) giftRefundDecision {
	if err != nil {
		if errors.Is(err, ErrOriginalRole) {
			return giftRefundDecision{action: giftRefundRetry, result: giftRefundRoleUnverified}
		}
		return giftRefundDecision{action: giftRefundRetry, result: giftRefundError}
	}
	switch res.Code {
	case 0:
		if res.Created {
			return giftRefundDecision{action: giftRefundDelete, result: giftRefundDelivered}
		}
		return giftRefundDecision{action: giftRefundDelete, result: giftRefundDuplicate}
	case constants.ErrRoleRemoved:
		return giftRefundDecision{action: giftRefundDelete, result: giftRefundSenderRemoved}
	case constants.ErrIdempotencyConflict:
		return giftRefundDecision{action: giftRefundDelete, result: giftRefundConflict, alarm: true}
	case constants.ErrIssuedOutOfWindow:
		if past := uint64(constants.IssuedAtMaxPast.Milliseconds()); nowMs >= past && issuedAtMs < nowMs-past {
			return giftRefundDecision{action: giftRefundReissue, result: giftRefundReissued}
		}
		return giftRefundDecision{action: giftRefundRetry, result: giftRefundRejected, alarm: true}
	case constants.ErrFull:
		return giftRefundDecision{action: giftRefundRetry, result: giftRefundFull}
	default:
		return giftRefundDecision{action: giftRefundRetry, result: giftRefundRejected, alarm: true}
	}
}

// giftRefundBackoff 是第 attempts 次投不进之后的等待:2s 起翻倍,5 分钟封顶。
func giftRefundBackoff(attempts uint32) time.Duration {
	if attempts >= 8 { // 2s << 8 已超过封顶,也挡住移位溢出
		return giftRefundBackoffCap
	}
	return min(giftRefundBackoffBase<<attempts, giftRefundBackoffCap)
}

// settleGiftRefundRelay 落定一次投递:三种写都带读出时的 issued_at_ms 作条件,推迟另带 next_attempt_ms,
// 和别的副本(换届前后的旧领导者)同时处理同一行时只有一方生效,另一方影响 0 行,无害。
func (s *Store) settleGiftRefundRelay(ctx context.Context, r *inboxpb.PlayerInboxGiftRefundRow, d giftRefundDecision, nowMs uint64) error {
	shard, sender, giftID, issuedAt := r.GetShard(), r.GetSenderPlayerId(), r.GetGiftId(), r.GetIssuedAtMs()
	var err error
	switch d.action {
	case giftRefundDelete:
		_, err = s.db.ExecContext(ctx, "DELETE FROM "+giftRefundTable+" WHERE "+giftRefundPK+" AND `issued_at_ms` = ?",
			shard, sender, giftID, issuedAt)
	case giftRefundReissue:
		// 先落新时刻、下一轮才按新时刻投:先投后落的话,进程在两步之间退出,行里还是旧时刻,对方却已按新时刻收下,
		// 之后按旧时刻重投永远在窗外,这一行就再也删不掉。
		_, err = s.db.ExecContext(ctx, "UPDATE "+giftRefundTable+" SET `issued_at_ms` = ?, `next_attempt_ms` = ?, `attempts` = 0 WHERE "+
			giftRefundPK+" AND `issued_at_ms` = ?", nowMs, nowMs, shard, sender, giftID, issuedAt)
	default:
		next := nowMs + uint64(giftRefundBackoff(r.GetAttempts()).Milliseconds())
		_, err = s.db.ExecContext(ctx, "UPDATE "+giftRefundTable+" SET `next_attempt_ms` = ?, `attempts` = `attempts` + 1 WHERE "+
			giftRefundPK+" AND `issued_at_ms` = ? AND `next_attempt_ms` = ?", next, shard, sender, giftID, issuedAt, r.GetNextAttemptMs())
	}
	return err
}
