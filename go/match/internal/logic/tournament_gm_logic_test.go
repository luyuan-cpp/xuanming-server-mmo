package logic

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"match/internal/authority"
	"match/internal/constants"
	"match/internal/pkg/ctxkeys"
	"match/internal/svc"
	base "proto/common/base"
	matchpb "proto/match"
)

// fakeTournamentStageStore 是 GM 推进用的内存替身:推进一次走一步,记下每次拨到的时刻。
type fakeTournamentStageStore struct {
	season     *matchpb.TournamentSeasonView
	advanceErr error
	stuck      bool // true = 推进调用成功返回却不动(模拟权威层条件对不上)
	liveGames  int  // 淘汰赛正在打或在局间换阵的对局数
	liveErr    error
	advancedAt []uint64
}

func (f *fakeTournamentStageStore) CountLiveTournamentKnockoutGames(context.Context, uint32) (int, error) {
	return f.liveGames, f.liveErr
}

func (f *fakeTournamentStageStore) LoadTournamentOverview(context.Context, uint64, bool) (*matchpb.GetTournamentOverviewResponse, error) {
	return &matchpb.GetTournamentOverviewResponse{CurrentSeason: proto.Clone(f.season).(*matchpb.TournamentSeasonView)}, nil
}

func (f *fakeTournamentStageStore) AdvanceTournamentSeason(_ context.Context, nowOverrideMs uint64, _ func(count int) ([]uint64, error)) error {
	f.advancedAt = append(f.advancedAt, nowOverrideMs)
	if f.advanceErr != nil || f.stuck {
		return f.advanceErr
	}
	switch f.season.GetStage() {
	case matchpb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION:
		f.season.Stage = matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER
	case matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER:
		f.season.Stage = matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT
	case matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT:
		f.season.Stage = matchpb.TournamentStage_TOURNAMENT_STAGE_SETTLED
	case matchpb.TournamentStage_TOURNAMENT_STAGE_SETTLED:
		f.season = gmTestSeason(f.season.GetSeasonId()+1, matchpb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION)
	}
	return nil
}

func gmTestSeason(seasonID uint32, stage matchpb.TournamentStage) *matchpb.TournamentSeasonView {
	return &matchpb.TournamentSeasonView{
		SeasonId:         seasonID,
		Stage:            stage,
		QualifierStartMs: 1_000,
		KnockoutStartMs:  2_000,
		SettleStartMs:    3_000,
		EndMs:            4_000,
	}
}

func noTournamentIDs(int) ([]uint64, error) { return nil, nil }

// 运行模式不是 dev / test:一律拒绝,碰都不碰权威层(这里的 Store 没有库,碰了就崩)。
func TestGmAdvanceTournamentStageRefusedUnlessDevRunMode(t *testing.T) {
	ctx := ctxkeys.WithSessionDetails(context.Background(), &base.SessionDetails{SessionId: 1, PlayerId: 7})
	in := &matchpb.GmAdvanceTournamentStageRequest{SeasonId: 1, ExpectedStage: matchpb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION}

	closed := NewTournamentLogic(ctx, &svc.ServiceContext{Authority: &authority.Store{}, BattleIDGen: fixedTournamentSquadID(1)})
	resp, err := closed.GmAdvanceTournamentStage(in)
	require.NoError(t, err)
	require.Equal(t, tipGmClientRpcRefused, resp.GetErrorMessage().GetId())
	require.Nil(t, resp.GetSeason())

	resp, err = NewTournamentLogic(ctx, nil).GmAdvanceTournamentStage(in)
	require.NoError(t, err)
	require.Equal(t, tipGmClientRpcRefused, resp.GetErrorMessage().GetId())
}

// 每一步把时钟拨到当前阶段的结束时刻;推一整圈回到下一赛季的报名期。
func TestGmAdvanceTournamentStageWalksOneStageAtTheStageEnd(t *testing.T) {
	store := &fakeTournamentStageStore{season: gmTestSeason(3, matchpb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION)}
	steps := []struct {
		from     matchpb.TournamentStage
		at       uint64
		toSeason uint32
		to       matchpb.TournamentStage
	}{
		{matchpb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION, 1_000, 3, matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER},
		{matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER, 2_000, 3, matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT},
		{matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, 3_000, 3, matchpb.TournamentStage_TOURNAMENT_STAGE_SETTLED},
		{matchpb.TournamentStage_TOURNAMENT_STAGE_SETTLED, 4_000, 4, matchpb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION},
	}
	for _, step := range steps {
		resp := advanceTournamentStageByGm(context.Background(), store, noTournamentIDs, 7,
			&matchpb.GmAdvanceTournamentStageRequest{SeasonId: 3, ExpectedStage: step.from})
		require.Equal(t, uint32(0), resp.GetErrorMessage().GetId(), "从 %s 推进", step.from)
		require.Equal(t, step.toSeason, resp.GetSeason().GetSeasonId())
		require.Equal(t, step.to, resp.GetSeason().GetStage())
		require.Equal(t, step.at, store.advancedAt[len(store.advancedAt)-1], "%s 拨到该阶段的结束时刻", step.from)
	}
	require.Len(t, store.advancedAt, 4)
}

