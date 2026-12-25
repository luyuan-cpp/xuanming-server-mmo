package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"match/internal/tournament"

	"github.com/go-sql-driver/mysql"
	"google.golang.org/protobuf/proto"
	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	mailpb "proto/mail"
	pb "proto/match"
)

const (
	tournamentSeasonCols     = "season_id,season_key,rule_version,stage,registration_start_ms,qualifier_start_ms,knockout_start_ms,settle_start_ms,end_ms,battle_team_size,roster_max_size,knockout_team_count,champion_squad_id,champion_squad_name,champion_member_summary,settled_ms,updated_ms,champion_members_blob,champion_emblem_id,third_place_squad_id,third_place_squad_name,third_place_emblem_id,final_mvp_player_id,final_mvp_player_name,final_mvp_score,champion_honor_bits,knockout_ranked_count,settle_step,settle_cursor_player_id"
	tournamentSquadCols      = "squad_id,season_id,name,name_norm,captain_player_id,state,member_count,qualifier_points,qualifier_played,qualifier_wins,qualifier_losses,qualifier_draws,seed_rank,final_rank,registered_ms,updated_ms,emblem_id,honor_bits,standings_key"
	tournamentMemberCols     = "season_id,player_id,squad_id,role,starter_slot,player_name,zone_id,joined_ms,class_id,gender,appearance_id"
	tournamentInviteCols     = "squad_id,invitee_player_id,season_id,inviter_player_id,state,created_ms,expires_ms"
	tournamentMatchCols      = "match_id,season_id,phase,round_index,slot_index,squad_a_id,squad_b_id,lineup_a,lineup_b,ready_a,ready_b,state,battle_id,winner_squad_id,outcome,featured_spectate,scheduled_start_ms,deadline_ms,finished_ms,updated_ms,best_of,current_game_index,wins_a,wins_b,current_leyline_element,leyline_sequence,intermission_deadline_ms,is_third_place,mvp_player_id,mvp_player_name,mvp_squad_id,mvp_score,mvp_damage,mvp_healing,mvp_controls,banned_leyline_a,banned_leyline_b"
	tournamentMatchGameCols  = "match_id,game_index,season_id,phase,battle_id,leyline_element,winner_squad_id,outcome,finished_ms"
	tournamentRewardCols     = "season_id,player_id,tier_kind,reward_id,squad_id,final_rank,tier_id,gold_amount,attachments,title_code,badge_code,delivery_state,mail_id,claimed_ms,updated_ms,mail_title,mail_body"
	tournamentPredictionCols = "season_id,player_id,match_id,predicted_squad_id,round_index,is_third_place,player_name,result_state,earned_points,created_ms,updated_ms"
)

var (
	ErrTournamentNotOpen                 = errors.New("tournament: feature disabled")
	ErrTournamentStageClosed             = errors.New("tournament: action not allowed in current stage")
	ErrTournamentSquadNameInvalid        = errors.New("tournament: invalid or duplicate squad name")
	ErrTournamentAlreadyInSquad          = errors.New("tournament: player already in a squad this season")
	ErrTournamentSquadNotFound           = errors.New("tournament: squad not found")
	ErrTournamentNotCaptain              = errors.New("tournament: caller is not squad captain")
	ErrTournamentSquadFull               = errors.New("tournament: squad roster full")
	ErrTournamentSquadLocked             = errors.New("tournament: squad registration locked")
	ErrTournamentInviteNotFound          = errors.New("tournament: invite not found or expired")
	ErrTournamentMemberNotEnough         = errors.New("tournament: not enough squad members")
	ErrTournamentLineupInvalid           = errors.New("tournament: lineup invalid")
	ErrTournamentQualifierLimit          = errors.New("tournament: qualifier match cap reached")
	ErrTournamentMatchNotReady           = errors.New("tournament: match not ready or already finished")
	ErrTournamentAlreadyCheered          = errors.New("tournament: already cheered this season")
	ErrTournamentRewardUnavailable       = errors.New("tournament: no claimable rewards")
	ErrTournamentEmblemInvalid           = errors.New("tournament: emblem id out of [1,8]")
	ErrTournamentPredictionClosed        = errors.New("tournament: prediction window closed for match")
	ErrTournamentPredictionTargetInvalid = errors.New("tournament: predicted squad not in match")
	ErrTournamentWarmupUnavailable       = errors.New("tournament: warmup spar unavailable")
	ErrTournamentInviteeNotFound         = errors.New("tournament: invitee role not found")
	ErrTournamentInviteLimit             = errors.New("tournament: invitee has too many pending invites")
)

// tournamentPendingInviteCap 一个人同时至多有几张待应答的战队邀请。总览也只列这么多张:不设上限的话,后来的会把前面的挤出列表,
// 应邀的人永远看不见。
const tournamentPendingInviteCap = 20

// TournamentLaunchSpec 描述一场双方已就绪、可直接进入 gather 建房的锦标赛对局(V2 含 BO3 局次与五行灵脉;V3 含队徽/热身/季军战标记)。
type TournamentLaunchSpec struct {
	MatchID        uint64
	SeasonID       uint32
	Phase          pb.TournamentMatchPhase
	RoundIndex     uint32
	BattleConfigID uint32
	TeamA          []uint64
	TeamB          []uint64
	BestOf         uint32
	GameIndex      uint32
	WinsA          uint32
	WinsB          uint32
	LeylineElement battlepb.TournamentLeylineElement
	SquadAId       uint64
	SquadAName     string
	SquadAEmblemID uint32
	SquadBId       uint64
	SquadBName     string
	SquadBEmblemID uint32
	IsWarmup       bool
	IsThirdPlace   bool
	// ReadyMs 就绪时刻(对局行转 READY 时写的 updated_ms),是这次开局的意图键与释放依据(见 tournament_launch.go)。
	ReadyMs uint64
	// View 就绪那一刻的对局视图,开局成功后补上 battle_id 回给按下开始的队长。
	View *pb.TournamentMatchView
}

// SwapTournamentCatalog 在启动与表包热更时原子切换锦标赛配置目录。
func (s *Store) SwapTournamentCatalog(cat *tournament.Catalog) {
	if s != nil {
		s.tournamentCatalog.Store(cat)
	}
}

// TournamentCatalog 返回当前生效的锦标赛目录;单测未装配时回落首测默认目录。
func (s *Store) TournamentCatalog() *tournament.Catalog {
	if s == nil {
		return tournament.DefaultFallback()
	}
	if c := s.tournamentCatalog.Load(); c != nil {
		return c
	}
	return tournament.DefaultFallback()
}

func scanTournamentSeason(row scanner) (*pb.MatchTournamentSeasonRecord, error) {
	r := &pb.MatchTournamentSeasonRecord{}
	var membersBlob []byte
	var champEmblem, thirdID, thirdEmblem, finalMvpID, finalMvpScore, champHonorBits sql.NullInt64
	var thirdName, finalMvpName sql.NullString
	err := row.Scan(
		&r.SeasonId, &r.SeasonKey, &r.RuleVersion, &r.Stage,
		&r.RegistrationStartMs, &r.QualifierStartMs, &r.KnockoutStartMs, &r.SettleStartMs, &r.EndMs,
		&r.BattleTeamSize, &r.RosterMaxSize, &r.KnockoutTeamCount,
		&r.ChampionSquadId, &r.ChampionSquadName, &r.ChampionMemberSummary, &r.SettledMs, &r.UpdatedMs,
		&membersBlob,
		&champEmblem, &thirdID, &thirdName, &thirdEmblem, &finalMvpID, &finalMvpName, &finalMvpScore, &champHonorBits,
		&r.KnockoutRankedCount, &r.SettleStep, &r.SettleCursorPlayerId,
	)
	if err != nil {
		return nil, err
	}
	r.ChampionMembersBlob = membersBlob
	if champEmblem.Valid && champEmblem.Int64 > 0 {
		r.ChampionEmblemId = uint32(champEmblem.Int64)
	}
	if thirdID.Valid && thirdID.Int64 > 0 {
		r.ThirdPlaceSquadId = uint64(thirdID.Int64)
	}
	r.ThirdPlaceSquadName = thirdName.String
	if thirdEmblem.Valid && thirdEmblem.Int64 > 0 {
		r.ThirdPlaceEmblemId = uint32(thirdEmblem.Int64)
	}
	if finalMvpID.Valid && finalMvpID.Int64 > 0 {
		r.FinalMvpPlayerId = uint64(finalMvpID.Int64)
	}
	r.FinalMvpPlayerName = finalMvpName.String
	if finalMvpScore.Valid && finalMvpScore.Int64 > 0 {
		r.FinalMvpScore = uint32(finalMvpScore.Int64)
	}
	if champHonorBits.Valid && champHonorBits.Int64 > 0 {
		r.ChampionHonorBits = uint32(champHonorBits.Int64)
	}
	return r, nil
}

func scanTournamentSquad(row scanner) (*pb.MatchTournamentSquadRecord, error) {
	r := &pb.MatchTournamentSquadRecord{}
	var emblemID, honorBits sql.NullInt64
	err := row.Scan(
		&r.SquadId, &r.SeasonId, &r.Name, &r.NameNorm, &r.CaptainPlayerId, &r.State, &r.MemberCount,
		&r.QualifierPoints, &r.QualifierPlayed, &r.QualifierWins, &r.QualifierLosses, &r.QualifierDraws,
		&r.SeedRank, &r.FinalRank, &r.RegisteredMs, &r.UpdatedMs, &emblemID, &honorBits, &r.StandingsKey,
	)
	if err != nil {
		return nil, err
	}
	if emblemID.Valid && tournament.IsValidEmblemID(uint32(emblemID.Int64)) {
		r.EmblemId = uint32(emblemID.Int64)
	} else {
		r.EmblemId = tournament.DefaultEmblemID
	}
	if honorBits.Valid && honorBits.Int64 > 0 {
		r.HonorBits = uint32(honorBits.Int64)
	}
	return r, nil
}

func scanTournamentMember(row scanner) (*pb.MatchTournamentMemberRecord, error) {
	r := &pb.MatchTournamentMemberRecord{}
	var classID, gender sql.NullInt64
	var appearanceID sql.NullString
	err := row.Scan(&r.SeasonId, &r.PlayerId, &r.SquadId, &r.Role, &r.StarterSlot, &r.PlayerName, &r.ZoneId, &r.JoinedMs, &classID, &gender, &appearanceID)
	if err != nil {
		return nil, err
	}
	if classID.Valid && classID.Int64 > 0 {
		r.ClassId = uint32(classID.Int64)
	}
	if gender.Valid && gender.Int64 > 0 {
		r.Gender = uint32(gender.Int64)
	}
	r.AppearanceId = appearanceID.String
	return r, nil
}

func scanTournamentInvite(row scanner) (*pb.MatchTournamentInviteRecord, error) {
	r := &pb.MatchTournamentInviteRecord{}
	err := row.Scan(&r.SquadId, &r.InviteePlayerId, &r.SeasonId, &r.InviterPlayerId, &r.State, &r.CreatedMs, &r.ExpiresMs)
	return r, err
}

func scanTournamentMatch(row scanner) (*pb.MatchTournamentMatchRecord, error) {
	r := &pb.MatchTournamentMatchRecord{}
	var bestOf, curGame, winsA, winsB, curLeyline, intermissionDeadline sql.NullInt64
	var leylineSeq, mvpName sql.NullString
	var isThirdPlace sql.NullBool
	var mvpPlayerID, mvpSquadID, mvpScore, mvpDamage, mvpHealing, mvpControls, bannedA, bannedB sql.NullInt64
	err := row.Scan(
		&r.MatchId, &r.SeasonId, &r.Phase, &r.RoundIndex, &r.SlotIndex,
		&r.SquadAId, &r.SquadBId, &r.LineupA, &r.LineupB, &r.ReadyA, &r.ReadyB,
		&r.State, &r.BattleId, &r.WinnerSquadId, &r.Outcome, &r.FeaturedSpectate,
		&r.ScheduledStartMs, &r.DeadlineMs, &r.FinishedMs, &r.UpdatedMs,
		&bestOf, &curGame, &winsA, &winsB, &curLeyline, &leylineSeq, &intermissionDeadline,
		&isThirdPlace, &mvpPlayerID, &mvpName, &mvpSquadID, &mvpScore, &mvpDamage, &mvpHealing, &mvpControls,
		&bannedA, &bannedB,
	)
	if err != nil {
		return nil, err
	}
	if bestOf.Valid && bestOf.Int64 > 0 {
		r.BestOf = uint32(bestOf.Int64)
	} else {
		r.BestOf = 1
	}
	if curGame.Valid && curGame.Int64 > 0 {
		r.CurrentGameIndex = uint32(curGame.Int64)
	} else {
		r.CurrentGameIndex = 1
	}
	if winsA.Valid && winsA.Int64 > 0 {
		r.WinsA = uint32(winsA.Int64)
	}
	if winsB.Valid && winsB.Int64 > 0 {
		r.WinsB = uint32(winsB.Int64)
	}
	if curLeyline.Valid && curLeyline.Int64 > 0 {
		r.CurrentLeylineElement = uint32(curLeyline.Int64)
	}
	r.LeylineSequence = leylineSeq.String
	if intermissionDeadline.Valid && intermissionDeadline.Int64 > 0 {
		r.IntermissionDeadlineMs = uint64(intermissionDeadline.Int64)
	}
	r.IsThirdPlace = isThirdPlace.Valid && isThirdPlace.Bool
	if mvpPlayerID.Valid && mvpPlayerID.Int64 > 0 {
		r.MvpPlayerId = uint64(mvpPlayerID.Int64)
	}
	r.MvpPlayerName = mvpName.String
	if mvpSquadID.Valid && mvpSquadID.Int64 > 0 {
		r.MvpSquadId = uint64(mvpSquadID.Int64)
	}
	if mvpScore.Valid && mvpScore.Int64 > 0 {
		r.MvpScore = uint32(mvpScore.Int64)
	}
	if mvpDamage.Valid && mvpDamage.Int64 > 0 {
		r.MvpDamage = uint64(mvpDamage.Int64)
	}
	if mvpHealing.Valid && mvpHealing.Int64 > 0 {
		r.MvpHealing = uint64(mvpHealing.Int64)
	}
	if mvpControls.Valid && mvpControls.Int64 > 0 {
		r.MvpControls = uint32(mvpControls.Int64)
	}
	if bannedA.Valid && bannedA.Int64 > 0 {
		r.BannedLeylineA = uint32(bannedA.Int64)
	}
	if bannedB.Valid && bannedB.Int64 > 0 {
		r.BannedLeylineB = uint32(bannedB.Int64)
	}
	return r, nil
}

func scanTournamentMatchGame(row scanner) (*pb.MatchTournamentMatchGameRecord, error) {
	r := &pb.MatchTournamentMatchGameRecord{}
	err := row.Scan(&r.MatchId, &r.GameIndex, &r.SeasonId, &r.Phase, &r.BattleId, &r.LeylineElement, &r.WinnerSquadId, &r.Outcome, &r.FinishedMs)
	return r, err
}

func scanTournamentReward(row scanner) (*pb.MatchTournamentRewardRecord, error) {
	r := &pb.MatchTournamentRewardRecord{}
	err := row.Scan(
		&r.SeasonId, &r.PlayerId, &r.TierKind, &r.RewardId, &r.SquadId, &r.FinalRank,
		&r.TierId, &r.GoldAmount, &r.Attachments, &r.TitleCode, &r.BadgeCode,
		&r.DeliveryState, &r.MailId, &r.ClaimedMs, &r.UpdatedMs,
		&r.MailTitle, &r.MailBody,
	)
	return r, err
}

func buildNewTournamentSeason(seasonID uint32, startMs uint64, cat *tournament.Catalog) *pb.MatchTournamentSeasonRecord {
	rule := cat.Rule()
	qStart := startMs + uint64(rule.GetRegistrationDays())*millisPerDay
	kStart := qStart + uint64(rule.GetQualifierDays())*millisPerDay
	sStart := kStart + uint64(rule.GetKnockoutDays())*millisPerDay
	endMs := sStart + uint64(rule.GetSettleDisplayDays())*millisPerDay
	return &pb.MatchTournamentSeasonRecord{
		SeasonId:            seasonID,
		SeasonKey:           fmt.Sprintf("ts%d", seasonID),
		RuleVersion:         rule.GetRuleVersion(),
		Stage:               uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION),
		RegistrationStartMs: startMs,
		QualifierStartMs:    qStart,
		KnockoutStartMs:     kStart,
		SettleStartMs:       sStart,
		EndMs:               endMs,
		BattleTeamSize:      rule.GetBattleTeamSize(),
		RosterMaxSize:       rule.GetRosterMaxSize(),
		UpdatedMs:           startMs,
	}
}

