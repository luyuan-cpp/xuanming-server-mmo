package authoritysql

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/go-sql-driver/mysql"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	databasepb "proto/common/database"
	dbopts "proto/db"
)

// CatalogConfig是部署配置，不是第二份持久化schema；行与请求一律用正式proto。
type CatalogConfig struct {
	AuthoritySchema         string
	Generation              string
	ProtectedSchemas        []string
	PhysicalAuthoritySHA256 []byte
	Principal               string
}
type Catalog struct {
	db     *sql.DB
	config CatalogConfig
}

func NewCatalog(db *sql.DB, config CatalogConfig) (*Catalog, error) {
	if db == nil || !soleSchema(config.AuthoritySchema, config.ProtectedSchemas) || !validGeneration(config.Generation) || len(config.PhysicalAuthoritySHA256) != 32 || !validPrincipal(config.Principal) {
		return nil, ErrWriterDenied
	}
	config.ProtectedSchemas = append([]string(nil), config.ProtectedSchemas...)
	config.PhysicalAuthoritySHA256 = bytes.Clone(config.PhysicalAuthoritySHA256)
	return &Catalog{db: db, config: config}, nil
}
func (c *Catalog) table(name string) string { return qualified(c.config.AuthoritySchema, name) }
func deterministic(message proto.Message) ([]byte, error) {
	return (proto.MarshalOptions{Deterministic: true}).Marshal(message)
}

