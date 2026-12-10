package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"

	base "proto/common/base"
	"shared/accountdirectory"
)

// roleAppearanceProjectRounds 是一次投影最多写几次目录。正常不写(目录已是权威值)或写一次(复核时权威没再变)就结束;
// 每次写完都要复核,连着几次都撞上新的提交只可能是别处出了问题,回「稍后重放」让调用方退避重试。
const roleAppearanceProjectRounds = 3

// UpdateRoleAppearance 把角色**已提交**的永久外观投影到账号目录(account_role.role_proto),
// 登录侧拿目录里这份副本展示选角列表、判断角色外观是否在删除名单里(docs/design/role-appearance-directory-projection.md)。
//
// 写进目录的值只取自权威(存档库 player_store 的资料行),不取请求带来的 triggerAppearanceID:请求只是
// 「这名角色的外观可能变了,请对一下」的触发。这样重发、迟到、从上一个持有节点发来的旧请求、两个节点的请求乱序到达,
// 都只会把目录刷成这一刻的已提交值,不会把新外观盖回旧的;调用方也无从把一个没提交的值写进目录。
// 读写循环与它的边界见 roleAppearanceProjection.run。
//
// 外观不属于护栏状态:不动 owner_revision 与 fence_version,在线会话与入场登记不受影响。
func (s *AccountDirectoryStore) UpdateRoleAppearance(ctx context.Context, playerID uint64, triggerAppearanceID string) (bool, error) {
	if playerID == 0 || triggerAppearanceID == "" {
		return false, fmt.Errorf("%w: player_id and appearance_id must be non-empty", accountdirectory.ErrInvalid)
	}
	written, err := roleAppearanceProjection{
		readCommitted: func(ctx context.Context) (string, error) { return s.committedRoleAppearance(ctx, playerID) },
		replicaDiffers: func(ctx context.Context, appearanceID string) (bool, error) {
			return s.roleAppearanceReplicaDiffers(ctx, playerID, appearanceID)
		},
		writeReplica: func(ctx context.Context, appearanceID string) (bool, error) {
			return s.writeRoleAppearance(ctx, playerID, appearanceID)
		},
	}.run(ctx)
	if err != nil {
		return false, fmt.Errorf("project role appearance of player %d: %w", playerID, err)
	}
	if written != "" && written != triggerAppearanceID {
		// 不是错误:触发来自更早的一次提交(迟到的重试、上一个持有节点),目录跟的是权威值。
		logx.Infof("[role-appearance] wrote the committed appearance, not the one the trigger carried: player_id=%d written=%q trigger=%q",
			playerID, written, triggerAppearanceID)
	}
	return written != "", nil
}

// roleAppearanceProjection 是一次投影要用的三步。UpdateRoleAppearance 把它们接到存档库与目录分片上,单测直接喂函数。
type roleAppearanceProjection struct {
	// readCommitted 强读存档里已提交的永久外观;空串 = 存档里没有外观,或没有这名角色的存档。
	readCommitted func(ctx context.Context) (string, error)
	// replicaDiffers 不加锁读目录里的外观副本,与 appearanceID 不同才回 true;角色行不在或已删除回 false(不用写)。
	replicaDiffers func(ctx context.Context, appearanceID string) (bool, error)
	// writeReplica 锁住目录行再比一次,不同才改写,返回是否改写了;角色行不在或已删除不写。
	writeReplica func(ctx context.Context, appearanceID string) (bool, error)
}