func (s *Store) ensureTournamentSeasonTx(ctx context.Context, tx *sql.Tx, stamp uint64) (*pb.MatchTournamentSeasonRecord, error) {
	cur, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season ORDER BY season_id DESC LIMIT 1"))
	if err == nil {
		return cur, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	s1 := buildNewTournamentSeason(1, stamp, s.TournamentCatalog())
	_, err = tx.ExecContext(ctx,
		"INSERT INTO match_tournament_season("+tournamentSeasonCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		s1.SeasonId, s1.SeasonKey, s1.RuleVersion, s1.Stage,
		s1.RegistrationStartMs, s1.QualifierStartMs, s1.KnockoutStartMs, s1.SettleStartMs, s1.EndMs,
		s1.BattleTeamSize, s1.RosterMaxSize, s1.KnockoutTeamCount,
		s1.ChampionSquadId, s1.ChampionSquadName, s1.ChampionMemberSummary, s1.SettledMs, s1.UpdatedMs,
		[]byte{},
		uint32(0), uint64(0), "", uint32(0), uint64(0), "", uint32(0), uint32(0),
		uint32(0), uint32(0), uint64(0),
	)
	if err != nil {
		var dup *mysql.MySQLError
		if errors.As(err, &dup) && dup.Number == 1062 {
			return scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=1"))
		}
		return nil, err
	}
	return s1, nil
}

func decodeChampionMembers(blob []byte) []*pb.TournamentMemberView {
	if len(blob) == 0 {
		return nil
	}
	var msg pb.MatchTournamentChampionMembersBlob
	if proto.Unmarshal(blob, &msg) != nil {
		return nil
	}
	out := make([]*pb.TournamentMemberView, 0, len(msg.Members))
	for _, m := range msg.Members {
		out = append(out, toTournamentMemberView(m))
	}
	return out
}

func toTournamentMemberView(m *pb.MatchTournamentMemberRecord) *pb.TournamentMemberView {
	if m == nil {
		return nil
	}
	return &pb.TournamentMemberView{
		PlayerId:     m.PlayerId,
		PlayerName:   m.PlayerName,
		ZoneId:       m.ZoneId,
		Role:         pb.TournamentMemberRole(m.Role),
		StarterSlot:  m.StarterSlot,
		JoinedMs:     m.JoinedMs,
		ClassId:      m.ClassId,
		Gender:       m.Gender,
		AppearanceId: m.AppearanceId,
	}
}

func (s *Store) toTournamentSeasonView(r *pb.MatchTournamentSeasonRecord, registeredCount uint32) *pb.TournamentSeasonView {
	rule := s.TournamentCatalog().Rule()
	return &pb.TournamentSeasonView{
		SeasonId:                r.SeasonId,
		SeasonKey:               r.SeasonKey,
		RuleVersion:             r.RuleVersion,
		Stage:                   pb.TournamentStage(r.Stage),
		Enabled:                 rule.GetEnabled(),
		BattleTeamSize:          r.BattleTeamSize,
		RosterMaxSize:           r.RosterMaxSize,
		MinLevel:                rule.GetMinLevel(),
		QualifierMaxMatches:     rule.GetQualifierMaxMatches(),
		ParticipationMinMatches: rule.GetParticipationMinMatches(),
		KnockoutMaxTeams:        rule.GetKnockoutMaxTeams(),
		KnockoutTeamCount:       r.KnockoutTeamCount,
		RegisteredSquadCount:    registeredCount,
		RegistrationStartMs:     r.RegistrationStartMs,
		QualifierStartMs:        r.QualifierStartMs,
		KnockoutStartMs:         r.KnockoutStartMs,
		SettleStartMs:           r.SettleStartMs,
		EndMs:                   r.EndMs,
		ChampionSquadId:         r.ChampionSquadId,
		ChampionSquadName:       r.ChampionSquadName,
		ChampionMemberSummary:   r.ChampionMemberSummary,
		ChampionMembers:         decodeChampionMembers(r.ChampionMembersBlob),
		ChampionEmblemId:        r.ChampionEmblemId,
		ThirdPlaceSquadId:       r.ThirdPlaceSquadId,
		ThirdPlaceSquadName:     r.ThirdPlaceSquadName,
		ThirdPlaceEmblemId:      r.ThirdPlaceEmblemId,
		FinalMvpPlayerId:        r.FinalMvpPlayerId,
		FinalMvpPlayerName:      r.FinalMvpPlayerName,
		FinalMvpScore:           r.FinalMvpScore,
		ChampionHonorBits:       r.ChampionHonorBits,
		WarmupSparEnabled:       rule.GetWarmupSparEnabled(),
		PredictionEnabled:       rule.GetPredictionEnabled(),
		LeylineBanEnabled:       rule.GetLeylineBanEnabled(),
	}
}

func loadSquadMemberRecordsTx(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, squadID uint64) ([]*pb.MatchTournamentMemberRecord, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+tournamentMemberCols+" FROM match_tournament_member WHERE squad_id=? ORDER BY role ASC, starter_slot ASC, joined_ms ASC", squadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.MatchTournamentMemberRecord
	for rows.Next() {
		m, err := scanTournamentMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func loadSquadMembersTx(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, squadID uint64) ([]*pb.TournamentMemberView, error) {
	recs, err := loadSquadMemberRecordsTx(ctx, q, squadID)
	if err != nil {
		return nil, err
	}
	out := make([]*pb.TournamentMemberView, 0, len(recs))
	for _, m := range recs {
		out = append(out, toTournamentMemberView(m))
	}
	return out, nil
}

func toTournamentSquadView(r *pb.MatchTournamentSquadRecord, members []*pb.TournamentMemberView) *pb.TournamentSquadView {
	if r == nil {
		return nil
	}
	emblem := r.EmblemId
	if !tournament.IsValidEmblemID(emblem) {
		emblem = tournament.DefaultEmblemID
	}
	return &pb.TournamentSquadView{
		SquadId:         r.SquadId,
		SeasonId:        r.SeasonId,
		Name:            r.Name,
		CaptainPlayerId: r.CaptainPlayerId,
		State:           pb.TournamentSquadState(r.State),
		MemberCount:     r.MemberCount,
		QualifierPoints: r.QualifierPoints,
		QualifierPlayed: r.QualifierPlayed,
		QualifierWins:   r.QualifierWins,
		QualifierLosses: r.QualifierLosses,
		QualifierDraws:  r.QualifierDraws,
		SeedRank:        r.SeedRank,
		FinalRank:       r.FinalRank,
		RegisteredMs:    r.RegisteredMs,
		Members:         members,
		EmblemId:        emblem,
		HonorBits:       r.HonorBits,
	}
}

// tournamentSquadAwaitingRank 淘汰赛期仍是已报名、却没有种子的队:对阵树在切淘汰赛时已经定了,它已经出局,
// 只是分批扫尾(sweepTournamentKnockoutRanks)还没排到它、没定名次。对外一律按出局处理,与一次切完时看到的一样。
func tournamentSquadAwaitingRank(stage uint32, sq *pb.MatchTournamentSquadRecord) bool {
	return stage == uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) &&
		sq.State == uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED) && sq.SeedRank == 0
}

// tournamentSquadViewInStage 按赛季阶段出战队视图:等扫尾定名次的队显示为出局(见 tournamentSquadAwaitingRank)。
func tournamentSquadViewInStage(stage uint32, sq *pb.MatchTournamentSquadRecord, members []*pb.TournamentMemberView) *pb.TournamentSquadView {
	view := toTournamentSquadView(sq, members)
	if view != nil && tournamentSquadAwaitingRank(stage, sq) {
		view.State = pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED
	}
	return view
}

func toTournamentRewardView(r *pb.MatchTournamentRewardRecord) *pb.TournamentPlayerRewardView {
	v := &pb.TournamentPlayerRewardView{
		RewardId:      r.RewardId,
		SeasonId:      r.SeasonId,
		TierKind:      pb.TournamentRewardTierKind(r.TierKind),
		TierId:        r.TierId,
		FinalRank:     r.FinalRank,
		GoldAmount:    r.GoldAmount,
		TitleCode:     r.TitleCode,
		BadgeCode:     r.BadgeCode,
		DeliveryState: pb.TournamentRewardDeliveryState(r.DeliveryState),
		MailId:        r.MailId,
		ClaimedMs:     r.ClaimedMs,
	}
	if len(r.Attachments) > 0 {
		var att mailpb.MailAttachments
		if proto.Unmarshal(r.Attachments, &att) == nil {
			for _, it := range att.Items {
				if it.ConfigId != 0 && it.Count != 0 {
					v.Items = append(v.Items, &pb.TournamentRewardItem{ItemId: it.ConfigId, Count: it.Count})
				}
			}
		}
	}
	return v
}

func (s *Store) toTournamentMatchView(m *pb.MatchTournamentMatchRecord, squads map[uint64]*pb.MatchTournamentSquadRecord, gameBattleIDs []uint64) *pb.TournamentMatchView {
	if m == nil {
		return nil
	}
	bestOf := m.BestOf
	if bestOf == 0 {
		bestOf = 1
	}
	curGame := m.CurrentGameIndex
	if curGame == 0 {
		curGame = 1
	}
	publicReplay := s.TournamentCatalog().Rule().GetPublicKnockoutReplay() &&
		m.Phase == uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT) &&
		(m.BattleId != 0 || len(gameBattleIDs) > 0) &&
		(m.State == uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED) || m.WinsA > 0 || m.WinsB > 0)
	v := &pb.TournamentMatchView{
		MatchId:                m.MatchId,
		SeasonId:               m.SeasonId,
		Phase:                  pb.TournamentMatchPhase(m.Phase),
		RoundIndex:             m.RoundIndex,
		SlotIndex:              m.SlotIndex,
		SquadAId:               m.SquadAId,
		SquadBId:               m.SquadBId,
		ReadyA:                 m.ReadyA,
		ReadyB:                 m.ReadyB,
		State:                  pb.TournamentMatchState(m.State),
		BattleId:               m.BattleId,
		WinnerSquadId:          m.WinnerSquadId,
		Outcome:                battlepb.EBattleOutcome(m.Outcome),
		FeaturedSpectate:       m.FeaturedSpectate,
		ScheduledStartMs:       m.ScheduledStartMs,
		DeadlineMs:             m.DeadlineMs,
		FinishedMs:             m.FinishedMs,
		BestOf:                 bestOf,
		CurrentGameIndex:       curGame,
		WinsA:                  m.WinsA,
		WinsB:                  m.WinsB,
		CurrentLeylineElement:  battlepb.TournamentLeylineElement(m.CurrentLeylineElement),
		LeylineSequence:        tournament.DecodeLeylineSequence(m.LeylineSequence),
		IntermissionDeadlineMs: m.IntermissionDeadlineMs,
		PublicReplayAvailable:  publicReplay,
		GameBattleIds:          gameBattleIDs,
		IsThirdPlace:           m.IsThirdPlace,
		MvpPlayerId:            m.MvpPlayerId,
		MvpPlayerName:          m.MvpPlayerName,
		MvpSquadId:             m.MvpSquadId,
		MvpScore:               m.MvpScore,
		MvpDamage:              m.MvpDamage,
		MvpHealing:             m.MvpHealing,
		MvpControls:            m.MvpControls,
		BannedLeylineA:         battlepb.TournamentLeylineElement(m.BannedLeylineA),
		BannedLeylineB:         battlepb.TournamentLeylineElement(m.BannedLeylineB),
	}
	if a := squads[m.SquadAId]; a != nil {
		v.SquadAName = a.Name
		v.SquadASeed = a.SeedRank
		v.SquadAEmblemId = a.EmblemId
	}
	if b := squads[m.SquadBId]; b != nil {
		v.SquadBName = b.Name
		v.SquadBSeed = b.SeedRank
		v.SquadBEmblemId = b.EmblemId
	}
	return v
}

// loadMatchGameBattleIDsTx 各局的 battle_id,下标是局序减一;判负没开打的那一局留 0 占位,回放按局序对得上。
func loadMatchGameBattleIDsTx(ctx context.Context, q queryer, matchID uint64) ([]uint64, error) {
	if matchID == 0 {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, "SELECT game_index,battle_id FROM match_tournament_match_game WHERE match_id=? AND battle_id>0 ORDER BY game_index ASC", matchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uint64
	for rows.Next() {
		var game uint32
		var battleID uint64
		if err := rows.Scan(&game, &battleID); err != nil {
			return nil, err
		}
		for uint32(len(ids))+1 < game {
			ids = append(ids, 0)
		}
		ids = append(ids, battleID)
	}
	return ids, rows.Err()
}

func (s *Store) ensureTournamentOpen() error {
	if !s.TournamentCatalog().Rule().GetEnabled() {
		return ErrTournamentNotOpen
	}
	return nil
}

// CreateTournamentSquad 创建本赛季战队(队名已由上层完成敏感词审核;squadID 在事务外由 BattleIDGen 预分配;emblemID 0 默认 1 青剑)。
func (s *Store) CreateTournamentSquad(ctx context.Context, playerID uint64, playerName string, zoneID uint32, squadName string, emblemID uint32, squadID uint64) (*pb.TournamentSquadView, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return nil, err
	}
	display, norm, ok := tournament.NormalizeSquadName(squadName)
	if !ok {
		return nil, ErrTournamentSquadNameInvalid
	}
	normEmblem, emblemOK := tournament.NormalizeEmblemID(emblemID)
	if !emblemOK {
		return nil, ErrTournamentEmblemInvalid
	}
	if playerID == 0 || squadID == 0 {
		return nil, errors.New("tournament: invalid player or squad id")
	}
	var view *pb.TournamentSquadView
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// 本文件里玩家的每一笔写入都先锁本人的护栏副本,一直持有到提交:注销先立墓碑再清他的数据(tournament_purge.go),
		// 只在入口核一遍归属的话,核过之后才提交的那一笔会给已注销的人又留下一行。
		if err = s.lockActor(ctx, tx, playerID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION) {
			return ErrTournamentStageClosed
		}
		// 已在队里的先挡掉,不白插一支队;防一人双队靠的是成员表主键 (season_id, player_id),下面插成员行撞上就整笔回滚。
		var existingSquad uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, playerID).Scan(&existingSquad); err == nil {
			return ErrTournamentAlreadyInSquad
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		squad := &pb.MatchTournamentSquadRecord{
			SquadId:         squadID,
			SeasonId:        cur.SeasonId,
			Name:            display,
			NameNorm:        norm,
			CaptainPlayerId: playerID,
			State:           uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT),
			MemberCount:     1,
			UpdatedMs:       stamp,
			EmblemId:        normEmblem,
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO match_tournament_squad("+tournamentSquadCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			squad.SquadId, squad.SeasonId, squad.Name, squad.NameNorm, squad.CaptainPlayerId, squad.State, squad.MemberCount,
			0, 0, 0, 0, 0, 0, 0, 0, stamp, normEmblem, uint32(0), uint64(0),
		)
		if err != nil {
			var dup *mysql.MySQLError
			if errors.As(err, &dup) && dup.Number == 1062 {
				return ErrTournamentSquadNameInvalid
			}
			return err
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO match_tournament_member("+tournamentMemberCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			cur.SeasonId, playerID, squadID, uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_CAPTAIN), uint32(1), playerName, zoneID, stamp, uint32(0), uint32(0), "",
		)
		if err != nil {
			var dup *mysql.MySQLError
			if errors.As(err, &dup) && dup.Number == 1062 {
				return ErrTournamentAlreadyInSquad
			}
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		view = toTournamentSquadView(squad, []*pb.TournamentMemberView{{
			PlayerId:    playerID,
			PlayerName:  playerName,
			ZoneId:      zoneID,
			Role:        pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_CAPTAIN,
			StarterSlot: 1,
			JoinedMs:    stamp,
		}})
		return nil
	})
	return view, err
}

// InviteTournamentMember 队长邀请全服任意玩家加入本赛季未锁定战队。
func (s *Store) InviteTournamentMember(ctx context.Context, captainID, targetPlayerID uint64, inviterName string) (*pb.TournamentInviteView, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return nil, err
	}
	if captainID == 0 || targetPlayerID == 0 || captainID == targetPlayerID {
		return nil, ErrTournamentLineupInvalid
	}
	var out *pb.TournamentInviteView
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// 邀请要在对方名下写一行,两人的护栏副本一起锁(按玩家 ID 升序):对方不存在、已删角或正在删就拒。
		// 对方那把锁也让几个队长同时邀他的数得准(下面的上限)。
		if _, _, err = s.captureChallengeOriginals(ctx, tx, captainID, targetPlayerID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION) {
			return ErrTournamentStageClosed
		}
		var squadID uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, captainID).Scan(&squadID); errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		} else if err != nil {
			return err
		}
		squad, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", squadID))
		if err != nil {
			return err
		}
		if squad.CaptainPlayerId != captainID {
			return ErrTournamentNotCaptain
		}
		if squad.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT) {
			return ErrTournamentSquadLocked
		}
		if squad.MemberCount >= cur.RosterMaxSize {
			return ErrTournamentSquadFull
		}
		var targetSquad uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, targetPlayerID).Scan(&targetSquad); err == nil {
			return ErrTournamentAlreadyInSquad
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var pending int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_tournament_invite WHERE invitee_player_id=? AND state=1 AND expires_ms>? AND squad_id<>?",
			targetPlayerID, stamp, squadID).Scan(&pending); err != nil {
			return err
		}
		if pending >= tournamentPendingInviteCap {
			return ErrTournamentInviteLimit
		}
		ttlSec := uint64(s.TournamentCatalog().Rule().GetInviteTtlSeconds())
		if ttlSec == 0 {
			ttlSec = 259200
		}
		expiresMs := stamp + ttlSec*1000
		_, err = tx.ExecContext(ctx,
			"INSERT INTO match_tournament_invite("+tournamentInviteCols+") VALUES(?,?,?,?,1,?,?) "+
				"ON DUPLICATE KEY UPDATE inviter_player_id=VALUES(inviter_player_id),state=1,created_ms=VALUES(created_ms),expires_ms=VALUES(expires_ms)",
			squad.SquadId, targetPlayerID, cur.SeasonId, captainID, stamp, expiresMs,
		)
		if err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		out = &pb.TournamentInviteView{
			SquadId:            squad.SquadId,
			SeasonId:           cur.SeasonId,
			SquadName:          squad.Name,
			InviterPlayerId:    captainID,
			InviterName:        inviterName,
			CurrentMemberCount: squad.MemberCount,
			RosterMaxSize:      cur.RosterMaxSize,
			CreatedMs:          stamp,
			ExpiresMs:          expiresMs,
		}
		return nil
	})
	if errors.Is(err, ErrOriginalPlayer) {
		return nil, ErrTournamentInviteeNotFound // 队长本人的归属入口刚核过,被拒的是对方
	}
	return out, err
}

// RespondTournamentInvite 受邀者接受或拒绝战队邀请。
func (s *Store) RespondTournamentInvite(ctx context.Context, playerID uint64, playerName string, zoneID uint32, squadID uint64, accept bool) (*pb.TournamentSquadView, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return nil, err
	}
	var view *pb.TournamentSquadView
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// 本人的护栏行还让同一人同时应两队的邀请在这里排队,后到的一边读到已入队。不能靠锁本人的成员行:他还没有那一行,
		// 读已提交下行不存在就锁不住(lockRowTx),两边会各自往下走,再互等对方手里那张邀请(入队后要清掉其余邀请),成死锁。
		if err = s.lockActor(ctx, tx, playerID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		// 其后的锁序同发邀、报名、解散与切海选:本队 → 邀请。先锁邀请再锁队,会和队长同时重邀或报名互等。拒绝只改自己那张邀请,不锁队。
		var squad *pb.MatchTournamentSquadRecord
		if accept {
			if squad, err = scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", squadID)); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			var existing uint64
			if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, playerID).Scan(&existing); err == nil {
				return ErrTournamentAlreadyInSquad // 先于邀请判:入队时其余邀请已经清掉,再往下会回成「邀请不存在」
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		inv, err := scanTournamentInvite(tx.QueryRowContext(ctx, "SELECT "+tournamentInviteCols+" FROM match_tournament_invite WHERE squad_id=? AND invitee_player_id=? FOR UPDATE", squadID, playerID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentInviteNotFound
		}
		if err != nil {
			return err
		}
		if inv.SeasonId != cur.SeasonId || inv.State != 1 || inv.ExpiresMs <= stamp {
			return ErrTournamentInviteNotFound
		}
		if !accept {
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_invite SET state=3 WHERE squad_id=? AND invitee_player_id=?", squadID, playerID); err != nil {
				return err
			}
			return tx.Commit()
		}
		if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION) {
			return ErrTournamentStageClosed
		}
		if squad == nil {
			return ErrTournamentSquadNotFound
		}
		if squad.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT) {
			return ErrTournamentSquadLocked
		}
		if squad.MemberCount >= cur.RosterMaxSize {
			return ErrTournamentSquadFull
		}
		// 若当前首发空位未满,自动分配下一个空闲首发位;否则为替补。
		members, err := loadSquadMembersTx(ctx, tx, squadID)
		if err != nil {
			return err
		}
		usedSlots := make(map[uint32]bool, len(members))
		for _, m := range members {
			if m.StarterSlot > 0 {
				usedSlots[m.StarterSlot] = true
			}
		}
		role := uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_SUBSTITUTE)
		slot := uint32(0)
		for cand := uint32(1); cand <= cur.BattleTeamSize; cand++ {
			if !usedSlots[cand] {
				role = uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_STARTER)
				slot = cand
				break
			}
		}
		if _, err = tx.ExecContext(ctx,
			"INSERT INTO match_tournament_member("+tournamentMemberCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			cur.SeasonId, playerID, squadID, role, slot, playerName, zoneID, stamp, uint32(0), uint32(0), "",
		); err != nil {
			var dup *mysql.MySQLError
			if errors.As(err, &dup) && dup.Number == 1062 {
				return ErrTournamentAlreadyInSquad
			}
			return err
		}
		squad.MemberCount++
		squad.UpdatedMs = stamp
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET member_count=?,updated_ms=? WHERE squad_id=?", squad.MemberCount, stamp, squadID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_invite SET state=2 WHERE squad_id=? AND invitee_player_id=?", squadID, playerID); err != nil {
			return err
		}
		// 入队后清理本人本季其余待处理邀请。
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_invite SET state=4 WHERE invitee_player_id=? AND season_id=? AND state=1 AND squad_id<>?", playerID, cur.SeasonId, squadID); err != nil {
			return err
		}
		members, err = loadSquadMembersTx(ctx, tx, squadID)
		if err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		view = toTournamentSquadView(squad, members)
		return nil
	})
	return view, err
}

// LeaveTournamentSquad 成员主动退队、队长踢人或队长解散未锁定战队。
func (s *Store) LeaveTournamentSquad(ctx context.Context, actorID, targetPlayerID uint64) (disbanded bool, view *pb.TournamentSquadView, err error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return false, nil, err
	}
	if targetPlayerID == 0 {
		targetPlayerID = actorID
	}
	err = s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, actorID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION) {
			return ErrTournamentStageClosed
		}
		var squadID uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, actorID).Scan(&squadID); errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		} else if err != nil {
			return err
		}
		squad, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", squadID))
		if err != nil {
			return err
		}
		if squad.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT) {
			return ErrTournamentSquadLocked
		}
		if targetPlayerID != actorID && squad.CaptainPlayerId != actorID {
			return ErrTournamentNotCaptain
		}
		var targetSquad uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, targetPlayerID).Scan(&targetSquad); errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		} else if err != nil {
			return err
		}
		if targetSquad != squadID {
			return ErrTournamentSquadNotFound
		}
		remaining, err := removeTournamentDraftMemberTx(ctx, tx, squad, targetPlayerID, stamp)
		if err != nil {
			return err
		}
		disbanded = len(remaining) == 0
		if targetPlayerID != actorID {
			view = toTournamentSquadView(squad, remaining)
		}
		return tx.Commit()
	})
	return disbanded, view, err
}

