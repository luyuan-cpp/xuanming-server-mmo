package data

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"google.golang.org/protobuf/proto"
	assetpb "proto/common/asset"
	base "proto/common/base"
	mailpb "proto/mail"
	"shared/mailgrant"
)

// visiblePredicate 的三个参数依次是 player、player、player 所在的帮(guildOf,没有帮传 0)。
// 帮会文本邮件的 guild_id 非 0(Send 校验),所以没有帮的玩家不会命中。
const visiblePredicate = `(m.kind IN (1,2,3) AND (m.owner_player_id=? OR (m.owner_player_id=0 AND (
(m.campaign_id>0 AND EXISTS (SELECT 1 FROM mail_campaign_recipient q WHERE q.sender_kind=m.sender_kind AND q.campaign_id=m.campaign_id AND q.manifest_generation=m.manifest_generation AND q.player_id=?))
OR (m.kind=2 AND m.campaign_id=0)
OR (m.kind=3 AND m.campaign_id=0 AND m.guild_id=?)))))`

// inboxCandidates 收集一个玩家的收件箱可能要显示的邮件号:四段,各从一条索引的等值进,读多少行只跟他自己有关
// (他的有效个人邮件、有效的系统与本帮邮件、名单里有他的有效活动、他正在领取的)。七个参数依次是:
// player、now、guild、now、player、now、player。
//
// 它只管少读。能不能看见仍由外层的 visiblePredicate 和到期条件判,可见规则只有那一处;所以这里每一段宁可多收,不能漏:
//   - 前两段走 mail_message 的 (owner_player_id, guild_id, expire_ms)。个人邮件的 guild_id 恒为 0,共享邮件的 owner_player_id 恒为 0,
//     系统邮件的 guild_id 为 0、帮会邮件非 0,都由 Send 与 createCampaign 校验;没有帮时 guild 传 0,第二段只剩系统邮件;
//   - 第三段走名单表的 (player_id, expire_ms),不看他现在在哪个帮:名单冻结之后退了帮,资格还在;
//   - 第四段是过期了仍要显示的:领取在途或转人工的那几封,从他自己的状态行里找。
//
// 2026-12-22 之前没有这一层。visiblePredicate 里的 owner_player_id=0 会把全服每个帮的邮件和从不清理的历次活动邮件都读进来再过滤,
// 每开一次信箱的读量跟着帮会数和活动历史涨(docs/design/mail-system.md 同日一节)。
const inboxCandidates = `(SELECT mail_id FROM mail_message WHERE owner_player_id=? AND guild_id=0 AND expire_ms>?
UNION SELECT mail_id FROM mail_message WHERE owner_player_id=0 AND guild_id IN (0,?) AND expire_ms>?
UNION SELECT mail_id FROM mail_campaign_recipient WHERE player_id=? AND expire_ms>?
UNION SELECT mail_id FROM mail_state WHERE player_id=? AND claim_state NOT IN (0,1,3)) v`

// inboxRows 是「这个玩家的收件箱现在该显示的邮件」的 FROM 与 WHERE,连同实参;m 是邮件行,s 是他的状态行(没点开过的共享邮件没有)。
// 用它的语句都写 INL_JOIN(m):候选只有几十到几百个,按主键逐个取邮件行,不许优化器改成扫整张 mail_message 去配。
func inboxRows(player, guild, now uint64) (string, []any) {
	return " FROM " + inboxCandidates + " JOIN mail_message m ON m.mail_id=v.mail_id LEFT JOIN mail_state s ON s.player_id=? AND s.mail_id=m.mail_id WHERE " +
			visiblePredicate + " AND COALESCE(s.deleted_ms,0)=0 AND (m.expire_ms>? OR s.claim_state NOT IN (0,1,3))",
		[]any{player, now, guild, now, player, now, player, player, player, player, guild, now}
}

