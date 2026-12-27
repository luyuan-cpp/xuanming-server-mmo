package data

// 灵脉分红的真库用例:定时入账、易主时的时钟、成员来领;另有结算对往周个人进度、涨没涨连胜各一条,以及两种日计数的读取。
// 夹具与跳过条件同 war_repo_test.go。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	pb "proto/guild"

	"guild/internal/war"
)

const (
	warTestLeyline uint32 = 1
	warTestHourMs  uint64 = 3_600_000
)

// 一小时一份,帮 24 份 / 周,人 12 份 / 周,本周个人战功满 15 才能领。
var warTestDividendRule = war.DividendRuleOf(nil)

// 灵脉与个人态的列清单同样是全部读路径共用的手写清单:往 proto 加字段却忘了同步,新列会永远读成零值。不连库。
func TestGuildWarRowColumnsCoverEveryProtoField(t *testing.T) {
	for _, tc := range []struct {
		row     proto.Message
		columns string
	}{
		{&pb.GuildWarLeylineRecord{}, guildWarLeylineColumns},
		{&pb.GuildWarPlayerStateRecord{}, "`player_id`," + guildWarPlayerStateColumns},
	} {
		fields := tc.row.ProtoReflect().Descriptor().Fields()
		want := make([]string, 0, fields.Len())
		for i := range fields.Len() {
			want = append(want, string(fields.Get(i).Name()))
		}
		assert.Equal(t, want, econSplitColumns(tc.columns))
	}
}

// warOwnLeyline 把一座灵脉判给 owner(0 = 无主),分红时钟停在 lastDividendAtMs。先要有灵脉行(warSeedLeylines)。
func warOwnLeyline(t *testing.T, f warFixture, leylineID uint32, owner, lastDividendAtMs uint64) {
	t.Helper()
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=?, last_dividend_at_ms=? WHERE zone_id=? AND leyline_id=?",
		owner, lastDividendAtMs, warTestZone, leylineID)
}

func warDividendClock(t *testing.T, f warFixture, leylineID uint32) uint64 {
	t.Helper()
	rows, err := f.war.ListLeylines(f.ctx, warTestZone)
	require.NoError(t, err)
	cur, _ := war.FindLeylineBasis(rows, leylineID, 0)
	require.NotNil(t, cur)
	return cur.GetLastDividendAtMs()
}

func warDividendPool(t *testing.T, f warFixture, guildID uint64, weekKey uint32) uint32 {
	t.Helper()
	prog, err := f.war.GetWeeklyProgress(f.ctx, guildID, weekKey)
	require.NoError(t, err)
	return prog.GetDividendPoolCount()
}

// 守满几个周期结几份:分红池和帮会资金一起加,时钟只推整周期。再结一次、别的帮来结、帮会解散之后来结,都不再给。
func TestAccrueLeylineDividend_PaysEachFullIntervalOnce(t *testing.T) {
	f := openWarFixture(t)
	warSeedLeylines(t, f)
	const tenMinutes = 600_000
	start := testNowMs - 2*warTestHourMs - tenMinutes
	warOwnLeyline(t, f, warTestLeyline, warTestTargetGuild, start)
	accrue := func(guildID, nowMs uint64) uint32 {
		t.Helper()
		shares, err := f.war.AccrueLeylineDividend(f.ctx, warTestZone, warTestLeyline, guildID, warTestWeekKey, warTestDividendRule, nowMs)
		require.NoError(t, err)
		return shares
	}

	assert.Equal(t, uint32(2), accrue(warTestTargetGuild, testNowMs))
	assert.Equal(t, start+2*warTestHourMs, warDividendClock(t, f, warTestLeyline), "不满一小时的零头留着")
	assert.Equal(t, uint32(2), warDividendPool(t, f, warTestTargetGuild, warTestWeekKey))
	assert.Equal(t, 2*war.DefaultDividendFundsPerShare, econFunds(t, f.econFixture, warTestTargetGuild))

	assert.Zero(t, accrue(warTestTargetGuild, testNowMs), "另一个副本晚一步:这一段已经算过")
	assert.Zero(t, accrue(warTestHunterGuild, testNowMs+warTestHourMs), "灵脉不是他们的")
	assert.Zero(t, econFunds(t, f.econFixture, warTestHunterGuild))
	assert.Equal(t, uint32(1), accrue(warTestTargetGuild, testNowMs+warTestHourMs-tenMinutes), "零头接着攒满就是下一份")

	_, err := f.repo.DisbandGuild(f.ctx, warTestTargetGuild, warTestTarget, testNowMs)
	require.NoError(t, err)
	assert.Zero(t, accrue(warTestTargetGuild, testNowMs+9*warTestHourMs))
}

