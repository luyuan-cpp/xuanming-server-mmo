//go:build integration

package logic

// 第几回合起「决胜煞气」随开战上下文冻结。夹具、运行方式与跳过条件同 war_start_integration_test.go。

import (
	"testing"

	"github.com/stretchr/testify/require"

	pb "proto/guild"
	tablepb "shared/generated/pb/table"
	"shared/generated/table"
)

// 战斗引擎只认上下文里的起算回合:漏填就整局没有煞气,策划改了 GuildWarRule.frenzy_start_round 也不生效。
func TestWarStartIntegrationFreezesTheFrenzyStartRound(t *testing.T) {
	dir := t.TempDir()
	writeTableJSON(t, dir, "guildwarrule.json", &tablepb.GuildWarRuleTableData{Data: []*tablepb.GuildWarRuleTable{{Id: 1, FrenzyStartRound: 9}}})
	orig := table.GuildWarRuleTableManagerInstance
	t.Cleanup(func() { table.GuildWarRuleTableManagerInstance = orig })
	table.GuildWarRuleTableManagerInstance = table.NewGuildWarRuleTableManager()
	require.NoError(t, table.GuildWarRuleTableManagerInstance.Load(dir, false))

	env := newWarStartEnv(t)
	env.raiseChallenge(t, warStartDefender)
	gw := env.requireStarted(t, env.start(t, &pb.StartGuildWarBattleRequest{
		TargetKind:     pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LIVE_PLAYER,
		TargetPlayerId: warStartDefender,
	}))
	require.Equal(t, uint32(9), gw.GetFrenzyStartRound())
}
