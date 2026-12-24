package logic

// 成局时的离线托管盖章(docs/design/afk-offline-hosted-battle.md §3/§4):放行的战斗盖上挂机月卡到期时刻,
// 不放行的战斗清掉 scene 的 offline_hosted 与到期时刻。

import (
	"strconv"
	"testing"
	"time"

	battlepb "proto/battle"
	matchpb "proto/match"
	"shared/redisslot"

	"github.com/stretchr/testify/require"
)

func TestStampOfflineHosting(t *testing.T) {
	const player = uint64(9701)
	svcCtx, mr := newTestSvcCtx(t)
	expiry := time.Now().Add(time.Hour).Unix()
	require.NoError(t, mr.Set(redisslot.AfkPassKey(player), strconv.FormatInt(expiry, 10)))

	pve := &battlepb.BattlePlayerSnapshot{PlayerId: player, OfflineHosted: true}
	stampOfflineHosting(svcCtx, pve, uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), testActivityConfigId)
	require.True(t, pve.OfflineHosted, "PVE 组队放行:保留 scene 的托管标记")
	require.Equal(t, uint64(expiry)*1000, pve.AfkHostingUntilMs, "盖上月卡到期时刻供中途断线托管")

	pvp := &battlepb.BattlePlayerSnapshot{PlayerId: player, OfflineHosted: true, AfkHostingUntilMs: 5}
	stampOfflineHosting(svcCtx, pvp, uint32(matchpb.MatchMode_MATCH_MODE_PVP_TEAM), testActivityConfigId)
	require.False(t, pvp.OfflineHosted, "PVP 默认不放行:清掉托管标记")
	require.Zero(t, pvp.AfkHostingUntilMs, "scene 或旧值填的到期时刻不作数")

	mr.Del(redisslot.AfkPassKey(player))
	noPass := &battlepb.BattlePlayerSnapshot{PlayerId: player}
	stampOfflineHosting(svcCtx, noPass, uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), testActivityConfigId)
	require.Zero(t, noPass.AfkHostingUntilMs, "没有月卡不托管")
}
