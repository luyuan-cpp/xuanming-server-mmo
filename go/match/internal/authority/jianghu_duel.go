package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	kafkapb "proto/contracts/kafka"
	pb "proto/match"
	teampb "proto/team"

	"google.golang.org/protobuf/proto"
)

var (
	ErrJianghuSameTargetCooldown      = errors.New("same target jianghu duel cooldown active")
	ErrJianghuDailyInviteLimitReached = errors.New("daily unmatched jianghu duel invite limit reached")
	ErrJianghuInvitePending           = errors.New("target already has a pending jianghu duel invite")
	ErrJianghuInviteNotFound          = errors.New("jianghu duel invite not found or state changed")
)

// JianghuBattleGrudgeSummary 是单局生死状结算写入个人恩怨录后的连胜/终结摘要，供上层决定高光播报。
type JianghuBattleGrudgeSummary struct {
	WinnerPlayerID     uint64
	LoserPlayerID      uint64
	WinnerNewWinStreak uint32
	LoserPrevWinStreak uint32
	IsDraw             bool
}

// JianghuInviteTx 是 MutateJianghuDuelInvite 交给 mutate 的同事务读,mutate 里读库只能用它:事务已经占着一条连接,再向连接池要一条,
// 同时确认的人一多,每笔事务都在等第二条连接,谁也提交不了。
type JianghuInviteTx struct {
	// TargetBusy 对方队长手上有没有别的待应答、待确认的战书。他的护栏行已经锁住,读到没有就真没有。
	TargetBusy func(targetCaptainID, nowMs uint64) (bool, error)
	// TeamMembers 同 JianghuStore.LoadTeamMemberIDs。
	TeamMembers func(captainID uint64) (teamID uint64, leaderID uint64, members []uint64, err error)
}

// JianghuStore 抽象江湖恩怨与天墉生死状的 SQL 权威读写，生产由 *Store 实现，单测可注入内存替身。
type JianghuStore interface {
	// CreateJianghuDuelInvite 与 MutateJianghuDuelInvite 在有一方队长已注销时回 ErrOriginalPlayer,什么都不写。
	CreateJianghuDuelInvite(ctx context.Context, rec *pb.MatchJianghuDuelInvitationRecord, sameTargetCooldownMs uint64, dailyUnmatchedLimit uint32, nowMs uint64) (*pb.MatchJianghuDuelInvitationRecord, error)
	GetJianghuDuelInvite(ctx context.Context, duelInviteID uint64) (*pb.MatchJianghuDuelInvitationRecord, error)
	UpdateJianghuDuelInvite(ctx context.Context, rec *pb.MatchJianghuDuelInvitationRecord, expectedState uint32) (bool, error)
	// MutateJianghuDuelInvite 在单事务 SELECT ... FOR UPDATE 锁内原子读改写战书，杜绝多人并发确认丢更新与状态竞态。
	MutateJianghuDuelInvite(ctx context.Context, duelInviteID uint64, mutate func(rec *pb.MatchJianghuDuelInvitationRecord, tx JianghuInviteTx) (commit bool, err error)) (*pb.MatchJianghuDuelInvitationRecord, error)
	SetJianghuDuelInviteBattleID(ctx context.Context, duelInviteID, battleID uint64) error
	AbortMatchedJianghuDuelInvite(ctx context.Context, duelInviteID uint64) error
	DecrementDailyUnmatchedOnMatch(ctx context.Context, challengerID uint64, nowMs uint64) error
	ListActiveJianghuDuelInvitesForPlayer(ctx context.Context, playerID uint64, nowMs uint64) ([]*pb.MatchJianghuDuelInvitationRecord, error)
	ApplyJianghuDuelBattleResult(ctx context.Context, event *kafkapb.BattleResultEvent, ownerRevs map[uint64]uint64) (JianghuBattleGrudgeSummary, bool, error)
	ListJianghuGrudges(ctx context.Context, playerID, ownerRevision uint64) ([]*pb.JianghuGrudgeEntry, error)
	DismissJianghuGrudge(ctx context.Context, playerID, ownerRevision, peerPlayerID uint64) (bool, error)
	// LoadTeamMemberIDs 读他所在队伍的编号、队长和全体成员(编号升序)。没有队伍回 0 和他自己一个人;读失败回错误。
	LoadTeamMemberIDs(ctx context.Context, captainID uint64) (teamID uint64, leaderID uint64, members []uint64, err error)
}

