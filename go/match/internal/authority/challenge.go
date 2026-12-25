package authority

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"google.golang.org/protobuf/proto"
	pb "proto/match"
)

const challengeColumns = "challenge_id,challenger_player_id,target_player_id,config_id,challenger_account,challenger_revision,target_account,target_revision,created_ms,expires_ms,state,battle_id,custom_rules_payload"

const (
	challengePending         uint32 = 1
	challengeAccepted        uint32 = 2
	challengeDeclined        uint32 = 3
	challengeAcceptedPending uint32 = 4
	challengeSafelyClosed    uint32 = 5
)

var ErrChallengePending = errors.New("target already has an unexpired challenge invite")
var ErrChallengeExpired = errors.New("challenge invite not found or expired")
var ErrChallengeNotTarget = errors.New("challenge invite does not belong to the original challenged player")

func scanChallenge(row scanner) (*pb.MatchChallengeInvitationRecord, error) {
	invitation := &pb.MatchChallengeInvitationRecord{}
	err := row.Scan(&invitation.ChallengeId, &invitation.ChallengerPlayerId, &invitation.TargetPlayerId, &invitation.ConfigId, &invitation.ChallengerAccount, &invitation.ChallengerRevision, &invitation.TargetAccount, &invitation.TargetRevision, &invitation.CreatedMs, &invitation.ExpiresMs, &invitation.State, &invitation.BattleId, &invitation.CustomRulesPayload)
	return invitation, err
}

// scanChallengeByID 是按战书号读:行不在就按过期回。旧战书过了保留期会删,发起人或应战人注销也会删(见下)。
func scanChallengeByID(row scanner) (*pb.MatchChallengeInvitationRecord, error) {
	invitation, err := scanChallenge(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrChallengeExpired
	}
	return invitation, err
}

// 战书(切磋、天墉生死状)的清理(2026-12-25)。每下一张多一行,行里有双方的账号,过了应答时限就没有人再查它:
//   - 发起人下新战书的同一事务里,顺手删自己过期满三十天的,一次至多二十张(同 trimRankedBattlesTx 的做法);
//   - 注销的人,他下过的、收到的都随收尾整删(rolePurgeDeletes)。
//
// 不另起后台循环:按时间翻页要加一条时间打头的索引,全服的新战书都写在它的末尾,是写入热点。
const (
	inviteRetention = 30 * 24 * time.Hour
	inviteTrimBatch = 20

	// 切磋的 4(已接受,等应战人退出观战)还没有结论,不删。
	deleteSentChallengesSQL  = "DELETE FROM match_challenge_invitation WHERE challenger_player_id=? AND state<>4"
	deleteSentDuelInvitesSQL = "DELETE FROM match_jianghu_duel_invitation WHERE challenger_captain_id=?"
)

// trimExpiredInvitesTx 删 challenger 自己过期满保留期的战书,至多一批。deleteSent 是上面两条之一;调用方已锁着他的护栏行。
func trimExpiredInvitesTx(ctx context.Context, tx *sql.Tx, deleteSent string, challenger, stamp uint64) error {
	retentionMs := uint64(inviteRetention.Milliseconds())
	if stamp < retentionMs {
		return nil
	}
	_, err := tx.ExecContext(ctx, deleteSent+" AND expires_ms<? LIMIT ?", challenger, stamp-retentionMs, inviteTrimBatch)
	return err
}

func challengeOriginals(invitation *pb.MatchChallengeInvitationRecord) []*pb.MatchAuthorityTicketRecord {
	return []*pb.MatchAuthorityTicketRecord{
		{PlayerId: invitation.ChallengerPlayerId, OwnerAccount: invitation.ChallengerAccount, OwnerRevision: invitation.ChallengerRevision},
		{PlayerId: invitation.TargetPlayerId, OwnerAccount: invitation.TargetAccount, OwnerRevision: invitation.TargetRevision},
	}
}

