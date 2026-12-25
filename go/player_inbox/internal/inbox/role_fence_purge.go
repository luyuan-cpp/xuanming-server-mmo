package inbox

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	inboxpb "proto/player_inbox"
	"shared/rolefence"
)

// rolePurgeItemsPerBatch:作废一条条目最多 2 条语句(改终态、记退款)。
const rolePurgeItemsPerBatch = rolefence.PurgeBatchStatements / 2

// RolePurge 是收件箱的删角收尾清理(docs/design/account-deletion.md §6.2),在 PurgeRemovedRole 的事务里跑:调用方已持这名玩家的
// 护栏副本行锁、核过是墓碑。先删他的流行,再终结他赠礼域与 Battle 结算域还没终结的条目(voidOpenItemsOfRemovedRole);条目行去标识后留作永久收据;
// 运维审计 player_inbox_audit 保留,它的第 10–14 列是条目原件的副本,不依赖条目行。open_count 在流行上,随流行一起删,没有跨玩家的计数。
//
// 条目行是「这名玩家收过哪些请求」的永久收据(设计 §9.1)。删掉它,生产方在墓碑之后重投时入箱只能回「角色已删除」,凭此退款的
// 生产方(好友赠礼)就会把删角之前已送达的东西再退一次。所以只清个人内容:载荷、操作者、备注与原账号;唯一键
// (producer_kind, request_id)、seq、摘要与终态留着,入箱据此照常回 DUPLICATE(Store.resultForRemovedRole)。
// 与 match_rating_applied、guild_jianghu_grudge_applied 同一口径:按请求记「只入账一次」的收据不随删角删除。Match 在墓碑之后重投
// Battle 结算原件时也凭它答复(Store.resultForRemovedRole、lookupBattleForRemovedRole)。
// 这两个域之外的条目走到这里都已终结:删角的准备阶段被它们挡住(RolePending),冻结之后又进不来新条目。去标识不改 updated_ms:
// 它是终结时刻,整库回档时按它圈受影响的玩家(runbook §9),改了会把旧行圈进来。
//
// 收据永久留着,玩得越久越多,所以每次只清一批,没清完回 true(rolefence.PurgeFunc):先分批作废,全作废完才分批去标识(退款要读载荷);
// 去标识只挑还有个人内容的行,清过的不再选中。流行在第一批就删,之后没有人再读他的流。
//
// 锁序照本库:副本 → 流行 → 条目 → 退款发件行(store.go 顶部、gift_refund.go),写按主键前缀 (shard, player_id),不经二级索引加锁。
// 墓碑之后入箱、消费、运维写入都在他的副本上被拒。会写他的流行、条目行又不过护栏的只有两种:
//   - 提醒簿记:一条按 next_seq 比较的单行 UPDATE,行没了就影响 0 行;
//   - 终态载荷置空(ClearTerminalPayloads):一条语句写许多玩家的终态行,和去标识那条同时写到他的几行时可能互等。
//     数据库会让其中一方失败回滚:这里由协调者下一轮重跑这一批,置空下一轮接着清;两边写的都是清空载荷,先后不影响结果。
//
// 重复调用幂等:第二次时这些条目已是终态,不会再记退款。
func RolePurge(ctx context.Context, tx *sql.Tx, player uint64) (bool, error) {
	shard := RowShard(player)
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+streamTable+" WHERE `shard` = ? AND `player_id` = ?", shard, player); err != nil {
		return false, fmt.Errorf("inbox: purge %s of removed player %d: %w", streamTable, player, err)
	}
	if more, err := voidOpenItemsOfRemovedRole(ctx, tx, shard, player); err != nil || more {
		return more, err
	}
	res, err := tx.ExecContext(ctx, "UPDATE "+itemTable+" SET `payload` = ?, `operator_name` = '', `note` = '', `owner_account` = '' "+
		"WHERE `shard` = ? AND `player_id` = ? AND (`payload` <> '' OR `operator_name` <> '' OR `note` <> '' OR `owner_account` <> '') LIMIT ?",
		[]byte{}, shard, player, rolefence.PurgeBatchRows)
	if err != nil {
		return false, fmt.Errorf("inbox: de-identify %s of removed player %d: %w", itemTable, player, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("inbox: de-identify %s of removed player %d: rows affected: %w", itemTable, player, err)
	}
	return n == rolefence.PurgeBatchRows, nil
}

