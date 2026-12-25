package commerce

import (
	"context"
	"database/sql"
	"fmt"
)

// RolePurge 是 trade 的删角收尾清理(docs/design/account-deletion.md §6.2),在 PurgeRemovedRole 的事务里跑:调用方已持这名玩家的
// 护栏副本行锁、核过是墓碑。挂单、合同、资产指令与违约凭证是与交易对手共有的成交、对账与防欺诈记录,按 §6.2 保留。
//
//   - 收藏:只有按玩家的 COUNT,挂单上没有收藏数列,没有计数要改。收藏的写事务先锁同一行护栏副本、见墓碑就拒绝
//     (data.ListingRepo.InsertFavorite),注销前发出、迟到的请求也写不回来。
//   - 卖家信用档案:存着账号、最近的来源地址、常用设备与常用网段,整行删。
//   - 他作为买家写过的评价:抹掉账号、IP、设备与评语,订单号与评分留着,卖家的好评数要对得上。一单一条,越积越多,
//     所以每次只抹一批还没抹过的,没抹完回 true(rolefence.PurgeFunc)。
//
// 信用与评价的写者(SQLSellerCreditStore.Tx、合同结案)都先锁护栏行,看到墓碑就拒绝,清掉之后不会再写回来。
//
// trade_player_op_seq 不删:本模块的锁分析以「seq 行建出后永不删除」为前提(data/asset_op_repo.go「拆开之后为什么仍然正确」第 2 点),
// 由 TestSeqTableRowsAreNeverDeleted 扫源码守着。这一行只有计数,没有账号。
func RolePurge(ctx context.Context, tx *sql.Tx, player uint64) (bool, error) {
	if _, err := tx.ExecContext(ctx, "DELETE FROM trade_favorite WHERE `player_id` = ?", player); err != nil {
		return false, fmt.Errorf("purge trade_favorite of removed player %d: %w", player, err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM trade_seller_credit WHERE seller_player_id = ?", player); err != nil {
		return false, fmt.Errorf("purge trade_seller_credit of removed player %d: %w", player, err)
	}
	more, err := sqlSellerCreditTx{tx: tx}.ForgetBuyer(ctx, player, "")
	if err != nil {
		return false, fmt.Errorf("purge buyer identity in trade_seller_review of removed player %d: %w", player, err)
	}
	return more, nil
}
