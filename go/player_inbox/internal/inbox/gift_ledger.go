package inbox

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"player_inbox/internal/constants"
	"player_inbox/internal/metrics"

	"google.golang.org/protobuf/proto"
	inboxpb "proto/player_inbox"
	"shared/assetop"

	"github.com/zeromicro/go-zero/core/logx"
)

// 好友赠礼台账与渠道拒付撤回(docs/design/fair-monetization-v2-asset-seams.md §7)。
//
// 台账一行 = 一张已入受赠方收件箱的付费赠礼。到账入箱新建条目的同一事务里 INSERT IGNORE(giftLedgerRecordTx),
// 主键 (shard, sender_player_id, gift_id),shard 按送礼方算,供付款被撤销之后按送礼方找礼单。行长期保留。
//
// 撤回分三段:
//   - 运维发起(RevokeGifts):先演练列出礼单、算计划摘要;发起时在一个事务里锁住这名送礼方的台账行、重算摘要,
//     对得上才把计划内的行改成 REQUESTED。同一请求号重放只认它第一次发起的那几行;
//   - 撤回循环(维护领导者上的 DueGiftRevokes / RelayGiftRevoke):读到账条目,收下了(APPLIED)才把撤回投进受赠方的收件箱
//     (生产方 INBOX_GIFT_REVOKE,请求号 = 礼单号);被拒收或作废的礼已经退款,不用撤;结局未知、收据缺失转人工;
//   - 受赠方 scene 执行撤回(PlayerAppearanceSystem::ApplyCosmeticGiftRevoke)。它拒收时台账仍是「已投出」、没有下一步会补上,
//     Ack 那一刻报 ERROR 并计数(store_consume.go 的 reportRejectedGiftItems)。
//
// 不作废还没执行的到账:作废会按「礼没送到」给送礼方退款,钱退回付款被撤销的账号(§7.4)。
//
// 锁序:台账行的插入排在到账事务的副本 → 流行 → 条目之后(新行);发起只锁一名送礼方的台账行;撤回循环的落定是单语句自动提交,
// 入箱走受赠方自己的事务、不持台账行锁。所以不会和本库别的事务成环。
const (
	giftLedgerTable   = "player_inbox_gift_ledger"
	giftLedgerColumns = "`shard`,`sender_player_id`,`gift_id`,`recipient_player_id`,`target_kind`,`target_id_u32`,`target_id_str`," +
		"`paid_diamond`,`credit_issued_at_ms`,`credited_ms`,`revoke_state`,`revoke_request_id`,`revoke_reason`,`revoke_operator`," +
		"`revoke_approver`,`revoke_peer_addr`,`revoke_requested_ms`,`revoke_issued_at_ms`,`revoke_due_ms`,`revoke_attempts`,`revoke_settled_ms`"
	giftLedgerPK = "`shard` = ? AND `sender_player_id` = ? AND `gift_id` = ?"

	// giftRevokeReasonPaymentReversed 是撤回载荷的 reason:送礼方的付款被支付渠道撤销。进内容摘要,已用过的取值不改。
	giftRevokeReasonPaymentReversed = "payment_reversed"
	// giftRevokeMaxSelected:一次至多选 200 张礼单。每人每周送礼有次数上限,正常的时间窗远到不了这个数。
	giftRevokeMaxSelected = 200
	// giftRevokePerShardLimit:撤回循环每片每轮至多处理 100 行(与退款循环同一口径)。
	giftRevokePerShardLimit = 100
	// giftRevokePlanDomain 是计划摘要的固定前缀;改算法就换版本号,旧摘要自然对不上。
	giftRevokePlanDomain = "player_inbox.gift_revoke_plan.v1"
)

