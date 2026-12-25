package inbox

import (
	"context"
	"database/sql"
	"fmt"

	"player_inbox/internal/constants"
	"player_inbox/internal/metrics"

	base "proto/common/base"
	dspb "proto/data_service"
	inboxpb "proto/player_inbox"

	"github.com/zeromicro/go-zero/core/logx"
)

const (
	// ackLabelSettledUnknown:以 UNKNOWN 收尾为 SETTLED_UNKNOWN 的那一类 FINALIZED,单列一个 result 标签。
	ackLabelSettledUnknown = "finalized_settled_unknown"

	// cursorBehindSeqLimit:CursorBehind 的 ERROR 最多列这么多个条目号,够定位丢的是哪一段;全部清单用 ReconcilePlayer 查。
	cursorBehindSeqLimit = 32
)

func tipOf(code uint32) *base.TipInfoMessage {
	if code == 0 {
		return nil
	}
	return &base.TipInfoMessage{Id: code}
}

// fenceRejectTip 是围栏拒绝结局对应的 tip(STALE / EPOCH_REQUIRED;其余为 0)。
func fenceRejectTip(v inboxpb.PlayerInboxFenceVerdict) uint32 {
	switch v {
	case inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_STALE:
		return constants.ErrStaleOwner
	case inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_EPOCH_REQUIRED:
		return constants.ErrEpochRequired
	default:
		return 0
	}
}

// readRedisEpoch 在事务外读一次 R(核心 Redis 里的 owner_epoch),只给 STALE 分类用。
func (s *Store) readRedisEpoch(ctx context.Context, playerID uint64) (uint64, error) {
	readCtx, cancel := context.WithTimeout(ctx, constants.OwnerEpochReadTimeout)
	defer cancel()
	r, err := s.epochs.OwnerEpoch(readCtx, playerID)
	if err != nil {
		return 0, fmt.Errorf("inbox: read owner_epoch player=%d: %w", playerID, err)
	}
	return r, nil
}

// reportFenceReject 记录围栏拒绝的日志与指标。STALE 返回前再读一次 R 做分类(设计 §7.8):
// R ≤ req 记 fence_regressed(critical),否则 zombie;分类读失败只记 unclassified,不改变 STALE 本身。
//
// 每条日志都带发送方身份(评审 L10):peer = gRPC 对端地址(不可伪造),scene_node_id = 请求自报的节点号
// (只用于日志,0 = 旧版 scene 没填)。告警描述让值班按它们定位是哪台 scene 发的。
func (s *Store) reportFenceReject(ctx context.Context, rpc string, v inboxpb.PlayerInboxFenceVerdict,
	playerID uint64, domain inboxpb.PlayerInboxDomain, req, fence uint64, sceneNodeID uint32) {
	log := logx.WithContext(ctx)
	peerAddr := PeerAddr(ctx)
	switch v {
	case inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_STALE:
		kind := StaleUnclassified
		if r, err := s.readRedisEpoch(ctx, playerID); err == nil {
			kind = ClassifyStale(req, r)
		}
		if kind == StaleFenceRegressed {
			metrics.IncFenceRegressed()
			log.Errorf("[player_inbox] %s STALE classified fence_regressed player=%d domain=%d req_epoch=%d fence=%d "+
				"peer=%s scene_node_id=%d: core Redis owner_epoch went backwards; run epoch-raise per db-write-fencing-mysql.md §9.1 "+
				"(inbox max_fence_epoch is a max source); never reset the fence",
				rpc, playerID, domain, req, fence, peerAddr, sceneNodeID)
			return
		}
		log.Infof("[player_inbox] %s STALE (%s) player=%d domain=%d req_epoch=%d fence=%d peer=%s scene_node_id=%d",
			rpc, kind, playerID, domain, req, fence, peerAddr, sceneNodeID)
	case inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_EPOCH_REQUIRED:
		log.Errorf("[player_inbox] %s EPOCH_REQUIRED player=%d domain=%d peer=%s scene_node_id=%d: owner_epoch=0 rejected (fail-closed)",
			rpc, playerID, domain, peerAddr, sceneNodeID)
	}
}

