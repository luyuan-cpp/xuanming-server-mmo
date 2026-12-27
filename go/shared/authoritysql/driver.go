package authoritysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
)

// 本文件是权威 SQL 守卫的驱动层，pool.go 的 Open / PinCurrentSession / PinPlacedSession 都经它建连。
// 生产writerGate必须使用正规生成的catalog proto；本批不造同义持久化struct。
var (
	ErrOutcomeUnknown    = errors.New("authority SQL execution outcome unknown, automatic replay forbidden")
	errGuardClosed       = errors.New("authority SQL connection closed or quarantined")
	errGuardBusy         = errors.New("authority SQL connection still holds unclosed Rows")
	errGuardTxDone       = errors.New("authority SQL transaction already finished")
	errConnectorOnly     = errors.New("authority SQL physical connections must be created through the named connector")
	errUnsupportedDriver = errors.New("authority SQL driver lacks a required capability")
)

// ErrReadOnlyTxOnWriterPool:在写者池上开了只读事务(事务选项的 ReadOnly 为 true)。
//
// 写者池上的每一笔事务都要先占写者槽位:SELECT_ONLY 档是一条加锁读,LOCK_TOUCH 档是一条对 writer_slot 的写(writer.go 的
// runtimeAttempt.enter)。MySQL 的只读事务里这两条都被拒绝(1792),别的后端怎么处理没有核对。所以这种池支持不了只读事务,
// 按 database/sql/driver 对 ConnBeginTx 的约定(支持不了就返回错误)在 BEGIN 之前拒绝,一条语句都不发。
// 以前是原样交给库去拒绝,只有起服真跑到那条路径才看得到(2026-12-10 事故 B3:打开论剑面板就报 1792)。
// 纯读不要开事务:事务外的读只核一次路由(admitRead),不碰槽位。读者、建表、运维这三种池没有槽位,不受影响。
var ErrReadOnlyTxOnWriterPool = errors.New("authority SQL writer pool cannot run a read-only transaction: every transaction on it takes the writer slot; read without a transaction instead")

// unknownError故意没有Unwrap/As；底层ErrBadConn及其Join链均不可达。
// 不保留底层错误文本，避免SQL、参数或连接串进入错误和日志。
type unknownError struct {
	phase    string
	canceled bool
	deadline bool
}

func (e *unknownError) Error() string {
	return "authority SQL outcome unknown (" + e.phase + e.reason() + "), replay forbidden"
}

// reason 是超时还是取消:日志里没有它的话,分不清是调用方的时间用完了,还是连接断了。
func (e *unknownError) reason() string {
	switch {
	case e.deadline:
		return ", deadline exceeded"
	case e.canceled:
		return ", canceled"
	}
	return ""
}
func (e *unknownError) Is(target error) bool {
	// 取消/超时仅留诊断flags；不能让泛context重试分支把UNKNOWN降类。
	return target == ErrOutcomeUnknown
}

// phaseCommit:COMMIT 发出去之后没拿到结果,这笔事务可能已经提交。
const phaseCommit = "transaction commit"

// IsCommitOutcomeUnknown 报告错误是不是 COMMIT 结局未知。其他结局未知多半是事务中途语句被取消,事务回滚了,
// 只想知道「有没有一笔可能已经写进去」的调用方(后台循环的排空 Hold)看这个。
func IsCommitOutcomeUnknown(err error) bool {
	var commit *unknownError
	return errors.As(err, &commit) && commit.phase == phaseCommit
}

func unknown(phase string, cause error) error {
	return &unknownError{phase: phase, canceled: errors.Is(cause, context.Canceled), deadline: errors.Is(cause, context.DeadlineExceeded)}
}

// writerGate只在本包内部接触raw；没有导出getter，也没有global连接表。
// beforeBegin在同物理连接上强读epoch；enter在BEGIN后首锁own ACTIVE slot，
// CURRENT核epoch/状态，再核meta/registry。实现缺失必须拒绝装配。
// admitRead 是事务外纯读的闸门(2026-11-06):只在同物理连接上核一次 route_meta 的世代与可写,
// 不开事务、不锁不改 writer_slot、不读注册表;冻结回 ErrWriterFrozen,世代不符回 ErrWriterDenied。
type writerGate interface {
	beforeBegin(context.Context, driver.Conn) (gateAttempt, error)
	admitRead(context.Context, driver.Conn) error
}
type gateAttempt interface {
	enter(context.Context, driver.Conn) error
}

// sessionPolicy负责可信的固定SET和CURRENT_USER/部署身份校验；不得读环境、
// 造UUID、注册或执行DDL。
//   - pin:新建物理连接时执行一次,固定会话变量,核对主体、实际库、(写者)世代与本 boot 的注册。
//   - revalidate:连接从池里复用(ResetSession)时执行,只核对不经过这条连接也会在服务端变掉的事实;
//     idle 是这条连接归还之后空闲了多久(从没归还过时是 idleUnknown),由它决定要不要发一条读去探测;
//     哪些要核、哪些不用再核及其依据见 connector.revalidate。
type sessionPolicy interface {
	pin(context.Context, driver.Conn) error
	revalidate(ctx context.Context, conn driver.Conn, idle time.Duration) error
}

// idleUnknown 表示不知道这条连接空闲了多久(database/sql 没在归还时问过 IsValid):按空闲很久处理,宁可多探测一次。
const idleUnknown = time.Duration(math.MaxInt64)

type serverOutcome uint8

const (
	outcomeUnknown serverOutcome = iota
	outcomeStatementRejected
	outcomeTransactionAborted
)