// gift_revoke_relay_total{result} 的取值,与 metrics.GiftRevokeRelayResultLabels 逐一对应。
const (
	giftRevokeDelivered        = "delivered"         // 新建了受赠方的撤回条目
	giftRevokeDuplicate        = "duplicate"         // 受赠方收件箱早已收下同一礼单号的撤回
	giftRevokeNotNeeded        = "not_needed"        // 到账被拒收或作废:礼没到他手里,已退款给送礼方
	giftRevokeRecipientRemoved = "recipient_removed" // 受赠方已注销,外观随账号删了
	giftRevokeCreditMissing    = "credit_missing"    // 台账有、到账收据没有:转人工
	giftRevokeCreditUnknown    = "credit_unknown"    // 到账结局未知(SETTLED_UNKNOWN 或本版本不认识的状态):转人工
	giftRevokeConflict         = "conflict"          // 同一礼单号下受赠方收件箱已有另一份撤回:缺陷,转人工
	giftRevokeWaitingCredit    = "waiting_credit"    // 到账还没执行(受赠方没上线):重试
	giftRevokeReissued         = "reissued"          // 签发过了时间窗且没有收据:换成现在的签发时刻
	giftRevokeRoleUnverified   = "role_unverified"   // 受赠方冻结(过户、删角准备在途)或归属核不过:重试
	giftRevokeFull             = "full"              // 受赠方赠礼域满:重试
	giftRevokeError            = "error"             // 故障,结局未知:重试
	giftRevokeRejected         = "rejected"          // 意外的业务码(类型没开、签发时刻在未来):重试并打 ERROR
)

// giftLedgerRecordTx 在新建到账条目的同一事务里记一行台账(EnqueueCosmeticGiftCredit 交给 Enqueue 的 inTx 钩子)。
// credit 已过类型规格校验。没付灵石的赠礼不记:撤回是给付款被撤销准备的(与 giftRefundOwedTx 同一口径)。
// 钩子在事务重跑时会被再调,INSERT IGNORE 可重跑。撞上已有的行(影响 0 行)只可能是同一礼单号到了另一名受赠方:
// 保留第一行、打 ERROR,不回滚这次到账 —— 到账按 (受赠方, SCENE, 礼单号) 判重没有错,缺陷在礼单号的来源。
func giftLedgerRecordTx(ctx context.Context, tx *sql.Tx, recipient uint64, credit *inboxpb.CosmeticGiftCreditPayload, issuedAtMs, nowMs uint64) error {
	if credit.GetPaidDiamond() == 0 {
		return nil
	}
	sender, giftID := credit.GetSenderPlayerId(), credit.GetGiftId()
	res, err := tx.ExecContext(ctx, "INSERT IGNORE INTO "+giftLedgerTable+" ("+giftLedgerColumns+") VALUES ("+placeholders(21)+")",
		RowShard(sender), sender, giftID, recipient, credit.GetTargetKind(), credit.GetTargetIdU32(), credit.GetTargetIdStr(),
		credit.GetPaidDiamond(), issuedAtMs, nowMs,
		uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NONE), uint64(0), "", "", "", "",
		uint64(0), uint64(0), uint64(0), uint32(0), uint64(0))
	if err != nil {
		return fmt.Errorf("inbox: record gift ledger sender=%d gift=%d: %w", sender, giftID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("inbox: record gift ledger sender=%d gift=%d: %w", sender, giftID, err)
	}
	if n == 0 {
		logx.WithContext(ctx).Errorf("[player_inbox] Gift ledger already holds this gift id sender=%d gift=%d recipient=%d; kept the first row "+
			"(one credit per gift id is expected; check the gift id source)", sender, giftID, recipient)
	}
	return nil
}

// scanGiftLedger 按 giftLedgerColumns 的列序读一行,并断言 shard 按送礼方算(同 scanItem)。
func scanGiftLedger(sc rowScanner) (*inboxpb.PlayerInboxGiftLedgerRow, error) {
	r := &inboxpb.PlayerInboxGiftLedgerRow{}
	if err := sc.Scan(&r.Shard, &r.SenderPlayerId, &r.GiftId, &r.RecipientPlayerId, &r.TargetKind, &r.TargetIdU32, &r.TargetIdStr,
		&r.PaidDiamond, &r.CreditIssuedAtMs, &r.CreditedMs, &r.RevokeState, &r.RevokeRequestId, &r.RevokeReason, &r.RevokeOperator,
		&r.RevokeApprover, &r.RevokePeerAddr, &r.RevokeRequestedMs, &r.RevokeIssuedAtMs, &r.RevokeDueMs, &r.RevokeAttempts,
		&r.RevokeSettledMs); err != nil {
		return nil, err
	}
	if err := checkRowShard(r.GetShard(), r.GetSenderPlayerId()); err != nil {
		return nil, err
	}
	return r, nil
}