// Fetch先在事务外向目录核完整已登记入场，再在副本行锁内核归属修订、读stream并按seq投递。空流也不能绕过原件授权。
// SQL stream高水位只升；Redis仅参与诊断。CursorAhead仍只抬next_seq，不重放旧业务效果。
// 新归属头一次拉取时顺带核对他加载的存档有没有丢掉已确认的结局(checksCursorBehind),只报警、不重放。
func (s *Store) Fetch(ctx context.Context, req *inboxpb.FetchPlayerInboxRequest) (*inboxpb.FetchPlayerInboxResponse, error) {
	resp := &inboxpb.FetchPlayerInboxResponse{
		PlayerId: req.GetPlayerId(), Domain: req.GetDomain(), CorrelationId: req.GetCorrelationId(),
	}
	domain := req.GetDomain()
	dl := DomainLabel(domain)
	if _, ok := s.registry.Domain(domain); !ok || req.GetPlayerId() == 0 {
		resp.ErrorMessage = tipOf(constants.ErrInvalidParameter)
		return resp, nil
	}
	reqEpoch := req.GetOwnerEpoch()
	if reqEpoch == 0 {
		resp.Fence = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_EPOCH_REQUIRED
		resp.ErrorMessage = tipOf(constants.ErrEpochRequired)
		s.reportFenceReject(ctx, "Fetch", resp.Fence, req.GetPlayerId(), domain, reqEpoch, 0, req.GetSceneNodeId())
		metrics.ObserveFetch(dl, FenceLabel(resp.Fence))
		return resp, nil
	}

	playerID := req.GetPlayerId()
	shard := RowShard(playerID)
	if req.GetAdmission().GetPlayerId() != playerID || req.GetAdmission().GetOwnerEpoch() != reqEpoch {
		return nil, ErrOriginalRole
	}
	decidedThrough := req.GetConsumerDecidedThrough()
	if s.roles == nil {
		return nil, ErrOriginalRole
	}
	if err := s.roles.VerifyAdmission(ctx, req.GetAdmission()); err != nil {
		return nil, err
	}

	maxItems := clampFetchItems(req.GetMaxItems(), constants.FetchDefaultItems, constants.FetchMaxItems)
	var (
		verdict     inboxpb.PlayerInboxFenceVerdict
		lockedFence uint64
		items       []*inboxpb.PlayerInboxItem
		hasMore     bool
		cursorAhead bool
		raisedTo    uint64
		// lostSeqs 不随事务重试清空:终结不会反悔,查到一次就作数;提交结局未知时重试会判 MATCH、不再查,清空就漏报了。
		lostSeqs []uint64
	)
	err := s.withPlayerTx(ctx, playerID, func(tx *sql.Tx, original *dspb.AccountRoleOwnership) error {
		verdict, lockedFence, items, hasMore, cursorAhead, raisedTo =
			inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_UNSPECIFIED, 0, nil, false, false, 0
		if err := requireAdmissionOriginal(req.GetAdmission(), original); err != nil {
			return err
		}
		if err := requirePendingOriginalsTx(ctx, tx, original); err != nil {
			return err
		}
		st, err := lockStream(ctx, tx, shard, playerID, domain)
		if err != nil {
			return err
		}
		if st == nil {
			verdict = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_NO_STREAM
			return nil
		}
		lockedFence = st.GetFenceEpoch()
		verdict = DecideFence(reqEpoch, lockedFence)
		if !FenceAllows(verdict) {
			return nil // 不写任何东西
		}

		nowMs := s.nowMs()
		nextSeq, raised := RaiseNextSeq(st.GetNextSeq(), decidedThrough)
		cursorAhead, raisedTo = raised, nextSeq
		if checksCursorBehind(verdict, nextSeq, decidedThrough) {
			if lostSeqs, err = ackedSeqsAbove(ctx, tx, shard, playerID, domain, decidedThrough); err != nil {
				return err
			}
		}

		pending, err := queryItems(ctx, tx, pendingItemsSQL,
			shard, playerID, uint32(domain), uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING), maxItems+1)
		if err != nil {
			return fmt.Errorf("inbox: scan pending player=%d domain=%d: %w", playerID, domain, err)
		}
		pending, hasMore = splitPage(pending, maxItems)
		for _, row := range pending {
			if err = requireItemOriginal(row, original); err != nil {
				return err
			}
			upd, err := tx.ExecContext(ctx, "UPDATE "+itemTable+
				" SET `delivery_count` = `delivery_count` + 1, `last_delivered_epoch` = ?, `last_delivered_ms` = ?, `updated_ms` = ?"+
				" WHERE "+itemPK+" AND `state` = ?",
				reqEpoch, nowMs, nowMs, shard, playerID, uint32(domain), row.GetSeq(),
				uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING))
			if err != nil {
				return fmt.Errorf("inbox: mark delivered player=%d seq=%d: %w", playerID, row.GetSeq(), err)
			}
			if err := requireOneRow(upd, "mark delivered"); err != nil {
				return err
			}
			items = append(items, deliveredItem(row))
		}
		if write, newFence, newNextSeq := fetchStreamUpdate(verdict, lockedFence, reqEpoch, nextSeq, raised); write {
			upd, err := tx.ExecContext(ctx, "UPDATE "+streamTable+
				" SET `fence_epoch` = ?, `next_seq` = ?, `updated_ms` = ? WHERE "+streamPK,
				newFence, newNextSeq, nowMs, shard, playerID, uint32(domain))
			if err != nil {
				return fmt.Errorf("inbox: write fence player=%d: %w", playerID, err)
			}
			if err := requireOneRow(upd, "write fence"); err != nil {
				return err
			}
		}
		return nil
	})
	log := logx.WithContext(ctx)
	// 排在错误判断之前:提交结局未知时也要报(见 lostSeqs)。
	if len(lostSeqs) > 0 {
		metrics.IncCursorBehind()
		log.Errorf("[player_inbox] CursorBehind player=%d domain=%d consumer_decided_through=%d owner_epoch=%d scene_node_id=%d acked_seqs=%v: "+
			"the save this owner loaded lost outcomes the inbox already finalized (save restored to an earlier point, or data lost); "+
			"these items are final and are never delivered again, run ReconcilePlayer and re-issue by hand, see docs/ops/player-inbox-runbook.md section 10",
			playerID, domain, decidedThrough, reqEpoch, req.GetSceneNodeId(), lostSeqs)
	}
	if err != nil {
		return nil, err
	}

	resp.Fence = verdict
	metrics.ObserveFetch(dl, FenceLabel(verdict))
	if verdict == inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_NO_STREAM {
		return resp, nil
	}
	if !FenceAllows(verdict) {
		resp.ErrorMessage = tipOf(fenceRejectTip(verdict))
		s.reportFenceReject(ctx, "Fetch", verdict, playerID, domain, reqEpoch, lockedFence, req.GetSceneNodeId())
		return resp, nil
	}
	resp.Items = items
	resp.HasMore = hasMore
	if cursorAhead {
		metrics.IncCursorAhead()
		log.Errorf("[player_inbox] CursorAhead player=%d domain=%d consumer_decided_through=%d raised next_seq to %d: "+
			"inbox DB was restored from backup; old rows below the watermark are reconciled by IB-9 replay checks",
			playerID, domain, decidedThrough, raisedTo)
	}
	for _, it := range items {
		if it.GetDeliveryCount() >= constants.DeliveryWarnThreshold {
			log.Errorf("[player_inbox] Item delivered %d times without ack player=%d domain=%d seq=%d msg_type=%d scene_node_id=%d: %s",
				it.GetDeliveryCount(), playerID, domain, it.GetSeq(), it.GetMsgType(), req.GetSceneNodeId(), deliveryWarnAdvice(domain))
		}
	}
	return resp, nil
}

