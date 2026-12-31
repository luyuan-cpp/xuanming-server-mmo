//go:build integration

package logic

// 灵脉分红、姿态回包、连胜捷报与一键开战换座,走完整入口。夹具、运行方式与跳过条件同 war_start_integration_test.go。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"guild/internal/constants"
	"guild/internal/war"
	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/guild"
	"shared/gameday"
)

const warDividendHourMs uint64 = 3_600_000

// holdLeyline 把灵脉判给 owner,分红时钟停在 clockMs;旗只剩 1 点、没有护盾,下一场活人局攻方赢了就破旗。
func (e *warStartEnv) holdLeyline(t *testing.T, leylineID uint32, owner, clockMs uint64) {
	t.Helper()
	_, err := e.db.ExecContext(context.Background(),
		"UPDATE `guild_war_leyline` SET `owner_guild_id`=?, `banner_hp`=1, `shield_until_ms`=0, `last_dividend_at_ms`=? WHERE `zone_id`=? AND `leyline_id`=?",
		owner, clockMs, warStartZone, leylineID)
	require.NoError(t, err)
}

// requireDividends 断言某帮本周产出了这么多份分红,帮会资金也正好只加了这么多份。
func (e *warStartEnv) requireDividends(t *testing.T, guildID uint64, shares uint32) {
	t.Helper()
	ctx := context.Background()
	prog, err := e.logic.war.Repo.GetWeeklyProgress(ctx, guildID, e.logic.warWeekKey(time.UnixMilli(int64(e.nowMs))))
	require.NoError(t, err)
	require.Equal(t, shares, prog.GetDividendPoolCount(), "guild %d", guildID)
	var funds uint64
	require.NoError(t, e.db.QueryRowContext(ctx, "SELECT funds FROM guild WHERE guild_id=?", guildID).Scan(&funds))
	require.Equal(t, uint64(shares)*war.DefaultDividendFundsPerShare, funds, "guild %d", guildID)
}

// 后台每一轮把守满周期的灵脉都结一遍,还没满的不动;紧接着再跑一轮(另一个副本也在跑)没有新的可结。
func TestWarDividendIntegrationBackgroundAccrual(t *testing.T) {
	env := newWarStartEnv(t)
	env.holdLeyline(t, warStartLeylineBaxian, warStartThirdG, env.nowMs-2*warDividendHourMs)
	env.holdLeyline(t, warStartLeylineQinglan, warStartDefenderG, env.nowMs-warDividendHourMs+1)
	for range 2 {
		env.logic.accrueDueLeylineDividends(context.Background())
		env.requireDividends(t, warStartThirdG, 2)
		env.requireDividends(t, warStartDefenderG, 0)
	}
}

// 合服之后源区的灵脉没人看得见、也打不着:守满的几份照给,然后收回,之后不再出分红。目标区的灵脉不受影响。
func TestWarDividendIntegrationMergedZoneLeylineIsPaidThenReleased(t *testing.T) {
	const source uint32 = warStartZone + 1
	ctx := context.Background()
	env := newWarStartEnv(t)
	bindMergedZones(t, env.logic.repo, map[uint32]uint32{source: warStartZone})
	_, err := env.logic.war.Repo.EnsureZoneLeylines(ctx, source, env.nowMs)
	require.NoError(t, err)
	_, err = env.db.ExecContext(ctx, "UPDATE `guild_war_leyline` SET `owner_guild_id`=?, `last_dividend_at_ms`=? WHERE `zone_id`=? AND `leyline_id`=?",
		warStartThirdG, env.nowMs-2*warDividendHourMs, source, warStartLeylineBaxian)
	require.NoError(t, err)
	env.holdLeyline(t, warStartLeylineBaxian, warStartDefenderG, env.nowMs-warDividendHourMs)

	owner := func(zone uint32) (owner uint64) {
		t.Helper()
		require.NoError(t, env.db.QueryRowContext(ctx, "SELECT owner_guild_id FROM guild_war_leyline WHERE zone_id=? AND leyline_id=?",
			zone, warStartLeylineBaxian).Scan(&owner))
		return owner
	}
	env.logic.accrueDueLeylineDividends(ctx)
	env.requireDividends(t, warStartThirdG, 2)
	env.requireDividends(t, warStartDefenderG, 1)
	require.Zero(t, owner(source))
	require.Equal(t, warStartDefenderG, owner(warStartZone))
}

// 灵脉被打下来:原主人守满的几份先结给他,新主人从占领那一刻重新数。同一局里胜者涨到 5 连胜、又终结了对方的 3 连胜:
// 捷报报自己的 5,不把终结的赏银算进去。结果重投一遍,什么都不再变。
func TestWarDividendIntegrationFormerOwnerIsPaidBeforeTheCapture(t *testing.T) {
	env := newWarStartEnv(t)
	env.holdLeyline(t, warStartLeylineQinglan, warStartDefenderG, env.nowMs-3*warDividendHourMs-1)
	env.seedPlayerState(t, warStartAttacker, 0, 0, 4, env.nowMs-1000)
	env.seedPlayerState(t, warStartDefender, 0, 0, 3, env.nowMs-1000)
	ev := &kafkapb.BattleResultEvent{
		BattleId: 778899, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN, TotalRounds: 6, FinishedAtMs: env.nowMs,
		Teams: []*kafkapb.BattleResultTeam{
			{TeamIndex: 0, PlayerIds: []uint64{warStartAttacker}},
			{TeamIndex: 1, PlayerIds: []uint64{warStartDefender}},
		},
		ActivityContext: &battlepb.BattleActivityContext{
			Kind: battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_GUILD_WAR,
			GuildWar: &battlepb.GuildWarBattleContext{
				ZoneId: warStartZone, LeylineId: warStartLeylineQinglan,
				WarBattleKind:   uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_LEYLINE_PVP),
				AttackerGuildId: warStartAttackerG, DefenderGuildId: warStartDefenderG,
				AttackerPlayerIds: []uint64{warStartAttacker}, DefenderPlayerIds: []uint64{warStartDefender},
			},
		},
	}
	for range 2 {
		require.NoError(t, env.logic.SettleGuildWarResult(context.Background(), ev))
		env.requireDividends(t, warStartDefenderG, 3)
		var owner, clock uint64
		require.NoError(t, env.db.QueryRowContext(context.Background(),
			"SELECT owner_guild_id, last_dividend_at_ms FROM guild_war_leyline WHERE zone_id=? AND leyline_id=?",
			warStartZone, warStartLeylineQinglan).Scan(&owner, &clock))
		require.Equal(t, []uint64{warStartAttackerG, env.nowMs}, []uint64{owner, clock})

		require.Len(t, env.alerts.alerts, 2, "连胜捷报与灵脉易主各一条")
		streak := env.alerts.alerts[0]
		require.Equal(t, pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_STREAK_BOUNTY, streak.GetKind())
		require.Equal(t, warStartAttacker, streak.GetActorPlayerId())
		require.Equal(t, uint32(5), streak.GetStreakCount())
		require.Zero(t, streak.GetRewardSilver())
	}
}

