package inbox

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	base "proto/common/base"
	dspb "proto/data_service"
	inboxpb "proto/player_inbox"
	rfpb "proto/role_fence"
	"shared/accountdirectory"
	"shared/assetop"
	"shared/rolefence"
)

var ErrOriginalRole = errors.New("inbox: the original role identity is missing, has changed owner, or is frozen")

// ErrRoleRemoved:角色已删除,本库护栏副本是墓碑(docs/design/account-deletion.md §6.1)。墓碑不可逆,是终局;
// 冻结、换主只是「这一次核不过」,两者要分开(同 mail 的 ErrRecipientDeleted、trade 的 RoleAuthority.Ownership)。
// 它包着 ErrOriginalRole:只认后者的调用方(消费、运维、Battle 结算)照旧按「角色核不过」处理,行为不变;入箱单独认它(Store.resultForRemovedRole)。
var ErrRoleRemoved = fmt.Errorf("%w: the role has been deleted", ErrOriginalRole)

// RoleAuthority 隔离角色护栏依赖(docs/design/horizontal-scale-logical-db.md §3)。原件由首次新入箱捕获，历史条目只核验、不补写。
type RoleAuthority interface {
	// RunTx 跑一次 action;action 回 *rolefence.StaleError 时读权威状态写入副本,再跑一次。action 自己开事务,RPC 只发生在两次之间。
	RunTx(ctx context.Context, action func() error) error
	// LockCurrent 锁本库副本,回当前归属。成功后持有到提交。副本判不了回 *rolefence.StaleError,冻结回 ErrOriginalRole,已删除回 ErrRoleRemoved。
	LockCurrent(ctx context.Context, tx *sql.Tx, player uint64) (*dspb.AccountRoleOwnership, error)
	// VerifyAdmission 在事务外向目录核完整入场原件,事务里不调 RPC。
	VerifyAdmission(ctx context.Context, admission *base.RoleAdmissionIdentity) error
}

// FenceRoleAuthority 读本库的 role_fence 副本,入场登记走目录 RPC。
type FenceRoleAuthority struct {
	guard      *rolefence.Guard
	admissions rolefence.AdmissionVerifier
}

func NewFenceRoleAuthority(db *sql.DB, states rolefence.StateReader, admissions rolefence.AdmissionVerifier) (*FenceRoleAuthority, error) {
	if db == nil || states == nil || admissions == nil {
		return nil, errors.New("inbox: the role fence is missing the database connection, the authority state reader or the admission verifier")
	}
	return &FenceRoleAuthority{guard: rolefence.NewGuard(db, states), admissions: admissions}, nil
}

// 永久终态历史不能让每次拉取和挂起核验退化为扫描全部历史；旧表缺索引须先执行正规迁移。
func CheckAuthorityIndexes(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "SELECT index_name,column_name FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='player_inbox_item' ORDER BY index_name,seq_in_index")
	if err != nil {
		return err
	}
	defer rows.Close()
	indexes := map[string][]string{}
	for rows.Next() {
		var name, column string
		if err = rows.Scan(&name, &column); err != nil {
			return err
		}
		indexes[name] = append(indexes[name], column)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, columns := range indexes {
		if strings.Join(columns, ",") == "shard,player_id,state,domain,seq" {
			return nil
		}
	}
	return errors.New("inbox: the (shard,player_id,state,domain,seq) pending index is missing; run the migration plan before accepting traffic")
}

func (s *FenceRoleAuthority) RunTx(ctx context.Context, action func() error) error {
	return s.guard.RunTx(ctx, action)
}

// VerifyAdmission 不再和 CloseRoleAdmissions 同事务串行:校验之后、事务提交之前,这一世代可能刚好关闭。
// 不影响资产:归属变更先要冻结全部副本,事务在副本行锁上被拒;scene 关闭世代之前已结束自己的实体和回调,
// 迟到的 Fetch 只多记一次投递,迟到的 Ack 报的是它已落盘的结局,流行的 fence_epoch 照常挡旧 owner_epoch。
func (s *FenceRoleAuthority) VerifyAdmission(ctx context.Context, admission *base.RoleAdmissionIdentity) error {
	if !accountdirectory.ValidAdmission(admission) {
		return ErrOriginalRole
	}
	valid, err := s.admissions.VerifyRoleAdmission(ctx, admission)
	if err != nil {
		return err
	}
	if !valid {
		return ErrOriginalRole
	}
	return nil
}

