package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// RequestChange 报告本次提交的可见变化。重放成功没有变化，不能再次推送或抬摘要。
type RequestChange struct {
	RequestID    uint64
	FromPlayerID uint64
	ToPlayerID   uint64
	Changed      bool
}

var errRequestIDRequired = errors.New("friend request needs a new generation")

// runRequestWrite 先在守卫内确定是否需要新号；需要时回滚纯判定，事务外领号，再完整复核。
// 号段续领可能调用 data_service，不能持双方容量锁等待网络。已存在非零 pending 重放不领号。
func (r *FriendRepo) runRequestWrite(ctx context.Context, from, to uint64,
	body func(context.Context, *sql.Tx, map[uint64]uint32, uint64) error) error {
	var candidate uint64
	for attempt := 0; attempt < 2; attempt++ {
		err := r.runGuardedWrite(ctx, from, to, func(ctx context.Context, tx *sql.Tx, counts map[uint64]uint32) error {
			return body(ctx, tx, counts, candidate)
		})
		if !errors.Is(err, errRequestIDRequired) {
			return err
		}
		if r.nextRequestID == nil {
			return errors.New("friend request ID segment allocator is not wired")
		}
		candidate, err = r.nextRequestID(ctx)
		if err != nil {
			return fmt.Errorf("allocate friend request generation: %w", err)
		}
		if candidate == 0 {
			return errors.New("friend request ID source returned generation 0")
		}
	}
	return errors.New("a friend request generation was allocated but the transaction still asks for a new one")
}

// findRequest 只用索引定位完整主键，不提前取锁。普通索引允许历史0共存；非零重复
// 是号源或数据损坏，不能任选一行继续。请求体里的 from_player_id 不参与定位或授权。
func (r *FriendRepo) findRequest(ctx context.Context, requestID, accepterID uint64) (RequestChange, error) {
	reader, closeRead, err := r.roleReader(ctx, accepterID)
	if err != nil {
		return RequestChange{}, err
	}
	defer closeRead()
	if requestID == 0 || accepterID == 0 {
		return RequestChange{}, ErrRequestNotFound
	}
	rows, err := reader.QueryContext(ctx,
		"SELECT from_player_id, to_player_id FROM friend_request WHERE request_id=? LIMIT 2", requestID)
	if err != nil {
		return RequestChange{}, err
	}
	defer rows.Close()
	change := RequestChange{RequestID: requestID}
	found := false
	for rows.Next() {
		if found {
			return RequestChange{}, fmt.Errorf("friend request generation %d maps to multiple rows, refusing to process", requestID)
		}
		if err := rows.Scan(&change.FromPlayerID, &change.ToPlayerID); err != nil {
			return RequestChange{}, err
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return RequestChange{}, err
	}
	if !found || change.ToPlayerID != accepterID || change.FromPlayerID == 0 || change.FromPlayerID == accepterID {
		return RequestChange{}, ErrRequestNotFound
	}
	return change, nil
}

func backfillPendingRequestID(ctx context.Context, tx *sql.Tx, from, to, requestID uint64) error {
	result, err := tx.ExecContext(ctx,
		"UPDATE friend_request SET request_id=? WHERE from_player_id=? AND to_player_id=? AND status=? AND request_id=0",
		requestID, from, to, requestStatusPending)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("backfilling the generation of a legacy friend request did not hit the locked row")
	}
	return nil
}

// ensurePendingRequest 只回填仍待处理的0代次，不改时间、不轮换已发出的非零代次。
// 与重发、接受、拒绝、拉黑使用同一容量守卫；预读后状态变化以锁内完整记录为准。
func (r *FriendRepo) ensurePendingRequest(ctx context.Context, from, to uint64) (FriendRequestEntry, bool, error) {
	var entry FriendRequestEntry
	var pending bool
	err := r.runRequestWrite(ctx, from, to, func(ctx context.Context, tx *sql.Tx, _ map[uint64]uint32, candidate uint64) error {
		entry = FriendRequestEntry{FromPlayerID: from, ToPlayerID: to}
		pending = false
		err := tx.QueryRowContext(ctx,
			"SELECT request_time_ms, status, request_id FROM friend_request WHERE from_player_id=? AND to_player_id=? FOR UPDATE",
			from, to).Scan(&entry.RequestTimeMs, &entry.Status, &entry.RequestID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.Status != requestStatusPending {
			return nil
		}
		if entry.RequestID == 0 {
			if candidate == 0 {
				return errRequestIDRequired
			}
			if err := backfillPendingRequestID(ctx, tx, from, to, candidate); err != nil {
				return err
			}
			entry.RequestID = candidate
		}
		pending = true
		return nil
	})
	return entry, pending, err
}

// CheckRequestIDLookupIndex 只读校验迁移结果。schemamigrate 对旧表缺普通索引仅给 warning，
// 但申请号定位若全表扫描就没有全服容量上界，因此服务接流前必须拒绝未补索引的旧库。
func CheckRequestIDLookupIndex(ctx context.Context, db *sql.DB) error {
	var indexes int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics
		WHERE table_schema=DATABASE() AND table_name='friend_request' AND column_name='request_id' AND seq_in_index=1`).Scan(&indexes); err != nil {
		return fmt.Errorf("check friend request generation index: %w", err)
	}
	if indexes == 0 {
		return errors.New("friend_request lacks a plain index with request_id as its first column; add it following the schema plan printed by friend -migrate, then start accepting traffic")
	}
	return nil
}
