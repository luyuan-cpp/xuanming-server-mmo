package playerstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeromicro/go-zero/core/logx"

	storepb "proto/player_store"
)

const (
	ownerKind = int32(storepb.PlayerStoreKind_PLAYER_STORE_KIND_OWNER)

	// maxInstanceBytes 是实例标识的上限。scene_instance_id 是 36 字节的 uuid,这里只防传错。
	maxInstanceBytes = 64

	sqlSelectOwner = "SELECT owner_epoch,save_seq,schema_gen,holder_instance FROM player_store WHERE player_id=? AND kind=0 FOR UPDATE"
	sqlClaimOwner  = "UPDATE player_store SET owner_epoch=?,holder_instance=?,released=0,claim_seq=claim_seq+1,save_seq=GREATEST(save_seq,?) WHERE player_id=? AND kind=0"
	sqlSelectRows  = "SELECT kind,payload FROM player_store WHERE player_id=? AND kind>0"
	sqlSaveHead    = "INSERT INTO player_store (player_id,kind,owner_epoch,save_seq,schema_gen,holder_instance,released,payload) VALUES "
	sqlSaveRow     = "(?,?,?,?,?,?,?,?)"
	// schema_gen 取 GREATEST:写权行记的是这份存档写过的最高世代,只升不降。带数据行的存盘世代不会低于它(decideSave 判倒退),
	// 取不取大都一样;不带行的空行释放可能带着更低的世代(decide.go),不能让它把写权行的世代拉低。
	sqlSaveTail = " ON DUPLICATE KEY UPDATE owner_epoch=VALUES(owner_epoch),save_seq=VALUES(save_seq),schema_gen=GREATEST(schema_gen,VALUES(schema_gen))," +
		"holder_instance=VALUES(holder_instance),released=VALUES(released),payload=VALUES(payload)"
	// sqlFenceDetachedRelease 是实体已经没了的空行释放的「围住并释放」(fenceDetachedRelease):代次抬到请求的、持有者清空、released=1、
	// 序号取大。世代和数据行不动。
	sqlFenceDetachedRelease = "UPDATE player_store SET owner_epoch=?,holder_instance=?,released=1,save_seq=GREATEST(save_seq,?) WHERE player_id=? AND kind=0"
	sqlSelectColumns        = "SELECT COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='player_store'"
)

// requiredColumns 是 player_store 的全部列,要与 proto 的 message player_store 一致。
var requiredColumns = []string{"player_id", "kind", "owner_epoch", "save_seq", "schema_gen", "holder_instance", "released", "payload", "claim_seq"}

const (
	// MaxClaimResponseBytes 是认领响应的上限,与 C++ 的 player_store_path::kMaxClaimResponseBytes 相同。
	// 响应是一个玩家的全部行。存盘只限单笔,行是多笔累计起来的,所以总量要靠「每行都到上限也装得下」来保证:
	// scene 收不下就按结果未知重试,这个角色再也进不来。
	MaxClaimResponseBytes = 8 << 20
	// claimResponseOverheadBytes 给响应里 payload 之外的内容留的余量。
	claimResponseOverheadBytes = 64 << 10
	// MaxSaveRequestBytes 是存盘请求的传输上限(gRPC 接收上限),与 C++ 的 player_store_path::kMaxSaveRequestBytes 相同。
	// 一笔存盘带着这名玩家排着的全部审计记录(MaxAuditBytesPerSave)和脏行,和存档同一个事务提交,所以要超过缺省的 4 MiB。
	MaxSaveRequestBytes = 16 << 20
)

// Limits 是存盘的大小预算。
type Limits struct {
	// MaxRowBytes 是单行 payload 的上限。
	MaxRowBytes int
	// MaxRequestBytes 是一次存盘所有 payload 之和的上限;加上审计记录要装得进一笔存盘请求(checkAuditBudget)。
	MaxRequestBytes int
}

// DefaultLimits 与今天的 BlobGuard 同一量级:整个玩家行 1 MiB。
func DefaultLimits() Limits {
	return Limits{MaxRowBytes: 1 << 20, MaxRequestBytes: 3 << 20}
}

// Store 是一个落点库上的玩家存档。并发安全;并发的同玩家请求靠写权行的行锁串行。
type Store struct {
	db       *sql.DB
	knownGen uint32
	limits   Limits
	// now 给审计发件箱取写入时刻与快照时间(audit_outbox.go);单测可替换。
	now func() time.Time
}