// deliveryWarnAdvice 是「投递多次仍未确认」ERROR 的处置提示。Battle 结算域与好友赠礼域不能作废(Void 对这两个域一律回
// kPlayerInboxItemStateConflict,见 Store.Void),提示 VoidItem 只会把值班引进死路,所以各指向 runbook 里自己的小节
// (Battle 域的 Ack 还只认 APPLIED,见 Ack);其余域仍按毒消息建议隔离。
func deliveryWarnAdvice(domain inboxpb.PlayerInboxDomain) string {
	switch domain {
	case inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT:
		return "battle settlement stuck; VoidItem is refused for this domain and only an APPLIED ack settles it; " +
			"follow docs/ops/player-inbox-runbook.md section 6.1 (battle settlement stuck), never edit SQL by hand"
	case inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT:
		return "friend gift item stuck; VoidItem is refused for this domain (credits, refunds and revokes must reach a real outcome); " +
			"fix the scene side, see docs/ops/player-inbox-runbook.md sections 5.4 and 5.5 (friend gift refund / revoke), never edit SQL by hand"
	default:
		return "possible poison message; consider VoidItem(QUARANTINED)"
	}
}

// deliveredItem 把一行折成 Fetch 回包条目。directive != NONE 时**不带载荷**:作废路径不解码载荷
// (即使载荷会让 scene 崩溃,作废也不会再触发崩溃,设计 §7.9)。delivery_count 含本次。
func deliveredItem(row *inboxpb.PlayerInboxItemRow) *inboxpb.PlayerInboxItem {
	it := &inboxpb.PlayerInboxItem{
		Seq:           row.GetSeq(),
		MsgType:       inboxpb.PlayerInboxMessageType(row.GetMsgType()),
		Directive:     inboxpb.PlayerInboxDirective(row.GetDirective()),
		VoidReason:    inboxpb.PlayerInboxVoidReason(row.GetVoidReason()),
		RequestId:     row.GetRequestId(),
		DeliveryCount: row.GetDeliveryCount() + 1,
		CreatedMs:     row.GetCreatedMs(),
	}
	if it.Directive == inboxpb.PlayerInboxDirective_PLAYER_INBOX_DIRECTIVE_NONE {
		it.Payload = row.GetPayload()
	}
	return it
}

