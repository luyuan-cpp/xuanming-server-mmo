package logic

import (
	"context"

	"match/internal/authority"
	"match/internal/svc"

	"github.com/zeromicro/go-zero/core/logx"
	rfpb "proto/role_fence"
	"shared/rolefence"
)

// RoleFreezeParticipant 是 match 注册的角色护栏参与者,只改 PrepareRoleFreeze:过户被已经结清、只是后台还没来得及收的东西挡住时,
// 当场向收件箱核一次、清掉再判一遍,不让过户等后台。两样:上一局的票(结算已执行、票还没放),在途的个人结算(已执行、发件箱还没查到)。
// 真的还没执行就照旧挡住。
//
// 清理是独立的事务,试探(dry_run)也会做:做的是巡检与发件箱迟早要做的同一件事,不是替过户改状态。两样都限时
// (finishedTicketReleaseContext,最多用掉调用方剩余时间的一半),收件箱慢的时候照旧在截止时间内回原来的挂起结论。
type RoleFreezeParticipant struct {
	*rolefence.ParticipantServer
	SvcCtx *svc.ServiceContext
}

func (p RoleFreezeParticipant) PrepareRoleFreeze(ctx context.Context, in *rfpb.PrepareRoleFreezeRequest) (*rfpb.PrepareRoleFreezeResponse, error) {
	// 先走原来的判定:调用方证明在那里核,没核过什么都不碰。挂起判定先看票、再看在途结算,所以最多清两次。
	out, err := p.ParticipantServer.PrepareRoleFreeze(ctx, in)
	for round := 0; round < 2 && err == nil && p.clearSettled(ctx, in.GetState().GetPlayerId(), out.GetBlocker()); round++ {
		out, err = p.ParticipantServer.PrepareRoleFreeze(ctx, in)
	}
	return out, err
}

// clearSettled 把 blocker 这一项里已经结清的当场清掉。回 true 表示清掉了,值得再判一遍;做不成只记日志,保留原来的挂起结论。
func (p RoleFreezeParticipant) clearSettled(ctx context.Context, player uint64, blocker string) bool {
	switch blocker {
	case authority.TicketBlocker:
		tickets, err := releaseFinishedTickets(ctx, p.SvcCtx, player)
		if err != nil {
			logx.WithContext(ctx).Errorf("[match] Ticket not read for role freeze; keeping the pending answer: player=%d err=%v", player, err)
			return false
		}
		return tickets[player].GetState() == 4
	case authority.SettlementBlocker:
		if p.SvcCtx.RefreshPlayerSettlements == nil {
			return false
		}
		call, cancel := finishedTicketReleaseContext(ctx)
		defer cancel()
		confirmed, err := p.SvcCtx.RefreshPlayerSettlements(call, player)
		if err != nil {
			logx.WithContext(ctx).Errorf("[match] In-flight settlements not confirmed for role freeze; keeping the pending answer: player=%d err=%v", player, err)
		}
		return confirmed > 0
	}
	return false
}
