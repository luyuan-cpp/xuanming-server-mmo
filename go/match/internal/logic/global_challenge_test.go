package logic

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc"
	"match/internal/authority"
	"match/internal/constants"
	"match/internal/playercontract"
	"match/internal/svc"
	dspb "proto/data_service"
	pb "proto/match"
	"shared/rolefence"
	"shared/serverbase"
)

func TestGlobalChallengeNoticeDoesNotExposePrivateOriginalAccount(t *testing.T) {
	invitation := &pb.MatchChallengeInvitationRecord{ChallengeId: 9, ChallengerPlayerId: 1, TargetPlayerId: 2, ConfigId: 7, ChallengerAccount: "private-original-login", ChallengerRevision: 3, TargetAccount: "private-target-login", TargetRevision: 4, ExpiresMs: 123456}
	shown := globalChallengeInvitationNotice(invitation, "公开展示名")
	require.Equal(t, "公开展示名", shown.ChallengerName)
	require.Equal(t, invitation.ChallengeId, shown.ChallengeId)
	require.Equal(t, invitation.ConfigId, shown.BattleConfigId)
	require.Empty(t, globalChallengeInvitationNotice(invitation, "").ChallengerName, "公开来源缺失也不能回退到私有原账号")
}

// 规格 §3.6:自愈读不到目录时事务已回滚,回非故障 tip,排空证明不能 Hold。走到提交的失败才是「尚未确认」,照旧是故障。
func TestGlobalChallengeCreateFailureKeepsUnknownApart(t *testing.T) {
	l := &ChallengeLogic{Logger: logx.WithContext(context.Background())}
	for name, tc := range map[string]struct {
		err  error
		want uint32
	}{
		"已有邀请":   {authority.ErrChallengePending, constants.ErrChallengePending},
		"归属变了":   {authority.ErrOriginalPlayer, constants.ErrChallengeExpired},
		"目录读不到":  {errors.Join(rolefence.ErrUnavailable, errors.New("data_service down")), constants.ErrChallengeExpired},
		"提交结局未知": {errors.New("commit failed"), constants.ErrInternal},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, l.globalChallengeCreateFailure(tc.err).GetErrorMessage().GetId())
		})
	}
	require.Equal(t, serverbase.VerdictBizReject, serverbase.TipVerdict(constants.ErrChallengeExpired))
	require.Equal(t, serverbase.VerdictFault, serverbase.TipVerdict(constants.ErrInternal))
}

// 应战没打成时要说清是哪种原因:票还能用的(有一方在排队、眼下没有合适的机房)不能说成「挑战已过期」,也不能算故障。
func TestGlobalChallengeFailureTellsWhyTheDuelDidNotStart(t *testing.T) {
	l := &ChallengeLogic{Logger: logx.WithContext(context.Background())}
	for name, tc := range map[string]struct {
		err  error
		want uint32
	}{
		"被别的好友应下": {authority.ErrChallengeNotTarget, constants.ErrChallengeNotTarget},
		"票已过期":    {authority.ErrChallengeExpired, constants.ErrChallengeExpired},
		"票面对不上":   {authority.ErrDirectConflict, constants.ErrChallengeExpired},
		"有一方在排队":  {fmt.Errorf("%w: %w", authority.ErrDirectConflict, authority.ErrTicketQueued), constants.ErrAlreadyQueued},
		"有一方测速过期": {fmt.Errorf("build: %w", authority.ErrProbeRequired), constants.ErrNoRegionWithinLatency},
		"没有共同的机房": {fmt.Errorf("build: %w", authority.ErrNoRegionWithinLatency), constants.ErrNoRegionWithinLatency},
		"提交结局未知":  {errors.New("commit failed"), constants.ErrInternal},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := l.globalChallengeFailure(tc.err)
			require.NoError(t, err)
			require.Equal(t, tc.want, resp.GetErrorMessage().GetId())
		})
	}
	for _, tip := range []uint32{constants.ErrAlreadyQueued, constants.ErrNoRegionWithinLatency} {
		require.Equal(t, serverbase.VerdictBizReject, serverbase.TipVerdict(tip))
	}
}