func scanGiftLedgerRows(rows *sql.Rows) ([]*inboxpb.PlayerInboxGiftLedgerRow, error) {
	defer rows.Close()
	var out []*inboxpb.PlayerInboxGiftLedgerRow
	for rows.Next() {
		r, err := scanGiftLedger(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ── 运维发起 ─────────────────────────────────────────────────────────────

// RevokeGiftsParams 是一次 RevokeCosmeticGifts。口令与双人复核批准记录由运维面在调用之前核过(发起才要)。
type RevokeGiftsParams struct {
	SenderPlayerID uint64
	IssuedSinceMs  uint64
	IssuedUntilMs  uint64 // 0 = 不设上限
	GiftIDs        []uint64
	DryRun         bool
	ExpectedPlan   string // 发起必填:演练回的计划摘要
	RequestID      uint64 // 发起必填:= 批准号
	Reason         string
	Operator       string
	Approver       string // 批准人;空 = 不带批准记录受理(AdminAllowUnapproved)
	PeerAddr       string
}

// validateRevokeGifts 是与库无关的参数校验,回 tip 码(0 = 通过)。
func validateRevokeGifts(p RevokeGiftsParams) uint32 {
	if p.SenderPlayerID == 0 || (p.IssuedUntilMs != 0 && p.IssuedUntilMs < p.IssuedSinceMs) || len(p.GiftIDs) > giftRevokeMaxSelected ||
		slices.Contains(p.GiftIDs, 0) {
		return constants.ErrInvalidParameter
	}
	if p.DryRun {
		return 0
	}
	if p.RequestID == 0 || p.ExpectedPlan == "" {
		return constants.ErrInvalidParameter
	}
	if code := ValidateText(p.Operator, constants.MaxOperatorBytes, true); code != 0 {
		return code
	}
	return ValidateText(p.Reason, constants.MaxReasonBytes, true)
}

// giftLedgerOfSender 读这名送礼方的全部台账行,按礼单号升序。只扫主键前缀,行数由每周送礼次数压着(一年几百行)。
// forUpdate 时在事务里全部锁住,不只锁要撤的那几行:同一请求号的两次并发发起,哪怕选的礼单不同,也在这里排队,
// 后到的那次读得到先提交的结果。
func giftLedgerOfSender(ctx context.Context, q sqlRunner, sender uint64, forUpdate bool) ([]*inboxpb.PlayerInboxGiftLedgerRow, error) {
	query := "SELECT " + giftLedgerColumns + " FROM " + giftLedgerTable + " WHERE `shard` = ? AND `sender_player_id` = ? ORDER BY `gift_id`"
	if forUpdate {
		query += " FOR UPDATE"
	}
	rows, err := q.QueryContext(ctx, query, RowShard(sender), sender)
	if err != nil {
		return nil, fmt.Errorf("inbox: read gift ledger sender=%d: %w", sender, err)
	}
	return scanGiftLedgerRows(rows)
}

// selectGifts 挑出签发时间窗内的台账行(两端都含,止为 0 表示不设上限);给了礼单号就只在其中选。
func selectGifts(rows []*inboxpb.PlayerInboxGiftLedgerRow, p RevokeGiftsParams) []*inboxpb.PlayerInboxGiftLedgerRow {
	var selected []*inboxpb.PlayerInboxGiftLedgerRow
	for _, r := range rows {
		issued := r.GetCreditIssuedAtMs()
		if issued >= p.IssuedSinceMs && (p.IssuedUntilMs == 0 || issued <= p.IssuedUntilMs) &&
			(len(p.GiftIDs) == 0 || slices.Contains(p.GiftIDs, r.GetGiftId())) {
			selected = append(selected, r)
		}
	}
	return selected
}

// giftRevokePlan 算计划。requested 是本请求号已经发起过的行:非空时计划就是这几行,一张不多、一张不少;
// 为空(第一次发起、演练)时是选中的行里还没发起过撤回的。这样第一次发起之后又送出的礼单进不了旧请求号:
// 重放的计划不变,一次批准也不会多撤。回升序的礼单号与十六进制 sha256 摘要(固定前缀 ‖ 送礼方 ‖ 各礼单号,都按大端 8 字节)。
func giftRevokePlan(sender uint64, selected, requested []*inboxpb.PlayerInboxGiftLedgerRow) ([]uint64, string) {
	ids := make([]uint64, 0, len(selected))
	for _, r := range requested {
		ids = append(ids, r.GetGiftId())
	}
	if len(requested) == 0 {
		for _, r := range selected {
			if r.GetRevokeState() == uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NONE) {
				ids = append(ids, r.GetGiftId())
			}
		}
	}
	slices.Sort(ids)
	h := sha256.New()
	h.Write([]byte(giftRevokePlanDomain))
	var word [8]byte
	binary.BigEndian.PutUint64(word[:], sender)
	h.Write(word[:])
	for _, id := range ids {
		binary.BigEndian.PutUint64(word[:], id)
		h.Write(word[:])
	}
	return ids, hex.EncodeToString(h.Sum(nil))
}

// RevokeGifts 是 RevokeCosmeticGifts 的存储部分(设计 §7.3)。业务结局放在 error_message;库故障返回 error。
//   - 演练:普通读,回选中礼单的视图(配上到账条目与撤回条目此刻的状态)、计划与摘要,不写;不看请求号。
//   - 发起:收件箱没开 COSMETIC_GIFT_REVOKE 就拒(一行不写);在一个事务里锁住这名送礼方的台账行、重算计划,摘要对不上回
//     kPlayerInboxItemStateConflict 并附上新算的计划,一张可撤的都没有回 kInvalidParameter;对得上就把计划内的行改成 REQUESTED。
//     撤回签发时刻与到期时刻取现在:撤回循环下一轮就处理。
//   - 同一请求号重放:计划恒是它第一次发起的那几行。摘要对得上回成功、一行不改;对不上(拿同一张批准去撤别的礼单)回冲突。
func (s *Store) RevokeGifts(ctx context.Context, p RevokeGiftsParams) (*inboxpb.RevokeCosmeticGiftsResponse, error) {
	resp := &inboxpb.RevokeCosmeticGiftsResponse{}
	if code := validateRevokeGifts(p); code != 0 {
		resp.ErrorMessage = tipOf(code)
		return resp, nil
	}
	if p.DryRun {
		rows, err := giftLedgerOfSender(ctx, s.db, p.SenderPlayerID, false)
		if err != nil {
			return nil, err
		}
		selected := selectGifts(rows, p)
		if len(selected) > giftRevokeMaxSelected {
			resp.ErrorMessage = tipOf(constants.ErrInvalidParameter)
			return resp, nil
		}
		views, err := s.giftViews(ctx, selected)
		if err != nil {
			return nil, err
		}
		resp.Gifts = views
		resp.PlannedGiftIds, resp.PlanDigest = giftRevokePlan(p.SenderPlayerID, selected, nil)
		return resp, nil
	}
	if _, ok := s.allowed[inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REVOKE]; !ok {
		resp.ErrorMessage = tipOf(constants.ErrDisabled)
		return resp, nil
	}
	var code, newly uint32
	var planned []uint64
	var digest string
	err := assetop.WithTxRetryConfig(ctx, s.db, s.txCfg, func(tx *sql.Tx) error {
		code, newly, planned, digest = 0, 0, nil, "" // 可重跑:上一轮的结果作废
		rows, err := giftLedgerOfSender(ctx, tx, p.SenderPlayerID, true)
		if err != nil {
			return err
		}
		// 本请求号已经发起过的行:不看时间窗、礼单筛选和张数上限,重放要回到第一次定下的那份计划。
		var requested []*inboxpb.PlayerInboxGiftLedgerRow
		for _, r := range rows {
			if r.GetRevokeRequestId() == p.RequestID {
				requested = append(requested, r)
			}
		}
		selected := selectGifts(rows, p)
		if len(requested) == 0 && len(selected) > giftRevokeMaxSelected {
			code = constants.ErrInvalidParameter
			return nil
		}
		planned, digest = giftRevokePlan(p.SenderPlayerID, selected, requested)
		if digest != p.ExpectedPlan {
			code = constants.ErrItemStateConflict
			return nil
		}
		if len(requested) != 0 {
			return nil // 重放:这份计划早就发起过,回成功、一行不改
		}
		if len(planned) == 0 {
			// 空计划留不下任何行,以后同号重放认不出它来过,结果就会随新送出的礼单变。
			code = constants.ErrInvalidParameter
			return nil
		}
		nowMs := s.nowMs()
		for _, r := range selected {
			if r.GetRevokeState() != uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NONE) {
				continue
			}
			upd, err := tx.ExecContext(ctx, "UPDATE "+giftLedgerTable+" SET `revoke_state` = ?, `revoke_request_id` = ?, `revoke_reason` = ?, "+
				"`revoke_operator` = ?, `revoke_approver` = ?, `revoke_peer_addr` = ?, `revoke_requested_ms` = ?, `revoke_issued_at_ms` = ?, "+
				"`revoke_due_ms` = ?, `revoke_attempts` = 0, `revoke_settled_ms` = 0 WHERE "+giftLedgerPK+" AND `revoke_state` = ?",
				uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_REQUESTED), p.RequestID, p.Reason, p.Operator, p.Approver,
				p.PeerAddr, nowMs, nowMs, nowMs, r.GetShard(), r.GetSenderPlayerId(), r.GetGiftId(),
				uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NONE))
			if err != nil {
				return fmt.Errorf("inbox: request gift revoke sender=%d gift=%d: %w", r.GetSenderPlayerId(), r.GetGiftId(), err)
			}
			// 行在本事务里锁着,读出来是 NONE,改不中只可能是缺陷:回错误让整批回滚,不留半批。
			if err := requireOneRow(upd, "request gift revoke"); err != nil {
				return err
			}
			newly++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	resp.PlannedGiftIds, resp.PlanDigest = planned, digest
	if code != 0 {
		resp.ErrorMessage = tipOf(code)
		return resp, nil
	}
	resp.NewlyRequested = newly
	logx.WithContext(ctx).Infof("[player_inbox] Gift revoke requested sender=%d request_id=%d planned=%d newly_requested=%d operator=%q approver=%q peer=%s",
		p.SenderPlayerID, p.RequestID, len(planned), newly, p.Operator, p.Approver, p.PeerAddr)
	return resp, nil
}

// giftViews 给演练选中的行配上到账条目与撤回条目此刻的状态(事务外的普通读,只供运维查看)。
func (s *Store) giftViews(ctx context.Context, rows []*inboxpb.PlayerInboxGiftLedgerRow) ([]*inboxpb.PlayerInboxCosmeticGiftView, error) {
	views := make([]*inboxpb.PlayerInboxCosmeticGiftView, 0, len(rows))
	for _, r := range rows {
		v := &inboxpb.PlayerInboxCosmeticGiftView{
			GiftId: r.GetGiftId(), RecipientPlayerId: r.GetRecipientPlayerId(), TargetKind: r.GetTargetKind(),
			TargetIdU32: r.GetTargetIdU32(), TargetIdStr: r.GetTargetIdStr(), PaidDiamond: r.GetPaidDiamond(),
			CreditIssuedAtMs: r.GetCreditIssuedAtMs(), CreditedMs: r.GetCreditedMs(),
			RevokeState: inboxpb.PlayerInboxGiftRevokeState(r.GetRevokeState()), RevokeRequestId: r.GetRevokeRequestId(),
			RevokeRequestedMs: r.GetRevokeRequestedMs(), RevokeOperator: r.GetRevokeOperator(), RevokeReason: r.GetRevokeReason(),
		}
		recipient := r.GetRecipientPlayerId()
		credit, err := readItemByRequest(ctx, s.db, RowShard(recipient), recipient,
			inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_SCENE, r.GetGiftId())
		if err != nil {
			return nil, err
		}
		if credit != nil {
			v.CreditState = inboxpb.PlayerInboxItemState(credit.GetState())
		}
		if r.GetRevokeState() == uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_ISSUED) {
			revoke, err := readItemByRequest(ctx, s.db, RowShard(recipient), recipient,
				inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_INBOX_GIFT_REVOKE, r.GetGiftId())
			if err != nil {
				return nil, err
			}
			if revoke != nil {
				v.RevokeItemState = inboxpb.PlayerInboxItemState(revoke.GetState())
			}
		}
		views = append(views, v)
	}
	return views, nil
}

// ── 撤回循环 ─────────────────────────────────────────────────────────────

// DueGiftRevokes 读一个分片里到期的撤回:0 < revoke_due_ms ≤ nowMs,最早到期的在前,最多 limit 行(走 (shard, revoke_due_ms) 索引)。
// 到期时刻只在 REQUESTED 时非 0,所以读到的都是还在撤回中的行。
func (s *Store) DueGiftRevokes(ctx context.Context, shard uint32, nowMs uint64, limit int) ([]*inboxpb.PlayerInboxGiftLedgerRow, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+giftLedgerColumns+" FROM "+giftLedgerTable+
		" WHERE `shard` = ? AND `revoke_due_ms` > 0 AND `revoke_due_ms` <= ? ORDER BY `revoke_due_ms` LIMIT ?", shard, nowMs, limit)
	if err != nil {
		return nil, fmt.Errorf("inbox: scan due gift revokes shard=%d: %w", shard, err)
	}
	return scanGiftLedgerRows(rows)
}

