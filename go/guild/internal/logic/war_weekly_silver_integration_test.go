//go:build integration

package logic

// 帮战银两每周额度走完整入口:真实配表 → 结算 → 结算页。夹具、运行方式与跳过条件同 war_start_integration_test.go。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/guild"
	"shared/gameday"
	"shared/generated/table"
)

// 这周已经从帮战拿了 30,000 两的人再赢一局:3,000 两只到账两成,结算页报实得 600、少拿 2,400,帮贡照发。结果重投一遍,已用数不再涨。
func TestWarWeeklySilverIntegrationResultPageShowsTheCut(t *testing.T) {
	origRule := table.BattleProgressionRuleTableManagerInstance
	t.Cleanup(func() { table.BattleProgressionRuleTableManagerInstance = origRule })
	table.BattleProgressionRuleTableManagerInstance = table.NewBattleProgressionRuleTableManager()
	require.NoError(t, table.BattleProgressionRuleTableManagerInstance.Load(filepath.Join("..", "..", "..", "..", "generated", "tables"), false))

	env := newWarStartEnv(t)
	ctx := context.Background()
	weekKey := gameday.WeekKey(time.UnixMilli(int64(env.nowMs)))
	_, err := env.db.ExecContext(ctx,
		"INSERT INTO guild_war_player_state (player_id,zone_id,weekly_week_key,weekly_silver,updated_ms) VALUES (?,?,?,30000,?)",
		warStartAttacker, warStartZone, weekKey, env.nowMs-1000)
	require.NoError(t, err)
	ev := &kafkapb.BattleResultEvent{
		BattleId: 778900, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN, TotalRounds: 6, FinishedAtMs: env.nowMs,
		Teams: []*kafkapb.BattleResultTeam{
			{TeamIndex: 0, PlayerIds: []uint64{warStartAttacker}},
			{TeamIndex: 1, PlayerIds: []uint64{warStartDefender}},
		},
		ActivityContext: &battlepb.BattleActivityContext{
			Kind: battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_GUILD_WAR,
			GuildWar: &battlepb.GuildWarBattleContext{
				ZoneId:          warStartZone,
				WarBattleKind:   uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_PANEL_PVP),
				AttackerGuildId: warStartAttackerG, DefenderGuildId: warStartDefenderG,
				AttackerPlayerIds: []uint64{warStartAttacker}, DefenderPlayerIds: []uint64{warStartDefender},
			},
		},
	}
	for range 2 {
		require.NoError(t, env.logic.SettleGuildWarResult(ctx, ev))
		state, err := env.logic.war.Repo.GetPlayerWarState(ctx, warStartAttacker, warStartZone, weekKey)
		require.NoError(t, err)
		require.Equal(t, uint64(30_600), state.GetWeeklySilver())

		page, err := env.logic.GetGuildWarBattleResult(clientCtx(warStartAttacker), &pb.GetGuildWarBattleResultRequest{BattleId: ev.GetBattleId()})
		require.NoError(t, err)
		require.True(t, page.GetSettled())
		require.Equal(t, []uint64{600, 2400, 80}, []uint64{page.GetSilverGain(), page.GetSilverOverWeeklyCap(), page.GetContributionGain()})
	}
}
