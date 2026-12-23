package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
	paymentpb "proto/payment"
	"shared/workshard"
)

// ErrNotFound:要找的行不存在。
var ErrNotFound = errors.New("payment: record not found")

// 状态取值,与 proto 枚举同值;SQL 里写数字列,这里给出同名常量,免得业务代码拿枚举反复转型。
const (
	IntentCreated = uint32(paymentpb.PayIntentState_PAY_INTENT_STATE_CREATED)
	IntentPaid    = uint32(paymentpb.PayIntentState_PAY_INTENT_STATE_PAID)
	IntentClosed  = uint32(paymentpb.PayIntentState_PAY_INTENT_STATE_CLOSED)

	MallPending      = uint32(paymentpb.PayMallState_PAY_MALL_STATE_PENDING)
	MallBound        = uint32(paymentpb.PayMallState_PAY_MALL_STATE_BOUND)
	MallRefundQueued = uint32(paymentpb.PayMallState_PAY_MALL_STATE_REFUND_QUEUED)
	MallRejected     = uint32(paymentpb.PayMallState_PAY_MALL_STATE_REJECTED)
	MallOrphan       = uint32(paymentpb.PayMallState_PAY_MALL_STATE_ORPHAN)

	RefundNone      = uint32(paymentpb.PayRefundState_PAY_REFUND_STATE_NONE)
	RefundRequested = uint32(paymentpb.PayRefundState_PAY_REFUND_STATE_REQUESTED)
	RefundSucceeded = uint32(paymentpb.PayRefundState_PAY_REFUND_STATE_SUCCEEDED)
	RefundReported  = uint32(paymentpb.PayRefundState_PAY_REFUND_STATE_REPORTED)
	RefundFailed    = uint32(paymentpb.PayRefundState_PAY_REFUND_STATE_FAILED)

	FinalizeNone    = uint32(paymentpb.PayFinalizeState_PAY_FINALIZE_STATE_NONE)
	FinalizePending = uint32(paymentpb.PayFinalizeState_PAY_FINALIZE_STATE_PENDING)
	FinalizeDone    = uint32(paymentpb.PayFinalizeState_PAY_FINALIZE_STATE_DONE)
	FinalizeFailed  = uint32(paymentpb.PayFinalizeState_PAY_FINALIZE_STATE_FAILED)
)

// Revoked 报告修订号表示的事实:奇数 = 已被渠道撤销。
func Revoked(revision uint32) bool { return revision%2 == 1 }

// Repo 只用单条自动提交语句,不开显式事务:每一步都按自然键幂等,中途崩溃由下一次查单、回调或扫描补齐
// (先写付款事实、再改意图状态,见 core.Service.record)。唯一的例外是未成年人额度(spend.go):
// 「核对额度 + 建意图 / 转已付」必须在同一个人的额度行锁下一次提交,否则两笔并发的预占会各自看不见对方而一起超限。
// 「领取」一律是带旧值比对的 UPDATE:多副本同时扫到同一行时只有一个改成功,其余放手。
// 同一条 UPDATE 里依赖本行旧值的表达式写在被赋值的列之前(MySQL 按从左到右求值,TiDB 与之兼容)。
type Repo struct{ db *sql.DB }

func New(db *sql.DB) *Repo { return &Repo{db: db} }

type scanner interface{ Scan(...any) error }

// workShardColumn 是两张表上存后台扫描片号的列:片号 = 主键低位那一列 % 64(workshard.ShardOf),建行时写,之后不变,只写不读
// (所以不在 intentColumns / txnColumns 里)。三条扫描索引都以它打头((work_shard, 状态, 时间)):原来的 (状态, 时间)
// 每个状态只有一个写入末尾,全服同时付款的时刻,下单、领取、结案都挤在同一个末尾上
// (docs/design/horizontal-scale-logical-db.md §8.7「片号列打头的索引」)。
const workShardColumn = "work_shard"