func matchesChallengeOriginal(a, b *pb.MatchChallengeInvitationRecord) bool {
	return a.ChallengeId == b.ChallengeId && a.ChallengerPlayerId == b.ChallengerPlayerId && a.TargetPlayerId == b.TargetPlayerId && a.ConfigId == b.ConfigId && a.ChallengerAccount == b.ChallengerAccount && a.ChallengerRevision == b.ChallengerRevision && a.TargetAccount == b.TargetAccount && a.TargetRevision == b.TargetRevision && a.CreatedMs == b.CreatedMs && a.ExpiresMs == b.ExpiresMs && bytes.Equal(a.CustomRulesPayload, b.CustomRulesPayload)
}

// 新意图在双方P锁下捕获对端；已有同正文邀请只回放原编号/有效期，绝不刷新TTL或换主。
func (s *Store) CreateChallenge(ctx context.Context, id, challenger, target uint64, config uint32, ttlMs uint64) (invitation *pb.MatchChallengeInvitationRecord, err error) {
	return s.CreateChallengeWithRules(ctx, id, challenger, target, config, ttlMs, nil)
}

// CreateOpenChallengeWithRules 创建不限特定应战目标的开放式 1V1 好友切磋分享票（target_player_id=0），
// 同一发起者旧的未认领开放票自动关闭换新；首位点击应战的好友在 ChallengeForActor 中原子认领绑定。
func (s *Store) CreateOpenChallengeWithRules(ctx context.Context, id, challenger uint64, config uint32, ttlMs uint64, customRulesPayload []byte) (invitation *pb.MatchChallengeInvitationRecord, err error) {
	if customRulesPayload == nil {
		customRulesPayload = []byte{}
	}
	if id == 0 || challenger == 0 || ttlMs == 0 {
		return nil, errors.New("invalid open challenge invite parameters")
	}
	err = s.Fenced(ctx, func() error {
		tx, txErr := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		if txErr = s.lockActor(ctx, tx, challenger); txErr != nil {
			return txErr
		}
		n, txErr := now(ctx, tx)
		if txErr != nil {
			return txErr
		}
		if ttlMs > math.MaxUint64-n {
			return errors.New("open challenge invite TTL overflows")
		}
		actor := originalPlayer(ctx, challenger)
		rows, txErr := tx.QueryContext(ctx,
			"SELECT challenge_id FROM match_challenge_invitation WHERE challenger_player_id=? AND target_player_id=0 AND state=? ORDER BY challenge_id ASC LIMIT 16",
			challenger, challengePending,
		)
		if txErr != nil {
			return txErr
		}
		var staleOpenIDs []uint64
		for rows.Next() {
			var oldID uint64
			if txErr = rows.Scan(&oldID); txErr != nil {
				rows.Close()
				return txErr
			}
			staleOpenIDs = append(staleOpenIDs, oldID)
		}
		if txErr = errors.Join(rows.Err(), rows.Close()); txErr != nil {
			return txErr
		}
		for _, oldID := range staleOpenIDs {
			if _, txErr = tx.ExecContext(ctx,
				"UPDATE match_challenge_invitation SET state=? WHERE challenge_id=? AND state=?",
				challengeSafelyClosed, oldID, challengePending,
			); txErr != nil {
				return txErr
			}
		}
		rec := &pb.MatchChallengeInvitationRecord{
			ChallengeId:        id,
			ChallengerPlayerId: challenger,
			TargetPlayerId:     0,
			ConfigId:           config,
			ChallengerAccount:  actor.OwnerAccount,
			ChallengerRevision: actor.OwnerRevision,
			CreatedMs:          n,
			ExpiresMs:          n + ttlMs,
			State:              challengePending,
			CustomRulesPayload: customRulesPayload,
		}
		if _, txErr = tx.ExecContext(ctx,
			"INSERT INTO match_challenge_invitation("+challengeColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
			rec.ChallengeId, rec.ChallengerPlayerId, uint64(0), rec.ConfigId,
			rec.ChallengerAccount, rec.ChallengerRevision, "", uint64(0),
			rec.CreatedMs, rec.ExpiresMs, rec.State, uint64(0), rec.CustomRulesPayload,
		); txErr != nil {
			return txErr
		}
		if txErr = trimExpiredInvitesTx(ctx, tx, deleteSentChallengesSQL, challenger, n); txErr != nil {
			return txErr
		}
		if txErr = tx.Commit(); txErr != nil {
			return txErr
		}
		invitation = rec
		return nil
	})
	return invitation, err
}