// New 构造 Store。knownGen 是本进程认识的最高世代(persistschema.Gen)。
func New(db *sql.DB, knownGen uint32, limits Limits) (*Store, error) {
	if db == nil {
		return nil, errors.New("playerstore: nil db")
	}
	if err := limits.validate(); err != nil {
		return nil, err
	}
	return &Store{db: db, knownGen: knownGen, limits: limits, now: time.Now}, nil
}

func (limits Limits) validate() error {
	if limits.MaxRowBytes <= 0 || limits.MaxRequestBytes < limits.MaxRowBytes {
		return fmt.Errorf("playerstore: invalid limits %+v", limits)
	}
	// 写权行的 payload 恒空,不算。
	dataKinds := len(storepb.PlayerStoreKind_name) - 1
	if limits.MaxRowBytes*dataKinds+claimResponseOverheadBytes > MaxClaimResponseBytes {
		return fmt.Errorf("playerstore: MaxRowBytes %d cannot fit %d rows into a claim response of %d bytes",
			limits.MaxRowBytes, dataKinds, MaxClaimResponseBytes)
	}
	return checkAuditBudget(limits)
}

// VerifySchema 在首次打开地域存档库时核对玩家存档和审计发件箱的列。
func VerifySchema(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, sqlSelectColumns)
	if err != nil {
		return fmt.Errorf("playerstore: read player_store columns: %w", err)
	}
	defer rows.Close()
	have := make(map[string]struct{}, len(requiredColumns))
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return fmt.Errorf("playerstore: scan player_store columns: %w", err)
		}
		have[strings.ToLower(column)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("playerstore: read player_store columns: %w", err)
	}
	var missing []string
	for _, column := range requiredColumns {
		if _, ok := have[column]; !ok {
			missing = append(missing, column)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("playerstore: player_store is missing columns %v; on a database whose baseline already ran, "+
			"cmd/migrate cannot create the table, rebuild the database (the project has not launched)", missing)
	}
	// 发件箱和存档同一个事务写(audit_outbox.go),缺表同样让存盘一直结果未知。
	return verifyAuditOutboxSchema(ctx, db)
}

// newestKnownKind 是本二进制认识的最大行种号。行种号只增不复用:比它大的只会来自更新版本的 scene;
// 不比它大却不认识的是退役号(旧布局的 1、2、5,proto 里 reserved),哪个版本的 scene 都不会再发。与 C++ IsNewerKind
// (kind >= kKindCount)同一口径。
var newestKnownKind = func() int32 {
	newest := int32(0)
	for kind := range storepb.PlayerStoreKind_name {
		newest = max(newest, kind)
	}
	return newest
}()

// validateSave 是进事务前的拒绝,不碰库。返回 UNSPECIFIED 表示通过。
//
// INVALID 只给请求本身坏了的情形(身份为空、行种为 0 或负数、退役号、重复),scene 收到后按确定性拒绝处置,退出时不再等这一笔。
// 比本二进制认识的最大号还大的行种不是请求坏了:scene 也发不出它自己不认识的号,所以它只会来自
// 和本 go/db 版本不一致的 scene(发布顺序不对,或回退了 go/db)。这时回可重试的 SCHEMA_TOO_NEW,scene 保留实体、
// 等版本对齐后照常提交。回 INVALID 的话,scene 下线时不存盘就销毁,认领以来的进度全丢(数据覆写审计 r2-ps#11)。
// 这一条不能只靠认领时的世代判定兜住:go/db 新旧副本混跑时,在新副本上认领的玩家,下一笔存盘可能落到旧副本。
// 退役号不按这条走:回 TOO_NEW 会让告警去提示升 go/db,而升哪个版本都认不出它(2026-11-20 独立评审)。
func (s *Store) validateSave(req *storepb.SavePlayerRequest) storepb.SavePlayerResult {
	if req.GetPlayerId() == 0 || req.GetOwnerEpoch() == 0 || req.GetSaveSeq() == 0 ||
		len(req.GetInstanceId()) == 0 || len(req.GetInstanceId()) > maxInstanceBytes {
		return storepb.SavePlayerResult_SAVE_PLAYER_INVALID
	}
	seen := make(map[int32]struct{}, len(req.GetRows()))
	total := 0
	for _, row := range req.GetRows() {
		kind := int32(row.GetKind())
		if kind <= ownerKind { // 0 是写权行,负数不是任何版本会发的号
			return storepb.SavePlayerResult_SAVE_PLAYER_INVALID
		}
		if _, known := storepb.PlayerStoreKind_name[kind]; !known {
			if kind > newestKnownKind {
				return storepb.SavePlayerResult_SAVE_PLAYER_SCHEMA_TOO_NEW
			}
			return storepb.SavePlayerResult_SAVE_PLAYER_INVALID // 退役号
		}
		if _, duplicate := seen[kind]; duplicate {
			return storepb.SavePlayerResult_SAVE_PLAYER_INVALID
		}
		seen[kind] = struct{}{}
		if len(row.GetPayload()) > s.limits.MaxRowBytes {
			return storepb.SavePlayerResult_SAVE_PLAYER_TOO_LARGE
		}
		total += len(row.GetPayload())
	}
	if total > s.limits.MaxRequestBytes {
		return storepb.SavePlayerResult_SAVE_PLAYER_TOO_LARGE
	}
	return storepb.SavePlayerResult_SAVE_PLAYER_RESULT_UNSPECIFIED
}