// everyWorkShard 是按片号列读全部片的条件;少了它,索引首列没有等值,整条索引用不上。
var everyWorkShard = workshard.AllShardsColumnFilter(workShardColumn)

const intentColumns = "order_hi,order_lo,order_id,player_id,channel,amount_minor,currency,state,expire_ms,next_check_ms,check_count,checked_ms," +
	"created_ms,updated_ms,channel_ref,channel_ref_ms,sku_id,payer_id,spender_hi,spender_lo,paid_ms,minor_age"

const insertIntentSQL = "INSERT INTO payment_intent (" + intentColumns + "," + workShardColumn + ") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)"

func intentArgs(rec *paymentpb.PaymentIntentRecord) []any {
	return []any{rec.OrderHi, rec.OrderLo, rec.OrderId, rec.PlayerId, rec.Channel, rec.AmountMinor, rec.Currency, rec.State,
		rec.ExpireMs, rec.NextCheckMs, rec.CheckCount, rec.CheckedMs, rec.CreatedMs, rec.UpdatedMs, rec.ChannelRef, rec.ChannelRefMs, rec.SkuId, rec.PayerId,
		rec.SpenderHi, rec.SpenderLo, rec.PaidMs, rec.MinorAge, workshard.ShardOf(rec.OrderLo)}
}