// run 把存档里的已提交外观投影到目录副本,返回这次最后写进目录的值;空串 = 没写。
//
//   - 先不加锁地比:副本已是存档值(载入对账几乎总是这样)就到此为止,不开写事务。只有不同才锁行,锁内再比一次。
//   - 读权威与写目录不在同一个事务里(两个库,也不该锁着目录行去等存档库的读名额),读到之后、写之前可能插进一次新的提交
//     和它自己的投影,这时本次的写就把目录写回了旧值。所以每次写完都再读一次权威复核:没变就成;变了就按新值再投一轮。
//     没写不用复核:没写就没有盖掉任何东西,之后提交的外观有它自己的触发。
//   - 最后一次写完同样复核,复核通过才算成;roleAppearanceProjectRounds 次写完仍对不上,回 ErrRetryLater 请调用方重放。
//   - 开过写事务之后的任何失败(写本身失败而提交结局未知、复核读存档失败、下一轮不加锁读目录失败、写满轮数)都回
//     ErrRetryLater(gRPC Aborted):目录里可能停着本次刚写下的旧值,而存档新值那一次提交的触发可能早已被确认,没人会再来改。
//     scene 收到 Aborted 把这一条(载入对账也算)升级为退避重放到确认为止;login 的对账失败时按目录故障拒绝或不展示,
//     玩家再试时再对一次。开写事务之前的失败(读存档、不加锁读目录)原样回:本次没写过,目录里不会有本次留下的旧值。
//
// 剩下的边界(设计文档 §5 残余 2):写下旧值之后、复核确认之前,scene 先看到了别的结局 —— 调用方的截止时间先到
// (DeadlineExceeded,data_service 随后回的 Aborted 没人收),或 data_service 恰好退出(调用失败)。变更提交的触发照样重放;
// 载入对账不重放,由下一次载入的对账、下一次改外观、login 的对账改正。
func (p roleAppearanceProjection) run(ctx context.Context) (string, error) {
	committed, err := p.readCommitted(ctx)
	if err != nil {
		return "", err
	}
	written := ""
	writeAttempted := false
	// replayLater 把开过写事务之后的失败包成 ErrRetryLater,原因留在错误链里。
	replayLater := func(cause error) error {
		if !writeAttempted {
			return cause
		}
		return fmt.Errorf("%w: the directory may hold an unconfirmed appearance: %w", accountdirectory.ErrRetryLater, cause)
	}
	for round := 0; round < roleAppearanceProjectRounds; round++ {
		if committed == "" {
			return written, nil // 存档里没有外观(角色没建完、老存档):目录保留建角时写下的值
		}
		differs, err := p.replicaDiffers(ctx, committed)
		if err != nil {
			return "", replayLater(err)
		}
		if !differs {
			return written, nil // 目录已是这一刻的已提交值,或角色已删除
		}
		writeAttempted = true
		wrote, err := p.writeReplica(ctx, committed)
		if err != nil {
			return "", replayLater(err)
		}
		if !wrote {
			return written, nil // 锁内再比已相等(不加锁读之后别的投影刚写成这个值),或角色已删除
		}
		written = committed
		recheck, err := p.readCommitted(ctx)
		if err != nil {
			return "", replayLater(err)
		}
		if recheck == written {
			return written, nil // 复核通过:写下的就是此刻的已提交值
		}
		committed = recheck // 写的时候已经旧了:按新值再投一轮
	}
	return "", fmt.Errorf("%w: role appearance kept changing while it was projected", accountdirectory.ErrRetryLater)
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

// roleAppearanceReplicaDiffers 不加锁强读目录里的角色行,外观副本与 appearanceID 不同才回 true;角色行不在或已删除回 false。
//
// 占这一片的一个读名额(readSlots),读完就还,不带着名额去开写事务。载入对账几乎总是走到这里就结束:
// 不开悲观事务,载入洪峰时不和登录、进游戏、入场登记的事务抢目录分片的连接(K8s 档每片每实例只有约 2 条)。
// 「不同」只是开写事务的理由,不是写的依据:writeRoleAppearance 锁内再比一次。
func (s *AccountDirectoryStore) roleAppearanceReplicaDiffers(ctx context.Context, playerID uint64, appearanceID string) (bool, error) {
	release, err := s.acquireDirectoryRead(ctx, playerID)
	if err != nil {
		return false, err
	}
	defer release()
	owned, err := s.steps.readOwner(ctx, playerID)
	if err != nil {
		return false, err
	}
	if owned == nil || owned.GetAccount() == "" {
		return false, nil
	}
	return owned.GetRole().GetAppearanceId() != appearanceID, nil
}

// writeRoleAppearance 锁住目录里的角色行,外观与 appearanceID 不同就改写,返回是否改写了。
// 角色已删除(account 为空),或不加锁读之后这一行被清掉(lockFencedOwnership 回 ErrMissing)时不写、不报错:
// 没有角色就没有副本要对,与 roleAppearanceReplicaDiffers 对缺行的处理一致;报错只会让调用方重放空转。
func (s *AccountDirectoryStore) writeRoleAppearance(ctx context.Context, playerID uint64, appearanceID string) (bool, error) {
	var updated bool
	err := s.playerTx(ctx, playerID, func(tx *sql.Tx) error {
		owned, _, err := lockFencedOwnership(ctx, tx, playerID)
		if errors.Is(err, accountdirectory.ErrMissing) {
			return nil
		}
		if err != nil {
			return err
		}
		if owned == nil || owned.Account == "" {
			return nil // 角色已删除,不阻断同步收尾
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