// 分类属于驱动协议，不是领域fault map。没有明确证据的类别不可升级为确定。
// classify只看这一条语句的回包；事务层面的确定性(R6：事务里只执行过纯DML、COMMIT还没发)由failLocked在分类之后另判。
type serverOutcomePolicy interface{ classify(error) serverOutcome }
type mysqlStatementPolicy struct{}

// 分类用到的服务端错误号。
const (
	mysqlErrDBAccessDenied       uint16 = 1044
	mysqlErrDuplicateEntry       uint16 = 1062
	mysqlErrTableAccessDenied    uint16 = 1142
	mysqlErrColumnAccessDenied   uint16 = 1143
	mysqlErrLockWaitTimeout      uint16 = 1205
	mysqlErrDeadlock             uint16 = 1213
	mysqlErrSpecificAccessDenied uint16 = 1227
	mysqlErrCheckViolated        uint16 = 3819
	tidbErrWriteConflict         uint16 = 9007
)

func (mysqlStatementPolicy) classify(err error) serverOutcome {
	// 只认直接的服务端回包；不通过As拆开混合transport/Join错误。
	server, ok := err.(*mysql.MySQLError)
	if !ok {
		return outcomeUnknown
	}
	switch server.Number {
	case mysqlErrDuplicateEntry, mysqlErrCheckViolated:
		// 唯一键、CHECK 约束拒绝的是这一条语句：它没生效，显式事务照旧开着，由调用方决定接着做还是回滚。
		return outcomeStatementRejected
	case mysqlErrLockWaitTimeout, mysqlErrDeadlock, tidbErrWriteConflict:
		// 这里只处理业务语句的回包，COMMIT的错误走endLocked，恒为结果未知。服务端回了错、COMMIT还没发，
		// failLocked随后回滚，这笔事务不可能提交：结局确定，调用方可以整笔重试，连接也不用隔离。
		// 不依赖服务端是否已自行回滚，MySQL、TiDB都成立。
		return outcomeTransactionAborted
	case mysqlErrDBAccessDenied, mysqlErrTableAccessDenied, mysqlErrColumnAccessDenied, mysqlErrSpecificAccessDenied:
		// 权限在执行之前判：语句没有执行，事务外的 DDL 和写也一样，不是结局未知。
		// 迁移账号缺授权时，报出来的要是库说的那句话，不是「结局未知、禁止重放」。
		return outcomeTransactionAborted
	}
	return outcomeUnknown
}

type guardedConnector struct {
	permission Permission
	inner      driver.Connector
	gate       writerGate
	session    sessionPolicy
	outcomes   serverOutcomePolicy
	// stale 见 guardedConn.stale,按映射拨号时才有值。
	stale func() bool
}

func newGuardedConnector(inner driver.Connector, gate writerGate, session sessionPolicy, outcomes serverOutcomePolicy, permission Permission) (*guardedConnector, error) {
	if err := permission.validate(); err != nil {
		return nil, err
	}
	if inner == nil || gate == nil || session == nil || outcomes == nil {
		return nil, errUnsupportedDriver
	}
	return &guardedConnector{inner: inner, gate: gate, session: session, outcomes: outcomes, permission: permission}, nil
}

type opaqueDriver struct{}

func (opaqueDriver) Open(string) (driver.Conn, error) { return nil, errConnectorOnly }
func (*guardedConnector) Driver() driver.Driver       { return opaqueDriver{} }
func (c *guardedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, errors.New("authority SQL physical connection failed")
	}
	if raw == nil {
		return nil, errUnsupportedDriver
	}
	if err = c.session.pin(ctx, raw); err != nil {
		_ = raw.Close()
		// 档位不符是部署错误,文本不含 DSN,原样带出「连到了从库 / TiDB」,否则运维只看得到下面这句笼统的话。
		if errors.Is(err, ErrBackendMismatch) {
			return nil, err
		}
		return nil, errors.New("authority SQL physical session or boot identity verification failed")
	}
	return &guardedConn{raw: raw, gate: c.gate, session: c.session, outcomes: c.outcomes, permission: c.permission, stale: c.stale}, nil
}

// mu只属于一个物理连接，串行化raw调用及Tx/Rows/Close状态迁移。
// 底层没有Context接口时仅保证调用前取消检查；网络上限仍由原socket预算限制。
// 不另启goroutine制造“返回了但SQL还在跑”的伪取消。
type guardedConn struct {
	permission Permission
	mu         sync.Mutex
	raw        driver.Conn
	gate       writerGate
	session    sessionPolicy
	outcomes   serverOutcomePolicy
	tx         *guardedTx
	// abortedTx 是服务端已中止、这里已替它回滚的显式事务。database/sql 还以为它开着:调用方吞掉错误接着用同一个 sql.Tx 时,
	// 后面的语句不能落进新的自动事务单独提交,一律回原错误,直到 sql.Tx 结束。
	abortedTx   *guardedTx
	rows        *guardedRows
	closed      bool
	quarantined bool
	// stale 报告建连时记下的映射版本是否已过期(搬库翻转了),nil = 这个连接池不按映射拨号。
	// 在途事务不受影响:它还在旧集群上,旧集群已冻结,闸门拒绝,调用方重试时拿到新集群的连接。
	stale func() bool
	// returnedAt 是这条连接上一次归还连接池的时刻(IsValid 通过时记下),零值 = 还没归还过。
	// ResetSession 用它算空闲时长,交给 sessionPolicy.revalidate 决定要不要探测。只在 mu 之下读写。
	returnedAt time.Time
}

