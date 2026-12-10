package clientplayerloginlogic

import (
	"context"
	"time"

	"login/internal/svc"
	login_proto_common "proto/common/base"
	dspb "proto/data_service"

	"github.com/zeromicro/go-zero/core/logx"
)

// 按删除名单把角色挡在外面之前,先向存档对一次账(docs/design/role-appearance-directory-projection.md §3.5)。
//
// 账号目录里的外观是存档的派生副本,靠 scene 在存盘提交之后和每次载入时触发的投影来维护。login 拿这份副本下两个把人挡在外面的
// 决定:选角列表不列出、EnterGame 不许进。副本一旦停在一个后来被加进删除名单的旧外观上,角色就进不去;进不去就不会再载入,
// scene 的载入对账也就跑不到,这个错自己好不了。所以这两个决定不能只凭副本下:先请 data_service 按存档投影一次,
// 再按重读到的值判断。
//
// 只有副本落在删除名单里才会走到这里,正常登录、正常进游戏一次调用都不多。

// removedAppearanceRecheckBudget 是 Login 角色列表那一次对账(逐个投影,再重读一次目录)合起来的预算。
// 超时不留后患:投影的截止时间跟着这份预算走(gRPC 把调用方的截止时间带到服务端),到点 data_service 那边也停手;
// 投影幂等,没做完的那一次不用收拾,副本还落在删除名单里的话,下次登录再对一次。
const removedAppearanceRecheckBudget = time.Second

// rolesAfterRemovedAppearanceRecheck 给 Login 的角色列表用。players 里没有哪个角色的外观副本落在删除名单里时原样返回。
// 否则逐个请 data_service 按存档投影;只要有一个副本被改写,就重读一次目录,返回重读到的列表。
//
// 这是展示路径上的自愈,失败不拦登录:投影没成、重读没成都返回原列表,那名角色这一次照旧不列出,下次登录再对。
// 没接投影(单测替身)时不对账,按副本判断。
func rolesAfterRemovedAppearanceRecheck(ctx context.Context, sc *svc.ServiceContext, account string,
	players []*login_proto_common.AccountSimplePlayer) []*login_proto_common.AccountSimplePlayer {
	if sc.RoleAppearances == nil || !anyRemovedAppearance(players) {
		return players
	}
	recheckCtx, cancel := context.WithTimeout(ctx, removedAppearanceRecheckBudget)
	defer cancel()

	copyRewritten := false
	for _, p := range players {
		if !removedCharacterAppearance(p.GetAppearanceId()) {
			continue
		}
		updated, err := sc.RoleAppearances.ProjectRoleAppearance(recheckCtx, p.GetPlayerId(), p.GetAppearanceId())
		if err != nil {
			logx.WithContext(ctx).Errorf("[role-appearance] role list recheck failed, the role stays hidden this time: player_id=%d directory_appearance=%s err=%v",
				p.GetPlayerId(), p.GetAppearanceId(), err)
			continue
		}
		if updated {
			copyRewritten = true
			logx.WithContext(ctx).Infof("[role-appearance] directory copy corrected before listing roles: player_id=%d stale_appearance=%s",
				p.GetPlayerId(), p.GetAppearanceId())
		}
	}
	if !copyRewritten {
		return players
	}
	fresh, err := readAccountDirectory(recheckCtx, sc, account, false)
	if err != nil {
		logx.WithContext(ctx).Errorf("[role-appearance] role list reread after recheck failed, corrected roles show up on the next login: account=%s err=%v",
			account, err)
		return players
	}
	return fresh.GetSimplePlayers().GetPlayers()
}

func anyRemovedAppearance(players []*login_proto_common.AccountSimplePlayer) bool {
	for _, p := range players {
		if removedCharacterAppearance(p.GetAppearanceId()) {
			return true
		}
	}
	return false
}

// recheckRemovedAppearance 给 EnterGame 用。ownership 的外观副本落在删除名单里:先请 data_service 按存档投影,
// 再强读一次归属,返回重读到的那一份。调用方之后的检查(账号、注销、删除名单、交易冻结)都落在返回值上。
//
// 投影或重读没成就回错误,调用方按目录故障拒绝这一次:确认不了就不放行(副本可能是对的,角色的外观确实在删除名单里),
// 也不把「没对上账」说成「没有这名角色」,玩家重试即可。
// 投影成了就一定重读,不看它回的「是否改写」:别的请求(同账号另一条连接的 Login)可能刚好抢先改写了副本。
// 没接投影(单测替身)时原样返回,按副本判断。
func (l *EnterGameLogic) recheckRemovedAppearance(ctx context.Context, ownership *dspb.AccountRoleOwnership) (*dspb.AccountRoleOwnership, error) {
	projector := l.svcCtx.RoleAppearances
	if projector == nil {
		return ownership, nil
	}
	player, staleAppearance := ownership.GetRole().GetPlayerId(), ownership.GetRole().GetAppearanceId()
	if _, err := projector.ProjectRoleAppearance(ctx, player, staleAppearance); err != nil {
		logx.WithContext(ctx).Errorf("[role-appearance] entry recheck failed, entry refused this time: player_id=%d directory_appearance=%s err=%v",
			player, staleAppearance, err)
		return nil, err
	}
	fresh, err := l.lookupEnteringRole(ctx, player)
	if err != nil {
		logx.WithContext(ctx).Errorf("[role-appearance] ownership reread after entry recheck failed, entry refused this time: player_id=%d err=%v",
			player, err)
		return nil, err
	}
	if current := fresh.GetRole().GetAppearanceId(); current != staleAppearance {
		logx.WithContext(ctx).Infof("[role-appearance] directory copy corrected before entry: player_id=%d stale_appearance=%s committed_appearance=%s",
			player, staleAppearance, current)
	}
	return fresh, nil
}
