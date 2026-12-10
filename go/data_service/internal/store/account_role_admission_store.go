package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"slices"

	base "proto/common/base"
	dbpb "proto/common/database"
	dspb "proto/data_service"
	"shared/accountdirectory"

	"google.golang.org/protobuf/proto"
)

const AccountRoleAdmissionTableName = "account_role_admission"
const AccountRoleTradeHolderTableName = "account_role_trade_holder"

// 主键字符串需要固定逐字节 UUID 列，不能由 proto2mysql 的 MEDIUMTEXT 代替。
const accountRoleAdmissionDDL = "CREATE TABLE IF NOT EXISTS account_role_admission (player_id BIGINT UNSIGNED NOT NULL COMMENT 'pb:1',scene_instance_id VARBINARY(36) NOT NULL COMMENT 'pb:2',highest_generation BIGINT UNSIGNED NOT NULL COMMENT 'pb:3',closed_through BIGINT UNSIGNED NOT NULL COMMENT 'pb:4',identity_proto MEDIUMBLOB NOT NULL COMMENT 'pb:5',request_digest BINARY(32) NOT NULL COMMENT 'pb:6',required_owner_epoch BIGINT UNSIGNED NOT NULL COMMENT 'pb:7',required_save_seq BIGINT UNSIGNED NOT NULL COMMENT 'pb:8',close_digest VARBINARY(32) NOT NULL COMMENT 'pb:9',updated_ms BIGINT UNSIGNED NOT NULL COMMENT 'pb:10',PRIMARY KEY(player_id,scene_instance_id)) ENGINE=InnoDB"
const accountRoleTradeHolderDDL = "CREATE TABLE IF NOT EXISTS account_role_trade_holder (listing_id BIGINT UNSIGNED NOT NULL COMMENT 'pb:1',scene_instance_id VARBINARY(36) NOT NULL COMMENT 'pb:2',seal_proto MEDIUMBLOB NOT NULL COMMENT 'pb:3',drained INT UNSIGNED NOT NULL COMMENT 'pb:4',ack_digest VARBINARY(32) NOT NULL COMMENT 'pb:5',updated_ms BIGINT UNSIGNED NOT NULL COMMENT 'pb:6',PRIMARY KEY(listing_id,scene_instance_id)) ENGINE=InnoDB"

func ensureRoleAdmissionSchema(ctx context.Context, db *sql.DB, name string) error {
	for _, model := range []proto.Message{&dbpb.AccountRoleAdmission{}, &dbpb.AccountRoleTradeHolder{}} {
		table, key := AccountRoleAdmissionTableName, "player_id"
		if _, ok := model.(*dbpb.AccountRoleTradeHolder); ok {
			table, key = AccountRoleTradeHolderTableName, "listing_id"
		}
		if err := assertColumnsPresent(ctx, db, name, model, table); err != nil {
			return err
		}
		keys, err := primaryKeyColumns(ctx, db, name, table)
		if err != nil {
			return err
		}
		if !slices.Equal(keys, []string{key, "scene_instance_id"}) {
			return errors.New("role admission / drain table has an unexpected primary key")
		}
		var typ string
		var width sql.NullInt64
		if err = db.QueryRowContext(ctx, "SELECT DATA_TYPE,CHARACTER_MAXIMUM_LENGTH FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND COLUMN_NAME='scene_instance_id'", name, table).Scan(&typ, &width); err != nil {
			return err
		}
		if typ != "varbinary" || !width.Valid || width.Int64 != 36 {
			return errors.New("the scene_instance_id column of the role admission / drain table must compare byte by byte (VARBINARY(36))")
		}
	}
	return nil
}

type AccountRoleAdmissionStore struct{ directory *AccountDirectoryStore }

func NewAccountRoleAdmissionStore(d *AccountDirectoryStore) *AccountRoleAdmissionStore {
	return &AccountRoleAdmissionStore{directory: d}
}

var _ accountdirectory.Admissions = (*AccountRoleAdmissionStore)(nil)