// removeTournamentDraftMemberTx 从草稿队里去掉一人(退队、踢人与注销共用;调用方已锁本队),就地改 squad、返回剩下的名单;
// 走的是最后一人就解散这支队,返回空名单。
func removeTournamentDraftMemberTx(ctx context.Context, tx *sql.Tx, squad *pb.MatchTournamentSquadRecord, playerID, stamp uint64) ([]*pb.TournamentMemberView, error) {
	if _, err := tx.ExecContext(ctx, "DELETE FROM match_tournament_member WHERE season_id=? AND player_id=?", squad.SeasonId, playerID); err != nil {
		return nil, err
	}
	// 本队的热身等待单记着旧阵容,走的人可能在里面(配对只复核队的状态与人数,不逐人复核):关单,队长按新名单重新按开始。
	// 已就绪或在打的那一局照常打完。锁序:本队 → 对局。
	if _, err := tx.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,finished_ms=?,updated_ms=GREATEST(?,updated_ms+1) WHERE season_id=? AND phase=? AND squad_a_id=? AND state=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT), stamp, stamp, squad.SeasonId,
		uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP), squad.SquadId, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT)); err != nil {
		return nil, err
	}
	remaining, err := loadSquadMembersTx(ctx, tx, squad.SquadId)
	if err != nil {
		return nil, err
	}
	squad.MemberCount, squad.UpdatedMs = uint32(len(remaining)), stamp
	if len(remaining) == 0 {
		// 解散战队并释放归一化名(后缀附带 squad_id 释放原名给别人)。
		releasedNorm := fmt.Sprintf("__disbanded_%d_%s", squad.SquadId, squad.NameNorm)
		if len(releasedNorm) > 190 {
			releasedNorm = releasedNorm[:190]
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,member_count=0,name_norm=?,updated_ms=? WHERE squad_id=?",
			uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DISBANDED), releasedNorm, stamp, squad.SquadId); err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, "UPDATE match_tournament_invite SET state=4 WHERE squad_id=? AND state=1", squad.SquadId)
		return nil, err
	}
	// 走的是队长:队长交给剩下名单的第一人,即首发位最靠前的首发;没有首发就是最早入队的替补(名单按角色、首发位、入队时间排)。
	if playerID == squad.CaptainPlayerId {
		next := remaining[0]
		next.Role, next.StarterSlot = pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_CAPTAIN, max(next.StarterSlot, 1)
		squad.CaptainPlayerId = next.PlayerId
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_member SET role=?,starter_slot=? WHERE season_id=? AND player_id=?",
			uint32(next.Role), next.StarterSlot, squad.SeasonId, next.PlayerId); err != nil {
			return nil, err
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET captain_player_id=?,member_count=?,updated_ms=? WHERE squad_id=?",
		squad.CaptainPlayerId, squad.MemberCount, stamp, squad.SquadId)
	return remaining, err
}

// UpdateTournamentLineup 队长调整首发与替补名单(可在报名期与海选/淘汰备战期调整,仅限本队成员)。
func (s *Store) UpdateTournamentLineup(ctx context.Context, captainID uint64, starterIDs []uint64) (*pb.TournamentSquadView, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return nil, err
	}
	var view *pb.TournamentSquadView
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, captainID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		if cur.Stage == uint32(pb.TournamentStage_TOURNAMENT_STAGE_SETTLED) {
			return ErrTournamentStageClosed
		}
		var squadID uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, captainID).Scan(&squadID); errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		} else if err != nil {
			return err
		}
		squad, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", squadID))
		if err != nil {
			return err
		}
		if squad.CaptainPlayerId != captainID {
			return ErrTournamentNotCaptain
		}
		if len(starterIDs) != int(cur.BattleTeamSize) {
			return ErrTournamentLineupInvalid
		}
		members, err := loadSquadMembersTx(ctx, tx, squadID)
		if err != nil {
			return err
		}
		memberSet := make(map[uint64]bool, len(members))
		for _, m := range members {
			memberSet[m.PlayerId] = true
		}
		slotByPID := make(map[uint64]uint32, len(starterIDs))
		for i, pid := range starterIDs {
			if pid == 0 || !memberSet[pid] || slotByPID[pid] != 0 {
				return ErrTournamentLineupInvalid
			}
			slotByPID[pid] = uint32(i + 1)
		}
		for _, m := range members {
			slot := slotByPID[m.PlayerId]
			role := uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_SUBSTITUTE)
			if m.PlayerId == squad.CaptainPlayerId {
				role = uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_CAPTAIN)
			} else if slot > 0 {
				role = uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_STARTER)
			}
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_member SET role=?,starter_slot=? WHERE season_id=? AND player_id=?", role, slot, cur.SeasonId, m.PlayerId); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET updated_ms=? WHERE squad_id=?", stamp, squadID); err != nil {
			return err
		}
		updatedMembers, err := loadSquadMembersTx(ctx, tx, squadID)
		if err != nil {
			return err
		}
		view = tournamentSquadViewInStage(cur.Stage, squad, updatedMembers)
		if err = fillTournamentCheerCounts(ctx, tx, tournamentTallySums, squad.SeasonId, view); err != nil {
			return err
		}
		return tx.Commit()
	})
	return view, err
}

// RegisterTournamentSquad 队长确认锁定本赛季战队报名(锁定后不再允许增删队员)。
func (s *Store) RegisterTournamentSquad(ctx context.Context, captainID uint64) (*pb.TournamentSquadView, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return nil, err
	}
	var view *pb.TournamentSquadView
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, captainID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION) {
			return ErrTournamentStageClosed
		}
		var squadID uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, captainID).Scan(&squadID); errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		} else if err != nil {
			return err
		}
		squad, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", squadID))
		if err != nil {
			return err
		}
		if squad.CaptainPlayerId != captainID {
			return ErrTournamentNotCaptain
		}
		if squad.State == uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED) {
			members, err := loadSquadMembersTx(ctx, tx, squadID)
			if err != nil {
				return err
			}
			view = toTournamentSquadView(squad, members)
			if err = fillTournamentCheerCounts(ctx, tx, tournamentTallySums, cur.SeasonId, view); err != nil {
				return err
			}
			return tx.Commit()
		}
		if squad.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT) {
			return ErrTournamentSquadLocked
		}
		if squad.MemberCount < cur.BattleTeamSize {
			return ErrTournamentMemberNotEnough
		}
		squad.State = uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED)
		squad.RegisteredMs = stamp
		squad.UpdatedMs = stamp
		squad.StandingsKey = tournament.StandingsKey(squad.QualifierPoints, squad.QualifierWins, squad.QualifierDraws, stamp, cur.RegistrationStartMs)
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,registered_ms=?,standings_key=?,updated_ms=? WHERE squad_id=?",
			squad.State, stamp, squad.StandingsKey, stamp, squadID); err != nil {
			return err
		}
		if err = addTournamentTallyTx(ctx, tx, cur.SeasonId, tournamentTallyRegistered, uint64(cur.SeasonId), captainID, 1, stamp); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_invite SET state=4 WHERE squad_id=? AND state=1", squadID); err != nil {
			return err
		}
		members, err := loadSquadMembersTx(ctx, tx, squadID)
		if err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		view = toTournamentSquadView(squad, members)
		return nil
	})
	return view, err
}

// CheerTournamentSquad 全服玩家免费为一支本赛季有效战队助威(每人每季限 1 票,零消耗零押注)。
func (s *Store) CheerTournamentSquad(ctx context.Context, playerID, squadID uint64) (uint32, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return 0, err
	}
	var newCount uint32
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, playerID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		// 先锁本人那条观赛闸、再重读赛季(锁序:观赛闸 → 本人的助威行 → 助威数的分片):结算开工以后不再落助威,
		// 开工以前落的都在发纪念礼的全集里。阶段刚好变了就让玩家按新阶段重来。
		if stage, settling, err := lockTournamentSpectatorGateTx(ctx, tx, cur.SeasonId, playerID); err != nil {
			return err
		} else if stage != cur.Stage || settling {
			return ErrTournamentStageClosed
		}
		// 收不收助威与总览、积分榜给客户端的 cheer_window_open 是同一个判定。上面锁住闸以后重读过阶段与结算进度,
		// 与 cur 一致,这里按 cur 判。
		if open, err := s.tournamentCheerWindowOpenTx(ctx, tx, cur); err != nil {
			return err
		} else if !open {
			return ErrTournamentStageClosed
		}
		// 战队行只读不锁:热门队可能几十万人同时助威,锁战队行会让他们排成一队,还挡住队长备战与战果落定。
		// 读到能助威与它出局之间至多差这个事务的工夫,与早一刻助威无异。
		squad, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=?", squadID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		}
		if err != nil {
			return err
		}
		if squad.SeasonId != cur.SeasonId || squad.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED) ||
			tournamentSquadAwaitingRank(cur.Stage, squad) {
			return ErrTournamentSquadNotFound
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO match_tournament_cheer(season_id,player_id,squad_id,rewarded,created_ms) VALUES(?,?,?,0,?)",
			cur.SeasonId, playerID, squadID, stamp); err != nil {
			var dup *mysql.MySQLError
			if errors.As(err, &dup) && dup.Number == 1062 {
				return ErrTournamentAlreadyCheered
			}
			return err
		}
		if err = addTournamentTallyTx(ctx, tx, cur.SeasonId, tournamentTallyCheer, squadID, playerID, 1, stamp); err != nil {
			return err
		}
		counts, err := tournamentTallySums(ctx, tx, cur.SeasonId, tournamentTallyCheer, []uint64{squadID})
		if err != nil {
			return err
		}
		newCount = counts[squadID]
		return tx.Commit()
	})
	return newCount, err
}

// tournamentCheerWindowOpenTx 本季现在收不收免费助威。助威入口(CheerTournamentSquad)的拦截与总览、积分榜给客户端的
// cheer_window_open 都只调它,规则只写这一份:报名期、海选期收;淘汰赛期只在办了淘汰赛、结算没开工、对阵树没有一局开打时收;结算以后不收。
// 助威猜的是谁进四强:淘汰赛开打以后结果渐渐明朗,只剩四队时投谁都中,纪念礼成了白拿(策划 V1 阶段表「开赛前」)。
// 赛事总开关关着时入口先被 ensureTournamentOpen 拒掉,这里也答不收,免得只认这个字段的客户端亮出点了必拒的按钮。
func (s *Store) tournamentCheerWindowOpenTx(ctx context.Context, tx *sql.Tx, season *pb.MatchTournamentSeasonRecord) (bool, error) {
	if !s.TournamentCatalog().Rule().GetEnabled() {
		return false, nil
	}
	switch season.Stage {
	case uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION), uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER):
		return true, nil
	case uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT):
		if season.SettleStep > 0 || season.KnockoutTeamCount == 0 {
			// 达标队不足 2 支时不办淘汰赛:没有四强可猜,也没有还能助威的队。
			return false, nil
		}
		started, err := tournamentKnockoutStartedTx(ctx, tx, season.SeasonId)
		return !started, err
	}
	return false, nil
}

// tournamentKnockoutStartedTx 本季淘汰赛有没有一局已经开打(就绪、在打、打完、判负或局间)。排对阵树时定下的轮空不算。
func tournamentKnockoutStartedTx(ctx context.Context, tx *sql.Tx, seasonID uint32) (bool, error) {
	var matchID uint64
	err := tx.QueryRowContext(ctx, "SELECT match_id FROM match_tournament_match WHERE season_id=? AND phase=? AND state IN(?,?,?,?,?) LIMIT 1",
		seasonID, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT),
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY), uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE),
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED), uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT),
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION)).Scan(&matchID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// LoadTournamentOverview 加载主厅总览(赛季状态、我的战队、邀请、活跃对局、精选观战、助威、奖励与冠军殿堂)。
func (s *Store) LoadTournamentOverview(ctx context.Context, playerID uint64, includeHistory bool) (*pb.GetTournamentOverviewResponse, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stamp, err := now(ctx, tx)
	if err != nil {
		return nil, err
	}
	cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
	if err != nil {
		return nil, err
	}
	regCount, err := tournamentRegisteredSquadCount(ctx, tx, s.tournamentTallies.sums, cur.SeasonId)
	if err != nil {
		return nil, err
	}

	resp := &pb.GetTournamentOverviewResponse{
		CurrentSeason: s.toTournamentSeasonView(cur, regCount),
		RewardTiers:   s.TournamentCatalog().RewardTierViews(),
		ServerTimeMs:  stamp,
	}
	if resp.CurrentSeason.CheerWindowOpen, err = s.tournamentCheerWindowOpenTx(ctx, tx, cur); err != nil {
		return nil, err
	}

	// 我的战队
	var mySquadID uint64
	if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, playerID).Scan(&mySquadID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if mySquadID != 0 {
		sq, e := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=?", mySquadID))
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
		if e == nil {
			members, e2 := loadSquadMembersTx(ctx, tx, mySquadID)
			if e2 != nil {
				return nil, e2
			}
			resp.MySquad = tournamentSquadViewInStage(cur.Stage, sq, members)
			if e2 = fillTournamentCheerCounts(ctx, tx, s.tournamentTallies.sums, cur.SeasonId, resp.MySquad); e2 != nil {
				return nil, e2
			}
		}
	}

	// 收集需要展示名称的 squad 索引;读库出错记在 loadErr,提交前统一返回,不把半截总览当完整的回给客户端。
	squadCache := map[uint64]*pb.MatchTournamentSquadRecord{}
	var loadErr error
	loadSquad := func(id uint64) *pb.MatchTournamentSquadRecord {
		if id == 0 {
			return nil
		}
		if sq, ok := squadCache[id]; ok {
			return sq
		}
		sq, e := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=?", id))
		if e != nil {
			if !errors.Is(e, sql.ErrNoRows) && loadErr == nil {
				loadErr = e
			}
			return nil
		}
		squadCache[id] = sq
		return sq
	}

	// 待处理邀请
	invRows, err := tx.QueryContext(ctx, "SELECT "+tournamentInviteCols+" FROM match_tournament_invite WHERE invitee_player_id=? AND state=1 AND expires_ms>? ORDER BY created_ms DESC LIMIT ?", playerID, stamp, tournamentPendingInviteCap)
	if err != nil {
		return nil, err
	}
	var rawInvites []*pb.MatchTournamentInviteRecord
	for invRows.Next() {
		inv, e := scanTournamentInvite(invRows)
		if e != nil {
			invRows.Close()
			return nil, e
		}
		if inv.SeasonId == cur.SeasonId {
			rawInvites = append(rawInvites, inv)
		}
	}
	invRows.Close()
	if err = invRows.Err(); err != nil {
		return nil, err
	}
	for _, inv := range rawInvites {
		sq := loadSquad(inv.SquadId)
		if sq == nil || sq.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT) {
			continue
		}
		var inviterName string
		if e := tx.QueryRowContext(ctx, "SELECT player_name FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, inv.InviterPlayerId).Scan(&inviterName); e != nil && !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
		resp.PendingInvites = append(resp.PendingInvites, &pb.TournamentInviteView{
			SquadId:            inv.SquadId,
			SeasonId:           inv.SeasonId,
			SquadName:          sq.Name,
			InviterPlayerId:    inv.InviterPlayerId,
			InviterName:        inviterName,
			CurrentMemberCount: sq.MemberCount,
			RosterMaxSize:      cur.RosterMaxSize,
			CreatedMs:          inv.CreatedMs,
			ExpiresMs:          inv.ExpiresMs,
		})
	}

	// 我的活跃对局(等待对手 / 待开打 / 激战中 / BO3 局间换阵;正式赛优先级高于热身赛)
	if mySquadID != 0 {
		mRow := tx.QueryRowContext(ctx, // 本队可能在 A 位也可能在 B 位,两边各走一条 (season_id, 队伍) 索引
			"SELECT "+tournamentMatchCols+" FROM (SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND squad_a_id=? AND state IN(1,2,3,7)"+
				" UNION ALL SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND squad_b_id=? AND state IN(1,2,3,7)) mine"+
				" ORDER BY CASE WHEN phase=2 THEN 3 WHEN phase=1 THEN 2 ELSE 1 END DESC, round_index DESC, match_id DESC LIMIT 1",
			cur.SeasonId, mySquadID, cur.SeasonId, mySquadID)
		m, e := scanTournamentMatch(mRow)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
		if e == nil {
			loadSquad(m.SquadAId)
			loadSquad(m.SquadBId)
			gameIDs, e := loadMatchGameBattleIDsTx(ctx, tx, m.MatchId)
			if e != nil {
				return nil, e
			}
			resp.MyActiveMatch = s.toTournamentMatchView(m, squadCache, gameIDs)
		}
	}

	// 当前进行中的全服精选观战局(仅含正式海选/淘汰赛,排除零积分热身演练):淘汰赛(都是精选)按轮次从后往前,
	// 不足 10 场再从在打的海选局里补。分两条有界查询:海选同时在打的可能上万场,不能整片排序;
	// 海选局按对局号倒序取,对局号是打散的永久 ID,不代表开打先后,等于随取几场。
	featMatches, err := queryTournamentMatches(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state=? ORDER BY round_index DESC, slot_index ASC LIMIT 10",
		cur.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT), uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE))
	if err != nil {
		return nil, err
	}
	if len(featMatches) < 10 {
		qualifier, err := queryTournamentMatches(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state=? ORDER BY match_id DESC LIMIT ?",
			cur.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER), uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE), 10-len(featMatches))
		if err != nil {
			return nil, err
		}
		featMatches = append(featMatches, qualifier...)
	}
	for _, m := range featMatches {
		loadSquad(m.SquadAId)
		loadSquad(m.SquadBId)
		gameIDs, e := loadMatchGameBattleIDsTx(ctx, tx, m.MatchId)
		if e != nil {
			return nil, e
		}
		resp.FeaturedMatches = append(resp.FeaturedMatches, s.toTournamentMatchView(m, squadCache, gameIDs))
	}

	// 本季助威记录
	var cheeredID uint64
	if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_cheer WHERE season_id=? AND player_id=?", cur.SeasonId, playerID).Scan(&cheeredID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if cheeredID != 0 {
		resp.MyCheeredSquadId = cheeredID
		if sq := loadSquad(cheeredID); sq != nil {
			resp.MyCheeredSquadName = sq.Name
		}
	}

	// 我的奖励账单(本季 + 历史)
	rewQuery := "SELECT " + tournamentRewardCols + " FROM match_tournament_reward WHERE player_id=? AND season_id=? ORDER BY tier_kind ASC"
	rewArgs := []any{playerID, cur.SeasonId}
	if includeHistory {
		rewQuery = "SELECT " + tournamentRewardCols + " FROM match_tournament_reward WHERE player_id=? ORDER BY season_id DESC, tier_kind ASC LIMIT 50"
		rewArgs = []any{playerID}
	}
	rewRows, err := tx.QueryContext(ctx, rewQuery, rewArgs...)
	if err != nil {
		return nil, err
	}
	for rewRows.Next() {
		r, e := scanTournamentReward(rewRows)
		if e != nil {
			rewRows.Close()
			return nil, e
		}
		resp.MyRewards = append(resp.MyRewards, toTournamentRewardView(r))
	}
	rewRows.Close()
	if err = rewRows.Err(); err != nil {
		return nil, err
	}

	// 历届冠军殿堂
	if includeHistory {
		hRows, err := tx.QueryContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE stage=? AND champion_squad_id>0 ORDER BY season_id DESC LIMIT 20",
			uint32(pb.TournamentStage_TOURNAMENT_STAGE_SETTLED))
		if err != nil {
			return nil, err
		}
		for hRows.Next() {
			hs, e := scanTournamentSeason(hRows)
			if e != nil {
				hRows.Close()
				return nil, e
			}
			resp.HallOfFame = append(resp.HallOfFame, s.toTournamentSeasonView(hs, 0))
		}
		hRows.Close()
		if err = hRows.Err(); err != nil {
			return nil, err
		}
	}

	if loadErr != nil {
		return nil, loadErr
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return resp, nil
}

// tournamentStandingsBand 积分榜分段:0 已定冠亚军 → 1 仍在淘汰赛对阵树里(已排种子、未定名次)→ 2 其余已定名次 → 3 没有名次。
// 对阵树里还在打的队名次只会比已出局的好,所以排在已定名次的队前面;唯一例外是决赛先于季军战打完,
// 这时还在打的只剩季军战双方,排在冠亚军之后。海选期人人都在第 3 段,即按海选积分序。
// 这样进了对阵树的队总在榜首连成一片,客户端把晋级线画在最后一支之后(2026-12-11 前已出局的队排在还在打的队前面)。
func tournamentStandingsBand(sq *pb.MatchTournamentSquadRecord) int {
	switch {
	case sq.FinalRank == 1 || sq.FinalRank == 2:
		return 0
	case sq.FinalRank == 0 && sq.SeedRank > 0 && sq.State == uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED):
		return 1
	case sq.FinalRank > 0:
		return 2
	default:
		return 3
	}
}

