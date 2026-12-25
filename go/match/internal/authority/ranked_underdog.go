package authority

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"

	"google.golang.org/protobuf/proto"
)

const (
	// MaxRankedUnderdogBattlesPerSeason 每个论剑赛季保留的「以弱胜强神局」席位数。
	MaxRankedUnderdogBattlesPerSeason = 10
	rankedUnderdogMinDeficitPct       = 12
	rankedUnderdogRequiredEquipSlots  = 8
	rankedUnderdogMinRounds           = 4
	rankedUnderdogReadBound           = 32
)

func isBetterRankedUnderdog(a, b *pb.MatchRankedUnderdogBattleRecord) bool {
	if a.UnderdogDeficitPct != b.UnderdogDeficitPct {
		return a.UnderdogDeficitPct > b.UnderdogDeficitPct
	}
	if a.WinnerRatingCenti != b.WinnerRatingCenti {
		return a.WinnerRatingCenti > b.WinnerRatingCenti
	}
	if a.TotalRounds != b.TotalRounds {
		return a.TotalRounds < b.TotalRounds
	}
	return a.BattleId < b.BattleId
}

// recordRankedUnderdogBattleTx 在论剑评分入账时检查本局是否满足「以弱胜强神局」四重防假赛门禁：
// 1. 正式真养成论剑决出胜负，且胜方反杀幅度 underdog_deficit_pct >= 12%；
// 2. 胜方代表玩家穿满 8 部位正式装备（worn_formal_equip_count >= 8）且携带首发出战灵宠（starter_pet_table_id != 0）；
// 3. 对局打满 >= 4 回合，且败方无人中途逃跑或投降；
// 4. match_battle_report 存在该局录像正文（入榜 ref_count +1，挤出 Top 10 时 ref_count -1）。
func (s *Store) recordRankedUnderdogBattleTx(
	ctx context.Context,
	tx *sql.Tx,
	seasonID, teamSize uint32,
	rctx *battlepb.RankedMatchContext,
	f *pb.MatchFormationRecord,
	event *kafkapb.BattleResultEvent,
	afterRatings map[uint64]int64,
	stamp uint64,
) error {
	if seasonID == 0 || rctx == nil || rctx.GetUseFreePreset() || event == nil {
		return nil
	}
	if event.GetTotalRounds() < rankedUnderdogMinRounds {
		return nil
	}
	outcome := event.GetOutcome()
	if outcome != battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN &&
		outcome != battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN {
		return nil
	}
	winningTeam := uint32(0)
	if outcome == battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN {
		winningTeam = 1
	}

	var bestWinner *battlepb.BattleSettlementData
	var bestRating int64
	for _, st := range event.GetSettlements() {
		if st == nil {
			continue
		}
		if st.GetPlayerTeamIndex() != winningTeam {
			if st.GetFled() || st.GetSurrendered() {
				return nil
			}
			continue
		}
		if st.GetFled() || st.GetSurrendered() {
			continue
		}
		if st.GetUnderdogDeficitPct() < rankedUnderdogMinDeficitPct ||
			st.GetWornFormalEquipCount() < rankedUnderdogRequiredEquipSlots ||
			st.GetStarterPetTableId() == 0 {
			continue
		}
		rating := afterRatings[st.GetPlayerId()]
		if bestWinner == nil ||
			st.GetUnderdogDeficitPct() > bestWinner.GetUnderdogDeficitPct() ||
			(st.GetUnderdogDeficitPct() == bestWinner.GetUnderdogDeficitPct() && rating > bestRating) {
			bestWinner = st
			bestRating = rating
		}
	}
	if bestWinner == nil {
		return nil
	}

	// 序列化同一赛季的以弱胜强榜单写操作，防多副本并发挤出同一第 10 名导致引用数多扣。
	var lockedSeason uint32
	if err := tx.QueryRowContext(ctx,
		"SELECT season_id FROM match_ranked_season WHERE season_id=? FOR UPDATE",
		seasonID,
	).Scan(&lockedSeason); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}

	var reportMarker int
	if err := tx.QueryRowContext(ctx,
		"SELECT 1 FROM match_battle_report WHERE battle_id=?",
		event.GetBattleId(),
	).Scan(&reportMarker); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}

	var formationID uint32
	if f != nil && len(f.CreateRequest) > 0 {
		orig := &battlepb.CreateBattleRequest{}
		if proto.Unmarshal(f.CreateRequest, orig) == nil {
			for _, snap := range orig.GetPlayers() {
				if snap.GetPlayerId() == bestWinner.GetPlayerId() {
					formationID = snap.GetFormationId()
					break
				}
			}
		}
	}

	rows, err := tx.QueryContext(ctx,
		"SELECT battle_id,winner_player_id,winner_player_name,winner_rating_centi,team_size,total_rounds,entry_power_score,opponent_avg_power_score,underdog_deficit_pct,formation_id,season_seal_id,starter_pet_table_id,core_skill_ids,achieved_ms "+
			"FROM match_ranked_underdog_battle WHERE season_id=? ORDER BY underdog_deficit_pct DESC,winner_rating_centi DESC,battle_id ASC LIMIT ?",
		seasonID, rankedUnderdogReadBound,
	)
	if err != nil {
		return err
	}
	var current []*pb.MatchRankedUnderdogBattleRecord
	for rows.Next() {
		rec := &pb.MatchRankedUnderdogBattleRecord{SeasonId: seasonID}
		if err = rows.Scan(
			&rec.BattleId, &rec.WinnerPlayerId, &rec.WinnerPlayerName, &rec.WinnerRatingCenti,
			&rec.TeamSize, &rec.TotalRounds, &rec.EntryPowerScore, &rec.OpponentAvgPowerScore,
			&rec.UnderdogDeficitPct, &rec.FormationId, &rec.SeasonSealId, &rec.StarterPetTableId,
			&rec.CoreSkillIds, &rec.AchievedMs,
		); err != nil {
			rows.Close()
			return err
		}
		if rec.BattleId == event.GetBattleId() {
			rows.Close()
			return nil
		}
		current = append(current, rec)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	candidate := &pb.MatchRankedUnderdogBattleRecord{
		SeasonId:              seasonID,
		BattleId:              event.GetBattleId(),
		WinnerPlayerId:        bestWinner.GetPlayerId(),
		WinnerPlayerName:      bestWinner.GetPlayerDisplayName(),
		WinnerRatingCenti:     bestRating,
		TeamSize:              teamSize,
		TotalRounds:           event.GetTotalRounds(),
		EntryPowerScore:       bestWinner.GetEntryPowerScore(),
		OpponentAvgPowerScore: bestWinner.GetOpponentAvgPowerScore(),
		UnderdogDeficitPct:    bestWinner.GetUnderdogDeficitPct(),
		FormationId:           formationID,
		SeasonSealId:          bestWinner.GetFinalSeasonSealId(),
		StarterPetTableId:     bestWinner.GetStarterPetTableId(),
		CoreSkillIds:          formatUint32CSV(bestWinner.GetCoreSkillIds(), 4),
		AchievedMs:            stamp,
	}

	removed, err := removedPlayers(ctx, tx, []uint64{candidate.WinnerPlayerId})
	if err != nil {
		return err
	}
	if removed[candidate.WinnerPlayerId] {
		candidate.WinnerPlayerName = ""
	}

	merged := append(current, candidate)
	sort.Slice(merged, func(i, j int) bool {
		return isBetterRankedUnderdog(merged[i], merged[j])
	})

	keptCandidate := false
	var evicted []*pb.MatchRankedUnderdogBattleRecord
	for idx, rec := range merged {
		if idx < MaxRankedUnderdogBattlesPerSeason {
			if rec.BattleId == candidate.BattleId {
				keptCandidate = true
			}
		} else {
			evicted = append(evicted, rec)
		}
	}
	if !keptCandidate {
		return nil
	}
	sort.Slice(evicted, func(i, j int) bool { return evicted[i].BattleId < evicted[j].BattleId })

	refDelta := map[uint64]int64{candidate.BattleId: 1}
	for _, victim := range evicted {
		if victim.BattleId == candidate.BattleId {
			continue
		}
		res, delErr := tx.ExecContext(ctx,
			"DELETE FROM match_ranked_underdog_battle WHERE season_id=? AND battle_id=?",
			seasonID, victim.BattleId,
		)
		if delErr != nil {
			return delErr
		}
		if n, _ := res.RowsAffected(); n == 1 && victim.BattleId != 0 {
			refDelta[victim.BattleId]--
		}
	}

	if _, err = tx.ExecContext(ctx,
		"INSERT INTO match_ranked_underdog_battle(season_id,battle_id,winner_player_id,winner_player_name,winner_rating_centi,team_size,total_rounds,entry_power_score,opponent_avg_power_score,underdog_deficit_pct,formation_id,season_seal_id,starter_pet_table_id,core_skill_ids,achieved_ms) "+
			"VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		candidate.SeasonId, candidate.BattleId, candidate.WinnerPlayerId, candidate.WinnerPlayerName,
		candidate.WinnerRatingCenti, candidate.TeamSize, candidate.TotalRounds,
		candidate.EntryPowerScore, candidate.OpponentAvgPowerScore, candidate.UnderdogDeficitPct,
		candidate.FormationId, candidate.SeasonSealId, candidate.StarterPetTableId,
		candidate.CoreSkillIds, candidate.AchievedMs,
	); err != nil {
		return err
	}

	return adjustBattleReportRefCountsTx(ctx, tx, refDelta)
}

