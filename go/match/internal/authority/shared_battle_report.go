package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"

	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"

	"google.golang.org/protobuf/proto"
)

const (
	// MaxSharedBattleReportsPerPlayer 每名玩家同时保有的通用战报分享帖上限；超出按最旧 FIFO 淘汰并释放录像引用。
	MaxSharedBattleReportsPerPlayer = 10
	// SharedBattleReportTTLMs 通用战报分享帖有效期（14 天，毫秒）。
	SharedBattleReportTTLMs     uint64 = 14 * 24 * 60 * 60 * 1000
	sharedBattleReportReadBound        = 32
)

var (
	// ErrSharedBattleReportNotFound 战报分享帖不存在、已过期或对应录像正文已不存在。
	ErrSharedBattleReportNotFound = errors.New("shared battle report card not found or expired")
	// ErrBattleShareNotEligible 目标对局不在本人战报列表或未保存录像正文。
	ErrBattleShareNotEligible = errors.New("battle is not eligible for shared replay card")
)

// CreateBattleShareCard 将本人参战且存有录像正文的任意一场战报（论剑反杀、切磋、生死状、试炼等）签发为 14 天可分享卡（#BR:<share_id>#）。
// 同一 (owner_player_id, battle_id) 未过期时幂等复用，不重复累加 ref_count；新签发同事务 ref_count +1 并 FIFO 淘汰超出 10 张的旧卡。
func (s *Store) CreateBattleShareCard(
	ctx context.Context,
	ownerPlayerID, battleID, newShareID uint64,
) (*pb.BattleShareCardView, error) {
	if s == nil || s.DB == nil {
		return nil, errors.New("shared battle report store is not configured")
	}
	if ownerPlayerID == 0 || battleID == 0 {
		return nil, ErrBattleShareNotEligible
	}
	if newShareID == 0 {
		return nil, errors.New("shared battle report: share id must be minted before the transaction")
	}
	var out *pb.BattleShareCardView
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		view, err := s.createBattleShareCardTx(ctx, tx, ownerPlayerID, battleID, newShareID)
		if err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		out = view
		return nil
	})
	return out, err
}