// PreviewChallengeInvite 只读预览切磋约战卡（不占锁、不消耗开放票），用于微信/抖音分享直达或聊天口令点开弹窗。
func (s *Store) PreviewChallengeInvite(ctx context.Context, id, viewer uint64) (*pb.MatchChallengeInvitationRecord, error) {
	if s == nil || s.DB == nil || id == 0 || viewer == 0 {
		return nil, ErrChallengeExpired
	}
	observed, err := scanChallengeByID(s.DB.QueryRowContext(ctx,
		"SELECT "+challengeColumns+" FROM match_challenge_invitation WHERE challenge_id=? AND state=? AND expires_ms>"+fenceNowMsSQL,
		id, challengePending,
	))
	if err != nil {
		return nil, err
	}
	if observed.TargetPlayerId != 0 && observed.TargetPlayerId != viewer && observed.ChallengerPlayerId != viewer {
		return nil, ErrChallengeNotTarget
	}
	return observed, nil
}

func (s *Store) CreateChallengeWithRules(ctx context.Context, id, challenger, target uint64, config uint32, ttlMs uint64, customRulesPayload []byte) (invitation *pb.MatchChallengeInvitationRecord, err error) {
	err = s.Fenced(ctx, func() (e error) {
		invitation, e = s.createChallengeOnce(ctx, id, challenger, target, config, ttlMs, customRulesPayload)
		return e
	})
	return invitation, err
}