func scanIntent(row scanner) (*paymentpb.PaymentIntentRecord, error) {
	r := &paymentpb.PaymentIntentRecord{}
	err := row.Scan(&r.OrderHi, &r.OrderLo, &r.OrderId, &r.PlayerId, &r.Channel, &r.AmountMinor, &r.Currency, &r.State,
		&r.ExpireMs, &r.NextCheckMs, &r.CheckCount, &r.CheckedMs, &r.CreatedMs, &r.UpdatedMs, &r.ChannelRef, &r.ChannelRefMs, &r.SkuId, &r.PayerId,
		&r.SpenderHi, &r.SpenderLo, &r.PaidMs, &r.MinorAge)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

const txnColumns = "channel,txn_hi,txn_lo,transaction_id,order_hi,order_lo,out_trade_no,player_id,paid_amount_minor,paid_currency,paid_ms," +
	"mall_state,mall_refund_reason,mall_attempts,next_attempt_ms,mall_last_error," +
	"refund_state,out_refund_no,refund_id,refund_ms,refund_attempts,refund_next_ms,refund_last_error,created_ms,updated_ms," +
	"fact_revision,fact_observed_ms,mall_revision,mall_due,channel_token,channel_order_id,store_amount_minor,store_currency," +
	"finalize_state,finalize_next_ms,product_id"

const insertTxnSQL = "INSERT INTO payment_txn (" + txnColumns + "," + workShardColumn + ") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)"

func txnArgs(rec *paymentpb.PaymentTxnRecord) []any {
	return []any{rec.Channel, rec.TxnHi, rec.TxnLo, rec.TransactionId, rec.OrderHi, rec.OrderLo, rec.OutTradeNo, rec.PlayerId,
		rec.PaidAmountMinor, rec.PaidCurrency, rec.PaidMs,
		rec.MallState, rec.MallRefundReason, rec.MallAttempts, rec.NextAttemptMs, rec.MallLastError,
		rec.RefundState, rec.OutRefundNo, rec.RefundId, rec.RefundMs, rec.RefundAttempts, rec.RefundNextMs, rec.RefundLastError, rec.CreatedMs, rec.UpdatedMs,
		rec.FactRevision, rec.FactObservedMs, rec.MallRevision, rec.MallDue, rec.ChannelToken, rec.ChannelOrderId, rec.StoreAmountMinor, rec.StoreCurrency,
		rec.FinalizeState, rec.FinalizeNextMs, rec.ProductId, workshard.ShardOf(rec.TxnLo)}
}

// 到点扫描的语句,各走一条片号打头的索引,由 dueRows 执行(%s 处填片号的占位符)。排序逐列就是索引的列序,读够 limit 行就停。
const (
	dueIntentsSQL  = "SELECT " + intentColumns + " FROM payment_intent WHERE work_shard IN (%s) AND state=? AND next_check_ms<=? ORDER BY work_shard,state,next_check_ms LIMIT ?"
	dueMallTxnsSQL = "SELECT " + txnColumns + " FROM payment_txn WHERE work_shard IN (%s) AND mall_due=1 AND next_attempt_ms<=? ORDER BY work_shard,mall_due,next_attempt_ms LIMIT ?"
	dueFinalizeSQL = "SELECT " + txnColumns + " FROM payment_txn WHERE work_shard IN (%s) AND finalize_state=? AND finalize_next_ms<=? ORDER BY work_shard,finalize_state,finalize_next_ms LIMIT ?"
)

// oldestPendingSample 是「最老未完成」指标至多读的行数。未完成的行超过它时,看的是片号靠前的这么多行:那时积压已经一万笔以上,
// 告警要的是「等了多久」的量级,不值得为精确值把整个积压读一遍。
const oldestPendingSample = 10000

var (
	oldestMallPendingSQL     = "SELECT COALESCE(MIN(created_ms), 0) FROM (SELECT created_ms FROM payment_txn WHERE " + everyWorkShard.SQL() + " AND mall_due=1 LIMIT ?) AS pending"
	oldestFinalizePendingSQL = "SELECT COALESCE(MIN(created_ms), 0) FROM (SELECT created_ms FROM payment_txn WHERE " + everyWorkShard.SQL() + " AND finalize_state=? LIMIT ?) AS pending"
)

// shardSpans 把全部片号排成从 first 起的一圈,切成片号各自升序的两段(first 为 0 时只有一段)。
func shardSpans(first int) [][]any {
	var spans [][]any
	for _, span := range [][2]int{{first, workshard.Shards}, {0, first}} {
		if span[0] == span[1] {
			continue
		}
		shards := make([]any, 0, span[1]-span[0])
		for shard := span[0]; shard < span[1]; shard++ {
			shards = append(shards, shard)
		}
		spans = append(spans, shards)
	}
	return spans
}

// dueRows 取到点该处理的行,至多 limit 行:从 first 那一片起按索引顺序取,取满就停。args 是 query 里片号之后、limit 之前的实参。
//
// 不按到点时刻给全部片排先后:片与片之间不保序,要排就得把到点的行全读出来再取前 limit 行,而商城或渠道一故障就积压,
// 那正是最不该多读的时候。片内仍按到点先后。
func dueRows[T any](ctx context.Context, db *sql.DB, query string, scan func(scanner) (T, error), first, limit int, args ...any) ([]T, error) {
	var due []T
	for _, shards := range shardSpans(first) {
		if len(due) >= limit {
			break
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(shards)), ",")
		rows, err := db.QueryContext(ctx, fmt.Sprintf(query, placeholders), slices.Concat(shards, args, []any{limit - len(due)})...)
		page, err := scanAll(rows, err, scan)
		if err != nil {
			return nil, err
		}
		due = append(due, page...)
	}
	return due, nil
}

// randomShard 给每一次到点扫描随机挑一片开头。各副本同一拍从不同的片扫起,不会都去抢同一批行,加副本就加处理的速度;
// 固定从第 0 片起的话,积压时排在后面的片永远轮不到。
func randomShard() int { return rand.IntN(workshard.Shards) }

