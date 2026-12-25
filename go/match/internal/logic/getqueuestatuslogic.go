package logic

import (
	"context"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"match/internal/svc"

	battlepb "proto/battle"
	matchpb "proto/match"

	"github.com/zeromicro/go-zero/core/logx"
)

type GetQueueStatusLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
}

func NewGetQueueStatusLogic(ctx context.Context, svcCtx *svc.ServiceContext) *GetQueueStatusLogic {
	return &GetQueueStatusLogic{
		ctx:    ctx,
		svcCtx: svcCtx,
		Logger: logx.WithContext(ctx),
	}
}

// GetQueueStatus 查询排队状态。QueueState 映射 SQL 票据状态:
//
//	没有票据 / state 0 / state 4 -> QUEUE_STATE_NOT_QUEUED
//	state 1                      -> QUEUE_STATE_QUEUED
//	state 2                      -> QUEUE_STATE_MATCHED(成局已提交,备战中)
//	state 3                      -> QUEUE_STATE_READY(战斗已建,等 BattleStartS2C);终局已结算的票在这里释放
//	QUEUE_STATE_ENTERING         -> 场景类匹配预留的进场态,回合制(含二期 5v5)
//	                                无进场步骤,不产生;保留枚举以兼容场景匹配。
func (l *GetQueueStatusLogic) GetQueueStatus(in *matchpb.GetQueueStatusRequest) (*matchpb.GetQueueStatusResponse, error) {
	playerId := authoritativePlayerID(l.ctx, in.PlayerId)
	if playerId == 0 {
		return &matchpb.GetQueueStatusResponse{
			State: matchpb.QueueState_QUEUE_STATE_NOT_QUEUED,
		}, nil
	}
	if in.RequestId != "" {
		if parsed, e := uuid.Parse(in.RequestId); e != nil || parsed == uuid.Nil || parsed.String() != in.RequestId {
			return nil, status.Error(codes.InvalidArgument, "invalid match request id")
		}
	}
	// 撤销墓碑,或请求号的原件是角色过户前的主人留下的:都按「不会再入队」回(authority.QueueRequestClosed)。
	cancelled, e := l.svcCtx.Authority.QueueRequestClosed(l.ctx, playerId, in.RequestId)
	if e != nil {
		return nil, e
	}
	t, e := l.svcCtx.Authority.Ticket(l.ctx, playerId)
	if e != nil {
		return nil, e
	}
	// 上一局结清了就在这里放票(限时,放不成只记日志)。没放掉就照实回这张票的状态,客户端按 retry_after_ms 再问。
	releaseFinishedTicket(l.ctx, l.svcCtx, t)
	if t == nil || t.State == 0 || t.State == 4 {
		return &matchpb.GetQueueStatusResponse{State: matchpb.QueueState_QUEUE_STATE_NOT_QUEUED, RequestCancelled: cancelled}, nil
	}
	n, e := l.svcCtx.Authority.Now(l.ctx)
	if e != nil {
		return nil, e
	}
	state := matchpb.QueueState_QUEUE_STATE_MATCHED
	if t.State == 1 {
		state = matchpb.QueueState_QUEUE_STATE_QUEUED
	} else if t.State == 3 {
		state = matchpb.QueueState_QUEUE_STATE_READY
	}
	queuedSec := uint32((n - min(n, t.EnqueuedMs)) / 1000)
	resp := &matchpb.GetQueueStatusResponse{
		State:            state,
		QueueTicket:      t.Ticket,
		BattleId:         t.FormationId,
		SelectedRegion:   t.SelectedRegion,
		QueuedSeconds:    queuedSec,
		RetryAfterMs:     3000,
		RequestCancelled: cancelled,
	}
	if t.Mode == uint32(matchpb.MatchMode_MATCH_MODE_PVP_TEAM) {
		cat := l.svcCtx.ActiveRanked()
		resp.WaitPromptSeconds = cat.WaitPromptSeconds()
		resp.CurrentRatingSpread = cat.RankedCurve().SpreadPoints(int64(queuedSec))
		resp.TeamSize = t.TeamSize
		if len(t.RankedContext) > 0 {
			var rctx battlepb.RankedMatchContext
			if proto.Unmarshal(t.RankedContext, &rctx) == nil {
				resp.SeasonId = rctx.GetSeasonId()
			}
		}
	} else if t.Mode == uint32(matchpb.MatchMode_MATCH_MODE_SKILL_CLONE) ||
		t.Mode == uint32(matchpb.MatchMode_MATCH_MODE_POLARITY_5V5) ||
		t.Mode == uint32(matchpb.MatchMode_MATCH_MODE_1V1) ||
		t.Mode == uint32(matchpb.MatchMode_MATCH_MODE_5V5) ||
		(t.Mode == uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM) && t.TeamSize > 1) {
		// 冷启动防鬼服：一切需等待凑真人的排队池统一在 120 秒下发转单人试炼引导秒数。
		resp.WaitPromptSeconds = l.svcCtx.ActiveRanked().WaitPromptSeconds()
		resp.TeamSize = t.TeamSize
	}
	return resp, nil
}
