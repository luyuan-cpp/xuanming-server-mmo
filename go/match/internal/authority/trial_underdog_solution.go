package authority

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"strings"

	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"

	"google.golang.org/protobuf/proto"
)

const (
	// MaxTrialUnderdogSolutionsPerEntry 每个试炼志关卡全服保留的《最低修为破关解法录》席位数。
	MaxTrialUnderdogSolutionsPerEntry = 5
	trialUnderdogReadBound            = 32
)

func formatUint32CSV(values []uint32, maxItems int) string {
	if len(values) == 0 || maxItems <= 0 {
		return ""
	}
	var b strings.Builder
	limit := len(values)
	if limit > maxItems {
		limit = maxItems
	}
	for i := 0; i < limit; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(values[i]), 10))
	}
	return b.String()
}

func parseUint32CSV(raw string) []uint32 {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]uint32, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		v, err := strconv.ParseUint(p, 10, 32)
		if err == nil && v > 0 {
			out = append(out, uint32(v))
		}
	}
	return out
}

func isBetterTrialUnderdog(newScore, newRounds uint32, newMs uint64, oldScore, oldRounds uint32, oldMs uint64) bool {
	if newScore != oldScore {
		return newScore < oldScore
	}
	if newRounds != oldRounds {
		return newRounds < oldRounds
	}
	return newMs < oldMs
}