func scanTxn(row scanner) (*paymentpb.PaymentTxnRecord, error) {
	r := &paymentpb.PaymentTxnRecord{}
	err := row.Scan(&r.Channel, &r.TxnHi, &r.TxnLo, &r.TransactionId, &r.OrderHi, &r.OrderLo, &r.OutTradeNo, &r.PlayerId,
		&r.PaidAmountMinor, &r.PaidCurrency, &r.PaidMs,
		&r.MallState, &r.MallRefundReason, &r.MallAttempts, &r.NextAttemptMs, &r.MallLastError,
		&r.RefundState, &r.OutRefundNo, &r.RefundId, &r.RefundMs, &r.RefundAttempts, &r.RefundNextMs, &r.RefundLastError, &r.CreatedMs, &r.UpdatedMs,
		&r.FactRevision, &r.FactObservedMs, &r.MallRevision, &r.MallDue, &r.ChannelToken, &r.ChannelOrderId, &r.StoreAmountMinor, &r.StoreCurrency,
		&r.FinalizeState, &r.FinalizeNextMs, &r.ProductId)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

func duplicateKey(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

// changed 把「改到了 1 行」当成领取或推进成功;其余行数(0:被别的副本抢先,或状态已经变了)当成没领到。
func changed(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

func scanAll[T any](rows *sql.Rows, err error, scan func(scanner) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// payment_intent
// ---------------------------------------------------------------------------

// Intent 按订单键读一行支付意图。
func (r *Repo) Intent(ctx context.Context, hi, lo uint64) (*paymentpb.PaymentIntentRecord, error) {
	return scanIntent(r.db.QueryRowContext(ctx, "SELECT "+intentColumns+" FROM payment_intent WHERE order_hi=? AND order_lo=?", hi, lo))
}

// InsertIntent 新建一行支付意图。同一订单已有意图时不改它,返回已有的那一行与 false:
// 并发建意图的两个请求只有一个插入成功,另一个拿到同一行,渠道以第一个为准。
func (r *Repo) InsertIntent(ctx context.Context, rec *paymentpb.PaymentIntentRecord) (*paymentpb.PaymentIntentRecord, bool, error) {
	_, err := r.db.ExecContext(ctx, insertIntentSQL, intentArgs(rec)...)
	if err == nil {
		return rec, true, nil
	}
	if !duplicateKey(err) {
		return nil, false, err
	}
	existing, err := r.Intent(ctx, rec.OrderHi, rec.OrderLo)
	if err != nil {
		return nil, false, err
	}
	return existing, false, nil
}

// SetChannelRef 记下渠道引用与付款人。只改仍在等付款的意图:已付或已关的不需要了。
func (r *Repo) SetChannelRef(ctx context.Context, hi, lo uint64, ref string, refMs uint64, payer string, now uint64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE payment_intent SET channel_ref=?,channel_ref_ms=?,payer_id=?,updated_ms=? WHERE order_hi=? AND order_lo=? AND state=?",
		ref, refMs, payer, now, hi, lo, IntentCreated)
	return err
}

// ClaimActiveQuery 领一次「客户端轮询触发的查单」:checked_ms 仍是读到的值才改成 now。
// 多个副本、多个轮询同时到达时只有一个去查渠道,其余直接回当前状态。
func (r *Repo) ClaimActiveQuery(ctx context.Context, rec *paymentpb.PaymentIntentRecord, now uint64) (bool, error) {
	return changed(r.db.ExecContext(ctx, "UPDATE payment_intent SET checked_ms=?,updated_ms=? WHERE order_hi=? AND order_lo=? AND state=? AND checked_ms=?",
		now, now, rec.OrderHi, rec.OrderLo, IntentCreated, rec.CheckedMs))
}

// DueIntents 列出到点该主动查单的意图:从随机一片起,片内按到点先后(dueRows)。走 (work_shard, state, next_check_ms) 索引。
func (r *Repo) DueIntents(ctx context.Context, now uint64, limit int) ([]*paymentpb.PaymentIntentRecord, error) {
	return dueRows(ctx, r.db, dueIntentsSQL, scanIntent, randomShard(), limit, IntentCreated, now)
}

// ClaimCheck 领一次后台查单:把 next_check_ms 从读到的值推到租约到期时刻。进程在查单途中崩溃,租约过后别的副本重新看得见它。
func (r *Repo) ClaimCheck(ctx context.Context, rec *paymentpb.PaymentIntentRecord, lease, now uint64) (bool, error) {
	return changed(r.db.ExecContext(ctx, "UPDATE payment_intent SET next_check_ms=?,check_count=check_count+1,checked_ms=?,updated_ms=? WHERE order_hi=? AND order_lo=? AND state=? AND next_check_ms=?",
		lease, now, now, rec.OrderHi, rec.OrderLo, IntentCreated, rec.NextCheckMs))
}

// ScheduleCheck 排下一次后台查单。只改自己领到的那一次(next_check_ms 仍是自己的租约)。
func (r *Repo) ScheduleCheck(ctx context.Context, rec *paymentpb.PaymentIntentRecord, lease, next, now uint64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE payment_intent SET next_check_ms=?,updated_ms=? WHERE order_hi=? AND order_lo=? AND state=? AND next_check_ms=?",
		next, now, rec.OrderHi, rec.OrderLo, IntentCreated, lease)
	return err
}

// CloseIntent 把仍在等付款的意图关掉,清掉渠道引用(含会话密钥)。迟到的付款照样记账,意图会从 CLOSED 转成 PAID。
func (r *Repo) CloseIntent(ctx context.Context, hi, lo, now uint64) (bool, error) {
	return changed(r.db.ExecContext(ctx, "UPDATE payment_intent SET state=?,channel_ref='',updated_ms=? WHERE order_hi=? AND order_lo=? AND state=?",
		IntentClosed, now, hi, lo, IntentCreated))
}

// MarkIntentPaid 把意图标成已付,清掉渠道引用。已关闭的也改:钱是渠道确认收到的,事实优先于本服务的超时判断。
// 未成年人已关闭的意图,调用方先经 ReviveMinorIntent 在额度行锁下复核(core.Service.record)。
func (r *Repo) MarkIntentPaid(ctx context.Context, hi, lo, now uint64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE payment_intent SET state=?,paid_ms=GREATEST(?,created_ms),channel_ref='',updated_ms=? WHERE order_hi=? AND order_lo=? AND state<>?",
		IntentPaid, now, now, hi, lo, IntentPaid)
	return err
}

// SetIntentState 按付款事实的翻转改意图的展示状态(撤销 → CLOSED,撤销被撤回 → PAID)。转 PAID 时重记 paid_ms:撤回的那笔计入撤回时的月与日。
func (r *Repo) SetIntentState(ctx context.Context, hi, lo uint64, state uint32, now uint64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE payment_intent SET paid_ms=CASE WHEN ?=? THEN GREATEST(?,created_ms) ELSE paid_ms END,state=?,channel_ref='',updated_ms=? WHERE order_hi=? AND order_lo=?",
		state, IntentPaid, now, state, now, hi, lo)
	return err
}

