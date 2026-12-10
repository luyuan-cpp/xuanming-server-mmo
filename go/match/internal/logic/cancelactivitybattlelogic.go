package logic

import (
	"context"
	"errors"
	"time"

	"match/internal/authority"
	"match/internal/pkg/ctxkeys"
	"match/internal/svc"
	pb "proto/match"
	"shared/serviceauth"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type CancelActivityBattleLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewCancelActivityBattleLogic(ctx context.Context, sc *svc.ServiceContext) *CancelActivityBattleLogic {
	return &CancelActivityBattleLogic{ctx: ctx, svcCtx: sc}
}
func (l *CancelActivityBattleLogic) CancelActivityBattle(in *pb.CancelActivityBattleRequest) (*pb.CancelActivityBattleResponse, error) {
	if details, client := ctxkeys.GetSessionDetails(l.ctx); client && details != nil {
		return nil, status.Error(codes.PermissionDenied, "clients cannot cancel an internal activity battle launch original")
	}
	if l.svcCtx == nil || l.svcCtx.GuildCallAuth == nil || len(l.svcCtx.GuildCallSecret) < 32 {
		return nil, status.Error(codes.Unavailable, "activity cancel dedicated signing dependency not ready")
	}
	method := pb.MatchInternal_CancelActivityBattle_FullMethodName
	caller, err := l.svcCtx.GuildCallAuth.Verify(l.ctx, method, in)
	if err != nil || caller != "guild" {
		return nil, status.Error(codes.PermissionDenied, "activity cancel caller proof invalid")
	}
	original := in.GetOriginal()
	if validateStartActivityBattle(original) != "" || original.GetRequestId() == 0 || original.GetActivityContext().GetLaunchRequestId() != original.RequestId {
		return nil, status.Error(codes.InvalidArgument, "activity cancel is missing the complete original launch identity")
	}
	payload, err := activityStartPayload(original)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "original launch payload invalid")
	}
	digest, err := serviceauth.Digest(in)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "original cancel digest invalid")
	}
	out, err := l.svcCtx.Authority.CancelActivity(l.ctx, &pb.MatchDirectIntentRecord{Kind: 2, OwnerId: original.ActivityContext.GuildId, RequestLow: original.RequestId}, payload)
	if err != nil {
		if errors.Is(err, authority.ErrDirectConflict) {
			return nil, status.Error(codes.FailedPrecondition, "original launch payload conflicts with the persisted intent")
		}
		return nil, status.Error(codes.Unavailable, "original activity cancel commit outcome not yet confirmed")
	}
	out.RequestDigest = digest
	if err = serviceauth.Sign(method+"/reply", out, "match", l.svcCtx.GuildCallSecret, uint64(time.Now().UnixMilli())); err != nil {
		return nil, status.Error(codes.Unavailable, "failed to sign the activity cancel receipt")
	}
	return out, nil
}
