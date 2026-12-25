package authority

import (
	"bytes"
	"context"
	"database/sql"
	"errors"

	pb "proto/match"
)

var ErrDirectCancelled = errors.New("original activity battle launch request was durably cancelled")
var ErrDirectConflict = errors.New("original direct launch request payload conflict")

// CancelActivity与ReserveDirect竞争同一PK锁。零battle墓碑留够保留期（30天，request_receipt_purge.go）再删；已有成局仅报告固定原ID/真实状态。
// 事务内不调用运行时，Commit未知时返回错误，不给调用方伪造安全撤销证明。
func (s *Store) CancelActivity(ctx context.Context, key *pb.MatchDirectIntentRecord, payload []byte) (*pb.CancelActivityBattleResponse, error) {
	if s == nil || s.DB == nil || key == nil || key.Kind != 2 || key.OwnerId == 0 || key.RequestHigh != 0 || key.RequestLow == 0 || len(payload) == 0 || len(payload) > 64*1024 {
		return nil, errors.New("activity cancel original invalid or authority not wired")
	}
	// 首次读与Start可竞争；只有发现刚提交的新原件时重取一次完整P集合，
	// 原取消PK至少再留30天，因此第二次不会再次由缺失变为存在。
	// 截止作废的证据一次调用至多取一次,各次尝试(含 Fenced 自愈后的重跑)共用(评审修正 2026-11-06):每次尝试都取的话最多
	// 问四次、每次最长 DeadlineProbeTimeout,battle 连不上时取消会顶到 match 的 zrpc 服务端超时(etc/match_service.yaml 4 秒)。
	evidence := &cancelEvidence{}
	for attempt := 0; attempt < 2; attempt++ {
		out, changed, err := s.cancelActivityAttempt(ctx, key, payload, evidence)
		if err != nil || !changed {
			return out, err
		}
	}
	return nil, errors.New("activity original changed concurrently, retry with the original cancel request")
}

// cancelEvidence 是一次 CancelActivity 调用里各次尝试共用的截止作废证据:第一次读到带 battle_id 的意图时取一次
// (deadlineEvidenceOf),之后的尝试直接复用。证据说的是原执行实例的事实(房间在不在、进程在不在),与某次尝试读到的
// 角色副本、意图版本无关;只用于同一 battle_id。只在发起调用的 goroutine 里用,不加锁。
type cancelEvidence struct {
	taken    bool
	battle   uint64
	evidence DeadlineAbortEvidence
}

// of 返回 battle 的证据:还没取过就取一次;battle 为 0(意图还没成局)时不取。取证读库失败原样返回,不记为已取。
func (c *cancelEvidence) of(ctx context.Context, s *Store, battle uint64) (DeadlineAbortEvidence, error) {
	if battle == 0 {
		return DeadlineEvidenceUndetermined, nil
	}
	if !c.taken {
		evidence, err := s.deadlineEvidenceOf(ctx, battle)
		if err != nil {
			return DeadlineEvidenceUndetermined, err
		}
		c.taken, c.battle, c.evidence = true, battle, evidence
	}
	if c.battle != battle {
		return DeadlineEvidenceUndetermined, nil
	}
	return c.evidence, nil
}

func (s *Store) cancelActivityAttempt(ctx context.Context, key *pb.MatchDirectIntentRecord, payload []byte, evidenceOnce *cancelEvidence) (out *pb.CancelActivityBattleResponse, changed bool, err error) {
	err = s.Fenced(ctx, func() (e error) { out, changed, e = s.cancelActivityOnce(ctx, key, payload, evidenceOnce); return e })
	return out, changed, err
}

func (s *Store) cancelActivityOnce(ctx context.Context, key *pb.MatchDirectIntentRecord, payload []byte, evidenceOnce *cancelEvidence) (*pb.CancelActivityBattleResponse, bool, error) {
	observed, err := s.DirectAdmission(ctx, key)
	if err != nil {
		return nil, false, err
	}
	var start *pb.MatchDirectStartOriginal
	if observed != nil && observed.ExitPrepared {
		if start, err = DecodeDirectStart(observed); err != nil {
			return nil, false, err
		}
	}
	// 截止作废的证据只能在事务之前取(事务里不调 RPC,2026-11-06)。意图一旦带上 battle_id 就不再变;锁内读到的成局不是这一局时
	// 不用这份证据。
	evidenceBattle := observed.GetBattleId()
	evidence, err := evidenceOnce.of(ctx, s, evidenceBattle)
	if err != nil {
		return nil, false, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if start != nil {
		if err = s.lockOriginalPlayers(ctx, tx, start.Tickets); err != nil {
			return nil, false, err
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT IGNORE INTO match_direct_intent(kind,owner_id,request_high,request_low,payload,battle_id,cancelled,owner_account,owner_revision,created_ms) VALUES(?,?,?,?,?,0,1,'',0,"+fenceNowMsSQL+")", key.Kind, key.OwnerId, key.RequestHigh, key.RequestLow, payload); err != nil {
		return nil, false, err
	}
	current, err := readDirectTx(ctx, tx, key)
	if err != nil {
		return nil, false, err
	}
	if !bytes.Equal(current.Payload, payload) {
		return nil, false, ErrDirectConflict
	}
	if current.ExitPrepared && (start == nil || !bytes.Equal(current.StartOriginal, observed.StartOriginal)) {
		return nil, true, nil
	}
	battle, cancelled := current.BattleId, current.Cancelled
	out := &pb.CancelActivityBattleResponse{BattleId: battle}
	var verdict deadlineAbortVerdict // verdict.abort:本事务写下了截止 ABORT(而不是回放既有终局),提交成功后计数
	if battle == 0 {
		if start != nil {
			err = closeDirectPendingTx(ctx, tx, current, start.Tickets)
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE match_direct_intent SET cancelled=1 WHERE kind=? AND owner_id=? AND request_high=? AND request_low=?", key.Kind, key.OwnerId, key.RequestHigh, key.RequestLow)
		}
		if err != nil {
			return nil, false, err
		}
		out.RequestCancelled = true
	} else {
		if cancelled {
			return nil, false, errors.New("cancelled activity intent carries a formation, keeping the original for handling")
		}
		formation, readErr := scanFormation(tx.QueryRowContext(ctx, "SELECT "+formationColumns+" FROM match_formation WHERE battle_id=? FOR UPDATE", battle))
		if readErr != nil {
			return nil, false, readErr
		}
		out.FormationState = formation.State
		if start == nil || start.Formation.BattleId != formation.BattleId || start.Formation.OperationId != formation.OperationId {
			return nil, false, ErrDirectConflict
		}
		if formation.BattleId != evidenceBattle {
			evidence = DeadlineEvidenceUndetermined
		}
		out.TerminalDecision, verdict, err = s.abortTerminalTx(ctx, tx, formation, evidence)
		if err != nil {
			return nil, false, err
		}
		if out.TerminalDecision == pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT {
			out.FormationState = 5
		}
		// 无持久Create才证明发房前中止；已有Create的旧state5不能被旧调用方
		// 仅凭状态号当作战斗后安全取消。新协议必须取得同事务SQL ABORT。
		if out.FormationState == 5 && len(formation.CreateRequest) != 0 && out.TerminalDecision != pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT {
			return nil, false, errors.New("Create original exists without a persisted ABORT, cancel outcome stays UNKNOWN")
		}
		if out.FormationState < 1 || out.FormationState > 5 {
			return nil, false, errors.New("activity original formation state invalid")
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, false, err
	}
	if verdict.abort {
		observeDeadlineAbort(battle, verdict, evidence, terminalAbortCancel)
	}
	return out, false, nil
}
