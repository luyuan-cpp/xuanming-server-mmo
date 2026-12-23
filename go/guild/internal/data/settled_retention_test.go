package data

// 已结束对局的保留期(settled_retention.go):入口拒旧、去重行按期清、往周进度随新一周清。历练的整组清理见 trial_lobby_sql_test.go。
// 真库用例的夹具与跳过条件同 war_repo_test.go。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "proto/guild"
	"shared/workshard"
)

// 清理比入口晚:一条结果只要还过得了入口,它的去重行就一定还在。
func TestSettlementRecordOutlivesTheReplayWindow(t *testing.T) {
	assert.Greater(t, settledRowRetention, ResultReplayWindow)
	windowMs := uint64(ResultReplayWindow.Milliseconds())
	assert.False(t, ResultPastReplayWindow(testNowMs-windowMs, testNowMs), "正好到界还收")
	assert.True(t, ResultPastReplayWindow(testNowMs-windowMs-1, testNowMs))
	assert.False(t, ResultPastReplayWindow(testNowMs+60_000, testNowMs), "对局机的钟快一点")
	assert.False(t, ResultPastReplayWindow(0, testNowMs), "没带结束时刻的交给各自的校验")
}

// 两张去重表都只删满了保留期的,一轮每张至多删 limit 行。片号由真实写入路径写下:漏写的行全落在第 0 片。
func TestPurgeSettledRows_DeletesOnlyRowsPastRetention(t *testing.T) {
	f := openWarFixture(t)
	const settled uint64 = 5811
	_, err := f.war.SettleWarBattle(f.ctx, warPlainInput(settled, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true))
	require.NoError(t, err)
	applied, err := f.repo.RecordJianghuDuelResult(f.ctx, guildDuelEvent(settled, testNowMs))
	require.NoError(t, err)
	require.True(t, applied)

	retentionMs := uint64(settledRowRetention.Milliseconds())
	for id, endedMs := range map[uint64]uint64{5812: testNowMs - retentionMs, 5813: testNowMs - retentionMs - 1, 5814: testNowMs - retentionMs - 2} {
		warInsertBattle(t, f, id, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, 0, warTestHunterGuild, warTestTargetGuild, endedMs)
		mustExec(t, f.ctx, f.db, "INSERT INTO guild_jianghu_grudge_applied (battle_id,applied_ms,work_shard) VALUES (?,?,?)", id, endedMs, workshard.ShardOf(id))
	}
	for limit, wantDeleted := range []int{0, 2, 2, 0} { // 上限 0 不删;1 每张表一行;2、3 删剩下的
		deleted, err := f.war.PurgeSettledRows(f.ctx, testNowMs, limit)
		require.NoError(t, err)
		assert.Equal(t, wantDeleted, deleted, "limit=%d", limit)
	}
	for _, table := range settledRowTables {
		left, err := readIDColumn(f.ctx, f.db, "SELECT battle_id FROM "+table.name+" ORDER BY battle_id")
		require.NoError(t, err)
		assert.Equal(t, []uint64{settled, 5812}, left, table.name)
		var shard uint32
		require.NoError(t, f.db.QueryRowContext(f.ctx, "SELECT work_shard FROM "+table.name+" WHERE battle_id=?", settled).Scan(&shard))
		assert.EqualValues(t, workshard.ShardOf(settled), shard, table.name)
	}
}

// 新一周的行建出来时,本帮往周的行就删掉。首胜史记(week_key=0)一直留着,没有新一周的帮不动。
func TestWeeklyProgress_NewWeekDropsThisGuildsPastWeeks(t *testing.T) {
	f := openWarFixture(t)
	seed := func(guildID uint64, week uint32) {
		t.Helper()
		mustExec(t, f.ctx, f.db,
			"INSERT INTO guild_war_weekly_progress (guild_id,week_key,guild_merit,dividend_pool_count,mvp1_player_id,mvp1_merit,mvp2_player_id,mvp2_merit,first_win_player1_id,first_win_player2_id,first_win_at_ms,updated_ms) VALUES (?,?,0,0,0,0,0,0,0,0,0,?)",
			guildID, week, testNowMs)
	}
	weeks := func(guildID uint64) []uint64 {
		t.Helper()
		keys, err := readIDColumn(f.ctx, f.db, "SELECT week_key FROM guild_war_weekly_progress WHERE guild_id=? ORDER BY week_key", guildID)
		require.NoError(t, err)
		return keys
	}
	for _, week := range []uint32{0, warTestWeekKey - 2, warTestWeekKey - 1} {
		seed(warTestHunterGuild, week)
	}
	seed(warTestIssuerGuild, warTestWeekKey-1)

	_, err := f.war.SettleWarBattle(f.ctx, warPlainInput(5821, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true))
	require.NoError(t, err)
	assert.Equal(t, []uint64{0, uint64(warTestWeekKey)}, weeks(warTestHunterGuild))
	assert.Equal(t, []uint64{uint64(warTestWeekKey) - 1}, weeks(warTestIssuerGuild))
}