// 控制原件不能忽略未知字段；玩家业务blob的未知字段保留规则不在此路径。
func hasUnknownControl(message proto.Message) bool {
	if message == nil {
		return true
	}
	var visit func(protoreflect.Message) bool
	visit = func(current protoreflect.Message) bool {
		if !current.IsValid() || len(current.GetUnknown()) != 0 {
			return true
		}
		unknown := false
		current.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
			if field.IsMap() {
				if field.MapValue().Message() != nil {
					value.Map().Range(func(_ protoreflect.MapKey, item protoreflect.Value) bool {
						unknown = visit(item.Message())
						return !unknown
					})
				}
			} else if field.IsList() && field.Message() != nil {
				for index := 0; index < value.List().Len(); index++ {
					if visit(value.List().Get(index).Message()) {
						unknown = true
						break
					}
				}
			} else if field.Message() != nil {
				unknown = visit(value.Message())
			}
			return !unknown
		})
		return unknown
	}
	return visit(message.ProtoReflect())
}
func messageDigest(message proto.Message) ([]byte, error) {
	raw, err := deterministic(message)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

func (c *Catalog) transaction(ctx context.Context, call func(*sql.Tx) error) error {
	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	abort := func(cause error) error {
		rollbackErr := tx.Rollback()
		if rollbackErr == nil {
			return cause
		}
		if errors.Is(cause, ErrOutcomeUnknown) || errors.Is(rollbackErr, ErrOutcomeUnknown) {
			return unknown("catalog rollback unconfirmed", errors.Join(cause, rollbackErr))
		}
		// guardedConn.failLocked 可能在语句报错时就已经把物理事务回滚掉、并把该原因记进 tx.failure；
		// 此时 tx.Rollback() 会把同一原因(或 errGuardTxDone / sql.ErrTxDone)交回来，事务已确定回滚，不能升成结局未知。
		if errors.Is(cause, rollbackErr) || errors.Is(rollbackErr, cause) ||
			errors.Is(rollbackErr, errGuardTxDone) || errors.Is(rollbackErr, sql.ErrTxDone) {
			return cause
		}
		// R6：纯 DML 且 COMMIT 尚未发出时若回滚失败，连接已被隔离，确定未提交。
		if errors.Is(rollbackErr, ErrTxAbortedBeforeCommit) {
			return errors.Join(cause, ErrTxAbortedBeforeCommit)
		}
		return unknown("catalog rollback unconfirmed", errors.Join(cause, rollbackErr))
	}
	var principal string
	if err = tx.QueryRowContext(ctx, "SELECT CURRENT_USER()").Scan(&principal); err != nil {
		return abort(err)
	}
	if principal != c.config.Principal {
		return abort(ErrWriterDenied)
	}
	if err = call(tx); err != nil {
		return abort(err)
	}
	if err = tx.Commit(); err != nil {
		return unknown("catalog commit", err)
	}
	return nil
}
func (c *Catalog) meta(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, lock bool) (*databasepb.RouteMeta, error) {
	meta := &databasepb.RouteMeta{Id: 1}
	query := "SELECT generation,writable,writer_epoch,catalog_revision,freeze_run_id FROM " + c.table("route_meta") + " WHERE id=1"
	if lock {
		query += " FOR UPDATE"
	}
	err := queryer.QueryRowContext(ctx, query).Scan(&meta.Generation, &meta.Writable, &meta.WriterEpoch, &meta.CatalogRevision, &meta.FreezeRunId)
	if err != nil {
		return nil, err
	}
	if meta.Generation != c.config.Generation || meta.WriterEpoch == 0 || meta.CatalogRevision == 0 || meta.Writable > 1 {
		return nil, ErrWriterDenied
	}
	return meta, nil
}
func (c *Catalog) active(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, current bool) ([][]byte, error) {
	query := "SELECT writer_key FROM " + c.table("writer_registry") + " WHERE state=1 ORDER BY writer_key"
	if current {
		query += " FOR UPDATE"
	}
	rows, err := queryer.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys [][]byte
	for rows.Next() {
		var key []byte
		if err = rows.Scan(&key); err != nil {
			return nil, err
		}
		if len(key) != 16 {
			return nil, ErrWriterDenied
		}
		keys = append(keys, bytes.Clone(key))
	}
	return keys, rows.Err()
}
func exactKeys(a, b [][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}
func (c *Catalog) lockSlots(ctx context.Context, tx *sql.Tx, keys [][]byte, epoch uint64) error {
	for i, key := range keys {
		if len(key) != 16 || i > 0 && bytes.Compare(keys[i-1], key) >= 0 {
			return ErrWriterDenied
		}
		rows, err := c.lockSlotRows(ctx, tx, key)
		if err != nil {
			return err
		}
		if !c.activeSlotsAt(rows, epoch) {
			return ErrWriterDenied
		}
	}
	return nil
}

// lockSlotRows 按 slot 号顺序锁住一个写者的全部 64 行并原样返回。
// 锁顺序精确按(writer_key,slot)，不把meta/registry JOIN入首锁:所有改写者全集的事务都是 slot → meta,换代(Register)也一样。
// 一代结束(换代、人工或排空退休)时,结束它的事务把它的 64 行一起删掉(endGeneration),所以一行都没有 = 这一代已经不在役:
// 回空集,由调用方判 —— 要求在役的(lockSlots)经 activeSlotsAt 拒绝,换代(Register)持 meta 锁复核槽位。
// 只剩一部分行是目录坏了,拒绝。sql.ErrNoRows 不原样交出去,免得调用方把确定的拒绝当成别的失败。
func (c *Catalog) lockSlotRows(ctx context.Context, tx *sql.Tx, key []byte) ([]*databasepb.SqlWriterSlot, error) {
	if len(key) != 16 {
		return nil, ErrWriterDenied
	}
	rows := make([]*databasepb.SqlWriterSlot, 0, WriterSlotCount)
	for slot := uint32(0); slot < WriterSlotCount; slot++ {
		row := &databasepb.SqlWriterSlot{WriterKey: bytes.Clone(key), Slot: slot}
		err := tx.QueryRowContext(ctx, "SELECT generation,writer_epoch,state FROM "+c.table("writer_slot")+" WHERE writer_key=? AND slot=? FOR UPDATE", key, slot).Scan(&row.Generation, &row.WriterEpoch, &row.State)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+c.table("writer_slot")+" WHERE writer_key=?", key).Scan(&count); err != nil {
		return nil, err
	}
	return lockedSlots(rows, count)
}

// lockedSlots 判 lockSlotRows 的结果:一行都没锁到、表里也没有 = 这一代已结束,回空集;slot 0..63 全锁到、表里正好 64 行,原样返回;
// 别的(缺一部分、计数对不上)都是目录坏了,拒绝,不替它修。
func lockedSlots(rows []*databasepb.SqlWriterSlot, count int) ([]*databasepb.SqlWriterSlot, error) {
	switch {
	case count == 0 && len(rows) == 0:
		return nil, nil
	case count == WriterSlotCount && len(rows) == WriterSlotCount:
		return rows, nil
	default:
		return nil, ErrWriterDenied
	}
}

// activeSlotsAt 核一个写者锁住的 64 行都是本世代、这个 epoch、ACTIVE。
func (c *Catalog) activeSlotsAt(rows []*databasepb.SqlWriterSlot, epoch uint64) bool {
	if len(rows) != WriterSlotCount {
		return false
	}
	for _, row := range rows {
		if row.Generation != c.config.Generation || row.WriterEpoch != epoch || row.State != databasepb.SqlWriterRegistry_ACTIVE {
			return false
		}
	}
	return true
}
func checkedIncrement(v uint64) (uint64, error) {
	if v == 0 || v == math.MaxUint64 {
		return 0, ErrWriterDenied
	}
	return v + 1, nil
}
func affected(result sql.Result, want int64) error {
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != want {
		return ErrWriterDenied
	}
	return nil
}

// LifecycleReceipt只读按原ID裁决UNKNOWN，不会换ID或重放原动作。
func (c *Catalog) LifecycleReceipt(ctx context.Context, id []byte) (*databasepb.SqlWriterLifecycleReceipt, error) {
	return c.readLifecycleReceipt(ctx, c.db, id)
}
func (c *Catalog) readLifecycleReceipt(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id []byte) (*databasepb.SqlWriterLifecycleReceipt, error) {
	r := &databasepb.SqlWriterLifecycleReceipt{RequestId: bytes.Clone(id)}
	err := q.QueryRowContext(ctx, "SELECT kind,generation,request_digest,request_proto,previous_epoch,resulting_epoch,catalog_revision FROM "+c.table("writer_lifecycle_receipt")+" WHERE request_id=?", id).Scan(&r.Kind, &r.Generation, &r.RequestDigest, &r.RequestProto, &r.PreviousEpoch, &r.ResultingEpoch, &r.CatalogRevision)
	if err != nil {
		return nil, err
	}
	request := &databasepb.SqlWriterLifecycleReceipt_Request{}
	if proto.Unmarshal(r.RequestProto, request) != nil || r.Generation != c.config.Generation || (r.Kind != databasepb.SqlWriterLifecycleReceipt_REGISTER && r.Kind != databasepb.SqlWriterLifecycleReceipt_RETIRE) {
		return nil, ErrWriterDenied
	}
	raw, digest, err := c.validateLifecycle(request, r.Kind)
	if err != nil || !bytes.Equal(request.RequestId, id) || !bytes.Equal(raw, r.RequestProto) || !bytes.Equal(digest, r.RequestDigest) || r.PreviousEpoch == 0 || r.ResultingEpoch != r.PreviousEpoch || r.CatalogRevision == 0 {
		return nil, ErrWriterDenied
	}
	// REGISTER 的收据记落地时的实际 epoch,请求里不带;RETIRE 要等于请求绑定的那个。
	if r.Kind == databasepb.SqlWriterLifecycleReceipt_RETIRE && r.PreviousEpoch != request.ExpectedEpoch {
		return nil, ErrWriterDenied
	}
	if request.ExpectedCatalogRevision != 0 && (request.ExpectedCatalogRevision == math.MaxUint64 || r.CatalogRevision != request.ExpectedCatalogRevision+1) {
		return nil, ErrWriterDenied
	}
	return r, nil
}
func (c *Catalog) validateLifecycle(request *databasepb.SqlWriterLifecycleReceipt_Request, kind databasepb.SqlWriterLifecycleReceipt_Kind) ([]byte, []byte, error) {
	if request != nil && hasUnknownControl(request) {
		return nil, nil, ErrWriterDenied
	}
	if request == nil || request.Writer == nil || len(request.RequestId) != 16 || request.Kind != kind || request.AuthoritySchema != c.config.AuthoritySchema || !equalStrings(request.ProtectedSchemas, c.config.ProtectedSchemas) || !bytes.Equal(request.DeploymentDigest, c.config.PhysicalAuthoritySHA256) || len(request.Writer.WriterKey) != 16 || request.Writer.Generation != c.config.Generation {
		return nil, nil, ErrWriterDenied
	}
	// REGISTER 不绑 epoch:名册是预先渲染的,每次 cutover 或回滚 epoch 都加 2,绑了整份名册就废了(规格 §2)。RETIRE 绑,它要和同 epoch 的维护 run 对账。
	if kind == databasepb.SqlWriterLifecycleReceipt_REGISTER && request.ExpectedEpoch != 0 {
		return nil, nil, ErrWriterDenied
	}
	if kind == databasepb.SqlWriterLifecycleReceipt_RETIRE && (request.ExpectedEpoch == 0 || request.ExpectedCatalogRevision == 0) {
		return nil, nil, ErrWriterDenied
	}
	if request.DeploymentId == "" || len(request.DeploymentId) > 256 {
		return nil, nil, ErrWriterDenied
	}
	if len(request.Writer.InstanceId) != 16 || !validPrincipal(string(request.Writer.SqlPrincipal)) || len(request.Writer.RegistrationDigest) != 32 || request.Writer.State != databasepb.SqlWriterRegistry_ACTIVE || len(request.MaintenanceRunId) != 0 && len(request.MaintenanceRunId) != 16 {
		return nil, nil, ErrWriterDenied
	}
	// 每一代都有槽位上的序号(writer-roster-exhaustion-20261106.md §5.1)。
	if request.Writer.BootSeq == 0 {
		return nil, nil, ErrWriterDenied
	}
	// successor_request_id 只出现在换代退休里:由同一槽位新一代的注册事务写,没有维护 run。
	if len(request.SuccessorRequestId) != 0 && (kind != databasepb.SqlWriterLifecycleReceipt_RETIRE || len(request.SuccessorRequestId) != 16 || len(request.MaintenanceRunId) != 0) {
		return nil, nil, ErrWriterDenied
	}
	// registered_by 是登记这一代的工作负载身份,闸门不解释它,只限长度和字符;缩容收尾拿它判这一代归不归自己(§5.9)。
	if !validRegisteredBy(request.RegisteredBy) {
		return nil, nil, ErrWriterDenied
	}
	raw, err := deterministic(request)
	if err != nil {
		return nil, nil, err
	}
	if kind == databasepb.SqlWriterLifecycleReceipt_REGISTER {
		canonical, err := CanonicalRegistrationRequest(request)
		if err != nil {
			return nil, nil, err
		}
		if !bytes.Equal(canonical.Writer.RegistrationDigest, request.Writer.RegistrationDigest) {
			return nil, nil, ErrWriterDenied
		}
		return raw, bytes.Clone(canonical.Writer.RegistrationDigest), nil
	}
	sum := sha256.Sum256(raw)
	return raw, sum[:], nil
}

// registeredByLimit 是 registered_by 的长度上限:k8s-sa: 前缀加 namespace(63)、ServiceAccount 名(253)与 UID(36),留足余量。
const registeredByLimit = 512

// validRegisteredBy 核 registered_by 的形状:可以为空(集群外登记),不超长,不含控制字符。
func validRegisteredBy(identity string) bool {
	if len(identity) > registeredByLimit {
		return false
	}
	for _, c := range identity {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// CanonicalRegistrationRequest 的唯一摘要规则包含deployment和已核锁资格，排除摘要自身。
func CanonicalRegistrationRequest(input *databasepb.SqlWriterLifecycleReceipt_Request) (*databasepb.SqlWriterLifecycleReceipt_Request, error) {
	if input != nil && hasUnknownControl(input) {
		return nil, ErrWriterDenied
	}
	if input == nil || input.Writer == nil || input.Kind != databasepb.SqlWriterLifecycleReceipt_REGISTER || len(input.RequestId) != 16 || len(input.Writer.WriterKey) != 16 || len(input.Writer.InstanceId) != 16 || input.Writer.BootSeq == 0 || len(input.SuccessorRequestId) != 0 || input.DeploymentId == "" || len(input.LockQualificationSha256) != 32 || (input.LockPrimitive != databasepb.SqlWriterBootGrant_SELECT_ONLY && input.LockPrimitive != databasepb.SqlWriterBootGrant_LOCK_TOUCH) {
		return nil, ErrWriterDenied
	}
	request := proto.Clone(input).(*databasepb.SqlWriterLifecycleReceipt_Request)
	request.Writer.RegistrationDigest = nil
	raw, err := deterministic(request)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	request.Writer.RegistrationDigest = bytes.Clone(digest[:])
	return request, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
func (c *Catalog) insertLifecycle(ctx context.Context, tx *sql.Tx, request *databasepb.SqlWriterLifecycleReceipt_Request, raw, digest []byte, epoch, revision uint64) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO "+c.table("writer_lifecycle_receipt")+"(request_id,kind,generation,request_digest,request_proto,previous_epoch,resulting_epoch,catalog_revision) VALUES(?,?,?,?,?,?,?,?)", request.RequestId, request.Kind, c.config.Generation, digest, raw, epoch, epoch, revision)
	return err
}

// registryColumns 是读一行注册的列,顺序与 scanRegistry 一致。
const registryColumns = "writer_key,generation,instance_id,sql_principal,registration_digest,state,registered_ms,boot_seq"

func scanRegistry(row interface{ Scan(...any) error }) (*databasepb.SqlWriterRegistry, error) {
	r := &databasepb.SqlWriterRegistry{}
	if err := row.Scan(&r.WriterKey, &r.Generation, &r.InstanceId, &r.SqlPrincipal, &r.RegistrationDigest, &r.State, &r.RegisteredMs, &r.BootSeq); err != nil {
		return nil, err
	}
	return r, nil
}

// validRegistry 核从库里读出的一行注册:身份长度、本世代、状态、槽位序号。
func (c *Catalog) validRegistry(row *databasepb.SqlWriterRegistry) bool {
	return row != nil && len(row.WriterKey) == 16 && row.Generation == c.config.Generation && len(row.InstanceId) == 16 && validPrincipal(string(row.SqlPrincipal)) && len(row.RegistrationDigest) == 32 && row.BootSeq != 0 &&
		(row.State == databasepb.SqlWriterRegistry_ACTIVE || row.State == databasepb.SqlWriterRegistry_REVOKED)
}

// LatestBoot 读这个账号(槽位)在本逻辑库最新的一代,即 boot_seq 最大的那一行;从没注册过回 nil。
// 只读、不加锁:注册器拿它定新一代的 boot_seq,Register 持锁之后复核(writer-roster-exhaustion-20261106.md §5.2)。
func (c *Catalog) LatestBoot(ctx context.Context, principal []byte) (*databasepb.SqlWriterRegistry, error) {
	if !validPrincipal(string(principal)) {
		return nil, ErrWriterDenied
	}
	row, err := scanRegistry(c.db.QueryRowContext(ctx, "SELECT "+registryColumns+" FROM "+c.table("writer_registry")+" WHERE sql_principal=? ORDER BY boot_seq DESC LIMIT 1", principal))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !c.validRegistry(row) {
		return nil, ErrWriterDenied
	}
	return row, nil
}

// Registration 读一代的 REGISTER 原件:永久收据里那份完整请求。缩容收尾拿它看这一代是谁登记的(registered_by)。
// 按登记行的 registration_digest 走 (kind, request_digest) 索引找到收据,再按 request_id 过 readLifecycleReceipt 的全文与摘要校验;
// 收据里的 writer 必须就是这一代(writer key、instance、账号、序号、摘要逐项相同)。找不到、不止一份、对不上都拒绝,不猜。
// 只读、不加锁:REGISTER 收据只追加,落地之后不会变。
func (c *Catalog) Registration(ctx context.Context, writer *databasepb.SqlWriterRegistry) (*databasepb.SqlWriterLifecycleReceipt_Request, error) {
	if !c.validRegistry(writer) {
		return nil, ErrWriterDenied
	}
	rows, err := c.db.QueryContext(ctx, "SELECT request_id FROM "+c.table("writer_lifecycle_receipt")+" WHERE kind=1 AND request_digest=? LIMIT 2", writer.RegistrationDigest)
	if err != nil {
		return nil, err
	}
	var ids [][]byte
	for rows.Next() {
		var id []byte
		if scanErr := rows.Scan(&id); scanErr != nil {
			return nil, errors.Join(scanErr, rows.Close())
		}
		ids = append(ids, bytes.Clone(id))
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(ids) != 1 {
		return nil, ErrWriterDenied
	}
	receipt, err := c.readLifecycleReceipt(ctx, c.db, ids[0])
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrWriterDenied
	}
	if err != nil {
		return nil, err
	}
	request := &databasepb.SqlWriterLifecycleReceipt_Request{}
	if receipt.Kind != databasepb.SqlWriterLifecycleReceipt_REGISTER || proto.Unmarshal(receipt.RequestProto, request) != nil || request.Writer == nil {
		return nil, ErrWriterDenied
	}
	registered := request.Writer
	if !bytes.Equal(registered.WriterKey, writer.WriterKey) || !bytes.Equal(registered.InstanceId, writer.InstanceId) || !bytes.Equal(registered.SqlPrincipal, writer.SqlPrincipal) ||
		!bytes.Equal(registered.RegistrationDigest, writer.RegistrationDigest) || registered.BootSeq != writer.BootSeq || registered.Generation != writer.Generation {
		return nil, ErrWriterDenied
	}
	return request, nil
}

// landedRegistration 查同 request_id 的收据:在且全文、摘要都相同,就是这份请求已经落地(幂等重放);
// 在而不同,说明 request_id 被别的请求占了,拒绝。q 是连接池或事务。
func (c *Catalog) landedRegistration(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id, raw, digest []byte) (*databasepb.SqlWriterLifecycleReceipt, bool, error) {
	previous, err := c.readLifecycleReceipt(ctx, q, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if previous.Kind != databasepb.SqlWriterLifecycleReceipt_REGISTER || !bytes.Equal(previous.RequestDigest, digest) || !bytes.Equal(previous.RequestProto, raw) {
		return nil, false, ErrWriterDenied
	}
	return previous, true, nil
}

// RegistrationReady 只读核这份 REGISTER 此刻能不能落地:世代、闸门、维护 run、槽位序号。
// 一代要注册几个逻辑库时先逐库过一遍,第一份写下去之前就知道有没有注定失败的库,少留半套注册。
// 这份请求已经落地(同 request_id、同全文的收据在)回 nil:init 重跑时,已经注册过的库不算失败。
// 闸门冻结回 ErrWriterFrozen,重试就好;别的不符回 ErrWriterDenied。提交点仍是 Register 自己持锁再判一次。
func (c *Catalog) RegistrationReady(ctx context.Context, request *databasepb.SqlWriterLifecycleReceipt_Request) error {
	raw, digest, err := c.validateLifecycle(request, databasepb.SqlWriterLifecycleReceipt_REGISTER)
	if err != nil {
		return err
	}
	if _, found, err := c.landedRegistration(ctx, c.db, request.RequestId, raw, digest); err != nil || found {
		return err
	}
	meta, err := c.CurrentMeta(ctx)
	if err != nil {
		return err
	}
	if meta.Writable != 1 {
		return ErrWriterFrozen
	}
	if !bytes.Equal(meta.FreezeRunId, request.MaintenanceRunId) {
		return ErrWriterDenied
	}
	latest, err := c.LatestBoot(ctx, request.Writer.SqlPrincipal)
	if err != nil || latest == nil {
		return err
	}
	var active *databasepb.SqlWriterRegistry
	if latest.State == databasepb.SqlWriterRegistry_ACTIVE {
		active = latest
	}
	return succession(latest.BootSeq, active, latest.WriterKey, request.Writer, meta)
}

// succession 判新一代 next 能不能接在槽位当前状态后面。Register 持锁时判一次,RegistrationReady 预检时用同一条规则:
//   - next 的 boot_seq 要大于这个账号已有的最大号 maxSeq(CAS):陈旧请求、同序号另一个 Pod 抢先注册之后的重放都回拒绝;
//   - 有 ACTIVE 的上一代时要换代:它必须就是调用方锁住的那一代(lockedKey),而且维护 run 没开(排空期间不换代)。
func succession(maxSeq uint64, active *databasepb.SqlWriterRegistry, lockedKey []byte, next *databasepb.SqlWriterRegistry, meta *databasepb.RouteMeta) error {
	if next == nil || meta == nil || next.BootSeq <= maxSeq {
		return ErrWriterDenied
	}
	if active == nil {
		return nil
	}
	if !bytes.Equal(active.WriterKey, lockedKey) || len(meta.FreezeRunId) != 0 {
		return ErrWriterDenied
	}
	return nil
}

// Register 注册一个槽位的新一代(缺口清单第 22 条,writer-roster-exhaustion-20261106.md §5.2)。
// 槽位就是 SQL 账号:这个账号的上一代还 ACTIVE,就在同一事务里把它退休(换代),所以一个账号在本逻辑库至多一代 ACTIVE。
//
// 锁序与 Retire、冻结相同:上一代的 64 个 slot → route_meta → 本账号的注册行。上一代的在途事务持着自己的 slot 行锁,
// 换代要等它们提交;换代删掉上一代的 64 个 slot 行(endGeneration,§5.8),提交之后上一代下一笔事务在闸门上找不到自己的 slot 行,写不进去。
// 请求的 boot_seq 必须大于本账号已有的全部 boot_seq(CAS)。同一请求重放幂等:事务外、拿到锁之后各查一次同 request_id 的收据,
// 所以 init 重跑、上一次提交结局未知时可以原样重发,最多落地一次。
// 不核请求里的 epoch:新一代的 slot 按持 meta 锁读到的当前 epoch 建,收据记这个实际值,安全性论证见规格 §2。
// 闸门冻结回 ErrWriterFrozen:事务已回滚,确定没有落地,调用方可以用同一请求重试。
func (c *Catalog) Register(ctx context.Context, request *databasepb.SqlWriterLifecycleReceipt_Request) (*databasepb.SqlWriterLifecycleReceipt, error) {
	raw, digest, err := c.validateLifecycle(request, databasepb.SqlWriterLifecycleReceipt_REGISTER)
	if err != nil {
		return nil, err
	}
	if previous, found, err := c.landedRegistration(ctx, c.db, request.RequestId, raw, digest); err != nil || found {
		return previous, err
	}
	// 预读只为知道要锁谁的 slot;事务里持锁复核。
	head, err := c.LatestBoot(ctx, request.Writer.SqlPrincipal)
	if err != nil {
		return nil, err
	}
	var predecessorKey []byte
	if head != nil && head.State == databasepb.SqlWriterRegistry_ACTIVE {
		predecessorKey = head.WriterKey
	}
	var replayed *databasepb.SqlWriterLifecycleReceipt
	err = c.transaction(ctx, func(tx *sql.Tx) error {
		// 预读之后上一代可能已被别的事务结束(人工退休、同序号另一个 Pod 先换了代),它的 slot 行随之删了,这里拿到空集;
		// 下面持 meta 锁读槽位的真实状态再判,结局与上一代行还在时相同。
		var predecessorSlots []*databasepb.SqlWriterSlot
		if predecessorKey != nil {
			rows, err := c.lockSlotRows(ctx, tx, predecessorKey)
			if err != nil {
				return err
			}
			predecessorSlots = rows
		}
		meta, err := c.meta(ctx, tx, true)
		if err != nil {
			return err
		}
		// 并发重放、上一次提交结局未知:持锁之后,同 request_id 的收据要么已经在,要么不会再出现。
		previous, found, err := c.landedRegistration(ctx, tx, request.RequestId, raw, digest)
		if err != nil {
			return err
		}
		if found {
			replayed = previous
			return nil
		}
		if err = c.registrationGate(ctx, tx, meta, request); err != nil {
			return err
		}
		maxSeq, active, err := c.slotHead(ctx, tx, request.Writer.SqlPrincipal)
		if err != nil {
			return err
		}
		// 只退休持锁的那一代:ACTIVE 的换了人说明预读之后目录变了,回拒绝,调用方重试。
		// 排空期间不换代:run 的 ACTIVE 记账只认同 run 的退休(db-write-fencing-mysql.md 2026-10-26 节)。
		if err = succession(maxSeq, active, predecessorKey, request.Writer, meta); err != nil {
			return err
		}
		if active != nil && !c.activeSlotsAt(predecessorSlots, meta.WriterEpoch) {
			return ErrWriterDenied
		}
		revision, err := checkedIncrement(meta.CatalogRevision)
		if err != nil {
			return err
		}
		writer := request.Writer
		_, err = tx.ExecContext(ctx, "INSERT INTO "+c.table("writer_registry")+"(writer_key,generation,instance_id,sql_principal,registration_digest,state,registered_ms,retirement_request_id,retirement_digest,retired_ms,boot_seq) VALUES(?,?,?,?,?,1,?,?,?,0,?)", writer.WriterKey, writer.Generation, writer.InstanceId, writer.SqlPrincipal, writer.RegistrationDigest, writer.RegisteredMs, []byte{}, []byte{}, writer.BootSeq)
		if err != nil {
			return err
		}
		for slot := 0; slot < WriterSlotCount; slot++ {
			if _, err = tx.ExecContext(ctx, "INSERT INTO "+c.table("writer_slot")+"(writer_key,slot,generation,writer_epoch,state,lock_touch) VALUES(?,?,?,?,1,0)", writer.WriterKey, slot, writer.Generation, meta.WriterEpoch); err != nil {
				return err
			}
		}
		if err = c.insertLifecycle(ctx, tx, request, raw, digest, meta.WriterEpoch, revision); err != nil {
			return err
		}
		// RETIRE 排在 REGISTER 之后:带 expected_catalog_revision 的 REGISTER 仍满足「收据版本 = 期望 + 1」。同一事务,外面看不到先后。
		if active != nil {
			if revision, err = c.retireSuperseded(ctx, tx, request, active, meta.WriterEpoch, revision); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE "+c.table("route_meta")+" SET catalog_revision=? WHERE id=1", revision)
		return err
	})
	if err != nil {
		return nil, err
	}
	if replayed != nil {
		return replayed, nil
	}
	return c.LifecycleReceipt(ctx, request.RequestId)
}

// registrationGate 是注册在 meta 锁下的闸门条件:可写、目录版本(请求绑了才核)、维护 run(run 开着时只有同 run 的 SQL_RELEASED 能注册)。
func (c *Catalog) registrationGate(ctx context.Context, tx *sql.Tx, meta *databasepb.RouteMeta, request *databasepb.SqlWriterLifecycleReceipt_Request) error {
	if meta.Writable != 1 {
		return ErrWriterFrozen
	}
	if request.ExpectedCatalogRevision != 0 && meta.CatalogRevision != request.ExpectedCatalogRevision {
		return ErrWriterDenied
	}
	if len(meta.FreezeRunId) == 0 {
		if len(request.MaintenanceRunId) != 0 {
			return ErrWriterDenied
		}
		return nil
	}
	if len(request.MaintenanceRunId) != 16 || !bytes.Equal(request.MaintenanceRunId, meta.FreezeRunId) {
		return ErrWriterDenied
	}
	run, err := c.readRun(ctx, tx, request.MaintenanceRunId, true)
	if err != nil {
		return err
	}
	if run.Phase != databasepb.SqlWriterDrainRun_SQL_RELEASED || run.Generation != c.config.Generation {
		return ErrWriterDenied
	}
	release, err := c.readReceipt(ctx, tx, run.LatestReceiptId)
	if err != nil {
		return err
	}
	if release.Kind != databasepb.SqlWriterMaintenanceReceipt_RELEASE || release.Phase != databasepb.SqlWriterMaintenanceReceipt_RELEASED || !bytes.Equal(release.ReceiptDigest, run.LatestReceiptDigest) || release.AfterEpoch != meta.WriterEpoch {
		return ErrWriterDenied
	}
	return nil
}

// slotHead 在 meta 锁下读本账号(槽位)的当前状态:已有的最大 boot_seq,和 ACTIVE 的那一代(锁住)。
// 不变量:ACTIVE 至多一行,有的话就是 boot_seq 最大的那一行。不符合就拒绝,不替它修。
func (c *Catalog) slotHead(ctx context.Context, tx *sql.Tx, principal []byte) (uint64, *databasepb.SqlWriterRegistry, error) {
	var maxSeq uint64
	err := tx.QueryRowContext(ctx, "SELECT boot_seq FROM "+c.table("writer_registry")+" WHERE sql_principal=? ORDER BY boot_seq DESC LIMIT 1", principal).Scan(&maxSeq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+registryColumns+" FROM "+c.table("writer_registry")+" WHERE state=1 AND sql_principal=? FOR UPDATE", principal)
	if err != nil {
		return 0, nil, err
	}
	var active []*databasepb.SqlWriterRegistry
	for rows.Next() {
		row, scanErr := scanRegistry(rows)
		if scanErr != nil {
			return 0, nil, errors.Join(scanErr, rows.Close())
		}
		active = append(active, row)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, nil, err
	}
	switch {
	case len(active) == 0:
		return maxSeq, nil, nil
	case len(active) == 1 && c.validRegistry(active[0]) && active[0].BootSeq == maxSeq:
		return maxSeq, active[0], nil
	default:
		return 0, nil, ErrWriterDenied
	}
}

// retireSuperseded 在换代事务里退休上一代:结束这一代(endGeneration),追加一份 RETIRE 全文收据,版本 revision+1,返回这个新版本。
// 收据的 successor_request_id 指向这次 REGISTER,deployment_id 是新一代的部署;没有维护 run(排空期间不换代)。
func (c *Catalog) retireSuperseded(ctx context.Context, tx *sql.Tx, register *databasepb.SqlWriterLifecycleReceipt_Request, predecessor *databasepb.SqlWriterRegistry, epoch, revision uint64) (uint64, error) {
	retire := successionRetirement(register, predecessor, epoch, revision)
	raw, digest, err := c.validateLifecycle(retire, databasepb.SqlWriterLifecycleReceipt_RETIRE)
	if err != nil {
		return 0, err
	}
	next, err := checkedIncrement(revision)
	if err != nil {
		return 0, err
	}
	if err = c.endGeneration(ctx, tx, predecessor, epoch, retire.RequestId, digest); err != nil {
		return 0, err
	}
	if err = c.insertLifecycle(ctx, tx, retire, raw, digest, epoch, next); err != nil {
		return 0, err
	}
	return next, nil
}

// endGeneration 结束一代写者:删掉它的 64 个 slot 行,登记行置 REVOKED 并记下退休它的那份 RETIRE(writer-roster-exhaustion-20261106.md §5.8)。
// 换代(retireSuperseded)、人工与排空退休(Retire)都走这里,调用时本事务已经锁齐这 64 行、核过它们在 epoch 上 ACTIVE:
//   - 锁齐说明这一代的在途写事务都已提交或回滚:每笔写事务从进闸门到提交,一直持着自己轮到的那一行;
//   - slot 行只有锁、epoch 和状态,不是证据。删掉之后这一代再开事务,在闸门上找不到自己的行,和读到 REVOKED 一样被拒绝;
//     不删的话每次启动在每个逻辑库留下 64 行,随启动次数无界增长;
//   - 登记行不删:它是 writer key、instance、(账号, 序号)唯一约束的墓碑,删了的 slot 行就不可能被同一个 writer key 再建出来;
//     它也是这个账号 boot_seq 的高水位。收据同样不删,是这一代注册与退休的永久证明。
//
// 删除带 state=1 与 epoch 条件,必须正好删 64 行;登记行按全部身份字段匹配,必须正好 1 行。不符就拒绝,事务回滚。
func (c *Catalog) endGeneration(ctx context.Context, tx *sql.Tx, writer *databasepb.SqlWriterRegistry, epoch uint64, retirementID, retirementDigest []byte) error {
	result, err := tx.ExecContext(ctx, "DELETE FROM "+c.table("writer_slot")+" WHERE writer_key=? AND generation=? AND writer_epoch=? AND state=1", writer.WriterKey, c.config.Generation, epoch)
	if err != nil {
		return err
	}
	if err = affected(result, WriterSlotCount); err != nil {
		return err
	}
	result, err = tx.ExecContext(ctx, "UPDATE "+c.table("writer_registry")+" SET state=2,retirement_request_id=?,retirement_digest=?,retired_ms=CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED) WHERE writer_key=? AND generation=? AND instance_id=? AND sql_principal=? AND registration_digest=? AND boot_seq=? AND state=1", retirementID, retirementDigest, writer.WriterKey, c.config.Generation, writer.InstanceId, writer.SqlPrincipal, writer.RegistrationDigest, writer.BootSeq)
	if err != nil {
		return err
	}
	return affected(result, 1)
}

// successionRetirement 是换代退休的 RETIRE 全文:退休上一代原样的注册行,由这次 REGISTER 发起。
// request_id 由 REGISTER 的 request_id 派生,一次换代只对应一份;expected_catalog_revision 是 REGISTER 落地之后的版本。
func successionRetirement(register *databasepb.SqlWriterLifecycleReceipt_Request, predecessor *databasepb.SqlWriterRegistry, epoch, revision uint64) *databasepb.SqlWriterLifecycleReceipt_Request {
	id := sha256.Sum256(append([]byte("mmorpg-sql-writer-succession-retire\x00"), register.RequestId...))
	return &databasepb.SqlWriterLifecycleReceipt_Request{
		RequestId:               bytes.Clone(id[:16]),
		Kind:                    databasepb.SqlWriterLifecycleReceipt_RETIRE,
		Writer:                  proto.Clone(predecessor).(*databasepb.SqlWriterRegistry),
		ExpectedEpoch:           epoch,
		ExpectedCatalogRevision: revision,
		AuthoritySchema:         register.AuthoritySchema,
		ProtectedSchemas:        append([]string(nil), register.ProtectedSchemas...),
		DeploymentDigest:        bytes.Clone(register.DeploymentDigest),
		DeploymentId:            register.DeploymentId,
		SuccessorRequestId:      bytes.Clone(register.RequestId),
	}
}

// Retire 是人工(非 run)与排空(同 run)的退休。换代退休只由 Register 在同一事务里写,这里拒绝带 successor_request_id 的请求。
// 退休与换代一样走 endGeneration:这一代的 slot 行删掉,登记行置 REVOKED。已经结束的一代没有 slot 行,lockSlots 回 ErrWriterDenied。
// 同一请求重放在事务之前按收据原样返回,不受 slot 行已删影响。
func (c *Catalog) Retire(ctx context.Context, request *databasepb.SqlWriterLifecycleReceipt_Request) (*databasepb.SqlWriterLifecycleReceipt, error) {
	raw, digest, err := c.validateLifecycle(request, databasepb.SqlWriterLifecycleReceipt_RETIRE)
	if err != nil {
		return nil, err
	}
	if len(request.SuccessorRequestId) != 0 {
		return nil, ErrWriterDenied
	}
	if old, readErr := c.LifecycleReceipt(ctx, request.RequestId); readErr == nil {
		if bytes.Equal(old.RequestDigest, digest) && bytes.Equal(old.RequestProto, raw) {
			return old, nil
		}
		return nil, ErrWriterDenied
	} else if !errors.Is(readErr, sql.ErrNoRows) {
		return nil, readErr
	}
	err = c.transaction(ctx, func(tx *sql.Tx) error {
		if err := c.lockSlots(ctx, tx, [][]byte{request.Writer.WriterKey}, request.ExpectedEpoch); err != nil {
			return err
		}
		meta, err := c.meta(ctx, tx, true)
		if err != nil {
			return err
		}
		if meta.WriterEpoch != request.ExpectedEpoch || meta.CatalogRevision != request.ExpectedCatalogRevision {
			return ErrWriterDenied
		}
		// P0目录不可改写；同run的P1/P3退役由永久闭合原件证明，并在冻结前折叠进预期全集。
		if meta.Writable != 1 {
			return ErrWriterDenied
		}
		if len(meta.FreezeRunId) != 0 {
			if len(request.MaintenanceRunId) != 16 || !bytes.Equal(request.MaintenanceRunId, meta.FreezeRunId) {
				return ErrWriterDenied
			}
			run, err := c.readRun(ctx, tx, request.MaintenanceRunId, true)
			if err != nil {
				return err
			}
			if err = c.authorizeRunRetirement(ctx, tx, run, request, meta.CatalogRevision); err != nil {
				return err
			}
		} else if len(request.MaintenanceRunId) != 0 {
			return ErrWriterDenied
		}
		revision, err := checkedIncrement(meta.CatalogRevision)
		if err != nil {
			return err
		}
		if err = c.endGeneration(ctx, tx, request.Writer, meta.WriterEpoch, request.RequestId, digest); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE "+c.table("route_meta")+" SET catalog_revision=? WHERE id=1", revision); err != nil {
			return err
		}
		return c.insertLifecycle(ctx, tx, request, raw, digest, meta.WriterEpoch, revision)
	})
	if err != nil {
		return nil, err
	}
	return c.LifecycleReceipt(ctx, request.RequestId)
}

// FreezeWriters 冻结本逻辑库的闸门，不停服搬库（tools/dbmove cutover）的第一步。
// 先按 (writer_key,slot) 锁全部 ACTIVE 写者的全部 slot，再锁 meta：拿齐说明之前持 slot 的写事务都已结束。
// 提交后 writable=0、epoch+1，之后的写事务在闸门上回 ErrWriterFrozen；写者不用退休，身份和 boot 授权都不变。
// runID 是这次搬库的 16 字节标识，存进 freeze_run_id，排空 run 开着时拒绝，同 runID 重放幂等。
// 锁等不到（1205）原样返回，调用方在预算内重试；没有持锁写者时一笔短事务完成。
func (c *Catalog) FreezeWriters(ctx context.Context, runID []byte) (*databasepb.RouteMeta, error) {
	return c.changeGate(ctx, runID, false)
}

// ReleaseWriters 解冻同一个 runID 冻结的闸门，epoch 再 +1。两处用它：cutover 超预算时解冻源库；
// 复制追上之后解冻目标库（闸门表随复制过去，目标上的状态就是冻结点）。已解冻时重放幂等。
func (c *Catalog) ReleaseWriters(ctx context.Context, runID []byte) (*databasepb.RouteMeta, error) {
	return c.changeGate(ctx, runID, true)
}

func (c *Catalog) changeGate(ctx context.Context, runID []byte, release bool) (*databasepb.RouteMeta, error) {
	if len(runID) != 16 {
		return nil, ErrWriterDenied
	}
	before, err := c.CurrentMeta(ctx)
	if err != nil {
		return nil, err
	}
	if release && before.Writable == 1 && len(before.FreezeRunId) == 0 || !release && before.Writable == 0 && bytes.Equal(before.FreezeRunId, runID) {
		return before, nil
	}
	if !gateChangeAllowed(before, runID, release) {
		return nil, ErrWriterDenied
	}
	// 锁序同 changeWritable 与业务事务的进入路径：slot → meta。预读只为知道要锁谁，事务里按 CURRENT 复核。
	keys, err := c.ActiveWriterKeys(ctx)
	if err != nil {
		return nil, err
	}
	next, err := checkedIncrement(before.WriterEpoch)
	if err != nil {
		return nil, err
	}
	after := proto.Clone(before).(*databasepb.RouteMeta)
	after.WriterEpoch = next
	after.Writable = 0
	after.FreezeRunId = bytes.Clone(runID)
	if release {
		after.Writable = 1
		after.FreezeRunId = []byte{}
	}
	err = c.transaction(ctx, func(tx *sql.Tx) error {
		if err := c.lockSlots(ctx, tx, keys, before.WriterEpoch); err != nil {
			return err
		}
		meta, err := c.meta(ctx, tx, true)
		if err != nil {
			return err
		}
		if meta.WriterEpoch != before.WriterEpoch || meta.CatalogRevision != before.CatalogRevision || !gateChangeAllowed(meta, runID, release) {
			return ErrWriterDenied
		}
		current, err := c.active(ctx, tx, true)
		if err != nil {
			return err
		}
		if !exactKeys(current, keys) {
			return ErrWriterDenied
		}
		for _, key := range keys {
			result, err := tx.ExecContext(ctx, "UPDATE "+c.table("writer_slot")+" SET writer_epoch=? WHERE writer_key=? AND writer_epoch=? AND state=1", next, key, before.WriterEpoch)
			if err != nil {
				return err
			}
			if err = affected(result, WriterSlotCount); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE "+c.table("route_meta")+" SET writer_epoch=?,writable=?,freeze_run_id=? WHERE id=1", after.WriterEpoch, after.Writable, after.FreezeRunId)
		return err
	})
	if err != nil {
		return nil, err
	}
	return after, nil
}

// 冻结只从「可写、没有维护 run」出发；解冻只认冻结它的那个 runID。
func gateChangeAllowed(meta *databasepb.RouteMeta, runID []byte, release bool) bool {
	if release {
		return meta.Writable == 0 && bytes.Equal(meta.FreezeRunId, runID)
	}
	return meta.Writable == 1 && len(meta.FreezeRunId) == 0
}

func (c *Catalog) ActiveWriterKeys(ctx context.Context) ([][]byte, error) {
	return c.active(ctx, c.db, false)
}
func (c *Catalog) CurrentMeta(ctx context.Context) (*databasepb.RouteMeta, error) {
	return c.meta(ctx, c.db, false)
}
func sortedWriterKeys(values [][]byte) [][]byte {
	keys := make([][]byte, len(values))
	for i := range values {
		keys[i] = bytes.Clone(values[i])
	}
	sort.Slice(keys, func(i, j int) bool { return bytes.Compare(keys[i], keys[j]) < 0 })
	return keys
}

// CatalogBootstrapStatements 返回本仓正式proto对应的唯一预建DDL副本：每个逻辑库各建一份，闸门跟着库走。
// schema预建与跨Go模块fixture共用这里，调用者不得复制一份目录表DDL。
func CatalogBootstrapStatements() map[string]string {
	return map[string]string{
		"route_meta":                     catalogRouteMetaBootstrapDDL,
		"writer_registry":                catalogWriterRegistryBootstrapDDL,
		"writer_slot":                    catalogWriterSlotBootstrapDDL,
		"writer_lifecycle_receipt":       catalogWriterLifecycleReceiptBootstrapDDL,
		"sql_writer_drain_run":           catalogWriterDrainRunBootstrapDDL,
		"sql_writer_freeze_ticket":       catalogWriterFreezeTicketBootstrapDDL,
		"sql_writer_maintenance_receipt": catalogWriterMaintenanceReceiptBootstrapDDL,
		MoveSentinelTable:                catalogMoveSentinelBootstrapDDL,
	}
}

// PrepareCatalogSchema 仅用于未分发normal凭据的独立fresh-prestart和自有fixture。
// 必须连接目标schema；任何已有目录表均拒绝，不以IF NOT EXISTS升级未知旧布局。
func PrepareCatalogSchema(ctx context.Context, db *sql.DB, schema, generation string) error {
	if db == nil || !validIdentifier(schema) || !validGeneration(generation) {
		return ErrWriterDenied
	}
	var actual string
	if err := db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&actual); err != nil {
		return err
	}
	if actual != schema {
		return ErrWriterDenied
	}
	statements := CatalogBootstrapStatements()
	names := make([]string, 0, len(statements))
	for name := range statements {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		var count uint64
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=? AND table_name=?", schema, name).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return errors.New("fresh schema preparation refuses to take over existing authority tables")
		}
	}
	for _, name := range names {
		if _, err := db.ExecContext(ctx, statements[name]); err != nil {
			return err
		}
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO route_meta(id,generation,writable,writer_epoch,catalog_revision,freeze_run_id) VALUES(1,?,1,1,1,?)", generation, []byte{}); err != nil {
		return err
	}
	if err := DenyWriterSlotRegionMerge(ctx, db, schema); err != nil {
		return err
	}
	return VerifyCatalogSchema(ctx, db, schema)
}

// EnsureCatalogSchema 是各服务 -migrate 的入口：在当前逻辑库建闸门表并种 route_meta，然后核形状。可重复执行。
// 和 PrepareCatalogSchema 的区别：这里已有的表和行一个字节都不动（尤其不换 generation，写者资格的每个事务都核它）。
// 不用 ON DUPLICATE KEY：schema 账号对 route_meta 只有 CREATE、INSERT。
// 最后在 TiDB 上核一遍这个逻辑库里没有非聚簇的表(RequireEveryTableClustered)。
func EnsureCatalogSchema(ctx context.Context, db *sql.DB, schema string) error {
	if db == nil || !validIdentifier(schema) {
		return ErrWriterDenied
	}
	var actual string
	if err := db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&actual); err != nil {
		return err
	}
	if actual != schema {
		return ErrWriterDenied
	}
	statements := CatalogBootstrapStatements()
	names := make([]string, 0, len(statements))
	for name := range statements {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err := db.ExecContext(ctx, statements[name]); err != nil {
			return err
		}
	}
	var rows int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM route_meta WHERE id=1").Scan(&rows); err != nil {
		return err
	}
	if rows == 0 {
		var seed [16]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, "INSERT INTO route_meta(id,generation,writable,writer_epoch,catalog_revision,freeze_run_id) VALUES(1,?,1,1,1,?)", hex.EncodeToString(seed[:]), []byte{})
		var server *mysql.MySQLError
		if err != nil && !(errors.As(err, &server) && server.Number == mysqlErrDuplicateEntry) {
			return err
		}
	}
	// 表属性是 PD 的放置元数据,不动表结构和任何一行;重复设是同一个值。
	if err := DenyWriterSlotRegionMerge(ctx, db, schema); err != nil {
		return err
	}
	if err := VerifyCatalogSchema(ctx, db, schema); err != nil {
		return err
	}
	return RequireEveryTableClustered(ctx, db, schema)
}

// RequireEveryTableClustered 核 TiDB 上 schema 库里每张表的主键都是聚簇的,MySQL 上什么都不做。只读。
// 每个逻辑库的迁移建完表之后调:EnsureCatalogSchema 的最后一步;不走它的 data_service(目录库、流水库);
// writer_authority prepare-schema 在 EnsureCatalogSchema 之后才建业务表,建完再调一次。
//
// 聚簇属性建表后改不了(docs/design/horizontal-scale-logical-db.md §8.6),带着一张非聚簇的表上线就再也换不回来。
// 本仓建表的连接都把会话钉成聚簇,所以查出来的只会是按 2026-12-11 之前的布局建的表,或者不经本仓迁移建的表。
// 整库查一次:各迁移入口不用各报一份表清单,闸门表、迁移台账、以后新加的表都管得到。
// 没有主键的表 TiDB 也报 NONCLUSTERED(行按自增的 _tidb_rowid 排,写入集中在一处),一并拦下。
func RequireEveryTableClustered(ctx context.Context, db *sql.DB, schema string) error {
	if db == nil || !validIdentifier(schema) {
		return ErrWriterDenied
	}
	tidb, err := serverIsTiDB(ctx, db)
	if err != nil || !tidb {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT table_name,table_type,TIDB_PK_TYPE FROM information_schema.tables WHERE table_schema=?", schema)
	if err != nil {
		return fmt.Errorf("read TIDB_PK_TYPE of the tables in %s: %w", schema, err)
	}
	defer rows.Close()
	var nonclustered []string
	for rows.Next() {
		var table string
		var tableType, pkType sql.NullString
		if err := rows.Scan(&table, &tableType, &pkType); err != nil {
			return fmt.Errorf("read TIDB_PK_TYPE of the tables in %s: %w", schema, err)
		}
		// 视图、序列没有主键布局,只看表。
		if strings.EqualFold(tableType.String, "BASE TABLE") && !strings.EqualFold(pkType.String, "CLUSTERED") {
			nonclustered = append(nonclustered, table)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read TIDB_PK_TYPE of the tables in %s: %w", schema, err)
	}
	if len(nonclustered) != 0 {
		sort.Strings(nonclustered)
		return fmt.Errorf("database %s has tables whose TIDB_PK_TYPE is not CLUSTERED (a non-clustered primary key, or no primary key): %s; "+
			"TiDB cannot convert a primary key between clustered and non-clustered in place, drop and recreate them "+
			"(they were created with the pre-2026-12-11 layout or outside this repository's migrations)", schema, strings.Join(nonclustered, ", "))
	}
	return nil
}

// DenyWriterSlotRegionMerge 在 TiDB 上给 schema 库的 writer_slot 设 merge_option=deny,MySQL 上什么都不做。可重复执行。
//
// writer_slot 在 TiDB 上按槽号哈希分成 WriterSlotPartitions 个分区,建表时每个分区一个 Region;可这几个 Region 都很小,
// 不设这条,PD 过了 split-merge-interval 就把它们合回一个,全库写事务又压到同一个 Region 上
// (docs/design/db-write-fencing-mysql.md「2026-12-07 闸门表按槽号哈希分区」)。表级属性对全部分区生效。
//
// 建表之后由迁移调:EnsureCatalogSchema、PrepareCatalogSchema 与 data_service 的 migrateLogicalDB。
// BR 恢复与 TiCDC 复制都跳过设表属性的 DDL,整库搬迁之后由 dbmove 在目标库上再调一次(cutoverPreflight)。
// 要表的 ALTER 权限:schema 账号有库级 ALTER(maintenance_drain.ps1 的 ConvertTo-AuthoritySchemaRoleSql)。
func DenyWriterSlotRegionMerge(ctx context.Context, db *sql.DB, schema string) error {
	return DenyRegionMerge(ctx, db, schema, "writer_slot")
}

// DenyRegionMerge 在 TiDB 上给 schema 库的 table 设 merge_option=deny,MySQL 上什么都不做。可重复执行。
//
// 只给数据常驻的表设:先插后删的队列表设了之后,删空的旧 Region 再也合不掉,越积越多。
// 已经设过就不再发:ALTER … ATTRIBUTES 是 DDL,每次部署每个库都发一遍,就是每个库多一次 schema 版本变更;
// 先读 information_schema.attributes,读到 0(没设,或这一版的 ID 写法对不上)才发,两种情况结果都对。
// 权限:ALTER … ATTRIBUTES 走 ALTER TABLE,要表的 ALTER 权限;SPLIT TABLE 在 TiDB 计划构建里不登记权限(planbuilder.go)。
func DenyRegionMerge(ctx context.Context, db *sql.DB, schema, table string) error {
	return setMergeOption(ctx, db, schema, table, "deny")
}

// KeepPartitionRegionsApart 在 TiDB 上给分区表 table 设 merge_option=allow,MySQL 上什么都不做。可重复执行,权限同 DenyRegionMerge。
//
// 为什么要设:建表时每个分区一个 Region,可空分区都很小,不设表属性的话,PD 过了 split-merge-interval(默认 1 小时)就把它们合成一个,
// 开服流量又全压在这一个上。表上有任何一个属性,PD 就按每个分区的键范围记一条规则,从此不跨分区合并,属性值是 allow 也一样
// (TiDB v8.5 文档 table-attributes 的说明;PD v8.5.2 merge_checker.go 的 AllowMerge)。
// 为什么不是 deny:「状态 + 时间」打头的索引,旧条目会成片删空;deny 之下删空的 Region 再也合不掉,allow 只守分区边界,分区里面照常合并。
func KeepPartitionRegionsApart(ctx context.Context, db *sql.DB, schema, table string) error {
	return setMergeOption(ctx, db, schema, table, "allow")
}

func setMergeOption(ctx context.Context, db *sql.DB, schema, table, value string) error {
	if db == nil || !validIdentifier(schema) || !validIdentifier(table) {
		return ErrWriterDenied
	}
	tidb, err := serverIsTiDB(ctx, db)
	if err != nil || !tidb {
		return err
	}
	option := "merge_option=" + value
	var already int
	// TiDB 给表级属性记的 ID 是 schema/<库名>/<表名>,名字是小写。
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.attributes WHERE id=? AND attributes LIKE '%"+option+"%'",
		strings.ToLower("schema/"+schema+"/"+table)).Scan(&already); err != nil {
		return fmt.Errorf("read the attributes of %s.%s: %w", schema, table, err)
	}
	if already > 0 {
		return nil
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE "+qualified(schema, table)+" ATTRIBUTES '"+option+"'"); err != nil {
		return fmt.Errorf("set %s on %s.%s: %w", option, schema, table, err)
	}
	return nil
}

// scatteredIDSplitRegions 是按打散 ID 预切的段数。它不是上线后改不了的参数:数据多了 TiKV 按大小继续分裂,也可以随时在线加切点。
const scatteredIDSplitRegions = 16

// PresplitByScatteredID 是 PresplitResidentTable 的单列形式:主键只有一列、是发号器的 63 位打散 ID,没有要切的二级索引。role_fence 用它。
func PresplitByScatteredID(ctx context.Context, db *sql.DB, schema, table string) error {
	return PresplitResidentTable(ctx, db, schema, table, 1, ScatteredIDCuts(), nil)
}

// SplitIndex 是 PresplitResidentTable 要切的一条二级索引。
// Name 是库里的索引名:proto2mysql 建的表,普通索引叫 idx_<表名>_<在 OptionIndex 里的序号,从 0 起>,唯一键叫 uk_<表名>。
// Columns 是这条索引的列数:SPLIT … INDEX 的每个切点要给全每一列,首列之后补 0。
type SplitIndex struct {
	Name    string
	Columns int
}

// PresplitResidentTable 在 TiDB 上给 schema 库的 table 设 merge_option=deny,再把行数据和 indexes 里的每条索引按首列的值 leadingCuts 切开。
// MySQL 上什么都不做。可重复执行:属性已设就不再发,对已有的边界再切不产生新 Region。
//
// 为什么要做:新表的行数据和每条索引各只有一个 Region,开服流量全压在上面;空表上切出的段过了 PD 的 split-merge-interval(默认 1 小时)
// 又会被合回去,所以先设禁止合并再切。BR 恢复与 TiCDC 都不带表属性和切点,恢复或搬库之后重跑迁移补回。
//
// 表要满足三条(出处与取舍见 docs/design/horizontal-scale-logical-db.md §8.6):
//   - 主键聚簇。行数据按主键值切,primaryKeyColumns 是主键列数:多列聚簇主键的每个切点要给全每一列,只给首列 TiDB 报 ERROR 1136。
//     不是聚簇就报错、一条 SPLIT 都不发:聚簇属性建表后改不了,只能重建表。
//   - 主键和 indexes 里每条索引的首列是同一种值,在 leadingCuts 上均匀:打散 ID 传 i×2^59,片号传片号的等分点。
//     首列是时间、状态、名字的索引不要传进来。聚簇表没有单独的主键索引,indexes 里不要写 PRIMARY。
//   - 行和每条索引都不会有一段键范围被成片删空。表属性管整张表的键范围(行和全部索引),删空的 Region 禁止合并之后只增不减。
//     聚簇加打散主键的行数据满足;索引要逐条看,时间在前、旧条目会删的不满足。
//
// 权限同 DenyRegionMerge。
func PresplitResidentTable(ctx context.Context, db *sql.DB, schema, table string, primaryKeyColumns int, leadingCuts []uint64, indexes []SplitIndex) error {
	if db == nil || !validIdentifier(schema) || !validIdentifier(table) || primaryKeyColumns < 1 || len(leadingCuts) == 0 {
		return ErrWriterDenied
	}
	for _, index := range indexes {
		if !validIdentifier(index.Name) || strings.EqualFold(index.Name, "PRIMARY") || index.Columns < 1 {
			return ErrWriterDenied
		}
	}
	tidb, err := serverIsTiDB(ctx, db)
	if err != nil || !tidb {
		return err
	}
	if err := requireClusteredPrimaryKey(ctx, db, schema, table); err != nil {
		return err
	}
	if err := DenyRegionMerge(ctx, db, schema, table); err != nil {
		return err
	}
	for _, statement := range presplitStatements(schema, table, primaryKeyColumns, leadingCuts, indexes) {
		if err := execSplit(ctx, db, statement); err != nil {
			return fmt.Errorf("pre-split %s.%s: %w", schema, table, err)
		}
	}
	return nil
}

// RequireClusteredPrimaryKeys 核 TiDB 上 schema 库里 tables 这些表的主键都是聚簇的,MySQL 上什么都不做。
// 只给不经迁移入口、只能在启动时点名核的表用(scene_manager 的 owner 权威三张表);迁移入口用 RequireEveryTableClustered 整库核。
func RequireClusteredPrimaryKeys(ctx context.Context, db *sql.DB, schema string, tables []string) error {
	if db == nil || !validIdentifier(schema) {
		return ErrWriterDenied
	}
	tidb, err := serverIsTiDB(ctx, db)
	if err != nil || !tidb {
		return err
	}
	for _, table := range tables {
		if err := requireClusteredPrimaryKey(ctx, db, schema, table); err != nil {
			return err
		}
	}
	return nil
}

// requireClusteredPrimaryKey 核 TiDB 上 schema.table 的主键是聚簇的(information_schema.tables 的 TIDB_PK_TYPE)。
func requireClusteredPrimaryKey(ctx context.Context, db *sql.DB, schema, table string) error {
	var pkType string
	if err := db.QueryRowContext(ctx, "SELECT TIDB_PK_TYPE FROM information_schema.tables WHERE table_schema=? AND table_name=?", schema, table).Scan(&pkType); err != nil {
		return fmt.Errorf("read TIDB_PK_TYPE of %s.%s: %w", schema, table, err)
	}
	if !strings.EqualFold(pkType, "CLUSTERED") {
		return fmt.Errorf("table %s.%s has TIDB_PK_TYPE=%q, want CLUSTERED: TiDB cannot convert a primary key between clustered and non-clustered in place, drop and recreate the table (it was created with the pre-2026-12-11 layout or outside this repository's migrations)", schema, table, pkType)
	}
	return nil
}

// ScatteredIDCuts 是首列为发号器打散 ID 的表用的切点:把 63 位 ID 空间等分成 scatteredIDSplitRegions 段的 15 个值 i×2^59。
func ScatteredIDCuts() []uint64 {
	const step = (uint64(1) << 63) / scatteredIDSplitRegions
	cuts := make([]uint64, 0, scatteredIDSplitRegions-1)
	for i := uint64(1); i < scatteredIDSplitRegions; i++ {
		cuts = append(cuts, i*step)
	}
	return cuts
}

// presplitStatements 是 PresplitResidentTable 发的 SPLIT:先行数据(按主键值),后各条索引。
// 形状要过 statement.go 的 schemaSplitStatement(迁移账号的语句白名单只放行数字边界的 SPLIT)。
func presplitStatements(schema, table string, primaryKeyColumns int, leadingCuts []uint64, indexes []SplitIndex) []string {
	statements := []string{"SPLIT TABLE " + qualified(schema, table) + " BY " + splitBounds(leadingCuts, primaryKeyColumns)}
	for _, index := range indexes {
		statements = append(statements, "SPLIT TABLE "+qualified(schema, table)+" INDEX `"+index.Name+"` BY "+splitBounds(leadingCuts, index.Columns))
	}
	return statements
}

// splitBounds 把首列的切点写成 SPLIT … BY 的边界列表,每个边界 columns 列,首列之后补 0。
func splitBounds(leadingCuts []uint64, columns int) string {
	bounds := make([]string, 0, len(leadingCuts))
	for _, cut := range leadingCuts {
		bounds = append(bounds, fmt.Sprintf("(%d%s)", cut, strings.Repeat(",0", columns-1)))
	}
	return strings.Join(bounds, ", ")
}

// execSplit 发一条 SPLIT 并读它的结果行。读不到结果行按失败算:看不到结果不能当作切过了。
func execSplit(ctx context.Context, db *sql.DB, statement string) error {
	rows, err := db.QueryContext(ctx, statement)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return errors.New("SPLIT returned no result row")
	}
	return rows.Err()
}

// VerifyCatalogSchema 只读核正式proto字段、完整主键及防复用唯一键，normal不得修补。
func VerifyCatalogSchema(ctx context.Context, db *sql.DB, schema string) error {
	if db == nil || !validIdentifier(schema) {
		return ErrWriterDenied
	}
	// 一次目录核验固定在同一物理连接上，避免每条元数据查询重复初始化会话。
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	type tableShape struct {
		name    string
		fields  protoreflect.FieldDescriptors
		primary string
	}
	var tables []tableShape
	args := []any{schema}
	for _, model := range []proto.Message{
		&databasepb.RouteMeta{}, &databasepb.SqlWriterRegistry{}, &databasepb.SqlWriterSlot{},
		&databasepb.SqlWriterLifecycleReceipt{}, &databasepb.SqlWriterDrainRun{},
		&databasepb.SqlWriterFreezeTicket{}, &databasepb.SqlWriterMaintenanceReceipt{},
	} {
		descriptor := model.ProtoReflect().Descriptor()
		table, ok := proto.GetExtension(descriptor.Options(), dbopts.E_OptionTableName).(string)
		if !ok || !validIdentifier(table) {
			return ErrWriterDenied
		}
		primary, ok := proto.GetExtension(descriptor.Options(), dbopts.E_OptionPrimaryKey).(string)
		if !ok {
			return ErrWriterDenied
		}
		wanted := strings.Split(primary, ",")
		for i := range wanted {
			wanted[i] = strings.TrimSpace(wanted[i])
			if !validIdentifier(wanted[i]) {
				return ErrWriterDenied
			}
		}
		tables = append(tables, tableShape{table, descriptor.Fields(), strings.Join(wanted, ",")})
		args = append(args, table)
	}
	checks := []struct {
		table   string
		columns []string
		unique  bool
	}{
		// 槽位账号的各代共用账号,唯一的是 (账号, 代次)。
		{"writer_registry", []string{"sql_principal", "boot_seq"}, true},
		{"writer_registry", []string{"instance_id"}, true},
		{"sql_writer_freeze_ticket", []string{"operation_id", "attempt_revision"}, true},
		{"sql_writer_freeze_ticket", []string{"freeze_request_id"}, true},
		{"writer_lifecycle_receipt", []string{"kind", "request_digest"}, false},
		{"writer_lifecycle_receipt", []string{"catalog_revision", "request_id"}, false},
	}
	// 写者池会为每条查询过闸门。批读相同的元数据，避免每张表、每个索引重复往返。
	tableFilter := " WHERE table_schema=? AND table_name IN (" + strings.Repeat("?,", len(tables)-1) + "?)"
	columns, err := readCatalogColumns(ctx, conn, tableFilter, args)
	if err != nil {
		return err
	}
	var indexTables []string
	for _, check := range checks {
		if !slices.Contains(indexTables, check.table) {
			indexTables = append(indexTables, check.table)
			args = append(args, check.table)
		}
	}
	indexFilter := tableFilter + " AND (index_name='PRIMARY' OR table_name IN (" + strings.Repeat("?,", len(indexTables)-1) + "?))"
	indexes, err := readCatalogIndexes(ctx, conn, indexFilter, args)
	if err != nil {
		return err
	}
	for _, table := range tables {
		for i := 0; i < table.fields.Len(); i++ {
			if !columns[table.name][string(table.fields.Get(i).Name())] {
				return errors.New("authority table missing canonical proto columns, refusing automatic migration")
			}
		}
		primary := indexes[table.name]["PRIMARY"]
		if primary == nil || strings.Join(primary.columns, ",") != table.primary {
			return errors.New("authority table primary key does not match canonical proto")
		}
	}
	for _, check := range checks {
		found := false
		for _, shape := range indexes[check.table] {
			if shape.full && (!check.unique || shape.unique) && strings.Join(shape.columns, ",") == strings.Join(check.columns, ",") {
				found = true
				break
			}
		}
		if !found {
			return errors.New("authority table missing complete anti-reuse indexes")
		}
	}
	tidb, err := serverIsTiDB(ctx, conn)
	if err != nil {
		return err
	}
	if tidb {
		return verifyWriterSlotPartitions(ctx, conn, schema)
	}
	return nil
}

var errWriterSlotNotPartitioned = fmt.Errorf("writer_slot on TiDB must be hash-partitioned by slot into %d partitions; this table was created by an older DDL and CREATE TABLE IF NOT EXISTS cannot change it: drop and recreate the database (docs/design/db-write-fencing-mysql.md, 2026-12-07)", WriterSlotPartitions)

// verifyWriterSlotPartitions 核 TiDB 上的 writer_slot 按 slot 哈希分成了 WriterSlotPartitions 个分区。
// 不是就拒绝:那是旧 DDL 建的表,全库写事务的锁都落在一个 Region 上。项目没上线,这种库删了重建。
func verifyWriterSlotPartitions(ctx context.Context, conn *sql.Conn, schema string) error {
	rows, err := conn.QueryContext(ctx, "SELECT partition_method,partition_expression FROM information_schema.partitions WHERE table_schema=? AND table_name='writer_slot'", schema)
	if err != nil {
		return err
	}
	defer rows.Close()
	partitions := 0
	for rows.Next() {
		var method, expression sql.NullString
		if err := rows.Scan(&method, &expression); err != nil {
			return err
		}
		// 没分区的表也有一行,方法是 NULL;TiDB 读回的表达式带反引号。
		if !strings.EqualFold(method.String, "HASH") || strings.ReplaceAll(expression.String, "`", "") != "slot" {
			return errWriterSlotNotPartitioned
		}
		partitions++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if partitions != WriterSlotPartitions {
		return errWriterSlotNotPartitioned
	}
	return nil
}

func readCatalogColumns(ctx context.Context, conn *sql.Conn, filter string, args []any) (map[string]map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, "SELECT table_name,column_name FROM information_schema.columns"+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := make(map[string]map[string]bool)
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return nil, err
		}
		if columns[table] == nil {
			columns[table] = make(map[string]bool)
		}
		columns[table][column] = true
	}
	return columns, errors.Join(rows.Err(), rows.Close())
}