// recordTrialUnderdogSolutionTx 在终局事务内维护《全服最低修为破关解法录》Top 5；录像引用数的增减记进 refs，由调用方在事务末尾一次改完。
// 仅准入单人携宠/无宠 PVE 试炼志有效胜局（PVE_SOLO、未逃跑、journal_entry_id != 0、entry_power_score > 0 且本局已成功落盘战报正文）。
func (s *Store) recordTrialUnderdogSolutionTx(
	ctx context.Context,
	tx *sql.Tx,
	f *pb.MatchFormationRecord,
	event *kafkapb.BattleResultEvent,
	reportStored bool,
	refs map[uint64]int64,
	stamp uint64,
) error {
	if f == nil || event == nil || !reportStored {
		return nil
	}
	if pb.MatchMode(event.GetMatchMode()) != pb.MatchMode_MATCH_MODE_PVE_SOLO {
		return nil
	}
	if len(event.GetSettlements()) != 1 {
		return nil
	}
	st := event.GetSettlements()[0]
	if !isTrialVictoryForPlayer(event, st) {
		return nil
	}
	facts := st.GetTrialFacts()
	entryID := facts.GetJournalEntryId()
	powerScore := st.GetEntryPowerScore()
	if powerScore == 0 {
		powerScore = facts.GetEntryPowerScore()
	}
	if entryID == 0 || powerScore == 0 || event.GetTotalRounds() == 0 {
		return nil
	}

	original := &battlepb.CreateBattleRequest{}
	_ = proto.Unmarshal(f.CreateRequest, original)
	playerName := st.GetPlayerDisplayName()
	var formationID uint32
	var coreSkills []uint32
	for _, snap := range original.GetPlayers() {
		if snap.GetPlayerId() == st.GetPlayerId() {
			if playerName == "" {
				playerName = snap.GetPlayerName()
			}
			formationID = snap.GetFormationId()
			for _, sid := range snap.GetSkillTableIds() {
				if sid != 0 && len(coreSkills) < 4 {
					coreSkills = append(coreSkills, sid)
				}
			}
			break
		}
	}
	if len(st.GetCoreSkillIds()) > 0 {
		coreSkills = st.GetCoreSkillIds()
	}
	artifacts := append([]uint32(nil), facts.GetUsedArtifactEffectIds()...)
	sort.Slice(artifacts, func(i, j int) bool { return artifacts[i] < artifacts[j] })

	// 先用 lockRowTx 锁住本关卡的 player_id=0 闸门行，使 TiDB READ COMMITTED 下同一关卡的首条插入与 Top 5 挤出严格串行。
	var gateEntry uint32
	if err := lockRowTx(ctx, tx,
		"SELECT journal_entry_id FROM match_trial_underdog_solution WHERE journal_entry_id=? AND player_id=0 FOR UPDATE",
		"INSERT INTO match_trial_underdog_solution(journal_entry_id,player_id) VALUES(?,0) ON DUPLICATE KEY UPDATE journal_entry_id=journal_entry_id",
		[]any{entryID}, &gateEntry,
	); err != nil {
		return err
	}

	rows, err := tx.QueryContext(ctx,
		"SELECT player_id,player_name,battle_id,entry_power_score,restraint_tier,vow_mask,total_rounds,formation_id,core_skill_ids,artifact_effect_ids,season_seal_id,pet_table_id,achieved_ms "+
			"FROM match_trial_underdog_solution WHERE journal_entry_id=? AND player_id>0 ORDER BY entry_power_score ASC,total_rounds ASC,player_id ASC LIMIT ?",
		entryID, trialUnderdogReadBound,
	)
	if err != nil {
		return err
	}
	var current []*pb.MatchTrialUnderdogSolutionRecord
	for rows.Next() {
		rec := &pb.MatchTrialUnderdogSolutionRecord{JournalEntryId: entryID}
		if err = rows.Scan(
			&rec.PlayerId, &rec.PlayerName, &rec.BattleId, &rec.EntryPowerScore,
			&rec.RestraintTier, &rec.VowMask, &rec.TotalRounds, &rec.FormationId,
			&rec.CoreSkillIds, &rec.ArtifactEffectIds, &rec.SeasonSealId, &rec.PetTableId, &rec.AchievedMs,
		); err != nil {
			rows.Close()
			return err
		}
		current = append(current, rec)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	candidate := &pb.MatchTrialUnderdogSolutionRecord{
		JournalEntryId:    entryID,
		PlayerId:          st.GetPlayerId(),
		PlayerName:        playerName,
		BattleId:          f.BattleId,
		EntryPowerScore:   powerScore,
		RestraintTier:     facts.GetRestraintTier(),
		VowMask:           facts.GetChallengeVowMask(),
		TotalRounds:       event.GetTotalRounds(),
		FormationId:       formationID,
		CoreSkillIds:      formatUint32CSV(coreSkills, 4),
		ArtifactEffectIds: formatUint32CSV(artifacts, 2),
		SeasonSealId:      facts.GetUsedSeasonSealId(),
		PetTableId:        facts.GetUsedPetTableId(),
		AchievedMs:        stamp,
	}

	var oldSamePlayer *pb.MatchTrialUnderdogSolutionRecord
	merged := make([]*pb.MatchTrialUnderdogSolutionRecord, 0, len(current)+1)
	for _, existing := range current {
		if existing.PlayerId == candidate.PlayerId {
			oldSamePlayer = existing
			if isBetterTrialUnderdog(candidate.EntryPowerScore, candidate.TotalRounds, candidate.AchievedMs,
				existing.EntryPowerScore, existing.TotalRounds, existing.AchievedMs) {
				merged = append(merged, candidate)
			} else {
				return nil
			}
			continue
		}
		merged = append(merged, existing)
	}
	if oldSamePlayer == nil {
		merged = append(merged, candidate)
	}

	sort.Slice(merged, func(i, j int) bool {
		a, b := merged[i], merged[j]
		if a.EntryPowerScore != b.EntryPowerScore {
			return a.EntryPowerScore < b.EntryPowerScore
		}
		if a.TotalRounds != b.TotalRounds {
			return a.TotalRounds < b.TotalRounds
		}
		if a.AchievedMs != b.AchievedMs {
			return a.AchievedMs < b.AchievedMs
		}
		return a.PlayerId < b.PlayerId
	})

	keptCandidate := false
	var keepers []*pb.MatchTrialUnderdogSolutionRecord
	var evicted []*pb.MatchTrialUnderdogSolutionRecord
	for idx, rec := range merged {
		if idx < MaxTrialUnderdogSolutionsPerEntry {
			keepers = append(keepers, rec)
			if rec.PlayerId == candidate.PlayerId && rec.BattleId == candidate.BattleId {
				keptCandidate = true
			}
		} else {
			evicted = append(evicted, rec)
		}
	}
	if !keptCandidate {
		return nil
	}
	sort.Slice(evicted, func(i, j int) bool { return evicted[i].PlayerId < evicted[j].PlayerId })

	refs[candidate.BattleId]++
	if oldSamePlayer != nil {
		refs[oldSamePlayer.BattleId]--
	}
	for _, victim := range evicted {
		if victim.PlayerId == candidate.PlayerId {
			continue
		}
		res, delErr := tx.ExecContext(ctx,
			"DELETE FROM match_trial_underdog_solution WHERE journal_entry_id=? AND player_id=?",
			entryID, victim.PlayerId,
		)
		if delErr != nil {
			return delErr
		}
		if n, _ := res.RowsAffected(); n == 1 {
			refs[victim.BattleId]--
		}
	}

	_, err = tx.ExecContext(ctx,
		"INSERT INTO match_trial_underdog_solution(journal_entry_id,player_id,player_name,battle_id,entry_power_score,restraint_tier,vow_mask,total_rounds,formation_id,core_skill_ids,artifact_effect_ids,season_seal_id,pet_table_id,achieved_ms) "+
			"VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) "+
			"ON DUPLICATE KEY UPDATE player_name=VALUES(player_name),battle_id=VALUES(battle_id),entry_power_score=VALUES(entry_power_score),restraint_tier=VALUES(restraint_tier),vow_mask=VALUES(vow_mask),total_rounds=VALUES(total_rounds),formation_id=VALUES(formation_id),core_skill_ids=VALUES(core_skill_ids),artifact_effect_ids=VALUES(artifact_effect_ids),season_seal_id=VALUES(season_seal_id),pet_table_id=VALUES(pet_table_id),achieved_ms=VALUES(achieved_ms)",
		candidate.JournalEntryId, candidate.PlayerId, candidate.PlayerName, candidate.BattleId,
		candidate.EntryPowerScore, candidate.RestraintTier, candidate.VowMask, candidate.TotalRounds,
		candidate.FormationId, candidate.CoreSkillIds, candidate.ArtifactEffectIds,
		candidate.SeasonSealId, candidate.PetTableId, candidate.AchievedMs,
	)
	return err
}

// ListTrialUnderdogSolutions 读取指定试炼志关卡的 Top 5《最低修为破关解法录》。
func (s *Store) ListTrialUnderdogSolutions(ctx context.Context, journalEntryID uint32) ([]*pb.TrialUnderdogSolutionView, error) {
	if s == nil || s.DB == nil {
		return nil, errors.New("trial underdog solution store is not configured")
	}
	if journalEntryID == 0 {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx,
		"SELECT player_id,player_name,battle_id,entry_power_score,restraint_tier,vow_mask,total_rounds,formation_id,core_skill_ids,artifact_effect_ids,season_seal_id,pet_table_id,achieved_ms "+
			"FROM match_trial_underdog_solution WHERE journal_entry_id=? AND player_id>0 ORDER BY entry_power_score ASC,total_rounds ASC,achieved_ms ASC,player_id ASC LIMIT ?", // 与挤出的次序相同
		journalEntryID, MaxTrialUnderdogSolutionsPerEntry,
	)
	if err != nil {
		return nil, err
	}
	var out []*pb.TrialUnderdogSolutionView
	for rows.Next() {
		view := &pb.TrialUnderdogSolutionView{JournalEntryId: journalEntryID}
		var coreCSV, artCSV string
		if err = rows.Scan(
			&view.PlayerId, &view.PlayerName, &view.BattleId, &view.EntryPowerScore,
			&view.RestraintTier, &view.VowMask, &view.TotalRounds, &view.FormationId,
			&coreCSV, &artCSV, &view.SeasonSealId, &view.PetTableId, &view.AchievedMs,
		); err != nil {
			rows.Close()
			return nil, err
		}
		view.CoreSkillIds = parseUint32CSV(coreCSV)
		view.ArtifactEffectIds = parseUint32CSV(artCSV)
		out = append(out, view)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) isTrialUnderdogReplayAllowed(ctx context.Context, battleID uint64) (bool, error) {
	if battleID == 0 {
		return false, nil
	}
	var marker int
	err := s.DB.QueryRowContext(ctx,
		"SELECT 1 FROM match_trial_underdog_solution WHERE battle_id=? AND player_id>0 LIMIT 1",
		battleID,
	).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// purgeTrialUnderdogSolutionsTx 删角收尾:删掉他在《最低修为破关解法录》里的全部名次,录像引用并进 released 一起放。
// 只清名字不够:这是单人局,行和录像都只属于他一个人,录像里也有他的名字,名次占着引用,别人就一直点得开。
// 每关至多一行,行数由试炼志的关卡数定,一次删完;不设读取上限,上限会在加关之后悄悄漏掉后面的关。
func purgeTrialUnderdogSolutionsTx(ctx context.Context, tx *sql.Tx, player uint64, released map[uint64]uint32) error {
	rows, err := tx.QueryContext(ctx, "SELECT journal_entry_id,battle_id FROM match_trial_underdog_solution WHERE player_id=? ORDER BY journal_entry_id", player)
	if err != nil {
		return err
	}
	type solution struct {
		entryID  uint32
		battleID uint64
	}
	var his []solution
	for rows.Next() {
		var one solution
		if err = rows.Scan(&one.entryID, &one.battleID); err != nil {
			rows.Close()
			return err
		}
		his = append(his, one)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, one := range his {
		result, err := tx.ExecContext(ctx, "DELETE FROM match_trial_underdog_solution WHERE journal_entry_id=? AND player_id=?", one.entryID, player)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 { // 刚被别人挤下榜的,引用由挤他的那一局放
			released[one.battleID]++
		}
	}
	return nil
}
