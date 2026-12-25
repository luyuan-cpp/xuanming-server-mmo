package logic

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"match/internal/authority"
	"match/internal/constants"
	"match/internal/pkg/ctxkeys"
	"match/internal/svc"
	base "proto/common/base"
	dspb "proto/data_service"
	matchpb "proto/match"
	"shared/serverbase"
)

// tournamentLevelClient 只实现 BatchGetPlayerDisplay,记下查过谁、有没有带时限。
type tournamentLevelClient struct {
	dspb.DataServiceClient
	players     map[uint64]*dspb.PlayerDisplay
	err         error
	calls       int
	requested   []uint64
	hasDeadline bool
}

func (c *tournamentLevelClient) BatchGetPlayerDisplay(ctx context.Context, in *dspb.BatchGetPlayerDisplayRequest, _ ...grpc.CallOption) (*dspb.BatchGetPlayerDisplayResponse, error) {
	c.calls++
	c.requested = append([]uint64(nil), in.GetPlayerIds()...)
	_, c.hasDeadline = ctx.Deadline()
	if c.err != nil {
		return nil, c.err
	}
	return &dspb.BatchGetPlayerDisplayResponse{Players: c.players}, nil
}

// 参赛等级(docs/planning/season-team-tournament-v1.md 第八节):达标放行,不达标回等级不足,读不到不放行、也不说他等级不足。
func TestTournamentLevelTip(t *testing.T) {
	const minLevel = 15
	for name, tc := range map[string]struct {
		client *tournamentLevelClient
		want   uint32
	}{
		"刚好达标":   {&tournamentLevelClient{players: map[uint64]*dspb.PlayerDisplay{7: {Level: 15}}}, 0},
		"差一级":    {&tournamentLevelClient{players: map[uint64]*dspb.PlayerDisplay{7: {Level: 14}}}, constants.ErrTournamentLevelTooLow},
		"没存过盘":   {&tournamentLevelClient{players: map[uint64]*dspb.PlayerDisplay{7: {Level: 0}}}, constants.ErrTournamentLevelTooLow},
		"存档库读不了": {&tournamentLevelClient{players: map[uint64]*dspb.PlayerDisplay{}}, constants.ErrInternal},
		"读不到不放行": {&tournamentLevelClient{err: errors.New("data_service unavailable")}, constants.ErrInternal},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, tournamentLevelTip(context.Background(), tc.client, minLevel, 7))
			require.Equal(t, []uint64{7}, tc.client.requested, "只查本人")
			require.True(t, tc.client.hasDeadline, "读等级必须带时限")
		})
	}
	require.Equal(t, constants.ErrInternal, tournamentLevelTip(context.Background(), nil, minLevel, 7), "没装配 data_service 也不放行")

	// 门槛 ≤ 1 不查:新角色读到的等级是 0,查了反而挡住所有人。
	unused := &tournamentLevelClient{}
	require.Zero(t, tournamentLevelTip(context.Background(), unused, 1, 7))
	require.Zero(t, tournamentLevelTip(context.Background(), unused, 0, 7))
	require.Zero(t, unused.calls)

	// 等级不足是业务拒绝,不是服务端故障(不进故障告警);读不到是故障。
	require.Equal(t, serverbase.VerdictBizReject, serverbase.TipVerdict(constants.ErrTournamentLevelTooLow))
	require.Equal(t, serverbase.VerdictFault, serverbase.TipVerdict(constants.ErrInternal))
}

// 建队、接受邀请两个入队入口都在碰权威层之前按等级拦下。
// 空 Store 没装配目录,回落默认目录(min_level = 15);等级不足时请求在门口就返回,不会走到没接库的权威层。
func TestTournamentJoinEntriesCheckLevelFirst(t *testing.T) {
	ctx := ctxkeys.WithSessionDetails(context.Background(), &base.SessionDetails{SessionId: 1, PlayerId: 7})
	lowLevel := &tournamentLevelClient{players: map[uint64]*dspb.PlayerDisplay{7: {Level: 14}}}
	logic := NewTournamentLogic(ctx, &svc.ServiceContext{
		Authority:         &authority.Store{},
		BattleIDGen:       fixedTournamentSquadID(1),
		DataServiceClient: lowLevel,
	})

	created, err := logic.CreateTournamentSquad(&matchpb.CreateTournamentSquadRequest{SquadName: "问道一队", EmblemId: 1})
	require.NoError(t, err)
	require.Equal(t, constants.ErrTournamentLevelTooLow, created.GetErrorMessage().GetId())

	accepted, err := logic.RespondTournamentInvite(&matchpb.RespondTournamentInviteRequest{SquadId: 9, Accept: true})
	require.NoError(t, err)
	require.Equal(t, constants.ErrTournamentLevelTooLow, accepted.GetErrorMessage().GetId())
	require.Equal(t, 2, lowLevel.calls)
}

// 成员行记下入队时所在的区,之后不再改。位置读不到就不入队,不能记成 0 区;没接库的权威层碰到就 panic。
func TestTournamentJoinEntriesRefuseWhenTheZoneCannotBeRead(t *testing.T) {
	svcCtx, mr := newTestSvcCtx(t)
	svcCtx.Authority = &authority.Store{}
	svcCtx.BattleIDGen = fixedTournamentSquadID(1)
	svcCtx.DataServiceClient = &tournamentLevelClient{players: map[uint64]*dspb.PlayerDisplay{7: {Level: 15}}}
	mr.SetError("ERR injected failure")
	logic := NewTournamentLogic(ctxkeys.WithSessionDetails(context.Background(), &base.SessionDetails{SessionId: 1, PlayerId: 7}), svcCtx)

	created, err := logic.CreateTournamentSquad(&matchpb.CreateTournamentSquadRequest{SquadName: "问道一队", EmblemId: 1})
	require.NoError(t, err)
	require.Equal(t, constants.ErrInternal, created.GetErrorMessage().GetId())

	accepted, err := logic.RespondTournamentInvite(&matchpb.RespondTournamentInviteRequest{SquadId: 9, Accept: true})
	require.NoError(t, err)
	require.Equal(t, constants.ErrInternal, accepted.GetErrorMessage().GetId())
}

type fixedTournamentSquadID uint64

func (id fixedTournamentSquadID) Generate() (uint64, error) { return uint64(id), nil }
