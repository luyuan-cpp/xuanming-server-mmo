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

// 删角(删角令牌,含申请注销时的试探)放行已完赛、只等结算执行的这一局(docs/design/account-deletion.md §6.2):
//   - 票 state=3 且这一局有 COMPLETE 终局。只有 COMPLETE 提交把票置 3,与终局同一事务(completion.go commitBattleOutcomeLocked);
//   - 整队 launch 与成员行都是 4 且这一局有 COMPLETE 终局。只有成局 COMPLETE 之后的收尾把 launch 置 4(FinishTeamLaunchTx)。
//
// 这一局他本人的结算只改他自己的存档,冷静期他进不了游戏,结算永远执行不了,票就永远等不到 APPLIED 释放,整队也关不了。
// 墓碑之后各自看墓碑收尾、不互相等:收件箱作废他的条目(player_inbox RolePurge),match 收尾释放他的票(RoleFencePurge),
// 关单认他的墓碑(closeCompletedTeamLaunchOnce),发件箱查到作废或「角色已删除」就销账(outcome_outbox.go)。
// 还在打的局(票 1/2、launch 1/2/3)照旧挡住;过户(非删角令牌)照旧挡住:结算属于原主人,要先执行。NULL、未知状态一律挡住。
const (
	removalPendingTicketSQL = "(state IS NULL OR state<>3 OR NOT EXISTS (SELECT 1 FROM match_battle_completion c WHERE c.battle_id=match_authority_ticket.formation_id AND c.decision=1))"
	removalPendingLaunchSQL = "(r.state IS NULL OR r.state<>4 OR l.state IS NULL OR l.state<>4 OR NOT EXISTS (SELECT 1 FROM match_battle_completion c WHERE c.battle_id=l.battle_id AND c.decision=1))"
)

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
// 语句和判据从目录原来的跨库守卫原样搬来:未知状态、NULL 一律阻塞,查询失败回错误,都不算通过。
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
	launchQuery := "SELECT r.player_id FROM team_launch_role r LEFT JOIN team_launch l ON l.actor_id=r.actor_id AND l.request_high=r.request_high AND l.request_low=r.request_low WHERE r.player_id=? AND (r.state IS NULL OR r.state<>5 OR l.actor_id IS NULL OR l.state IS NULL OR l.state<>5)"
	settlementQuery := transferPendingSettlementSQL
	if rolefence.IsRemovalToken(state.FreezeToken) {
		ticketQuery += " AND " + removalPendingTicketSQL
		launchQuery += " AND " + removalPendingLaunchSQL
		settlementQuery = removalPendingSettlementSQL
	}
	for _, pending := range []struct {
		blocker string
		query   string
		args    []any
	}{
		{"match_authority_ticket", ticketQuery + " LIMIT 1 FOR UPDATE", []any{player}},
		{"match_battle_settlement_source", settlementQuery + " LIMIT 1 FOR UPDATE", []any{player}},
		{"team_membership", "SELECT player_id FROM team_membership WHERE player_id=? AND (team_id IS NULL OR team_id<>0) LIMIT 1 FOR UPDATE", []any{player}},
		{"team_invite_index", "SELECT team_id FROM team_invite_index WHERE invitee_id=? AND (expires_ms IS NULL OR expires_ms>" + fenceNowMsSQL + ") LIMIT 1 FOR UPDATE", []any{player}},
		{"team_application_index", "SELECT team_id FROM team_application_index WHERE applicant_id=? AND (expires_ms IS NULL OR expires_ms>" + fenceNowMsSQL + ") LIMIT 1 FOR UPDATE", []any{player}},
		{"team_launch_role", launchQuery + " LIMIT 1 FOR UPDATE", []any{player}},
		{"match_spectator", "SELECT player_id FROM match_spectator WHERE player_id=? AND (state IS NULL OR state<>5) LIMIT 1 FOR UPDATE", []any{player}},
		{"match_challenge_invitation", "SELECT challenge_id FROM match_challenge_invitation WHERE (challenger_player_id=? OR target_player_id=?) AND (state IS NULL OR state NOT IN (1,2,3,5) OR (state=1 AND (expires_ms IS NULL OR expires_ms>" + fenceNowMsSQL + "))) LIMIT 1 FOR UPDATE", []any{player, player}},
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
