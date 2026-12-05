package inbox

import (
	"context"
	"database/sql"
	"fmt"
)

// RolePurge 是收件箱的删角收尾清理(docs/design/account-deletion.md §6.2),在 PurgeRemovedRole 的事务里跑:调用方已持这名玩家的
// 护栏副本行锁、核过是墓碑。删他的流行;条目行去标识后留作永久收据;运维审计 player_inbox_audit 保留,它的第 10–14 列是条目原件的副本,
// 不依赖条目行。open_count 在流行上,随流行一起删,没有跨玩家的计数。
//
// 条目行是「这名玩家收过哪些请求」的永久收据(设计 §9.1)。删掉它,生产方在墓碑之后重投时入箱只能回「角色已删除」,凭此退款的
// 生产方(好友赠礼)就会把删角之前已送达的东西再退一次。所以只清个人内容:载荷、操作者、备注与原账号;唯一键
// (producer_kind, request_id)、seq、摘要与终态留着,入箱据此照常回 DUPLICATE(Store.resultForRemovedRole)。
// 与 match_rating_applied、guild_jianghu_grudge_applied 同一口径:按请求记「只入账一次」的收据不随删角删除。
// 走到这里时条目都已终结:删角的准备阶段被未终结条目挡住(RolePending),冻结之后又进不来新条目;updated_ms 不改,
// 对账按终结时刻取行,不会因为去标识把旧行重新读进窗口。
//
// 锁序照本库:副本 → 流行 → 条目(store.go 顶部),写按主键前缀 (shard, player_id),不经二级索引加锁。墓碑之后入箱、消费、运维写入
// 都在他的副本上被拒;不过护栏的只有提醒簿记(一条按 next_seq 比较的单行 UPDATE),行没了就影响 0 行。重复调用幂等。
func RolePurge(ctx context.Context, tx *sql.Tx, player uint64) error {
	shard := RowShard(player)
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+streamTable+" WHERE `shard` = ? AND `player_id` = ?", shard, player); err != nil {
		return fmt.Errorf("inbox: purge %s of removed player %d: %w", streamTable, player, err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE "+itemTable+" SET `payload` = ?, `operator_name` = '', `note` = '', `owner_account` = '' "+
		"WHERE `shard` = ? AND `player_id` = ?", []byte{}, shard, player); err != nil {
		return fmt.Errorf("inbox: de-identify %s of removed player %d: %w", itemTable, player, err)
	}
	return nil
}