// voidOpenItemsOfRemovedRole 在墓碑之后(不可逆)终结这名玩家赠礼域与 Battle 结算域里还在 PENDING 的条目,改 VOIDED、finalized_by = ROLE_REMOVAL:
//   - 赠礼到账:礼没送到,同一事务写退款发件行,原数退回送礼方(giftRefundOwedTx)。已投递、执行过只是确认丢了的到账也一样退:
//     外观随他的账号一起删除,不会和退款同时存在,不违反「结局未知不退款」要防的重复价值;
//   - 赠礼退款:退给他本人的灵石随账号作废,不再投;
//   - 赠礼撤回(渠道拒付,到账已收下之后才会投):要收回的外观随他的账号一起删除,不退款;
//   - Battle 结算:Match 已提交的这一局他本人的结算,只改他自己的存档(battle.BattleSettlementData),随角色作废,不退给任何人。
//     执行过只是确认丢了的也一样:改过的存档随角色删除。Match 发件箱再查这条收据看到 VOIDED 就销账、不再投(match outcome_outbox.go)。
//
// 删角准备放行的正是这些条目(RolePending,removalVoidedItemSQL),这里是它们唯一的终点。必须排在去标识之前:赠礼退款要读到载荷。
// 普通读 + 按主键条件写:持着墓碑的副本行锁,别的事务写不到这些还没终结的条目。
// 一次终结一批,回还有没有剩;每条的作废和它的退款总在同一个事务里。
func voidOpenItemsOfRemovedRole(ctx context.Context, tx *sql.Tx, shard uint32, player uint64) (bool, error) {
	pending := uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING)
	rows, err := tx.QueryContext(ctx, "SELECT "+itemColumns+" FROM "+itemTable+forceStateIndex+
		" WHERE `shard` = ? AND `player_id` = ? AND "+removalVoidedItemSQL+" LIMIT ?", shard, player, rolePurgeItemsPerBatch)
	if err != nil {
		return false, fmt.Errorf("inbox: read open items of removed player %d: %w", player, err)
	}
	var open []*inboxpb.PlayerInboxItemRow
	for rows.Next() {
		row, err := scanItem(rows)
		if err != nil {
			rows.Close()
			return false, fmt.Errorf("inbox: scan open item of removed player %d: %w", player, err)
		}
		open = append(open, row)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return false, fmt.Errorf("inbox: read open items of removed player %d: %w", player, err)
	}
	rows.Close()
	nowMs := uint64(time.Now().UnixMilli())
	for _, row := range open {
		upd, err := tx.ExecContext(ctx, "UPDATE "+itemTable+" SET `state` = ?, `finalized_by` = ?, `updated_ms` = ? WHERE "+itemPK+" AND `state` = ?",
			uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED), uint32(inboxpb.PlayerInboxFinalizer_PLAYER_INBOX_FINALIZER_ROLE_REMOVAL),
			nowMs, shard, player, row.GetDomain(), row.GetSeq(), pending)
		if err != nil {
			return false, fmt.Errorf("inbox: void item of removed player %d domain=%d seq=%d: %w", player, row.GetDomain(), row.GetSeq(), err)
		}
		if err := requireOneRow(upd, "void item of removed role"); err != nil {
			return false, err
		}
		// 退款发件行排在条目之后,和 Ack 终结同一锁序(本文件顶部、gift_refund.go)。
		if row.GetDomain() == uint32(inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT) {
			if err := giftRefundOwedTx(ctx, tx, row, giftRefundReasonRemoved, nowMs); err != nil {
				return false, err
			}
		}
	}
	return len(open) == rolePurgeItemsPerBatch, nil
}
