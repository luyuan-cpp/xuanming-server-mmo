package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"match/internal/metrics"
	pb "proto/match"
	"shared/accountdirectory"
	"shared/assetop"
	"shared/authoritysql"
	"shared/rolefence"
	"shared/roleidentity"

	"github.com/go-sql-driver/mysql"
	"github.com/zeromicro/go-zero/core/logx"
)

var ErrOriginalPlayer = errors.New("original match session role ownership no longer valid")

// ErrForeignOriginal:会话已按护栏核对为角色现主人,但查到的持久原件记的是此前的主人(角色过户前留下的)。
// 包着 ErrOriginalPlayer,按它判断的调用方行为不变;恢复查询据此给确定结论(TeamMatchIntentForeign),不当故障。
var ErrForeignOriginal = fmt.Errorf("%w: original belongs to the role's previous owner", ErrOriginalPlayer)

// ConfigureRoleFence 只在装配时调用。角色归属锁本库的护栏副本(docs/design/horizontal-scale-logical-db.md §3),
// 目录只有 data_service 连,这里不跨库读。副本表由 -migrate 建,这里只读核形状。
// states 是目录的权威状态:副本判不了时经它自愈,事务外读 home_zone 也走它。admissions 校验入场登记。
func (s *Store) ConfigureRoleFence(ctx context.Context, states rolefence.StateReader, admissions rolefence.AdmissionVerifier) error {
	if states == nil || admissions == nil {
		return errors.New("match role fence is missing the directory client")
	}
	if err := rolefence.VerifySchema(ctx, s.DB); err != nil {
		return err
	}
	s.fence = rolefence.NewGuard(s.DB, states)
	s.fenceStates, s.admissions = states, admissions
	s.roleGuard = lockOriginalFences
	// 独立状态机测试会预先注入入场替身,这里不覆盖。
	if s.entryGuard == nil {
		s.entryGuard = s.requireEntryOriginalsTx
	}
	return nil
}

// fencedTxAttempts 是一笔事务最多做几次。取 2,与聚宝斋的合同事务一致:等锁一次最多 1 秒,玩家请求限时 4 秒,再多就赶不上回包。
const fencedTxAttempts = 2

// rollbackCause 取库报的错误号;没有错误号就是连接在提交前断开。
func rollbackCause(err error) string {
	var sqlErr *mysql.MySQLError
	if errors.As(err, &sqlErr) {
		return strconv.Itoa(int(sqlErr.Number))
	}
	return "aborted"
}

// Fenced 跑一段自己开事务、自己回滚的事务体。副本判不了时事务体回 *rolefence.StaleError,这里读权威状态写入副本再跑一次。
// RPC 只发生在两次尝试之间,事务里不调 RPC。第二次还判不了就是真实拒绝,回 ErrOriginalPlayer。
// 目录里没有这名角色同样是 ErrOriginalPlayer,和旧的 account_role 缺行一样。
//
// 事务因死锁、等锁超时、写冲突或提交前断连被整笔回滚时,整笔再做一次;提交结局未知的不重做(docs/design/infra-reconnect-overview.md §1.3)。
// 所以 attempt 必须能从头再做一遍:每次开新事务,外层变量只赋值不累加,提交成功之前不把结果交出去。
func (s *Store) Fenced(ctx context.Context, attempt func() error) error {
	var rolledBack error
	err := s.fence.RunTx(ctx, func() error {
		return assetop.RetryTx(ctx, fencedTxAttempts, authoritysql.IsRetryableTxError, func() error {
			err := attempt()
			if authoritysql.IsRetryableTxError(err) {
				rolledBack = err
				metrics.ObserveTxRollback(rollbackCause(err))
			}
			return err
		})
	})
	if rolledBack != nil {
		// caller 字段是调用 Fenced 的那一行,据此知道是哪一笔事务。
		logx.WithContext(ctx).WithCallerSkip(1).Errorf("[match] transaction was rolled back by a conflict: %v; final result: %v", rolledBack, err)
	}
	if errors.Is(err, rolefence.ErrRoleNotFound) {
		return ErrOriginalPlayer
	}
	return err
}

