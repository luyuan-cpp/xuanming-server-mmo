package inbox

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	inboxpb "proto/player_inbox"
)

// RolePurge 是收件箱的删角收尾清理(docs/design/account-deletion.md §6.2),在 PurgeRemovedRole 的事务里跑:调用方已持这名玩家的
// 护栏副本行锁、核过是墓碑。先终结他赠礼域与 Battle 结算域还没终结的条目(voidOpenItemsOfRemovedRole),再删他的流行;条目行去标识后留作永久收据;
// 运维审计 player_inbox_audit 保留,它的第 10–14 列是条目原件的副本,不依赖条目行。open_count 在流行上,随流行一起删,没有跨玩家的计数。
//
// 条目行是「这名玩家收过哪些请求」的永久收据(设计 §9.1)。删掉它,生产方在墓碑之后重投时入箱只能回「角色已删除」,凭此退款的
// 生产方(好友赠礼)就会把删角之前已送达的东西再退一次。所以只清个人内容:载荷、操作者、备注与原账号;唯一键
// (producer_kind, request_id)、seq、摘要与终态留着,入箱据此照常回 DUPLICATE(Store.resultForRemovedRole)。
// 与 match_rating_applied、guild_jianghu_grudge_applied 同一口径:按请求记「只入账一次」的收据不随删角删除。Match 在墓碑之后重投
// Battle 结算原件时也凭它答复(Store.resultForRemovedRole、lookupBattleForRemovedRole)。
// 这两个域之外的条目走到这里都已终结:删角的准备阶段被它们挡住(RolePending),冻结之后又进不来新条目。去标识不改 updated_ms,
// 对账按终结时刻取行,不会因为去标识把旧行重新读进窗口。
//
// 锁序照本库:副本 → 流行 → 条目 → 退款发件行(store.go 顶部、gift_refund.go),写按主键前缀 (shard, player_id),不经二级索引加锁。
// 墓碑之后入箱、消费、运维写入都在他的副本上被拒;不过护栏的只有提醒簿记(一条按 next_seq 比较的单行 UPDATE),行没了就影响 0 行。
// 重复调用幂等:第二次时这些条目已是终态,不会再记退款。
func RolePurge(ctx context.Context, tx *sql.Tx, player uint64) error {
	shard := RowShard(player)
	if err := voidOpenItemsOfRemovedRole(ctx, tx, shard, player); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+streamTable+" WHERE `shard` = ? AND `player_id` = ?", shard, player); err != nil {
		return fmt.Errorf("inbox: purge %s of removed player %d: %w", streamTable, player, err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE "+itemTable+" SET `payload` = ?, `operator_name` = '', `note` = '', `owner_account` = '' "+
		"WHERE `shard` = ? AND `player_id` = ?", []byte{}, shard, player); err != nil {
		return fmt.Errorf("inbox: de-identify %s of removed player %d: %w", itemTable, player, err)
	}
	return nil
}

// voidOpenItemsOfRemovedRole 在墓碑之后(不可逆)终结这名玩家赠礼域与 Battle 结算域里还在 PENDING 的条目,改 VOIDED、finalized_by = ROLE_REMOVAL:
//   - 赠礼到账:礼没送到,同一事务写退款发件行,原数退回送礼方(giftRefundOwedTx)。已投递、执行过只是确认丢了的到账也一样退:
//     外观随他的账号一起删除,不会和退款同时存在,不违反「结局未知不退款」要防的重复价值;
//   - 赠礼退款:退给他本人的灵石随账号作废,不再投;
//   - Battle 结算:Match 已提交的这一局他本人的结算,只改他自己的存档(battle.BattleSettlementData),随角色作废,不退给任何人。
//     执行过只是确认丢了的也一样:改过的存档随角色删除。Match 发件箱再查这条收据看到 VOIDED 就销账、不再投(match outcome_outbox.go)。
//
// 删角准备放行的正是这些条目(RolePending,removalVoidedItemSQL),这里是它们唯一的终点。必须排在去标识之前:赠礼退款要读到载荷。
// 普通读 + 按主键条件写:持着墓碑的副本行锁,别的写入都进不来。对账只核消费方终结的行,不读这些行。
func voidOpenItemsOfRemovedRole(ctx context.Context, tx *sql.Tx, shard uint32, player uint64) error {
	pending := uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING)
	rows, err := tx.QueryContext(ctx, "SELECT "+itemColumns+" FROM "+itemTable+
		" WHERE `shard` = ? AND `player_id` = ? AND "+removalVoidedItemSQL, shard, player)
	if err != nil {
		return fmt.Errorf("inbox: read open items of removed player %d: %w", player, err)
	}
	var open []*inboxpb.PlayerInboxItemRow
	for rows.Next() {
		row, err := scanItem(rows)
		if err != nil {
			rows.Close()
			return fmt.Errorf("inbox: scan open item of removed player %d: %w", player, err)
		}
		open = append(open, row)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("inbox: read open items of removed player %d: %w", player, err)
	}
	rows.Close()
	nowMs := uint64(time.Now().UnixMilli())
	for _, row := range open {
		if row.GetDomain() == uint32(inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT) {
			if err := giftRefundOwedTx(ctx, tx, row, giftRefundReasonRemoved, nowMs); err != nil {
				return err
			}
		}
		upd, err := tx.ExecContext(ctx, "UPDATE "+itemTable+" SET `state` = ?, `finalized_by` = ?, `updated_ms` = ? WHERE "+itemPK+" AND `state` = ?",
			uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED), uint32(inboxpb.PlayerInboxFinalizer_PLAYER_INBOX_FINALIZER_ROLE_REMOVAL),
			nowMs, shard, player, row.GetDomain(), row.GetSeq(), pending)
		if err != nil {
			return fmt.Errorf("inbox: void item of removed player %d domain=%d seq=%d: %w", player, row.GetDomain(), row.GetSeq(), err)
		}
		if err := requireOneRow(upd, "void item of removed role"); err != nil {
			return err
		}
	}
	return nil
}