var _ JianghuStore = (*Store)(nil)

// JianghuGameDayKey 计算 UTC+8 每日 05:00 游戏日键（YYYYMMDD）。
func JianghuGameDayKey(nowMs uint64) uint32 {
	const utcPlus8Sec = 8 * 3600
	const resetHourOffsetSec = 5 * 3600
	sec := int64(nowMs/1000) + utcPlus8Sec - resetHourOffsetSec
	t := time.Unix(sec, 0).UTC()
	return uint32(t.Year()*10000 + int(t.Month())*100 + t.Day())
}

// NormalizeJianghuTeamIDs 规范化一侧成员列表：保证队长位于首位、去重且成员数在 1..5。
func NormalizeJianghuTeamIDs(captainID uint64, provided []uint64) ([]uint64, bool) {
	if captainID == 0 {
		return nil, false
	}
	seen := map[uint64]struct{}{captainID: {}}
	out := []uint64{captainID}
	for _, id := range provided {
		if id == 0 {
			return nil, false
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 || len(out) > 5 {
		return nil, false
	}
	return out, true
}

// EncodeMembersSnapshot 将双队成员与确认态快照确定性编码为 MatchJianghuDuelInvitationRecord.members_payload。
func EncodeMembersSnapshot(challenger, target []*pb.JianghuDuelMemberView) ([]byte, error) {
	carrier := &pb.JianghuDuelInviteView{
		ChallengerMembers: challenger,
		TargetMembers:     target,
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(carrier)
}

// DecodeMembersSnapshot 解码双队成员与确认态快照。
func DecodeMembersSnapshot(raw []byte) ([]*pb.JianghuDuelMemberView, []*pb.JianghuDuelMemberView, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	carrier := &pb.JianghuDuelInviteView{}
	if err := proto.Unmarshal(raw, carrier); err != nil {
		return nil, nil, err
	}
	return carrier.GetChallengerMembers(), carrier.GetTargetMembers(), nil
}

const jianghuInviteColumns = "duel_invite_id,writ_tier,team_size,state,challenger_captain_id,target_captain_id," +
	"challenger_account,challenger_revision,target_account,target_revision,zone_id," +
	"side_a_guild_id,side_a_guild_name,side_b_guild_id,side_b_guild_name,members_payload," +
	"created_ms,expires_ms,confirm_deadline_ms,battle_id"

func scanJianghuInvite(s interface{ Scan(...any) error }) (*pb.MatchJianghuDuelInvitationRecord, error) {
	rec := &pb.MatchJianghuDuelInvitationRecord{}
	err := s.Scan(
		&rec.DuelInviteId, &rec.WritTier, &rec.TeamSize, &rec.State,
		&rec.ChallengerCaptainId, &rec.TargetCaptainId,
		&rec.ChallengerAccount, &rec.ChallengerRevision,
		&rec.TargetAccount, &rec.TargetRevision, &rec.ZoneId,
		&rec.SideAGuildId, &rec.SideAGuildName, &rec.SideBGuildId, &rec.SideBGuildName,
		&rec.MembersPayload, &rec.CreatedMs, &rec.ExpiresMs, &rec.ConfirmDeadlineMs, &rec.BattleId,
	)
	if err != nil {
		return nil, err
	}
	return rec, nil
}

// jianghuTargetBusyTx 这名队长手上有没有别的待应答、待确认的战书。锁住他的护栏行以后读到没有,才是真没有:进入这两个状态的写入都持那把锁。
func jianghuTargetBusyTx(ctx context.Context, tx *sql.Tx, targetCaptainID, exceptInviteID, nowMs uint64) (bool, error) {
	var inviteID uint64
	err := tx.QueryRowContext(ctx,
		"SELECT duel_invite_id FROM match_jianghu_duel_invitation WHERE target_captain_id=? AND duel_invite_id<>? AND state IN (2, 3) AND expires_ms>? LIMIT 1",
		targetCaptainID, exceptInviteID, nowMs).Scan(&inviteID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// checkJianghuTargetOpenTx 发起人现在能不能约这名目标:同目标冷却没过回 ErrJianghuSameTargetCooldown,对方手上已经挂着一张回 ErrJianghuInvitePending。
func checkJianghuTargetOpenTx(ctx context.Context, tx *sql.Tx, rec *pb.MatchJianghuDuelInvitationRecord, nowMs uint64) error {
	var cooldownUntilMs uint64
	err := tx.QueryRowContext(ctx,
		"SELECT cooldown_until_ms FROM match_jianghu_duel_cooldown WHERE challenger_player_id=? AND target_player_id=?",
		rec.ChallengerCaptainId, rec.TargetCaptainId).Scan(&cooldownUntilMs)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if cooldownUntilMs > nowMs {
		return ErrJianghuSameTargetCooldown
	}
	busy, err := jianghuTargetBusyTx(ctx, tx, rec.TargetCaptainId, rec.DuelInviteId, nowMs)
	if busy {
		return ErrJianghuInvitePending
	}
	return err
}

// CreateJianghuDuelInvite 下一张战书。写之前按 player_id 升序锁双方队长的护栏副本行(captureChallengeOriginals,与普通切磋相同):
//   - 有一方已注销或冻结、发起人已换主的,回 ErrOriginalPlayer,什么行都不写。他的收尾也先锁这一行,清完之后不会又写进来;
//   - 每日次数、同目标冷却、「对方同时只挂一张」都是先查后写,也靠这两行排队:护栏行缺了由 Fenced 补上再来,锁的时候一定在。
func (s *Store) CreateJianghuDuelInvite(
	ctx context.Context,
	rec *pb.MatchJianghuDuelInvitationRecord,
	sameTargetCooldownMs uint64,
	dailyUnmatchedLimit uint32,
	nowMs uint64,
) (saved *pb.MatchJianghuDuelInvitationRecord, err error) {
	if s == nil || s.DB == nil || rec == nil || rec.DuelInviteId == 0 {
		return nil, errors.New("invalid jianghu duel invite store state")
	}
	err = s.Fenced(ctx, func() (e error) {
		saved, e = s.createJianghuDuelInviteOnce(ctx, rec, sameTargetCooldownMs, dailyUnmatchedLimit, nowMs)
		return e
	})
	return saved, err
}

func (s *Store) createJianghuDuelInviteOnce(
	ctx context.Context,
	rec *pb.MatchJianghuDuelInvitationRecord,
	sameTargetCooldownMs uint64,
	dailyUnmatchedLimit uint32,
	nowMs uint64,
) (*pb.MatchJianghuDuelInvitationRecord, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// 1. 先不加锁看一眼,约不了的当场拒绝:很多人同时约一个人时,不让他们都去排他的护栏行,他自己的排队、组队也要锁那一行。
	if err = checkJianghuTargetOpenTx(ctx, tx, rec, nowMs); err != nil {
		return nil, err
	}

	// 2. 锁双方队长的护栏行,再查一次同目标冷却和「对方同时只挂一张」,以这次为准。
	if _, _, err = s.captureChallengeOriginals(ctx, tx, rec.ChallengerCaptainId, rec.TargetCaptainId); err != nil {
		return nil, err
	}
	if err = checkJianghuTargetOpenTx(ctx, tx, rec, nowMs); err != nil {
		return nil, err
	}

	// 3. 核验每日未成局总次数上限（target_player_id = 0 行）。要加锁读：成局后扣回次数的那条 UPDATE 不锁护栏行。
	var storedDay, dailyCount uint32
	err = tx.QueryRowContext(ctx,
		"SELECT day_key,daily_unmatched_count FROM match_jianghu_duel_cooldown WHERE challenger_player_id=? AND target_player_id=0 FOR UPDATE",
		rec.ChallengerCaptainId).Scan(&storedDay, &dailyCount)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	dayKey := JianghuGameDayKey(nowMs)
	if storedDay != dayKey {
		dailyCount = 0
	}
	if dailyUnmatchedLimit > 0 && dailyCount >= dailyUnmatchedLimit {
		return nil, ErrJianghuDailyInviteLimitReached
	}

	membersPayload := rec.MembersPayload
	if membersPayload == nil {
		membersPayload = []byte{}
	}
	if _, err = tx.ExecContext(ctx,
		"INSERT INTO match_jianghu_duel_invitation("+jianghuInviteColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		rec.DuelInviteId, rec.WritTier, rec.TeamSize, rec.State,
		rec.ChallengerCaptainId, rec.TargetCaptainId,
		rec.ChallengerAccount, rec.ChallengerRevision,
		rec.TargetAccount, rec.TargetRevision, rec.ZoneId,
		rec.SideAGuildId, rec.SideAGuildName, rec.SideBGuildId, rec.SideBGuildName,
		membersPayload, rec.CreatedMs, rec.ExpiresMs, rec.ConfirmDeadlineMs, rec.BattleId,
	); err != nil {
		return nil, err
	}

	// 写入同目标冷却行 + 当日未成局计数行。
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO match_jianghu_duel_cooldown(challenger_player_id,target_player_id,cooldown_until_ms,day_key,daily_unmatched_count,updated_ms)
		 VALUES(?,?,?,?,?,?)
		 ON DUPLICATE KEY UPDATE cooldown_until_ms=VALUES(cooldown_until_ms), day_key=VALUES(day_key), updated_ms=VALUES(updated_ms)`,
		rec.ChallengerCaptainId, rec.TargetCaptainId, nowMs+sameTargetCooldownMs, dayKey, uint32(0), nowMs); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO match_jianghu_duel_cooldown(challenger_player_id,target_player_id,cooldown_until_ms,day_key,daily_unmatched_count,updated_ms)
		 VALUES(?,0,0,?,?,?)
		 ON DUPLICATE KEY UPDATE day_key=VALUES(day_key), daily_unmatched_count=VALUES(daily_unmatched_count), updated_ms=VALUES(updated_ms)`,
		rec.ChallengerCaptainId, dayKey, dailyCount+1, nowMs); err != nil {
		return nil, err
	}

	// 顺手删他自己的旧行:过期满保留期的战书,和早就过了的同目标冷却(每约过一个人留一行)。
	if err = trimExpiredInvitesTx(ctx, tx, deleteSentDuelInvitesSQL, rec.ChallengerCaptainId, nowMs); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx,
		"DELETE FROM match_jianghu_duel_cooldown WHERE challenger_player_id=? AND target_player_id>0 AND cooldown_until_ms<? LIMIT ?",
		rec.ChallengerCaptainId, nowMs, inviteTrimBatch); err != nil {
		return nil, err
	}

	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return proto.Clone(rec).(*pb.MatchJianghuDuelInvitationRecord), nil
}

func (s *Store) GetJianghuDuelInvite(ctx context.Context, duelInviteID uint64) (*pb.MatchJianghuDuelInvitationRecord, error) {
	if s == nil || s.DB == nil || duelInviteID == 0 {
		return nil, ErrJianghuInviteNotFound
	}
	rec, err := scanJianghuInvite(s.DB.QueryRowContext(ctx,
		"SELECT "+jianghuInviteColumns+" FROM match_jianghu_duel_invitation WHERE duel_invite_id=?", duelInviteID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrJianghuInviteNotFound
	}
	return rec, err
}

func (s *Store) UpdateJianghuDuelInvite(ctx context.Context, rec *pb.MatchJianghuDuelInvitationRecord, expectedState uint32) (bool, error) {
	if s == nil || s.DB == nil || rec == nil {
		return false, ErrJianghuInviteNotFound
	}
	membersPayload := rec.MembersPayload
	if membersPayload == nil {
		membersPayload = []byte{}
	}
	res, err := s.DB.ExecContext(ctx,
		`UPDATE match_jianghu_duel_invitation
		 SET state=?, members_payload=?, expires_ms=?, confirm_deadline_ms=?, battle_id=?
		 WHERE duel_invite_id=? AND state=?`,
		rec.State, membersPayload, rec.ExpiresMs, rec.ConfirmDeadlineMs, rec.BattleId,
		rec.DuelInviteId, expectedState)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MutateJianghuDuelInvite 锁序:双方队长的护栏行(player_id 升序) → 战书。双方队长写下就不变,所以先普通读出来,好按这个次序锁。
func (s *Store) MutateJianghuDuelInvite(
	ctx context.Context,
	duelInviteID uint64,
	mutate func(rec *pb.MatchJianghuDuelInvitationRecord, tx JianghuInviteTx) (commit bool, err error),
) (*pb.MatchJianghuDuelInvitationRecord, error) {
	if mutate == nil {
		return nil, ErrJianghuInviteNotFound
	}
	observed, err := s.GetJianghuDuelInvite(ctx, duelInviteID)
	if err != nil {
		return nil, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	removed, err := lockRoleFences(ctx, tx, []uint64{observed.ChallengerCaptainId, observed.TargetCaptainId})
	if err != nil {
		return nil, err
	}
	if len(removed) > 0 {
		return nil, ErrOriginalPlayer
	}
	rec, err := scanJianghuInvite(tx.QueryRowContext(ctx,
		"SELECT "+jianghuInviteColumns+" FROM match_jianghu_duel_invitation WHERE duel_invite_id=? FOR UPDATE",
		duelInviteID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrJianghuInviteNotFound
	}
	if err != nil {
		return nil, err
	}

	reads := JianghuInviteTx{
		TargetBusy: func(targetCaptainID, nowMs uint64) (bool, error) {
			return jianghuTargetBusyTx(ctx, tx, targetCaptainID, duelInviteID, nowMs)
		},
		TeamMembers: func(captainID uint64) (uint64, uint64, []uint64, error) {
			return loadTeamMemberIDs(ctx, tx, captainID)
		},
	}

	commit, mErr := mutate(rec, reads)
	if mErr != nil {
		return proto.Clone(rec).(*pb.MatchJianghuDuelInvitationRecord), mErr
	}
	if !commit {
		return proto.Clone(rec).(*pb.MatchJianghuDuelInvitationRecord), nil
	}

	membersPayload := rec.MembersPayload
	if membersPayload == nil {
		membersPayload = []byte{}
	}
	if _, err = tx.ExecContext(ctx,
		`UPDATE match_jianghu_duel_invitation
		 SET state=?, members_payload=?, expires_ms=?, confirm_deadline_ms=?, battle_id=?
		 WHERE duel_invite_id=?`,
		rec.State, membersPayload, rec.ExpiresMs, rec.ConfirmDeadlineMs, rec.BattleId, rec.DuelInviteId); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return proto.Clone(rec).(*pb.MatchJianghuDuelInvitationRecord), nil
}

func (s *Store) SetJianghuDuelInviteBattleID(ctx context.Context, duelInviteID, battleID uint64) error {
	if s == nil || s.DB == nil || duelInviteID == 0 || battleID == 0 {
		return nil
	}
	_, err := s.DB.ExecContext(ctx,
		"UPDATE match_jianghu_duel_invitation SET battle_id=? WHERE duel_invite_id=? AND state=?",
		battleID, duelInviteID, uint32(pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_MATCHED))
	return err
}

func (s *Store) AbortMatchedJianghuDuelInvite(ctx context.Context, duelInviteID uint64) error {
	if s == nil || s.DB == nil || duelInviteID == 0 {
		return nil
	}
	_, err := s.DB.ExecContext(ctx,
		"UPDATE match_jianghu_duel_invitation SET state=? WHERE duel_invite_id=? AND state=? AND battle_id=0",
		uint32(pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED),
		duelInviteID, uint32(pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_MATCHED))
	return err
}

func (s *Store) DecrementDailyUnmatchedOnMatch(ctx context.Context, challengerID uint64, nowMs uint64) error {
	if s == nil || s.DB == nil || challengerID == 0 {
		return nil
	}
	dayKey := JianghuGameDayKey(nowMs)
	_, err := s.DB.ExecContext(ctx,
		`UPDATE match_jianghu_duel_cooldown
		 SET daily_unmatched_count = CASE WHEN daily_unmatched_count > 0 THEN daily_unmatched_count - 1 ELSE 0 END,
		     updated_ms = ?
		 WHERE challenger_player_id=? AND target_player_id=0 AND day_key=?`,
		nowMs, challengerID, dayKey)
	return err
}

// ListActiveJianghuDuelInvitesForPlayer 列出这名玩家还有效的生死状战书,发出的、收到的都算,新的在前。两位队长各有一条
// (队长, state, expires_ms) 索引,所以两边各查一次:写成一条 OR 就两条索引都用不上,要把历来的战书扫一遍。
func (s *Store) ListActiveJianghuDuelInvitesForPlayer(ctx context.Context, playerID uint64, nowMs uint64) ([]*pb.MatchJianghuDuelInvitationRecord, error) {
	if s == nil || s.DB == nil || playerID == 0 {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx,
		`(SELECT `+jianghuInviteColumns+` FROM match_jianghu_duel_invitation
		  WHERE challenger_captain_id=? AND state IN (1, 2, 3) AND expires_ms>?)
		 UNION ALL
		 (SELECT `+jianghuInviteColumns+` FROM match_jianghu_duel_invitation
		  WHERE target_captain_id=? AND state IN (1, 2, 3) AND expires_ms>?)
		 ORDER BY created_ms DESC LIMIT 20`,
		playerID, nowMs, playerID, nowMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.MatchJianghuDuelInvitationRecord
	for rows.Next() {
		rec, scanErr := scanJianghuInvite(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) LoadTeamMemberIDs(ctx context.Context, captainID uint64) (uint64, uint64, []uint64, error) {
	if s == nil || s.DB == nil || captainID == 0 {
		return 0, 0, nil, nil
	}
	return loadTeamMemberIDs(ctx, s.DB, captainID)
}

// loadTeamMemberIDs 一条语句读出编号、队长和成员,三样出自同一时刻。读失败、队伍原件读不出来都报错:
// 当成「没有队伍」或「没有队长」放过去,不是队长的人就能下战书。
func loadTeamMemberIDs(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, captainID uint64) (uint64, uint64, []uint64, error) {
	var teamID uint64
	var payload []byte
	err := q.QueryRowContext(ctx, "SELECT m.team_id,t.payload FROM team_membership m JOIN team_authority t ON t.team_id=m.team_id AND t.state=1 WHERE m.player_id=?", captainID).Scan(&teamID, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, captainID, []uint64{captainID}, nil
	}
	data := &teampb.TeamAuthorityData{}
	if err == nil {
		err = proto.Unmarshal(payload, data)
	}
	if err != nil {
		return 0, 0, nil, fmt.Errorf("load team of player %d: %w", captainID, err)
	}
	members := teamMemberIDs(data)
	slices.Sort(members)
	return teamID, data.GetRecord().GetLeaderId(), members, nil
}

func teamMemberIDs(data *teampb.TeamAuthorityData) []uint64 {
	members := make([]uint64, 0, len(data.GetRecord().GetMembers()))
	for _, member := range data.GetRecord().GetMembers() {
		members = append(members, member.GetPlayerId())
	}
	return members
}

// TeamsOfPlayers 一次读一批玩家此刻各自的队伍,没有队伍的人不在结果里。任何一支队伍的原件读不出来都整体报错。
func (s *Store) TeamsOfPlayers(ctx context.Context, players []uint64) (map[uint64]*pb.PlayerTeam, error) {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT m.player_id,t.payload FROM team_membership m JOIN team_authority t ON t.team_id=m.team_id AND t.state=1 WHERE m.player_id IN("+sqlPlaceholders(len(players))+")",
		uint64Args(nil, players)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	teams := make(map[uint64]*pb.PlayerTeam, len(players))
	for rows.Next() {
		var player uint64
		var payload []byte
		if err = rows.Scan(&player, &payload); err != nil {
			return nil, err
		}
		data := &teampb.TeamAuthorityData{}
		if err = proto.Unmarshal(payload, data); err != nil {
			return nil, fmt.Errorf("load team of player %d: %w", player, err)
		}
		teams[player] = &pb.PlayerTeam{LeaderId: data.GetRecord().GetLeaderId(), MemberIds: teamMemberIDs(data)}
	}
	return teams, rows.Err()
}