type guardedTx struct {
	owner     *guardedConn
	raw       driver.Tx
	ctx       context.Context
	automatic bool
	done      bool
	failure   error
	// implicitCommitRisk:这笔事务里发过不是纯 DML 的语句(plainDMLStatement 为假,比如 DDL、LOCK TABLES、BEGIN),
	// 那条语句可能已经隐式提交了当前事务,「COMMIT 没发就不可能提交」不再成立。置上之后 COMMIT 之前的失败
	// 仍按原规则判结局未知;没置上时 failLocked / endLocked 按 R6 判确定中止。只在 execLocked / queryLocked 发语句之前置,
	// 闸门自己在事务里发的语句(锁 slot 的 SELECT ... FOR UPDATE / UPDATE、读 route_meta 与注册表)都是纯 DML,不置。
	implicitCommitRisk bool
}

func (c *guardedConn) usableLocked() error {
	if c.closed || c.quarantined {
		return errGuardClosed
	}
	if c.abortedTx != nil {
		return c.abortedTx.failure
	}
	if c.rows != nil {
		return errGuardBusy
	}
	return nil
}

func (c *guardedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *guardedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.usableLocked(); err != nil {
		return nil, err
	}
	if c.tx != nil {
		return nil, errGuardBusy
	}
	tx, err := c.beginLocked(ctx, opts, false)
	if err != nil {
		return nil, err
	}
	return tx, nil
}