// ---------------------------------------------------------------------------
// payment_txn
// ---------------------------------------------------------------------------

// Txn 按 (渠道, 交易号键) 读一行付款事实。
func (r *Repo) Txn(ctx context.Context, channel uint32, hi, lo uint64) (*paymentpb.PaymentTxnRecord, error) {
	return scanTxn(r.db.QueryRowContext(ctx, "SELECT "+txnColumns+" FROM payment_txn WHERE channel=? AND txn_hi=? AND txn_lo=?", channel, hi, lo))
}

// InsertTxn 记一笔渠道付款事实。同一笔已记过时不改它,返回已有的那一行与 false,由调用方比对内容。
func (r *Repo) InsertTxn(ctx context.Context, rec *paymentpb.PaymentTxnRecord) (*paymentpb.PaymentTxnRecord, bool, error) {
	_, err := r.db.ExecContext(ctx, insertTxnSQL, txnArgs(rec)...)
	if err == nil {
		return rec, true, nil
	}
	if !duplicateKey(err) {
		return nil, false, err
	}
	existing, err := r.Txn(ctx, rec.Channel, rec.TxnHi, rec.TxnLo)
	if err != nil {
		return nil, false, err
	}
	return existing, false, nil
}

// FlipFact 翻转一笔付款的事实(付款 ↔ 撤销),修订号加 1。乐观并发:修订号仍是读到的值才改,改不到说明别的观测先到了,调用方重读再判。
// 还在跟商城同步的付款(未投、已绑定、已转退款)标成待同步;已在推进中的那一行保留它的租约,租约结束后会看到新的修订号。
func (r *Repo) FlipFact(ctx context.Context, rec *paymentpb.PaymentTxnRecord, observedMs, now uint64) (bool, error) {
	return changed(r.db.ExecContext(ctx, "UPDATE payment_txn SET "+
		"next_attempt_ms=CASE WHEN mall_due=1 THEN next_attempt_ms ELSE ? END,"+
		"mall_due=CASE WHEN mall_state IN (?,?,?) THEN 1 ELSE mall_due END,"+
		"fact_revision=fact_revision+1,fact_observed_ms=?,updated_ms=? "+
		"WHERE channel=? AND txn_hi=? AND txn_lo=? AND fact_revision=?",
		now, MallPending, MallBound, MallRefundQueued, observedMs, now, rec.Channel, rec.TxnHi, rec.TxnLo, rec.FactRevision))
}

