package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"

	base "proto/common/base"
	"shared/accountdirectory"
)

// roleAppearanceProjectRounds 是一次投影最多跑几轮「读权威 → 写目录」。正常一轮(目录已是权威值)或两轮(写了一次,
// 复核时权威没再变)就结束;连着几轮都撞上新的提交只可能是别处出了问题,回「稍后重放」让调用方退避重试。
const roleAppearanceProjectRounds = 3

// UpdateRoleAppearance 把角色**已提交**的永久外观投影到账号目录(account_role.role_proto),
// 登录侧拿目录里这份副本展示选角列表、判断角色形象是否已下架(docs/design/role-appearance-directory-projection.md)。
//
// 写进目录的值只取自权威(存档库 player_store 的资料行),不取请求带来的 triggerAppearanceID:请求只是
// 「这名角色的外观可能变了,请对一下」的触发。这样重发、迟到、从上一个持有节点发来的旧请求、两个节点的请求乱序到达,
// 都只会把目录刷成这一刻的已提交值,不会把新外观盖回旧的;调用方也无从把一个没提交的值写进目录。
//
// 读权威与锁目录行不在同一个事务里(两个库,也不该锁着目录行去等存档库的读名额),中间可能插进一次新的提交和它的投影,
// 这时本次的写就把目录写回了旧值。所以写了之后再读一次权威复核,变了就再投一轮;没写(目录已是读到的值)不用复核 ——
// 没写就没有盖掉任何东西,之后提交的外观有它自己的触发。
// 残余:进程恰好死在「写回旧值」与复核之间,目录停在旧值上,等下一次触发(玩家下次载入的对账、下一次改外观)改正。
//
// 外观不属于护栏状态:不动 owner_revision 与 fence_version,在线会话与入场登记不受影响。
func (s *AccountDirectoryStore) UpdateRoleAppearance(ctx context.Context, playerID uint64, triggerAppearanceID string) (bool, error) {
	if playerID == 0 || triggerAppearanceID == "" {
		return false, fmt.Errorf("%w: player_id and appearance_id must be non-empty", accountdirectory.ErrInvalid)
	}
	projected := "" // 本次调用最后写进目录的值;空 = 还没写过
	for round := 0; round < roleAppearanceProjectRounds; round++ {
		committed, err := s.committedRoleAppearance(ctx, playerID)
		if err != nil {
			return false, err
		}
		if committed == "" || committed == projected {
			break // 存档里没有外观(角色没建完、老存档):目录保留建角时写下的值;或者复核通过
		}
		wrote, err := s.writeRoleAppearance(ctx, playerID, committed)
		if err != nil {
			return false, err
		}
		if !wrote {
			break // 目录已是这一刻的已提交值(或角色已删除)
		}
		projected = committed
		if round == roleAppearanceProjectRounds-1 {
			return false, fmt.Errorf("%w: role appearance of player %d kept changing while it was projected", accountdirectory.ErrRetryLater, playerID)
		}
	}
	if projected != "" && projected != triggerAppearanceID {
		// 不是错误:触发来自更早的一次提交(迟到的重试、上一个持有节点),目录跟的是权威值。
		logx.Infof("[role-appearance] projected the committed appearance, not the one the trigger carried: player_id=%d committed=%q trigger=%q",
			playerID, projected, triggerAppearanceID)
	}
	return projected != "", nil
}

// committedRoleAppearance 强读存档里已提交的永久外观。没有存档(角色不存在或没建完)或存档里没有外观时回空串。
// 读不到回错误,不能当成没有:那会让一次投影无声地什么都不做。
func (s *AccountDirectoryStore) committedRoleAppearance(ctx context.Context, playerID uint64) (string, error) {
	row, err := s.ReadPlayerStoreProfile(ctx, playerID)
	if err != nil || row == nil {
		return "", err
	}
	return row.Player.GetProfileComponent().GetAppearanceId(), nil
}

// writeRoleAppearance 锁住目录里的角色行,外观与 appearanceID 不同就改写。返回是否改写了;角色已删除或不存在时不写。
func (s *AccountDirectoryStore) writeRoleAppearance(ctx context.Context, playerID uint64, appearanceID string) (bool, error) {
	var updated bool
	err := s.playerTx(ctx, playerID, func(tx *sql.Tx) error {
		owned, _, err := lockFencedOwnership(ctx, tx, playerID)
		if err != nil {
			return err
		}
		if owned == nil || owned.Account == "" {
			return nil // 角色已删除或不存在,不阻断同步收尾
		}
		role, ok := proto.Clone(owned.GetRole()).(*base.AccountSimplePlayer)
		if !ok || role == nil {
			return nil
		}
		if role.GetAppearanceId() == appearanceID {
			return nil
		}
		role.AppearanceId = appearanceID
		raw, err := proto.Marshal(role)
		if err != nil {
			return err
		}
		var now uint64
		if err := tx.QueryRowContext(ctx, "SELECT "+dbNowMsSQL).Scan(&now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE account_role SET role_proto=?,updated_ms=? WHERE player_id=?", raw, now, playerID); err != nil {
			return err
		}
		updated = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return updated, nil
}