func (s *FenceRoleAuthority) LockCurrent(ctx context.Context, tx *sql.Tx, player uint64) (*dspb.AccountRoleOwnership, error) {
	if s == nil || tx == nil || player == 0 {
		return nil, ErrOriginalRole
	}
	// 单名角色的 LockAll 就是 Lock + Check;拆开是为了在 Check 之前认出墓碑。墓碑之后不会再有版本更大的非墓碑状态,
	// 本库副本见到它就是终局,不必先自愈。缺行、冻结照旧由 Check 回 *rolefence.StaleError,RunTx 读权威状态后重跑,重跑时再认墓碑。
	fence, err := rolefence.Lock(ctx, tx, player)
	if err == nil && fence.Account == "" {
		return nil, ErrRoleRemoved
	}
	if err = rolefence.Check(fence, err, rolefence.Expect{PlayerID: player, Reject: ErrOriginalRole}); err != nil {
		return nil, err
	}
	return &dspb.AccountRoleOwnership{Account: fence.Account, OwnerRevision: fence.OwnerRevision, Role: &base.AccountSimplePlayer{PlayerId: player}}, nil
}

func (s *Store) withPlayerTx(ctx context.Context, player uint64, action func(*sql.Tx, *dspb.AccountRoleOwnership) error) error {
	if s.roles == nil {
		return ErrOriginalRole
	}
	err := s.roles.RunTx(ctx, func() error {
		return assetop.WithTxRetryConfig(ctx, s.db, s.txCfg, func(tx *sql.Tx) error {
			original, err := s.roles.LockCurrent(ctx, tx, player)
			if err != nil {
				return err
			}
			if original.GetRole().GetPlayerId() != player || !accountdirectory.ValidAccount(original.GetAccount()) || original.GetOwnerRevision() == 0 {
				return ErrOriginalRole
			}
			return action(tx, original)
		})
	})
	if errors.Is(err, rolefence.ErrRoleNotFound) {
		return ErrOriginalRole
	}
	return err
}

// requireAdmissionOriginal 在持锁的事务里核入场原件的归属修订。原件本身已在事务外由目录核过(VerifyAdmission)。
func requireAdmissionOriginal(admission *base.RoleAdmissionIdentity, original *dspb.AccountRoleOwnership) error {
	if admission.GetPlayerId() != original.GetRole().GetPlayerId() || admission.GetOwnerRevision() != original.GetOwnerRevision() {
		return ErrOriginalRole
	}
	return nil
}

func requireItemOriginal(row *inboxpb.PlayerInboxItemRow, original *dspb.AccountRoleOwnership) error {
	if row == nil {
		return nil
	}
	if row.PlayerId != original.GetRole().GetPlayerId() || row.OwnerRevision == 0 || row.OwnerRevision != original.GetOwnerRevision() || !bytes.Equal([]byte(row.OwnerAccount), []byte(original.GetAccount())) {
		return ErrOriginalRole
	}
	return nil
}

// giftReceiptOfEarlierOwner 报告 row 是不是这名角色过户之前、前一任主人名下的赠礼域收据。入箱判重遇到它按收据答
// (DUPLICATE 或冲突),不回 ErrOriginalRole:赠礼的生产方(送礼方 scene、本库的退款循环)自动重投、只认终局,
// 「这张礼单收过」不随角色换主改变。回 ErrOriginalRole 的话,回包丢了又赶上受赠方过户的礼单永远按结局未知重投,
// 送礼方的待投递名额被占死(docs/design/fair-monetization-v2-asset-seams.md §2.3「结局映射」,2026-12-18)。
// 只答不写:不给新主人建条目。只认更早的修订号:副本没冻结时归属不会落后于目录(过户先冻结本库副本),
// 修订号相同而账号不同、收据的修订号反而更大都是坏数据,照旧核不过。GM 处置不走这里,照旧回 ErrOriginalRole。
func giftReceiptOfEarlierOwner(row *inboxpb.PlayerInboxItemRow, original *dspb.AccountRoleOwnership) bool {
	return row != nil && row.GetDomain() == uint32(inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT) &&
		row.GetPlayerId() == original.GetRole().GetPlayerId() && row.GetOwnerRevision() != 0 && row.GetOwnerRevision() < original.GetOwnerRevision()
}

// foreignOpenItemSQL 找一条没终结、又不属于当前归属的条目;状态缺失或不认识的也算。
var foreignOpenItemSQL = "SELECT `seq` FROM " + itemTable + forceStateIndex +
	" WHERE `shard`=? AND `player_id`=? AND (`state` IS NULL OR `state` NOT IN " + terminalStatesSQL + ")" +
	" AND (`state` IS NULL OR `state`<>? OR `owner_account` IS NULL OR BINARY `owner_account`<>? OR `owner_revision` IS NULL OR `owner_revision`<>?) LIMIT 1"