func (c *guardedConn) beginLocked(ctx context.Context, opts driver.TxOptions, automatic bool) (*guardedTx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	begin, hasContext := c.raw.(driver.ConnBeginTx)
	if !hasContext && (opts.Isolation != 0 || opts.ReadOnly) {
		return nil, errUnsupportedDriver
	}
	if opts.ReadOnly && c.permission.kind == permissionWriter {
		return nil, ErrReadOnlyTxOnWriterPool
	}
	// 必须在BEGIN之前；不能挪入RR快照再读。
	attempt, err := c.gate.beforeBegin(ctx, c.raw)
	if err != nil {
		NoteWriterFrozen(ctx, err)
		return nil, c.preBusinessErrorLocked(err)
	}
	if attempt == nil {
		return nil, errUnsupportedDriver
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	var rawTx driver.Tx
	if hasContext {
		rawTx, err = begin.BeginTx(ctx, opts)
	} else {
		rawTx, err = c.raw.Begin()
	}
	if err != nil {
		// 带隔离级别的 BEGIN 在驱动里是两条语句:先 SET TRANSACTION ISOLATION LEVEL(只对下一笔事务生效),再 START TRANSACTION。
		// 前一条成功、后一条失败时,待生效的隔离级别留在这条连接上,下一个借到它的调用方会带着别人的隔离级别开事务;
		// 连接复用时不再重设会话(connector.revalidate),所以在这里丢掉这条连接。分不清失败在哪一条,一律按留下了处理。
		// 这时事务没开成、业务语句一条没发,错误照原样返回,结局分类不变。
		if opts.Isolation != 0 {
			c.quarantined = true
		}
		return nil, c.preBusinessErrorLocked(err)
	}
	if rawTx == nil {
		c.quarantined = true
		return nil, unknown("BEGIN returned no transaction", nil)
	}
	tx := &guardedTx{owner: c, raw: rawTx, ctx: ctx, automatic: automatic}
	c.tx = tx
	if err = attempt.enter(ctx, c.raw); err != nil {
		NoteWriterFrozen(ctx, err)
		if rollbackErr := c.endLocked(tx, false); rollbackErr != nil {
			return nil, rollbackErr
		}
		return nil, c.preBusinessErrorLocked(err)
	}
	return tx, nil
}

// 确定的语句拒绝保留显式Tx及此前业务/slot，交caller继续处理；auto-owned则回滚。
// 确定Tx-abort结束Tx，防下一条SQL脱离slot落入autocommit；未知结果隔离。
// 修正记录：初稿“所有错误终止Tx”破坏既有1062转读语义，已撤销该设计。
//
// R6(2026-11-10，docs/design/infra-reconnect-overview.md §4.1)：分类判不了(结局未知)的失败，事务里只执行过纯DML
// (tx.implicitCommitRisk没置上)时改判「事务已中止」。本函数只在COMMIT发出之前被调用，COMMIT只在endLocked里发，
// 连接断开时库会回滚未提交的事务，所以这笔不可能已经提交。分两支：
//   - 原因不是直接的服务端回包(*mysql.MySQLError，类型断言、不拆Join，与classify同一口径)：连接断开、调用取消、
//     混合错误等，记为「传输中止」。连接状态不明，隔离；结果用ErrTxAbortedBeforeCommit，不置结局未知的观察位；
//   - 服务端回包：连接是好的，原样返回原错误，与1205/1213/9007同一支(显式事务置abortedTx，自动事务不置)。
//
// 随后回滚失败时endLocked同样按R6回ErrTxAbortedBeforeCommit并隔离连接，不会把这笔改写成结局未知。
// 请求级不改，不调NoteNoWriteRetry：一个请求里可能先提交了一笔、后一笔才中止，按「这次请求确定没写」让客户端重试，
// 会把已提交的那笔再做一遍。是否整笔重跑由事务的调用方用IsAbortedBeforeCommit判(比如assetop.WithTxRetry的isRetryable)。
func (c *guardedConn) failLocked(tx *guardedTx, cause error) error {
	outcome := outcomeUnknown
	if !errors.Is(cause, driver.ErrBadConn) && !errors.Is(cause, ErrOutcomeUnknown) && c.outcomes != nil {
		outcome = c.outcomes.classify(cause)
	}
	if outcome != outcomeStatementRejected && outcome != outcomeTransactionAborted {
		outcome = outcomeUnknown
	}
	transportAbort := false
	if outcome == outcomeUnknown && tx != nil && !tx.done && !tx.implicitCommitRisk {
		outcome = outcomeTransactionAborted
		_, serverReply := cause.(*mysql.MySQLError)
		transportAbort = !serverReply
	}
	if outcome == outcomeStatementRejected && tx != nil && !tx.automatic {
		return cause
	}
	result := cause
	switch {
	case transportAbort:
		c.quarantined = true
		result = ErrTxAbortedBeforeCommit
	case outcome == outcomeUnknown:
		c.quarantined = true
		result = unknown("after business send", cause)
		if tx != nil {
			NoteWriterOutcomeUnknown(tx.ctx, result)
		}
	}
	if tx != nil && !tx.done {
		if rollbackErr := c.endLocked(tx, false); rollbackErr != nil {
			result = rollbackErr
		}
		tx.failure = result
		if outcome == outcomeTransactionAborted && !tx.automatic && !c.quarantined {
			c.abortedTx = tx
		}
	}
	return result
}

// failQueryLocked 处理查询的失败。plainRead 是事务外的纯读:读什么都不写,没有结局可未知,不回 ErrOutcomeUnknown。
// 2026-12-25 之前一律按结局未知回,后台循环据此打排空 Hold,读超时一次、关停时取消一次就要人工处理一次。
//   - 服务端直接回了错:连接是好的,原样返回;
//   - 其余(断线、取消、结果集没关干净):连接状态不明,隔离,回「确定没写、可以重来」。
func (c *guardedConn) failQueryLocked(tx *guardedTx, plainRead bool, cause error) error {
	if !plainRead {
		return c.failLocked(tx, cause)
	}
	if _, serverReply := cause.(*mysql.MySQLError); serverReply {
		return cause
	}
	c.quarantined = true
	failure, classified := cause.(*unknownError)
	if !classified {
		failure = unknown("after Query send", cause).(*unknownError)
	}
	return fmt.Errorf("authority SQL read failed (%s%s): %w", failure.phase, failure.reason(), ErrTxAbortedBeforeCommit)
}

// preBusinessErrorLocked 处理业务语句发出之前的失败(过闸门、BEGIN、预编译、Ping):什么都没写,也不是结局未知。
// 闸门自己的读没关干净(rawOne 的 unknown)和连接断了一样处理。不回 ErrBadConn:重不重来由调用方定,database/sql 不替它重放。
func (c *guardedConn) preBusinessErrorLocked(cause error) error {
	if errors.Is(cause, driver.ErrBadConn) || errors.Is(cause, ErrOutcomeUnknown) {
		c.quarantined = true
		return fmt.Errorf("connection lost before any business statement: %w", ErrTxAbortedBeforeCommit)
	}
	return cause
}

func (c *guardedConn) endLocked(tx *guardedTx, commit bool) error {
	if tx.done {
		if tx.failure != nil {
			return tx.failure
		}
		return errGuardTxDone
	}
	if c.tx != tx {
		return errGuardTxDone
	}
	if c.rows != nil {
		return errGuardBusy
	}
	var err error
	committing := commit && tx.ctx.Err() == nil
	if committing {
		err = tx.raw.Commit()
	} else {
		err = tx.raw.Rollback()
	}
	tx.done = true
	c.tx = nil
	if err != nil {
		c.quarantined = true
		// 回滚没确认(R6)：COMMIT没发出去，事务里又只执行过纯DML，连接断开时库会回滚，这笔确定没写。
		// 连接照旧隔离，不置结局未知的观察位。执行过可能隐式提交的语句时仍按下面的结局未知处理。
		if !committing && !tx.implicitCommitRisk {
			tx.failure = ErrTxAbortedBeforeCommit
			return tx.failure
		}
		phase := "transaction end"
		if committing {
			phase = phaseCommit
		}
		tx.failure = unknown(phase, err)
		NoteWriterOutcomeUnknown(tx.ctx, tx.failure)
		return tx.failure
	}
	// 已收到成功COMMIT不能因随后取消而伪报失败；发送前已取消则确认回滚后返回取消。
	if commit && !committing {
		tx.failure = tx.ctx.Err()
		return tx.failure
	}
	return nil
}

// clearAbortedLocked 在 sql.Tx 结束时解除 abortedTx,连接回到池里可以复用。
func (c *guardedConn) clearAbortedLocked(tx *guardedTx) {
	if c.abortedTx == tx {
		c.abortedTx = nil
	}
}

func (tx *guardedTx) Commit() error {
	tx.owner.mu.Lock()
	defer tx.owner.mu.Unlock()
	tx.owner.clearAbortedLocked(tx)
	if tx.done || tx.owner.tx != tx {
		if tx.failure != nil {
			return tx.failure
		}
		return errGuardTxDone
	}
	if tx.owner.rows != nil {
		if err := tx.owner.rows.finishLocked(false, errGuardBusy); err != nil {
			return err
		}
		return errGuardBusy
	}
	return tx.owner.endLocked(tx, true)
}
func (tx *guardedTx) Rollback() error {
	tx.owner.mu.Lock()
	defer tx.owner.mu.Unlock()
	tx.owner.clearAbortedLocked(tx)
	if tx.done || tx.owner.tx != tx {
		if tx.failure != nil {
			return tx.failure
		}
		return errGuardTxDone
	}
	if tx.owner.rows != nil {
		_ = tx.owner.rows.finishLocked(false, nil)
	}
	return tx.owner.endLocked(tx, false)
}

func (c *guardedConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	var result error
	if c.rows != nil {
		result = c.rows.finishLocked(false, nil)
	}
	if c.tx != nil {
		if err := c.endLocked(c.tx, false); err != nil {
			result = err
		}
	}
	c.closed = true
	if err := c.raw.Close(); err != nil {
		c.quarantined = true
		result = unknown("close connection", err)
	}
	return result
}

func (c *guardedConn) Ping(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.usableLocked(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p, ok := c.raw.(driver.Pinger); ok {
		return c.preBusinessErrorLocked(p.Ping(ctx))
	}
	return nil
}
func (c *guardedConn) ResetSession(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// 空闲时翻转的连接在这里丢弃。database/sql 只认 ErrBadConn:关掉这条连接,取下一条重试,取完空闲连接就新建,新建的按新映射拨号。
	// 这时什么语句都没发,不存在结局未知。
	if c.stale != nil && c.stale() {
		return driver.ErrBadConn
	}
	if err := c.usableLocked(); err != nil {
		return err
	}
	if c.tx != nil {
		return errGuardBusy
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 下面两处失败也一样:这次借出还没发任何业务语句,不存在结局未知,所以回 ErrBadConn,让 database/sql 关掉这条、
	// 换下一条或新建(docs/design/infra-reconnect-overview.md §4 R2)。回别的错误时 database/sql 会把这条坏连接
	// 照样交给业务(sql.go 的 conn() 只认 ErrBadConn),库重启、切主或链路断开空闲连接之后,池里每条失效连接都要
	// 让一次业务调用失败,还会被记成结局未知、卡住排空。隔离标记照旧置位:这条连接无论如何不再发语句。
	if resetter, ok := c.raw.(driver.SessionResetter); ok {
		if err := resetter.ResetSession(ctx); err != nil {
			// 驱动复用前的存活检查(go-sql-driver 的 CheckConnLiveness)发现服务端已关掉这条连接。
			c.quarantined = true
			return driver.ErrBadConn
		}
	}
	idle := idleUnknown
	if !c.returnedAt.IsZero() {
		idle = time.Since(c.returnedAt)
	}
	if err := c.session.revalidate(ctx, c.raw, idle); err != nil {
		// 复用核对失败:连接已断(空闲探测没有回音)、会话被改过,或所在实例已降成只读。
		// 新连接在建连时完整核验(pin),降级的实例在那里被拒,错误照常回给调用方。
		c.quarantined = true
		return driver.ErrBadConn
	}
	return nil
}

// IsValid 由 database/sql 在连接归还连接池时调用。通过时顺带记下归还时刻,供下一次借出算空闲时长。
func (c *guardedConn) IsValid() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.quarantined || c.tx != nil || c.rows != nil {
		return false
	}
	// 用完归还时映射已翻转:不放回连接池。
	if c.stale != nil && c.stale() {
		return false
	}
	if validator, ok := c.raw.(driver.Validator); ok && !validator.IsValid() {
		return false
	}
	c.returnedAt = time.Now()
	return true
}
func (c *guardedConn) CheckNamedValue(v *driver.NamedValue) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if checker, ok := c.raw.(driver.NamedValueChecker); ok {
		return c.preBusinessErrorLocked(checker.CheckNamedValue(v))
	}
	return driver.ErrSkip
}

func (c *guardedConn) Exec(query string, args []driver.Value) (driver.Result, error) {
	return c.ExecContext(context.Background(), query, named(args))
}
func (c *guardedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.execLocked(ctx, query, func() (driver.Result, error) { return rawExec(ctx, c.raw, query, args) })
}
func (c *guardedConn) execLocked(ctx context.Context, query string, call func() (driver.Result, error)) (driver.Result, error) {
	if err := c.usableLocked(); err != nil {
		return nil, err
	}
	if err := validatePermissionStatement(query, c.permission.kind); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.consumeBeforeWriteLocked(); err != nil {
		return nil, err
	}
	tx := c.tx
	if tx != nil && tx.ctx.Err() != nil {
		if err := c.endLocked(tx, false); err != nil {
			return nil, err
		}
		return nil, tx.ctx.Err()
	}
	if tx == nil && c.permission.kind == permissionWriter {
		var err error
		tx, err = c.beginLocked(ctx, driver.TxOptions{}, true)
		if err != nil {
			return nil, err
		}
	}
	// 发出之前就记:这条语句即使失败,也可能已经隐式提交了当前事务。预编译语句的执行传的是 s.query,同样经过这里。
	if tx != nil && !plainDMLStatement(query) {
		tx.implicitCommitRisk = true
	}
	result, err := call()
	if ctx.Err() != nil {
		err = unknown("canceled after business send", ctx.Err())
	}
	if tx != nil && tx.ctx.Err() != nil {
		err = unknown("canceled during transaction", tx.ctx.Err())
	}
	if err != nil {
		return nil, c.failLocked(tx, err)
	}
	if result == nil {
		return nil, c.failLocked(tx, errUnsupportedDriver)
	}
	if tx != nil && tx.automatic {
		if err = c.endLocked(tx, true); err != nil {
			return nil, err
		}
	}
	return guardedResult{inner: result}, nil
}

func (c *guardedConn) Query(query string, args []driver.Value) (driver.Rows, error) {
	return c.QueryContext(context.Background(), query, named(args))
}
func (c *guardedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.queryLocked(ctx, query, func() (driver.Rows, func() error, error) { return rawQuery(ctx, c.raw, query, args) })
}
func (c *guardedConn) queryLocked(ctx context.Context, query string, call func() (driver.Rows, func() error, error)) (driver.Rows, error) {
	if err := c.usableLocked(); err != nil {
		return nil, err
	}
	if err := validatePermissionStatement(query, c.permission.kind); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 走 Query 的写(比如 SELECT ... FOR UPDATE 之外的语句)同样要先消费。纯读不消费:启动期的只读核对不烧写资格。
	readOnly := validatePermissionStatement(query, permissionReader) == nil
	if !readOnly {
		if err := c.consumeBeforeWriteLocked(); err != nil {
			return nil, err
		}
	}
	tx := c.tx
	if tx != nil && tx.ctx.Err() != nil {
		if err := c.endLocked(tx, false); err != nil {
			return nil, err
		}
		return nil, tx.ctx.Err()
	}
	if tx == nil && c.permission.kind == permissionWriter {
		if readOnly {
			// 事务外的纯读只过读闸门(admitRead):核一次 route_meta,不开事务、不碰 writer_slot(2026-11-06,缺口清单第 21 条)。
			// 读不需要写资格,但要守冻结:搬库切换后读源库会读到已被目标库超过的数据,所以冻结时照旧挡回去,
			// 例外只有启动阶段(readPassesFrozenGateLocked)。先核后读是两条自动提交语句:核的那一刻库可写、之后才冻结时,
			// 读到的不晚于冻结那一刻的数据,线性化到核的那一刻。显式事务里的读不走这里,提交点语义不变。
			if err := c.gate.admitRead(ctx, c.raw); err != nil {
				NoteWriterFrozen(ctx, err)
				if !c.readPassesFrozenGateLocked(ctx, query, err) {
					return nil, c.preBusinessErrorLocked(err)
				}
			}
		} else {
			var err error
			tx, err = c.beginLocked(ctx, driver.TxOptions{}, true)
			if err != nil {
				return nil, err
			}
		}
	}
	// 同 execLocked:发出之前记下这条语句会不会隐式提交当前事务。
	if tx != nil && !plainDMLStatement(query) {
		tx.implicitCommitRisk = true
	}
	plainRead := tx == nil && readOnly
	raw, closeStmt, err := call()
	if ctx.Err() != nil {
		err = unknown("canceled after Query send", ctx.Err())
	}
	if tx != nil && tx.ctx.Err() != nil {
		err = unknown("canceled during transaction", tx.ctx.Err())
	}
	if err != nil {
		if raw != nil {
			if closeErr := raw.Close(); closeErr != nil {
				err = unknown("close Rows of failed Query", closeErr)
			}
		}
		if closeStmt != nil {
			if closeErr := closeStmt(); closeErr != nil {
				err = unknown("close Stmt of failed Query", closeErr)
			}
		}
		return nil, c.failQueryLocked(tx, plainRead, err)
	}
	if raw == nil {
		failure := unknown("Query returned no Rows", errUnsupportedDriver)
		if closeStmt != nil {
			if closeErr := closeStmt(); closeErr != nil {
				failure = unknown("close Stmt of Query without Rows", closeErr)
			}
		}
		return nil, c.failQueryLocked(tx, plainRead, failure)
	}
	rows := &guardedRows{owner: c, raw: raw, tx: tx, plainRead: plainRead, ctx: ctx, closeStmt: closeStmt}
	c.rows = rows
	return rows, nil
}

// consumeBeforeWriteLocked 在这个 boot 写这个逻辑库之前写下消费标记。写不成就不发这条语句,确定没写。
func (c *guardedConn) consumeBeforeWriteLocked() error {
	if c.permission.kind != permissionWriter {
		return nil
	}
	return c.permission.writer.boot.marker.consume()
}

// startupProbeKey 标记 Open 自己的核对:这几条读不碰业务数据,不管 boot 处在哪个阶段都不该撞闸门。
type startupProbeKey struct{}

func startupProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, startupProbeKey{}, true)
}