// Save 是一次存盘:写权判定和所有脏行在同一个事务里提交。
//
// 返回错误表示结果未知(authoritysql 对写路径上的错误一律不下结论),调用方用同样的内容、
// 同一个序号重试,已提交过的话会拿到 EQUAL。其余结局都在响应的 Result 里。
func (s *Store) Save(ctx context.Context, req *storepb.SavePlayerRequest) (*storepb.SavePlayerResponse, error) {
	if result := s.validateSave(req); result != storepb.SavePlayerResult_SAVE_PLAYER_RESULT_UNSPECIFIED {
		return &storepb.SavePlayerResponse{Result: result}, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("playerstore: begin save: %w", err)
	}
	defer tx.Rollback() // 提交之后是空操作
	row, err := readOwner(ctx, tx, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	result := decideSave(row, req.GetOwnerEpoch(), req.GetSaveSeq(), req.GetSchemaGen(), len(req.GetRows()) > 0, req.GetInstanceId(), s.knownGen)
	if result == storepb.SavePlayerResult_SAVE_PLAYER_UNCLAIMED && isDetachedRelease(req) {
		return fenceDetachedRelease(ctx, tx, req, row)
	}
	resp := &storepb.SavePlayerResponse{Result: result}
	if row != nil {
		resp.RowOwnerEpoch, resp.RowSaveSeq = row.ownerEpoch, row.saveSeq
	}
	if result == storepb.SavePlayerResult_SAVE_PLAYER_EQUAL {
		// 同序号意味着同一份请求之前已经提交过,那次提交在同一个事务里写过发件箱(审计发件箱设计 §6.1)。
		resp.AuditOutboxWritten = true
	}
	if result != storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED {
		return resp, nil
	}
	query, args := buildSave(req)
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return nil, fmt.Errorf("playerstore: write player %d: %w", req.GetPlayerId(), err)
	}
	// 随这一笔交来的审计记录与脏行同一个事务写进发件箱:要么一起提交,要么一起没有(audit_outbox.go)。
	audit, err := writeAuditOutbox(ctx, tx, req, s.now())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("playerstore: commit player %d: %w", req.GetPlayerId(), err)
	}
	audit.observe()
	resp.RowOwnerEpoch, resp.RowSaveSeq = req.GetOwnerEpoch(), req.GetSaveSeq()
	resp.AuditOutboxWritten = true
	return resp, nil
}

// isDetachedRelease:实体已经没了的空行释放(scene 的 ReleaseDetached,会话结束凭证发):不带落点、数据行和审计记录,只带 release。
func isDetachedRelease(req *storepb.SavePlayerRequest) bool {
	return req.GetStorageId() == 0 && req.GetRelease() && len(req.GetRows()) == 0 &&
		len(req.GetTransactionLogs()) == 0 && len(req.GetAuditSnapshots()) == 0
}