// TouchFactObserved 在事实方向未变但收到了更新的观测时刻(例如 App Store 乱序先收到 REFUND_REVERSED)时单调推高 fact_observed_ms,
// 挡住晚到的更早撤销通知。
func (r *Repo) TouchFactObserved(ctx context.Context, rec *paymentpb.PaymentTxnRecord, observedMs, now uint64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE payment_txn SET fact_observed_ms=?,updated_ms=? "+
		"WHERE channel=? AND txn_hi=? AND txn_lo=? AND fact_revision=? AND fact_observed_ms<?",
		observedMs, now, rec.Channel, rec.TxnHi, rec.TxnLo, rec.FactRevision, observedMs)
	return err
}

// OldestMallPendingMs 返回待同步商城(含首次记账与修订同步,含退避中的行)的付款里最早的 created_ms,至多看 oldestPendingSample 行;没有返回 0。
func (r *Repo) OldestMallPendingMs(ctx context.Context) (uint64, error) {
	var oldest uint64
	err := r.db.QueryRowContext(ctx, oldestMallPendingSQL, slices.Concat(everyWorkShard.Args(), []any{oldestPendingSample})...).Scan(&oldest)
	return oldest, err
}

// OldestFinalizePendingMs 返回待做渠道收尾(如 Google consume)的付款里最早的 created_ms,至多看 oldestPendingSample 行;没有返回 0。
func (r *Repo) OldestFinalizePendingMs(ctx context.Context) (uint64, error) {
	var oldest uint64
	err := r.db.QueryRowContext(ctx, oldestFinalizePendingSQL, slices.Concat(everyWorkShard.Args(), []any{FinalizePending, oldestPendingSample})...).Scan(&oldest)
	return oldest, err
}

// DueMallTxns 列出到点该推进商城的付款:从随机一片起,片内按到点先后(dueRows)。走 (work_shard, mall_due, next_attempt_ms) 索引。
func (r *Repo) DueMallTxns(ctx context.Context, now uint64, limit int) ([]*paymentpb.PaymentTxnRecord, error) {
	return dueRows(ctx, r.db, dueMallTxnsSQL, scanTxn, randomShard(), limit, now)
}

// ClaimMall 领一次推进商城:next_attempt_ms 仍是读到的值才推到租约到期时刻。
func (r *Repo) ClaimMall(ctx context.Context, rec *paymentpb.PaymentTxnRecord, lease, now uint64) (bool, error) {
	return changed(r.db.ExecContext(ctx, "UPDATE payment_txn SET next_attempt_ms=?,mall_attempts=mall_attempts+1,updated_ms=? WHERE channel=? AND txn_hi=? AND txn_lo=? AND mall_due=1 AND next_attempt_ms=?",
		lease, now, rec.Channel, rec.TxnHi, rec.TxnLo, rec.NextAttemptMs))
}