// RelayGiftRevoke 处理一行已发起的撤回:读到账条目的终局,收下了才把撤回投进受赠方的收件箱,再按结局落定这一行;
// 返回 gift_revoke_relay_total 的 result。投递与落定是两步:落定失败时行原样留着,下一轮重来,收件箱按礼单号回 DUPLICATE。
func (s *Store) RelayGiftRevoke(ctx context.Context, r *inboxpb.PlayerInboxGiftLedgerRow) string {
	recipient := r.GetRecipientPlayerId()
	credit, err := readItemByRequest(ctx, s.db, RowShard(recipient), recipient,
		inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_SCENE, r.GetGiftId())
	d, proceed := decideGiftRevokeCredit(credit, err)
	var res EnqueueResult
	if proceed {
		// 载荷逐字段由行重建,确定性序列化:同一行每次投的字节相同,内容摘要不变,重投判 DUPLICATE。
		var payload []byte
		payload, err = proto.MarshalOptions{Deterministic: true}.Marshal(&inboxpb.CosmeticGiftRevokePayload{
			GiftId: r.GetGiftId(), SenderPlayerId: r.GetSenderPlayerId(), TargetKind: r.GetTargetKind(),
			TargetIdU32: r.GetTargetIdU32(), TargetIdStr: r.GetTargetIdStr(), Reason: giftRevokeReasonPaymentReversed,
		})
		if err == nil {
			res, err = s.Enqueue(ctx, EnqueueParams{
				PlayerID:   recipient,
				Type:       inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REVOKE,
				Producer:   inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_INBOX_GIFT_REVOKE,
				RequestID:  r.GetGiftId(),
				IssuedAtMs: r.GetRevokeIssuedAtMs(),
				Payload:    payload,
				Operator:   r.GetRevokeOperator(),
				Note:       r.GetRevokeReason(),
			}, nil)
		}
	}
	nowMs := s.nowMs()
	if proceed {
		d = decideGiftRevokeRelay(res, err, r.GetRevokeIssuedAtMs(), nowMs)
	}
	metrics.ObserveGiftRevokeRelay(d.result)
	log := logx.WithContext(ctx)
	if settleErr := s.settleGiftRevoke(ctx, r, d, nowMs); settleErr != nil {
		log.Errorf("[player_inbox] Gift revoke result=%s but updating the ledger row failed sender=%d gift=%d: %v "+
			"(the row is processed again next round; the recipient inbox answers DUPLICATE)", d.result, r.GetSenderPlayerId(), r.GetGiftId(), settleErr)
	}
	switch {
	case d.alarm:
		log.Errorf("[player_inbox] Gift revoke needs attention sender=%d gift=%d recipient=%d request_id=%d result=%s code=%d err=%v; %s",
			r.GetSenderPlayerId(), r.GetGiftId(), recipient, r.GetRevokeRequestId(), d.result, res.Code, err, giftRevokeAdvice(d))
	case d.result == giftRevokeError:
		log.Errorf("[player_inbox] Gift revoke relay failed sender=%d gift=%d attempts=%d: %v (retried with backoff)",
			r.GetSenderPlayerId(), r.GetGiftId(), r.GetRevokeAttempts(), err)
	case d.result == giftRevokeWaitingCredit && r.GetRevokeAttempts() > 0:
		// 受赠方长期不上线时每 5 分钟轮到一次;只记第一次等待,之后看指标。
	default:
		log.Infof("[player_inbox] Gift revoke relay sender=%d gift=%d recipient=%d request_id=%d result=%s attempts=%d",
			r.GetSenderPlayerId(), r.GetGiftId(), recipient, r.GetRevokeRequestId(), d.result, r.GetRevokeAttempts())
	}
	return d.result
}