// 提示的主语不能反:发起人在打别的战斗时,应战的人看到的是「对方正在战斗中」。
func TestDuelBlockerNamesTheSideThatIsNotReady(t *testing.T) {
	const self, other = uint64(501), uint64(502)
	busy := func(player uint64) func(*testing.T, *miniredis.Miniredis) {
		return func(t *testing.T, mr *miniredis.Miniredis) {
			require.NoError(t, mr.Set(playercontract.BattleLockKey(player), "1"))
		}
	}
	for name, tc := range map[string]struct {
		setup func(*testing.T, *miniredis.Miniredis)
		want  uint32
	}{
		"都空闲":   {func(*testing.T, *miniredis.Miniredis) {}, 0},
		"自己在战斗": {busy(self), constants.ErrChallengeSelfBusy},
		"对方在战斗": {busy(other), constants.ErrChallengeTargetBusy},
		"对方不在线": {func(_ *testing.T, mr *miniredis.Miniredis) { mr.Del(playercontract.SessionKey(other)) }, constants.ErrChallengeTargetOffline},
	} {
		t.Run(name, func(t *testing.T) {
			svcCtx, mr := newTestSvcCtx(t)
			setPlayerSessionOnline(t, mr, other)
			tc.setup(t, mr)
			got, err := NewChallengeLogic(context.Background(), svcCtx).duelBlocker(self, other)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// 约战卡发到群里以后,发起人在打别的、下线了、或者还没有合适的机房,好友点应战都只是提示一句;票还留着,等他有空谁都能再点。
func TestRespondOpenChallengeTiDBKeepsTheTicketWhenTheDuelCannotStart(t *testing.T) {
	f := newGlobalLobbyFixture(t)
	const challenger, friend, ticket = uint64(71), uint64(72), uint64(900071)
	f.addViewer(t, challenger)
	f.addViewer(t, friend)
	_, err := f.svcCtx.Authority.CreateOpenChallengeWithRules(f.actor(t, challenger), ticket, challenger, 1, 60000, nil)
	require.NoError(t, err)
	respond := func(accept bool) uint32 {
		t.Helper()
		resp, err := NewChallengeLogic(f.actor(t, friend), f.svcCtx).RespondChallenge(&pb.RespondChallengeRequest{ChallengeId: ticket, Accept: accept})
		require.NoError(t, err)
		var target uint64
		var state uint32
		require.NoError(t, f.db.QueryRow("SELECT target_player_id,state FROM match_challenge_invitation WHERE challenge_id=?", ticket).Scan(&target, &state))
		require.Zero(t, target)
		require.EqualValues(t, 1, state)
		return resp.GetErrorMessage().GetId()
	}
	require.NoError(t, f.mr.Set(playercontract.BattleLockKey(challenger), "1"))
	require.Equal(t, constants.ErrChallengeTargetBusy, respond(true))
	f.mr.Del(playercontract.BattleLockKey(challenger))
	f.mr.Del(playercontract.SessionKey(challenger))
	require.Equal(t, constants.ErrChallengeTargetOffline, respond(true))
	setPlayerSessionOnGate(t, f.mr, challenger, "3", "gate-inst-3")
	require.Equal(t, constants.ErrNoRegionWithinLatency, respond(true)) // 夹具里没有测速档案
	require.Zero(t, respond(false))                                     // 拒绝只是收起卡片
}

type challengeNameClient struct {
	dspb.DataServiceClient
	response    *dspb.BatchGetPlayerNameResponse
	err         error
	requested   []uint64
	hasDeadline bool
}

func (c *challengeNameClient) BatchGetPlayerName(ctx context.Context, in *dspb.BatchGetPlayerNameRequest, _ ...grpc.CallOption) (*dspb.BatchGetPlayerNameResponse, error) {
	c.requested = append([]uint64(nil), in.PlayerIds...)
	_, c.hasDeadline = ctx.Deadline()
	return c.response, c.err
}

func TestChallengePublicNameUsesOnlyBoundedRoleNameLookup(t *testing.T) {
	client := &challengeNameClient{response: &dspb.BatchGetPlayerNameResponse{Names: map[uint64]string{1: "公开角色名", 2: "其他角色"}}}
	s := &svc.ServiceContext{DataServiceClient: client}
	require.Equal(t, "公开角色名", challengePublicName(context.Background(), s, 1))
	require.Equal(t, []uint64{1}, client.requested)
	require.True(t, client.hasDeadline)
	client.err = errors.New("fixture lookup unavailable")
	require.Empty(t, challengePublicName(context.Background(), s, 1))
	require.Empty(t, challengePublicName(context.Background(), &svc.ServiceContext{}, 1))
}