// MallSync 是一次推进商城之后要写回的结论。
type MallSync struct {
	State        uint32 // PayMallState
	RefundReason string
	Revision     uint32 // 商城已确认到的修订号
	KeepSyncing  bool   // 为假(拒收)时不再推进,哪怕修订号没同步完
	LastError    string
}

// SettleMall 写回推进结论。修订号在租约期间又前进了,这一行继续待同步、立即到点。只改自己领到的那一次。
func (r *Repo) SettleMall(ctx context.Context, rec *paymentpb.PaymentTxnRecord, lease uint64, s MallSync, now uint64) error {
	keep := 0
	if s.KeepSyncing {
		keep = 1
	}
	_, err := r.db.ExecContext(ctx, "UPDATE payment_txn SET "+
		"mall_due=CASE WHEN ?=1 AND fact_revision>? THEN 1 ELSE 0 END,"+
		"mall_state=?,mall_refund_reason=?,mall_revision=?,mall_last_error=?,next_attempt_ms=?,updated_ms=? "+
		"WHERE channel=? AND txn_hi=? AND txn_lo=? AND mall_due=1 AND next_attempt_ms=?",
		keep, s.Revision, s.State, s.RefundReason, s.Revision, s.LastError, now, now, rec.Channel, rec.TxnHi, rec.TxnLo, lease)
	return err
}

// DeferMall 这次没推进成,排下一次。只改自己领到的那一次。
func (r *Repo) DeferMall(ctx context.Context, rec *paymentpb.PaymentTxnRecord, lease, next uint64, lastErr string, now uint64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE payment_txn SET next_attempt_ms=?,mall_last_error=?,updated_ms=? WHERE channel=? AND txn_hi=? AND txn_lo=? AND mall_due=1 AND next_attempt_ms=?",
		next, lastErr, now, rec.Channel, rec.TxnHi, rec.TxnLo, lease)
	return err
}

// ClaimRefund 领一次退款处理:refund_next_ms 仍是读到的值才推到租约到期时刻。
// 首次领取(RefundNone)时同时把 refund_state 原子转成 RefundRequested 并落盘 out_refund_no,
// 避免调用渠道退款途中收到自己的退款回调时被误判为外部撤销;RefundReported / RefundFailed 同样走租约防多副本并发撞商城。
func (r *Repo) ClaimRefund(ctx context.Context, rec *paymentpb.PaymentTxnRecord, outRefundNo string, lease, now uint64) (bool, error) {
	return changed(r.db.ExecContext(ctx, "UPDATE payment_txn SET "+
		"refund_state=CASE WHEN refund_state=? THEN ? ELSE refund_state END,"+
		"out_refund_no=CASE WHEN out_refund_no='' THEN ? ELSE out_refund_no END,"+
		"refund_next_ms=?,refund_attempts=refund_attempts+1,updated_ms=? "+
		"WHERE channel=? AND txn_hi=? AND txn_lo=? AND refund_state IN (?,?,?,?,?) AND refund_next_ms=?",
		RefundNone, RefundRequested, outRefundNo, lease, now,
		rec.Channel, rec.TxnHi, rec.TxnLo, RefundNone, RefundRequested, RefundSucceeded, RefundReported, RefundFailed, rec.RefundNextMs))
}

// RefundProgress 是一次退款处理之后要写回的全部字段。
type RefundProgress struct {
	State       uint32
	OutRefundNo string
	RefundID    string
	RefundMs    uint64
	NextMs      uint64
	LastError   string
}