// tournamentStandingsLess 积分榜确定性排序:先分段,段内按名次或种子,最后按海选积分序兜底。
func tournamentStandingsLess(a, b *pb.MatchTournamentSquadRecord) bool {
	bandA, bandB := tournamentStandingsBand(a), tournamentStandingsBand(b)
	if bandA != bandB {
		return bandA < bandB
	}
	if bandA == 1 && a.SeedRank != b.SeedRank {
		return a.SeedRank < b.SeedRank
	}
	if a.FinalRank != b.FinalRank {
		return a.FinalRank < b.FinalRank
	}
	if a.QualifierPoints != b.QualifierPoints {
		return a.QualifierPoints > b.QualifierPoints
	}
	if a.QualifierWins != b.QualifierWins {
		return a.QualifierWins > b.QualifierWins
	}
	if a.QualifierDraws != b.QualifierDraws {
		return a.QualifierDraws > b.QualifierDraws
	}
	if a.RegisteredMs != b.RegisteredMs {
		return a.RegisteredMs < b.RegisteredMs
	}
	return a.SquadId < b.SquadId
}

// ListTournamentStandings 分页返回指定赛季的全服战队积分榜与淘汰赛对阵树。
func (s *Store) ListTournamentStandings(ctx context.Context, seasonID uint32, playerID uint64, page, pageSize uint32) (*pb.ListTournamentStandingsResponse, error) {
	if page == 0 {
		page = 1
	}
	if pageSize == 0 {
		pageSize = 20
	}
	if pageSize > 50 {
		pageSize = 50
	}
	page = min(page, 1<<20) // 再往后也只是空页;防 (page-1)*pageSize 溢出绕回前面的页
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stamp, err := now(ctx, tx)
	if err != nil {
		return nil, err
	}
	var season *pb.MatchTournamentSeasonRecord
	if seasonID == 0 {
		season, err = s.ensureTournamentSeasonTx(ctx, tx, stamp)
	} else {
		season, err = scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=?", seasonID))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTournamentSquadNotFound
	}
	if err != nil {
		return nil, err
	}
	registered, err := tournamentRegisteredSquadCount(ctx, tx, s.tournamentTallies.sums, season.SeasonId)
	if err != nil {
		return nil, err
	}
	resp := &pb.ListTournamentStandingsResponse{
		Season:       s.toTournamentSeasonView(season, registered),
		ServerTimeMs: stamp,
	}
	// 列表页的助威按钮按这一份显示,和页上的积分榜、对阵树在同一次请求里读。读已提交下各条语句读各自那一刻的最新提交,
	// 对阵树刚好在两条语句之间开打时会差出一拍;收不收最终以助威入口锁住闸以后的判定为准。
	if resp.Season.CheerWindowOpen, err = s.tournamentCheerWindowOpenTx(ctx, tx, season); err != nil {
		return nil, err
	}
	// 淘汰赛对阵树与树里的队(至多 16 支):对阵视图要队名,淘汰赛期以后的榜首也是它们。
	knockoutMatches, err := queryTournamentMatches(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? ORDER BY round_index ASC, slot_index ASC",
		season.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT))
	if err != nil {
		return nil, err
	}
	bracketIDs, err := tournamentBracketSquadIDs(ctx, tx, season.SeasonId)
	if err != nil {
		return nil, err
	}
	byID, err := queryTournamentSquadsByID(ctx, tx, bracketIDs, "")
	if err != nil {
		return nil, err
	}

	// 每页顺着按名次排的索引读,不读整季再排序(整季可能上百万支队)。
	offset := (page - 1) * pageSize
	var listed []*pb.MatchTournamentSquadRecord
	if season.Stage <= uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER) {
		// 报名期与海选期:已报名的队按海选名次序(standings_key),最多列到第 tournamentStandingsListCap 名。
		resp.TotalSquads = min(registered, tournamentStandingsListCap)
		if offset < resp.TotalSquads {
			rows, err := tx.QueryContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE season_id=? AND state=? ORDER BY standings_key ASC, squad_id ASC LIMIT ? OFFSET ?",
				season.SeasonId, uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED), min(pageSize, resp.TotalSquads-offset), offset)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				sq, e := scanTournamentSquad(rows)
				if e != nil {
					rows.Close()
					return nil, e
				}
				listed = append(listed, sq)
			}
			rows.Close()
			if err = rows.Err(); err != nil {
				return nil, err
			}
		}
	} else {
		// 淘汰赛期以后:先是对阵树里的队(定了冠亚军的 → 还在打的按种子 → 已出局的按名次,见 tournamentStandingsLess),
		// 再是对阵树以外定了名次的队。后者的名次从对阵树规模往下连号,按名次区间直接取这一页,不用 OFFSET。
		// 海选没打满保底场次的队不定名次,不上榜(玩家在「我的战队」里仍看得到自己的队)。
		bracket := make([]*pb.MatchTournamentSquadRecord, 0, len(byID))
		for _, sq := range byID {
			bracket = append(bracket, sq)
		}
		sort.Slice(bracket, func(i, j int) bool { return tournamentStandingsLess(bracket[i], bracket[j]) })
		resp.TotalSquads = uint32(len(bracket))
		if season.KnockoutTeamCount > 0 {
			// 没办淘汰赛(达标队不足 2 支)时谁都没有名次(tournament.FinalRankWithoutKnockout),榜上没有人。
			resp.TotalSquads = max(season.KnockoutRankedCount, resp.TotalSquads)
		}
		end := min(offset+pageSize, resp.TotalSquads)
		for pos := offset; pos < end && pos < uint32(len(bracket)); pos++ {
			listed = append(listed, bracket[pos])
		}
		if lo := max(offset, uint32(len(bracket))) + 1; lo <= end {
			rows, err := tx.QueryContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE season_id=? AND final_rank BETWEEN ? AND ? ORDER BY final_rank ASC, squad_id ASC",
				season.SeasonId, lo, end)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				sq, e := scanTournamentSquad(rows)
				if e != nil {
					rows.Close()
					return nil, e
				}
				listed = append(listed, sq)
			}
			rows.Close()
			if err = rows.Err(); err != nil {
				return nil, err
			}
		}
	}
	for _, sq := range listed {
		members, e := loadSquadMembersTx(ctx, tx, sq.SquadId)
		if e != nil {
			return nil, e
		}
		resp.Standings = append(resp.Standings, toTournamentSquadView(sq, members))
	}

	if playerID != 0 {
		var mySquadID uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", season.SeasonId, playerID).Scan(&mySquadID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if mySquadID != 0 {
			sq, e := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=?", mySquadID))
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return nil, e
			}
			if sq != nil && sq.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT) && sq.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DISBANDED) {
				members, e := loadSquadMembersTx(ctx, tx, mySquadID)
				if e != nil {
					return nil, e
				}
				resp.MySquad = tournamentSquadViewInStage(season.Stage, sq, members)
			}
		}
	}
	if err = fillTournamentCheerCounts(ctx, tx, s.tournamentTallies.sums, season.SeasonId, append(slices.Clone(resp.Standings), resp.MySquad)...); err != nil {
		return nil, err
	}

	// 对阵树合并本人已选战队与两边预测人数(分片计数之和)。
	matchIDs := make([]uint64, 0, len(knockoutMatches))
	for _, m := range knockoutMatches {
		matchIDs = append(matchIDs, m.MatchId)
	}
	countA, countB, err := tournamentPredictCounts(ctx, tx, s.tournamentTallies.sums, season.SeasonId, matchIDs)
	if err != nil {
		return nil, err
	}
	myPicks := map[uint64]uint64{}
	if playerID != 0 {
		mpRows, err := tx.QueryContext(ctx, "SELECT match_id,predicted_squad_id FROM match_tournament_prediction WHERE season_id=? AND player_id=?", season.SeasonId, playerID)
		if err != nil {
			return nil, err
		}
		for mpRows.Next() {
			var mid, sid uint64
			if err = mpRows.Scan(&mid, &sid); err != nil {
				mpRows.Close()
				return nil, err
			}
			myPicks[mid] = sid
		}
		mpRows.Close()
		if err = mpRows.Err(); err != nil {
			return nil, err
		}
	}
	for _, m := range knockoutMatches {
		gameIDs, err := loadMatchGameBattleIDsTx(ctx, tx, m.MatchId)
		if err != nil {
			return nil, err
		}
		mv := s.toTournamentMatchView(m, byID, gameIDs)
		mv.MyPredictedSquadId = myPicks[m.MatchId]
		mv.PredictCountA = countA[m.MatchId]
		mv.PredictCountB = countB[m.MatchId]
		resp.KnockoutBracket = append(resp.KnockoutBracket, mv)
	}

	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return resp, nil
}

// PrepareTournamentMatch 海选登记等待单,或淘汰赛确认备战。
// 淘汰赛:双方都就绪、都能开战、有共同机房时对局转 READY 并返回开局规格,上层立即开局。
// 海选:只登记或刷新本队的等待单;配对由 PairTournamentEntries 锁住两队后复核着做(上层随后当场为本队配一次)。
// 对局已就绪或在打时原样返回,不改阵容:开局用的是就绪那一刻的阵容。
// newMatchID 须在事务外预分配(仅在海选新建等待单时消费)。
func (s *Store) PrepareTournamentMatch(ctx context.Context, captainID, matchID uint64, lineupIDs []uint64, newMatchID uint64) (*pb.TournamentMatchView, *TournamentLaunchSpec, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return nil, nil, err
	}
	var matchView *pb.TournamentMatchView
	var launch *TournamentLaunchSpec
	err := s.Fenced(ctx, func() error {
		matchView, launch = nil, nil
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, captainID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		rule := s.TournamentCatalog().Rule()
		if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER) &&
			cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) {
			return ErrTournamentStageClosed
		}
		var mySquadID uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, captainID).Scan(&mySquadID); errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		} else if err != nil {
			return err
		}
		if cur.Stage == uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER) {
			// 海选挂单先锁配对闸再锁本队(锁序:赛季 → 配对闸 → 战队),与切淘汰赛互斥(见 tournamentStageTx)。
			if err = lockTournamentGateTx(ctx, tx, cur.SeasonId, tournamentGatePairing, mySquadID); err != nil {
				return err
			}
		}
		mySquad, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", mySquadID))
		if err != nil {
			return err
		}
		if mySquad.CaptainPlayerId != captainID {
			return ErrTournamentNotCaptain
		}
		if mySquad.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED) || tournamentSquadAwaitingRank(cur.Stage, mySquad) {
			return ErrTournamentStageClosed
		}
		stage, err := tournamentStageTx(ctx, tx, cur.SeasonId)
		if err != nil {
			return err
		}
		if stage != cur.Stage {
			return ErrTournamentStageClosed // 锁本队时切阶段的事务刚提交:让队长按新阶段重来(见 tournamentStageTx)
		}
		members, err := loadSquadMembersTx(ctx, tx, mySquadID)
		if err != nil {
			return err
		}
		lineup, err := resolveAndValidateLineup(members, lineupIDs, int(cur.BattleTeamSize))
		if err != nil {
			return err
		}
		encodedLineup := tournament.EncodeLineup(lineup)

		// 淘汰赛分支:确认已有淘汰对阵就绪(含 BO3 局间换阵状态 INTERMISSION)。
		if cur.Stage == uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) {
			var m *pb.MatchTournamentMatchRecord
			if matchID != 0 {
				m, err = queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=? FOR UPDATE", matchID)
			} else {
				m, err = lockSquadTournamentMatchTx(ctx, tx, cur.SeasonId, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT, mySquadID, "1,2,3,7")
			}
			if err != nil {
				return err
			}
			if m == nil || m.SeasonId != cur.SeasonId || m.Phase != uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT) ||
				m.SquadAId == 0 || m.SquadBId == 0 || (mySquadID != m.SquadAId && mySquadID != m.SquadBId) {
				return ErrTournamentMatchNotReady
			}
			squads, err := tournamentViewSquadsTx(ctx, tx, m, mySquad)
			if err != nil {
				return err
			}
			gameIDs, err := loadMatchGameBattleIDsTx(ctx, tx, m.MatchId)
			if err != nil {
				return err
			}
			switch pb.TournamentMatchState(m.State) {
			case pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE:
				matchView = s.toTournamentMatchView(m, squads, gameIDs)
				return tx.Commit()
			case pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION:
			default:
				return ErrTournamentMatchNotReady
			}
			if m.DeadlineMs > 0 && stamp >= m.DeadlineMs {
				return ErrTournamentMatchNotReady // 已过本场截止,由驱动裁决(resolveOverdueKnockoutMatches)
			}
			if mySquadID == m.SquadAId {
				m.LineupA, m.ReadyA = encodedLineup, true
			} else {
				m.LineupB, m.ReadyB = encodedLineup, true
			}
			lineupA, lineupB := tournament.DecodeLineup(m.LineupA), tournament.DecodeLineup(m.LineupB)
			fighters, err := loadTournamentFighters(ctx, tx, append(slices.Clone(lineupA), lineupB...), stamp, s.Config.HardLatencyMs)
			if err != nil {
				return err
			}
			if !fighters.canFight(lineup) {
				return ErrTournamentFighterNotReady
			}
			// 对方先按过就绪、此刻却凑不齐能开战的阵容(掉线、在别处排队或对局):撤掉它的就绪,等它回来重新按开始。
			m.ReadyA = m.ReadyA && fighters.canFight(lineupA)
			m.ReadyB = m.ReadyB && fighters.canFight(lineupB)
			m.UpdatedMs = nextTournamentStamp(stamp, m.UpdatedMs)
			if m.ReadyA && m.ReadyB && fighters.canFight(lineupA, lineupB) {
				m.State = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY)
				m.IntermissionDeadlineMs = 0
			}
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET lineup_a=?,lineup_b=?,ready_a=?,ready_b=?,state=?,intermission_deadline_ms=?,updated_ms=? WHERE match_id=?",
				nonNilBytes(m.LineupA), nonNilBytes(m.LineupB), m.ReadyA, m.ReadyB, m.State, m.IntermissionDeadlineMs, m.UpdatedMs, m.MatchId); err != nil {
				return err
			}
			if err = tx.Commit(); err != nil {
				return err
			}
			matchView = s.toTournamentMatchView(m, squads, gameIDs)
			if m.State == uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY) {
				launch = s.newTournamentLaunchSpec(m, squads[m.SquadAId], squads[m.SquadBId], gameIDs)
			}
			return nil
		}

		// 海选积分赛分支:已进对阵树(排了种子)或已到淘汰赛开始时刻的队不再登记;场次满了不再登记。
		if stamp >= cur.KnockoutStartMs || mySquad.SeedRank != 0 {
			return ErrTournamentStageClosed
		}
		if mySquad.QualifierPlayed >= rule.GetQualifierMaxMatches() {
			return ErrTournamentQualifierLimit
		}
		existing, err := lockSquadTournamentMatchTx(ctx, tx, cur.SeasonId, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER, mySquadID, "1,2,3")
		if err != nil {
			return err
		}
		if existing != nil && existing.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT) {
			squads, err := tournamentViewSquadsTx(ctx, tx, existing, mySquad)
			if err != nil {
				return err
			}
			matchView = s.toTournamentMatchView(existing, squads, nil)
			return tx.Commit()
		}
		fighters, err := loadTournamentFighters(ctx, tx, lineup, stamp, s.Config.HardLatencyMs)
		if err != nil {
			return err
		}
		if !fighters.canFight(lineup) {
			return ErrTournamentFighterNotReady
		}
		if existing != nil {
			// 已在等待对手:刷新阵容。updated_ms 变大,正按旧阵容配这张单的配对事务复核时会放弃。
			existing.LineupA, existing.UpdatedMs = encodedLineup, nextTournamentStamp(stamp, existing.UpdatedMs)
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET lineup_a=?,updated_ms=? WHERE match_id=?", nonNilBytes(encodedLineup), existing.UpdatedMs, existing.MatchId); err != nil {
				return err
			}
			matchView = s.toTournamentMatchView(existing, map[uint64]*pb.MatchTournamentSquadRecord{mySquadID: mySquad}, nil)
			return tx.Commit()
		}

		// 还没有等待单:挂出一条。
		if newMatchID == 0 {
			return errors.New("tournament: missing pre-allocated match_id")
		}
		created := &pb.MatchTournamentMatchRecord{
			MatchId:          newMatchID,
			SeasonId:         cur.SeasonId,
			Phase:            uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER),
			RoundIndex:       mySquad.QualifierPlayed + 1,
			SlotIndex:        0,
			SquadAId:         mySquadID,
			SquadBId:         0,
			LineupA:          encodedLineup,
			LineupB:          []byte{},
			ReadyA:           true,
			ReadyB:           false,
			State:            uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT),
			ScheduledStartMs: stamp,
			DeadlineMs:       cur.KnockoutStartMs,
			UpdatedMs:        stamp,
			BestOf:           1,
			CurrentGameIndex: 1,
		}
		if _, err = tx.ExecContext(ctx,
			"INSERT INTO match_tournament_match("+tournamentMatchCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			created.MatchId, created.SeasonId, created.Phase, created.RoundIndex, created.SlotIndex,
			created.SquadAId, created.SquadBId, nonNilBytes(created.LineupA), nonNilBytes(created.LineupB),
			created.ReadyA, created.ReadyB, created.State, 0, 0, 0, false,
			created.ScheduledStartMs, created.DeadlineMs, 0, stamp,
			uint32(1), uint32(1), uint32(0), uint32(0), uint32(0), "", uint64(0),
			false, uint64(0), "", uint64(0), uint32(0), uint64(0), uint64(0), uint32(0),
			uint32(0), uint32(0),
		); err != nil {
			return err
		}
		matchView = s.toTournamentMatchView(created, map[uint64]*pb.MatchTournamentSquadRecord{mySquadID: mySquad}, nil)
		return tx.Commit()
	})
	return matchView, launch, err
}

// tournamentViewSquadsTx 读对局两队给视图填队名、种子与队徽;已在手里的队(known)不再读。
func tournamentViewSquadsTx(ctx context.Context, tx *sql.Tx, m *pb.MatchTournamentMatchRecord, known ...*pb.MatchTournamentSquadRecord) (map[uint64]*pb.MatchTournamentSquadRecord, error) {
	squads := map[uint64]*pb.MatchTournamentSquadRecord{}
	for _, sq := range known {
		if sq != nil {
			squads[sq.SquadId] = sq
		}
	}
	for _, id := range []uint64{m.SquadAId, m.SquadBId} {
		if id == 0 || squads[id] != nil {
			continue
		}
		sq, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=?", id))
		if err != nil {
			return nil, err
		}
		squads[id] = sq
	}
	return squads, nil
}

func resolveAndValidateLineup(members []*pb.TournamentMemberView, requested []uint64, required int) ([]uint64, error) {
	if len(members) < required {
		return nil, ErrTournamentMemberNotEnough
	}
	if len(requested) == 0 {
		// 未显式传阵容则按已保存首发槽位取前 required 人。
		var starters []uint64
		for _, m := range members {
			if m.StarterSlot > 0 {
				starters = append(starters, m.PlayerId)
			}
		}
		if len(starters) < required {
			starters = starters[:0]
			for i := 0; i < required && i < len(members); i++ {
				starters = append(starters, members[i].PlayerId)
			}
		}
		if len(starters) != required {
			return nil, ErrTournamentLineupInvalid
		}
		return starters, nil
	}
	if len(requested) != required {
		return nil, ErrTournamentLineupInvalid
	}
	valid := make(map[uint64]bool, len(members))
	for _, m := range members {
		valid[m.PlayerId] = true
	}
	seen := make(map[uint64]bool, required)
	out := make([]uint64, 0, required)
	for _, pid := range requested {
		if pid == 0 || !valid[pid] || seen[pid] {
			return nil, ErrTournamentLineupInvalid
		}
		seen[pid] = true
		out = append(out, pid)
	}
	return out, nil
}