func giftRevokeAdvice(d giftRevokeDecision) string {
	if d.action == giftRevokeSettle {
		return "row moved to manual handling; check the credit and revoke items of this gift by hand (runbook: friend gift revoke)"
	}
	return "row kept and retried with backoff; check PlayerInbox.EnqueueTypes (must include COSMETIC_GIFT_REVOKE) and the clocks"
}

// giftRevokeAction 是处理一行之后对它的处置。
type giftRevokeAction uint8

const (
	giftRevokeRetry   giftRevokeAction = iota + 1 // 没有结局,或暂时进不去:按退避推迟
	giftRevokeSettle                              // 离开 REQUESTED,落到 decision.state
	giftRevokeReissue                             // 签发过了时间窗而收件箱没有收据:换成现在的签发时刻
)

type giftRevokeDecision struct {
	action giftRevokeAction
	state  inboxpb.PlayerInboxGiftRevokeState // action == giftRevokeSettle 时的去处
	result string
	alarm  bool // 打 ERROR:转人工,或只可能是配置没开、时钟错乱
}

func settleRevoke(state inboxpb.PlayerInboxGiftRevokeState, result string, alarm bool) giftRevokeDecision {
	return giftRevokeDecision{action: giftRevokeSettle, state: state, result: result, alarm: alarm}
}

