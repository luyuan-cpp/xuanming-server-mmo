package data

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAssetTablesShape 钉住资产三表经 schemamigrate 建出来的**键与索引**(真库;GUILD_TEST_MYSQL_DSN 未设即 Skip)。
//
// 为什么要对着真库断言,而不是只看 proto:
//   - 索引名是 proto2mysql 按声明顺序发的 idx_<表>_<n>,**从 0 起**。设计正文多处把第三组写成
//     idx_guild_asset_op_3(90 清单 X-02),手写 SQL 若照抄 FORCE INDEX 或排障时照着找,名字就是错的。
//   - uk_guild_asset_op 是四列复合唯一键,它是"同一序号至多一条指令"的最后一道防线;
//     建表库若悄悄退化成单列或漏建,重复指令要到对账才会被发现(90 清单 part2 §1 末条要求核对)。
//   - go/shared/assetop 的 AllocateSeq 用 (player_id, stream, stream_epoch, status) 等值 + seq 排序去锁未决行,
//     idx_guild_asset_op_2 的列序与之逐列一致,那条加锁读才是"只扫未决行";列序错了它会退回去扫该玩家的全部历史指令。
//   - 已存在的表 schemamigrate **不会**补建普通索引(只告警),所以这三张表第一次建就必须是对的。
func TestAssetTablesShape(t *testing.T) {
	ctx, db, _ := openGuildIntegrationRepo(t)

	type indexShape struct {
		columns []string
		unique  bool
	}
	want := map[string]map[string]indexShape{
		"guild_player_op_seq": {
			"PRIMARY": {[]string{"player_id", "stream"}, true},
		},
		// idx_guild_asset_op_0 带 op_id 让到期扫描的 ORDER BY 走索引顺序,带 player_id 让分片条件在索引上判
		// (2026-11-11,缺口清单第 25 条)。主键带 player_id:表在 TiDB 上按它哈希分区,分区列必须在主键里(2026-12-18)。
		"guild_asset_op": {
			"PRIMARY":              {[]string{"op_id", "player_id"}, true},
			"uk_guild_asset_op":    {[]string{"player_id", "stream", "stream_epoch", "seq"}, true},
			"idx_guild_asset_op_0": {[]string{"status", "next_attempt_ms", "op_id", "player_id"}, false},
			"idx_guild_asset_op_1": {[]string{"guild_id", "op_id"}, false},
			"idx_guild_asset_op_2": {[]string{"player_id", "stream", "stream_epoch", "status", "seq"}, false},
		},
		"guild_daily_counter": {
			"PRIMARY":                   {[]string{"player_id", "counter_kind", "ref_id", "period_key"}, true},
			"idx_guild_daily_counter_0": {[]string{"period_key"}, false},
		},
		// 客户端幂等键的去重记录(2026-10-15):主键就是去重判据,(player_id, client_request_id) 必须是整个主键;
		// 清理按 created_ms 取候选。它是后加的表,schemamigrate 只会在建表时建这两个索引,第一次就必须对。
		"guild_client_request": {
			"PRIMARY":                    {[]string{"player_id", "client_request_id"}, true},
			"idx_guild_client_request_0": {[]string{"created_ms"}, false},
		},
		// 帮战待入账行(r2-gw#5 / #6):主键 (player_id, op_id) 既是挂起全集按玩家查的前缀,也是同一局同一人两笔的区分;
		// 循环按 created_ms 翻页。后加的表,第一次建就必须对。
		"guild_war_credit_owed": {
			"PRIMARY":                     {[]string{"player_id", "op_id"}, true},
			"idx_guild_war_credit_owed_0": {[]string{"created_ms"}, false},
		},
		// 帮徽买断待退款行(fair-monetization-v2-asset-seams.md §1.4):主键 (player_id, purchase_op_id) 是"一笔买断至多退一次"的
		// 幂等键,也是挂起判定按玩家查的前缀;循环按 created_ms 翻页。后加的表,第一次建就必须对。
		"guild_emblem_refund_owed": {
			"PRIMARY":                        {[]string{"player_id", "purchase_op_id"}, true},
			"idx_guild_emblem_refund_owed_0": {[]string{"created_ms"}, false},
		},
		// 追杀令(r2-gw#7):_4 给预扣指令终结按 escrow_op_id 定位,_3 给到期收尾与终态清理按到期时刻取候选(片号列打头,2026-12-22)。
		"guild_war_bounty": {
			"PRIMARY":                {[]string{"bounty_id"}, true},
			"idx_guild_war_bounty_0": {[]string{"target_player_id", "status"}, false},
			"idx_guild_war_bounty_1": {[]string{"issuer_guild_id", "status"}, false},
			"idx_guild_war_bounty_2": {[]string{"zone_id", "status", "expires_at_ms"}, false},
			"idx_guild_war_bounty_3": {[]string{"work_shard", "status", "expires_at_ms"}, false},
			"idx_guild_war_bounty_4": {[]string{"escrow_op_id"}, false},
		},
		// 战况总览的几份读(2026-12-22):宿敌一对帮会一行,两列帮会号各一条索引;战书两边各一条;连胜榜与挂牌名单各自排好序。
		"guild_war_rivalry": {
			"PRIMARY":                 {[]string{"guild_id_low", "guild_id_high"}, true},
			"idx_guild_war_rivalry_0": {[]string{"guild_id_low", "week_key"}, false},
			"idx_guild_war_rivalry_1": {[]string{"guild_id_high", "week_key"}, false},
		},
		"guild_war_feud": {
			"PRIMARY":              {[]string{"feud_id"}, true},
			"idx_guild_war_feud_0": {[]string{"issuer_guild_id", "status", "created_at_ms"}, false},
			"idx_guild_war_feud_1": {[]string{"target_guild_id", "status", "created_at_ms"}, false},
		},
		"guild_war_player_state": {
			"PRIMARY":                      {[]string{"player_id"}, true},
			"idx_guild_war_player_state_0": {[]string{"zone_id", "open_challenge", "updated_ms"}, false},
			"idx_guild_war_player_state_1": {[]string{"zone_id", "streak_count", "updated_ms"}, false},
		},
		// 按保留期清理的几张(2026-12-22):清理与到期收尾用的索引以片号列打头。
		"guild_war_battle": {
			"PRIMARY":                {[]string{"battle_id"}, true},
			"idx_guild_war_battle_0": {[]string{"attacker_guild_id", "finished_at_ms"}, false},
			"idx_guild_war_battle_1": {[]string{"defender_guild_id", "finished_at_ms"}, false},
			"idx_guild_war_battle_2": {[]string{"attacker_guild_id", "defender_guild_id", "finished_at_ms"}, false},
			"idx_guild_war_battle_3": {[]string{"work_shard", "finished_at_ms"}, false},
		},
		"guild_jianghu_grudge_applied": {
			"PRIMARY":                            {[]string{"battle_id"}, true},
			"idx_guild_jianghu_grudge_applied_0": {[]string{"work_shard", "applied_ms"}, false},
		},
		"guild_trial_lobby": {
			"PRIMARY":                 {[]string{"lobby_id"}, true},
			"idx_guild_trial_lobby_0": {[]string{"work_shard", "state", "due_ms"}, false},
		},
	}

	for table, wantIndexes := range want {
		rows, err := db.QueryContext(ctx,
			`SELECT INDEX_NAME, COLUMN_NAME, NON_UNIQUE FROM INFORMATION_SCHEMA.STATISTICS
			  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?
			  ORDER BY INDEX_NAME, SEQ_IN_INDEX`, table)
		require.NoError(t, err, table)
		got := map[string]indexShape{}
		for rows.Next() {
			var indexName, column string
			var nonUnique int
			require.NoError(t, rows.Scan(&indexName, &column, &nonUnique))
			shape := got[indexName]
			shape.columns = append(shape.columns, column)
			shape.unique = nonUnique == 0
			got[indexName] = shape
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())

		gotNames := make([]string, 0, len(got))
		for name := range got {
			gotNames = append(gotNames, name)
		}
		sort.Strings(gotNames)
		wantNames := make([]string, 0, len(wantIndexes))
		for name := range wantIndexes {
			wantNames = append(wantNames, name)
		}
		sort.Strings(wantNames)
		require.Equal(t, wantNames, gotNames, "%s 的索引集合", table)
		for name, shape := range wantIndexes {
			assert.Equal(t, shape.columns, got[name].columns, "%s.%s 的列序", table, name)
			assert.Equal(t, shape.unique, got[name].unique, "%s.%s 的唯一性", table, name)
		}
	}

	// 枚举列必须是整数列:业务 SQL 把生成常量当整数绑定;状态机的 CAS(WHERE status = ?)与索引 _0 / _2 都依赖它。
	for _, col := range []struct{ table, column string }{
		{"guild_asset_op", "kind"},
		{"guild_asset_op", "status"},
		{"guild_daily_counter", "counter_kind"},
	} {
		var dataType string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT DATA_TYPE FROM INFORMATION_SCHEMA.COLUMNS
			  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`,
			col.table, col.column).Scan(&dataType), "%s.%s", col.table, col.column)
		assert.Equal(t, "int", dataType, "%s.%s 应为整数列", col.table, col.column)
	}
}