// ApplyTournamentBattleResult 幂等消费一场锦标赛终局结果:更新海选积分、推进 BO1/BO3 局分与局间换阵或晋级夺冠。
// 先不加锁找到这一局所在的对局,再按锁序(淘汰赛先锁赛季 → 两队升序 → 对局;热身不锁两队,见 tournament_launch.go 文件头)加锁复核;
// 只认仍在打这一局的对局,Kafka 重投、已作废退回的局与迟到的结果都在复核处放弃。
func (s *Store) ApplyTournamentBattleResult(ctx context.Context, event *kafkapb.BattleResultEvent, roundLimit uint32) (bool, error) {
	if event == nil || event.GetBattleId() == 0 {
		return false, nil
	}
	battleID := event.GetBattleId()
	var applied bool
	err := s.Fenced(ctx, func() error {
		applied = false
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		probe, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE battle_id=?", battleID)
		// 局号和「在打」是绑定时一起写的,离开以后不会带着同一局号回来:重投的结果到这里就放下,不再去锁赛季和战队。
		if err != nil || probe == nil || probe.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE) {
			return err
		}
		var season *pb.MatchTournamentSeasonRecord
		if probe.Phase == uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT) {
			// 淘汰赛结果会改对阵树、名次与赛季荣誉,和切阶段、超时裁决、局间开局一样先锁赛季。
			if season, err = scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", probe.SeasonId)); err != nil {
				return err
			}
		}
		sqA, sqB, err := tournamentMatchSquadsTx(ctx, tx, pb.TournamentMatchPhase(probe.Phase), probe.SquadAId, probe.SquadBId)
		if err != nil {
			return err
		}
		m, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=? FOR UPDATE", probe.MatchId)
		if err != nil {
			return err
		}
		if m == nil || m.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE) || m.BattleId != battleID ||
			m.SquadAId != probe.SquadAId || m.SquadBId != probe.SquadBId || sqA == nil || sqB == nil {
			return nil
		}

		outcome := event.GetOutcome()
		if outcome == battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN && event.GetTotalRounds() >= roundLimit && roundLimit > 0 {
			if hasSideSurvivors(event, 0) {
				outcome = battlepb.EBattleOutcome_BATTLE_OUTCOME_DRAW
			}
		}

		rule := s.TournamentCatalog().Rule()
		gameIdx := max(m.CurrentGameIndex, 1)
		applyMvp := func(winnerSquad uint64) error {
			winTeam := -1
			if winnerSquad != 0 && winnerSquad == sqA.SquadId {
				winTeam = 0
			} else if winnerSquad != 0 && winnerSquad == sqB.SquadId {
				winTeam = 1
			}
			mvp, ok := tournament.ComputeMatchMvp(event.GetSettlements(), winTeam)
			if !ok || (m.MvpPlayerId != 0 && mvp.Score <= m.MvpScore) {
				return nil
			}
			mvpSquad := m.SquadAId
			if mvp.TeamIndex != 0 {
				mvpSquad = m.SquadBId
			}
			// 锁住成员行再读名字:注销清理先清成员行上的名字、再清对局行上的(tournament_purge.go)。不锁的话读到的可能是它还没提交的旧名字,
			// 而它又看不见这里还没提交的 MVP,已注销的人的名字就留在对局上了。
			var mvpName string
			if err := tx.QueryRowContext(ctx, "SELECT player_name FROM match_tournament_member WHERE season_id=? AND player_id=? FOR UPDATE", m.SeasonId, mvp.PlayerID).Scan(&mvpName); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if mvpName == "" {
				mvpName = fmt.Sprintf("#%d", mvp.PlayerID)
			}
			m.MvpPlayerId = mvp.PlayerID
			m.MvpPlayerName = mvpName
			m.MvpSquadId = mvpSquad
			m.MvpScore = mvp.Score
			m.MvpDamage = mvp.Damage
			m.MvpHealing = mvp.Healing
			m.MvpControls = mvp.Controls
			return nil
		}
		recordGame := func(winnerSquad uint64) error {
			_, err := tx.ExecContext(ctx,
				"INSERT INTO match_tournament_match_game("+tournamentMatchGameCols+") VALUES(?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE winner_squad_id=VALUES(winner_squad_id),outcome=VALUES(outcome),finished_ms=VALUES(finished_ms)",
				m.MatchId, gameIdx, m.SeasonId, m.Phase, battleID, m.CurrentLeylineElement, winnerSquad, uint32(outcome), stamp)
			return err
		}
		finishSingleGame := func(winnerSquad uint64) error {
			_, err := tx.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,winner_squad_id=?,outcome=?,mvp_player_id=?,mvp_player_name=?,mvp_squad_id=?,mvp_score=?,mvp_damage=?,mvp_healing=?,mvp_controls=?,finished_ms=?,updated_ms=? WHERE match_id=?",
				uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED), winnerSquad, uint32(outcome),
				m.MvpPlayerId, m.MvpPlayerName, m.MvpSquadId, m.MvpScore, m.MvpDamage, m.MvpHealing, m.MvpControls,
				stamp, nextTournamentStamp(stamp, m.UpdatedMs), m.MatchId)
			return err
		}

		var gameWinnerSquadID uint64
		switch pb.TournamentMatchPhase(m.Phase) {
		case pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP:
			// V3 热身约战零污染隔离:只记录小局归档与本场 MVP 表现,绝不改动海选积分、场次、晋级树或预测。
			switch outcome {
			case battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN:
				gameWinnerSquadID = sqA.SquadId
			case battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN:
				gameWinnerSquadID = sqB.SquadId
			}
			if err = applyMvp(gameWinnerSquadID); err != nil {
				return err
			}
			if err = recordGame(gameWinnerSquadID); err != nil {
				return err
			}
			if err = finishSingleGame(gameWinnerSquadID); err != nil {
				return err
			}
		case pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER:
			sqA.QualifierPlayed++
			sqB.QualifierPlayed++
			switch outcome {
			case battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN:
				gameWinnerSquadID = sqA.SquadId
				sqA.QualifierWins++
				sqA.QualifierPoints += rule.GetQualifierWinPoints()
				sqB.QualifierLosses++
				sqB.QualifierPoints += rule.GetQualifierLossPoints()
			case battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN:
				gameWinnerSquadID = sqB.SquadId
				sqB.QualifierWins++
				sqB.QualifierPoints += rule.GetQualifierWinPoints()
				sqA.QualifierLosses++
				sqA.QualifierPoints += rule.GetQualifierLossPoints()
			default:
				sqA.QualifierDraws++
				sqA.QualifierPoints += rule.GetQualifierDrawPoints()
				sqB.QualifierDraws++
				sqB.QualifierPoints += rule.GetQualifierDrawPoints()
			}
			if err = applyMvp(gameWinnerSquadID); err != nil {
				return err
			}
			sqA.HonorBits = tournament.ComputeQualifierHonorBits(sqA.HonorBits, sqA.QualifierPlayed, sqA.QualifierWins, sqA.QualifierLosses, rule.GetParticipationMinMatches())
			sqB.HonorBits = tournament.ComputeQualifierHonorBits(sqB.HonorBits, sqB.QualifierPlayed, sqB.QualifierWins, sqB.QualifierLosses, rule.GetParticipationMinMatches())
			// 名次序键按报名开始时刻算报名先后;报名开始时刻建季后不变,不锁赛季。
			var registrationStartMs uint64
			if err = tx.QueryRowContext(ctx, "SELECT registration_start_ms FROM match_tournament_season WHERE season_id=?", m.SeasonId).Scan(&registrationStartMs); err != nil {
				return err
			}
			for _, sq := range []*pb.MatchTournamentSquadRecord{sqA, sqB} {
				sq.StandingsKey = tournament.StandingsKey(sq.QualifierPoints, sq.QualifierWins, sq.QualifierDraws, sq.RegisteredMs, registrationStartMs)
				if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET qualifier_points=?,qualifier_played=?,qualifier_wins=?,qualifier_losses=?,qualifier_draws=?,honor_bits=?,standings_key=?,updated_ms=? WHERE squad_id=?",
					sq.QualifierPoints, sq.QualifierPlayed, sq.QualifierWins, sq.QualifierLosses, sq.QualifierDraws, sq.HonorBits, sq.StandingsKey, stamp, sq.SquadId); err != nil {
					return err
				}
			}
			if err = recordGame(gameWinnerSquadID); err != nil {
				return err
			}
			if err = finishSingleGame(gameWinnerSquadID); err != nil {
				return err
			}
		default:
			// 淘汰赛每小局必产出唯一胜者(平局按确定性四级决胜规则)。
			switch outcome {
			case battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN:
				gameWinnerSquadID = sqA.SquadId
			case battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN:
				gameWinnerSquadID = sqB.SquadId
			default:
				tieA := extractKnockoutTieMetrics(event, 0, sqA.SquadId, sqA.SeedRank)
				tieB := extractKnockoutTieMetrics(event, 1, sqB.SquadId, sqB.SeedRank)
				if tournament.ResolveKnockoutDrawWinner(tieA, tieB) == 0 {
					gameWinnerSquadID = sqA.SquadId
				} else {
					gameWinnerSquadID = sqB.SquadId
				}
			}
			if err = applyMvp(gameWinnerSquadID); err != nil {
				return err
			}
			if err = recordGame(gameWinnerSquadID); err != nil {
				return err
			}
			if err = s.finishKnockoutGameTx(ctx, tx, season, m, sqA, sqB, gameWinnerSquadID, outcome, false, stamp); err != nil {
				return err
			}
		}

		if err = tx.Commit(); err != nil {
			return err
		}
		applied = true
		return nil
	})
	return applied, err
}

// finishKnockoutGameTx 淘汰赛一局分出胜者以后推进这场对局:记胜场;够胜场就晋级、收场(这场的预测由驱动随后分批结算),否则进入局间换阵。
// 局间换阵的结束时刻就是下一局的开局时刻,记在 scheduled_start_ms(到点没凑齐阵容的判负从它起算,见 takeDueIntermissionTx)。
// noShow 是到点凑不齐阵容判负的那一局(没开打,没有小局行):以判负收场的系列赛记 FORFEIT,只发冠军荣誉,不发零封与逆转。
// 调用方已按锁序锁住赛季、两队与对局行;m 带着这一局之前的胜场与 MVP。
func (s *Store) finishKnockoutGameTx(ctx context.Context, tx *sql.Tx, season *pb.MatchTournamentSeasonRecord, m *pb.MatchTournamentMatchRecord, sqA, sqB *pb.MatchTournamentSquadRecord, gameWinnerSquadID uint64, outcome battlepb.EBattleOutcome, noShow bool, stamp uint64) error {
	if gameWinnerSquadID == sqA.SquadId {
		m.WinsA++
	} else {
		m.WinsB++
	}
	bestOf := max(m.BestOf, 1)
	winsNeeded := bestOf/2 + 1
	m.UpdatedMs = nextTournamentStamp(stamp, m.UpdatedMs)
	if m.WinsA < winsNeeded && m.WinsB < winsNeeded {
		nextGame := max(m.CurrentGameIndex, 1) + 1
		nextLeyline := uint32(tournament.LeylineForGame(tournament.DecodeLeylineSequence(m.LeylineSequence), nextGame))
		nextStart := stamp + s.tournamentIntermissionMs()
		_, err := tx.ExecContext(ctx,
			"UPDATE match_tournament_match SET state=?,wins_a=?,wins_b=?,current_game_index=?,current_leyline_element=?,ready_a=0,ready_b=0,scheduled_start_ms=?,intermission_deadline_ms=?,outcome=?,mvp_player_id=?,mvp_player_name=?,mvp_squad_id=?,mvp_score=?,mvp_damage=?,mvp_healing=?,mvp_controls=?,updated_ms=? WHERE match_id=?",
			uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION), m.WinsA, m.WinsB, nextGame, nextLeyline, nextStart, nextStart, uint32(outcome),
			m.MvpPlayerId, m.MvpPlayerName, m.MvpSquadId, m.MvpScore, m.MvpDamage, m.MvpHealing, m.MvpControls,
			m.UpdatedMs, m.MatchId)
		return err
	}
	winner, loser := sqA, sqB
	winnerWins, loserWins := m.WinsA, m.WinsB
	if m.WinsB >= winsNeeded {
		winner, loser = sqB, sqA
		winnerWins, loserWins = m.WinsB, m.WinsA
	}
	state, honorBestOf := uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED), bestOf
	if noShow {
		state, honorBestOf = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT), 1
	}
	totalRounds := uint32(tournament.TotalKnockoutRounds(int(season.KnockoutTeamCount)))
	isChampion := !m.IsThirdPlace && m.RoundIndex >= totalRounds
	if next := tournament.ComputeKnockoutSeriesHonorBits(winner.HonorBits, honorBestOf, winnerWins, loserWins, isChampion); next != winner.HonorBits {
		winner.HonorBits = next
		if _, err := tx.ExecContext(ctx, "UPDATE match_tournament_squad SET honor_bits=?,updated_ms=? WHERE squad_id=?", next, stamp, winner.SquadId); err != nil {
			return err
		}
	}
	if err := advanceKnockoutWinnerTx(ctx, tx, season, m, winner.SquadId, loser, stamp); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,wins_a=?,wins_b=?,winner_squad_id=?,outcome=?,mvp_player_id=?,mvp_player_name=?,mvp_squad_id=?,mvp_score=?,mvp_damage=?,mvp_healing=?,mvp_controls=?,intermission_deadline_ms=0,finished_ms=?,updated_ms=? WHERE match_id=?",
		state, m.WinsA, m.WinsB, winner.SquadId, uint32(outcome),
		m.MvpPlayerId, m.MvpPlayerName, m.MvpSquadId, m.MvpScore, m.MvpDamage, m.MvpHealing, m.MvpControls,
		stamp, m.UpdatedMs, m.MatchId)
	return err
}

func hasSideSurvivors(event *kafkapb.BattleResultEvent, teamIndex uint32) bool {
	for _, st := range event.GetSettlements() {
		if st.GetPlayerTeamIndex() != teamIndex {
			continue
		}
		if !st.GetIsDead() && !st.GetFled() {
			return true
		}
		for _, pet := range st.GetPets() {
			if !pet.GetIsDead() {
				return true
			}
		}
	}
	return false
}

func extractKnockoutTieMetrics(event *kafkapb.BattleResultEvent, teamIndex uint32, squadID uint64, seedRank uint32) tournament.KnockoutTieMetrics {
	m := tournament.KnockoutTieMetrics{SquadID: squadID, SeedRank: seedRank}
	survive := func(health, maxHealth uint64) {
		m.SurvivingUnits++
		if maxHealth > 0 { // 比的是各自剩下几成,不是气血数:否则气血上限高的一方天生占便宜
			m.RemainingHpBpsSum += min(health, maxHealth) * 10000 / maxHealth
		}
	}
	for _, st := range event.GetSettlements() {
		if st.GetPlayerTeamIndex() != teamIndex {
			continue
		}
		if !st.GetIsDead() && !st.GetFled() {
			survive(st.GetHealth(), st.GetMaxHealth())
		}
		for _, pet := range st.GetPets() {
			if !pet.GetIsDead() {
				survive(pet.GetHealth(), pet.GetMaxHealth())
			}
		}
	}
	return m
}

// advanceKnockoutWinnerTx 按一场淘汰赛的胜负定名次、把胜者(半决赛还有败者)填进下一轮,决赛写冠军荣誉与名册。
// 调用方(战果、局间判负、到期裁决)都已锁住赛季行与两队。
func advanceKnockoutWinnerTx(ctx context.Context, tx *sql.Tx, season *pb.MatchTournamentSeasonRecord, m *pb.MatchTournamentMatchRecord, winnerSquadID uint64, loser *pb.MatchTournamentSquadRecord, stamp uint64) error {
	totalRounds := uint32(tournament.TotalKnockoutRounds(int(season.KnockoutTeamCount)))
	if m.IsThirdPlace {
		// V3 季军争夺战:胜者定档第 3 名并写入赛季季军荣誉,败者定档第 4 名。
		if loser != nil && loser.SquadId != 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,final_rank=4,updated_ms=? WHERE squad_id=?",
				uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED), stamp, loser.SquadId); err != nil {
				return err
			}
		}
		if winnerSquadID != 0 {
			var thirdName string
			var thirdEmblem uint32
			if err := tx.QueryRowContext(ctx, "SELECT name,emblem_id FROM match_tournament_squad WHERE squad_id=?", winnerSquadID).Scan(&thirdName, &thirdEmblem); err != nil {
				return err
			}
			if !tournament.IsValidEmblemID(thirdEmblem) {
				thirdEmblem = tournament.DefaultEmblemID
			}
			if _, err := tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,final_rank=3,updated_ms=? WHERE squad_id=?",
				uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED), stamp, winnerSquadID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE match_tournament_season SET third_place_squad_id=?,third_place_squad_name=?,third_place_emblem_id=?,updated_ms=? WHERE season_id=?",
				winnerSquadID, thirdName, thirdEmblem, stamp, season.SeasonId); err != nil {
				return err
			}
		}
		return nil
	}

	if m.RoundIndex >= totalRounds {
		// 总决赛结束:亚军定档第 2 名,冠军写入队徽、外观快照与总决赛 MVP。
		if loser != nil && loser.SquadId != 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,final_rank=2,updated_ms=? WHERE squad_id=?",
				uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED), stamp, loser.SquadId); err != nil {
				return err
			}
		}
		var champName string
		var champEmblem, champHonor uint32
		if err := tx.QueryRowContext(ctx, "SELECT name,emblem_id,honor_bits FROM match_tournament_squad WHERE squad_id=?", winnerSquadID).Scan(&champName, &champEmblem, &champHonor); err != nil {
			return err
		}
		if !tournament.IsValidEmblemID(champEmblem) {
			champEmblem = tournament.DefaultEmblemID
		}
		champHonor |= tournament.HonorBitChampion
		// 读名单时赛季行已经锁着(见函数注释):注销清理也先锁它再清名字(purgeTournamentMemberTx),谁先谁后名册里都不会留下已注销的人。
		memberRecs, err := loadSquadMemberRecordsTx(ctx, tx, winnerSquadID)
		if err != nil {
			return err
		}
		blob, err := (proto.MarshalOptions{Deterministic: true}).Marshal(&pb.MatchTournamentChampionMembersBlob{Members: memberRecs})
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,final_rank=1,honor_bits=?,updated_ms=? WHERE squad_id=?",
			uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_CHAMPION), champHonor, stamp, winnerSquadID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET champion_squad_id=?,champion_squad_name=?,champion_emblem_id=?,champion_member_summary=?,champion_members_blob=?,final_mvp_player_id=?,final_mvp_player_name=?,final_mvp_score=?,champion_honor_bits=?,updated_ms=? WHERE season_id=?",
			winnerSquadID, champName, champEmblem, championMemberSummary(memberRecs), nonNilBytes(blob), m.MvpPlayerId, m.MvpPlayerName, m.MvpScore, champHonor, stamp, season.SeasonId)
		return err
	}

	// 检查本赛季末轮是否存在季军争夺战(slot=1, is_third_place=1);若当前为半决赛,败者进入季军战而非直接淘汰。
	routedLoserToThird := false
	if totalRounds >= 2 && m.RoundIndex == totalRounds-1 && loser != nil && loser.SquadId != 0 {
		var thirdMatchID uint64
		err := tx.QueryRowContext(ctx,
			"SELECT match_id FROM match_tournament_match WHERE season_id=? AND phase=? AND round_index=? AND slot_index=1 AND is_third_place=1 LIMIT 1",
			season.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT), totalRounds).Scan(&thirdMatchID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if thirdMatchID != 0 {
			col := "squad_a_id"
			if m.SlotIndex%2 == 1 {
				col = "squad_b_id"
			}
			if _, err := tx.ExecContext(ctx, "UPDATE match_tournament_match SET "+col+"=?,updated_ms=GREATEST(?,updated_ms+1) WHERE match_id=?",
				loser.SquadId, stamp, thirdMatchID); err != nil {
				return err
			}
			routedLoserToThird = true
			// 若另一场半决赛因 3 队轮空无败者,则本队自动轮空夺季军。
			var siblingState uint32
			err = tx.QueryRowContext(ctx,
				"SELECT state FROM match_tournament_match WHERE season_id=? AND phase=? AND round_index=? AND slot_index=? LIMIT 1",
				season.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT), m.RoundIndex, m.SlotIndex^1).Scan(&siblingState)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if siblingState == uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_BYE) {
				var thirdName string
				var thirdEmblem uint32
				if err = tx.QueryRowContext(ctx, "SELECT name,emblem_id FROM match_tournament_squad WHERE squad_id=?", loser.SquadId).Scan(&thirdName, &thirdEmblem); err != nil {
					return err
				}
				if !tournament.IsValidEmblemID(thirdEmblem) {
					thirdEmblem = tournament.DefaultEmblemID
				}
				if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,winner_squad_id=?,finished_ms=?,updated_ms=GREATEST(?,updated_ms+1) WHERE match_id=?",
					uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_BYE), loser.SquadId, stamp, stamp, thirdMatchID); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,final_rank=3,updated_ms=? WHERE squad_id=?",
					uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED), stamp, loser.SquadId); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET third_place_squad_id=?,third_place_squad_name=?,third_place_emblem_id=?,updated_ms=? WHERE season_id=?",
					loser.SquadId, thirdName, thirdEmblem, stamp, season.SeasonId); err != nil {
					return err
				}
			}
		}
	}

	if !routedLoserToThird && loser != nil && loser.SquadId != 0 {
		elimRank := tournament.RankForEliminatedRound(int(season.KnockoutTeamCount), int(m.RoundIndex))
		if _, err := tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,final_rank=?,updated_ms=? WHERE squad_id=?",
			uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED), elimRank, stamp, loser.SquadId); err != nil {
			return err
		}
	}
	// 非决赛:将胜者填入下一轮 (round_index+1, slot_index/2) 的 A 或 B 槽位。
	nextRound := m.RoundIndex + 1
	nextSlot := m.SlotIndex / 2
	col := "squad_a_id"
	if m.SlotIndex%2 == 1 {
		col = "squad_b_id"
	}
	_, err := tx.ExecContext(ctx, "UPDATE match_tournament_match SET "+col+"=?,updated_ms=GREATEST(?,updated_ms+1) WHERE season_id=? AND phase=? AND round_index=? AND slot_index=?",
		winnerSquadID, stamp, season.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT), nextRound, nextSlot)
	return err
}

