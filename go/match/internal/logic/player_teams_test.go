package logic

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"match/internal/pkg/ctxkeys"
	"match/internal/svc"
	base "proto/common/base"
	matchpb "proto/match"
	"shared/serviceauth"
)

// 没读成必须说没读成。回一份空结果,guild 会当成这些人都没组队,把一整队人拆开打。
func TestReadPlayerTeamsNeverAnswersFailureAsNoTeam(t *testing.T) {
	const secret = "fixture-only-guild-call-secret-00000000"
	verifier, err := serviceauth.New(map[string]string{"guild": secret})
	require.NoError(t, err)
	client := ctxkeys.WithSessionDetails(context.Background(), &base.SessionDetails{SessionId: 1, PlayerId: 9601})
	for name, tc := range map[string]struct {
		ctx  context.Context
		svc  *svc.ServiceContext
		sign bool
	}{
		"没配密钥":   {context.Background(), &svc.ServiceContext{}, true},
		"没签名":    {context.Background(), &svc.ServiceContext{GuildCallAuth: verifier}, false},
		"客户端来源":  {client, &svc.ServiceContext{GuildCallAuth: verifier}, true},
		"没有队伍权威": {context.Background(), &svc.ServiceContext{GuildCallAuth: verifier}, true},
	} {
		t.Run(name, func(t *testing.T) {
			in := &matchpb.ReadPlayerTeamsRequest{PlayerIds: []uint64{9601}}
			if tc.sign {
				require.NoError(t, serviceauth.Sign(matchpb.MatchInternal_ReadPlayerTeams_FullMethodName, in, "guild", secret, uint64(time.Now().UnixMilli())))
			}
			out, err := ReadPlayerTeams(tc.ctx, tc.svc, in)
			require.NoError(t, err, "拒绝走 reject,不回 gRPC 错误")
			require.Equal(t, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_INTERNAL, out.GetReject())
		})
	}
}