// 一周的份数封顶之后时钟照样往前走:多出来的不攒,下一周从头一份一份地出。
func TestAccrueLeylineDividend_CapIsNotCarriedIntoNextWeek(t *testing.T) {
	f := openWarFixture(t)
	warSeedLeylines(t, f)
	start := testNowMs - 40*warTestHourMs
	warOwnLeyline(t, f, warTestLeyline, warTestTargetGuild, start)
	accrue := func(weekKey uint32, nowMs uint64) uint32 {
		t.Helper()
		shares, err := f.war.AccrueLeylineDividend(f.ctx, warTestZone, warTestLeyline, warTestTargetGuild, weekKey, warTestDividendRule, nowMs)
		require.NoError(t, err)
		return shares
	}

	assert.Equal(t, warTestDividendRule.GuildWeeklyCap, accrue(warTestWeekKey, testNowMs), "停服 40 小时一次补上,封顶 24 份")
	assert.Zero(t, accrue(warTestWeekKey, testNowMs+5*warTestHourMs), "这一周已经满了")
	assert.Equal(t, testNowMs+5*warTestHourMs, warDividendClock(t, f, warTestLeyline))
	assert.Equal(t, uint32(1), accrue(warTestWeekKey+1, testNowMs+6*warTestHourMs), "下一周第一个小时只有一份")
	assert.Equal(t, uint64(warTestDividendRule.GuildWeeklyCap+1)*war.DefaultDividendFundsPerShare, econFunds(t, f.econFixture, warTestTargetGuild))
}

func TestListDueDividendLeylines_OwnedAndOldestFirst(t *testing.T) {
	f := openWarFixture(t)
	warSeedLeylines(t, f)
	due := testNowMs - warTestHourMs
	list := func(limit int) (ids []uint32) {
		t.Helper()
		rows, err := f.war.ListDueDividendLeylines(f.ctx, due, limit)
		require.NoError(t, err)
		for _, r := range rows {
			ids = append(ids, r.GetLeylineId())
		}
		return ids
	}

	warOwnLeyline(t, f, 1, warTestTargetGuild, due)
	warOwnLeyline(t, f, 2, warTestHunterGuild, due-1)
	warOwnLeyline(t, f, 3, 0, due-warTestHourMs) // 无主的不结
	assert.Equal(t, []uint32{2, 1}, list(10))
	assert.Equal(t, []uint32{2}, list(1))
	warOwnLeyline(t, f, 2, warTestHunterGuild, due+1) // 还没守满
	assert.Equal(t, []uint32{1}, list(10))
}

// 合服不改写行上的区号:并进来的那个区的人和追杀令,在合服后的区里照样上名单、上榜、能接;别的区的还是看不见。
func TestWarZoneReads_CoverMergedZones(t *testing.T) {
	const source, other = warTestZone + 1, warTestZone + 2
	f := openWarFixture(t)
	for i, zone := range []uint32{warTestZone, source, other} {
		mustExec(t, f.ctx, f.db, "INSERT INTO guild_war_player_state (player_id,zone_id,streak_count,streak_distinct_count,open_challenge,updated_ms) VALUES (?,?,?,3,1,?)",
			8101+i, zone, 5+i, 10+i)
		b := warActiveSilverBounty()
		b.BountyId, b.ZoneId, b.TargetPlayerId, b.CreatedAtMs = uint64(8201+i), zone, uint64(8101+i), testNowMs-uint64(10-i)
		warSeedBounty(t, f, b)
	}
	check := func(want ...uint64) {
		t.Helper()
		var leaders, open, onBoard []uint64
		rows, err := f.war.ListStreakLeaders(f.ctx, warTestZone, 8)
		require.NoError(t, err)
		for _, row := range rows {
			leaders = append(leaders, row.GetPlayerId())
		}
		rows, err = f.war.ListOpenChallengePlayers(f.ctx, warTestZone, 24)
		require.NoError(t, err)
		for _, row := range rows {
			open = append(open, row.GetPlayerId())
		}
		board, err := f.war.ListActiveBounties(f.ctx, warTestZone, warTestHunterGuild, testNowMs)
		require.NoError(t, err)
		for _, b := range board {
			onBoard = append(onBoard, b.GetTargetPlayerId())
			assert.True(t, war.BountyHuntable(b, warTestZone, warTestHunterGuild, testNowMs), "bounty %d", b.GetBountyId())
		}
		assert.Equal(t, want, leaders)
		assert.Equal(t, want, open)
		assert.Equal(t, want, onBoard)
	}
	check(8101)
	bindMergedZones(t, f.repo, map[uint32]uint32{source: warTestZone})
	check(8102, 8101)
}