// AdvanceTournamentSeason 可恢复驱动锦标赛四阶段推进(REGISTRATION -> QUALIFIER -> KNOCKOUT -> SETTLED -> 下届)。
// idAlloc 须在事务外预分配所需永久 ID(严禁事务内调 RPC)。
func (s *Store) AdvanceTournamentSeason(ctx context.Context, nowOverrideMs uint64, idAlloc func(count int) ([]uint64, error)) error {
	if s == nil || s.DB == nil {
		return nil
	}
	stamp := nowOverrideMs
	if stamp == 0 {
		var err error
		if stamp, err = s.Now(ctx); err != nil {
			return err
		}
	}
	// 先只读探测当前赛季阶段与下一动作所需 ID 数量(在事务外预分配,严禁事务内 RPC)。
	var cur *pb.MatchTournamentSeasonRecord
	if err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		cur, err = s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		return tx.Commit()
	}); err != nil {
		return err
	}

	// 切阶段只做有界的事,整季的扫尾与结算分批做(tournament_scale.go):每拍每种至多 tournamentSweepBatchesPerCall 批、
	// 各种合计不超过 tournamentAdvanceBudget,小赛季一拍做完,大赛季几拍做完。
	until := time.Now().Add(tournamentAdvanceBudget)
	switch pb.TournamentStage(cur.Stage) {
	case pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION:
		if stamp < cur.QualifierStartMs {
			return nil
		}
		if err := s.transitionToQualifier(ctx, cur.SeasonId, stamp); err != nil {
			return err
		}
		_, err := s.sweepTournamentDraftSquads(ctx, cur.SeasonId, stamp, until)
		return err

	case pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER:
		// 报名截止时的草稿队都处理完(转已报名或作废)才能切淘汰赛。
		drained, err := s.sweepTournamentDraftSquads(ctx, cur.SeasonId, stamp, until)
		if err != nil || !drained || stamp < cur.KnockoutStartMs {
			return err
		}
		// 预分配最多 16 场淘汰赛对局 ID(16 强正赛 15 场 + 四强季军争夺战 1 场)。
		ids, err := idAlloc(16)
		if err != nil {
			return err
		}
		if err = s.transitionToKnockout(ctx, cur.SeasonId, stamp, ids); err != nil {
			return err
		}
		_, err = s.sweepTournamentKnockoutRanks(ctx, cur.SeasonId, stamp, until)
		return err

	case pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT:
		// 1. 给对阵树以外的队定名次、关掉没成局的等待单。
		ranked, err := s.sweepTournamentKnockoutRanks(ctx, cur.SeasonId, stamp, until)
		if err != nil {
			return err
		}
		// 2. 到期未开打的淘汰赛槽位做弃权裁决并推进轮空。
		if err = s.resolveOverdueKnockoutMatches(ctx, cur, stamp); err != nil {
			return err
		}
		// 3. 打完的对局分批结算预测。
		predictionsSettled, err := s.settleTournamentPredictions(ctx, cur, stamp, until)
		if err != nil || !ranked || !predictionsSettled {
			return err
		}
		// 4. 决出总冠军或到了强制结算时刻:开工,再分批发奖,最后一批翻 SETTLED。
		ready, err := s.tournamentReadyToSettle(ctx, cur, stamp)
		if err != nil || !ready {
			return err
		}
		if cur.SettleStep == 0 {
			if err = s.beginTournamentSettlement(ctx, cur.SeasonId, stamp); err != nil {
				return err
			}
			// 开工以后不再有新的预测落库;第 3 步之后、开工之前落库的预测在这里结算完,神机竞猜礼才按全集发。
			if predictionsSettled, err = s.settleTournamentPredictions(ctx, cur, stamp, until); err != nil || !predictionsSettled {
				return err
			}
		}
		for i := 0; tournamentMayRunBatch(i, until); i++ {
			ids, err := idAlloc(tournamentSweepBatchSize)
			if err != nil {
				return err
			}
			if settled, err := s.settleTournamentSeasonBatch(ctx, cur.SeasonId, stamp, ids); err != nil || settled {
				return err
			}
		}
		return nil

	case pb.TournamentStage_TOURNAMENT_STAGE_SETTLED:
		if stamp < cur.EndMs {
			return nil
		}
		return s.openNextTournamentSeason(ctx, cur.SeasonId, stamp)
	}
	return nil
}

func (s *Store) transitionToQualifier(ctx context.Context, seasonID uint32, stamp uint64) error {
	return s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		cur, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", seasonID))
		if err != nil || cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION) || stamp < cur.QualifierStartMs {
			return err
		}
		// 只翻阶段;草稿队转已报名或作废、邀请过期由 sweepTournamentDraftSquads 分批做(草稿队可能有上百万支)。
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET stage=?,updated_ms=? WHERE season_id=?",
			uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER), stamp, seasonID); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (s *Store) transitionToKnockout(ctx context.Context, seasonID uint32, stamp uint64, preallocatedIDs []uint64) error {
	return s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		cur, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", seasonID))
		if err != nil || cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER) || stamp < cur.KnockoutStartMs {
			return err
		}
		// 对阵树行的 updated_ms(行版本兼就绪时刻)取库时钟,不取 stamp:GM 推进把 stamp 拨到将来,写进去以后每次写都只能 +1,
		// 按就绪时刻判超时的兜底(ReleaseStaleTournamentLaunches)就永远等不到。赛程字段照旧按 stamp 排。
		versionMs, err := now(ctx, tx)
		if err != nil {
			return err
		}
		// 先锁全部配对闸(锁序:赛季 → 配对闸 → 战队,见 tournament_launch.go 文件头):海选配对、挂单都先锁一条闸再读阶段,
		// 锁住全部以后在做的都已提交、之后来的读到淘汰赛就不做,再看有没有海选对局已就绪或在打,之后就不会再冒出新的。
		// 不再锁全部已报名队:报名的队可能有上百万支,一个事务锁不下。
		if err = lockAllTournamentGatesTx(ctx, tx, seasonID, tournamentGatePairing); err != nil {
			return err
		}
		// 海选还有对局已就绪或在打:等它们落定再切(它们的结果要计入积分与种子)。热身不计积分,不等。
		if inFlight, err := queryTournamentMatchTx(ctx, tx,
			"SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state IN(2,3) LIMIT 1 FOR UPDATE",
			seasonID, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER)); err != nil {
			return err
		} else if inFlight != nil {
			return ErrTournamentGamesInFlight
		}

		// 只有海选打满参与保底场次的达标队排种子、进对阵树(策划 V1 2.2 第 3 点按「海选有效战队数 M」定规模)。
		// 顺着名次序索引取前 16 支达标队就定得下规模与种子:规模至多 16 强,达标队多于 16 支时规模与 16 支时相同。
		// 对阵树以外的队由 sweepTournamentKnockoutRanks 接着按名次序分批定名次;没打满的出局且不定名次:否则一场不打
		// 也能靠对手缺席判负拿名次奖(project-vision 红线 2「零操作收益倒挂正常游玩」)。没成局的等待单也由它分批关。
		rule := s.TournamentCatalog().Rule()
		rows, err := tx.QueryContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE season_id=? AND state=? AND qualifier_played>=? ORDER BY standings_key ASC, squad_id ASC LIMIT 16 FOR UPDATE",
			seasonID, uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED), rule.GetParticipationMinMatches())
		if err != nil {
			return err
		}
		var entries []*pb.MatchTournamentSquadRecord
		for rows.Next() {
			sq, e := scanTournamentSquad(rows)
			if e != nil {
				rows.Close()
				return e
			}
			entries = append(entries, sq)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		bracketSize := tournament.KnockoutBracketSize(len(entries), rule.GetKnockoutMaxTeams())
		entries = entries[:min(bracketSize, len(entries))]
		for idx, sq := range entries {
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET seed_rank=?,updated_ms=? WHERE squad_id=?", uint32(idx+1), stamp, sq.SquadId); err != nil {
				return err
			}
		}

		if bracketSize == 0 {
			// 达标队不足 2 支不办淘汰赛:进 KNOCKOUT 且 knockout_team_count=0,谁都不定名次(tournament.FinalRankWithoutKnockout),
			// 扫尾把队都收成出局,随后转 SETTLED,打满场次的照发参与奖。
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET stage=?,knockout_team_count=0,knockout_ranked_count=0,updated_ms=? WHERE season_id=?",
				uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT), stamp, seasonID); err != nil {
				return err
			}
			return tx.Commit()
		}

		totalRounds := tournament.TotalKnockoutRounds(bracketSize)
		roundWindowMs := uint64(rule.GetKnockoutRoundTimeoutSeconds()) * 1000
		if roundWindowMs == 0 {
			roundWindowMs = 14400_000
		}
		pairs := tournament.SeedPairs(bracketSize)
		idCursor := 0
		nextID := func() (uint64, error) {
			if idCursor >= len(preallocatedIDs) || preallocatedIDs[idCursor] == 0 {
				return 0, errors.New("tournament: insufficient pre-allocated knockout match IDs")
			}
			id := preallocatedIDs[idCursor]
			idCursor++
			return id, nil
		}

		// 生成全部轮次对阵树行(第 1 轮填种子对位,后续轮次预建空槽)。
		roundMatches := make([][]*pb.MatchTournamentMatchRecord, totalRounds+1)
		for r := 1; r <= totalRounds; r++ {
			slots := bracketSize >> r
			rStart := stamp + uint64(r-1)*roundWindowMs
			// 截止不晚于结算时刻:到了结算时刻所有没打完的对局都已到期,裁决完才能结算(beginTournamentSettlement)。
			rDeadline := min(rStart+roundWindowMs, cur.SettleStartMs)
			for slot := 0; slot < slots; slot++ {
				mid, err := nextID()
				if err != nil {
					return err
				}
				bestOf := tournament.BestOfForKnockout(bracketSize, r, rule.GetBo3Top4Enabled())
				leylineSeq := tournament.DrawLeylines(seasonID, mid, bestOf)
				firstLeyline := uint32(tournament.LeylineForGame(leylineSeq, 1))
				rec := &pb.MatchTournamentMatchRecord{
					MatchId:               mid,
					SeasonId:              seasonID,
					Phase:                 uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT),
					RoundIndex:            uint32(r),
					SlotIndex:             uint32(slot),
					LineupA:               []byte{},
					LineupB:               []byte{},
					State:                 uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT),
					FeaturedSpectate:      true,
					ScheduledStartMs:      rStart,
					DeadlineMs:            rDeadline,
					UpdatedMs:             versionMs,
					BestOf:                bestOf,
					CurrentGameIndex:      1,
					CurrentLeylineElement: firstLeyline,
					LeylineSequence:       tournament.EncodeLeylineSequence(leylineSeq),
				}
				if r == 1 {
					seedA, seedB := pairs[slot][0], pairs[slot][1]
					if seedA <= len(entries) {
						rec.SquadAId = entries[seedA-1].SquadId
					}
					if seedB <= len(entries) {
						rec.SquadBId = entries[seedB-1].SquadId
					}
					if rec.SquadAId != 0 && rec.SquadBId == 0 {
						rec.State = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_BYE)
						rec.WinnerSquadId = rec.SquadAId
						rec.FinishedMs = stamp
					} else if rec.SquadBId != 0 && rec.SquadAId == 0 {
						rec.State = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_BYE)
						rec.WinnerSquadId = rec.SquadBId
						rec.FinishedMs = stamp
					}
				}
				roundMatches[r] = append(roundMatches[r], rec)
			}
		}
		// V3 季军争夺战:四强及以上淘汰赛且开关开启时,在末轮追加 slot=1 季军争夺战(同样支持 BO3 与独立灵脉抽签)。
		if bracketSize >= 4 && rule.GetThirdPlaceMatchEnabled() {
			mid, err := nextID()
			if err != nil {
				return err
			}
			rStart := stamp + uint64(totalRounds-1)*roundWindowMs
			rDeadline := min(rStart+roundWindowMs, cur.SettleStartMs)
			bestOf := tournament.BestOfForKnockout(bracketSize, totalRounds, rule.GetBo3Top4Enabled())
			leylineSeq := tournament.DrawLeylines(seasonID, mid, bestOf)
			firstLeyline := uint32(tournament.LeylineForGame(leylineSeq, 1))
			roundMatches[totalRounds] = append(roundMatches[totalRounds], &pb.MatchTournamentMatchRecord{
				MatchId:               mid,
				SeasonId:              seasonID,
				Phase:                 uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT),
				RoundIndex:            uint32(totalRounds),
				SlotIndex:             1,
				LineupA:               []byte{},
				LineupB:               []byte{},
				State:                 uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT),
				FeaturedSpectate:      true,
				ScheduledStartMs:      rStart,
				DeadlineMs:            rDeadline,
				UpdatedMs:             versionMs,
				BestOf:                bestOf,
				CurrentGameIndex:      1,
				CurrentLeylineElement: firstLeyline,
				LeylineSequence:       tournament.EncodeLeylineSequence(leylineSeq),
				IsThirdPlace:          true,
			})
		}
		// 把首轮 BYE 胜者预先填入第 2 轮槽位。
		if totalRounds >= 2 {
			for _, m := range roundMatches[1] {
				if m.State == uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_BYE) && m.WinnerSquadId != 0 {
					target := roundMatches[2][m.SlotIndex/2]
					if m.SlotIndex%2 == 0 {
						target.SquadAId = m.WinnerSquadId
					} else {
						target.SquadBId = m.WinnerSquadId
					}
				}
			}
		}
		for r := 1; r <= totalRounds; r++ {
			for _, rec := range roundMatches[r] {
				if _, err = tx.ExecContext(ctx,
					"INSERT INTO match_tournament_match("+tournamentMatchCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
					rec.MatchId, rec.SeasonId, rec.Phase, rec.RoundIndex, rec.SlotIndex,
					rec.SquadAId, rec.SquadBId, nonNilBytes(rec.LineupA), nonNilBytes(rec.LineupB),
					rec.ReadyA, rec.ReadyB, rec.State, rec.BattleId, rec.WinnerSquadId, rec.Outcome,
					rec.FeaturedSpectate, rec.ScheduledStartMs, rec.DeadlineMs, rec.FinishedMs, rec.UpdatedMs,
					rec.BestOf, rec.CurrentGameIndex, rec.WinsA, rec.WinsB, rec.CurrentLeylineElement, rec.LeylineSequence, rec.IntermissionDeadlineMs,
					rec.IsThirdPlace, uint64(0), "", uint64(0), uint32(0), uint64(0), uint64(0), uint32(0),
					uint32(0), uint32(0),
				); err != nil {
					return err
				}
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET stage=?,knockout_team_count=?,knockout_ranked_count=?,updated_ms=? WHERE season_id=?",
			uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT), uint32(bracketSize), uint32(len(entries)), stamp, seasonID); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// resolveOverdueKnockoutMatches 到了本场截止还没打完的淘汰赛对局按规则裁决、推进对阵树,对阵树不会卡死:
//   - 两方都在:按 tournamentOverdueWinner;
//   - 一方空槽:空槽的上游还没打完就先不裁(等上游的胜者或季军战的败者填进来),上游打完了才判在场的一方晋级;
//   - 两方都空:上游都打完了就收场、无胜者,下一轮对应槽位到它的截止再按同样规则处理。
//
// stamp 到了结算时刻,还有淘汰赛对局已就绪或在打,整批先不裁、回 ErrTournamentGamesInFlight:裁了的话依赖它的下一轮会按缺席判掉,
// 它的结果晚到又会改写已经结算的名次。没到结算时刻的,在打的对局截止前不会出现在这一批里(在打的状态不在裁决范围)。
// 同一批按轮次、槽位顺序处理,每行都在锁下重读:前面刚裁完的对局把胜者填进了后面轮次的槽位。
func (s *Store) resolveOverdueKnockoutMatches(ctx context.Context, cur *pb.MatchTournamentSeasonRecord, stamp uint64) error {
	if cur.KnockoutTeamCount == 0 {
		return nil
	}
	knockout := uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT)
	if stamp < cur.SettleStartMs {
		// 平时每 5 秒一次的驱动先不加锁看一眼,没有到期的就不锁赛季。
		var due uint64
		err := s.DB.QueryRowContext(ctx, "SELECT match_id FROM match_tournament_match WHERE season_id=? AND phase=? AND state IN(1,7) AND deadline_ms>0 AND deadline_ms<=? LIMIT 1",
			cur.SeasonId, knockout, stamp).Scan(&due)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		season, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", cur.SeasonId))
		if err != nil || season.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) || season.KnockoutTeamCount == 0 {
			return err
		}
		// 锁序:赛季 → 战队 → 对局。裁决会改两队的名次与状态;对阵树里还在比的队至多 16 支,都在第一轮的对局里。
		// 不按「已报名」整片锁:切淘汰赛的扫尾没做完时,还没定名次的已报名队可能有上百万支。
		bracketIDs, err := tournamentBracketSquadIDs(ctx, tx, season.SeasonId)
		if err != nil {
			return err
		}
		live, err := queryTournamentSquadsByID(ctx, tx, bracketIDs, " AND state=? FOR UPDATE", uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED))
		if err != nil {
			return err
		}
		seeds := map[uint64]uint32{}
		for id, sq := range live {
			seeds[id] = sq.SeedRank
		}
		// 锁住全部还在比的队以后再看:淘汰赛备战要锁本队才能把对局转 READY,之后就不会再冒出新的。
		if stamp >= season.SettleStartMs {
			if inFlight, err := queryTournamentMatchTx(ctx, tx,
				"SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state IN(2,3) LIMIT 1 FOR UPDATE", season.SeasonId, knockout); err != nil {
				return err
			} else if inFlight != nil {
				return ErrTournamentGamesInFlight
			}
		}
		overdue, err := queryTournamentMatches(ctx, tx,
			"SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state IN(1,7) AND deadline_ms>0 AND deadline_ms<=? ORDER BY round_index ASC, slot_index ASC FOR UPDATE",
			season.SeasonId, knockout, stamp)
		if err != nil {
			return err
		}
		totalRounds := uint32(tournament.TotalKnockoutRounds(int(season.KnockoutTeamCount)))
		for _, listed := range overdue {
			m, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=? FOR UPDATE", listed.MatchId)
			if err != nil {
				return err
			}
			if m == nil || (m.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT) &&
				m.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION)) {
				continue
			}
			doneA, doneB := true, true
			if feederRound, slotA, slotB, ok := tournamentFeederSlots(m, totalRounds); ok {
				if doneA, err = knockoutFeederDoneTx(ctx, tx, season.SeasonId, feederRound, slotA); err != nil {
					return err
				}
				if doneB, err = knockoutFeederDoneTx(ctx, tx, season.SeasonId, feederRound, slotB); err != nil {
					return err
				}
			}
			var winnerID, loserID uint64
			switch {
			case m.SquadAId == 0 && m.SquadBId == 0:
				if !doneA || !doneB {
					continue
				}
			case m.SquadAId == 0 || m.SquadBId == 0:
				if (m.SquadAId == 0 && !doneA) || (m.SquadBId == 0 && !doneB) {
					continue
				}
				winnerID = m.SquadAId + m.SquadBId // 只有一方在场
			default:
				winnerID, loserID = tournamentOverdueWinner(m, seeds[m.SquadAId], seeds[m.SquadBId])
			}
			if winnerID != 0 {
				var loser *pb.MatchTournamentSquadRecord
				if loserID != 0 {
					loser = &pb.MatchTournamentSquadRecord{SquadId: loserID}
				}
				if err = advanceKnockoutWinnerTx(ctx, tx, season, m, winnerID, loser, stamp); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,winner_squad_id=?,intermission_deadline_ms=0,finished_ms=?,updated_ms=? WHERE match_id=?",
				uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT), winnerID, stamp, nextTournamentStamp(stamp, m.UpdatedMs), m.MatchId); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