// 总览、切姿态、领分红的回包,姿态和分红都是完整的一份:客户端拿到就整块替换,少填一项,面板上那一项就变成 0。
func TestWarDividendIntegrationRepliesCarryTheWholeView(t *testing.T) {
	env := newWarStartEnv(t)
	now := time.UnixMilli(int64(env.nowMs))
	weekKey, dayKey := gameday.WeekKey(now), gameday.DayKey(now)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := env.db.ExecContext(context.Background(), query, args...)
		require.NoError(t, err)
	}
	exec("INSERT INTO guild_war_weekly_progress (guild_id,week_key,guild_merit,dividend_pool_count,updated_ms) VALUES (?,?,0,5,?)", warStartAttackerG, weekKey, env.nowMs)
	exec("INSERT INTO guild_war_player_state (player_id,zone_id,weekly_week_key,weekly_merit,dividend_claimed_count,updated_ms) VALUES (?,?,?,20,2,?)",
		warStartAttacker, warStartZone, weekKey, env.nowMs)
	exec("INSERT INTO guild_daily_counter (player_id,counter_kind,ref_id,period_key,used_count,updated_ms) VALUES (?,?,1,?,3,?),(?,?,1,?,1,?)",
		warStartAttacker, int32(pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT), dayKey, env.nowMs,
		warStartAttackerG, int32(pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_PUBLIC_BOUNTY), dayKey, env.nowMs)

	overview, err := env.logic.GetGuildWarOverview(clientCtx(warStartAttacker), &pb.GetGuildWarOverviewRequest{})
	require.NoError(t, err)
	require.Nil(t, overview.GetErrorMessage())
	want := &pb.GuildWarDividendView{ClaimableCount: 3, ClaimedThisWeek: 2, WeeklyCap: 12, GuildProducedThisWeek: 5, GuildWeeklyCap: 24, MinPersonalMerit: 15}
	require.True(t, proto.Equal(want, overview.GetDividend()), "got %v", overview.GetDividend())
	require.Equal(t, uint32(1), overview.GetPublicBountyUsedToday())
	require.Greater(t, overview.GetNextWeeklyResetMs(), env.nowMs)
	require.Equal(t, uint32(3), overview.GetMyStance().GetMyBountyPayoutsToday())

	changed, err := env.logic.SetGuildWarStance(clientCtx(warStartAttacker), &pb.SetGuildWarStanceRequest{SetOpenChallenge: proto.Bool(true)})
	require.NoError(t, err)
	stance := proto.Clone(overview.GetMyStance()).(*pb.GuildWarStanceView)
	stance.OpenChallenge = true
	require.True(t, proto.Equal(stance, changed.GetMyStance()), "want %v, got %v", stance, changed.GetMyStance())

	claimed, err := env.logic.ClaimGuildWarDividend(clientCtx(warStartAttacker), &pb.ClaimGuildWarDividendRequest{})
	require.NoError(t, err)
	require.Nil(t, claimed.GetErrorMessage())
	require.Equal(t, uint32(3), claimed.GetClaimedCount())
	want.ClaimableCount, want.ClaimedThisWeek = 0, 5
	require.True(t, proto.Equal(want, claimed.GetDividend()), "got %v", claimed.GetDividend())
}

// 一键开战没有活人可打时去踢馆:此刻的金脉是自家的就换一座,三座都是自家的才说打不了。
func TestWarStartIntegrationQuickAutoSkipsOwnLeyline(t *testing.T) {
	env := newWarStartEnv(t)
	env.logic.onlineResolver = NewOnlineStatusResolver(env.rdb)
	gold, _ := war.GoldLeylineForHour(env.nowMs)
	env.setLeylineOwner(t, gold, warStartAttackerG)
	quickAuto := &pb.StartGuildWarBattleRequest{TargetKind: pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_QUICK_AUTO}

	gw := env.requireStarted(t, env.start(t, quickAuto))
	require.Equal(t, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_GARRISON_SIEGE), gw.GetWarBattleKind())
	require.NotZero(t, gw.GetLeylineId())
	require.NotEqual(t, gold, gw.GetLeylineId())

	for _, l := range war.AllLeylines {
		if l.ID != gold {
			env.setLeylineOwner(t, l.ID, warStartAttackerG)
		}
	}
	require.Equal(t, constants.ErrWarSameGuild, env.start(t, quickAuto).GetErrorMessage().GetId())
}
