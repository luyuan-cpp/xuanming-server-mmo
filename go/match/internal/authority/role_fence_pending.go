package authority

import (
	"context"
	"database/sql"
	"errors"

	rfpb "proto/role_fence"
	"shared/matchentry"
	"shared/rolefence"
)

const fenceNowMsSQL = "CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS UNSIGNED)"

// TicketBlocker、SettlementBlocker 是「还有没了结的匹配票」「还有在途的个人结算」两项挂起的名字。
// logic.RoleFreezeParticipant 见到它们会当场向收件箱核一次:结清的票放掉、已执行的结算销账,再判一遍,过户不等后台。
const (
	TicketBlocker     = "match_authority_ticket"
	SettlementBlocker = "match_battle_settlement_source"
)

// 删角(删角令牌,含申请注销时的试探)放行已完赛、只等结算执行的票(docs/design/account-deletion.md §6.2):票 state=3 且这一局
// 有 COMPLETE 终局。票在建房成功时就置 3(store.go finish),只看 state 分不出还在打还是打完了,所以两个条件都要。
//
// 这一局他本人的结算只改他自己的存档,冷静期他进不了游戏,结算永远执行不了,票就永远等不到 APPLIED 释放。
// 墓碑之后各自看墓碑收尾、不互相等:收件箱作废他的条目(player_inbox RolePurge),match 收尾删掉他的票(RoleFencePurge),
// 发件箱查到作废或「角色已删除」就销账(outcome_outbox.go)。
// 整队不用例外:建房成功就关单(FinishTeamLaunchTx),没关的整队都还没建好房,删角照样等它落定。
// 还在打的局照旧挡住;过户(非删角令牌)照旧挡住:结算属于原主人,要先执行。NULL、未知状态一律挡住。
const removalPendingTicketSQL = "(state IS NULL OR state<>3 OR NOT EXISTS (SELECT 1 FROM match_battle_completion c WHERE c.battle_id=match_authority_ticket.formation_id AND c.decision=1))"

// 在途的个人结算(发件行 dispatch_state=1:还没入箱,或已入箱、发件箱还没确认 APPLIED)挡过户(2026-12-07):原件带着原主人的
// 账号与修订号,过户之后收件箱核原主永远核不过,这一行就永远投不出去、也销不了账。COMPLETE 的票停在 3 等 APPLIED,本来就挡;
// ABORT 的作废结算在 ABORT 里直接放回票(state 4,void_settlement.go),票挡不住这一段,只能看发件行本身。
// 删角放行它:墓碑之后发件箱从收件箱得到「角色已删除」或 VOIDED,销成 3(outcome_outbox.go)。
// 0 旧归档、2 已确认 APPLIED、3 随角色作废都不挡;NULL、未知状态一律挡。按玩家走 (player_id,dispatch_state,battle_id) 索引。
const (
	transferPendingSettlementSQL = "SELECT player_id FROM match_battle_settlement_source WHERE player_id=? AND (dispatch_state IS NULL OR dispatch_state NOT IN (0,2,3))"
	removalPendingSettlementSQL  = "SELECT player_id FROM match_battle_settlement_source WHERE player_id=? AND (dispatch_state IS NULL OR dispatch_state NOT IN (0,1,2,3))"
)

// RoleFencePending 是 match 的挂起全集,在 PrepareRoleFreeze 的事务里跑(docs/design/horizontal-scale-logical-db.md §3.4)。
// 判据从目录原来的跨库守卫搬来:未知状态、NULL 一律阻塞,查询失败回错误,都不算通过。每一条都按这名角色走索引,只读还没了结的行。
// 此时已持有这名角色的副本行锁,新的匹配参与者排在后面。
//
// 票 state=1/2/3 即使墙钟过期也阻塞,只有 Match 自己提交 state=4 才释放,本域不按 TTL 猜终局。删角的例外见 removalPendingTicketSQL。
// 先 Cancel 后迟到 Join 的 state=0 空占位只有在全部业务字段为空时才放行。
// 成员和同意原件属于原账号,角色过户或删除前必须先解除,不能由新主补权。
// 切磋邀请:state=1 且没过期、未知状态、NULL 阻塞双方;过期的 PENDING 不能再接受,state=2 已交接到票和成局,state=3 已拒绝。
// 占用过期视为空闲,所以这里只看未过期的行。
func RoleFencePending(ctx context.Context, tx *sql.Tx, state *rfpb.RoleFenceState) (string, error) {
	player := state.PlayerId
	ticketQuery := "SELECT player_id FROM match_authority_ticket WHERE player_id=? AND " + matchentry.TicketOccupiedSQL
	settlementQuery := transferPendingSettlementSQL
	// 切磋邀请的双方各有一条 (角色, state, expires_ms) 索引,所以按发起方、被邀方各查一次;写成一条 OR 只用得上其中一条。
	const challengeQuery = " AND (state IS NULL OR state NOT IN (1,2,3,5) OR (state=1 AND (expires_ms IS NULL OR expires_ms>" + fenceNowMsSQL + "))) LIMIT 1 FOR UPDATE"
	if rolefence.IsRemovalToken(state.FreezeToken) {
		ticketQuery += " AND " + removalPendingTicketSQL
		settlementQuery = removalPendingSettlementSQL
	}
	for _, pending := range []struct {
		blocker string
		query   string
		args    []any
	}{
		{TicketBlocker, ticketQuery + " LIMIT 1 FOR UPDATE", []any{player}},
		{SettlementBlocker, settlementQuery + " LIMIT 1 FOR UPDATE", []any{player}},
		{"team_membership", "SELECT player_id FROM team_membership WHERE player_id=? AND (team_id IS NULL OR team_id<>0) LIMIT 1 FOR UPDATE", []any{player}},
		{"team_invite_index", "SELECT team_id FROM team_invite_index WHERE invitee_id=? AND (expires_ms IS NULL OR expires_ms>" + fenceNowMsSQL + ") LIMIT 1 FOR UPDATE", []any{player}},
		{"team_application_index", "SELECT team_id FROM team_application_index WHERE applicant_id=? AND (expires_ms IS NULL OR expires_ms>" + fenceNowMsSQL + ") LIMIT 1 FOR UPDATE", []any{player}},
		{"team_launch_role", "SELECT player_id FROM team_launch_role WHERE player_id=? AND " + openTeamLaunchRoleSQL + " LIMIT 1 FOR UPDATE", []any{player}},
		{"match_spectator", "SELECT player_id FROM match_spectator WHERE player_id=? AND (state IS NULL OR state<>5) LIMIT 1 FOR UPDATE", []any{player}},
		{"match_challenge_invitation", "SELECT challenge_id FROM match_challenge_invitation WHERE challenger_player_id=?" + challengeQuery, []any{player}},
		{"match_challenge_invitation", "SELECT challenge_id FROM match_challenge_invitation WHERE target_player_id=?" + challengeQuery, []any{player}},
		{"match_role_occupancy", "SELECT player_id FROM match_role_occupancy WHERE player_id=? AND (expires_ms IS NULL OR expires_ms>" + fenceNowMsSQL + ") LIMIT 1 FOR UPDATE", []any{player}},
	} {
		var found uint64
		err := tx.QueryRowContext(ctx, pending.query, pending.args...).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", err
		}
		return pending.blocker, nil
	}
	return "", nil
}