// ackedSeqsAbove 按升序回水位之上已由消费方确认终结的条目号,最多 cursorBehindSeqLimit 个;存档没回退过时回空(checksCursorBehind)。
// 只读水位之上的一段主键:平时那里只有还没执行的条目(不超过该域的未决上限)和运维作废的条目,与这名玩家的历史长度无关。
func ackedSeqsAbove(ctx context.Context, tx *sql.Tx, shard uint32, playerID uint64, domain inboxpb.PlayerInboxDomain, decidedThrough uint64) ([]uint64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT `seq` FROM "+itemTable+
		" WHERE `shard` = ? AND `player_id` = ? AND `domain` = ? AND `seq` > ? AND `finalized_by` = ? ORDER BY `seq` ASC LIMIT ?",
		shard, playerID, uint32(domain), decidedThrough,
		uint32(inboxpb.PlayerInboxFinalizer_PLAYER_INBOX_FINALIZER_CONSUMER), cursorBehindSeqLimit)
	if err != nil {
		return nil, fmt.Errorf("inbox: read acked items above the watermark player=%d domain=%d: %w", playerID, domain, err)
	}
	defer rows.Close()
	var seqs []uint64
	for rows.Next() {
		var seq uint64
		if err := rows.Scan(&seq); err != nil {
			return nil, err
		}
		seqs = append(seqs, seq)
	}
	return seqs, rows.Err()
}