func (s *AccountRoleAdmissionStore) ready() bool {
	return s != nil && s.directory != nil && s.directory.shards != nil
}

func lockAdmissionRole(ctx context.Context, tx *sql.Tx, player, revision uint64) (*dspb.AccountRoleOwnership, error) {
	r, err := scanOwnership(tx.QueryRowContext(ctx, lockOwnershipSQL, player), player)
	if err != nil {
		return nil, err
	}
	if r.OwnerRevision != revision {
		return nil, accountdirectory.ErrConflict
	}
	return r, nil
}
func readAdmission(ctx context.Context, tx *sql.Tx, player uint64, instance string) (*dbpb.AccountRoleAdmission, error) {
	r := &dbpb.AccountRoleAdmission{PlayerId: player, SceneInstanceId: instance}
	err := tx.QueryRowContext(ctx, "SELECT highest_generation,closed_through,identity_proto,request_digest,required_owner_epoch,required_save_seq,close_digest,updated_ms FROM account_role_admission WHERE player_id=? AND scene_instance_id=? FOR UPDATE", player, []byte(instance)).Scan(&r.HighestGeneration, &r.ClosedThrough, &r.IdentityProto, &r.RequestDigest, &r.RequiredOwnerEpoch, &r.RequiredSaveSeq, &r.CloseDigest, &r.UpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, accountdirectory.ErrMissing
	}
	if err != nil {
		return nil, err
	}
	if _, err = admissionIdentity(r); err != nil {
		return nil, err
	}
	return r, nil
}
func admissionIdentity(r *dbpb.AccountRoleAdmission) (*base.RoleAdmissionIdentity, error) {
	i := &base.RoleAdmissionIdentity{}
	if len(r.IdentityProto) > 1024 || proto.Unmarshal(r.IdentityProto, i) != nil || !accountdirectory.ValidAdmission(i) || i.PlayerId != r.PlayerId || i.SceneInstanceId != r.SceneInstanceId || i.Generation != r.HighestGeneration || r.ClosedThrough > r.HighestGeneration || len(r.RequestDigest) != 32 || (len(r.CloseDigest) != 0 && len(r.CloseDigest) != 32) || !accountdirectory.ValidSaveFloor(r.RequiredOwnerEpoch, r.RequiredSaveSeq) {
		return nil, errors.New("the role admission registration original is corrupt")
	}
	return i, nil
}
func saveFloorAfter(epoch, seq, oldEpoch, oldSeq uint64) bool {
	return epoch > oldEpoch || (epoch == oldEpoch && seq > oldSeq)
}

// 调用者已锁 role；所有 Register/Close/Ack 也先持同一行锁，所以当前强读不会漏掉并发入场。
// 关闭的历史行和其 SQL 下限永久保留，工具不能通过删除登记绕开未来冻结验证。
func requireClosedAdmissions(ctx context.Context, tx *sql.Tx, player uint64) error {
	var open bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM account_role_admission WHERE player_id=? AND closed_through<highest_generation)", player).Scan(&open); err != nil {
		return err
	}
	if open {
		return accountdirectory.ErrConflict
	}
	return nil
}