// decideGiftRevokeCredit 按到账条目决定这一行接下来做什么(纯函数,单测见 gift_ledger_test.go)。proceed 为 true:到账已收下,投撤回。
// 只撤收下了的礼:还没执行的到账若之后因「已拥有」被拒收,先投的撤回会清掉受赠方本来就有的那件。
func decideGiftRevokeCredit(credit *inboxpb.PlayerInboxItemRow, readErr error) (giftRevokeDecision, bool) {
	if readErr != nil {
		return giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeError}, false
	}
	if credit == nil || credit.GetMsgType() != uint32(inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT) {
		// 台账与到账同一事务写,收据又永久:缺了只可能是库被动过或缺陷。
		return settleRevoke(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_MANUAL, giftRevokeCreditMissing, true), false
	}
	switch inboxpb.PlayerInboxItemState(credit.GetState()) {
	case inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED:
		return giftRevokeDecision{}, true
	case inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING:
		return giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeWaitingCredit}, false
	case inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED, inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED:
		// 终结那一刻已同事务记下退款(giftRefundOwedTx),礼没落到受赠方身上。
		return settleRevoke(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NOT_NEEDED, giftRevokeNotNeeded, false), false
	default:
		// SETTLED_UNKNOWN:消费方说不清有没有授予。本版本不认识的状态同样说不清。
		return settleRevoke(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_MANUAL, giftRevokeCreditUnknown, true), false
	}
}

