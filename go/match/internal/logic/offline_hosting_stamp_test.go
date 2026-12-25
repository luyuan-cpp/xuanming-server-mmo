package logic

// 成局时的离线托管盖章(docs/design/afk-offline-hosted-battle.md §3/§4):放行的战斗盖上挂机月卡到期时刻,
// 不放行的战斗里托管中的人按不在线出局,在线的人照常开打、不盖到期时刻。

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
	require.NoError(t, stampOfflineHosting(svcCtx, pve, uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), testActivityConfigId))
	require.True(t, pve.OfflineHosted, "PVE 组队放行:保留 scene 的托管标记")
	require.Equal(t, uint64(expiry)*1000, pve.AfkHostingUntilMs, "盖上月卡到期时刻供中途断线托管")

	hostedPvp := &battlepb.BattlePlayerSnapshot{PlayerId: player, OfflineHosted: true}
	require.ErrorIs(t, stampOfflineHosting(svcCtx, hostedPvp, uint32(matchpb.MatchMode_MATCH_MODE_PVP_TEAM), testActivityConfigId),
		errPrepareRejected, "PVP 默认不放行:预检后才进托管的人按不在线出局")

	onlinePvp := &battlepb.BattlePlayerSnapshot{PlayerId: player, AfkHostingUntilMs: 5}
	require.NoError(t, stampOfflineHosting(svcCtx, onlinePvp, uint32(matchpb.MatchMode_MATCH_MODE_PVP_TEAM), testActivityConfigId))
	require.Zero(t, onlinePvp.AfkHostingUntilMs, "scene 或旧值填的到期时刻不作数")

	mr.Del(redisslot.AfkPassKey(player))
	noPass := &battlepb.BattlePlayerSnapshot{PlayerId: player}
	require.NoError(t, stampOfflineHosting(svcCtx, noPass, uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), testActivityConfigId))
	require.Zero(t, noPass.AfkHostingUntilMs, "没有月卡不托管")
}
