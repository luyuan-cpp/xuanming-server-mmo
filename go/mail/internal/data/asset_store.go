package data

import (
	"context"
	"database/sql"
	"errors"

	"google.golang.org/protobuf/proto"
	assetpb "proto/common/asset"
	mailpb "proto/mail"
	"shared/assetop"
	table "shared/generated/pb/table"
	"shared/workshard"
)

// ListDue 扫全部片的到期行,即不带分片条件的 ListDueOwned。重投循环绑了按片分工(assetop.Loop.BindWorkOwner)之后不再调它。
func (r *Repo) ListDue(ctx context.Context, now uint64, limit int) ([]assetop.OpKey, error) {
	return r.ListDueOwned(ctx, now, limit, workshard.Filter{})
}

// ListDueOwned 是 assetop.OwnedDueLister:两段读,新行(attempts < FreshAttemptLimit)优先,老行只补缺口,按 op_id 去重。
// owned 是本副本负责的片(片号 = player_id % 64,缺口清单第 25 条,docs/design/assetop-redelivery-sharding-20261110.md),
// 两段都接在 WHERE 里、LIMIT 之前:别的副本的行再早到期也不占本副本的名额。零值不过滤。
// 回完整主键 (op_id, player_id):表按 player_id 分区,之后的领取、重排、终结带上玩家号才只读一个分区。
func (r *Repo) ListDueOwned(ctx context.Context, now uint64, limit int, owned workshard.Filter) ([]assetop.OpKey, error) {
	if limit <= 0 || limit > 1000 {
		return nil, ErrInvalid
	}
	var keys []assetop.OpKey
	seen := map[uint64]bool{}
	for _, comparison := range []string{"<", ">="} {
		remaining := limit - len(keys)
		if remaining == 0 {
			break
		}
		args := append([]any{now, now, assetop.FreshAttemptLimit}, owned.Args()...)
		rows, err := r.db.QueryContext(ctx, listDueQuery(comparison, owned, r.partitioned), append(args, remaining)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key assetop.OpKey
			if err = rows.Scan(&key.OpID, &key.PlayerID); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[key.OpID] {
				seen[key.OpID] = true
				keys = append(keys, key)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// listDueQuery 拼一段到期扫描:comparison 只取 "<"(新行)或 ">="(老行);分片条件只来自 workshard.SQLFilter
// (列名写死、片号只走绑定参数),不含外部输入,位置在 ORDER BY / LIMIT 之前。
// 实参顺序与占位符一致:now、now、FreshAttemptLimit、片号……、LIMIT。
// partitioned 为真时来源只读本副本负责的分区(分区号 = 片号);片条件照留,归属只由它决定,PARTITION 子句只为少读
// (TiDB 不从 MOD 条件推出要读哪几个分区,见 workshard.Filter.From)。子句里没有占位符,实参不变。
func listDueQuery(comparison string, owned workshard.Filter, partitioned bool) string {
	return "SELECT op_id,player_id FROM " + owned.From("mail_asset_op", hashPartitionColumn, partitioned) + " WHERE status=1 AND next_attempt_ms<=? AND lease_until_ms<? AND attempts " +
		comparison + " ? AND " + owned.SQL() + " ORDER BY next_attempt_ms,op_id LIMIT ?"
}

// ClaimOp 按完整主键领一行:op_id 与 player_id 都是等值,只读这名玩家的那一个分区。
func (r *Repo) ClaimOp(ctx context.Context, key assetop.OpKey, now, until, poison, token uint64) (assetop.Op, bool, error) {
	id := key.OpID
	res, err := r.db.ExecContext(ctx, "UPDATE mail_asset_op SET last_send_ms=GREATEST(last_send_ms,lease_until_ms),lease_until_ms=?,lease_token=? WHERE op_id=? AND player_id=? AND status=1 AND lease_until_ms<?", until, token, id, key.PlayerID, now)
	if err != nil {
		return assetop.Op{}, false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return assetop.Op{}, false, err
	}
	op := assetop.Op{OpID: id, LeaseToken: token}
	var payload []byte
	var stream, lastOutcome uint32
	err = r.db.QueryRowContext(ctx, "SELECT player_id,stream,seq,stream_epoch,tx_type,payload,attempts,last_outcome,last_reason,created_ms,last_send_ms FROM mail_asset_op WHERE op_id=? AND player_id=?", id, key.PlayerID).Scan(&op.PlayerID, &stream, &op.Seq, &op.StreamEpoch, &op.TxType, &payload, &op.Attempts, &lastOutcome, &op.LastReason, &op.CreatedMs, &op.LastSendMs)
	if err != nil {
		return assetop.Op{}, false, err
	}
	op.Stream = assetpb.AssetOpStream(stream)
	op.LastOutcome = assetpb.AssetOpOutcome(lastOutcome)
	op.CorrelationID = id
	op.Bundle = &assetpb.AssetBundle{}
	if proto.Unmarshal(payload, op.Bundle) != nil {
		err = r.Reschedule(ctx, op, poison, assetop.Result{}, now)
		if err != nil {
			return assetop.Op{}, false, err
		}
		return assetop.Op{}, false, assetop.ErrPoisonRow
	}
	return op, true, nil
}

// StoreAdapter避免客户端Claim与assetop.Store.Claim方法同名且语义不同。
type StoreAdapter struct{ *Repo }

func (s StoreAdapter) Claim(ctx context.Context, key assetop.OpKey, now, until, poison, token uint64) (assetop.Op, bool, error) {
	return s.Repo.ClaimOp(ctx, key, now, until, poison, token)
}

var (
	_ assetop.Store               = StoreAdapter{}
	_ assetop.OwnedDueLister      = StoreAdapter{}
	_ assetop.PendingAgeReader    = StoreAdapter{}
	_ assetop.PendingClassCounter = StoreAdapter{}
)

// lockOp 按完整主键 (op_id, player_id) 点锁一行;player 是这条指令的主人(assetop.Op.PlayerID)。
func (r *Repo) lockOp(ctx context.Context, tx *sql.Tx, id, player uint64) (*mailpb.MailAssetOpRecord, error) {
	p := &mailpb.MailAssetOpRecord{}
	err := tx.QueryRowContext(ctx, "SELECT op_id,player_id,mail_id,claim_version,status,lease_token,last_reason FROM mail_asset_op WHERE op_id=? AND player_id=? FOR UPDATE", id, player).Scan(&p.OpId, &p.PlayerId, &p.MailId, &p.ClaimVersion, &p.Status, &p.LeaseToken, &p.LastReason)
	return p, err
}
func (r *Repo) Reschedule(ctx context.Context, op assetop.Op, next uint64, res assetop.Result, now uint64) error {
	return r.tx(ctx, func(tx *sql.Tx) error {
		p, err := r.lockOp(ctx, tx, op.OpID, op.PlayerID)
		if err != nil {
			return err
		}
		if p.Status != 1 || p.LeaseToken != op.LeaseToken {
			return assetop.ErrLeaseLost
		}
		var durable uint32
		if res.Durable {
			durable = 1
		}
		lastSend := uint64(0)
		if !res.Local {
			lastSend = now
		}
		_, err = tx.ExecContext(ctx, "UPDATE mail_asset_op SET attempts=attempts+1,next_attempt_ms=?,lease_until_ms=0,durable=?,last_outcome=?,last_reason=?,updated_ms=?,last_send_ms=GREATEST(last_send_ms,?) WHERE op_id=? AND player_id=?", next, durable, uint32(res.Outcome), res.Reason, now, lastSend, op.OpID, op.PlayerID)
		return err
	})
}
func (r *Repo) Finalize(ctx context.Context, op assetop.Op, status assetop.Status, res assetop.Result, now uint64) (bool, error) {
	// 此处也复核SQL证据，不能由旧Redis-only回包绕过共享Loop的强制门禁。
	if !res.SQLCommitted {
		return false, errors.New("mail asset finalize is missing the SQL commit proof")
	}
	final := uint32(0)
	claim := uint32(0)
	reason := res.Reason
	switch status {
	case assetop.StatusApplied:
		if res.Partial {
			return false, ErrProtected
		}
		final = 2
		claim = 3
	case assetop.StatusRejected, assetop.StatusAborted:
		final = 3
		claim = 1
	case assetop.StatusAppliedPartial:
		final = 4
		claim = 4
		reason = uint32(table.MailError_kMailClaimManual)
	default:
		return false, ErrInvalid
	}
	applied := false
	err := r.tx(ctx, func(tx *sql.Tx) error {
		if e := r.lockBox(ctx, tx, op.PlayerID); e != nil {
			return e
		}
		// 只读取得不可变mail_id，再按全序锁state→op，和领取入口相同。
		var mailID uint64
		if e := tx.QueryRowContext(ctx, "SELECT mail_id FROM mail_asset_op WHERE op_id=? AND player_id=?", op.OpID, op.PlayerID).Scan(&mailID); e != nil {
			return e
		}
		var current, version uint64
		var state uint32
		if e := tx.QueryRowContext(ctx, "SELECT current_op_id,claim_version,claim_state FROM mail_state WHERE player_id=? AND mail_id=? FOR UPDATE", op.PlayerID, mailID).Scan(&current, &version, &state); e != nil {
			return e
		}
		p, e := r.lockOp(ctx, tx, op.OpID, op.PlayerID)
		if e != nil {
			return e
		}
		if p.Status != 1 {
			return nil
		}
		if current != op.OpID || version != p.ClaimVersion || state != 2 {
			return ErrConflict
		}
		if _, e = tx.ExecContext(ctx, "UPDATE mail_asset_op SET status=?,durable=1,last_outcome=?,last_reason=?,next_attempt_ms=?,lease_until_ms=0,updated_ms=?,reason_tip_id=? WHERE op_id=? AND player_id=?", final, uint32(res.Outcome), res.Reason, now, now, reason, op.OpID, op.PlayerID); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE mail_state SET claim_state=?,reason_tip_id=?,updated_ms=? WHERE player_id=? AND mail_id=? AND current_op_id=? AND claim_version=? AND claim_state=2", claim, reason, now, op.PlayerID, mailID, op.OpID, version); e != nil {
			return e
		}
		applied = true
		return nil
	})
	return applied, err
}

// OldestPendingCreatedMs 给 assetop_pending_oldest_age_seconds:指标是全库口径,所以有意读全部分区、不按片分工。
// 每 30 秒问一次,只看最该先重投的 assetop.PendingAgeScanRows 行,理由与写法见 assetop.PendingAgeReader。
func (r *Repo) OldestPendingCreatedMs(ctx context.Context, stream assetpb.AssetOpStream) (uint64, bool, error) {
	var stamp sql.NullInt64
	err := r.db.QueryRowContext(ctx, "SELECT MIN(created_ms) FROM (SELECT stream,created_ms FROM mail_asset_op WHERE status=1 ORDER BY next_attempt_ms,op_id LIMIT ?) AS head WHERE stream=?",
		assetop.PendingAgeScanRows, uint32(stream)).Scan(&stamp)
	return uint64(stamp.Int64), stamp.Valid, err
}

// pendingAuditPageRows 是日对账每页读多少行。
const pendingAuditPageRows = 500

// CountPendingByClass 给日对账(assetop.PendingClassCounter):按 op_id 翻页读全部未决行,逐行交给 assetop.PendingTally 分类,口径只在那一处。
// 指标是全库口径,所以有意读全部分区;op_id 全局唯一,游标只用它。任一页失败整轮作废,循环保留上一轮的读数,不报半截的数。
func (r *Repo) CountPendingByClass(ctx context.Context, nowMs, abandonBeforeMs uint64) ([]assetop.ClassCount, error) {
	return r.countPendingByClass(ctx, nowMs, abandonBeforeMs, pendingAuditPageRows)
}

func (r *Repo) countPendingByClass(ctx context.Context, nowMs, abandonBeforeMs uint64, pageRows int) ([]assetop.ClassCount, error) {
	tally := assetop.NewPendingTally(nowMs, abandonBeforeMs)
	for after := uint64(0); ; {
		read, last, err := r.tallyPendingPage(ctx, tally, after, pageRows)
		if err != nil {
			return nil, err
		}
		if read < pageRows {
			return tally.Counts(), nil
		}
		after = last
	}
}

// tallyPendingPage 累加 op_id > after 的一页,回这一页读到几行与最后一行的 op_id。
func (r *Repo) tallyPendingPage(ctx context.Context, tally *assetop.PendingTally, after uint64, pageRows int) (int, uint64, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT op_id,stream,created_ms,attempts,last_outcome,last_reason FROM mail_asset_op WHERE status=1 AND op_id>? ORDER BY op_id LIMIT ?", after, pageRows)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	read, last := 0, after
	for rows.Next() {
		var facts assetop.PendingFacts
		var stream, outcome uint32
		if err := rows.Scan(&last, &stream, &facts.CreatedMs, &facts.Attempts, &outcome, &facts.LastReason); err != nil {
			return 0, 0, err
		}
		facts.Stream, facts.LastOutcome = assetpb.AssetOpStream(stream), assetpb.AssetOpOutcome(outcome)
		tally.Add(facts)
		read++
	}
	return read, last, rows.Err()
}