// 持有同P后普通读足以与新增/消费/封存互斥，不在二级索引上追加反向行锁。
// 所有未终局条目都必须属于同一持久原账号；缺原件、未知状态一律保留护栏。
func requirePendingOriginalsTx(ctx context.Context, tx *sql.Tx, original *dspb.AccountRoleOwnership) error {
	var seq uint64
	err := tx.QueryRowContext(ctx, foreignOpenItemSQL,
		RowShard(original.GetRole().GetPlayerId()), original.GetRole().GetPlayerId(), uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING), []byte(original.GetAccount()), original.GetOwnerRevision()).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return ErrOriginalRole
}

// removalVoidedItemSQL 圈出删角准备放行(RolePending)、删角收尾作废(voidOpenItemsOfRemovedRole)的条目:赠礼域与 Battle 结算域里
// 还在 PENDING 的。两处只认这一份:一处放行、另一处不收尾,条目就会在墓碑之后永远挂着。
// 这两个域里 NULL、未知状态的行不在里面,照旧挡住删角(未知状态一律阻塞,收尾也不知道怎么终结它)。
var removalVoidedItemSQL = fmt.Sprintf("(`state`=%d AND `domain` IN (%d,%d))",
	int32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING),
	int32(inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT),
	int32(inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT))

// roleBlockerItem、roleBlockerGiftRefund 是低基数枚举,进协调者的指标 label。
const (
	roleBlockerItem       = "player_inbox_item"
	roleBlockerGiftRefund = "player_inbox_gift_refund"
)

// RolePending 是收件箱的挂起全集,在 PrepareRoleFreeze 的事务里跑,此时已持有副本行锁。
// 未知/未终局条目属于原主,不能在维护或交易中换主。欠这名玩家的赠礼退款还在退款发件表里时也不换主:补投可能已入箱、
// 只是行还没删,换主之后再补投,收件箱查到的收据属于原主人,新归属核不过,这一行就永远删不掉。
// (送出去、还在对方收件箱里的赠礼不在这里挡:赠礼在途时过户不拦,之后的退款跟着角色走,见 fair-monetization-v2-asset-seams.md §2.4。)
//
// 删角(删角令牌,含申请注销时的试探)不看赠礼域与 Battle 结算域里还在 PENDING 的条目(removalVoidedItemSQL;NULL、未知状态照旧挡住),
// 也不看欠他的退款。冷静期里他进不了游戏,这两个域的条目永远等不到消费:
//   - 赠礼(docs/design/fair-monetization-v2-asset-seams.md §2.5 第 2 条):好友照样能送礼,挡住就等于好友能无限拖住注销;
//   - Battle 结算(docs/design/account-deletion.md §6.2):Match 已提交的这一局他本人的结算,只改他自己的存档。打完一局就申请注销,
//     结算就永远挂着。match 侧这一局的票与整队同样放行(match RoleFencePending)。
//
// 删角收尾在墓碑之后把这些条目作废(RolePurge):赠礼到账同一事务写退款发件行退回送礼方,Battle 结算随角色作废、不退给任何人;
// 欠他的退款随账号作废,退款循环见墓碑即删行。GM 处置域照旧挡住。
// 删角不改归属,挂着的条目在删角被撤销时原样还给他。
func RolePending(ctx context.Context, tx *sql.Tx, state *rfpb.RoleFenceState) (string, error) {
	shard, player := RowShard(state.PlayerId), state.PlayerId
	removal := rolefence.IsRemovalToken(state.FreezeToken)
	query := "SELECT player_id FROM " + itemTable + forceStateIndex + " WHERE shard=? AND player_id=? AND (state IS NULL OR state NOT IN " + terminalStatesSQL + ")"
	args := []any{shard, player}
	if removal {
		// state、domain 有一个是 NULL,removalVoidedItemSQL 就没有确定的真假,这样的行照旧挡住。
		query += " AND (state IS NULL OR domain IS NULL OR NOT " + removalVoidedItemSQL + ")"
	}
	var pending uint64
	err := tx.QueryRowContext(ctx, query+" LIMIT 1 FOR UPDATE", args...).Scan(&pending)
	if err == nil {
		return roleBlockerItem, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if removal {
		return "", nil
	}
	err = tx.QueryRowContext(ctx, "SELECT sender_player_id FROM "+giftRefundTable+" WHERE shard=? AND sender_player_id=? LIMIT 1 FOR UPDATE",
		shard, player).Scan(&pending)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return roleBlockerGiftRefund, nil
}