// decideGiftRevokeRelay 按撤回的入箱结局决定这一行怎么落定(纯函数,单测见 gift_ledger_test.go)。规则与 decideGiftRefundRelay 相同:
// 「已过时间窗」只在签发早于 now − 7 天时换签发时刻 —— 入箱判重排在时间窗之前、收据永久,回它就证明受赠方没收过这张撤回。
func decideGiftRevokeRelay(res EnqueueResult, err error, issuedAtMs, nowMs uint64) giftRevokeDecision {
	if err != nil {
		if errors.Is(err, ErrOriginalRole) {
			return giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeRoleUnverified}
		}
		return giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeError}
	}
	switch res.Code {
	case 0:
		if res.Created {
			return settleRevoke(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_ISSUED, giftRevokeDelivered, false)
		}
		return settleRevoke(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_ISSUED, giftRevokeDuplicate, false)
	case constants.ErrRoleRemoved:
		return settleRevoke(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_NOT_NEEDED, giftRevokeRecipientRemoved, false)
	case constants.ErrIdempotencyConflict:
		return settleRevoke(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_MANUAL, giftRevokeConflict, true)
	case constants.ErrIssuedOutOfWindow:
		if past := uint64(constants.IssuedAtMaxPast.Milliseconds()); nowMs >= past && issuedAtMs < nowMs-past {
			return giftRevokeDecision{action: giftRevokeReissue, result: giftRevokeReissued}
		}
		return giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeRejected, alarm: true}
	case constants.ErrFull:
		return giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeFull}
	default:
		return giftRevokeDecision{action: giftRevokeRetry, result: giftRevokeRejected, alarm: true}
	}
}

