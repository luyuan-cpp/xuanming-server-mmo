package logic

import (
	"context"
	"errors"

	"match/internal/authority"
	"match/internal/constants"
	"match/internal/pkg/ctxkeys"
	"match/internal/svc"

	matchpb "proto/match"

	"github.com/zeromicro/go-zero/core/logx"
)

// UnderdogAndShareLogic 负责以弱胜强《最低修为破关录》查询、通用战报回放分享帖（#BR:）与开放式 1V1 切磋约战票预览。
type UnderdogAndShareLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
}

func NewUnderdogAndShareLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnderdogAndShareLogic {
	return &UnderdogAndShareLogic{
		ctx:    ctx,
		svcCtx: svcCtx,
		Logger: logx.WithContext(ctx),
	}
}

func (l *UnderdogAndShareLogic) ListTrialUnderdogSolutions(in *matchpb.ListTrialUnderdogSolutionsRequest) (*matchpb.ListTrialUnderdogSolutionsResponse, error) {
	detail, ok := ctxkeys.GetSessionDetails(l.ctx)
	if !ok || detail.GetPlayerId() == 0 {
		l.Errorf("[underdog] ListTrialUnderdogSolutions missing session identity entry=%d", in.GetJournalEntryId())
		return &matchpb.ListTrialUnderdogSolutionsResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	if l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.ListTrialUnderdogSolutionsResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	if in.GetJournalEntryId() == 0 {
		return &matchpb.ListTrialUnderdogSolutionsResponse{JournalEntryId: 0}, nil
	}
	solutions, err := l.svcCtx.Authority.ListTrialUnderdogSolutions(l.ctx, in.GetJournalEntryId())
	if err != nil {
		l.Errorf("[underdog] ListTrialUnderdogSolutions failed player=%d entry=%d: %v", detail.GetPlayerId(), in.GetJournalEntryId(), err)
		return &matchpb.ListTrialUnderdogSolutionsResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	return &matchpb.ListTrialUnderdogSolutionsResponse{
		JournalEntryId: in.GetJournalEntryId(),
		Solutions:      solutions,
	}, nil
}

func (l *UnderdogAndShareLogic) CreateBattleShareCard(in *matchpb.CreateBattleShareCardRequest) (*matchpb.CreateBattleShareCardResponse, error) {
	detail, ok := ctxkeys.GetSessionDetails(l.ctx)
	if !ok || detail.GetPlayerId() == 0 {
		l.Errorf("[share_report] CreateBattleShareCard missing session identity battle=%d", in.GetBattleId())
		return &matchpb.CreateBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	if in.GetBattleId() == 0 {
		return &matchpb.CreateBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrBattleReportNotFound)}, nil
	}
	if l.svcCtx == nil || l.svcCtx.Authority == nil || l.svcCtx.BattleIDGen == nil {
		return &matchpb.CreateBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	shareID, err := l.svcCtx.BattleIDGen.Generate()
	if err != nil {
		l.Errorf("[share_report] CreateBattleShareCard id generate failed player=%d battle=%d: %v", detail.GetPlayerId(), in.GetBattleId(), err)
		return &matchpb.CreateBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	card, err := l.svcCtx.Authority.CreateBattleShareCard(l.ctx, detail.GetPlayerId(), in.GetBattleId(), shareID)
	switch {
	case errors.Is(err, authority.ErrBattleShareNotEligible):
		return &matchpb.CreateBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrBattleReportNotFound)}, nil
	case err != nil:
		l.Errorf("[share_report] CreateBattleShareCard failed player=%d battle=%d: %v", detail.GetPlayerId(), in.GetBattleId(), err)
		return &matchpb.CreateBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	return &matchpb.CreateBattleShareCardResponse{Card: card}, nil
}

func (l *UnderdogAndShareLogic) GetBattleShareCard(in *matchpb.GetBattleShareCardRequest) (*matchpb.GetBattleShareCardResponse, error) {
	detail, ok := ctxkeys.GetSessionDetails(l.ctx)
	if !ok || detail.GetPlayerId() == 0 {
		l.Errorf("[share_report] GetBattleShareCard missing session identity share=%d", in.GetShareId())
		return &matchpb.GetBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	if in.GetShareId() == 0 {
		return &matchpb.GetBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrBattleReportNotFound)}, nil
	}
	if l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.GetBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	card, err := l.svcCtx.Authority.GetBattleShareCard(l.ctx, in.GetShareId())
	switch {
	case errors.Is(err, authority.ErrSharedBattleReportNotFound):
		return &matchpb.GetBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrBattleReportNotFound)}, nil
	case err != nil:
		l.Errorf("[share_report] GetBattleShareCard failed player=%d share=%d: %v", detail.GetPlayerId(), in.GetShareId(), err)
		return &matchpb.GetBattleShareCardResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	return &matchpb.GetBattleShareCardResponse{Card: card}, nil
}