// readPassesFrozenGateLocked 决定闸门冻结时这条读能不能不开事务直接走。
//
// 写者池上的读也要过闸门,冻结窗口里回 ErrWriterFrozen,这是有意的。例外只有启动阶段:写资格是一次性的,消费之后进程起不来这个 Pod 就废了,
// 而各服务开池之后都有一串只读核对(表形状、连接串指向、片号),窗口恰好撞上不该让进程退出。所以这个 boot 在这个库上还没有事务过过闸门时,
// 不带事务的读语句放行。第一笔事务过闸之后就回到常规语义。
//
// 放行的只是读,拿到的是冻结时的数据,和不经闸门的只读连接池一样。显式事务和写一律不放:提交点的语义不变。规格 §2「启动路径」。
func (c *guardedConn) readPassesFrozenGateLocked(ctx context.Context, query string, gateErr error) bool {
	if !errors.Is(gateErr, ErrWriterFrozen) || errors.Is(gateErr, ErrOutcomeUnknown) || c.closed || c.quarantined {
		return false
	}
	if validatePermissionStatement(query, permissionReader) != nil {
		return false
	}
	if ctx.Value(startupProbeKey{}) != nil {
		return true
	}
	return !c.permission.writer.boot.admitted.Load()
}

func (c *guardedConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}
func (c *guardedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.usableLocked(); err != nil {
		return nil, err
	}
	if err := validatePermissionStatement(query, c.permission.kind); err != nil {
		return nil, err
	}
	raw, err := rawPrepare(ctx, c.raw, query)
	if err != nil {
		if c.tx != nil {
			return nil, c.failLocked(c.tx, err)
		}
		return nil, c.preBusinessErrorLocked(err)
	}
	if raw == nil {
		return nil, errUnsupportedDriver
	}
	return &guardedStmt{owner: c, raw: raw, query: query}, nil
}

