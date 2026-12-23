package logic

// 《群仙问道赛》开发期 GM:把当前赛季推进到下一阶段(docs/design/smoke-only-defect-gates.md 第 7 节 B 第 5 条,
// docs/planning/season-team-tournament-v1.md 第九节)。
//
// 为什么要它:报名期 42 天,本机等不到海选,海选之后各阶段因此一直没有冒烟。直接改库的夹具、把规则表的阶段
// 时长配短、在 match 配置里加赛程覆盖项,这三种做法都否决了(理由在上面设计文档)。
//
// 放行链与 GmSetPlayerLevel(消息号 175)相同(cpp/nodes/gate/SECURITY.md §3):
//  1. gate 按消息号拦(gate_gm_client_messages.h),GATE_RUN_MODE 不是 dev / test 就回 kFeatureUnavailable;
//  2. 这里按 MATCH_RUN_MODE 再拦一次(svc.ServiceContext.GmClientRpcAllowed),防绕开 gate 直连 match 的 gRPC。
//
// 生产部署不注入任何 *_RUN_MODE,两道都按 prod 关闭,没有配置项能打开。
//
// 推进的做法:把赛季时钟拨到当前阶段的结束时刻,调定时推进同一个入口 AdvanceTournamentSeason
// (nowOverrideMs = 该时刻)。每一步走的都是生产代码:报名截止转海选、海选截止排对阵树、淘汰赛到期裁决并结算、
// 展示期满开下一赛季。代价是本赛季之后的时间点整体后移(推一整圈约 56 天),写入口只看阶段不看时间,不影响玩法;
// 时间上的副作用见上面设计文档。
// 还有对局已就绪或在打时,权威层在切阶段的同一事务里拒绝(authority.ErrTournamentGamesInFlight),这里回「对局未就绪」,
// 打完再推:检查与切换在同一把赛季锁下,没有先查后切的空窗。

import (
	"context"
	"errors"

	"match/internal/authority"
	"match/internal/constants"
	"match/internal/svc"

	"github.com/zeromicro/go-zero/core/logx"
	matchpb "proto/match"
	"shared/generated/pb/table"
)

// tipGmClientRpcRefused 与 gate、scene 拒 GM 客户端指令回的是同一个码。
var tipGmClientRpcRefused = uint32(table.CommonError_kFeatureUnavailable)

// tournamentStageStore 是 GM 推进用到的两个权威入口(*authority.Store 实现),单测换成内存替身。
type tournamentStageStore interface {
	LoadTournamentOverview(ctx context.Context, playerID uint64, includeHistory bool) (*matchpb.GetTournamentOverviewResponse, error)
	AdvanceTournamentSeason(ctx context.Context, nowOverrideMs uint64, idAlloc func(count int) ([]uint64, error)) error
}

func (l *TournamentLogic) GmAdvanceTournamentStage(in *matchpb.GmAdvanceTournamentStageRequest) (*matchpb.GmAdvanceTournamentStageResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if l.svcCtx == nil || !l.svcCtx.GmClientRpcAllowed {
		// 走到这里说明请求绕开了 gate 的第一道锁(或 gate 是 dev 而 match 不是):留痕。
		l.Errorf("[tournament] GmAdvanceTournamentStage refused player=%d: GM client RPCs are closed unless %s is dev or test",
			playerID, svc.MatchRunModeEnv)
		return &matchpb.GmAdvanceTournamentStageResponse{ErrorMessage: tournamentTip(tipGmClientRpcRefused)}, nil
	}
	if playerID == 0 || l.svcCtx.Authority == nil || l.svcCtx.BattleIDGen == nil {
		return &matchpb.GmAdvanceTournamentStageResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	return advanceTournamentStageByGm(l.ctx, l.svcCtx.Authority, tournamentIDAllocator(l.svcCtx), playerID, in), nil
}

// advanceTournamentStageByGm 是 GM 推进的本体:调用方看到的(赛季, 阶段)与现状一致才推进一步,回推进之后的赛季。
// 不一致回 ErrTournamentStageClosed 和现状,调用方据此重读再决定:重发不会连推两步,定时推进先走了一步也不会被跳过。
func advanceTournamentStageByGm(ctx context.Context, store tournamentStageStore, idAlloc func(count int) ([]uint64, error),
	playerID uint64, in *matchpb.GmAdvanceTournamentStageRequest) *matchpb.GmAdvanceTournamentStageResponse {
	logger := logx.WithContext(ctx)
	before, err := store.LoadTournamentOverview(ctx, playerID, false)
	if err != nil {
		logger.Errorf("[tournament] GmAdvanceTournamentStage read failed player=%d: %v", playerID, err)
		return &matchpb.GmAdvanceTournamentStageResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}
	}
	season := before.GetCurrentSeason()
	stageEndMs := tournamentStageEndMs(season)
	if season.GetSeasonId() != in.GetSeasonId() || season.GetStage() != in.GetExpectedStage() || stageEndMs == 0 {
		return &matchpb.GmAdvanceTournamentStageResponse{ErrorMessage: tournamentTip(constants.ErrTournamentStageClosed), Season: season}
	}
	if err = store.AdvanceTournamentSeason(ctx, stageEndMs, idAlloc); errors.Is(err, authority.ErrTournamentGamesInFlight) {
		return &matchpb.GmAdvanceTournamentStageResponse{ErrorMessage: tournamentTip(constants.ErrTournamentMatchNotReady), Season: season}
	} else if err != nil {
		logger.Errorf("[tournament] GmAdvanceTournamentStage advance failed player=%d season=%d stage=%s: %v",
			playerID, season.GetSeasonId(), season.GetStage(), err)
		return &matchpb.GmAdvanceTournamentStageResponse{ErrorMessage: tournamentTip(constants.ErrInternal), Season: season}
	}
	after, err := store.LoadTournamentOverview(ctx, playerID, false)
	if err != nil {
		logger.Errorf("[tournament] GmAdvanceTournamentStage read after advance failed player=%d: %v", playerID, err)
		return &matchpb.GmAdvanceTournamentStageResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}
	}
	next := after.GetCurrentSeason()
	if next.GetSeasonId() == season.GetSeasonId() && next.GetStage() == season.GetStage() {
		// 时钟已拨到阶段结束时刻却没走动:权威层的推进条件与这里对不上了。报内部错误,别让调用方以为推进了。
		logger.Errorf("[tournament] GmAdvanceTournamentStage did not move season=%d stage=%s at now=%d",
			season.GetSeasonId(), season.GetStage(), stageEndMs)
		return &matchpb.GmAdvanceTournamentStageResponse{ErrorMessage: tournamentTip(constants.ErrInternal), Season: next}
	}
	logger.Infof("[tournament] GmAdvanceTournamentStage player=%d season=%d %s -> season=%d %s",
		playerID, season.GetSeasonId(), season.GetStage(), next.GetSeasonId(), next.GetStage())
	return &matchpb.GmAdvanceTournamentStageResponse{ErrorMessage: tournamentTip(0), Season: next}
}

// tournamentStageEndMs 返回当前阶段的结束时刻,也就是定时推进把赛季推到下一阶段的那一刻;阶段不认识回 0。
func tournamentStageEndMs(season *matchpb.TournamentSeasonView) uint64 {
	switch season.GetStage() {
	case matchpb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION:
		return season.GetQualifierStartMs()
	case matchpb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER:
		return season.GetKnockoutStartMs()
	case matchpb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT:
		return season.GetSettleStartMs()
	case matchpb.TournamentStage_TOURNAMENT_STAGE_SETTLED:
		return season.GetEndMs()
	}
	return 0
}