func (s *AccountRoleAdmissionStore) Register(ctx context.Context, in *dspb.RegisterRoleAdmissionRequest) (*dspb.RegisterRoleAdmissionResponse, error) {
	if !s.ready() {
		return nil, accountdirectory.ErrUnavailable
	}
	if in == nil || !accountdirectory.ValidAdmission(in.Identity) || proto.Size(in.Identity) > 1024 {
		return nil, accountdirectory.ErrInvalid
	}
	digest, err := roleTradeDigest(in)
	if err != nil {
		return nil, err
	}
	i := in.Identity
	raw, err := proto.Marshal(i)
	if err != nil {
		return nil, err
	}
	var out *dspb.RegisterRoleAdmissionResponse
	err = s.directory.playerTx(ctx, i.PlayerId, func(tx *sql.Tx) error {
		owned, err := lockAdmissionRole(ctx, tx, i.PlayerId, i.OwnerRevision)
		if err != nil {
			return err
		}
		// 只看最终令牌:准备令牌还在投票,这时进场的实例由转 FREEZING 的事务持同一把行锁快照进 holder,删角由墓碑事务持这把锁核登记已关闭。规格 §3.5。
		if owned.TradeListingId != 0 {
			return accountdirectory.ErrConflict
		}
		r, err := readAdmission(ctx, tx, i.PlayerId, i.SceneInstanceId)
		if err != nil && !errors.Is(err, accountdirectory.ErrMissing) {
			return err
		}
		if r != nil {
			if i.Generation <= r.ClosedThrough || i.Generation < r.HighestGeneration {
				return accountdirectory.ErrConflict
			}
			if i.Generation == r.HighestGeneration {
				if !bytes.Equal(r.RequestDigest, digest) {
					return accountdirectory.ErrConflict
				}
				out = &dspb.RegisterRoleAdmissionResponse{Identity: proto.Clone(i).(*base.RoleAdmissionIdentity), ClosedThrough: r.ClosedThrough}
				return nil
			}
			// 同一个进程 UUID 的物理节点身份不能在后续登录里改派。
			old, _ := admissionIdentity(r)
			if old.SceneNodeId != i.SceneNodeId || old.ZoneId != i.ZoneId {
				return accountdirectory.ErrConflict
			}
			_, err = tx.ExecContext(ctx, "UPDATE account_role_admission SET highest_generation=?,identity_proto=?,request_digest=?,updated_ms="+dbNowMsSQL+" WHERE player_id=? AND scene_instance_id=?", i.Generation, raw, digest, i.PlayerId, []byte(i.SceneInstanceId))
		} else {
			_, err = tx.ExecContext(ctx, "INSERT INTO account_role_admission(player_id,scene_instance_id,highest_generation,closed_through,identity_proto,request_digest,required_owner_epoch,required_save_seq,close_digest,updated_ms) VALUES (?,?,?,0,?,?,0,0,'',"+dbNowMsSQL+")", i.PlayerId, []byte(i.SceneInstanceId), i.Generation, raw, digest)
		}
		if err != nil {
			return err
		}
		closed := uint64(0)
		if r != nil {
			closed = r.ClosedThrough
		}
		out = &dspb.RegisterRoleAdmissionResponse{Identity: proto.Clone(i).(*base.RoleAdmissionIdentity), ClosedThrough: closed}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *AccountRoleAdmissionStore) CloseAdmissions(ctx context.Context, in *dspb.CloseRoleAdmissionsRequest) (*dspb.CloseRoleAdmissionsResponse, error) {
	if !s.ready() {
		return nil, accountdirectory.ErrUnavailable
	}
	if in == nil || in.PlayerId == 0 || !accountdirectory.ValidSceneInstance(in.SceneInstanceId) || in.OwnerRevision == 0 || in.ThroughGeneration == 0 || !accountdirectory.ValidSaveFloor(in.RequiredOwnerEpoch, in.RequiredSaveSeq) || !closingIdentityMatches(in) {
		return nil, accountdirectory.ErrInvalid
	}
	digest, err := roleTradeDigest(in)
	if err != nil {
		return nil, err
	}
	var out *dspb.CloseRoleAdmissionsResponse
	err = s.directory.playerTx(ctx, in.PlayerId, func(tx *sql.Tx) error {
		role, err := scanOwnership(tx.QueryRowContext(ctx, lockOwnershipSQL, in.PlayerId), in.PlayerId)
		if err != nil {
			return err
		}
		// 修订变了说明过户已经完成,旧修订的持有者当时已经排空或判死,写权行也进不去了,没有东西要关。
		// 回冲突的话,scene 会每秒重发一次,直到这名玩家再进这个实例或进程重启。
		if role.OwnerRevision > in.OwnerRevision {
			out = &dspb.CloseRoleAdmissionsResponse{ClosedThrough: in.ThroughGeneration}
			return nil
		}
		if role.OwnerRevision != in.OwnerRevision {
			return accountdirectory.ErrConflict
		}
		r, err := readAdmission(ctx, tx, in.PlayerId, in.SceneInstanceId)
		if errors.Is(err, accountdirectory.ErrMissing) {
			// 没有登记行就不会是持有者:持有者只从已有的登记行拍下来,登记行永不删除。
			if err = writeClosingFence(ctx, tx, in, nil, digest); err != nil {
				return err
			}
			out = &dspb.CloseRoleAdmissionsResponse{ClosedThrough: in.ThroughGeneration}
			return nil
		}
		if err != nil {
			return err
		}
		// 本实例是当前交易还没排空的持有者:登记只能由 AckDrain 或判死关。这里先关了,scene 会当终态回收本地原件,
		// 之后到的封存找不到原件,交易卡在 FREEZING / CANCEL_PENDING。拒掉之后 scene 留着原件每秒重试,封存到了走 AckDrain。
		if pending, err := undrainedTradeHolder(ctx, tx, role.TradeListingId, in.SceneInstanceId); err != nil {
			return err
		} else if pending {
			return accountdirectory.ErrConflict
		}
		if in.ThroughGeneration > r.HighestGeneration {
			if err = writeClosingFence(ctx, tx, in, r, digest); err != nil {
				return err
			}
			out = &dspb.CloseRoleAdmissionsResponse{ClosedThrough: in.ThroughGeneration}
			return nil
		}
		i, _ := admissionIdentity(r)
		if i.OwnerRevision != in.OwnerRevision || in.ThroughGeneration < r.ClosedThrough {
			return accountdirectory.ErrConflict
		}
		if in.ThroughGeneration == r.ClosedThrough {
			// 这个实例被判过死,迟到的真实 Close 不算冲突:它活着也已经写不了存档了。
			if !bytes.Equal(r.CloseDigest, digest) && !bytes.Equal(r.CloseDigest, deadHolderAckDigest) {
				return accountdirectory.ErrConflict
			}
		} else {
			epoch, seq := r.RequiredOwnerEpoch, r.RequiredSaveSeq
			if saveFloorAfter(in.RequiredOwnerEpoch, in.RequiredSaveSeq, epoch, seq) {
				epoch, seq = in.RequiredOwnerEpoch, in.RequiredSaveSeq
			}
			if _, err = tx.ExecContext(ctx, "UPDATE account_role_admission SET closed_through=?,required_owner_epoch=?,required_save_seq=?,close_digest=?,updated_ms="+dbNowMsSQL+" WHERE player_id=? AND scene_instance_id=?", in.ThroughGeneration, epoch, seq, digest, in.PlayerId, []byte(in.SceneInstanceId)); err != nil {
				return err
			}
		}
		out = &dspb.CloseRoleAdmissionsResponse{ClosedThrough: in.ThroughGeneration}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// closingIdentityMatches:带了原件就必须正是请求要关的这一代;不带只能关 SQL 已经有的世代。
func closingIdentityMatches(in *dspb.CloseRoleAdmissionsRequest) bool {
	i := in.Identity
	return i == nil || (accountdirectory.ValidAdmission(i) && proto.Size(i) <= 1024 && i.PlayerId == in.PlayerId &&
		i.SceneInstanceId == in.SceneInstanceId && i.Generation == in.ThroughGeneration && i.OwnerRevision == in.OwnerRevision)
}

// writeClosingFence 写「关到 through 这一代」的关闭栅栏,r 为 nil 表示还没有登记行。走到这里是 scene 本地最后一次登记
// 结局未知(三次都没拿到回包)而 SQL 其实没有这一代:用 Close 带来的原件把登记行推到这一代并同时关闭,迟到落地的同代登记
// 在 Register 的 closed_through 检查上被挡住。旧世代还开着就一起关:scene 只在本进程这名玩家的实体没了、存盘都落定之后
// 才发 Close,一个实例只有本进程一个写者。不带原件写不了合法的登记行,照旧拒绝。
func writeClosingFence(ctx context.Context, tx *sql.Tx, in *dspb.CloseRoleAdmissionsRequest, r *dbpb.AccountRoleAdmission, digest []byte) error {
	if in.Identity == nil {
		if r == nil {
			return accountdirectory.ErrMissing
		}
		return accountdirectory.ErrConflict
	}
	raw, err := proto.Marshal(in.Identity)
	if err != nil {
		return err
	}
	// request_digest 记这份原件登记时的请求摘要;Register 先判 closed_through,同代重放走不到摘要比较。
	registered, err := roleTradeDigest(&dspb.RegisterRoleAdmissionRequest{Identity: in.Identity})
	if err != nil {
		return err
	}
	if r == nil {
		_, err = tx.ExecContext(ctx, "INSERT INTO account_role_admission(player_id,scene_instance_id,highest_generation,closed_through,identity_proto,request_digest,required_owner_epoch,required_save_seq,close_digest,updated_ms) VALUES (?,?,?,?,?,?,?,?,?,"+dbNowMsSQL+")",
			in.PlayerId, []byte(in.SceneInstanceId), in.ThroughGeneration, in.ThroughGeneration, raw, registered, in.RequiredOwnerEpoch, in.RequiredSaveSeq, digest)
		return err
	}
	// 同一个进程 UUID 的物理节点身份不变;旧世代还开着时修订也必须相同(过户之前旧修订的登记全部已关)。
	old, _ := admissionIdentity(r)
	if old.SceneNodeId != in.Identity.SceneNodeId || old.ZoneId != in.Identity.ZoneId || (r.ClosedThrough < r.HighestGeneration && old.OwnerRevision != in.OwnerRevision) {
		return accountdirectory.ErrConflict
	}
	epoch, seq := r.RequiredOwnerEpoch, r.RequiredSaveSeq
	if saveFloorAfter(in.RequiredOwnerEpoch, in.RequiredSaveSeq, epoch, seq) {
		epoch, seq = in.RequiredOwnerEpoch, in.RequiredSaveSeq
	}
	_, err = tx.ExecContext(ctx, "UPDATE account_role_admission SET highest_generation=?,closed_through=?,identity_proto=?,request_digest=?,required_owner_epoch=?,required_save_seq=?,close_digest=?,updated_ms="+dbNowMsSQL+" WHERE player_id=? AND scene_instance_id=?",
		in.ThroughGeneration, in.ThroughGeneration, raw, registered, epoch, seq, digest, in.PlayerId, []byte(in.SceneInstanceId))
	return err
}

// undrainedTradeHolder 核本实例是不是交易 listing 还没排空的持有者。锁读:持有者行只在角色行锁下插入、改排空,调用方已持有角色行锁。
func undrainedTradeHolder(ctx context.Context, tx *sql.Tx, listing uint64, instance string) (bool, error) {
	if listing == 0 {
		return false, nil
	}
	var drained uint32
	err := tx.QueryRowContext(ctx, "SELECT drained FROM account_role_trade_holder WHERE listing_id=? AND scene_instance_id=? FOR UPDATE", listing, []byte(instance)).Scan(&drained)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return drained == 0, nil
}

// 快照与 Register/Close 都在同一 role 行锁内，固定本轮全集；不靠在线索引或 TTL 猜排空。
func snapshotRoleTradeHolders(ctx context.Context, tx *sql.Tx, r *dbpb.AccountRoleTrade) error {
	rows, err := tx.QueryContext(ctx, "SELECT scene_instance_id,highest_generation,closed_through,identity_proto,request_digest,required_owner_epoch,required_save_seq,close_digest,updated_ms FROM account_role_admission WHERE player_id=? ORDER BY scene_instance_id FOR UPDATE", r.PlayerId)
	if err != nil {
		return err
	}
	var holders []*base.RoleTradeSeal
	for rows.Next() {
		a := &dbpb.AccountRoleAdmission{PlayerId: r.PlayerId}
		if err = rows.Scan(&a.SceneInstanceId, &a.HighestGeneration, &a.ClosedThrough, &a.IdentityProto, &a.RequestDigest, &a.RequiredOwnerEpoch, &a.RequiredSaveSeq, &a.CloseDigest, &a.UpdatedMs); err != nil {
			break
		}
		i, e := admissionIdentity(a)
		if e != nil {
			err = e
			break
		}
		if saveFloorAfter(a.RequiredOwnerEpoch, a.RequiredSaveSeq, r.RequiredOwnerEpoch, r.RequiredSaveSeq) {
			r.RequiredOwnerEpoch, r.RequiredSaveSeq = a.RequiredOwnerEpoch, a.RequiredSaveSeq
		}
		if a.ClosedThrough == a.HighestGeneration {
			continue
		}
		if i.OwnerRevision != r.SellerOwnerRevision || len(holders) >= accountdirectory.MaxTradeHolders {
			err = accountdirectory.ErrConflict
			break
		}
		holders = append(holders, &base.RoleTradeSeal{ListingId: r.ListingId, PlayerId: r.PlayerId, OwnerRevision: r.SellerOwnerRevision, SceneInstanceId: a.SceneInstanceId, ThroughGeneration: a.HighestGeneration, SceneNodeId: i.SceneNodeId, ZoneId: i.ZoneId})
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for _, seal := range holders {
		raw, err := proto.Marshal(seal)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO account_role_trade_holder(listing_id,scene_instance_id,seal_proto,drained,ack_digest,updated_ms) VALUES (?,?,?,0,'',"+dbNowMsSQL+")", r.ListingId, []byte(seal.SceneInstanceId), raw); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE account_role_trade SET required_owner_epoch=?,required_save_seq=? WHERE listing_id=?", r.RequiredOwnerEpoch, r.RequiredSaveSeq, r.ListingId)
	return err
}

func readRoleTradeHolders(ctx context.Context, tx *sql.Tx, listing uint64) ([]*dspb.AccountRoleTradeHolder, error) {
	rows, err := tx.QueryContext(ctx, "SELECT scene_instance_id,seal_proto,drained FROM account_role_trade_holder WHERE listing_id=? ORDER BY scene_instance_id LIMIT 257 FOR UPDATE", listing)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*dspb.AccountRoleTradeHolder
	for rows.Next() {
		var instance string
		var raw []byte
		var drained uint32
		if err = rows.Scan(&instance, &raw, &drained); err != nil {
			return nil, err
		}
		seal := &base.RoleTradeSeal{}
		if len(raw) > 512 || proto.Unmarshal(raw, seal) != nil || !accountdirectory.ValidTradeSeal(seal) || seal.SceneInstanceId != instance || seal.ListingId != listing || drained > 1 || len(out) >= accountdirectory.MaxTradeHolders {
			return nil, errors.New("a role freeze holder original is corrupt or exceeds the hard limit")
		}
		out = append(out, &dspb.AccountRoleTradeHolder{Seal: seal, Drained: drained == 1})
	}
	return out, rows.Err()
}

func (s *AccountRoleAdmissionStore) AckDrain(ctx context.Context, in *dspb.AckRoleTradeDrainRequest) error {
	if !s.ready() {
		return accountdirectory.ErrUnavailable
	}
	if in == nil || !accountdirectory.ValidTradeSeal(in.Seal) || !accountdirectory.ValidSaveFloor(in.RequiredOwnerEpoch, in.RequiredSaveSeq) {
		return accountdirectory.ErrInvalid
	}
	digest, err := roleTradeDigest(in)
	if err != nil {
		return err
	}
	seal := in.Seal
	// 锁序是 listing → role → 入场登记 → holder。不再锁账号 guard:它在账号分片,这里只有玩家分片。
	return s.directory.playerTx(ctx, seal.PlayerId, func(tx *sql.Tx) error {
		r, err := readRoleTrade(ctx, tx, seal.ListingId)
		if err != nil {
			return err
		}
		if r.PlayerId != seal.PlayerId || r.SellerOwnerRevision != seal.OwnerRevision {
			return accountdirectory.ErrConflict
		}
		// 终局重放可能已经发生下一次过户；先锁当前行但不拿旧修订阻断原 ACK 回放。
		owned, err := scanOwnership(tx.QueryRowContext(ctx, lockOwnershipSQL, seal.PlayerId), seal.PlayerId)
		if err != nil {
			return err
		}
		a, err := readAdmission(ctx, tx, seal.PlayerId, seal.SceneInstanceId)
		if err != nil {
			return err
		}
		// 终局 ACK 也必须先比原持久摘要；旧请求不得推进新轮水位。
		var raw, priorDigest []byte
		var drained uint32
		if err = tx.QueryRowContext(ctx, "SELECT seal_proto,drained,ack_digest FROM account_role_trade_holder WHERE listing_id=? AND scene_instance_id=? FOR UPDATE", seal.ListingId, []byte(seal.SceneInstanceId)).Scan(&raw, &drained, &priorDigest); errors.Is(err, sql.ErrNoRows) {
			return accountdirectory.ErrMissing
		} else if err != nil {
			return err
		}
		priorSeal := &base.RoleTradeSeal{}
		if len(raw) > 512 || proto.Unmarshal(raw, priorSeal) != nil || !proto.Equal(priorSeal, seal) || drained > 1 {
			return accountdirectory.ErrConflict
		}
		if drained == 1 {
			// 这个持有者被判过死,迟到的真实 ACK 不算冲突:它活着也已经写不了存档了。
			if !bytes.Equal(priorDigest, digest) && !bytes.Equal(priorDigest, deadHolderAckDigest) {
				return accountdirectory.ErrConflict
			}
			return nil
		}
		if r.State != uint32(dspb.AccountRoleTradeState_ACCOUNT_ROLE_TRADE_STATE_FREEZING) && r.State != uint32(dspb.AccountRoleTradeState_ACCOUNT_ROLE_TRADE_STATE_CANCEL_PENDING) {
			return accountdirectory.ErrConflict
		}
		if owned.OwnerRevision != seal.OwnerRevision || owned.TradeListingId != seal.ListingId {
			return accountdirectory.ErrConflict
		}
		i, _ := admissionIdentity(a)
		if a.HighestGeneration != seal.ThroughGeneration || i.OwnerRevision != seal.OwnerRevision || i.SceneNodeId != seal.SceneNodeId || i.ZoneId != seal.ZoneId {
			return accountdirectory.ErrConflict
		}
		epoch, seq := a.RequiredOwnerEpoch, a.RequiredSaveSeq
		if saveFloorAfter(in.RequiredOwnerEpoch, in.RequiredSaveSeq, epoch, seq) {
			epoch, seq = in.RequiredOwnerEpoch, in.RequiredSaveSeq
		}
		if _, err = tx.ExecContext(ctx, "UPDATE account_role_admission SET closed_through=highest_generation,required_owner_epoch=?,required_save_seq=?,updated_ms="+dbNowMsSQL+" WHERE player_id=? AND scene_instance_id=?", epoch, seq, seal.PlayerId, []byte(seal.SceneInstanceId)); err != nil {
			return err
		}
		if saveFloorAfter(epoch, seq, r.RequiredOwnerEpoch, r.RequiredSaveSeq) {
			if _, err = tx.ExecContext(ctx, "UPDATE account_role_trade SET required_owner_epoch=?,required_save_seq=?,updated_ms="+dbNowMsSQL+" WHERE listing_id=?", epoch, seq, seal.ListingId); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE account_role_trade_holder SET drained=1,ack_digest=?,updated_ms="+dbNowMsSQL+" WHERE listing_id=? AND scene_instance_id=?", digest, seal.ListingId, []byte(seal.SceneInstanceId))
		return err
	})
}
