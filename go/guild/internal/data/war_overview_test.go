package data

// 战况总览与野外点选用到的几份读:宿敌帮会、近期对局、约战战书、连胜榜与挂牌名单,按「本帮在这一列或那一列」「本区前几名」取数;
// 灵脉、附近玩家与追杀目标一次读一批。用例只验取得对不对、排得对不对;读多少行由索引保证,守卫见
// tools/scripts/check_sql_read_bounds_and_row_locks.py。
// 真库用例,夹具与跳过条件同 war_repo_test.go。

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	pb "proto/guild"

	"guild/internal/war"
)

// 一对帮会只有一行,两边都查得到;换了周从头数,上一周的迟到写既不加数也不把行拨回上一周。
func TestRivalry_OneRowPerPairStartsOverEachWeek(t *testing.T) {
	f := openWarFixture(t)
	thisWeek, nextWeek := warTestWeekKey, warTestWeekKey+1
	mark := func(g1, g2 uint64, week, clashes uint32, bounty bool) {
		t.Helper()
		require.NoError(t, f.repo.inTx(f.ctx, "test_mark_rivalry", func(ctx context.Context, tx *sql.Tx) error {
			return markRivalryTx(ctx, tx, g1, g2, week, clashes, bounty, testNowMs)
		}))
	}
	rivals := func(guildID uint64, week uint32) []uint64 {
		t.Helper()
		out, err := f.war.ListRivals(f.ctx, guildID, week)
		require.NoError(t, err)
		return out
	}

	for range war.RivalryClashThreshold - 1 {
		mark(warTestHunterGuild, warTestTargetGuild, thisWeek, 1, false)
	}
	assert.Empty(t, rivals(warTestHunterGuild, thisWeek), "还差一次")
	mark(warTestTargetGuild, warTestHunterGuild, thisWeek, 1, false) // 反方向也是同一行
	assert.Equal(t, []uint64{warTestTargetGuild}, rivals(warTestHunterGuild, thisWeek))
	assert.Equal(t, []uint64{warTestHunterGuild}, rivals(warTestTargetGuild, thisWeek))
	mark(warTestHunterGuild, warTestIssuerGuild, thisWeek, 0, true) // 互挂追杀直接成宿敌;本帮在这一行的另一列
	assert.ElementsMatch(t, []uint64{warTestTargetGuild, warTestIssuerGuild}, rivals(warTestHunterGuild, thisWeek))

	mark(warTestHunterGuild, warTestTargetGuild, nextWeek, 1, false)
	mark(warTestHunterGuild, warTestTargetGuild, thisWeek, 1, true) // 上一周的迟到写
	assert.Empty(t, rivals(warTestHunterGuild, nextWeek), "新的一周从头数")
	assert.Equal(t, []uint64{warTestIssuerGuild}, rivals(warTestHunterGuild, thisWeek), "没打下一周的那一对还停在这一周")

	var rows int
	var week, clashes, marked uint32
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		"SELECT COUNT(*),MAX(week_key),MAX(clash_count),MAX(bounty_marked) FROM guild_war_rivalry WHERE guild_id_low=? AND guild_id_high=?",
		warTestHunterGuild, warTestTargetGuild).Scan(&rows, &week, &clashes, &marked))
	assert.Equal(t, []uint32{1, nextWeek, 1, 0}, []uint32{uint32(rows), week, clashes, marked})
}

func TestListRecentBattles_NewestOfBothSides(t *testing.T) {
	f := openWarFixture(t)
	pvp := pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD
	warInsertBattle(t, f, 5701, pvp, 0, warTestHunterGuild, warTestTargetGuild, testNowMs-1000)
	warInsertBattle(t, f, 5702, pvp, 0, warTestTargetGuild, warTestHunterGuild, testNowMs-2000)
	warInsertBattle(t, f, 5703, pvp, 0, warTestIssuerGuild, warTestHunterGuild, testNowMs-3000)
	warInsertBattle(t, f, 5704, pvp, 0, warTestHunterGuild, warTestIssuerGuild, testNowMs-4000)
	warInsertBattle(t, f, 5705, pvp, 0, warTestIssuerGuild, warTestTargetGuild, testNowMs-500) // 与本帮无关

	for limit, want := range map[int][]uint64{3: {5701, 5702, 5703}, 30: {5701, 5702, 5703, 5704}} {
		battles, err := f.war.ListRecentBattles(f.ctx, warTestHunterGuild, limit)
		require.NoError(t, err)
		var got []uint64
		for _, b := range battles {
			got = append(got, b.GetBattleId())
		}
		assert.Equal(t, want, got, "limit=%d", limit)
	}
}