// 占领之后分红时钟从占领那一刻起算,不把上一个主人(或无主)的时间算给新主人;那段时间已经给原主人结过的,也不倒回去再算一遍。
func TestSettleWarBattle_CaptureRestartsTheDividendClock(t *testing.T) {
	f := openWarFixture(t)
	warSeedLeylines(t, f)
	capture := func(battleID, clockBefore uint64) uint64 {
		t.Helper()
		mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=?, banner_hp=1, shield_until_ms=0, last_dividend_at_ms=? WHERE zone_id=? AND leyline_id=?",
			warTestTargetGuild, clockBefore, warTestZone, warTestLeyline)
		d := war.ApplyBannerImpact(nil, testNowMs, warTestTargetGuild, 1, 0, warTestHunterGuild, false, false, true, true, false)
		require.True(t, d.CapturedByWinner)
		in := warPlainInput(battleID, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_LEYLINE_PVP, true)
		in.Record.LeylineId, in.BannerDelta = warTestLeyline, &d
		_, err := f.war.SettleWarBattle(f.ctx, in)
		require.NoError(t, err)
		return warDividendClock(t, f, warTestLeyline)
	}

	assert.Equal(t, testNowMs, capture(5601, testNowMs-20*warTestHourMs))
	assert.Equal(t, testNowMs+warTestHourMs, capture(5602, testNowMs+warTestHourMs), "这一局的结果晚到,时钟不倒退")

	// 没易主的一局不碰时钟。
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=?, banner_hp=500, shield_until_ms=0, last_dividend_at_ms=? WHERE zone_id=? AND leyline_id=?",
		warTestTargetGuild, testNowMs-1000, warTestZone, warTestLeyline)
	d := war.ApplyBannerImpact(nil, testNowMs, warTestTargetGuild, 500, 0, warTestHunterGuild, false, false, true, true, false)
	require.False(t, d.CapturedByWinner)
	in := warPlainInput(5603, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_LEYLINE_PVP, true)
	in.Record.LeylineId, in.BannerDelta = warTestLeyline, &d
	_, err := f.war.SettleWarBattle(f.ctx, in)
	require.NoError(t, err)
	assert.Equal(t, testNowMs-1000, warDividendClock(t, f, warTestLeyline))
}

// warSeedWeeklyState 写一名玩家某一周的个人进度:战功、领过的宝箱位、领过的分红份数。
func warSeedWeeklyState(t *testing.T, f warFixture, playerID uint64, weekKey uint32, merit uint64, milestoneMask, dividendClaimed uint32) {
	t.Helper()
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_war_player_state (player_id,zone_id,weekly_week_key,weekly_merit,milestone_claimed_mask,dividend_claimed_count,updated_ms) VALUES (?,?,?,?,?,?,?)",
		playerID, warTestZone, weekKey, merit, milestoneMask, dividendClaimed, testNowMs)
}