func rawPrepare(ctx context.Context, conn driver.Conn, query string) (driver.Stmt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p, ok := conn.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, query)
	}
	return conn.Prepare(query)
}
func rawExec(ctx context.Context, conn driver.Conn, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if exec, ok := conn.(driver.ExecerContext); ok {
		result, err := exec.ExecContext(ctx, query, args)
		if err != driver.ErrSkip {
			return result, err
		}
	} else if exec, ok := conn.(driver.Execer); ok {
		values, err := legacyValues(args)
		if err != nil {
			return nil, err
		}
		result, err := exec.Exec(query, values)
		if err != driver.ErrSkip {
			return result, err
		}
	}
	stmt, err := rawPrepare(ctx, conn, query)
	if err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, errUnsupportedDriver
	}
	result, err := rawStmtExec(ctx, stmt, args)
	if closeErr := stmt.Close(); closeErr != nil {
		err = unknown("close temporary Stmt", closeErr)
	}
	return result, err
}
func rawQuery(ctx context.Context, conn driver.Conn, query string, args []driver.NamedValue) (driver.Rows, func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if queryer, ok := conn.(driver.QueryerContext); ok {
		rows, err := queryer.QueryContext(ctx, query, args)
		if err != driver.ErrSkip {
			return rows, nil, err
		}
	} else if queryer, ok := conn.(driver.Queryer); ok {
		values, err := legacyValues(args)
		if err != nil {
			return nil, nil, err
		}
		rows, err := queryer.Query(query, values)
		if err != driver.ErrSkip {
			return rows, nil, err
		}
	}
	stmt, err := rawPrepare(ctx, conn, query)
	if err != nil {
		return nil, nil, err
	}
	if stmt == nil {
		return nil, nil, errUnsupportedDriver
	}
	rows, err := rawStmtQuery(ctx, stmt, args)
	return rows, stmt.Close, err
}
func rawStmtExec(ctx context.Context, stmt driver.Stmt, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if exec, ok := stmt.(driver.StmtExecContext); ok {
		return exec.ExecContext(ctx, args)
	}
	values, err := legacyValues(args)
	if err != nil {
		return nil, err
	}
	return stmt.Exec(values)
}
func rawStmtQuery(ctx context.Context, stmt driver.Stmt, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if query, ok := stmt.(driver.StmtQueryContext); ok {
		return query.QueryContext(ctx, args)
	}
	values, err := legacyValues(args)
	if err != nil {
		return nil, err
	}
	return stmt.Query(values)
}
func named(args []driver.Value) []driver.NamedValue {
	values := make([]driver.NamedValue, len(args))
	for i, v := range args {
		values[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return values
}
func legacyValues(args []driver.NamedValue) ([]driver.Value, error) {
	values := make([]driver.Value, len(args))
	for i, v := range args {
		if v.Name != "" || v.Ordinal != i+1 {
			return nil, errUnsupportedDriver
		}
		values[i] = v.Value
	}
	return values, nil
}

type guardedStmt struct {
	owner  *guardedConn
	raw    driver.Stmt
	query  string
	closed bool
}

func (s *guardedStmt) Close() error {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.owner.rows != nil {
		return errGuardBusy
	}
	s.closed = true
	if err := s.raw.Close(); err != nil {
		return s.owner.failLocked(s.owner.tx, unknown("close Stmt", err))
	}
	return nil
}
func (s *guardedStmt) NumInput() int {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	return s.raw.NumInput()
}
func (s *guardedStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), named(args))
}
func (s *guardedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	if s.closed {
		return nil, errGuardClosed
	}
	return s.owner.execLocked(ctx, s.query, func() (driver.Result, error) { return rawStmtExec(ctx, s.raw, args) })
}
func (s *guardedStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), named(args))
}
func (s *guardedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	if s.closed {
		return nil, errGuardClosed
	}
	return s.owner.queryLocked(ctx, s.query, func() (driver.Rows, func() error, error) {
		rows, err := rawStmtQuery(ctx, s.raw, args)
		return rows, nil, err
	})
}
func (s *guardedStmt) CheckNamedValue(v *driver.NamedValue) error {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	if checker, ok := s.raw.(driver.NamedValueChecker); ok {
		return s.owner.preBusinessErrorLocked(checker.CheckNamedValue(v))
	}
	if checker, ok := s.owner.raw.(driver.NamedValueChecker); ok {
		return s.owner.preBusinessErrorLocked(checker.CheckNamedValue(v))
	}
	return driver.ErrSkip
}
func (s *guardedStmt) ColumnConverter(index int) driver.ValueConverter {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	inner := driver.ValueConverter(driver.DefaultParameterConverter)
	if converter, ok := s.raw.(driver.ColumnConverter); ok {
		inner = converter.ColumnConverter(index)
	}
	return guardedConverter{owner: s.owner, inner: inner}
}