// SaveRefund 写回退款进度。只改自己领到的那一次(refund_next_ms 仍是自己的租约)。
func (r *Repo) SaveRefund(ctx context.Context, rec *paymentpb.PaymentTxnRecord, lease uint64, p RefundProgress, now uint64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE payment_txn SET refund_state=?,out_refund_no=?,refund_id=?,refund_ms=?,refund_next_ms=?,refund_last_error=?,updated_ms=? WHERE channel=? AND txn_hi=? AND txn_lo=? AND refund_next_ms=?",
		p.State, p.OutRefundNo, p.RefundID, p.RefundMs, p.NextMs, p.LastError, now, rec.Channel, rec.TxnHi, rec.TxnLo, lease)
	return err
}

// DueFinalize 列出到点该做渠道收尾的付款:从随机一片起,片内按到点先后(dueRows)。走 (work_shard, finalize_state, finalize_next_ms) 索引。
func (r *Repo) DueFinalize(ctx context.Context, now uint64, limit int) ([]*paymentpb.PaymentTxnRecord, error) {
	return dueRows(ctx, r.db, dueFinalizeSQL, scanTxn, randomShard(), limit, FinalizePending, now)
}

// ClaimFinalize 领一次渠道收尾。
func (r *Repo) ClaimFinalize(ctx context.Context, rec *paymentpb.PaymentTxnRecord, lease, now uint64) (bool, error) {
	return changed(r.db.ExecContext(ctx, "UPDATE payment_txn SET finalize_next_ms=?,updated_ms=? WHERE channel=? AND txn_hi=? AND txn_lo=? AND finalize_state=? AND finalize_next_ms=?",
		lease, now, rec.Channel, rec.TxnHi, rec.TxnLo, FinalizePending, rec.FinalizeNextMs))
}

// SaveFinalize 写回收尾结论。只改自己领到的那一次。
func (r *Repo) SaveFinalize(ctx context.Context, rec *paymentpb.PaymentTxnRecord, lease uint64, state uint32, next, now uint64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE payment_txn SET finalize_state=?,finalize_next_ms=?,updated_ms=? WHERE channel=? AND txn_hi=? AND txn_lo=? AND finalize_next_ms=?",
		state, next, now, rec.Channel, rec.TxnHi, rec.TxnLo, lease)
	return err
}

// ---------------------------------------------------------------------------
// payment_channel_cursor
// ---------------------------------------------------------------------------

// ClaimCursor 领一个渠道的补漏游标租约,领到返回当前游标。行不存在时先按 initialMs 建一行(并发建行只有一个成功)。
func (r *Repo) ClaimCursor(ctx context.Context, channel uint32, owner, initialMs, lease, now uint64) (uint64, bool, error) {
	if _, err := r.db.ExecContext(ctx, "INSERT INTO payment_channel_cursor (channel,cursor_ms,lease_until_ms,lease_owner,updated_ms) VALUES (?,?,0,0,?)",
		channel, initialMs, now); err != nil && !duplicateKey(err) {
		return 0, false, err
	}
	claimed, err := changed(r.db.ExecContext(ctx, "UPDATE payment_channel_cursor SET lease_until_ms=?,lease_owner=?,updated_ms=? WHERE channel=? AND lease_until_ms<?",
		lease, owner, now, channel, now))
	if err != nil || !claimed {
		return 0, false, err
	}
	var cursor uint64
	if err := r.db.QueryRowContext(ctx, "SELECT cursor_ms FROM payment_channel_cursor WHERE channel=? AND lease_owner=?", channel, owner).Scan(&cursor); err != nil {
		return 0, false, err
	}
	return cursor, true, nil
}

// AdvanceCursor 把游标推到 cursorMs 并交还租约。只有持租约的副本改得动;游标只进不退。
func (r *Repo) AdvanceCursor(ctx context.Context, channel uint32, owner, cursorMs, now uint64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE payment_channel_cursor SET cursor_ms=CASE WHEN cursor_ms<? THEN ? ELSE cursor_ms END,lease_until_ms=0,updated_ms=? WHERE channel=? AND lease_owner=?",
		cursorMs, cursorMs, now, channel, owner)
	return err
}