// 调用方看到的(赛季, 阶段)与现状不一致:不推进,回阶段已关闭和现状。重发与定时推进抢先都落在这里。
func TestGmAdvanceTournamentStageRefusesStaleExpectation(t *testing.T) {
	store := &fakeTournamentStageStore{season: gmTestSeason(3, matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER)}
	for _, in := range []*matchpb.GmAdvanceTournamentStageRequest{
		{SeasonId: 3, ExpectedStage: matchpb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION},
		{SeasonId: 2, ExpectedStage: matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER},
		{SeasonId: 3, ExpectedStage: matchpb.TournamentStage_TOURNAMENT_STAGE_UNSPECIFIED},
	} {
		resp := advanceTournamentStageByGm(context.Background(), store, noTournamentIDs, 7, in)
		require.Equal(t, constants.ErrTournamentStageClosed, resp.GetErrorMessage().GetId())
		require.Equal(t, uint32(3), resp.GetSeason().GetSeasonId())
		require.Equal(t, matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER, resp.GetSeason().GetStage())
	}
	require.Empty(t, store.advancedAt, "不一致时一步都不推进")
}

// 推进失败、或推进成功返回却没走动:都回内部错误,不让调用方以为推进了。
func TestGmAdvanceTournamentStageReportsAdvanceFailures(t *testing.T) {
	in := &matchpb.GmAdvanceTournamentStageRequest{SeasonId: 3, ExpectedStage: matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT}

	failing := &fakeTournamentStageStore{season: gmTestSeason(3, matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT), advanceErr: errors.New("db down")}
	resp := advanceTournamentStageByGm(context.Background(), failing, noTournamentIDs, 7, in)
	require.Equal(t, constants.ErrInternal, resp.GetErrorMessage().GetId())

	stuck := &fakeTournamentStageStore{season: gmTestSeason(3, matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT), stuck: true}
	resp = advanceTournamentStageByGm(context.Background(), stuck, noTournamentIDs, 7, in)
	require.Equal(t, constants.ErrInternal, resp.GetErrorMessage().GetId())
	require.Equal(t, matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, resp.GetSeason().GetStage())
}

// 淘汰赛还有对局在打或在局间换阵:不拨钟,回「对局未就绪」和现状;读不到对局数回内部错误。别的阶段不问对局数。
func TestGmAdvanceTournamentStageWaitsForLiveKnockoutGames(t *testing.T) {
	in := &matchpb.GmAdvanceTournamentStageRequest{SeasonId: 6, ExpectedStage: matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT}

	store := &fakeTournamentStageStore{season: gmTestSeason(6, matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT), liveGames: 1}
	resp := advanceTournamentStageByGm(context.Background(), store, noTournamentIDs, 7, in)
	require.Equal(t, constants.ErrTournamentMatchNotReady, resp.GetErrorMessage().GetId())
	require.Equal(t, matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, resp.GetSeason().GetStage())
	require.Empty(t, store.advancedAt)

	store.liveGames, store.liveErr = 0, errors.New("tidb unavailable")
	resp = advanceTournamentStageByGm(context.Background(), store, noTournamentIDs, 7, in)
	require.Equal(t, constants.ErrInternal, resp.GetErrorMessage().GetId())
	require.Empty(t, store.advancedAt)

	store.liveErr = nil
	resp = advanceTournamentStageByGm(context.Background(), store, noTournamentIDs, 7, in)
	require.Zero(t, resp.GetErrorMessage().GetId())
	require.Equal(t, matchpb.TournamentStage_TOURNAMENT_STAGE_SETTLED, resp.GetSeason().GetStage())
	require.Equal(t, []uint64{3_000}, store.advancedAt)

	// 别的阶段有在打的对局也照推(海选截止时还在打的海选对局,结果照常记进海选战绩,与实时推进一致)。
	qualifier := &fakeTournamentStageStore{season: gmTestSeason(6, matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER), liveGames: 3}
	resp = advanceTournamentStageByGm(context.Background(), qualifier, noTournamentIDs, 7,
		&matchpb.GmAdvanceTournamentStageRequest{SeasonId: 6, ExpectedStage: matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER})
	require.Zero(t, resp.GetErrorMessage().GetId())
	require.Equal(t, matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, resp.GetSeason().GetStage())
}