// tournamentFeederSlots 给这场对局两个槽位送人的上一轮对局:普通对局是上一轮的 2s 与 2s+1 号(胜者分别进 A、B 槽),
// 季军战是两场半决赛(败者分别进 A、B 槽)。第一轮没有上游,ok 为假。
func tournamentFeederSlots(m *pb.MatchTournamentMatchRecord, totalRounds uint32) (round, slotA, slotB uint32, ok bool) {
	if m.IsThirdPlace {
		return totalRounds - 1, 0, 1, totalRounds >= 2
	}
	if m.RoundIndex <= 1 {
		return 0, 0, 0, false
	}
	return m.RoundIndex - 1, m.SlotIndex * 2, m.SlotIndex*2 + 1, true
}

// knockoutFeederDoneTx 上游对局是否已经落定(打完、轮空或判负)。上游行不存在按已落定处理:没有人会从那里来。
func knockoutFeederDoneTx(ctx context.Context, tx *sql.Tx, seasonID, round, slot uint32) (bool, error) {
	var state uint32
	err := tx.QueryRowContext(ctx, "SELECT state FROM match_tournament_match WHERE season_id=? AND phase=? AND round_index=? AND slot_index=? AND is_third_place=0 FOR UPDATE",
		seasonID, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT), round, slot).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	switch pb.TournamentMatchState(state) {
	case pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_BYE, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT:
		return true, nil
	}
	return false, nil
}

// tournamentOverdueWinner 截止时双方都在却没打完的对局判给谁:系列赛胜场多的 → 只有一方按了就绪的那一方 →
// 海选种子靠前的(种子数小;没有种子的排在后面)。BO3 打到一半到截止,按已打的胜场判,不按种子推翻比分。
func tournamentOverdueWinner(m *pb.MatchTournamentMatchRecord, seedA, seedB uint32) (winner, loser uint64) {
	aWins := false
	switch {
	case m.WinsA != m.WinsB:
		aWins = m.WinsA > m.WinsB
	case m.ReadyA != m.ReadyB:
		aWins = m.ReadyA
	default:
		aWins = seedB == 0 || (seedA != 0 && seedA <= seedB)
	}
	if aWins {
		return m.SquadAId, m.SquadBId
	}
	return m.SquadBId, m.SquadAId
}

func (s *Store) openNextTournamentSeason(ctx context.Context, currentSeasonID uint32, stamp uint64) error {
	return s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		cur, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", currentSeasonID))
		if err != nil || cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_SETTLED) || stamp < cur.EndMs {
			return err
		}
		next := buildNewTournamentSeason(currentSeasonID+1, stamp, s.TournamentCatalog())
		_, err = tx.ExecContext(ctx,
			"INSERT IGNORE INTO match_tournament_season("+tournamentSeasonCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			next.SeasonId, next.SeasonKey, next.RuleVersion, next.Stage,
			next.RegistrationStartMs, next.QualifierStartMs, next.KnockoutStartMs, next.SettleStartMs, next.EndMs,
			next.BattleTeamSize, next.RosterMaxSize, next.KnockoutTeamCount,
			0, "", "", 0, stamp, []byte{},
			uint32(0), uint64(0), "", uint32(0), uint64(0), "", uint32(0), uint32(0),
			uint32(0), uint32(0), uint64(0),
		)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
}

// ClaimableTournamentRewards 查询玩家待领取的赛季锦标赛奖励原件(用于主动领取或邮件发件箱投递)。
func (s *Store) ClaimableTournamentRewards(ctx context.Context, playerID uint64, seasonID uint32) ([]*pb.MatchTournamentRewardRecord, error) {
	query := "SELECT " + tournamentRewardCols + " FROM match_tournament_reward WHERE player_id=? AND delivery_state=?"
	args := []any{playerID, uint32(pb.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMABLE)}
	if seasonID != 0 {
		query += " AND season_id=?"
		args = append(args, seasonID)
	}
	query += " ORDER BY season_id DESC, tier_kind ASC"
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.MatchTournamentRewardRecord
	for rows.Next() {
		r, e := scanTournamentReward(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkTournamentRewardClaimed 幂等标记单条锦标赛奖励已投递/已领取(严禁重复发放)。
func (s *Store) MarkTournamentRewardClaimed(ctx context.Context, seasonID uint32, playerID uint64, tierKind uint32, mailID uint64) (*pb.TournamentPlayerRewardView, error) {
	var view *pb.TournamentPlayerRewardView
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, playerID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		r, err := scanTournamentReward(tx.QueryRowContext(ctx, "SELECT "+tournamentRewardCols+" FROM match_tournament_reward WHERE season_id=? AND player_id=? AND tier_kind=? FOR UPDATE",
			seasonID, playerID, tierKind))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentRewardUnavailable
		}
		if err != nil {
			return err
		}
		if r.DeliveryState == uint32(pb.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMABLE) {
			r.DeliveryState = uint32(pb.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMED)
			r.MailId = mailID
			r.ClaimedMs = stamp
			r.UpdatedMs = stamp
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_reward SET delivery_state=?,mail_id=?,claimed_ms=?,updated_ms=? WHERE season_id=? AND player_id=? AND tier_kind=?",
				r.DeliveryState, mailID, stamp, stamp, seasonID, playerID, tierKind); err != nil {
				return err
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		view = toTournamentRewardView(r)
		return nil
	})
	return view, err
}

func nonNilBytes(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// TakeDueIntermissionLaunches 驱动每轮扫一遍 BO3 局间换阵到点的对局,每场各开一个事务按锁序处理(takeDueIntermissionTx),
// 返回转 READY 的开局规格。中途出错也带回已转 READY 的规格,调用方照样开局,不让它们干等超时释放。
func (s *Store) TakeDueIntermissionLaunches(ctx context.Context) ([]*TournamentLaunchSpec, error) {
	if s == nil || s.DB == nil {
		return nil, nil
	}
	season, err := s.latestTournamentSeason(ctx)
	if err != nil || season == nil || season.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) {
		return nil, err
	}
	stamp, err := s.Now(ctx)
	if err != nil {
		return nil, err
	}
	// 过了本场截止的不在这里开,交给超时裁决(按已打的胜场判)。
	due, err := queryTournamentMatches(ctx, s.DB,
		"SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state=? AND intermission_deadline_ms>0 AND intermission_deadline_ms<=? AND deadline_ms>? ORDER BY match_id ASC LIMIT 16",
		season.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT), uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION), stamp, stamp)
	if err != nil {
		return nil, err
	}
	var specs []*TournamentLaunchSpec
	for _, m := range due {
		spec, err := s.takeDueIntermissionTx(ctx, m)
		if err != nil {
			return specs, err
		}
		if spec != nil {
			specs = append(specs, spec)
		}
	}
	return specs, nil
}

// tournamentIntermissionAction 局间换阵到点以后这一场该怎么办。
type tournamentIntermissionAction uint8

const (
	intermissionRetry   tournamentIntermissionAction = iota // 15 秒后再看
	intermissionLaunch                                      // 双方都能开战、有共同机房:开下一局
	intermissionNoShowA                                     // A 方凑不齐能开战的阵容,这一局判负
	intermissionNoShowB                                     // B 方凑不齐能开战的阵容,这一局判负
)

// tournamentIntermissionDecision 局间到点的决定(纯函数,规则由单测锁住):双方都能开战而且有共同机房就开局;
// 过了下一局开局时刻 tournamentNoShowGraceMs 仍只有一方凑不齐,那一方这一局判负;双方都凑不齐、或都能开战却没有共同机房,
// 不判任何一方,一直重试到本场截止,由超时裁决按已打的胜场判。
func tournamentIntermissionDecision(readyA, readyB, together bool, stamp, scheduledStartMs uint64) tournamentIntermissionAction {
	switch {
	case readyA && readyB && together:
		return intermissionLaunch
	case readyA != readyB && stamp >= scheduledStartMs+tournamentNoShowGraceMs:
		if readyA {
			return intermissionNoShowB
		}
		return intermissionNoShowA
	}
	return intermissionRetry
}

// takeDueIntermissionTx 处理一场局间换阵到点的对局。锁序:赛季 → 两队 → 对局;判负的那一局与赛后结算同样推进对阵树,所以要锁赛季。
func (s *Store) takeDueIntermissionTx(ctx context.Context, due *pb.MatchTournamentMatchRecord) (*TournamentLaunchSpec, error) {
	var spec *TournamentLaunchSpec
	err := s.Fenced(ctx, func() error {
		spec = nil
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		season, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", due.SeasonId))
		if err != nil {
			return err
		}
		sqA, sqB, err := tournamentMatchSquadsTx(ctx, tx, pb.TournamentMatchPhase(due.Phase), due.SquadAId, due.SquadBId)
		if err != nil {
			return err
		}
		m, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=? FOR UPDATE", due.MatchId)
		if err != nil {
			return err
		}
		if m == nil || sqA == nil || sqB == nil || m.SquadAId != due.SquadAId || m.SquadBId != due.SquadBId ||
			m.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION) ||
			m.IntermissionDeadlineMs == 0 || m.IntermissionDeadlineMs > stamp || stamp >= m.DeadlineMs {
			return nil
		}
		lineupA, err := tournamentSideLineupTx(ctx, tx, sqA.SquadId, m.LineupA, int(season.BattleTeamSize))
		if err != nil {
			return err
		}
		lineupB, err := tournamentSideLineupTx(ctx, tx, sqB.SquadId, m.LineupB, int(season.BattleTeamSize))
		if err != nil {
			return err
		}
		fighters, err := loadTournamentFighters(ctx, tx, append(slices.Clone(lineupA), lineupB...), stamp, s.Config.HardLatencyMs)
		if err != nil {
			return err
		}
		switch action := tournamentIntermissionDecision(fighters.canFight(lineupA), fighters.canFight(lineupB), fighters.canFight(lineupA, lineupB), stamp, m.ScheduledStartMs); action {
		case intermissionLaunch:
			m.LineupA, m.LineupB = tournament.EncodeLineup(lineupA), tournament.EncodeLineup(lineupB)
			m.ReadyA, m.ReadyB = true, true
			m.State = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY)
			m.IntermissionDeadlineMs = 0
			m.UpdatedMs = nextTournamentStamp(stamp, m.UpdatedMs)
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET lineup_a=?,lineup_b=?,ready_a=1,ready_b=1,state=?,intermission_deadline_ms=0,updated_ms=? WHERE match_id=?",
				nonNilBytes(m.LineupA), nonNilBytes(m.LineupB), m.State, m.UpdatedMs, m.MatchId); err != nil {
				return err
			}
			gameIDs, err := loadMatchGameBattleIDsTx(ctx, tx, m.MatchId)
			if err != nil {
				return err
			}
			if err = tx.Commit(); err != nil {
				return err
			}
			spec = s.newTournamentLaunchSpec(m, sqA, sqB, gameIDs)
			return nil
		case intermissionNoShowA, intermissionNoShowB:
			winner, outcome := sqA.SquadId, battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN
			if action == intermissionNoShowA {
				winner, outcome = sqB.SquadId, battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN
			}
			if err = s.finishKnockoutGameTx(ctx, tx, season, m, sqA, sqB, winner, outcome, true, stamp); err != nil {
				return err
			}
		default:
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET intermission_deadline_ms=?,updated_ms=? WHERE match_id=?",
				stamp+tournamentLaunchRetryMs, nextTournamentStamp(stamp, m.UpdatedMs), m.MatchId); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	return spec, err
}

// tournamentSideLineupTx 局间到点开局用的阵容:沿用这一方上次按开始时的阵容;其中有人已不在队里就按首发槽位重排。
// 队里人数凑不够出战回 nil(这一方此刻不能开战)。
func tournamentSideLineupTx(ctx context.Context, tx *sql.Tx, squadID uint64, stored []byte, required int) ([]uint64, error) {
	members, err := loadSquadMembersTx(ctx, tx, squadID)
	if err != nil {
		return nil, err
	}
	lineup, err := resolveAndValidateLineup(members, tournament.DecodeLineup(stored), required)
	if errors.Is(err, ErrTournamentLineupInvalid) {
		lineup, err = resolveAndValidateLineup(members, nil, required)
	}
	if errors.Is(err, ErrTournamentLineupInvalid) || errors.Is(err, ErrTournamentMemberNotEnough) {
		return nil, nil
	}
	return lineup, err
}

// isPublicKnockoutReplayAllowed 校验某场 battle_id 是否属于允许全服公开回放的锦标赛淘汰赛对局(绝不放行海选/私密切磋)。
func (s *Store) isPublicKnockoutReplayAllowed(ctx context.Context, battleID uint64) (bool, error) {
	if s == nil || s.DB == nil || battleID == 0 || !s.TournamentCatalog().Rule().GetPublicKnockoutReplay() {
		return false, nil
	}
	// 小局表记着每一局(绑定开打时写);对局行上只有最近一局的 battle_id。
	for _, table := range []string{"match_tournament_match_game", "match_tournament_match"} {
		var phase uint32
		err := s.DB.QueryRowContext(ctx, "SELECT phase FROM "+table+" WHERE battle_id=? LIMIT 1", battleID).Scan(&phase)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		return phase == uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT), err
	}
	return false, nil
}

// ---- 《群仙问道赛》V3 扩展存储：队徽更新 / 零积分热身约战 / 神机竞猜榜 / 真实外观回填 ----

// UpdateTournamentSquadEmblem 队长更换官方预设道家队徽(1..8,封榜前随时可换)。
func (s *Store) UpdateTournamentSquadEmblem(ctx context.Context, captainID uint64, emblemID uint32) (*pb.TournamentSquadView, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return nil, err
	}
	if !tournament.IsValidEmblemID(emblemID) {
		return nil, ErrTournamentEmblemInvalid
	}
	var view *pb.TournamentSquadView
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, captainID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		if cur.Stage == uint32(pb.TournamentStage_TOURNAMENT_STAGE_SETTLED) {
			return ErrTournamentStageClosed
		}
		var squadID uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, captainID).Scan(&squadID); errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		} else if err != nil {
			return err
		}
		squad, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", squadID))
		if err != nil {
			return err
		}
		if squad.CaptainPlayerId != captainID {
			return ErrTournamentNotCaptain
		}
		if squad.State == uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DISBANDED) {
			return ErrTournamentSquadNotFound
		}
		squad.EmblemId = emblemID
		squad.UpdatedMs = stamp
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET emblem_id=?,updated_ms=? WHERE squad_id=?", emblemID, stamp, squadID); err != nil {
			return err
		}
		members, err := loadSquadMembersTx(ctx, tx, squadID)
		if err != nil {
			return err
		}
		view = tournamentSquadViewInStage(cur.Stage, squad, members)
		if err = fillTournamentCheerCounts(ctx, tx, tournamentTallySums, squad.SeasonId, view); err != nil {
			return err
		}
		return tx.Commit()
	})
	return view, err
}

// PrepareTournamentWarmup 赛前零积分热身约战(随机池或定向约战 + 自选五行灵脉,绝不污染海选积分与晋级)。
// 只登记或刷新本队的热身等待单:squad_b_id 记定向约战点名的对手(0 是随机池),current_leyline_element 记本队选的灵脉。
// 配对由 PairTournamentEntries 锁住两张等待单后复核着做(上层随后当场为本队配一次)。本队已有就绪或在打的热身原样返回。
func (s *Store) PrepareTournamentWarmup(ctx context.Context, captainID, targetSquadID uint64, leyline battlepb.TournamentLeylineElement, lineupIDs []uint64, newMatchID uint64) (*pb.TournamentMatchView, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return nil, err
	}
	rule := s.TournamentCatalog().Rule()
	if !rule.GetWarmupSparEnabled() {
		return nil, ErrTournamentWarmupUnavailable
	}
	if leyline < 0 || leyline > battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_EARTH {
		leyline = battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_UNSPECIFIED
	}
	var matchView *pb.TournamentMatchView
	err := s.Fenced(ctx, func() error {
		matchView = nil
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, captainID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		if (cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION) &&
			cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER)) || stamp >= cur.KnockoutStartMs {
			return ErrTournamentStageClosed
		}
		var mySquadID uint64
		if err = tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", cur.SeasonId, captainID).Scan(&mySquadID); errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		} else if err != nil {
			return err
		}
		// 热身挂单先锁配对闸再锁本队(锁序:赛季 → 配对闸 → 战队),与切淘汰赛互斥(见 tournamentStageTx)。
		if err = lockTournamentGateTx(ctx, tx, cur.SeasonId, tournamentGatePairing, mySquadID); err != nil {
			return err
		}
		mySquad, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", mySquadID))
		if err != nil {
			return err
		}
		if mySquad.CaptainPlayerId != captainID {
			return ErrTournamentNotCaptain
		}
		if mySquad.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT) &&
			mySquad.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED) {
			return ErrTournamentWarmupUnavailable
		}
		stage, err := tournamentStageTx(ctx, tx, cur.SeasonId)
		if err != nil {
			return err
		}
		if !tournamentEntryStageOpen(stage, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP) {
			return ErrTournamentStageClosed // 锁本队时切到淘汰赛的事务刚提交(见 tournamentStageTx)
		}
		if mySquad.MemberCount < cur.BattleTeamSize {
			return ErrTournamentMemberNotEnough
		}
		if targetSquadID == mySquadID {
			return ErrTournamentWarmupUnavailable
		}
		if targetSquadID != 0 {
			targetSq, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=?", targetSquadID))
			if errors.Is(err, sql.ErrNoRows) {
				return ErrTournamentWarmupUnavailable
			}
			if err != nil {
				return err
			}
			if targetSq.SeasonId != cur.SeasonId ||
				(targetSq.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT) && targetSq.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED)) ||
				targetSq.MemberCount < cur.BattleTeamSize {
				return ErrTournamentWarmupUnavailable
			}
		}
		members, err := loadSquadMembersTx(ctx, tx, mySquadID)
		if err != nil {
			return err
		}
		lineup, err := resolveAndValidateLineup(members, lineupIDs, int(cur.BattleTeamSize))
		if err != nil {
			return err
		}
		encodedLineup := tournament.EncodeLineup(lineup)
		warmup := uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP)

		active, err := lockSquadTournamentMatchTx(ctx, tx, cur.SeasonId, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP, mySquadID, "2,3")
		if err != nil {
			return err
		}
		if active != nil {
			squads, err := tournamentViewSquadsTx(ctx, tx, active, mySquad)
			if err != nil {
				return err
			}
			matchView = s.toTournamentMatchView(active, squads, nil)
			return tx.Commit()
		}
		fighters, err := loadTournamentFighters(ctx, tx, lineup, stamp, s.Config.HardLatencyMs)
		if err != nil {
			return err
		}
		if !fighters.canFight(lineup) {
			return ErrTournamentFighterNotReady
		}

		entry, err := queryTournamentMatchTx(ctx, tx,
			"SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND squad_a_id=? AND state=1 LIMIT 1 FOR UPDATE",
			cur.SeasonId, warmup, mySquadID)
		if err != nil {
			return err
		}
		if entry != nil {
			// 已在热身等待池:原地刷新约战对象、灵脉与阵容。updated_ms 变大,正按旧单配对的事务复核时会放弃。
			entry.SquadBId, entry.LineupA, entry.CurrentLeylineElement = targetSquadID, encodedLineup, uint32(leyline)
			entry.UpdatedMs = nextTournamentStamp(stamp, entry.UpdatedMs)
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET squad_b_id=?,lineup_a=?,current_leyline_element=?,updated_ms=? WHERE match_id=?",
				entry.SquadBId, nonNilBytes(entry.LineupA), entry.CurrentLeylineElement, entry.UpdatedMs, entry.MatchId); err != nil {
				return err
			}
		} else {
			if newMatchID == 0 {
				return errors.New("tournament: missing pre-allocated warmup match_id")
			}
			entry = &pb.MatchTournamentMatchRecord{
				MatchId:               newMatchID,
				SeasonId:              cur.SeasonId,
				Phase:                 warmup,
				RoundIndex:            1,
				SlotIndex:             0,
				SquadAId:              mySquadID,
				SquadBId:              targetSquadID,
				LineupA:               encodedLineup,
				LineupB:               []byte{},
				ReadyA:                true,
				ReadyB:                false,
				State:                 uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT),
				ScheduledStartMs:      stamp,
				DeadlineMs:            cur.KnockoutStartMs,
				UpdatedMs:             stamp,
				BestOf:                1,
				CurrentGameIndex:      1,
				CurrentLeylineElement: uint32(leyline),
			}
			if _, err = tx.ExecContext(ctx,
				"INSERT INTO match_tournament_match("+tournamentMatchCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
				entry.MatchId, entry.SeasonId, entry.Phase, entry.RoundIndex, entry.SlotIndex,
				entry.SquadAId, entry.SquadBId, nonNilBytes(entry.LineupA), nonNilBytes(entry.LineupB),
				entry.ReadyA, entry.ReadyB, entry.State, 0, 0, 0, false,
				entry.ScheduledStartMs, entry.DeadlineMs, 0, stamp,
				uint32(1), uint32(1), uint32(0), uint32(0), uint32(leyline), "", uint64(0),
				false, uint64(0), "", uint64(0), uint32(0), uint64(0), uint64(0), uint32(0),
				uint32(0), uint32(0),
			); err != nil {
				return err
			}
		}
		squads, err := tournamentViewSquadsTx(ctx, tx, entry, mySquad)
		if err != nil {
			return err
		}
		matchView = s.toTournamentMatchView(entry, squads, nil)
		return tx.Commit()
	})
	return matchView, err
}