// Ack先在事务外向目录核完整原入场，再在副本行锁内核归属修订与条目owner，登记消费方已落盘结局。
// 按seq逐项判定并条件终结，open_count与SQL fence_epoch同事务提交。
// 好友赠礼到账终结为 REJECTED / VOIDED 时,同一事务写退款发件行(giftRefundOwedTx),由退款循环退回送礼方。
func (s *Store) Ack(ctx context.Context, req *inboxpb.AckPlayerInboxRequest) (*inboxpb.AckPlayerInboxResponse, error) {
	resp := &inboxpb.AckPlayerInboxResponse{
		PlayerId: req.GetPlayerId(), Domain: req.GetDomain(), CorrelationId: req.GetCorrelationId(),
	}
	domain := req.GetDomain()
	dl := DomainLabel(domain)
	if _, ok := s.registry.Domain(domain); !ok || req.GetPlayerId() == 0 ||
		!validateAckReports(req.GetDecisions(), constants.AckMaxDecisions) {
		resp.ErrorMessage = tipOf(constants.ErrInvalidParameter)
		return resp, nil
	}
	reqEpoch := req.GetOwnerEpoch()
	playerID := req.GetPlayerId()
	if reqEpoch == 0 {
		resp.Fence = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_EPOCH_REQUIRED
		resp.ErrorMessage = tipOf(constants.ErrEpochRequired)
		s.reportFenceReject(ctx, "Ack", resp.Fence, playerID, domain, reqEpoch, 0, req.GetSceneNodeId())
		metrics.ObserveAck(dl, FenceLabel(resp.Fence))
		return resp, nil
	}

	shard := RowShard(playerID)
	if req.GetAdmission().GetPlayerId() != playerID || req.GetAdmission().GetOwnerEpoch() != reqEpoch {
		return nil, ErrOriginalRole
	}

	if s.roles == nil {
		return nil, ErrOriginalRole
	}
	if err := s.roles.VerifyAdmission(ctx, req.GetAdmission()); err != nil {
		return nil, err
	}

	seqs := make([]uint64, 0, len(req.GetDecisions()))
	for _, d := range req.GetDecisions() {
		seqs = append(seqs, d.GetSeq())
	}
	var (
		verdict     inboxpb.PlayerInboxFenceVerdict
		lockedFence uint64
		results     []*inboxpb.PlayerInboxAckItem
		rows        map[uint64]*inboxpb.PlayerInboxItemRow // 终结之前读到的行,提交之后报告还要用
	)
	err := s.withPlayerTx(ctx, playerID, func(tx *sql.Tx, original *dspb.AccountRoleOwnership) error {
		verdict, lockedFence, results = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_UNSPECIFIED, 0, nil
		if err := requireAdmissionOriginal(req.GetAdmission(), original); err != nil {
			return err
		}
		if err := requirePendingOriginalsTx(ctx, tx, original); err != nil {
			return err
		}
		st, err := lockStream(ctx, tx, shard, playerID, domain)
		if err != nil {
			return err
		}
		if st == nil {
			verdict = inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_NO_STREAM
			for _, report := range req.GetDecisions() {
				results = append(results, &inboxpb.PlayerInboxAckItem{Seq: report.GetSeq(), Result: inboxpb.PlayerInboxAckResult_PLAYER_INBOX_ACK_UNKNOWN_SEQ})
			}
			return nil
		}
		lockedFence = st.GetFenceEpoch()
		verdict = DecideFence(reqEpoch, lockedFence)
		if !FenceAllows(verdict) {
			return nil
		}
		rows, err = readItemsBySeq(ctx, tx, shard, playerID, domain, seqs)
		if err != nil {
			return err
		}
		nowMs := s.nowMs()
		var finalized uint32
		for _, report := range req.GetDecisions() {
			if err = requireItemOriginal(rows[report.GetSeq()], original); err != nil {
				return err
			}
			d := decideAck(rows[report.GetSeq()], report)
			// Battle不能把未知、拒绝或跳过变成销账；永久原收据必须明确APPLIED。
			if row := rows[report.GetSeq()]; row != nil && row.GetMsgType() == uint32(inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_BATTLE_SETTLEMENT) && report.GetOutcome() != inboxpb.PlayerInboxOutcome_PLAYER_INBOX_OUTCOME_APPLIED {
				results = append(results, &inboxpb.PlayerInboxAckItem{Seq: report.GetSeq(), Result: inboxpb.PlayerInboxAckResult_PLAYER_INBOX_ACK_CONFLICT, State: inboxpb.PlayerInboxItemState(row.GetState())})
				continue
			}
			if d.finalize {
				upd, err := tx.ExecContext(ctx, "UPDATE "+itemTable+
					" SET `state` = ?, `finalized_by` = ?, `decided_epoch` = ?, `outcome_reason` = ?, `updated_ms` = ?"+
					" WHERE "+itemPK+" AND `state` = ?",
					uint32(d.newState), uint32(inboxpb.PlayerInboxFinalizer_PLAYER_INBOX_FINALIZER_CONSUMER), reqEpoch,
					ackOutcomeReason(report), nowMs, shard, playerID, uint32(domain), report.GetSeq(),
					uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING))
				if err != nil {
					return fmt.Errorf("inbox: finalize player=%d seq=%d: %w", playerID, report.GetSeq(), err)
				}
				if err := requireOneRow(upd, "finalize item"); err != nil {
					return err
				}
				// 好友赠礼到账没落到受赠方身上:退款义务和这次终结同一事务提交(事务发件箱,gift_refund.go)。
				if refundsGiftCredit(d.newState) {
					reason := giftRefundReasonForAck(d.newState, ackOutcomeReason(report))
					if err := giftRefundOwedTx(ctx, tx, rows[report.GetSeq()], reason, nowMs); err != nil {
						return err
					}
				}
				finalized++
			}
			results = append(results, &inboxpb.PlayerInboxAckItem{Seq: report.GetSeq(), Result: d.result, State: d.state})
		}
		write, newOpen, newFence, underflow := ackStreamUpdate(verdict, st.GetOpenCount(), finalized, lockedFence, reqEpoch)
		if !write {
			return nil
		}
		if underflow {
			logx.WithContext(ctx).Errorf("[player_inbox] open_count underflow player=%d domain=%d open_count=%d finalized=%d; clamping to 0",
				playerID, domain, st.GetOpenCount(), finalized)
		}
		upd, err := tx.ExecContext(ctx, "UPDATE "+streamTable+
			" SET `open_count` = ?, `fence_epoch` = ?, `updated_ms` = ? WHERE "+streamPK,
			newOpen, newFence, nowMs, shard, playerID, uint32(domain))
		if err != nil {
			return fmt.Errorf("inbox: update stream after ack player=%d: %w", playerID, err)
		}
		return requireOneRow(upd, "update stream after ack")
	})
	if err != nil {
		return nil, err
	}

	resp.Fence = verdict
	if verdict == inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_NO_STREAM {
		resp.Results = results
		s.reportAckResults(ctx, playerID, domain, req, results)
		return resp, nil
	}
	if !FenceAllows(verdict) {
		resp.ErrorMessage = tipOf(fenceRejectTip(verdict))
		s.reportFenceReject(ctx, "Ack", verdict, playerID, domain, reqEpoch, lockedFence, req.GetSceneNodeId())
		metrics.ObserveAck(dl, FenceLabel(verdict))
		return resp, nil
	}
	resp.Results = results
	s.reportAckResults(ctx, playerID, domain, req, results)
	reportRejectedGiftItems(ctx, playerID, results, rows)
	return resp, nil
}

