package data

// 帮战银两每人每周额度的真库用例(docs/planning/guild-play-v2-implementation-plan.md「帮战银两每周额度」)。怎么切全额段与折减段在
// war/rules_test.go TestWeeklySilverRuleCredit 里纯函数覆盖,这里只验结算事务:按快照算实发、锁住个人态复核、记回已用数,
// 以及被扣下的数进大事记快照。夹具与连库条件同 war_repo_test.go。

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	assetpb "proto/common/asset"
	rollbackpb "proto/common/rollback"
	pb "proto/guild"

	"guild/internal/war"
)

// warWithSilverAllowance 按 playerIDs 此刻的个人态给 in 填好快照;被扣下的数原样编进大事记快照,断言时解回来。
func warWithSilverAllowance(t *testing.T, f warFixture, in SettleWarBattleInput, playerIDs ...uint64) SettleWarBattleInput {
	t.Helper()
	states, err := f.war.PlayerWarStances(f.ctx, playerIDs)
	require.NoError(t, err)
	in.StateBases = nil
	for _, id := range playerIDs {
		in.StateBases = append(in.StateBases, PlayerStateBasisOf(id, states[id], in.WeekKey))
	}
	in.SummaryWithSilverOverCap = func(overCap map[uint64]uint64) ([]byte, error) { return json.Marshal(overCap) }
	return in
}

func warSeedWeeklySilver(t *testing.T, f warFixture, playerID uint64, weekKey uint32, silver uint64) {
	t.Helper()
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_war_player_state (player_id,zone_id,weekly_week_key,weekly_silver,updated_ms) VALUES (?,?,?,?,?) ON DUPLICATE KEY UPDATE weekly_week_key=VALUES(weekly_week_key), weekly_silver=VALUES(weekly_silver)",
		playerID, warTestZone, weekKey, silver, testNowMs)
}

// warWeeklySilver 读一个人行上记的周键与已用银两(原值,不按周归零)。
func warWeeklySilver(t *testing.T, f warFixture, playerID uint64) (weekKey uint32, silver uint64) {
	t.Helper()
	states, err := f.war.PlayerWarStances(f.ctx, []uint64{playerID})
	require.NoError(t, err)
	return states[playerID].GetWeeklyWeekKey(), states[playerID].GetWeeklySilver()
}

// warOpAmount 是一条指令里的银两;没有这条指令回 0。
func warOpAmount(t *testing.T, f warFixture, opID uint64) uint64 {
	t.Helper()
	if !econOpExists(t, f.econFixture, opID) {
		return 0
	}
	var bundle assetpb.AssetBundle
	require.NoError(t, proto.Unmarshal(econRecord(t, f.econFixture, opID).GetPayload(), &bundle))
	require.Len(t, bundle.GetCurrencies(), 1)
	return bundle.GetCurrencies()[0].GetAmount()
}

func warSilverOverCap(t *testing.T, f warFixture, battleID uint64) map[uint64]uint64 {
	t.Helper()
	rec, err := f.war.GetWarBattle(f.ctx, battleID)
	require.NoError(t, err)
	overCap := map[uint64]uint64{}
	require.NoError(t, json.Unmarshal(rec.GetSummaryPayload(), &overCap))
	return overCap
}

// 已用数按这一局打完的那一周取。不连库。
func TestPlayerStateBasisTakesTheSilverOfTheBattleWeek(t *testing.T) {
	st := &pb.GuildWarPlayerStateRecord{PlayerId: warTestHunter, WeeklyWeekKey: warTestWeekKey, WeeklySilver: 12000}
	assert.Equal(t, uint64(12000), PlayerStateBasisOf(warTestHunter, st, warTestWeekKey).WeeklySilver)
	assert.Zero(t, PlayerStateBasisOf(warTestHunter, st, warTestWeekKey+1).WeeklySilver, "行上还是上一周的数:这一周从 0 算起")
	assert.Equal(t, uint64(12000), PlayerStateBasisOf(warTestHunter, st, warTestWeekKey-1).WeeklySilver, "行已经翻到新一周:上周的一局接着新一周的数占")
	assert.Zero(t, PlayerStateBasisOf(warTestHunter, nil, warTestWeekKey).WeeklySilver)
}