// PredictTournamentMatch 全服玩家零成本免费预测单场尚未开战的淘汰赛胜者(开战前可改选,开战即锁)。
func (s *Store) PredictTournamentMatch(ctx context.Context, playerID uint64, playerName string, matchID, predictedSquadID uint64) (countA, countB uint32, err error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return 0, 0, err
	}
	if !s.TournamentCatalog().Rule().GetPredictionEnabled() {
		return 0, 0, ErrTournamentStageClosed
	}
	if playerID == 0 || matchID == 0 || predictedSquadID == 0 {
		return 0, 0, ErrTournamentPredictionTargetInvalid
	}
	if playerName == "" {
		playerName = fmt.Sprintf("#%d", playerID)
	}
	err = s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, playerID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) {
			return ErrTournamentStageClosed
		}
		// 先锁本人那条观赛闸、再重读赛季:结算开工以后不再落预测,开工以前落的都在发奖的全集里。
		if stage, settling, err := lockTournamentSpectatorGateTx(ctx, tx, cur.SeasonId, playerID); err != nil {
			return err
		} else if stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) || settling {
			return ErrTournamentStageClosed
		}
		// 对局行只读不锁:决赛前几分钟可能几百万人在预测,锁对局行会让他们排成一队,还挡住双方备战与战果落定。
		// 读到未开战与对局转 READY 之间至多差这个事务的工夫,那时一局还没打,猜不到结果;打完的对局由驱动分批结算预测,
		// 晚到的这一条下一拍照样结算到(settleTournamentPredictions)。
		m, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=?", matchID)
		if err != nil {
			return err
		}
		if m == nil || m.SeasonId != cur.SeasonId || m.Phase != uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT) {
			return ErrTournamentPredictionClosed
		}
		// 开战即锁,而且锁整个系列赛:BO3 下一局就绪时对局也是 READY,那时前面几局的结果已经知道了。
		if (m.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT) &&
			m.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY)) ||
			m.WinsA > 0 || m.WinsB > 0 || m.SquadAId == 0 || m.SquadBId == 0 {
			return ErrTournamentPredictionClosed
		}
		if predictedSquadID != m.SquadAId && predictedSquadID != m.SquadBId {
			return ErrTournamentPredictionTargetInvalid
		}
		// 锁序:观赛闸 → 本人这场的预测行 → 本人的竞猜者行 → 两边人数的分片(先 A 后 B;热点,放在最后,锁占得最短)。
		var previous uint64
		var resultState uint32
		err = tx.QueryRowContext(ctx, "SELECT predicted_squad_id,result_state FROM match_tournament_prediction WHERE season_id=? AND player_id=? AND match_id=? FOR UPDATE",
			cur.SeasonId, playerID, matchID).Scan(&previous, &resultState)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if resultState != 0 {
			// 对局行没锁:读到未开战以后它可能刚被到期裁决,驱动已把这条结算了。已结算的不再改投,否则改了选的队、命中与否还是旧的。
			return ErrTournamentPredictionClosed
		}
		if _, err = tx.ExecContext(ctx,
			"INSERT INTO match_tournament_prediction("+tournamentPredictionCols+") VALUES(?,?,?,?,?,?,?,0,0,?,?) "+
				"ON DUPLICATE KEY UPDATE predicted_squad_id=VALUES(predicted_squad_id),player_name=VALUES(player_name),updated_ms=VALUES(updated_ms)",
			cur.SeasonId, playerID, matchID, predictedSquadID, m.RoundIndex, m.IsThirdPlace, playerName, stamp, stamp,
		); err != nil {
			return err
		}
		newPrediction := uint32(0)
		if previous == 0 {
			newPrediction = 1
		}
		if _, err = tx.ExecContext(ctx,
			"INSERT INTO match_tournament_predictor(season_id,player_id,player_name,total_predictions,hit_count,total_points,last_hit_ms,board_key,updated_ms) VALUES(?,?,?,?,0,0,0,?,?) "+
				"ON DUPLICATE KEY UPDATE player_name=VALUES(player_name),total_predictions=total_predictions+VALUES(total_predictions),updated_ms=VALUES(updated_ms)",
			cur.SeasonId, playerID, playerName, newPrediction, tournament.PredictionBoardKey(0, 0, 0, cur.RegistrationStartMs), stamp,
		); err != nil {
			return err
		}
		var deltaA, deltaB int64
		if previous != predictedSquadID {
			if predictedSquadID == m.SquadAId {
				deltaA++
			} else {
				deltaB++
			}
			if previous == m.SquadAId {
				deltaA--
			} else if previous == m.SquadBId {
				deltaB--
			}
		}
		for _, side := range []struct {
			kind  uint32
			delta int64
		}{{tournamentTallyPredictA, deltaA}, {tournamentTallyPredictB, deltaB}} {
			if side.delta == 0 {
				continue
			}
			if err = addTournamentTallyTx(ctx, tx, cur.SeasonId, side.kind, matchID, playerID, side.delta, stamp); err != nil {
				return err
			}
		}
		countsA, countsB, err := tournamentPredictCounts(ctx, tx, tournamentTallySums, cur.SeasonId, []uint64{matchID})
		if err != nil {
			return err
		}
		countA, countB = countsA[matchID], countsB[matchID]
		return tx.Commit()
	})
	return countA, countB, err
}

// LoadTournamentPredictionBoard 查询《神机问道榜》Top 50 与本人完整免费预测明细。
func (s *Store) LoadTournamentPredictionBoard(ctx context.Context, seasonID uint32, playerID uint64) (*pb.GetTournamentPredictionBoardResponse, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stamp, err := now(ctx, tx)
	if err != nil {
		return nil, err
	}
	var season *pb.MatchTournamentSeasonRecord
	if seasonID == 0 {
		season, err = s.ensureTournamentSeasonTx(ctx, tx, stamp)
	} else {
		season, err = scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=?", seasonID))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTournamentSquadNotFound
	}
	if err != nil {
		return nil, err
	}
	minHits := s.TournamentCatalog().Rule().GetPredictionRewardMinHits()
	if minHits == 0 {
		minHits = 2
	}
	resp := &pb.GetTournamentPredictionBoardResponse{
		SeasonId:         season.SeasonId,
		MinHitsForReward: minHits,
		ServerTimeMs:     stamp,
	}

	// 榜单顺着 (season_id,board_key,player_id) 索引读前 50 行;我的名次只在这 50 人里数,之外记 0(客户端显示未上榜),
	// 不为一个名次去数前面的上百万人。
	rows, err := tx.QueryContext(ctx, "SELECT player_id,player_name,total_predictions,hit_count,total_points FROM match_tournament_predictor WHERE season_id=? ORDER BY board_key ASC, player_id ASC LIMIT ?",
		season.SeasonId, tournamentBoardSize)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		e := &pb.TournamentPredictionRankEntry{Rank: uint32(len(resp.TopPredictors) + 1)}
		if err = rows.Scan(&e.PlayerId, &e.PlayerName, &e.TotalPredictions, &e.HitCount, &e.TotalPoints); err != nil {
			rows.Close()
			return nil, err
		}
		if e.PlayerId == playerID {
			resp.MyRank = e.Rank
		}
		resp.TopPredictors = append(resp.TopPredictors, e)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	var myRecs []*pb.MatchTournamentPredictionRecord
	if playerID != 0 {
		err = tx.QueryRowContext(ctx, "SELECT hit_count,total_points FROM match_tournament_predictor WHERE season_id=? AND player_id=?", season.SeasonId, playerID).
			Scan(&resp.MyHitCount, &resp.MyTotalPoints)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		myRows, err := tx.QueryContext(ctx, "SELECT "+tournamentPredictionCols+" FROM match_tournament_prediction WHERE season_id=? AND player_id=?", season.SeasonId, playerID)
		if err != nil {
			return nil, err
		}
		for myRows.Next() {
			r := &pb.MatchTournamentPredictionRecord{}
			if err = myRows.Scan(&r.SeasonId, &r.PlayerId, &r.MatchId, &r.PredictedSquadId, &r.RoundIndex, &r.IsThirdPlace, &r.PlayerName, &r.ResultState, &r.EarnedPoints, &r.CreatedMs, &r.UpdatedMs); err != nil {
				myRows.Close()
				return nil, err
			}
			myRecs = append(myRecs, r)
		}
		myRows.Close()
		if err = myRows.Err(); err != nil {
			return nil, err
		}
	}

	if len(myRecs) > 0 {
		matchByID := map[uint64]*pb.MatchTournamentMatchRecord{}
		knockout, err := queryTournamentMatches(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=?",
			season.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT))
		if err != nil {
			return nil, err
		}
		for _, m := range knockout {
			matchByID[m.MatchId] = m
		}
		// 只读对阵树里的队名(至多 16 支),不读整季的队。
		bracketIDs, err := tournamentBracketSquadIDs(ctx, tx, season.SeasonId)
		if err != nil {
			return nil, err
		}
		bracketSquads, err := queryTournamentSquadsByID(ctx, tx, bracketIDs, "")
		if err != nil {
			return nil, err
		}
		squadNames := make(map[uint64]string, len(bracketSquads))
		for id, sq := range bracketSquads {
			squadNames[id] = sq.Name
		}
		sort.Slice(myRecs, func(i, j int) bool {
			if myRecs[i].RoundIndex != myRecs[j].RoundIndex {
				return myRecs[i].RoundIndex < myRecs[j].RoundIndex
			}
			return myRecs[i].MatchId < myRecs[j].MatchId
		})
		for _, r := range myRecs {
			entry := &pb.TournamentPredictionEntryView{
				MatchId:          r.MatchId,
				RoundIndex:       r.RoundIndex,
				IsThirdPlace:     r.IsThirdPlace,
				PredictedSquadId: r.PredictedSquadId,
				ResultState:      r.ResultState,
				EarnedPoints:     r.EarnedPoints,
				UpdatedMs:        r.UpdatedMs,
			}
			if m := matchByID[r.MatchId]; m != nil {
				entry.SlotIndex = m.SlotIndex
				entry.SquadAId = m.SquadAId
				entry.SquadAName = squadNames[m.SquadAId]
				entry.SquadBId = m.SquadBId
				entry.SquadBName = squadNames[m.SquadBId]
				entry.WinnerSquadId = m.WinnerSquadId
			}
			resp.MyPredictions = append(resp.MyPredictions, entry)
		}
	}

	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return resp, nil
}

// SyncTournamentMemberProfiles V3 建房时最佳努力回填场景权威角色名与真实外观(供冠军殿堂与天墉城玉座永久展示获批立绘)。
func (s *Store) SyncTournamentMemberProfiles(ctx context.Context, seasonID uint32, players []*battlepb.BattlePlayerSnapshot) error {
	if s == nil || s.DB == nil || seasonID == 0 || len(players) == 0 {
		return nil
	}
	return s.Fenced(ctx, func() error {
		for _, p := range players {
			if p == nil || p.GetPlayerId() == 0 {
				continue
			}
			if _, err := s.DB.ExecContext(ctx,
				"UPDATE match_tournament_member SET "+
					"player_name=CASE WHEN ?<>'' THEN ? ELSE player_name END,"+
					"class_id=CASE WHEN ?>0 THEN ? ELSE class_id END,"+
					"gender=CASE WHEN ?>0 THEN ? ELSE gender END,"+
					"appearance_id=CASE WHEN ?<>'' THEN ? ELSE appearance_id END "+
					"WHERE season_id=? AND player_id=?",
				p.GetPlayerName(), p.GetPlayerName(),
				p.GetClassId(), p.GetClassId(),
				p.GetGender(), p.GetGender(),
				p.GetAppearanceId(), p.GetAppearanceId(),
				seasonID, p.GetPlayerId(),
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// BanTournamentLeyline V4 模块 H：BO3 淘汰赛首局开战前，参战两队队长各禁 1 条五行灵脉并立即按禁选结果重算 3 局灵脉序列。
func (s *Store) BanTournamentLeyline(ctx context.Context, captainID, matchID uint64, leyline battlepb.TournamentLeylineElement) (*pb.TournamentMatchView, error) {
	if err := s.ensureTournamentOpen(); err != nil {
		return nil, err
	}
	if !s.TournamentCatalog().Rule().GetLeylineBanEnabled() {
		return nil, ErrTournamentStageClosed
	}
	if captainID == 0 || matchID == 0 || !tournament.IsValidLeylineElement(leyline) {
		return nil, ErrTournamentMatchNotReady
	}
	var matchView *pb.TournamentMatchView
	err := s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.lockActor(ctx, tx, captainID); err != nil {
			return err
		}
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		cur, err := s.ensureTournamentSeasonTx(ctx, tx, stamp)
		if err != nil {
			return err
		}
		if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) {
			return ErrTournamentStageClosed
		}
		m, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=? FOR UPDATE", matchID)
		if err != nil {
			return err
		}
		if m == nil || m.SeasonId != cur.SeasonId || m.Phase != uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT) {
			return ErrTournamentMatchNotReady
		}
		// 仅允许 BO3 首局双方就绪之前禁选:就绪那一刻的灵脉已写进开局规格,之后再改对不上正在开的那一局。
		if m.BestOf < 3 || m.WinsA > 0 || m.WinsB > 0 || m.SquadAId == 0 || m.SquadBId == 0 ||
			m.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT) {
			return ErrTournamentMatchNotReady
		}
		squads, err := tournamentViewSquadsTx(ctx, tx, m)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTournamentSquadNotFound
		}
		if err != nil {
			return err
		}
		sqA, sqB := squads[m.SquadAId], squads[m.SquadBId]
		switch captainID {
		case sqA.CaptainPlayerId:
			m.BannedLeylineA = uint32(leyline)
		case sqB.CaptainPlayerId:
			m.BannedLeylineB = uint32(leyline)
		default:
			return ErrTournamentNotCaptain
		}
		seq := tournament.DrawLeylinesWithBans(m.SeasonId, m.MatchId, m.BestOf,
			battlepb.TournamentLeylineElement(m.BannedLeylineA),
			battlepb.TournamentLeylineElement(m.BannedLeylineB))
		m.LeylineSequence = tournament.EncodeLeylineSequence(seq)
		m.CurrentLeylineElement = uint32(tournament.LeylineForGame(seq, 1))
		m.UpdatedMs = nextTournamentStamp(stamp, m.UpdatedMs)
		if _, err = tx.ExecContext(ctx,
			"UPDATE match_tournament_match SET banned_leyline_a=?,banned_leyline_b=?,leyline_sequence=?,current_leyline_element=?,updated_ms=? WHERE match_id=?",
			m.BannedLeylineA, m.BannedLeylineB, m.LeylineSequence, m.CurrentLeylineElement, m.UpdatedMs, m.MatchId,
		); err != nil {
			return err
		}
		gameIDs, err := loadMatchGameBattleIDsTx(ctx, tx, m.MatchId)
		if err != nil {
			return err
		}
		matchView = s.toTournamentMatchView(m, squads, gameIDs)
		return tx.Commit()
	})
	return matchView, err
}

// LoadTournamentHighlights V4 模块 I：从指定赛季已完赛的公开淘汰赛中确定性策展 Top 10 本季名局录(零新表)。
func (s *Store) LoadTournamentHighlights(ctx context.Context, seasonID uint32) (*pb.GetTournamentHighlightsResponse, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stamp, err := now(ctx, tx)
	if err != nil {
		return nil, err
	}
	var season *pb.MatchTournamentSeasonRecord
	if seasonID == 0 {
		season, err = s.ensureTournamentSeasonTx(ctx, tx, stamp)
	} else {
		season, err = scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=?", seasonID))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTournamentSquadNotFound
	}
	if err != nil {
		return nil, err
	}
	resp := &pb.GetTournamentHighlightsResponse{
		SeasonId:     season.SeasonId,
		ServerTimeMs: stamp,
	}
	if !s.TournamentCatalog().Rule().GetPublicKnockoutReplay() {
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return resp, nil
	}

	finished, err := queryTournamentMatches(ctx, tx,
		"SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state=?",
		season.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT), uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED))
	if err != nil {
		return nil, err
	}
	// 决赛轮按对阵树规模定:按打完的对局里最大轮次算,淘汰赛打到一半时刚打完的半决赛会被标成决赛。
	maxRound := uint32(tournament.TotalKnockoutRounds(int(season.KnockoutTeamCount)))

	type candidate struct {
		rec      *pb.MatchTournamentMatchRecord
		tag      uint32
		priority int
		gameIDs  []uint64
	}
	cands := make([]candidate, 0, len(finished))
	for _, m := range finished {
		gameIDs, err := loadMatchGameBattleIDsTx(ctx, tx, m.MatchId)
		if err != nil {
			return nil, err
		}
		if m.BattleId == 0 && len(gameIDs) == 0 {
			continue
		}
		tag, prio := tournament.ClassifyHighlightTag(m.IsThirdPlace, m.RoundIndex, maxRound, m.BestOf, m.WinsA, m.WinsB)
		cands = append(cands, candidate{rec: m, tag: tag, priority: prio, gameIDs: gameIDs})
	}
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.priority != b.priority {
			return a.priority < b.priority
		}
		if a.rec.MvpScore != b.rec.MvpScore {
			return a.rec.MvpScore > b.rec.MvpScore
		}
		if a.rec.FinishedMs != b.rec.FinishedMs {
			return a.rec.FinishedMs > b.rec.FinishedMs
		}
		return a.rec.MatchId < b.rec.MatchId
	})
	limit := len(cands)
	if limit > 10 {
		limit = 10
	}
	for i := 0; i < limit; i++ {
		c := cands[i]
		// 只读上榜对局的两队:整季的队可能上百万,不能每次请求全读。
		squads, err := tournamentViewSquadsTx(ctx, tx, c.rec)
		if err != nil {
			return nil, err
		}
		resp.Highlights = append(resp.Highlights, &pb.TournamentHighlightEntry{
			Tag:   pb.TournamentHighlightTag(c.tag),
			Match: s.toTournamentMatchView(c.rec, squads, c.gameIDs),
		})
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return resp, nil
}

// LoadTournamentSquadCaptains 只读查询两支锦标赛战队的队长玩家 ID（用于战前 3 Ban 同票队长决胜；没接库的单测回空集）。
func (s *Store) LoadTournamentSquadCaptains(ctx context.Context, squadAID, squadBID uint64) (map[uint64]bool, error) {
	if s == nil || s.DB == nil {
		return nil, nil
	}
	return queryUint64Set(ctx, s.DB, "SELECT captain_player_id FROM match_tournament_squad WHERE squad_id IN (?,?)", squadAID, squadBID)
}