// VerifyOriginalOwner 是客户端入口的归属预检(docs/design/gate-online-identity.md §9.3):不加锁读本库护栏副本,
// 判 ctx 里原会话身份的角色此刻是否仍归它。战报列表与回放、作战脚本列表这些只读方法不经 Fenced,这是它们唯一的归属检查;
// 排队、应战、组队、网络探测等写入仍在提交点持副本行锁按同一份原件复核。
//
// 只判归属、不看冻结(rolefence.CheckOwner)。确定不归(已换主、已删、目录里没有)回 ErrOriginalPlayer;
// 其余错误是这一次判不了,入口按可重试处理。
func (s *Store) VerifyOriginalOwner(ctx context.Context) error {
	original, ok := roleidentity.Original(ctx)
	if !ok || s == nil || s.fence == nil {
		return ErrOriginalPlayer
	}
	err := s.fence.VerifyOwner(ctx, rolefence.Expect{PlayerID: original.Role.GetPlayerId(), Account: original.Account, OwnerRevision: original.OwnerRevision, Reject: ErrOriginalPlayer})
	if errors.Is(err, rolefence.ErrRoleNotFound) {
		return ErrOriginalPlayer
	}
	return err
}

// OwnerRejected 判 VerifyOriginalOwner 的错误是不是确定不归;为假就是这一次判不了。
func OwnerRejected(err error) bool { return errors.Is(err, ErrOriginalPlayer) }

// lockOriginalFences 按 player_id 升序锁全部原件的副本行,先于所有匹配票、成局、意图行。
// 原件必须带完整身份:修订号 0 在 Expect 里的意思是「没有原身份」,这里不能放进去。
func lockOriginalFences(ctx context.Context, tx *sql.Tx, originals []*pb.MatchAuthorityTicketRecord) error {
	expects := make([]rolefence.Expect, 0, len(originals))
	for _, original := range originals {
		if original == nil || original.PlayerId == 0 || !accountdirectory.ValidAccount(original.OwnerAccount) || original.OwnerRevision == 0 {
			return ErrOriginalPlayer
		}
		expects = append(expects, rolefence.Expect{PlayerID: original.PlayerId, Account: original.OwnerAccount, OwnerRevision: original.OwnerRevision, Reject: ErrOriginalPlayer})
	}
	_, err := rolefence.LockAll(ctx, tx, expects...)
	return err
}

// lockRoleFences 按 player_id 升序锁住这些人的护栏副本行,先于本事务的一切业务行,回其中已经注销的。战果入账(ApplyRating、ApplyRankedRating、
// ApplyJianghuDuelBattleResult)和生死战书的应答(MutateJianghuDuelInvite)第一步都调它:不给注销的人写任何行,写给对手的行里不留他的名字
// (docs/design/account-deletion.md §6.2)。
//
// 战果平时几秒就入账,注销有冷静期,只有结果消费停了很久才会等到他注销以后。要持锁,不能只读一眼:他的收尾每一批也先锁这一行,
// 所以要么等我们提交、把刚写的一起清掉,要么先提交、我们看得到墓碑。
//
// 只给「这些人的副本早就锁过」的事务用:没有副本行的锁不住,这里当作没注销。成局、下战书时都锁过,行又从不删除,所以不会缺。
// 第一次碰到这个人的入口要用 rolefence.LockAll,缺行由 Fenced 补上再来(captureChallengeOriginals)。
// 也不看冻结:冻结中的人照常入账、照常应答,写下的行随后的收尾会清;战书成局时还要核全员。
func lockRoleFences(ctx context.Context, tx *sql.Tx, players []uint64) (map[uint64]bool, error) {
	removed := map[uint64]bool{}
	for _, player := range slices.Compact(slices.Sorted(slices.Values(players))) {
		fence, err := rolefence.Lock(ctx, tx, player)
		if errors.Is(err, rolefence.ErrMissing) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if fence.Account == "" {
			removed[player] = true
		}
	}
	return removed, nil
}