type guardedConverter struct {
	owner *guardedConn
	inner driver.ValueConverter
}

func (c guardedConverter) ConvertValue(value any) (driver.Value, error) {
	c.owner.mu.Lock()
	defer c.owner.mu.Unlock()
	if c.owner.closed || c.owner.quarantined {
		return nil, errGuardClosed
	}
	converted, err := c.inner.ConvertValue(value)
	return converted, c.owner.preBusinessErrorLocked(err)
}

type guardedResult struct{ inner driver.Result }

func (r guardedResult) LastInsertId() (int64, error) {
	value, err := r.inner.LastInsertId()
	if errors.Is(err, driver.ErrBadConn) {
		return 0, unknown("read result metadata", err)
	}
	return value, err
}
func (r guardedResult) RowsAffected() (int64, error) {
	value, err := r.inner.RowsAffected()
	if errors.Is(err, driver.ErrBadConn) {
		return 0, unknown("read result metadata", err)
	}
	return value, err
}

// Rows拥有自动事务直到全部结果集完成或Close已真实排完底层结果。
// 任何Close/Next/cancel错误都不能吞掉；显式Tx的成功Rows不提前提交。
type guardedRows struct {
	owner     *guardedConn
	raw       driver.Rows
	tx        *guardedTx
	plainRead bool // 事务外的纯读,失败的处理见 failQueryLocked
	ctx       context.Context
	closeStmt func() error
	done      bool
	terminal  error
}