// 败局攻守两边都算,赢的、平的、太早的都不算。
func TestListLostBattles_BothSides(t *testing.T) {
	f := openWarFixture(t)
	pvp := pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD
	const attackerWon, defenderWon, draw = 1, 2, 3
	for _, b := range []struct {
		id, attacker, defender, finishedAtMs uint64
		outcome                              uint32
	}{
		{5801, warTestHunterGuild, warTestTargetGuild, testNowMs, defenderWon},
		{5802, warTestHunterGuild, warTestTargetGuild, testNowMs, attackerWon},
		{5803, warTestTargetGuild, warTestHunterGuild, testNowMs, attackerWon},
		{5804, warTestTargetGuild, warTestHunterGuild, testNowMs, draw},
		{5805, warTestTargetGuild, warTestHunterGuild, testNowMs - 1, attackerWon},
	} {
		warInsertBattle(t, f, b.id, pvp, 0, b.attacker, b.defender, b.finishedAtMs)
		mustExec(t, f.ctx, f.db, "UPDATE guild_war_battle SET outcome=?, summary_payload=? WHERE battle_id=?", b.outcome, fmt.Sprint(b.id), b.id)
	}
	lost, err := f.war.ListLostBattles(f.ctx, warTestHunterGuild, testNowMs)
	require.NoError(t, err)
	var got []string
	for _, b := range lost {
		got = append(got, string(b.GetSummaryPayload()))
	}
	assert.ElementsMatch(t, []string{"5801", "5803"}, got)
}

// 踢馆警报只给占领帮、60 秒一次;别帮的灵脉、无主灵脉都抢不到。
func TestClaimSiegeAlert_OwnerOnlyOncePerMinute(t *testing.T) {
	f := openWarFixture(t)
	warSeedLeylines(t, f)
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=?, banner_hp=? WHERE zone_id=? AND leyline_id=1", warTestTargetGuild, 620, warTestZone)
	for _, tc := range []struct {
		name      string
		leylineID uint32
		guildID   uint64
		nowMs     uint64
		want      bool
	}{
		{"在这座灵脉上挨打的不是占领帮", 1, warTestHunterGuild, testNowMs, false},
		{"无主灵脉", 2, warTestTargetGuild, testNowMs, false},
		{"第一局", 1, warTestTargetGuild, testNowMs, true},
		{"一分钟内又一局", 1, warTestTargetGuild, testNowMs + siegeAlertIntervalMs - 1, false},
		{"满一分钟", 1, warTestTargetGuild, testNowMs + siegeAlertIntervalMs, true},
	} {
		bannerHP, claimed, err := f.war.ClaimSiegeAlert(f.ctx, warTestZone, tc.leylineID, tc.guildID, tc.nowMs)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, claimed, tc.name)
		if tc.want {
			assert.Equal(t, uint32(620), bannerHP, tc.name)
		}
	}
}

// 切回和平:脱战冷却没到不行,人在主城立刻生效并摘掉挂牌。重新开战意,从那一刻起再算一轮冷却。
func TestUpsertPlayerStance_PeaceWaitsForTheCooldown(t *testing.T) {
	f := openWarFixture(t)
	mustExec(t, f.ctx, f.db, "INSERT INTO guild_war_player_state (player_id,zone_id,open_challenge,peace_ready_at_ms) VALUES (?,?,1,?)",
		warTestHunter, warTestZone, testNowMs+1000)
	set := func(peace, inSafeZone bool, nowMs uint64) (*pb.GuildWarPlayerStateRecord, error) {
		return f.war.UpsertPlayerStance(f.ctx, warTestHunter, warTestZone, warTestWeekKey, peace, false, inSafeZone, nowMs, 60)
	}
	_, err := set(true, false, testNowMs)
	require.ErrorIs(t, err, ErrWarPeaceCooldown)

	state, err := set(true, true, testNowMs)
	require.NoError(t, err)
	assert.EqualValues(t, 1, state.GetPeaceMode())
	assert.Zero(t, state.GetOpenChallenge())

	state, err = set(false, false, testNowMs)
	require.NoError(t, err)
	assert.EqualValues(t, testNowMs+60_000, state.GetPeaceReadyAtMs())
	_, err = set(true, false, testNowMs+60_000)
	require.NoError(t, err)
}