func (s *Store) loadTopRankedUnderdogBattles(ctx context.Context, seasonID uint32, limit int) ([]*pb.RankedUnderdogBattleView, error) {
	if s == nil || s.DB == nil || seasonID == 0 || limit <= 0 {
		return nil, nil
	}
	if limit > MaxRankedUnderdogBattlesPerSeason {
		limit = MaxRankedUnderdogBattlesPerSeason
	}
	rows, err := s.DB.QueryContext(ctx,
		"SELECT battle_id,winner_player_id,winner_player_name,winner_rating_centi,team_size,total_rounds,entry_power_score,opponent_avg_power_score,underdog_deficit_pct,formation_id,season_seal_id,starter_pet_table_id,core_skill_ids,achieved_ms "+
			"FROM match_ranked_underdog_battle WHERE season_id=? ORDER BY underdog_deficit_pct DESC,winner_rating_centi DESC,battle_id ASC LIMIT ?",
		seasonID, limit,
	)
	if err != nil {
		return nil, err
	}
	var out []*pb.RankedUnderdogBattleView
	for rows.Next() {
		v := &pb.RankedUnderdogBattleView{}
		var coreCSV string
		if err = rows.Scan(
			&v.BattleId, &v.WinnerPlayerId, &v.WinnerPlayerName, &v.WinnerRatingCenti,
			&v.TeamSize, &v.TotalRounds, &v.EntryPowerScore, &v.OpponentAvgPowerScore,
			&v.UnderdogDeficitPct, &v.FormationId, &v.SeasonSealId, &v.StarterPetTableId,
			&coreCSV, &v.AchievedMs,
		); err != nil {
			rows.Close()
			return nil, err
		}
		v.CoreSkillIds = parseUint32CSV(coreCSV)
		out = append(out, v)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) isRankedUnderdogReplayAllowed(ctx context.Context, battleID uint64) (bool, error) {
	if battleID == 0 {
		return false, nil
	}
	var marker int
	err := s.DB.QueryRowContext(ctx,
		"SELECT 1 FROM match_ranked_underdog_battle WHERE battle_id=? LIMIT 1",
		battleID,
	).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func clearRankedUnderdogPlayerNamesTx(ctx context.Context, tx *sql.Tx, player uint64) error {
	rows, err := tx.QueryContext(ctx,
		"SELECT season_id,battle_id FROM match_ranked_underdog_battle WHERE winner_player_id=? ORDER BY season_id ASC,battle_id ASC LIMIT ?",
		player, rankedUnderdogReadBound,
	)
	if err != nil {
		return err
	}
	type rowKey struct {
		seasonID uint32
		battleID uint64
	}
	var keys []rowKey
	for rows.Next() {
		var k rowKey
		if err = rows.Scan(&k.seasonID, &k.battleID); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, k)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err = tx.ExecContext(ctx,
			"UPDATE match_ranked_underdog_battle SET winner_player_name='' WHERE season_id=? AND battle_id=?",
			k.seasonID, k.battleID,
		); err != nil {
			return err
		}
	}
	return nil
}

func releaseSeasonUnderdogReplaysTx(ctx context.Context, tx *sql.Tx, seasonID uint32) error {
	rows, err := tx.QueryContext(ctx,
		"SELECT battle_id FROM match_ranked_underdog_battle WHERE season_id=? ORDER BY battle_id LIMIT ?",
		seasonID, rankedUnderdogReadBound,
	)
	if err != nil {
		return err
	}
	var battleIDs []uint64
	for rows.Next() {
		var bid uint64
		if err = rows.Scan(&bid); err != nil {
			rows.Close()
			return err
		}
		if bid != 0 {
			battleIDs = append(battleIDs, bid)
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(battleIDs) == 0 {
		return nil
	}
	released := make(map[uint64]uint32, len(battleIDs))
	for _, bid := range battleIDs {
		res, delErr := tx.ExecContext(ctx,
			"DELETE FROM match_ranked_underdog_battle WHERE season_id=? AND battle_id=?",
			seasonID, bid,
		)
		if delErr != nil {
			return delErr
		}
		if n, _ := res.RowsAffected(); n == 1 {
			released[bid]++
		}
	}
	return releaseBattleReportsTx(ctx, tx, released)
}