type catalogIndexShape struct {
	columns []string
	unique  bool
	full    bool
}

func readCatalogIndexes(ctx context.Context, conn *sql.Conn, filter string, args []any) (map[string]map[string]*catalogIndexShape, error) {
	rows, err := conn.QueryContext(ctx, "SELECT table_name,index_name,column_name,non_unique,sub_part FROM information_schema.statistics"+
		filter+" ORDER BY table_name,index_name,seq_in_index", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	indexes := make(map[string]map[string]*catalogIndexShape)
	for rows.Next() {
		var table, name, column string
		var nonUnique uint64
		var prefix sql.NullInt64
		if err := rows.Scan(&table, &name, &column, &nonUnique, &prefix); err != nil {
			return nil, err
		}
		if indexes[table] == nil {
			indexes[table] = make(map[string]*catalogIndexShape)
		}
		shape := indexes[table][name]
		if shape == nil {
			shape = &catalogIndexShape{unique: nonUnique == 0, full: true}
			indexes[table][name] = shape
		}
		shape.columns = append(shape.columns, column)
		shape.full = shape.full && !prefix.Valid
	}
	return indexes, errors.Join(rows.Err(), rows.Close())
}

// MoveSentinelTable 是搬库的哨兵表:tools/dbmove 冻结源库之后写一行,目标能读到这一行才算复制追上。
// 和闸门表一样每个逻辑库预建一份、随复制过去,切换时不需要 DDL,也不需要新账号。没有写者读写它。
const MoveSentinelTable = "db_move_sentinel"

const catalogMoveSentinelBootstrapDDL = `CREATE TABLE IF NOT EXISTS db_move_sentinel (
 nonce BINARY(16) NOT NULL,
 run_id BINARY(16) NOT NULL,
 writer_epoch BIGINT UNSIGNED NOT NULL,
 written_ms BIGINT UNSIGNED NOT NULL,
 PRIMARY KEY(nonce)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='db_move_sentinel';`

const catalogRouteMetaBootstrapDDL = "CREATE TABLE IF NOT EXISTS `route_meta` (\n" +
	"  `id` tinyint unsigned NOT NULL COMMENT 'pb:1',\n" +
	"  `generation` varchar(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:2',\n" +
	"  `writable` tinyint unsigned NOT NULL DEFAULT 1 COMMENT 'pb:3',\n" +
	"  `writer_epoch` bigint unsigned NOT NULL DEFAULT 1 COMMENT 'pb:4',\n" +
	"  `catalog_revision` bigint unsigned NOT NULL DEFAULT 1 COMMENT 'pb:5',\n" +
	"  `freeze_run_id` varbinary(16) NOT NULL DEFAULT '' COMMENT 'pb:6',\n" +
	"  PRIMARY KEY (`id`)\n" +
	") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='route_meta';"

const catalogWriterRegistryBootstrapDDL = `CREATE TABLE IF NOT EXISTS writer_registry (
 writer_key BINARY(16) NOT NULL COMMENT 'pb:1',
 generation VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:2',
 instance_id BINARY(16) NOT NULL COMMENT 'pb:3',
 sql_principal VARBINARY(288) NOT NULL COMMENT 'pb:4',
 registration_digest BINARY(32) NOT NULL COMMENT 'pb:5',
 state TINYINT UNSIGNED NOT NULL COMMENT 'pb:6',
 registered_ms BIGINT UNSIGNED NOT NULL COMMENT 'pb:7',
 retirement_request_id VARBINARY(16) NOT NULL DEFAULT '' COMMENT 'pb:8',
 retirement_digest VARBINARY(32) NOT NULL DEFAULT '' COMMENT 'pb:9',
 retired_ms BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'pb:10',
 boot_seq BIGINT UNSIGNED NOT NULL COMMENT 'pb:11',
 PRIMARY KEY(writer_key), UNIQUE KEY uk_writer_principal_boot(sql_principal,boot_seq), UNIQUE KEY uk_writer_instance(instance_id),
 KEY idx_writer_state(state,writer_key),
 CONSTRAINT chk_writer_state CHECK(state IN (1,2)),
 CONSTRAINT chk_writer_boot_seq CHECK(boot_seq>0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='writer_registry';`

// catalogWriterSlotBootstrapDDL:每个写者 WriterSlotCount 行,每笔写事务锁其中一行(writer.go 的 lockSlot)。
// 末尾的 /*T! */ 子句只在 TiDB 上执行:按 slot 哈希分 WriterSlotPartitions 个分区,一个写者的 64 行散在全部分区里,
// 全库写事务的锁与提交分摊到这么多个 Region;防合并由 DenyWriterSlotRegionMerge 设。MySQL 把它当注释。
// 主键与全部查询不变:按 (writer_key, slot) 的点查只落一个分区,按 writer_key 的查询扫全部分区。
// 迁移池只放行审过的可执行注释,改这个子句要同步改 statement.go 的 schemaTiDBAnnotation。
const catalogWriterSlotBootstrapDDL = `CREATE TABLE IF NOT EXISTS writer_slot (
 writer_key BINARY(16) NOT NULL COMMENT 'pb:1',
 slot TINYINT UNSIGNED NOT NULL COMMENT 'pb:2',
 generation VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:3',
 writer_epoch BIGINT UNSIGNED NOT NULL COMMENT 'pb:4',
 state TINYINT UNSIGNED NOT NULL COMMENT 'pb:5',
 lock_touch TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'pb:6',
 PRIMARY KEY(writer_key,slot),
 CONSTRAINT chk_writer_slot_number CHECK(slot<64),
 CONSTRAINT chk_writer_slot_state CHECK(state IN (1,2)),
 CONSTRAINT chk_writer_slot_epoch CHECK(writer_epoch>0),
 CONSTRAINT chk_writer_slot_touch CHECK(lock_touch IN (0,1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='writer_slot' /*T! PARTITION BY HASH(slot) PARTITIONS 64 */;`

const catalogWriterLifecycleReceiptBootstrapDDL = `CREATE TABLE IF NOT EXISTS writer_lifecycle_receipt (
 request_id BINARY(16) NOT NULL COMMENT 'pb:1',
 kind TINYINT UNSIGNED NOT NULL COMMENT 'pb:2',
 generation VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:3',
 request_digest BINARY(32) NOT NULL COMMENT 'pb:4',
 request_proto MEDIUMBLOB NOT NULL COMMENT 'pb:5',
 previous_epoch BIGINT UNSIGNED NOT NULL COMMENT 'pb:6',
 resulting_epoch BIGINT UNSIGNED NOT NULL COMMENT 'pb:7',
 catalog_revision BIGINT UNSIGNED NOT NULL COMMENT 'pb:8',
 PRIMARY KEY(request_id), KEY idx_writer_lifecycle_request(kind,request_digest),
 KEY idx_writer_lifecycle_revision(catalog_revision,request_id),
 CONSTRAINT chk_writer_lifecycle_kind CHECK(kind IN (1,2)),
 CONSTRAINT chk_writer_lifecycle_epoch CHECK(previous_epoch>0 AND resulting_epoch>0),
 CONSTRAINT chk_writer_lifecycle_revision CHECK(catalog_revision>0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='writer_lifecycle_receipt';`

const catalogWriterDrainRunBootstrapDDL = `CREATE TABLE IF NOT EXISTS sql_writer_drain_run (
 operation_id BINARY(16) NOT NULL COMMENT 'pb:1',
 request_digest BINARY(32) NOT NULL COMMENT 'pb:2',
 generation VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:3',
 attempt_revision BIGINT UNSIGNED NOT NULL COMMENT 'pb:4',
 manifest_proto MEDIUMBLOB NOT NULL COMMENT 'pb:5',
 manifest_digest BINARY(32) NOT NULL COMMENT 'pb:6',
 phase TINYINT UNSIGNED NOT NULL COMMENT 'pb:7',
 latest_receipt_digest VARBINARY(32) NOT NULL DEFAULT '' COMMENT 'pb:8',
 frozen_request_id VARBINARY(16) NOT NULL DEFAULT '' COMMENT 'pb:9',
 updated_ms BIGINT UNSIGNED NOT NULL COMMENT 'pb:10',
 latest_receipt_id VARBINARY(16) NOT NULL DEFAULT '' COMMENT 'pb:11',
 PRIMARY KEY(operation_id),
 CONSTRAINT chk_writer_drain_attempt CHECK(attempt_revision>0),
 CONSTRAINT chk_writer_drain_phase CHECK(phase IN (1,3,4,5,6,7,8,9,10,11,12))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='sql_writer_drain_run';`

const catalogWriterFreezeTicketBootstrapDDL = `CREATE TABLE IF NOT EXISTS sql_writer_freeze_ticket (
 ticket_id BINARY(16) NOT NULL COMMENT 'pb:1',
 operation_id BINARY(16) NOT NULL COMMENT 'pb:2',
 attempt_revision BIGINT UNSIGNED NOT NULL COMMENT 'pb:3',
 generation VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:4',
 manifest_digest BINARY(32) NOT NULL COMMENT 'pb:5',
 non_sql_receipt_digest VARBINARY(32) NOT NULL DEFAULT '' COMMENT 'pb:6',
 freeze_request_id BINARY(16) NOT NULL COMMENT 'pb:7',
 freeze_request_digest BINARY(32) NOT NULL COMMENT 'pb:8',
 not_before_ms BIGINT UNSIGNED NOT NULL COMMENT 'pb:9',
 expires_ms BIGINT UNSIGNED NOT NULL COMMENT 'pb:10',
 state TINYINT UNSIGNED NOT NULL COMMENT 'pb:11',
 consumed_receipt_digest VARBINARY(32) NOT NULL DEFAULT '' COMMENT 'pb:12',
 revocation_digest VARBINARY(32) NOT NULL DEFAULT '' COMMENT 'pb:13',
 updated_ms BIGINT UNSIGNED NOT NULL COMMENT 'pb:14',
 authorization_kind TINYINT UNSIGNED NOT NULL COMMENT 'pb:15',
 grant_receipt_id BINARY(16) NOT NULL COMMENT 'pb:16',
 grant_receipt_digest BINARY(32) NOT NULL COMMENT 'pb:17',
 PRIMARY KEY(ticket_id),
 UNIQUE KEY uk_writer_ticket_attempt(operation_id,attempt_revision),
 UNIQUE KEY uk_writer_ticket_freeze(freeze_request_id),
 CONSTRAINT chk_writer_ticket_state CHECK(state IN (1,2,3)),
 CONSTRAINT chk_writer_ticket_kind CHECK(authorization_kind IN (1,2)),
 CONSTRAINT chk_writer_ticket_window CHECK(not_before_ms>0 AND expires_ms>not_before_ms AND expires_ms-not_before_ms<=60000)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='sql_writer_freeze_ticket';`

const catalogWriterMaintenanceReceiptBootstrapDDL = `CREATE TABLE IF NOT EXISTS sql_writer_maintenance_receipt (
 request_id BINARY(16) NOT NULL COMMENT 'pb:1',
 request_digest BINARY(32) NOT NULL COMMENT 'pb:2',
 run_id BINARY(16) NOT NULL COMMENT 'pb:3',
 generation VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:4',
 before_epoch BIGINT UNSIGNED NOT NULL COMMENT 'pb:5',
 after_epoch BIGINT UNSIGNED NOT NULL COMMENT 'pb:6',
 catalog_revision BIGINT UNSIGNED NOT NULL COMMENT 'pb:7',
 phase TINYINT UNSIGNED NOT NULL COMMENT 'pb:8',
 plan_proto MEDIUMBLOB NOT NULL COMMENT 'pb:9',
 committed_ms BIGINT UNSIGNED NOT NULL COMMENT 'pb:10',
 kind TINYINT UNSIGNED NOT NULL COMMENT 'pb:11',
 run_phase TINYINT UNSIGNED NOT NULL COMMENT 'pb:12',
 attempt_revision BIGINT UNSIGNED NOT NULL COMMENT 'pb:13',
 prior_receipt_id VARBINARY(16) NOT NULL DEFAULT '' COMMENT 'pb:14',
 prior_receipt_digest VARBINARY(32) NOT NULL DEFAULT '' COMMENT 'pb:15',
 evidence MEDIUMBLOB NOT NULL COMMENT 'pb:16',
 receipt_digest BINARY(32) NOT NULL COMMENT 'pb:17',
 PRIMARY KEY(request_id), KEY idx_writer_receipt_run(run_id,attempt_revision),
 CONSTRAINT chk_writer_receipt_kind CHECK(kind BETWEEN 1 AND 8),
 CONSTRAINT chk_writer_receipt_phase CHECK(phase IN (0,1,2))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='sql_writer_maintenance_receipt';`