// 一周里接连几局:跨过软上限、软上限之后、剩一点到硬上限、到了硬上限、换周。实发的指令、记回个人态的已用数、快照里被扣的数三处对得上;
// 帮贡不受额度限制,每局照发。
func TestSettleWarBattle_WeeklySilverAllowanceAcrossBattles(t *testing.T) {
	f := openWarFixture(t)
	warSeedWeeklySilver(t, f, warTestHunter, warTestWeekKey-1, 45_000) // 上一周打满了
	steps := []struct {
		name               string
		battleID           uint64
		weekKey            uint32
		usedBefore         uint64 // 非 0 = 这一局之前直接把已用数改成它
		credited, usedNext uint64
	}{
		{"新的一周从 0 算起,全额", 5701, warTestWeekKey, 0, 3000, 3000},
		{"跨过软上限:1,500 全额,1,500 按 20%", 5702, warTestWeekKey, 28_500, 1800, 30_300},
		{"软上限之后按 20%", 5703, warTestWeekKey, 0, 600, 30_900},
		{"只剩 100 两到硬上限", 5704, warTestWeekKey, 44_900, 100, 45_000},
		{"到了硬上限:不插指令", 5705, warTestWeekKey, 0, 0, 45_000},
		{"下一周重新算", 5706, warTestWeekKey + 1, 0, 3000, 3000},
	}
	for i, s := range steps {
		if s.usedBefore != 0 {
			warSeedWeeklySilver(t, f, warTestHunter, s.weekKey, s.usedBefore)
		}
		in := warPlainInput(s.battleID, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true)
		in.WeekKey = s.weekKey
		opID := 880_700 + uint64(i)
		in.PlayerCredits[0].OpID, in.PlayerCredits[0].SilverGain, in.PlayerCredits[0].ContributionGain = opID, 3000, 80
		_, err := f.war.SettleWarBattle(f.ctx, warWithSilverAllowance(t, f, in, warTestHunter, warTestTarget))
		require.NoError(t, err, s.name)

		assert.Equal(t, s.credited, warOpAmount(t, f, opID), s.name)
		weekKey, used := warWeeklySilver(t, f, warTestHunter)
		assert.Equal(t, s.weekKey, weekKey, s.name)
		assert.Equal(t, s.usedNext, used, s.name)
		wantOverCap := map[uint64]uint64{}
		if s.credited < 3000 {
			wantOverCap[warTestHunter] = 3000 - s.credited
		}
		assert.Equal(t, wantOverCap, warSilverOverCap(t, f, s.battleID), s.name)
	}
	total, _, _ := econContribution(t, f.econFixture, warTestHunterGuild, warTestHunter)
	assert.Equal(t, uint64(80*len(steps)), total, "帮贡不受银两额度限制")
}

// 并发的两局按同一份快照各算了一次余额:先提交的占掉额度,后一局锁住个人态对不上,整笔重算,同一份余额不会发两遍。
// 两局都是平局、同一毫秒打完,个人态里只有已用银两变了,冲突只能是它判出来的。
func TestSettleWarBattle_StaleWeeklySilverConflicts(t *testing.T) {
	f := openWarFixture(t)
	warSeedWeeklySilver(t, f, warTestHunter, warTestWeekKey, 29_000)
	draw := func(battleID, opID uint64) SettleWarBattleInput {
		in := warPlainInput(battleID, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, false)
		in.Record.Outcome = 3
		for i := range in.PlayerCredits {
			in.PlayerCredits[i].Won, in.PlayerCredits[i].Draw = false, true
		}
		in.PlayerCredits[0].OpID, in.PlayerCredits[0].SilverGain = opID, 1200
		return warWithSilverAllowance(t, f, in, warTestHunter)
	}
	first, second := draw(5711, 880_711), draw(5712, 880_712)
	_, err := f.war.SettleWarBattle(f.ctx, first)
	require.NoError(t, err)
	assert.Equal(t, uint64(1040), warOpAmount(t, f, 880_711))

	_, err = f.war.SettleWarBattle(f.ctx, second)
	require.ErrorIs(t, err, ErrWarSettleStale)
	assert.False(t, econOpExists(t, f.econFixture, 880_712), "整笔回滚")
	_, err = f.war.SettleWarBattle(f.ctx, draw(5712, 880_712))
	require.NoError(t, err)
	assert.Equal(t, uint64(240), warOpAmount(t, f, 880_712))
	_, used := warWeeklySilver(t, f, warTestHunter)
	assert.Equal(t, uint64(30_280), used)
}