func (s *Store) createBattleShareCardTx(
	ctx context.Context,
	tx *sql.Tx,
	ownerPlayerID, battleID, newShareID uint64,
) (*pb.BattleShareCardView, error) {
	if err := s.lockActor(ctx, tx, ownerPlayerID); err != nil {
		return nil, err
	}
	var nowMs uint64
	if err := tx.QueryRowContext(ctx, "SELECT "+fenceNowMsSQL).Scan(&nowMs); err != nil {
		return nil, err
	}

	// 1. 核验本人参战列表包含该局，防越权把他人未公开对局签成分享帖。
	var summaryBytes []byte
	if err := tx.QueryRowContext(ctx,
		"SELECT summary FROM match_player_battle_report WHERE player_id=? AND battle_id=? LIMIT 1",
		ownerPlayerID, battleID,
	).Scan(&summaryBytes); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBattleShareNotEligible
	} else if err != nil {
		return nil, err
	}
	reportSummary := &pb.BattleReportSummary{}
	if err := proto.Unmarshal(summaryBytes, reportSummary); err != nil {
		return nil, fmt.Errorf("corrupt player battle report summary %d: %w", battleID, err)
	}

	// 2. 在本人角色护栏锁下读取当前全部分享帖（最多 10 张），先做幂等复用，再收集过期与待淘汰项。
	rows, err := tx.QueryContext(ctx,
		"SELECT share_id,battle_id,expires_ms,card_view FROM match_shared_battle_report WHERE owner_player_id=? ORDER BY created_ms ASC,share_id ASC LIMIT ?",
		ownerPlayerID, sharedBattleReportReadBound,
	)
	if err != nil {
		return nil, err
	}
	type existingShare struct {
		shareID   uint64
		battleID  uint64
		expiresMs uint64
		viewBytes []byte
	}
	var allCards []existingShare
	for rows.Next() {
		var c existingShare
		if err = rows.Scan(&c.shareID, &c.battleID, &c.expiresMs, &c.viewBytes); err != nil {
			rows.Close()
			return nil, err
		}
		allCards = append(allCards, c)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}

	var liveCards []existingShare
	var evictCards []existingShare
	for _, c := range allCards {
		if c.expiresMs <= nowMs {
			evictCards = append(evictCards, c)
			continue
		}
		if c.battleID == battleID {
			reused := &pb.BattleShareCardView{}
			if err = proto.Unmarshal(c.viewBytes, reused); err != nil {
				return nil, fmt.Errorf("corrupt shared battle report card %d: %w", c.shareID, err)
			}
			return reused, nil
		}
		liveCards = append(liveCards, c)
	}

	// 3. 确认录像正文真实存在，无录像正文不允许签发回放分享卡。不用锁：他的列表行占着一份引用，删那一行要先锁他的护栏行，
	// 所以正文在本事务里不会没；在这里先锁它，末尾按 battle_id 升序改引用数的次序就乱了。
	var reportMarker int
	if err = tx.QueryRowContext(ctx, "SELECT 1 FROM match_battle_report WHERE battle_id=?", battleID).Scan(&reportMarker); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBattleShareNotEligible
	} else if err != nil {
		return nil, err
	}

	// 4. 尝试从终局原件补充本人修为分、反杀幅度与试炼信息（原件若已过保留期被清理则仅用 summary 基线）。
	var ownerName string
	var ownerTeamIndex uint32
	for _, m := range reportSummary.GetMembers() {
		if m.GetPlayerId() == ownerPlayerID {
			ownerName = m.GetName()
			ownerTeamIndex = m.GetTeamIndex()
			break
		}
	}
	var entryPower, oppPower, deficitPct, journalEntryID, vowMask, restraintTier uint32
	var rawCompletion []byte
	var decision uint32
	err = tx.QueryRowContext(ctx,
		"SELECT raw_payload,decision FROM match_battle_completion WHERE battle_id=?",
		battleID,
	).Scan(&rawCompletion, &decision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil &&
		decision == uint32(pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE) &&
		len(rawCompletion) > 0 {
		event := &kafkapb.BattleResultEvent{}
		if proto.Unmarshal(rawCompletion, event) == nil {
			for _, st := range event.GetSettlements() {
				if st.GetPlayerId() == ownerPlayerID {
					entryPower = st.GetEntryPowerScore()
					oppPower = st.GetOpponentAvgPowerScore()
					deficitPct = st.GetUnderdogDeficitPct()
					if ownerName == "" {
						ownerName = st.GetPlayerDisplayName()
					}
					if st.GetTrialFacts() != nil {
						journalEntryID = st.GetTrialFacts().GetJournalEntryId()
						vowMask = st.GetTrialFacts().GetChallengeVowMask()
						restraintTier = st.GetTrialFacts().GetRestraintTier()
					}
					break
				}
			}
		}
	}

	for len(liveCards) >= MaxSharedBattleReportsPerPlayer {
		evictCards = append(evictCards, liveCards[0])
		liveCards = liveCards[1:]
	}
	sort.Slice(evictCards, func(i, j int) bool { return evictCards[i].shareID < evictCards[j].shareID })
	refDelta := map[uint64]int64{battleID: 1}
	for _, victim := range evictCards {
		res, delErr := tx.ExecContext(ctx,
			"DELETE FROM match_shared_battle_report WHERE share_id=? AND owner_player_id=?",
			victim.shareID, ownerPlayerID,
		)
		if delErr != nil {
			return nil, delErr
		}
		if n, _ := res.RowsAffected(); n == 1 {
			v := &pb.BattleShareCardView{}
			if proto.Unmarshal(victim.viewBytes, v) == nil && v.GetHasReplay() {
				refDelta[victim.battleID]--
			}
		}
	}

	view := &pb.BattleShareCardView{
		ShareId:               newShareID,
		OwnerPlayerId:         ownerPlayerID,
		OwnerName:             ownerName,
		BattleId:              battleID,
		Mode:                  reportSummary.GetMode(),
		BattleConfigId:        reportSummary.GetBattleConfigId(),
		Outcome:               reportSummary.GetOutcome(),
		OwnerTeamIndex:        ownerTeamIndex,
		TotalRounds:           reportSummary.GetTotalRounds(),
		EntryPowerScore:       entryPower,
		OpponentAvgPowerScore: oppPower,
		UnderdogDeficitPct:    deficitPct,
		JournalEntryId:        journalEntryID,
		VowMask:               vowMask,
		RestraintTier:         restraintTier,
		HasReplay:             true,
		CreatedMs:             nowMs,
		ExpiresMs:             nowMs + SharedBattleReportTTLMs,
	}
	viewBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(view)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx,
		"INSERT INTO match_shared_battle_report(share_id,owner_player_id,battle_id,match_mode,underdog_deficit_pct,total_rounds,created_ms,expires_ms,card_view) VALUES(?,?,?,?,?,?,?,?,?)",
		view.ShareId, ownerPlayerID, battleID, uint32(view.Mode), view.UnderdogDeficitPct, view.TotalRounds, view.CreatedMs, view.ExpiresMs, viewBytes,
	); err != nil {
		return nil, err
	}
	if err = adjustBattleReportRefCountsTx(ctx, tx, refDelta); err != nil {
		return nil, err
	}
	return view, nil
}