func (l *UnderdogAndShareLogic) GetSharedBattleReplay(in *matchpb.GetSharedBattleReplayRequest) (*matchpb.GetSharedBattleReplayResponse, error) {
	detail, ok := ctxkeys.GetSessionDetails(l.ctx)
	if !ok || detail.GetPlayerId() == 0 {
		l.Errorf("[share_report] GetSharedBattleReplay missing session identity share=%d", in.GetShareId())
		return &matchpb.GetSharedBattleReplayResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	if in.GetShareId() == 0 {
		return &matchpb.GetSharedBattleReplayResponse{ErrorMessage: tipErr(constants.ErrBattleReportNotFound)}, nil
	}
	if l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.GetSharedBattleReplayResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	replay, card, err := l.svcCtx.Authority.GetSharedBattleReplay(l.ctx, in.GetShareId())
	switch {
	case errors.Is(err, authority.ErrSharedBattleReportNotFound):
		return &matchpb.GetSharedBattleReplayResponse{ErrorMessage: tipErr(constants.ErrBattleReportNotFound)}, nil
	case err != nil:
		l.Errorf("[share_report] GetSharedBattleReplay failed player=%d share=%d: %v", detail.GetPlayerId(), in.GetShareId(), err)
		return &matchpb.GetSharedBattleReplayResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	return &matchpb.GetSharedBattleReplayResponse{Replay: replay, Card: card}, nil
}

func (l *UnderdogAndShareLogic) GetOpenChallengeInvite(in *matchpb.GetOpenChallengeInviteRequest) (*matchpb.GetOpenChallengeInviteResponse, error) {
	detail, ok := ctxkeys.GetSessionDetails(l.ctx)
	if !ok || detail.GetPlayerId() == 0 {
		l.Errorf("[challenge] GetOpenChallengeInvite missing session identity challenge=%d", in.GetChallengeId())
		return &matchpb.GetOpenChallengeInviteResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	if in.GetChallengeId() == 0 {
		return &matchpb.GetOpenChallengeInviteResponse{ErrorMessage: tipErr(constants.ErrChallengeExpired)}, nil
	}
	if l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.GetOpenChallengeInviteResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	inv, err := l.svcCtx.Authority.PreviewChallengeInvite(l.ctx, in.GetChallengeId(), detail.GetPlayerId())
	switch {
	case errors.Is(err, authority.ErrChallengeNotTarget):
		return &matchpb.GetOpenChallengeInviteResponse{ErrorMessage: tipErr(constants.ErrChallengeNotTarget)}, nil
	case errors.Is(err, authority.ErrChallengeExpired):
		return &matchpb.GetOpenChallengeInviteResponse{ErrorMessage: tipErr(constants.ErrChallengeExpired)}, nil
	case err != nil:
		l.Errorf("[challenge] GetOpenChallengeInvite failed player=%d challenge=%d: %v", detail.GetPlayerId(), in.GetChallengeId(), err)
		return &matchpb.GetOpenChallengeInviteResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	challengerName := challengePublicName(l.ctx, l.svcCtx, inv.GetChallengerPlayerId())
	notice := globalChallengeInvitationNotice(inv, challengerName)
	notice.OpenShareTicket = inv.GetTargetPlayerId() == 0
	return &matchpb.GetOpenChallengeInviteResponse{Invite: notice}, nil
}
