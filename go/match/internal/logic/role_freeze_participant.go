package logic

import (
	"context"

	"match/internal/authority"
	"match/internal/svc"

	"github.com/zeromicro/go-zero/core/logx"
	rfpb "proto/role_fence"
	"shared/rolefence"
)

// RoleFreezeParticipant 是 match 注册的角色护栏参与者,只改 PrepareRoleFreeze:过户被上一局的票挡住时,当场核一次本人的结算、
// 放掉已结清的票再判一遍,不让过户等后台巡检。结算真的还没执行就照旧挡住。
// 放票是独立的事务,试探(dry_run)也会放:与巡检放掉的是同一张票,不是替过户改状态。
type RoleFreezeParticipant struct {
	*rolefence.ParticipantServer
	SvcCtx *svc.ServiceContext
}

func (p RoleFreezeParticipant) PrepareRoleFreeze(ctx context.Context, in *rfpb.PrepareRoleFreezeRequest) (*rfpb.PrepareRoleFreezeResponse, error) {
	// 先走原来的判定:调用方证明在那里核,没核过不碰票。
	out, err := p.ParticipantServer.PrepareRoleFreeze(ctx, in)
	if err != nil || out.GetBlocker() != authority.TicketBlocker {
		return out, err
	}
	player := in.GetState().GetPlayerId()
	ticket, err := releaseFinishedTicket(ctx, p.SvcCtx, player)
	if err != nil {
		logx.WithContext(ctx).Errorf("[match] Finished ticket not released for role freeze: player=%d err=%v", player, err)
		return out, nil
	}
	if ticket.GetState() != 4 {
		return out, nil
	}
	return p.ParticipantServer.PrepareRoleFreeze(ctx, in)
}