// GetBattleShareCard 凭有效未过期的 share_id 读取战报分享帖元数据（任意登录玩家可读）。
func (s *Store) GetBattleShareCard(ctx context.Context, shareID uint64) (*pb.BattleShareCardView, error) {
	if s == nil || s.DB == nil {
		return nil, errors.New("shared battle report store is not configured")
	}
	if shareID == 0 {
		return nil, ErrSharedBattleReportNotFound
	}
	var viewBytes []byte
	err := s.DB.QueryRowContext(ctx,
		"SELECT card_view FROM match_shared_battle_report WHERE share_id=? AND expires_ms>"+fenceNowMsSQL,
		shareID,
	).Scan(&viewBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSharedBattleReportNotFound
	}
	if err != nil {
		return nil, err
	}
	view := &pb.BattleShareCardView{}
	if err = proto.Unmarshal(viewBytes, view); err != nil {
		return nil, fmt.Errorf("corrupt shared battle report card %d: %w", shareID, err)
	}
	return view, nil
}

// GetSharedBattleReplay 凭有效未过期 share_id 直接读取回放外壳（严守 BR-9，不放开裸 battle_id 枚举）。
func (s *Store) GetSharedBattleReplay(ctx context.Context, shareID uint64) (*battlepb.BattleReplayEnvelope, *pb.BattleShareCardView, error) {
	card, err := s.GetBattleShareCard(ctx, shareID)
	if err != nil {
		return nil, nil, err
	}
	var body []byte
	err = s.DB.QueryRowContext(ctx,
		"SELECT envelope FROM match_battle_report WHERE battle_id=?",
		card.GetBattleId(),
	).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrSharedBattleReportNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	envelope := &battlepb.BattleReplayEnvelope{}
	if err = proto.Unmarshal(body, envelope); err != nil {
		return nil, nil, fmt.Errorf("corrupt shared battle report body %d: %w", card.GetBattleId(), err)
	}
	return envelope, card, nil
}

func purgeSharedBattleReportsTx(ctx context.Context, tx *sql.Tx, player uint64, released map[uint64]uint32) error {
	rows, err := tx.QueryContext(ctx,
		"SELECT share_id,battle_id,card_view FROM match_shared_battle_report WHERE owner_player_id=? ORDER BY share_id LIMIT ?",
		player, sharedBattleReportReadBound,
	)
	if err != nil {
		return err
	}
	type victim struct {
		shareID   uint64
		battleID  uint64
		viewBytes []byte
	}
	var victims []victim
	for rows.Next() {
		var v victim
		if err = rows.Scan(&v.shareID, &v.battleID, &v.viewBytes); err != nil {
			rows.Close()
			return err
		}
		victims = append(victims, v)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, v := range victims {
		res, err := tx.ExecContext(ctx,
			"DELETE FROM match_shared_battle_report WHERE share_id=? AND owner_player_id=?",
			v.shareID, player,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			view := &pb.BattleShareCardView{}
			if proto.Unmarshal(v.viewBytes, view) == nil && view.GetHasReplay() {
				released[v.battleID]++
			}
		}
	}
	return nil
}