// reportRejectedGiftItems 在提交之后报告刚被 scene 拒收的赠礼退款与撤回。拒收是终局,没有下一步会补上,只能人工处理:
// 退款拒收 = 灵石没回到送礼方;撤回拒收 = 外观还在受赠方身上,而台账仍是「已投出」。
func reportRejectedGiftItems(ctx context.Context, playerID uint64, results []*inboxpb.PlayerInboxAckItem,
	rows map[uint64]*inboxpb.PlayerInboxItemRow) {
	for _, res := range results {
		row := rows[res.GetSeq()]
		label := rejectedGiftItemLabel(res, row)
		if label == "" {
			continue
		}
		metrics.ObserveGiftItemRejectedByScene(label)
		logx.WithContext(ctx).Errorf("[player_inbox] Gift item rejected by the scene type=%s player=%d seq=%d gift=%d; nothing retries it, "+
			"settle it by hand (docs/ops/player-inbox-runbook.md sections 5.4 and 5.5)", label, playerID, res.GetSeq(), row.GetRequestId())
	}
}

// rejectedGiftItemLabel:这次确认把一条赠礼退款或撤回终结成 REJECTED 时,回它在 gift_item_rejected_by_scene_total 里的 type,其余回空串。
// 到账被拒收是正常业务(退款义务已在同一事务落库),不在此列。
func rejectedGiftItemLabel(res *inboxpb.PlayerInboxAckItem, row *inboxpb.PlayerInboxItemRow) string {
	if res.GetResult() != inboxpb.PlayerInboxAckResult_PLAYER_INBOX_ACK_FINALIZED ||
		res.GetState() != inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED {
		return ""
	}
	switch inboxpb.PlayerInboxMessageType(row.GetMsgType()) {
	case inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REFUND:
		return metrics.GiftItemRefund
	case inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REVOKE:
		return metrics.GiftItemRevoke
	default:
		return ""
	}
}