// fenceDetachedRelease 处理判成 UNCLAIMED 的、实体已经没了的空行释放(isDetachedRelease;规格 §4、§9 第 8 条第二款):代次 E 比写权行新,持有者不是请求方。
// 请求方是路由给 E 这一代的持有者(scene 发会话结束凭证之前核过交接栅栏是本实例@E),只是没认领过;它以 E 认领本来就会
// 把旧持有者挤掉,这里做同样的事并释放:代次抬到 E、持有者清空、released=1,回 COMMITTED。不这么做的话,凭证写成之后
// location 删掉,判死释放够不着,写权行停在旧持有者、released=0,自动放弃要等这名玩家下次登录。
//   - 持有者写空、不写请求方:与判死释放、无资格撤销两条代为释放同一个形状,不凭空造出一个「现任」(交易判死把 released=1
//     的现任也当现任,会等它)。
//   - 序号取大:scene 收到 COMMITTED 会清掉不大于 q 的未确认记录(§3.1)。不抬的话,这笔释放更早的一次发送晚于同实例以 E
//     重新认领才到,会判 COMMITTED,把 released 置 1。
//   - 只给这种释放:有状态的释放(带落点,包括不带数据行的,如快路径下线、载入放弃发的那一笔)、带数据行的存盘照旧回 UNCLAIMED。发它们的实体没认领过这一代,库里另有持有者,
//     围住可能挤掉正在用写权行的合法持有者、丢掉它的进度。
func fenceDetachedRelease(ctx context.Context, tx *sql.Tx, req *storepb.SavePlayerRequest, row *ownerRow) (*storepb.SavePlayerResponse, error) {
	if _, err := tx.ExecContext(ctx, sqlFenceDetachedRelease, req.GetOwnerEpoch(), []byte{}, req.GetSaveSeq(), req.GetPlayerId()); err != nil {
		return nil, fmt.Errorf("playerstore: fence player %d for a detached release: %w", req.GetPlayerId(), err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("playerstore: commit fence of player %d: %w", req.GetPlayerId(), err)
	}
	logx.Infof("[player_store] detached release of player %d at owner_epoch %d fenced holder %q at owner_epoch %d: holder cleared, released",
		req.GetPlayerId(), req.GetOwnerEpoch(), row.holder, row.ownerEpoch)
	// 应答带围住之后的值,和语句里的 GREATEST 是同一个算式:row 是锁着写权行读到的。
	return &storepb.SavePlayerResponse{Result: storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED,
		RowOwnerEpoch: req.GetOwnerEpoch(), RowSaveSeq: max(row.saveSeq, req.GetSaveSeq())}, nil
}

// LoadAndClaim 认领写权并读出完整存档,在同一个事务里。认领之后旧持有者的下一笔存盘立刻被拒,
// 所以新持有者读到的就是最后提交的状态。
//
// 每次认领 claim_seq 加 1,同实例同代次也加。data_service 判死时比较并写的是 (owner_epoch, holder_instance, claim_seq):
// 玩家同节点重登把前两列写回同样的值时,挂住的判死靠第三列知道写权行已经变过,不会踢掉在线玩家。这一列不进 scene 协议。
//
// 认领同时把 save_seq 抬到不低于请求的 save_seq_floor(规格 §3.1、§9 第 12 条)。存盘判定只看代次、持有者、序号,
// 同实例同代次重新认领前两项不变:这个实例在认领之前发出、当时没提交的请求(结果未知后被拒的存盘、没有回音的空行释放)
// 晚到时,序号比库里大就会被判提交,和新实体的行拼在一起。下限是 scene 记下的那些请求里最大的序号,抬过之后它们只会是
// EQUAL 或 OLDER_SEQ,都不写。三点不能改:
//   - 取大、不赋值:重复的或晚到的认领带着旧下限,不能把后来提交的序号拉回去;
//   - 不加 1:新实体的序号只保证大于这个实例发过的号,抬到「下限 + 1」时它的第一笔可能恰好相等,被判 EQUAL、当成提交了却没写;
//   - 响应带抬过之后的值:scene 拿它给发号器播种(之后的序号必须更大),交易排空也拿它当「写权行已经到了的版本」。
//
// 下限为 0(旧 scene 不带这个字段,或者没有未确认的存盘)时序号不变。
func (s *Store) LoadAndClaim(ctx context.Context, req *storepb.LoadAndClaimRequest) (*storepb.LoadAndClaimResponse, error) {
	if req.GetPlayerId() == 0 || req.GetOwnerEpoch() == 0 ||
		len(req.GetInstanceId()) == 0 || len(req.GetInstanceId()) > maxInstanceBytes {
		return &storepb.LoadAndClaimResponse{Result: storepb.LoadAndClaimResult_LOAD_AND_CLAIM_INVALID}, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("playerstore: begin claim: %w", err)
	}
	defer tx.Rollback() // 提交之后是空操作
	row, err := readOwner(ctx, tx, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	result := decideClaim(row, req.GetOwnerEpoch(), req.GetInstanceId(), req.GetBinarySchemaGen(), s.knownGen)
	resp := &storepb.LoadAndClaimResponse{Result: result}
	if row != nil {
		resp.OwnerEpoch, resp.SaveSeq, resp.SchemaGen = row.ownerEpoch, row.saveSeq, row.schemaGen
	}
	if result != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED {
		return resp, nil
	}
	if _, err := tx.ExecContext(ctx, sqlClaimOwner, req.GetOwnerEpoch(), req.GetInstanceId(), req.GetSaveSeqFloor(), req.GetPlayerId()); err != nil {
		return nil, fmt.Errorf("playerstore: claim player %d: %w", req.GetPlayerId(), err)
	}
	if resp.Rows, err = readRows(ctx, tx, req.GetPlayerId()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("playerstore: commit claim of player %d: %w", req.GetPlayerId(), err)
	}
	// 响应带写权行提交之后的值。序号和语句里的 GREATEST 是同一个算式:row 是锁着写权行读到的,这个事务里没有别的写者。
	resp.OwnerEpoch = req.GetOwnerEpoch()
	resp.SaveSeq = max(row.saveSeq, req.GetSaveSeqFloor())
	return resp, nil
}

// readOwner 锁住写权行并读出来。读已提交下,拿到锁之后读到的是最新提交的值。
func readOwner(ctx context.Context, tx *sql.Tx, playerID uint64) (*ownerRow, error) {
	row := &ownerRow{}
	err := tx.QueryRowContext(ctx, sqlSelectOwner, playerID).Scan(&row.ownerEpoch, &row.saveSeq, &row.schemaGen, &row.holder)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("playerstore: read owner of player %d: %w", playerID, err)
	}
	return row, nil
}

func readRows(ctx context.Context, tx *sql.Tx, playerID uint64) ([]*storepb.PlayerStoreRow, error) {
	rows, err := tx.QueryContext(ctx, sqlSelectRows, playerID)
	if err != nil {
		return nil, fmt.Errorf("playerstore: read rows of player %d: %w", playerID, err)
	}
	defer rows.Close()
	var out []*storepb.PlayerStoreRow
	for rows.Next() {
		var kind int32
		var payload []byte
		if err := rows.Scan(&kind, &payload); err != nil {
			return nil, fmt.Errorf("playerstore: scan rows of player %d: %w", playerID, err)
		}
		out = append(out, &storepb.PlayerStoreRow{Kind: storepb.PlayerStoreKind(kind), Payload: payload})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("playerstore: read rows of player %d: %w", playerID, err)
	}
	slices.SortFunc(out, func(a, b *storepb.PlayerStoreRow) int { return int(a.GetKind()) - int(b.GetKind()) })
	return out, nil
}

// buildSave 拼出写权行加所有脏行的一条语句。写权行的 payload 恒为空,数据行不用 holder_instance 和 released。
// 空字节一律绑定成非 nil 的空切片:nil 会被驱动写成 NULL,撞 NOT NULL。
func buildSave(req *storepb.SavePlayerRequest) (string, []any) {
	released := 0
	if req.GetRelease() {
		released = 1
	}
	empty := []byte{}
	var query strings.Builder
	query.WriteString(sqlSaveHead)
	query.WriteString(sqlSaveRow)
	args := make([]any, 0, 8*(1+len(req.GetRows())))
	args = append(args, req.GetPlayerId(), ownerKind, req.GetOwnerEpoch(), req.GetSaveSeq(), req.GetSchemaGen(),
		req.GetInstanceId(), released, empty)
	for _, row := range req.GetRows() {
		payload := row.GetPayload()
		if payload == nil {
			payload = empty
		}
		query.WriteByte(',')
		query.WriteString(sqlSaveRow)
		args = append(args, req.GetPlayerId(), int32(row.GetKind()), req.GetOwnerEpoch(), req.GetSaveSeq(), req.GetSchemaGen(),
			empty, 0, payload)
	}
	query.WriteString(sqlSaveTail)
	return query.String(), args
}