// 周日打完、周一才结算,而他这周已经打过别的:占新一周的额度,行上的周键不往回拨。
func TestSettleWarBattle_LateResultSpendsTheNewWeeksAllowance(t *testing.T) {
	f := openWarFixture(t)
	warSeedWeeklySilver(t, f, warTestHunter, warTestWeekKey+1, 44_000)
	in := warPlainInput(5721, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true)
	in.PlayerCredits[0].OpID, in.PlayerCredits[0].SilverGain = 880_721, 3000
	_, err := f.war.SettleWarBattle(f.ctx, warWithSilverAllowance(t, f, in, warTestHunter))
	require.NoError(t, err)
	assert.Equal(t, uint64(600), warOpAmount(t, f, 880_721))
	weekKey, used := warWeeklySilver(t, f, warTestHunter)
	assert.Equal(t, warTestWeekKey+1, weekKey)
	assert.Equal(t, uint64(44_600), used)
}

// 追杀令的银两分两种:反杀赏金与公费赏金池是系统新发的,占领赏人的额度;银两档的托管是发布者自己掏的钱,满了额度也全额给猎手。
func TestSettleWarBattle_BountySilverAndTheWeeklyAllowance(t *testing.T) {
	const payoutKind = pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT
	publicBounty := func() *pb.GuildWarBountyRecord {
		b := warActiveSilverBounty()
		b.Tier, b.EscrowSilver, b.EscrowGuildFunds = uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC), 6000, 2000
		return b
	}
	cases := []struct {
		name      string
		bounty    *pb.GuildWarBountyRecord
		hunterWon bool
		ownReward uint64 // 领赏人自己这一局的战后奖励,先占额度
		used      uint64
		wantOwn   uint64
		wantPaid  uint64
		wantUsed  uint64
	}{
		{"反杀,到了硬上限:不插领赏指令", warActiveSilverBounty(), false, 0, 45_000, 0, 0, 45_000},
		{"反杀,本人奖励先占、赏金后占", warActiveSilverBounty(), false, 3000, 29_000, 1400, 600, 31_000},
		{"公费追杀成功:赏金池按额度折减", publicBounty(), true, 0, 44_000, 0, 1000, 45_000},
		{"银两档追杀成功:发布者的钱全额给猎手", warActiveSilverBounty(), true, 0, 45_000, 0, 4501, 45_000},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := openWarFixture(t)
			warSeedBounty(t, f, tc.bounty)
			recipient, guild, side := warTestTarget, warTestTargetGuild, 1
			if tc.hunterWon {
				recipient, guild, side = warTestHunter, warTestHunterGuild, 0
			}
			warSeedWeeklySilver(t, f, recipient, warTestWeekKey, tc.used)
			battleID, ownOp := 5731+uint64(i), 880_731+uint64(i)
			in := warHuntInput(battleID, warTestHunter, warTestTarget, tc.hunterWon)
			in.PlayerCredits[side].OpID, in.PlayerCredits[side].SilverGain = ownOp, tc.ownReward

			out, err := f.war.SettleWarBattle(f.ctx, warWithSilverAllowance(t, f, in, warTestHunter, warTestTarget))
			require.NoError(t, err)
			assert.NotZero(t, out.BountyTag, "银两扣光了,追杀令照样往前走")
			assert.Equal(t, tc.wantOwn, warOpAmount(t, f, ownOp))
			assert.Equal(t, tc.wantPaid, warOpAmount(t, f, warTestRewardOp))
			if tc.wantPaid > 0 {
				to, _ := warOpSilver(t, f, warTestRewardOp, rollbackpb.TransactionType_TX_GUILD_BOUNTY_PAYOUT)
				assert.Equal(t, recipient, to)
			}
			_, used := warWeeklySilver(t, f, recipient)
			assert.Equal(t, tc.wantUsed, used)

			count, _ := econCounterUsed(t, f.econFixture, recipient, payoutKind, bountyPayoutCounterRefID, econDayKey)
			assert.Equal(t, uint32(1), count, "一两没拿到也占当日领赏次数,否则满了额度的人反杀不限次")
			total, _, _ := econContribution(t, f.econFixture, guild, recipient)
			bonus := war.BountyCounterKillBonus
			if tc.hunterWon {
				bonus = war.BountyHuntBonus
			}
			assert.Equal(t, bonus.Contribution, total, "帮贡不受银两额度限制")

			rec, err := f.war.GetWarBattle(f.ctx, battleID)
			require.NoError(t, err)
			minted := tc.ownReward + out.BountyResolution.MintedSilver(tc.bounty.GetTier())
			withheld := tc.ownReward + rec.GetJackpotSilver() - tc.wantOwn - tc.wantPaid
			assert.LessOrEqual(t, withheld, minted, "只扣系统新发的那部分")
			assert.Equal(t, withheld, warSilverOverCap(t, f, battleID)[recipient])
		})
	}
}