func (s *Store) createChallengeOnce(ctx context.Context, id, challenger, target uint64, config uint32, ttlMs uint64, customRulesPayload []byte) (*pb.MatchChallengeInvitationRecord, error) {
	if customRulesPayload == nil {
		customRulesPayload = []byte{}
	}
	if id == 0 || challenger == 0 || target == 0 || challenger == target || ttlMs == 0 {
		return nil, errors.New("invalid challenge invite parameters")
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// 预读只定位已存在的邀请原件，不取匹配锁。重复请求必须核旧双方，
	// 不能把当前目录的新target owner变成旧邀请的原件。
	observed, readErr := scanChallenge(tx.QueryRowContext(ctx, "SELECT "+challengeColumns+" FROM match_challenge_invitation WHERE target_player_id=? AND state=? AND expires_ms>CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED) ORDER BY expires_ms,challenge_id LIMIT 1", target, challengePending))
	if readErr == nil {
		actor := originalPlayer(ctx, challenger)
		if observed.ChallengerPlayerId != challenger || observed.ConfigId != config || observed.ChallengerAccount != actor.OwnerAccount || observed.ChallengerRevision != actor.OwnerRevision || !bytes.Equal(observed.CustomRulesPayload, customRulesPayload) {
			return nil, ErrChallengePending
		}
		if err = s.lockOriginalPlayers(ctx, tx, challengeOriginals(observed)); err != nil {
			return nil, err
		}
		current, err := scanChallengeByID(tx.QueryRowContext(ctx, "SELECT "+challengeColumns+" FROM match_challenge_invitation WHERE challenge_id=? FOR UPDATE", observed.ChallengeId))
		if err != nil {
			return nil, err
		}
		n, err := now(ctx, tx)
		if err != nil {
			return nil, err
		}
		if !matchesChallengeOriginal(current, observed) || current.State != challengePending || current.ExpiresMs <= n {
			return nil, ErrChallengeExpired
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return current, nil
	}
	if !errors.Is(readErr, sql.ErrNoRows) {
		return nil, readErr
	}
	actor, peer, err := s.captureChallengeOriginals(ctx, tx, challenger, target)
	if err != nil {
		return nil, err
	}
	n, err := now(ctx, tx)
	if err != nil {
		return nil, err
	}
	if ttlMs > math.MaxUint64-n {
		return nil, errors.New("challenge invite TTL overflows")
	}
	old, err := scanChallenge(tx.QueryRowContext(ctx, "SELECT "+challengeColumns+" FROM match_challenge_invitation WHERE target_player_id=? AND state=? AND expires_ms>? ORDER BY expires_ms,challenge_id LIMIT 1 FOR UPDATE", target, challengePending, n))
	if err == nil {
		if old.ChallengerPlayerId != challenger || old.ConfigId != config || old.ChallengerAccount != actor.OwnerAccount || old.ChallengerRevision != actor.OwnerRevision || old.TargetAccount != peer.OwnerAccount || old.TargetRevision != peer.OwnerRevision || !bytes.Equal(old.CustomRulesPayload, customRulesPayload) {
			return nil, ErrChallengePending
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return old, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	invitation := &pb.MatchChallengeInvitationRecord{ChallengeId: id, ChallengerPlayerId: challenger, TargetPlayerId: target, ConfigId: config, ChallengerAccount: actor.OwnerAccount, ChallengerRevision: actor.OwnerRevision, TargetAccount: peer.OwnerAccount, TargetRevision: peer.OwnerRevision, CreatedMs: n, ExpiresMs: n + ttlMs, State: challengePending, CustomRulesPayload: customRulesPayload}
	_, err = tx.ExecContext(ctx, "INSERT INTO match_challenge_invitation("+challengeColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)", invitation.ChallengeId, challenger, target, config, invitation.ChallengerAccount, invitation.ChallengerRevision, invitation.TargetAccount, invitation.TargetRevision, n, invitation.ExpiresMs, invitation.State, 0, invitation.CustomRulesPayload)
	if err != nil {
		return nil, err
	}
	if err = trimExpiredInvitesTx(ctx, tx, deleteSentChallengesSQL, challenger, n); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return invitation, nil
}

// 非锁定预读仅用于定位固定原身份；授权在P首锁之后重新核验，Redis正文不参与。
func (s *Store) ChallengeForActor(ctx context.Context, id, responder uint64) (invitation *pb.MatchChallengeInvitationRecord, err error) {
	err = s.Fenced(ctx, func() (e error) { invitation, e = s.challengeForActorOnce(ctx, id, responder); return e })
	return invitation, err
}

func (s *Store) challengeForActorOnce(ctx context.Context, id, responder uint64) (*pb.MatchChallengeInvitationRecord, error) {
	if id == 0 || responder == 0 {
		return nil, ErrChallengeExpired
	}
	observed, err := scanChallengeByID(s.DB.QueryRowContext(ctx, "SELECT "+challengeColumns+" FROM match_challenge_invitation WHERE challenge_id=?", id))
	if err != nil {
		return nil, err
	}
	if observed.TargetPlayerId == 0 {
		if observed.ChallengerPlayerId == responder {
			return nil, ErrChallengeNotTarget
		}
		tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		challengerOrig, responderOrig, err := s.captureChallengeOriginals(ctx, tx, observed.ChallengerPlayerId, responder)
		if err != nil {
			return nil, err
		}
		if challengerOrig.OwnerAccount != observed.ChallengerAccount || challengerOrig.OwnerRevision != observed.ChallengerRevision {
			return nil, ErrChallengeExpired
		}
		current, err := scanChallengeByID(tx.QueryRowContext(ctx, "SELECT "+challengeColumns+" FROM match_challenge_invitation WHERE challenge_id=? FOR UPDATE", id))
		if err != nil {
			return nil, err
		}
		n, err := now(ctx, tx)
		if err != nil {
			return nil, err
		}
		if current.State != challengePending || current.ExpiresMs <= n {
			return nil, ErrChallengeExpired
		}
		if current.TargetPlayerId != 0 && current.TargetPlayerId != responder {
			return nil, ErrChallengeNotTarget
		}
		if current.TargetPlayerId == 0 {
			if _, err = tx.ExecContext(ctx,
				"UPDATE match_challenge_invitation SET target_player_id=?,target_account=?,target_revision=? WHERE challenge_id=? AND target_player_id=0 AND state=?",
				responder, responderOrig.OwnerAccount, responderOrig.OwnerRevision, id, challengePending,
			); err != nil {
				return nil, err
			}
			current.TargetPlayerId = responder
			current.TargetAccount = responderOrig.OwnerAccount
			current.TargetRevision = responderOrig.OwnerRevision
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return current, nil
	}
	if observed.TargetPlayerId != responder {
		return nil, ErrChallengeNotTarget
	}
	actor := originalPlayer(ctx, responder)
	if actor.OwnerAccount != observed.TargetAccount || actor.OwnerRevision != observed.TargetRevision {
		return nil, ErrOriginalPlayer
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s.lockOriginalPlayers(ctx, tx, challengeOriginals(observed)); err != nil {
		return nil, err
	}
	current, err := scanChallengeByID(tx.QueryRowContext(ctx, "SELECT "+challengeColumns+" FROM match_challenge_invitation WHERE challenge_id=?", id))
	if err != nil {
		return nil, err
	}
	if !matchesChallengeOriginal(current, observed) {
		return nil, ErrDirectConflict
	}
	if current.State < challengePending || current.State > challengeSafelyClosed {
		return nil, errors.New("challenge invite state corrupted")
	}
	if current.State == challengePending {
		n, err := now(ctx, tx)
		if err != nil {
			return nil, err
		}
		if current.ExpiresMs <= n {
			return nil, ErrChallengeExpired
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return current, nil
}

// DecideChallenge先将原接受决定、direct退出原件及全组pending占用同事务提交。
// 原Remove正证明后CompletePreparedDirect才成局；重放不换config/名册/测量或退出对象。
func (s *Store) DecideChallenge(ctx context.Context, observed *pb.MatchChallengeInvitationRecord, accept bool, f *pb.MatchFormationRecord, group []*pb.MatchAuthorityTicketRecord) (formation *pb.MatchFormationRecord, decided bool, err error) {
	err = s.Fenced(ctx, func() (e error) {
		formation, decided, e = s.decideChallengeOnce(ctx, observed, accept, f, group)
		return e
	})
	return formation, decided, err
}

func (s *Store) decideChallengeOnce(ctx context.Context, observed *pb.MatchChallengeInvitationRecord, accept bool, f *pb.MatchFormationRecord, group []*pb.MatchAuthorityTicketRecord) (*pb.MatchFormationRecord, bool, error) {
	if observed == nil || observed.ChallengeId == 0 {
		return nil, false, ErrChallengeExpired
	}
	actor := originalPlayer(ctx, observed.TargetPlayerId)
	if actor.OwnerAccount != observed.TargetAccount || actor.OwnerRevision != observed.TargetRevision {
		return nil, false, ErrOriginalPlayer
	}
	decision := &pb.RespondChallengeRequest{PlayerId: observed.TargetPlayerId, ChallengeId: observed.ChallengeId, Accept: accept}
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(decision)
	if err != nil {
		return nil, false, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if err = s.lockOriginalPlayers(ctx, tx, challengeOriginals(observed)); err != nil {
		return nil, false, err
	}
	current, err := scanChallengeByID(tx.QueryRowContext(ctx, "SELECT "+challengeColumns+" FROM match_challenge_invitation WHERE challenge_id=? FOR UPDATE", observed.ChallengeId))
	if err != nil {
		return nil, false, err
	}
	if !matchesChallengeOriginal(current, observed) {
		return nil, false, ErrDirectConflict
	}
	wantedState := challengeDeclined
	if accept {
		wantedState = challengeAccepted
	}
	if current.State != challengePending {
		if current.State == challengeAcceptedPending || current.State == challengeSafelyClosed {
			if !accept {
				return nil, false, ErrDirectConflict
			}
			key := &pb.MatchDirectIntentRecord{Kind: 3, OwnerId: current.TargetPlayerId, RequestLow: current.ChallengeId}
			original, err := readDirectTx(ctx, tx, key)
			if err != nil {
				return nil, false, err
			}
			if original == nil {
				return nil, false, ErrChallengeExpired // 关闭的意图过了保留期删掉了(request_receipt_purge.go),战书还没轮到清
			}
			if !original.ExitPrepared || !bytes.Equal(original.Payload, payload) || original.OwnerAccount != current.TargetAccount || original.OwnerRevision != current.TargetRevision {
				return nil, false, ErrDirectConflict
			}
			if current.State == challengeSafelyClosed || original.Cancelled {
				return nil, false, ErrDirectCancelled
			}
			return nil, false, tx.Commit()
		}
		if current.State != wantedState {
			return nil, false, ErrDirectConflict
		}
		var original []byte
		var battle, revision uint64
		var account string
		if err = tx.QueryRowContext(ctx, "SELECT payload,battle_id,owner_account,owner_revision FROM match_direct_intent WHERE kind=3 AND owner_id=? AND request_high=0 AND request_low=? FOR UPDATE", current.TargetPlayerId, current.ChallengeId).Scan(&original, &battle, &account, &revision); errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrChallengeExpired // 同上
		} else if err != nil {
			return nil, false, err
		}
		if !bytes.Equal(original, payload) || account != current.TargetAccount || revision != current.TargetRevision || battle != current.BattleId {
			return nil, false, ErrDirectConflict
		}
		var result *pb.MatchFormationRecord
		if accept {
			if battle == 0 {
				return nil, false, errors.New("accepted challenge is missing its fixed formation")
			}
			result, err = scanFormation(tx.QueryRowContext(ctx, "SELECT "+formationColumns+" FROM match_formation WHERE battle_id=?", battle))
			if err != nil {
				return nil, false, err
			}
		} else if battle != 0 {
			return nil, false, errors.New("decline-battle original carries a formation")
		}
		if err = tx.Commit(); err != nil {
			return nil, false, err
		}
		return result, false, nil
	}
	n, err := now(ctx, tx)
	if err != nil {
		return nil, false, err
	}
	if current.ExpiresMs <= n {
		return nil, false, ErrChallengeExpired
	}
	if accept {
		if f == nil || len(group) != 2 || f.Mode != uint32(pb.MatchMode_MATCH_MODE_PVP_CHALLENGE) || f.ConfigId != current.ConfigId || f.RequeueOnFailure {
			return nil, false, ErrDirectConflict
		}
		originals := challengeOriginals(current)
		for i, expected := range originals {
			if group[i] == nil || group[i].PlayerId != expected.PlayerId || group[i].OwnerAccount != expected.OwnerAccount || group[i].OwnerRevision != expected.OwnerRevision || group[i].ConfigId != current.ConfigId {
				return nil, false, ErrOriginalPlayer
			}
		}
		key := &pb.MatchDirectIntentRecord{Kind: 3, OwnerId: current.TargetPlayerId, RequestLow: current.ChallengeId}
		previous, err := readDirectTx(ctx, tx, key)
		if err != nil {
			return nil, false, err
		}
		if previous != nil {
			return nil, false, ErrDirectConflict
		}
		if _, err = s.prepareDirectAdmissionTx(ctx, tx, key, payload, f, group, actor, nil); err != nil {
			return nil, false, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_challenge_invitation SET state=4 WHERE challenge_id=? AND state=1", current.ChallengeId); err != nil {
			return nil, false, err
		}
		return nil, true, tx.Commit()
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO match_direct_intent("+directColumns+",created_ms) VALUES(3,?,0,?,?,0,0,?,?,?,0,?,"+fenceNowMsSQL+")", current.TargetPlayerId, current.ChallengeId, payload, current.TargetAccount, current.TargetRevision, []byte{}, []byte{}); err != nil {
		return nil, false, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE match_challenge_invitation SET state=3,battle_id=0 WHERE challenge_id=?", current.ChallengeId); err != nil {
		return nil, false, err
	}
	if err = ctx.Err(); err != nil {
		return nil, false, err
	}
	if err = tx.Commit(); err != nil {
		return nil, false, err
	}
	return nil, true, nil
}