// 战书两边都查:本帮发的、发给本帮的。冷却只看本帮自己发的,而且只看冷却窗里的;被拒绝、没人应的不占冷却。
func TestFeudReadsCoverBothSides(t *testing.T) {
	f := openWarFixture(t)
	const day = uint64(86_400_000)
	cooldownMs := uint64(war.DefaultFeudCooldownSec) * 1000
	seed := func(feudID, issuer, target, createdAtMs uint64, status pb.GuildWarFeudStatus) {
		t.Helper()
		warSeedFeud(t, f, feudID, createdAtMs+7_200_000)
		mustExec(t, f.ctx, f.db, "UPDATE guild_war_feud SET issuer_guild_id=?,target_guild_id=?,created_at_ms=?,status=? WHERE feud_id=?",
			issuer, target, createdAtMs, uint32(status), feudID)
	}
	const finished = pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_FINISHED
	seed(66201, warTestHunterGuild, warTestTargetGuild, testNowMs-5*day, finished)
	seed(66202, warTestTargetGuild, warTestHunterGuild, testNowMs-3*day, finished)
	seed(66203, warTestHunterGuild, warTestIssuerGuild, testNowMs-1000, pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_DECLINED)

	for _, guildID := range []uint64{warTestHunterGuild, warTestTargetGuild} {
		last, err := f.war.GetLastFinishedFeud(f.ctx, guildID)
		require.NoError(t, err)
		assert.Equal(t, uint64(66202), last.GetFeudId(), "guild=%d", guildID)
	}
	cooldownEndsAt := func(nowMs uint64) uint64 {
		t.Helper()
		endsAt, err := f.war.FeudCooldownEndsAt(f.ctx, warTestHunterGuild, war.DefaultFeudCooldownSec, nowMs)
		require.NoError(t, err)
		return endsAt
	}
	assert.Zero(t, cooldownEndsAt(testNowMs), "打完的已出冷却窗,被拒绝的不占冷却")

	seed(66204, warTestHunterGuild, warTestTargetGuild, testNowMs, pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE)
	for _, pair := range [][2]uint64{{warTestHunterGuild, warTestTargetGuild}, {warTestTargetGuild, warTestHunterGuild}} {
		active, err := f.war.GetActiveFeudBetween(f.ctx, pair[0], pair[1], testNowMs)
		require.NoError(t, err)
		assert.Equal(t, uint64(66204), active.GetFeudId())
		open, _, err := f.war.GetActiveOrPendingFeud(f.ctx, pair[0], testNowMs)
		require.NoError(t, err)
		assert.Equal(t, uint64(66204), open.GetFeudId())
	}
	none, err := f.war.GetActiveFeudBetween(f.ctx, warTestHunterGuild, warTestIssuerGuild, testNowMs)
	require.NoError(t, err)
	assert.Nil(t, none, "在打的是另一对帮会")
	assert.Equal(t, testNowMs+cooldownMs, cooldownEndsAt(testNowMs+cooldownMs-1))
	assert.Zero(t, cooldownEndsAt(testNowMs+cooldownMs), "冷却到点")
}

// 连胜榜按连胜层数、再按最近出战排;挂牌名单按最近出战排。都只看本区。
func TestWarPlayerLists_OrderedWithinTheZone(t *testing.T) {
	f := openWarFixture(t)
	for i, row := range []struct {
		zone, streak, distinct, open uint32
		updated                      uint64
	}{
		{warTestZone, 3, 2, 1, 30}, // 8001
		{warTestZone, 5, 2, 0, 10}, // 8002
		{warTestZone, 5, 3, 1, 20}, // 8003
		{warTestZone, 9, 1, 0, 40}, // 8004 只赢过同一个人
		{warTestZone, 2, 2, 1, 50}, // 8005 连胜不够
		{warTestZone + 1, 9, 9, 1, 60},
	} {
		mustExec(t, f.ctx, f.db, "INSERT INTO guild_war_player_state (player_id,zone_id,streak_count,streak_distinct_count,open_challenge,updated_ms) VALUES (?,?,?,?,?,?)",
			8001+i, row.zone, row.streak, row.distinct, row.open, row.updated)
	}
	ids := func(players []*pb.GuildWarPlayerStateRecord, err error) []uint64 {
		t.Helper()
		require.NoError(t, err)
		var out []uint64
		for _, player := range players {
			out = append(out, player.GetPlayerId())
		}
		return out
	}
	assert.Equal(t, []uint64{8003, 8002, 8001}, ids(f.war.ListStreakLeaders(f.ctx, warTestZone, 8)))
	assert.Equal(t, []uint64{8003, 8002}, ids(f.war.ListStreakLeaders(f.ctx, warTestZone, 2)))
	assert.Equal(t, []uint64{8005, 8001, 8003}, ids(f.war.ListOpenChallengePlayers(f.ctx, warTestZone, 24)))
}