// reportAckResults 记 Ack 逐条结果的指标;协议异常与 SETTLED_UNKNOWN 都记 ERROR(logx 没有 WARN 级;
// 告警分级由第 4 批的规则按 ack_total{result} 区分 critical / warning)。
// ERROR 日志带发送方身份 peer / scene_node_id(评审 L10,口径同 reportFenceReject)。
func (s *Store) reportAckResults(ctx context.Context, playerID uint64, domain inboxpb.PlayerInboxDomain,
	req *inboxpb.AckPlayerInboxRequest, results []*inboxpb.PlayerInboxAckItem) {
	dl := DomainLabel(domain)
	log := logx.WithContext(ctx)
	peerAddr, sceneNodeID := PeerAddr(ctx), req.GetSceneNodeId()
	for i, res := range results {
		label := ackMetricLabel(res)
		metrics.ObserveAck(dl, label)
		var report *inboxpb.PlayerInboxDecisionReport
		if i < len(req.GetDecisions()) {
			report = req.GetDecisions()[i]
		}
		switch {
		case label == ackLabelSettledUnknown: // warning 告警单列(设计 §9.4)
			log.Errorf("[player_inbox] Item settled as SETTLED_UNKNOWN player=%d domain=%d seq=%d request_id=%d epoch=%d "+
				"peer=%s scene_node_id=%d: consumer watermark passed it but its outcome left the recent ring; verify via reconcile",
				playerID, domain, res.GetSeq(), report.GetRequestId(), req.GetOwnerEpoch(), peerAddr, sceneNodeID)
		case isAckAnomaly(res.GetResult()):
			log.Errorf("[player_inbox] Ack protocol anomaly result=%s player=%d domain=%d seq=%d reported_outcome=%d "+
				"reported_request_id=%d row_state=%d epoch=%d peer=%s scene_node_id=%d: row unchanged; consumer halts this domain",
				AckResultLabel(res.GetResult()), playerID, domain, res.GetSeq(), report.GetOutcome(),
				report.GetRequestId(), res.GetState(), req.GetOwnerEpoch(), peerAddr, sceneNodeID)
		}
	}
}