// 周日打完、周一才结算的一局:他这一周已经有的战功、宝箱位、已领分红原样留着,上周的战功不加进来,也不拿这周的数去排上周的功臣榜;
// 连胜不分周,照常涨。2026-12-25 之前这一局会把本周的三列清零、周键拨回上周,玩家能把本周的宝箱和分红再领一遍。
func TestSettleWarBattle_LateResultOfLastWeekKeepsThisWeeksProgress(t *testing.T) {
	f := openWarFixture(t)
	thisWeek := warTestWeekKey + 1
	warSeedWeeklyState(t, f, warTestHunter, thisWeek, 40, 0b1, 2)

	in := warPlainInput(5611, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true)
	in.PlayerCredits[0].MeritGain, in.AttackerMeritAdd = 18, 18
	_, err := f.war.SettleWarBattle(f.ctx, in)
	require.NoError(t, err)

	st, err := f.war.GetPlayerWarState(f.ctx, warTestHunter, warTestZone, thisWeek)
	require.NoError(t, err)
	assert.Equal(t, thisWeek, st.GetWeeklyWeekKey())
	assert.Equal(t, uint64(40), st.GetWeeklyMerit())
	assert.Equal(t, uint32(0b1), st.GetMilestoneClaimedMask())
	assert.Equal(t, uint32(2), st.GetDividendClaimedCount())
	assert.Equal(t, uint32(1), st.GetStreakCount())

	last, err := f.war.GetWeeklyProgress(f.ctx, warTestHunterGuild, warTestWeekKey)
	require.NoError(t, err)
	assert.Equal(t, uint64(18), last.GetGuildMerit(), "帮会战功算在打的那一周")
	assert.Zero(t, last.GetMvp1PlayerId())
}

// 先打完的一局后结算:后一局给的保护期和免战冷却不往回拨。那一局是平局,连胜没动、保护期也没动,别的局按它之前的状态算的照样要重算。
func TestSettleWarBattle_LateResultKeepsTheLongerProtection(t *testing.T) {
	f := openWarFixture(t)
	const road = pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD
	first := warPlainInput(5631, road, true)
	first.StateBases = []PlayerStateBasis{PlayerStateBasisOf(warTestHunter, nil, warTestWeekKey), PlayerStateBasisOf(warTestTarget, nil, warTestWeekKey)}
	_, err := f.war.SettleWarBattle(f.ctx, first)
	require.NoError(t, err, "第一次打帮战的人还没有个人态行,不算被别人改过")

	protect, peaceReady := testNowMs+30_000, testNowMs+90_000
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_player_state SET protect_until_ms=?, peace_ready_at_ms=?, updated_ms=? WHERE player_id=?",
		protect, peaceReady, testNowMs+20_000, warTestHunter)
	read := func() *pb.GuildWarPlayerStateRecord {
		t.Helper()
		states, err := f.war.PlayerWarStances(f.ctx, []uint64{warTestHunter})
		require.NoError(t, err)
		return states[warTestHunter]
	}
	before := PlayerStateBasisOf(warTestHunter, read(), warTestWeekKey)

	draw := warPlainInput(5632, road, false)
	draw.Record.Outcome = 3
	for i := range draw.PlayerCredits {
		draw.PlayerCredits[i].Won, draw.PlayerCredits[i].Draw = false, true
	}
	_, err = f.war.SettleWarBattle(f.ctx, draw)
	require.NoError(t, err)
	assert.Equal(t, protect, read().GetProtectUntilMs())
	st, err := f.war.GetPlayerWarState(f.ctx, warTestHunter, warTestZone, warTestWeekKey)
	require.NoError(t, err)
	assert.Equal(t, peaceReady, st.GetPeaceReadyAtMs())

	next := warPlainInput(5633, road, true)
	next.StateBases = []PlayerStateBasis{before}
	_, err = f.war.SettleWarBattle(f.ctx, next)
	require.ErrorIs(t, err, ErrWarSettleStale)
}

// 只有真的涨了连胜的人才报回来:重复打同一个人、打守旗阵都没涨。
func TestSettleWarBattle_ReportsOnlyStreaksThatGrew(t *testing.T) {
	f := openWarFixture(t)
	settle := func(battleID uint64, change func(*PlayerSettlementCredit)) map[uint64]uint32 {
		t.Helper()
		in := warPlainInput(battleID, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true)
		change(&in.PlayerCredits[0])
		out, err := f.war.SettleWarBattle(f.ctx, in)
		require.NoError(t, err)
		return out.GrownStreaks
	}

	assert.Equal(t, map[uint64]uint32{warTestHunter: 1}, settle(5621, func(*PlayerSettlementCredit) {}))
	assert.Empty(t, settle(5622, func(c *PlayerSettlementCredit) { c.RepeatOpponent = true }))
	assert.Empty(t, settle(5623, func(c *PlayerSettlementCredit) { c.ExcludedFromStreak = true }))
	assert.Equal(t, map[uint64]uint32{warTestHunter: 2}, settle(5624, func(*PlayerSettlementCredit) {}))
}