// 灵脉行只补建缺的那座:已有的行原样读回,归属、旗势、更新时间都不动。
func TestEnsureZoneLeylines_BuildsOnlyTheMissingRows(t *testing.T) {
	f := openWarFixture(t)
	warSeedLeylines(t, f)
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=?, banner_hp=? WHERE zone_id=? AND leyline_id=?", warTestTargetGuild, 260, warTestZone, 1)
	mustExec(t, f.ctx, f.db, "DELETE FROM guild_war_leyline WHERE zone_id=? AND leyline_id=?", warTestZone, 2)

	leylines, err := f.war.EnsureZoneLeylines(f.ctx, warTestZone, testNowMs+1000)
	require.NoError(t, err)
	require.Len(t, leylines, len(war.AllLeylines))
	kept, _ := war.FindLeylineBasis(leylines, 1, 0)
	assert.Equal(t, []uint64{warTestTargetGuild, 260, testNowMs}, []uint64{kept.GetOwnerGuildId(), uint64(kept.GetBannerHp()), kept.GetUpdatedMs()})
	rebuilt, _ := war.FindLeylineBasis(leylines, 2, 0)
	assert.Equal(t, testNowMs+1000, rebuilt.GetUpdatedMs())
}

// 一次读一批玩家:各归各的,没有个人态、没有生效中的追杀令、没入帮的不在结果里。
func TestWarBatchReads_KeyedByPlayer(t *testing.T) {
	f := openWarFixture(t)
	mustExec(t, f.ctx, f.db, "INSERT INTO guild_war_player_state (player_id,zone_id,peace_mode,open_challenge,protect_until_ms,streak_count,streak_distinct_count,streak_last_opponent_id) VALUES (?,?,1,1,?,4,2,?)",
		warTestTarget, warTestZone, testNowMs+10_000, warTestHunter)
	warSeedBounty(t, f, warActiveSilverBounty())
	expired := warActiveSilverBounty()
	expired.BountyId, expired.TargetPlayerId, expired.ExpiresAtMs = warTestBounty+1, warTestHunter, testNowMs
	warSeedBounty(t, f, expired)
	const stranger = uint64(9999)
	asked := []uint64{warTestTarget, warTestHunter, stranger}

	stances, err := f.war.PlayerWarStances(f.ctx, asked)
	require.NoError(t, err)
	require.Len(t, stances, 1)
	assert.True(t, proto.Equal(&pb.GuildWarPlayerStateRecord{
		PlayerId: warTestTarget, PeaceMode: 1, OpenChallenge: 1, ProtectUntilMs: testNowMs + 10_000,
		StreakCount: 4, StreakDistinctCount: 2, StreakLastOpponentId: warTestHunter,
	}, stances[warTestTarget]), "%v", stances[warTestTarget])

	bounties, err := f.war.ActiveBountiesByTargets(f.ctx, asked, testNowMs)
	require.NoError(t, err)
	require.Len(t, bounties, 1, "到期的单不算")
	assert.Equal(t, warTestBounty, bounties[warTestTarget].GetBountyId())

	targetGuildName, hunterGuildName := fmt.Sprintf("manage-guild-%d", warTestTargetGuild), fmt.Sprintf("manage-guild-%d", warTestHunterGuild)
	guilds, err := f.repo.GuildsOfPlayers(f.ctx, asked)
	require.NoError(t, err)
	assert.Equal(t, map[uint64]PlayerGuild{
		warTestTarget: {GuildID: warTestTargetGuild, Name: targetGuildName, ZoneID: warTestZone},
		warTestHunter: {GuildID: warTestHunterGuild, Name: hunterGuildName, ZoneID: warTestZone},
	}, guilds)

	// 1..150 都不是帮会号,排在真帮会前面:分块查,第二块里的也要查得到。重复的号与 0 不影响结果。
	guildIDs := []uint64{warTestTargetGuild, 0, warTestHunterGuild, warTestTargetGuild}
	for id := range uint64(150) {
		guildIDs = append(guildIDs, id+1)
	}
	names, err := f.repo.GuildNames(f.ctx, guildIDs)
	require.NoError(t, err)
	assert.Equal(t, map[uint64]string{warTestTargetGuild: targetGuildName, warTestHunterGuild: hunterGuildName}, names)
}