func (r *guardedRows) Columns() []string {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	return r.raw.Columns()
}
func (r *guardedRows) Close() error {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	return r.finishLocked(true, nil)
}
func (r *guardedRows) Next(values []driver.Value) error {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	if r.done {
		if r.terminal != nil {
			return r.terminal
		}
		return io.EOF
	}
	err := r.raw.Next(values)
	if err == nil {
		return nil
	}
	if err == io.EOF {
		if next, ok := r.raw.(driver.RowsNextResultSet); ok && next.HasNextResultSet() {
			return io.EOF
		}
		if err = r.finishLocked(true, nil); err != nil {
			return err
		}
		return io.EOF
	}
	return r.finishLocked(false, err)
}
func (r *guardedRows) HasNextResultSet() bool {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	if r.done {
		return false
	}
	if next, ok := r.raw.(driver.RowsNextResultSet); ok {
		return next.HasNextResultSet()
	}
	return false
}
func (r *guardedRows) NextResultSet() error {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	if r.done {
		if r.terminal != nil {
			return r.terminal
		}
		return io.EOF
	}
	if next, ok := r.raw.(driver.RowsNextResultSet); ok {
		err := next.NextResultSet()
		if err == nil {
			return nil
		}
		if err != io.EOF {
			return r.finishLocked(false, err)
		}
	}
	if err := r.finishLocked(true, nil); err != nil {
		return err
	}
	return io.EOF
}
func (r *guardedRows) finishLocked(commit bool, cause error) error {
	if r.done {
		return r.terminal
	}
	r.done = true
	// 清理失败不能被此前确定1062遮住；任何额外失败都升级为opaque UNKNOWN。
	if err := r.raw.Close(); err != nil {
		cause = unknown("close Rows", err)
	}
	if r.closeStmt != nil {
		if err := r.closeStmt(); err != nil {
			cause = unknown("close temporary Stmt of Rows", err)
		}
	}
	r.owner.rows = nil
	if r.ctx.Err() != nil {
		cause = unknown("canceled during Rows", r.ctx.Err())
	}
	if r.tx != nil && r.tx.ctx.Err() != nil {
		cause = unknown("canceled during transaction", r.tx.ctx.Err())
	}
	if cause != nil {
		r.terminal = r.owner.failQueryLocked(r.tx, r.plainRead, cause)
		return r.terminal
	}
	if r.tx != nil && r.tx.automatic {
		r.terminal = r.owner.endLocked(r.tx, commit)
	}
	return r.terminal
}
func (r *guardedRows) ColumnTypeScanType(index int) reflect.Type {
	if rows, ok := r.raw.(driver.RowsColumnTypeScanType); ok {
		return rows.ColumnTypeScanType(index)
	}
	return reflect.TypeOf((*any)(nil)).Elem()
}
func (r *guardedRows) ColumnTypeDatabaseTypeName(index int) string {
	if rows, ok := r.raw.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return rows.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}
func (r *guardedRows) ColumnTypeLength(index int) (int64, bool) {
	if rows, ok := r.raw.(driver.RowsColumnTypeLength); ok {
		return rows.ColumnTypeLength(index)
	}
	return 0, false
}
func (r *guardedRows) ColumnTypeNullable(index int) (bool, bool) {
	if rows, ok := r.raw.(driver.RowsColumnTypeNullable); ok {
		return rows.ColumnTypeNullable(index)
	}
	return false, false
}
func (r *guardedRows) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	if rows, ok := r.raw.(driver.RowsColumnTypePrecisionScale); ok {
		return rows.ColumnTypePrecisionScale(index)
	}
	return 0, 0, false
}

var (
	_ driver.Connector                      = (*guardedConnector)(nil)
	_ driver.Driver                         = opaqueDriver{}
	_ driver.Conn                           = (*guardedConn)(nil)
	_ driver.ConnBeginTx                    = (*guardedConn)(nil)
	_ driver.ConnPrepareContext             = (*guardedConn)(nil)
	_ driver.Execer                         = (*guardedConn)(nil)
	_ driver.ExecerContext                  = (*guardedConn)(nil)
	_ driver.Queryer                        = (*guardedConn)(nil)
	_ driver.QueryerContext                 = (*guardedConn)(nil)
	_ driver.Pinger                         = (*guardedConn)(nil)
	_ driver.SessionResetter                = (*guardedConn)(nil)
	_ driver.Validator                      = (*guardedConn)(nil)
	_ driver.NamedValueChecker              = (*guardedConn)(nil)
	_ driver.Tx                             = (*guardedTx)(nil)
	_ driver.Stmt                           = (*guardedStmt)(nil)
	_ driver.StmtExecContext                = (*guardedStmt)(nil)
	_ driver.StmtQueryContext               = (*guardedStmt)(nil)
	_ driver.NamedValueChecker              = (*guardedStmt)(nil)
	_ driver.ColumnConverter                = (*guardedStmt)(nil)
	_ driver.Rows                           = (*guardedRows)(nil)
	_ driver.RowsNextResultSet              = (*guardedRows)(nil)
	_ driver.RowsColumnTypeScanType         = (*guardedRows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*guardedRows)(nil)
	_ driver.RowsColumnTypeLength           = (*guardedRows)(nil)
	_ driver.RowsColumnTypeNullable         = (*guardedRows)(nil)
	_ driver.RowsColumnTypePrecisionScale   = (*guardedRows)(nil)
)