// 领分红:一次领到个人上限,银两一笔指令、帮贡同事务记账;领完再领、战功不够、请求跨过周一重置,都不发。
func TestClaimDividend_ClaimsUpToTheWeeklyCapOnce(t *testing.T) {
	f := openWarFixture(t)
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_war_weekly_progress (guild_id,week_key,guild_merit,dividend_pool_count,updated_ms) VALUES (?,?,0,14,?)",
		warTestHunterGuild, warTestWeekKey, testNowMs)
	warSeedWeeklyState(t, f, warTestHunter, warTestWeekKey, 15, 0, 0)
	warSeedWeeklyState(t, f, warTestHunter2, warTestWeekKey+1, 40, 0, 1)
	claim := func(playerID, opID uint64) (ClaimDividendResult, error) {
		return f.war.ClaimDividend(f.ctx, ClaimDividendInput{
			GuildID: warTestHunterGuild, PlayerID: playerID, ZoneID: warTestZone, WeekKey: warTestWeekKey, Rule: warTestDividendRule,
			SilverPerShare: war.DefaultDividendSilverPerShare, ContribPerShare: war.DefaultDividendContribPerShare,
			OpID: opID, BuildBundle: warSilverBundle, LeaseUntilMs: testNowMs + econLeaseMs, LeaseToken: opID, NowMs: testNowMs,
		})
	}

	res, err := claim(warTestHunter, 881001)
	require.NoError(t, err)
	assert.Equal(t, []uint32{12, 12, 14}, []uint32{res.SharesClaimed, res.ClaimedThisWeek, res.ProducedThisWeek})
	bundle, err := warSilverBundle(12 * war.DefaultDividendSilverPerShare)
	require.NoError(t, err)
	assert.Equal(t, bundle, econRecord(t, f.econFixture, 881001).GetPayload())
	_, balance, found := econContribution(t, f.econFixture, warTestHunterGuild, warTestHunter)
	require.True(t, found)
	assert.Equal(t, 12*war.DefaultDividendContribPerShare, balance)

	_, err = claim(warTestHunter, 881002)
	assert.ErrorIs(t, err, ErrWarDividendEmpty)
	_, err = claim(warTestHunter2, 881003)
	assert.ErrorIs(t, err, ErrWriteConflict, "他的个人进度已经是下一周的了")
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_player_state SET weekly_merit=14, dividend_claimed_count=0 WHERE player_id=?", warTestHunter)
	_, err = claim(warTestHunter, 881004)
	assert.ErrorIs(t, err, ErrWarMilestoneLocked)
	for _, opID := range []uint64{881002, 881003, 881004} {
		assert.False(t, econOpExists(t, f.econFixture, opID), "没领成的不留指令 %d", opID)
	}
}

// 今日领赏次数按玩家记,公费追杀令张数按帮会记,两种计数共用一张表;换了日子从 0 数。
func TestWarDailyCounts_ReadTheirOwnRow(t *testing.T) {
	f := openWarFixture(t)
	for _, row := range []struct {
		subject uint64
		kind    pb.GuildDailyCounterKind
		used    uint32
	}{
		{warTestHunter, pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT, 3},
		{warTestHunterGuild, pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_PUBLIC_BOUNTY, 2},
	} {
		mustExec(t, f.ctx, f.db,
			"INSERT INTO guild_daily_counter (player_id,counter_kind,ref_id,period_key,used_count,updated_ms) VALUES (?,?,1,?,?,?)",
			row.subject, int32(row.kind), econDayKey, row.used, testNowMs)
	}

	payouts, err := f.war.BountyPayoutsToday(f.ctx, warTestHunter, econDayKey)
	require.NoError(t, err)
	assert.Equal(t, uint32(3), payouts)
	posted, err := f.war.PublicBountiesToday(f.ctx, warTestHunterGuild, econDayKey)
	require.NoError(t, err)
	assert.Equal(t, uint32(2), posted)
	payouts, err = f.war.BountyPayoutsToday(f.ctx, warTestHunter, econDayKey+1)
	require.NoError(t, err)
	assert.Zero(t, payouts)
}
