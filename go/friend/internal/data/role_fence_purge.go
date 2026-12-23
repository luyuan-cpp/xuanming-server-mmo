package data

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"shared/rolefence"
)

// 下面几条清单都是普通读,不加锁:墓碑之后没有人能给他新增关系行(涉及他的写事务都先锁他的护栏副本,见 lockRolePrefix),
// 读到的就是还没清的。每条最多读一批。

// rolePurgeFriendsSQL 读他的好友(两个方向的边),按 player_id 升序:对端的容量行由此按守卫的同一全序取锁。
const rolePurgeFriendsSQL = "SELECT friend_player_id AS peer FROM friend WHERE player_id = ?" +
	" UNION SELECT player_id AS peer FROM friend WHERE friend_player_id = ? ORDER BY peer LIMIT ?"

// rolePurgeFriendsPerBatch:一名好友 5 条语句(点锁容量行、删两个方向的边、双方各减一次好友数)。
const rolePurgeFriendsPerBatch = rolefence.PurgeBatchStatements / 5

// rolePurgeRelations 是不动好友数的两张关系表:list 读他在任一侧的行的完整主键,remove 按完整主键点删。
var rolePurgeRelations = []struct{ table, list, remove string }{
	{"friend_request",
		"SELECT from_player_id, to_player_id FROM friend_request WHERE from_player_id = ?" +
			" UNION ALL SELECT from_player_id, to_player_id FROM friend_request WHERE to_player_id = ? LIMIT ?",
		"DELETE FROM friend_request WHERE from_player_id = ? AND to_player_id = ?"},
	{"friend_block",
		"SELECT player_id, blocked_player_id FROM friend_block WHERE player_id = ?" +
			" UNION ALL SELECT player_id, blocked_player_id FROM friend_block WHERE blocked_player_id = ? LIMIT ?",
		unblockSQL},
}

// RolePurge 是 friend 的删角收尾清理(docs/design/account-deletion.md §6.2),在 PurgeRemovedRole 的事务里跑:调用方已持这名玩家的
// 护栏副本行锁、核过是墓碑。删 friend、friend_request、friend_block 里他在任一侧的行与他的 friend_capacity;对端因好友边被删
// 少掉的好友数在同一事务里减掉,与删好友、拉黑共用 deleteFriendEdges(按 RowsAffected 减,顺带刷新 created_ms)。
// 几百名好友就要上千条语句,拉黑他的人更没有上限,所以每次只清一张表的一批,清过就回 true(rolefence.PurgeFunc);他的容量行最后删。
//
// 锁序照写路径:副本 → 容量行(他与这一批好友,按 player_id 升序逐行主键点锁)→ 关系行,写一律完整主键点操作
// (friend_repo.go 顶部锁序说明 (2)(4)(6))。先点锁容量行,deleteFriendEdges 里带 friend_count > 0 的 UPDATE 才不会在 TiDB 上
// 与别人的守卫点锁各持一半;缺行不加锁,那条 UPDATE 也影响 0 行。
// 申请和拉黑没有计数列要改(上限都是锁内 COUNT),不锁对端的容量行:涉及他的前台写事务都先锁他的副本,排在我们后面;
// 对端也正好在删角时,两边按同一主键序删,不会互等。缓存不用失效:列表读一律回源,提交后也没有挂点。
func RolePurge(ctx context.Context, tx *sql.Tx, player uint64) (bool, error) {
	friends, err := rolePurgeFriends(ctx, tx, player)
	if err != nil {
		return false, err
	}
	guards := append([]uint64{player}, friends...)
	slices.Sort(guards)
	for _, id := range slices.Compact(guards) {
		if _, err := lockRowExists(ctx, tx, lockCapacityRowSQL, id); err != nil {
			return false, fmt.Errorf("lock friend capacity row %d: %w", id, err)
		}
	}
	nowMs := time.Now().UnixMilli()
	for _, friend := range friends {
		if _, err := deleteFriendEdges(ctx, tx, player, friend, nowMs); err != nil {
			return false, err
		}
	}
	if len(friends) > 0 {
		return true, nil
	}
	for _, relation := range rolePurgeRelations {
		pairs, err := rolePurgePairs(ctx, tx, relation.list, player)
		if err != nil {
			return false, fmt.Errorf("list %s of removed player %d: %w", relation.table, player, err)
		}
		for _, pair := range pairs {
			if _, err := tx.ExecContext(ctx, relation.remove, pair[0], pair[1]); err != nil {
				return false, fmt.Errorf("purge %s %d->%d: %w", relation.table, pair[0], pair[1], err)
			}
		}
		if len(pairs) > 0 {
			return true, nil
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM friend_capacity WHERE player_id = ?", player); err != nil {
		return false, fmt.Errorf("purge friend capacity %d: %w", player, err)
	}
	return false, nil
}

// rolePurgeFriends 读出一批好友,player_id 升序、不重复。
func rolePurgeFriends(ctx context.Context, tx *sql.Tx, player uint64) ([]uint64, error) {
	rows, err := tx.QueryContext(ctx, rolePurgeFriendsSQL, player, player, rolePurgeFriendsPerBatch)
	if err != nil {
		return nil, fmt.Errorf("list friends of removed player %d: %w", player, err)
	}
	defer rows.Close()
	var friends []uint64
	for rows.Next() {
		var friend uint64
		if err := rows.Scan(&friend); err != nil {
			return nil, fmt.Errorf("scan friend of removed player %d: %w", player, err)
		}
		friends = append(friends, friend)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate friends of removed player %d: %w", player, err)
	}
	return friends, nil
}

// rolePurgePairs 按 list 读出一批关系行的完整主键,升序。
func rolePurgePairs(ctx context.Context, tx *sql.Tx, list string, player uint64) ([][2]uint64, error) {
	rows, err := tx.QueryContext(ctx, list, player, player, rolefence.PurgeBatchStatements)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pairs [][2]uint64
	for rows.Next() {
		var pair [2]uint64
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			return nil, err
		}
		pairs = append(pairs, pair)
	}
	slices.SortFunc(pairs, func(a, b [2]uint64) int { return slices.Compare(a[:], b[:]) })
	return pairs, rows.Err()
}