func columns(prefix string) string {
	return prefix + strings.ReplaceAll(messageColumns, ",", ","+prefix)
}
func stateColumns() string {
	return "COALESCE(s.read_ms,0),COALESCE(s.deleted_ms,0),COALESCE(s.claim_state,IF(LENGTH(m.attachments)>0,1,0)),COALESCE(s.current_op_id,0),COALESCE(s.claim_version,0),COALESCE(s.reason_tip_id,0),COALESCE(s.updated_ms,0)"
}
func scanView(row scanner) (*mailpb.MailView, error) {
	m := &mailpb.MailRecord{}
	s := &mailpb.MailStateRecord{}
	err := row.Scan(&m.MailId, &m.OwnerPlayerId, &m.GuildId, &m.Kind, &m.SenderKind, &m.RequestId, &m.RequestHash, &m.Title, &m.Body, &m.Attachments, &m.SentMs, &m.ExpireMs, &m.CampaignId, &m.ManifestGeneration, &s.ReadMs, &s.DeletedMs, &s.ClaimState, &s.CurrentOpId, &s.ClaimVersion, &s.ReasonTipId, &s.UpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	bundle := &assetpb.AssetBundle{}
	if err = proto.Unmarshal(m.Attachments, bundle); err != nil {
		return nil, ErrAttachment
	}
	view, err := mailgrant.View(bundle)
	if err != nil {
		return nil, ErrAttachment
	}
	result := &mailpb.MailView{MailId: m.MailId, Kind: mailpb.MailKind(m.Kind), Title: m.Title, Body: m.Body, SentMs: m.SentMs, ExpireMs: m.ExpireMs, IsRead: s.ReadMs != 0, ClaimState: mailpb.MailClaimState(s.ClaimState), Attachments: view, AssetOpId: s.CurrentOpId}
	if s.ReasonTipId != 0 {
		result.ClaimReason = &base.TipInfoMessage{Id: s.ReasonTipId}
	}
	return result, nil
}

func (r *Repo) List(ctx context.Context, player uint64, in *mailpb.ListMailsRequest) (*mailpb.ListMailsResponse, error) {
	if err := validateActor(ctx, player); err != nil {
		return nil, err
	}
	if player == 0 || in == nil {
		return nil, ErrInvalid
	}
	limit := in.Limit
	if limit == 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	guild := r.guildOf(ctx, player)
	var result *mailpb.ListMailsResponse
	err := r.runGuarded(ctx, func() (e error) {
		result, e = r.listOnce(ctx, player, guild, in, limit)
		return e
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (r *Repo) listOnce(ctx context.Context, player, guild uint64, in *mailpb.ListMailsRequest, limit uint32) (*mailpb.ListMailsResponse, error) {
	now := uint64(r.now().UnixMilli())
	// 两条只读查询共享同一RR快照，列表和计数不会混用两个版本；写事务仍固定RC。
	// TiDB8.5默认不支持START TRANSACTION READ ONLY；只发SELECT，不能为此开启全局noop。
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = r.lockActor(ctx, tx); err != nil {
		return nil, err
	}
	rowsSQL, args := inboxRows(player, guild, now)
	result := &mailpb.ListMailsResponse{ServerNowMs: now}
	if err = tx.QueryRowContext(ctx, "SELECT /*+ INL_JOIN(m) */ COALESCE(SUM(COALESCE(s.read_ms,0)=0),0),COALESCE(SUM(m.expire_ms>? AND COALESCE(s.claim_state,IF(LENGTH(m.attachments)>0,1,0))=1),0)"+rowsSQL, append([]any{now}, args...)...).Scan(&result.UnreadCount, &result.ClaimableCount); err != nil {
		return nil, err
	}
	query := "SELECT /*+ INL_JOIN(m) */ " + columns("m.") + "," + stateColumns() + rowsSQL
	if in.BeforeMailId != 0 {
		// 游标是上一页最后一封的 mail_id。id 是打散过的,不代表先后,要换算成 (sent_ms, mail_id)。
		var beforeSentMs uint64
		err = tx.QueryRowContext(ctx, "SELECT sent_ms FROM mail_message WHERE mail_id=?", in.BeforeMailId).Scan(&beforeSentMs)
		if errors.Is(err, sql.ErrNoRows) {
			// 游标那封已被清理,定位不到了:这一页到头,重新打开邮箱能看到其余的。
			if err = tx.Commit(); err != nil {
				return nil, err
			}
			return result, nil
		}
		if err != nil {
			return nil, err
		}
		query += " AND (m.sent_ms<? OR (m.sent_ms=? AND m.mail_id<?))"
		args = append(args, beforeSentMs, beforeSentMs, in.BeforeMailId)
	}
	query += " ORDER BY m.sent_ms DESC,m.mail_id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		view, e := scanView(rows)
		if e != nil {
			rows.Close()
			return nil, e
		}
		if len(result.Mails) == int(limit) {
			result.NextBeforeMailId = result.Mails[len(result.Mails)-1].MailId
			break
		}
		result.Mails = append(result.Mails, view)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

func (r *Repo) lockBox(ctx context.Context, tx *sql.Tx, player uint64) error {
	if player == 0 {
		return ErrInvalid
	}
	if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO mail_box (player_id,created_ms) VALUES (?,?)", player, uint64(r.now().UnixMilli())); err != nil {
		return err
	}
	var guard uint64
	return tx.QueryRowContext(ctx, "SELECT player_id FROM mail_box WHERE player_id=? FOR UPDATE", player).Scan(&guard)
}

// 调用方先锁mail_box；所有物化/领取/清理共用此顺序，避免不存在状态行的并发升级。
func (r *Repo) materialize(ctx context.Context, tx *sql.Tx, player, guild, id, now uint64) (*mailpb.MailRecord, *mailpb.MailStateRecord, error) {
	m, err := scanMessage(tx.QueryRowContext(ctx, "SELECT "+columns("m.")+" FROM mail_message m WHERE m.mail_id=? AND "+visiblePredicate, id, player, player, guild))
	if err != nil {
		return nil, nil, err
	}
	s := &mailpb.MailStateRecord{PlayerId: player, MailId: id}
	err = tx.QueryRowContext(ctx, "SELECT read_ms,deleted_ms,claim_state,current_op_id,claim_version,reason_tip_id,updated_ms FROM mail_state WHERE player_id=? AND mail_id=? FOR UPDATE", player, id).Scan(&s.ReadMs, &s.DeletedMs, &s.ClaimState, &s.CurrentOpId, &s.ClaimVersion, &s.ReasonTipId, &s.UpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		if m.ExpireMs <= now {
			return nil, nil, ErrExpired
		}
		if hasAttachments(m.Attachments) {
			s.ClaimState = 1
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO mail_state (player_id,mail_id,read_ms,deleted_ms,claim_state,current_op_id,claim_version,reason_tip_id,updated_ms) VALUES (?,?,0,0,?,0,0,0,?)", player, id, s.ClaimState, now)
	}
	if err != nil {
		return nil, nil, err
	}
	if s.DeletedMs != 0 {
		return nil, nil, ErrNotFound
	}
	return m, s, nil
}
func (r *Repo) Read(ctx context.Context, player, id uint64) (*mailpb.MailView, error) {
	if err := validateActor(ctx, player); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, ErrInvalid
	}
	now := uint64(r.now().UnixMilli())
	guild := r.guildOf(ctx, player)
	var result *mailpb.MailView
	err := r.tx(ctx, func(tx *sql.Tx) error {
		if e := r.lockBox(ctx, tx, player); e != nil {
			return e
		}
		m, s, e := r.materialize(ctx, tx, player, guild, id, now)
		if e != nil {
			return e
		}
		if m.ExpireMs <= now && (s.ClaimState == 0 || s.ClaimState == 1 || s.ClaimState == 3) {
			return ErrExpired
		}
		if _, e = tx.ExecContext(ctx, "UPDATE mail_state SET read_ms=IF(read_ms=0,?,read_ms),updated_ms=? WHERE player_id=? AND mail_id=?", now, now, player, id); e != nil {
			return e
		}
		result, e = scanView(tx.QueryRowContext(ctx, "SELECT "+columns("m.")+","+stateColumns()+" FROM mail_message m JOIN mail_state s ON s.mail_id=m.mail_id AND s.player_id=? WHERE m.mail_id=?", player, id))
		return e
	})
	return result, err
}

func (r *Repo) Delete(ctx context.Context, player uint64, ids []uint64, clear bool) ([]uint64, []uint64, error) {
	if err := validateActor(ctx, player); err != nil {
		return nil, nil, err
	}
	if (!clear && (len(ids) == 0 || len(ids) > 100)) || player == 0 {
		return nil, nil, ErrInvalid
	}
	now := uint64(r.now().UnixMilli())
	guild := r.guildOf(ctx, player)
	var deleted, protected []uint64
	err := r.tx(ctx, func(tx *sql.Tx) error {
		deleted = nil
		protected = nil
		if e := r.lockBox(ctx, tx, player); e != nil {
			return e
		}
		if clear {
			var e error
			deleted, protected, e = clearReadMails(ctx, tx, player, guild, now)
			return e
		}
		seen := map[uint64]bool{}
		for _, id := range ids {
			if id == 0 || seen[id] {
				continue
			}
			seen[id] = true
			m, s, e := r.materialize(ctx, tx, player, guild, id, now)
			if errors.Is(e, ErrNotFound) || errors.Is(e, ErrExpired) {
				continue
			}
			if e != nil {
				return e
			}
			if attachmentPending(s.ClaimState, m.ExpireMs, now) {
				protected = append(protected, id)
				continue
			}
			if _, e = tx.ExecContext(ctx, "UPDATE mail_state SET deleted_ms=?,updated_ms=? WHERE player_id=? AND mail_id=?", now, now, player, id); e != nil {
				return e
			}
			deleted = append(deleted, id)
		}
		return nil
	})
	return deleted, protected, err
}

// attachmentPending:附件还没领完,这一封不能删。能领没领的(1)过期之后不算;领取在途、转人工的(0、1、3 之外)一直算。
func attachmentPending(claimState uint32, expireMs, now uint64) bool {
	if claimState == 1 {
		return expireMs > now
	}
	return claimState != 0 && claimState != 3
}

// clearReadMails 一键清空:把信箱里现在显示、已经读过的邮件一次删完,附件没领完的留下(protected)。至多 1000 封,还有剩的再点一次。
// 调用方已锁 mail_box。
//
// 只用两条语句。2026-12-22 之前是逐封读、锁、改,每封三次往返,几百封就超过请求时限、整笔回滚:读过的越多,越清不掉。
//   - 读出来之后不用再逐封锁:改他状态行的人都先锁 mail_box,锁住以后普通读到的就是最新的;
//   - 一条语句改一批不会和别人互等:过期清扫不锁 mail_box,但它只碰过期满保留期的邮件,这里改的都没过期(inboxRows)。
func clearReadMails(ctx context.Context, tx *sql.Tx, player, guild, now uint64) (deleted, protected []uint64, err error) {
	rowsSQL, args := inboxRows(player, guild, now)
	rows, err := tx.QueryContext(ctx, "SELECT /*+ INL_JOIN(m) */ m.mail_id,s.claim_state,m.expire_ms"+rowsSQL+" AND s.read_ms>0 ORDER BY m.mail_id LIMIT 1000", args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, expireMs uint64
		var claimState uint32
		if err = rows.Scan(&id, &claimState, &expireMs); err != nil {
			return nil, nil, err
		}
		if attachmentPending(claimState, expireMs, now) {
			protected = append(protected, id)
		} else {
			deleted = append(deleted, id)
		}
	}
	if err = rows.Err(); err != nil || len(deleted) == 0 {
		return deleted, protected, err
	}
	args = []any{now, now, player}
	for _, id := range deleted {
		args = append(args, id)
	}
	_, err = tx.ExecContext(ctx, "UPDATE mail_state SET deleted_ms=?,updated_ms=? WHERE player_id=? AND mail_id IN (?"+strings.Repeat(",?", len(deleted)-1)+")", args...)
	return deleted, protected, err
}
