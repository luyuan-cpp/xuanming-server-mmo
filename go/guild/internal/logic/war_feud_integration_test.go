//go:build integration

package logic

// 约战收官播报:把旧约战写成终局的那一次操作负责播,总览、发战书、解散三条路都算。夹具、运行方式与跳过条件同 war_start_integration_test.go。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	pb "proto/guild"
)

func (e *warStartEnv) seedActiveFeud(t *testing.T, feudID, issuerGuildID, targetGuildID, endsAtMs uint64) {
	t.Helper()
	startedAtMs := endsAtMs - 7_200_000
	_, err := e.db.ExecContext(context.Background(),
		"INSERT INTO guild_war_feud (feud_id,zone_id,issuer_guild_id,issuer_guild_name,target_guild_id,target_guild_name,status,issuer_wins,target_wins,issuer_merit,target_merit,created_at_ms,accept_deadline_ms,started_at_ms,ends_at_ms,winner_guild_id,updated_ms) VALUES (?,?,?,'issuer',?,'target',?,1,0,30,0,?,?,?,?,0,?)",
		feudID, warStartZone, issuerGuildID, targetGuildID, uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE),
		startedAtMs, startedAtMs, startedAtMs, endsAtMs, startedAtMs)
	require.NoError(t, err)
}

// 向一个旧约战早已到点的帮下战书:旧的那场先收官并播给它的两帮,新战书再送到收书方。
func TestWarFeudIntegrationIssuingAnnouncesTheFinishedFeud(t *testing.T) {
	env := newWarStartEnv(t)
	env.seedActiveFeud(t, 66501, warStartThirdG, warStartDefenderG, env.nowMs-3_600_000)
	resp, err := env.logic.IssueGuildWarFeud(clientCtx(warStartAttacker), &pb.IssueGuildWarFeudRequest{TargetGuildId: warStartDefenderG})
	require.NoError(t, err)
	require.Nil(t, resp.GetErrorMessage())
	require.Equal(t, [][]uint64{{warStartDefender, warStartThird}, {warStartDefender}}, env.alerts.recipients)
	require.Equal(t, pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_FEUD_ENDED, env.alerts.alerts[0].GetKind())
	require.Equal(t, uint64(66501), env.alerts.alerts[0].GetFeudId())
	require.Equal(t, pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_FEUD_CHALLENGE, env.alerts.alerts[1].GetKind())
}

// 约战打到一半对手解散:这边当场赢下、收到收官播报,领先的比分也救不了解散的帮。
func TestWarFeudIntegrationDisbandingForfeitsTheFeud(t *testing.T) {
	env := newWarStartEnv(t)
	env.seedActiveFeud(t, 66502, warStartAttackerG, warStartDefenderG, env.nowMs+3_600_000)
	resp, err := env.logic.DisbandGuild(clientCtx(warStartAttacker), &pb.DisbandGuildRequest{ExpectedGuildId: warStartAttackerG})
	require.NoError(t, err)
	require.Nil(t, resp.GetErrorMessage())
	require.Equal(t, [][]uint64{{warStartDefender}}, env.alerts.recipients)
	require.Equal(t, pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_FEUD_ENDED, env.alerts.alerts[0].GetKind())
	last, err := env.logic.war.Repo.GetLastFinishedFeud(context.Background(), warStartDefenderG)
	require.NoError(t, err)
	require.Equal(t, warStartDefenderG, last.GetWinnerGuildId())
}