// settleGiftRevoke 落定一次处理。三种写都要求行还是 REQUESTED、请求号与签发时刻与读出时相同,推迟另带 revoke_due_ms:
// 与别的副本(换届前后的旧领导者)同时处理同一行时只有一方生效,另一方影响 0 行,无害。
func (s *Store) settleGiftRevoke(ctx context.Context, r *inboxpb.PlayerInboxGiftLedgerRow, d giftRevokeDecision, nowMs uint64) error {
	requested := uint32(inboxpb.PlayerInboxGiftRevokeState_PLAYER_INBOX_GIFT_REVOKE_REQUESTED)
	where := giftLedgerPK + " AND `revoke_state` = ? AND `revoke_request_id` = ? AND `revoke_issued_at_ms` = ?"
	args := []any{r.GetShard(), r.GetSenderPlayerId(), r.GetGiftId(), requested, r.GetRevokeRequestId(), r.GetRevokeIssuedAtMs()}
	var err error
	switch d.action {
	case giftRevokeSettle:
		_, err = s.db.ExecContext(ctx, "UPDATE "+giftLedgerTable+" SET `revoke_state` = ?, `revoke_due_ms` = 0, `revoke_settled_ms` = ? WHERE "+where,
			append([]any{uint32(d.state), nowMs}, args...)...)
	case giftRevokeReissue:
		// 先落新时刻、下一轮才按新时刻投(理由同 settleGiftRefundRelay)。
		_, err = s.db.ExecContext(ctx, "UPDATE "+giftLedgerTable+" SET `revoke_issued_at_ms` = ?, `revoke_due_ms` = ?, `revoke_attempts` = 0 WHERE "+where,
			append([]any{nowMs, nowMs}, args...)...)
	default:
		next := nowMs + uint64(giftRefundBackoff(r.GetRevokeAttempts()).Milliseconds())
		_, err = s.db.ExecContext(ctx, "UPDATE "+giftLedgerTable+" SET `revoke_due_ms` = ?, `revoke_attempts` = `revoke_attempts` + 1 WHERE "+
			where+" AND `revoke_due_ms` = ?", append(append([]any{next}, args...), r.GetRevokeDueMs())...)
	}
	return err
}