// 角色P按uint64升序，先于所有匹配票/成局/意图行。测试只可显式注入独立目录替身。
func (s *Store) lockOriginalPlayers(ctx context.Context, tx *sql.Tx, originals []*pb.MatchAuthorityTicketRecord) error {
	if s == nil || s.roleGuard == nil || len(originals) == 0 {
		return ErrOriginalPlayer
	}
	return s.roleGuard(ctx, tx, originals)
}

func originalPlayer(ctx context.Context, player uint64) *pb.MatchAuthorityTicketRecord {
	original, ok := roleidentity.Original(ctx)
	if !ok || original.Role.GetPlayerId() != player {
		return &pb.MatchAuthorityTicketRecord{PlayerId: player}
	}
	return &pb.MatchAuthorityTicketRecord{PlayerId: player, OwnerAccount: original.Account, OwnerRevision: original.OwnerRevision}
}

func (s *Store) lockActor(ctx context.Context, tx *sql.Tx, player uint64) error {
	return s.lockOriginalPlayers(ctx, tx, []*pb.MatchAuthorityTicketRecord{originalPlayer(ctx, player)})
}

// 只用于首次创建邀请的新对端捕获；重放/应答必须沿持久原件，不能再次调用它补新owner。
// 对端副本缺行时回 StaleError,由 Fenced 在事务外自愈后重来。没有冻结的副本行不会落后于目录:过户、删角之前全部参与者都先冻结了。
func (s *Store) captureChallengeOriginals(ctx context.Context, tx *sql.Tx, actor, target uint64) (*pb.MatchAuthorityTicketRecord, *pb.MatchAuthorityTicketRecord, error) {
	if s.fence == nil || actor == 0 || target == 0 || actor == target {
		return nil, nil, ErrOriginalPlayer
	}
	original := originalPlayer(ctx, actor)
	if !accountdirectory.ValidAccount(original.OwnerAccount) || original.OwnerRevision == 0 {
		return nil, nil, ErrOriginalPlayer
	}
	fences, err := rolefence.LockAll(ctx, tx,
		rolefence.Expect{PlayerID: actor, Account: original.OwnerAccount, OwnerRevision: original.OwnerRevision, Reject: ErrOriginalPlayer},
		rolefence.Expect{PlayerID: target, Reject: ErrOriginalPlayer})
	if err != nil {
		return nil, nil, err
	}
	peer := fences[target]
	return original, &pb.MatchAuthorityTicketRecord{PlayerId: target, OwnerAccount: peer.Account, OwnerRevision: peer.OwnerRevision}, nil
}

func (s *Store) ticketForActor(ctx context.Context, player uint64) (result *pb.MatchAuthorityTicketRecord, err error) {
	err = s.Fenced(ctx, func() (e error) { result, e = s.ticketForActorOnce(ctx, player); return e })
	return result, err
}

func (s *Store) ticketForActorOnce(ctx context.Context, player uint64) (*pb.MatchAuthorityTicketRecord, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s.lockActor(ctx, tx, player); err != nil {
		return nil, err
	}
	actor := originalPlayer(ctx, player)
	if _, err = tx.ExecContext(ctx, "UPDATE match_authority_ticket SET state=4 WHERE player_id=? AND owner_account=? AND owner_revision=? AND state=1 AND expires_ms<=CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED)", player, actor.OwnerAccount, actor.OwnerRevision); err != nil {
		return nil, err
	}
	result, err := scanTicket(tx.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=?", player))
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
		result = nil
	}
	if err != nil {
		return nil, err
	}
	if result != nil && (result.OwnerAccount != actor.OwnerAccount || result.OwnerRevision != actor.OwnerRevision) {
		result = nil
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}
