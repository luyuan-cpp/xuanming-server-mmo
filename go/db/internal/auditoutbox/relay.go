// Package auditoutbox 是审计发件箱的转发循环(docs/design/player-audit-outbox.md §7,断线重连 R13)。
//
// 发件箱 player_audit_outbox 建在每个地域存档库里,存盘事务提交存档时同事务写入(internal/playerstore/audit_outbox.go),
// 所以「发件箱里有这条」等于「它描述的改动已提交」。这里把它投到两个审计 topic,broker 全副本确认之后按主键删除:
//   - 工作单位是 (存档库, 片),片号见 playerstore.AuditShardOf(先打散再取模,一个库的玩家摊满全部片);
//   - 分工:各单位按最高随机权重哈希分给本地域的 stable go/db(shared/workshard),只为省重复劳动;
//   - 互斥:处理一个单位之前取这一片的会话级命名锁(sql.go;MySQL 不等待,TiDB 最多等 1 秒),拿不到 = 别的实例正在投,这一轮跳过。
//     分工表变化的几秒里两个副本都认为自己负责同一片,也只有拿到锁的那个在投;
//   - 至少一次:投出去之后删除失败、进程崩溃、持锁的连接断开后被另一个实例接手,都会重投,
//     由 data_service 的消费端按 tx_id / snapshot_guid 去重(设计 §8)。删除只按投成功的那些行的主键,
//     不会删掉没投出去的行,所以不漏;
//   - 停放:被 Kafka 逐行拒收的行(发往的分区不可用、broker 拒收这一行)记进内存里的停放表,按各自的退避单独重试,
//     扫描越过它们接着往后读:一个分区出故障,同一片里发往别的分区的行照投(设计 §7.4)。停放表与游标一样只在本副本负责
//     这个单位期间保留;丢了也不漏:行还在发件箱里,再接手时从头扫会重新读到。本副本至多停放 maxParkedRows 行,
//     满了就退回排头阻塞;整次投递调用失败(Kafka 不可用)不停放,整轮停下退避。
//
// 线程:Run 在一个 goroutine 里跑,Relay 的状态只在这个 goroutine 里读写;Pass 不能与 Run 并发调用。
package auditoutbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/zeromicro/go-zero/core/logx"

	"db/internal/metrics"
	"db/internal/playerstore"

	storepb "proto/player_store"
	"shared/authoritysql"
	"shared/drainproof"
)

const (
	// txlogBatch、snapshotBatch 是一次读、一次投的行数。流水一行一两百字节;快照一行可到 4 MiB(playerstore.MaxAuditSnapshotBytes)。
	txlogBatch    = 500
	snapshotBatch = 8
	// maxBatchesPerUnit 限制一个单位的一种记录一轮最多扫几批:积压多的单位不独占一轮,别的单位照样每轮轮到。
	// 停放行的重试另算,一种记录一轮至多一批。
	maxBatchesPerUnit = 20
	// visibilityMargin:created_ms 是写入方在提交事务里取的墙钟,提交之后行才可见。游标永远停在「现在 − 余量」之前,
	// 盖住提交延迟(存盘事务受 30 秒读超时约束)与 go/db 之间的时钟偏差(设计 §7.2)。
	visibilityMargin = 2 * time.Minute
	// fullScanEvery:每个单位每这么久从头扫一次,接住余量盖不住的情形(比如时钟跳变)。刚接手的单位也从头扫。
	fullScanEvery = 10 * time.Minute
	// statementTimeout 是转发的一条 SQL 的上限:一个慢库不能把整轮拖住。
	statementTimeout = 5 * time.Second
	// produceTimeout 是投一批的上限(acks=all,含 kafka-go 内部的重试)。投的时候还钉着存档库池的一条连接(持锁),
	// 而 K 个库时每库的池可能只有 2 条(k8s_deploy.ps1 Get-PlayerStorePoolLimit),所以取短:Kafka 不可用时每次只占这条连接 5 秒,
	// 随后整轮退避。健康时 acks=all 一批是几十毫秒。
	produceTimeout = 5 * time.Second
	// passBudget 是一轮的时间上限:到点就不再开始新的批和新的单位,剩下的下一轮从断点接着做、不等下一拍。
	// 一个单位开始第一批之后,到点也不再开始它的下一批(两种记录、停放行的重试合起来算,见 unitRun),
	// 所以一轮最长 = passBudget + 在途的一批(读、投、删各一个上限)+ 这个单位的探测、取锁、放锁,约 65 秒;
	// 活性告警的阈值按它和两轮之间的最长等待(退避上限、IntervalMs 上限)算(设计 §9)。
	passBudget = 30 * time.Second
	// relayPoint 是转发一轮的 safego 点位名:一轮 panic 时记在 safego_panic_total{point} 上,循环不死,活性不前进。
	relayPoint = "db.audit_outbox_relay"
	// backoffMin、backoffMax:投递调用整体失败(Kafka 不可用)时整轮的退避,每次翻倍,再乘 0.5~1 的随机系数。
	// 停放行的重试间隔(parkedRetryDelay)用同一对上下限。
	backoffMin = time.Second
	backoffMax = 30 * time.Second
	// maxParkedRows 是本副本至多停放多少行(各单位、两种记录合计)。按副本封顶而不按单位:单位数 = 存档库数 × 16 片,
	// 随部署变化,按单位封顶时内存没有上界。停放只记主键与重试进度,一行约 70 字节,满额约 4.5 MiB;
	// 按发往故障分区的行每秒 100 行算,能吸收约 11 分钟的分区故障。
	// 满了之后新的被拒行不再停放:扫描停在第一条停不下的行上,那个单位那种记录退回排头阻塞,直到停放的行投出去腾出位置;
	// 积压年龄告警照样会响(设计 §7.4)。
	maxParkedRows = 65536
	// frozenPause:存档库的写者闸门冻结(搬库切换窗口)时,这个库暂停这么久再试,不在窗口里反复投同一批。
	frozenPause = 5 * time.Second
	// failureLogEvery:同一阶段连续失败时,第一次和此后每这么多次打一条 ERROR。
	failureLogEvery = 30
)

// relayKinds 是转发的两种记录。下标就是 unitState 里游标的下标。
var relayKinds = [...]storepb.PlayerAuditKind{
	storepb.PlayerAuditKind_PLAYER_AUDIT_KIND_TRANSACTION_LOG,
	storepb.PlayerAuditKind_PLAYER_AUDIT_KIND_PLAYER_SNAPSHOT,
}

const kindCount = len(relayKinds)

// batchSize 是 kind 一次读、一次投的行数。
func batchSize(kind storepb.PlayerAuditKind) int {
	if kind == storepb.PlayerAuditKind_PLAYER_AUDIT_KIND_PLAYER_SNAPSHOT {
		return snapshotBatch
	}
	return txlogBatch
}

// UnitKey 是 (存档库, 片) 在分工表里的归属键(设计 §7.1)。
func UnitKey(storageID, shard uint32) string {
	return fmt.Sprintf("audit-outbox:%d:%d", storageID, shard)
}

// Row 是发件箱的一行。片号和 kind 由读它的调用方给出,这里不重复存。
type Row struct {
	CreatedMs uint64
	PlayerID  uint64
	RecordID  uint64
	Payload   []byte
}

// RowKey 是一行在 (片, kind) 之内的主键 (created_ms, player_id, record_id)。
type RowKey struct {
	CreatedMs uint64
	PlayerID  uint64
	RecordID  uint64
}

// Key 返回这一行的主键。
func (r Row) Key() RowKey {
	return RowKey{CreatedMs: r.CreatedMs, PlayerID: r.PlayerID, RecordID: r.RecordID}
}

// compareRowKey 按主键序比较,与发件箱的 ORDER BY created_ms, player_id, record_id 一致。
func compareRowKey(a, b RowKey) int {
	if c := cmp.Compare(a.CreatedMs, b.CreatedMs); c != 0 {
		return c
	}
	if c := cmp.Compare(a.PlayerID, b.PlayerID); c != 0 {
		return c
	}
	return cmp.Compare(a.RecordID, b.RecordID)
}

// Store 是一个存档库上的发件箱。生产实现是 SQLStore(sql.go),走这个库的写者闸门连接池。
type Store interface {
	// Oldest 返回 (shard, kind) 里 created_ms >= from 的第一行的 created_ms;没有这样的行时 found=false。
	// 不加锁,只用来探测有没有活:绝大多数单位绝大多数时候是空的,探测为空就不取锁。
	Oldest(ctx context.Context, shard uint32, kind storepb.PlayerAuditKind, from uint64) (createdMs uint64, found bool, err error)
	// LockUnit 取这一片的转发锁,不排队等(TiDB 上命名锁的超时下限是 1 秒)。held=false 表示另一个实例正持有它。拿到的锁必须 Release。
	LockUnit(ctx context.Context, shard uint32) (lock UnitLock, held bool, err error)
}

// UnitLock 是持有中的一片转发锁。读和删都在持锁的同一条连接上做,锁随这条连接的会话存亡。
type UnitLock interface {
	// Read 按主键序返回 (片, kind) 里 created_ms >= from 的至多 limit 行。
	Read(ctx context.Context, kind storepb.PlayerAuditKind, from uint64, limit int) ([]Row, error)
	// ReadAfter 按主键序返回 (片, kind) 里主键大于 after 的至多 limit 行:一轮之内接着上一批往后读,越过停放的行。
	ReadAfter(ctx context.Context, kind storepb.PlayerAuditKind, after RowKey, limit int) ([]Row, error)
	// ReadKeys 按主键点查这些行,按主键序返回还在发件箱里的那些;已被删掉的不返回,不算错。重试停放的行用。
	ReadKeys(ctx context.Context, kind storepb.PlayerAuditKind, keys []RowKey) ([]Row, error)
	// Delete 按主键删掉这些行。删不存在的行不算错(重投之后另一个实例已经删过)。
	Delete(ctx context.Context, kind storepb.PlayerAuditKind, rows []Row) error
	// Release 放锁并归还连接;放不掉时丢掉这条物理连接,服务端随会话结束放锁。恰好调一次。
	Release()
}

// Producer 把一批行投到 kind 对应的 topic,返回与 rows 下标对齐的结果:nil = broker 全副本确认(acks=all)。
// 失败分两种,转发循环区别对待(设计 §7.4):
//   - 整次调用失败、没有逐行的结论(连不上 Kafka、拿不到元数据、调用超时):每一行的错误都包着 ErrProduceCallFailed。
//     转发循环整轮停下、退避,游标停在第一条没投成的行上;
//   - 这一行自己的失败(broker 拒收、发往的分区不可用、行太大):别的行照投,这一行停放、按退避单独重试。
//
// 生产实现是 KafkaProducer(kafka.go)。
type Producer interface {
	Produce(ctx context.Context, kind storepb.PlayerAuditKind, rows []Row) []error
}

// ErrProduceCallFailed 标记「整次投递调用失败,没有逐行的结论」,见 Producer。
var ErrProduceCallFailed = errors.New("audit outbox produce call failed as a whole")

// Options 是 New 的全部依赖。
type Options struct {
	// StorageIDs 返回要转发的存档库编号,每轮调一次(生产:proto_sql.StoreRegistry.RelayStorageIDs)。
	StorageIDs func() []uint32
	// Open 取一个存档库的发件箱(必要时按需打开这个库)。出错时本轮跳过这个库。
	Open func(ctx context.Context, storageID uint32) (Store, error)
	// Owns 判本副本负不负责一个单位(生产:workshard.Membership.Owns)。nil = 全部归本副本。
	Owns func(key string) bool
	// Relay 是维护排空的 RELAY 会话(internal/drain):每个单位处理之前 Enter,关闭之后不再开始新的单位,
	// 排空等在途的单位做完。nil = 不接排空(单测、工具)。
	Relay *drainproof.Session
	// Producer 投 Kafka。
	Producer Producer
	// Interval 是空闲时两轮之间的间隔。
	Interval time.Duration
	// Now、Jitter 为 nil 时用墙钟与 [0.5, 1) 的均匀随机系数。
	Now    func() time.Time
	Jitter func() float64
}

// Relay 是转发循环。用 New 构造。
type Relay struct {
	opts    Options
	now     func() time.Time
	jitter  func() float64
	units   map[unitID]*unitState
	paused  map[uint32]time.Time // 写者闸门冻结的库 → 暂停到这一刻
	backoff time.Duration
	// resume 是下一轮从本副本负责的单位清单里的第几个开始:一轮到点或中途停下时记下断点,下一轮接着做,
	// 清单靠后的单位不会因为前面的单位慢而一直轮不到。投递调用整体失败而停下时断点记在失败单位的后一个(resumeAfterStop):
	// 投不动的单位排到下一轮的最后,不挡住别的单位。清单变了取模,落到哪里都只是换个起点。
	resume int
	// failures 记各阶段连续失败的次数,只给日志节流用。
	failures map[string]int
	// parkedRows 是各单位停放表的行数合计,上限 maxParkedRows。只经 park / unpark / dropUnit 改。
	parkedRows int
	// parkFullReported:停放满额的 ERROR 已经打过;停放的行全部出表之后清掉,下次满额再打。
	parkFullReported bool
}

// New 构造转发循环。依赖缺失返回错误:装配错了宁可起不来,也不悄悄不投。
func New(opts Options) (*Relay, error) {
	switch {
	case opts.StorageIDs == nil:
		return nil, errors.New("auditoutbox: StorageIDs is nil")
	case opts.Open == nil:
		return nil, errors.New("auditoutbox: Open is nil")
	case opts.Producer == nil:
		return nil, errors.New("auditoutbox: Producer is nil")
	case opts.Interval <= 0:
		return nil, fmt.Errorf("auditoutbox: Interval must be positive, got %v", opts.Interval)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	jitter := opts.Jitter
	if jitter == nil {
		jitter = func() float64 { return 0.5 + rand.Float64()/2 }
	}
	return &Relay{
		opts:     opts,
		now:      now,
		jitter:   jitter,
		units:    map[unitID]*unitState{},
		paused:   map[uint32]time.Time{},
		failures: map[string]int{},
	}, nil
}

// Run 阻塞式地一轮接一轮转发,ctx 取消即返回。空闲时按 Interval 一拍;有单位一轮没投完就不等;
// Kafka 看起来整体不可用(PassResult.ProduceFailed)就退避。db_audit_outbox_relay_enabled 在 Run 期间报 1。
//
// 活性(db_audit_outbox_relay_last_run_unixtime,口径在 shared/looplive):起来时写一次;每一轮经 Round 跑,正常返回才写时刻;
// 一轮 panic 被兜住(safego_panic_total{point="db.audit_outbox_relay"}),按投递失败退避,循环接着跑;
// ctx 结束(停机)才删序列,删完立刻返回。
func (r *Relay) Run(ctx context.Context) {
	metrics.SetAuditOutboxRelayEnabled(true)
	defer metrics.SetAuditOutboxRelayEnabled(false)
	// 停放表只活在循环里:循环退出之后没有行在重试,不留旧值。
	defer metrics.SetAuditOutboxParkedRows(0)
	live := metrics.AuditOutboxRelayLive()
	live.Mark(time.Now())
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			live.Stop()
			return
		case <-timer.C:
		}
		// panic 的一轮不会给 result 赋值:按投递失败处理,退避之后再试,不在同一个坏行上空转。
		result := PassResult{ProduceFailed: true}
		live.Round(relayPoint, func() { result = r.Pass(ctx) })
		timer.Reset(r.delayAfter(result))
	}
}

// delayAfter 决定下一轮什么时候开始。
func (r *Relay) delayAfter(result PassResult) time.Duration {
	if result.ProduceFailed {
		r.backoff = min(max(r.backoff*2, backoffMin), backoffMax)
		// 几个副本同时撞上 Kafka 故障时不在同一刻一起重试。
		return time.Duration(float64(r.backoff) * r.jitter())
	}
	r.backoff = 0
	if result.More {
		return 0
	}
	return r.opts.Interval
}

// PassResult 是一轮的结局。
type PassResult struct {
	// More:有单位投满了本轮的批数还有剩,或这一轮到点(passBudget)还有单位、还有批没做,下一轮不等。
	More bool
	// ProduceFailed:Kafka 看起来整体不可用,之后退避。两种情形:
	//   - 有一次投递调用整体失败:本轮就此停下,下一轮从那个单位的后一个起(resumeAfterStop);
	//   - 本轮有行被逐行拒收、而一行都没投成:broker 逐行回了错误(比如整个集群 ISR 不足),本轮照常走完、被拒的行停放,
	//     但不接着一轮又一轮地重读重投。只有个别分区出故障时别的行照投(Forwarded > 0),不退避。
	ProduceFailed bool
	// Forwarded:本轮投出并删除的行数。
	Forwarded int
	// Rejected:本轮被 Kafka 逐行拒收的行数(新停放的、重试仍被拒的、停放满额而没停下的都算)。
	Rejected int
}

// Pass 把本副本负责的单位各转发一轮,至多做到 passBudget。只在 Run 的 goroutine(或单测)里调用。
func (r *Relay) Pass(ctx context.Context) PassResult {
	deadline := r.now().Add(passBudget)
	var result PassResult
	// oldest[i]:本轮在本副本负责的单位里看到的第 i 种记录最老的 created_ms;0 = 没看到。
	var oldest [kindCount]uint64
	storageIDs := r.opts.StorageIDs()
	r.forgetUnlisted(storageIDs)
	units := r.ownedUnits(storageIDs)
	metrics.SetAuditOutboxRelayUnits(len(units), len(storageIDs)*playerstore.AuditOutboxShards)
	begin := 0
	if len(units) > 0 {
		begin = r.resume % len(units)
	}
	r.resume = 0
	pass := passState{stores: map[uint32]Store{}, skipped: map[uint32]bool{}}
	for i := range units {
		at := (begin + i) % len(units)
		if ctx.Err() != nil {
			r.resume = at
			break
		}
		if !r.now().Before(deadline) {
			// 这一轮的时间用完:剩下的单位下一轮从这里接着做,不等下一拍。
			r.resume = at
			result.More = true
			break
		}
		outcome := r.relayOne(ctx, &pass, units[at], deadline, &oldest)
		result.More = result.More || outcome.more
		result.ProduceFailed = result.ProduceFailed || outcome.produceFailed
		result.Forwarded += outcome.forwarded
		result.Rejected += outcome.rejected
		if outcome.stopPass {
			r.resume = resumeAfterStop(at, outcome)
			break
		}
	}
	if result.Rejected > 0 && result.Forwarded == 0 {
		// 有行被逐行拒收、一行都没投成:多半是 Kafka 整体出了问题,只是 broker 逐行回了错误。按投递失败退避(见 PassResult)。
		result.ProduceFailed = true
	}
	r.foldParkedAges(&oldest)
	r.publishOldest(oldest)
	metrics.SetAuditOutboxParkedRows(r.parkedRows)
	return result
}

// resumeAfterStop 决定整轮停下之后下一轮从哪个单位起。
//
// 投递调用整体失败而停下的单位排到下一轮的最后:下一轮从它后面那个单位起,绕一圈最后才回到它。
// 停下整轮是为了 Kafka 整体不可用时不在每个单位上各撞一次投递超时;但整次调用失败也可能只是这个单位这一批的事 ——
// 比如一个分区挂起(不回错误、只是不应答),这一批恰好有发往它的行,整次调用就等到超时;别的单位的批可能一条都不发往它
// (快照一批只有 8 行)。若下一轮仍从它起,每一轮都在它身上停下,本副本负责的其余单位(别的片、别的存档库)就一直轮不到。
// 排到最后之后:Kafka 整体不可用时每轮照旧只撞一次超时(换个单位撞而已);只有个别单位投不动时,其余单位每轮都做得到,
// 投不动的那个每轮末尾再试一次,仍按投递失败退避。
// broker 回了逐行错误的(个别行被拒、发往的分区不可用)不停下整轮:那些行停放重试,别的行照投(forwardScanned)。
// 维护排空关了入口而停下的(没有投递失败)原地续:本 boot 不会再开始新的单位,从哪里起都一样。
func resumeAfterStop(at int, stopped outcome) int {
	if stopped.produceFailed {
		return at + 1
	}
	return at
}

// ownedUnits 列出本副本此刻负责的单位,按 (存档库, 片) 升序;不负责的单位的游标与停放表丢掉(再接手时从头扫)。
func (r *Relay) ownedUnits(storageIDs []uint32) []unitID {
	units := make([]unitID, 0, len(storageIDs)*playerstore.AuditOutboxShards)
	for _, storageID := range storageIDs {
		for shard := uint32(0); shard < playerstore.AuditOutboxShards; shard++ {
			id := unitID{storageID: storageID, shard: shard}
			if r.opts.Owns != nil && !r.opts.Owns(UnitKey(storageID, shard)) {
				r.dropUnit(id)
				continue
			}
			units = append(units, id)
		}
	}
	return units
}

// passState 是一轮之内按存档库记的状态:打开过的发件箱,和这一轮不再碰的库(打不开、读删失败、闸门冻结)。
type passState struct {
	stores  map[uint32]Store
	skipped map[uint32]bool
}

// unitID 是一个工作单位。
type unitID struct {
	storageID uint32
	shard     uint32
}

// unitState 是本副本对一个单位的游标与停放表(设计 §7.2、§7.4)。只在本副本负责这个单位期间保留;不负责了就丢,
// 再接手时从头扫:那时它可能被别的副本推进过,也可能还有别的副本留下的行(包括在这里停放过的行)。
type unitState struct {
	id unitID
	// scanFrom[i]:第 i 种记录从 created_ms >= scanFrom 开始读,永远不超过「现在 − 余量」。可以越过停放的行。
	scanFrom     [kindCount]uint64
	nextFullScan time.Time
	// parked[i]:第 i 种记录里被 Kafka 逐行拒收、等着单独重试的行。投成删掉、或重读时已不在发件箱里才出表。
	// 只经 Relay.park / Relay.unpark 增删(它们维护本副本的合计 Relay.parkedRows)。
	parked [kindCount]map[RowKey]parkedRow
}

// parkedRow 是一行停放中的记录的重试进度。
type parkedRow struct {
	failures int       // 被拒收的次数,停放那一次算 1
	retryAt  time.Time // 不早于这一刻再试
}

// idle:读到空,游标推到「现在 − 余量」。
func (u *unitState) idle(i int, now time.Time) {
	u.scanFrom[i] = max(u.scanFrom[i], visibleFloorMs(now))
}

// advance:created_ms 小于 createdMs 的行都处理过了(投成删掉,或停放了),游标推到 min(createdMs, 现在 − 余量)。
// 等于 createdMs 的行下一次照样读(同一笔存盘的记录 created_ms 相同,已删的读不到,停放的跳过)。
func (u *unitState) advance(i int, createdMs uint64, now time.Time) {
	u.scanFrom[i] = max(u.scanFrom[i], min(createdMs, visibleFloorMs(now)))
}

// visibleFloorMs 是「现在 − 余量」的毫秒数,不早于 0。
func visibleFloorMs(now time.Time) uint64 {
	ms := now.Add(-visibilityMargin).UnixMilli()
	if ms < 0 {
		return 0
	}
	return uint64(ms)
}

// isParked:这一行停放着,扫描时跳过,由 retryParked 按它自己的退避重试。
func (u *unitState) isParked(i int, key RowKey) bool {
	_, ok := u.parked[i][key]
	return ok
}

// parkedCount 是这个单位两种记录停放的行数合计。
func (u *unitState) parkedCount() int {
	n := 0
	for i := range u.parked {
		n += len(u.parked[i])
	}
	return n
}

// park 停放 u 的第 i 种记录里一行被拒收的记录;本副本的停放行已满 maxParkedRows 时返回 false,行不进表。
func (r *Relay) park(u *unitState, i int, key RowKey, now time.Time) bool {
	if u.isParked(i, key) {
		return true
	}
	if r.parkedRows >= maxParkedRows {
		return false
	}
	if u.parked[i] == nil {
		u.parked[i] = map[RowKey]parkedRow{}
	}
	u.parked[i][key] = parkedRow{failures: 1, retryAt: now.Add(parkedRetryDelay(1))}
	r.parkedRows++
	return true
}

// unpark 让一行出表(投成删掉了,或已经不在发件箱里)。本副本停放的行全部出表时打一行 INFO。
func (r *Relay) unpark(u *unitState, i int, key RowKey) {
	if !u.isParked(i, key) {
		return
	}
	delete(u.parked[i], key)
	r.parkedRows--
	if r.parkedRows == 0 {
		r.parkFullReported = false
		logx.Infof("[audit_outbox] All parked rows are forwarded or gone from the outbox")
	}
}

// dropUnit 丢掉一个单位的游标与停放表(本副本不再负责它,或它所在的库不在清单里了)。停放的行还在发件箱里,
// 接手的副本从头扫会重新读到。
func (r *Relay) dropUnit(id unitID) {
	u, ok := r.units[id]
	if !ok {
		return
	}
	r.parkedRows -= u.parkedCount()
	if r.parkedRows == 0 {
		r.parkFullReported = false
	}
	delete(r.units, id)
}

// rejectedAgain 记一次重试仍被拒收:按被拒次数退避。
func (u *unitState) rejectedAgain(i int, key RowKey, now time.Time) {
	p, ok := u.parked[i][key]
	if !ok {
		return
	}
	p.failures++
	p.retryAt = now.Add(parkedRetryDelay(p.failures))
	u.parked[i][key] = p
}

// dueParked 返回到了重试时刻的停放行,按主键序(先老后新),至多 limit 个。
func (u *unitState) dueParked(i int, now time.Time, limit int) []RowKey {
	var due []RowKey
	for key, p := range u.parked[i] {
		if !now.Before(p.retryAt) {
			due = append(due, key)
		}
	}
	slices.SortFunc(due, compareRowKey)
	if len(due) > limit {
		due = due[:limit]
	}
	return due
}

// hasDueParked:有停放行到了重试时刻。
func (u *unitState) hasDueParked(i int, now time.Time) bool {
	for _, p := range u.parked[i] {
		if !now.Before(p.retryAt) {
			return true
		}
	}
	return false
}

// oldestParkedMs 返回停放行里最老的 created_ms;没有停放行时 0。
func (u *unitState) oldestParkedMs(i int) uint64 {
	var oldest uint64
	for key := range u.parked[i] {
		if oldest == 0 || key.CreatedMs < oldest {
			oldest = key.CreatedMs
		}
	}
	return oldest
}

// parkedRetryDelay 是一行被拒收 failures 次之后到下一次重试的间隔:1 秒起翻倍,封顶 backoffMax(30 秒)。
// 分区恢复之后停放的行至多晚 30 秒投出;一直投不出去的坏行每 30 秒重读重投一次,代价只是这一行。
func parkedRetryDelay(failures int) time.Duration {
	delay := backoffMin
	for n := 1; n < failures && delay < backoffMax; n++ {
		delay *= 2
	}
	return min(delay, backoffMax)
}

// unit 取(或新建)一个单位的游标。新建的游标从 0 开始,即先全扫一次。
func (r *Relay) unit(id unitID, now time.Time) *unitState {
	if u, ok := r.units[id]; ok {
		return u
	}
	u := &unitState{id: id, nextFullScan: now.Add(fullScanEvery)}
	r.units[id] = u
	return u
}

// forgetUnlisted 丢掉不在库清单里的库的游标、停放表与暂停记录。
func (r *Relay) forgetUnlisted(storageIDs []uint32) {
	for id := range r.units {
		if !slices.Contains(storageIDs, id.storageID) {
			r.dropUnit(id)
		}
	}
	for storageID := range r.paused {
		if !slices.Contains(storageIDs, storageID) {
			delete(r.paused, storageID)
		}
	}
}

// outcome 是一个单位、一个库或一种记录这一轮的结局,逐层往上并。
type outcome struct {
	more          bool
	produceFailed bool
	forwarded     int
	rejected      int
	// stopStore:这个库这一轮不再往下做(读、删失败,或写者闸门冻结)。
	stopStore bool
	// stopPass:整轮停下(维护排空关了 RELAY 入口,或投递调用整体失败)。
	stopPass bool
}

func (o *outcome) merge(other outcome) {
	o.more = o.more || other.more
	o.produceFailed = o.produceFailed || other.produceFailed
	o.forwarded += other.forwarded
	o.rejected += other.rejected
	o.stopStore = o.stopStore || other.stopStore
	o.stopPass = o.stopPass || other.stopPass
}

// unitRun 是一个单位这一轮的进度。单位开始第一批之后,到 deadline 就不再开始它的下一批
// (两种记录、停放行的重试合起来算):一轮最多越过 passBudget 在途的一批,活性告警的阈值按这个算(见 passBudget)。
// 第一批不看 deadline:单位已经开始了(探测、取锁都做了),至少让它前进一批。
type unitRun struct {
	deadline time.Time
	batches  int
}

// startBatch 判这一批能不能开始;能就记上一批。
func (run *unitRun) startBatch(now time.Time) bool {
	if run.batches > 0 && !now.Before(run.deadline) {
		return false
	}
	run.batches++
	return true
}

// relayOne 把一个单位做一轮。所在的库这一轮已经停下(打不开、读删失败、闸门冻结暂停中)就跳过;
// 库只在本副本负责它的某一片、这一轮第一次轮到时才打开:不负责的库不占连接池。
func (r *Relay) relayOne(ctx context.Context, pass *passState, id unitID, deadline time.Time, oldest *[kindCount]uint64) outcome {
	if pass.skipped[id.storageID] {
		return outcome{}
	}
	if until, ok := r.paused[id.storageID]; ok {
		if r.now().Before(until) {
			pass.skipped[id.storageID] = true
			return outcome{}
		}
		delete(r.paused, id.storageID)
	}
	store, opened := pass.stores[id.storageID]
	if !opened {
		var err error
		if store, err = r.opts.Open(ctx, id.storageID); err != nil {
			r.fail(metrics.AuditRelayStageRead, id.storageID, err)
			pass.skipped[id.storageID] = true
			return outcome{}
		}
		pass.stores[id.storageID] = store
	}
	result := r.relayUnit(ctx, store, r.unit(id, r.now()), deadline, oldest)
	if result.stopStore {
		pass.skipped[id.storageID] = true
	}
	return result
}

// relayUnit 把一个单位做一轮:探测 → 取锁 → 每种有活的记录先重试到时候的停放行、再从游标往后读、投、删;
// 开始第一批之后,到 deadline 不再开始新的一批。
func (r *Relay) relayUnit(ctx context.Context, store Store, u *unitState, deadline time.Time, oldest *[kindCount]uint64) outcome {
	if r.opts.Relay != nil {
		finish, err := r.opts.Relay.Enter()
		if err != nil {
			// 维护排空关了 RELAY 入口:本 boot 不再开始新的单位。已经投出、还没删的行留给接手的 boot 重投,由消费端去重。
			return outcome{stopPass: true}
		}
		defer finish()
		defer func() {
			// 同 assetop:半路 panic 说不清写到哪一步,排空不能把这个 boot 当成干净收尾。
			if recovered := recover(); recovered != nil {
				r.opts.Relay.Hold()
				panic(recovered)
			}
		}()
	}
	now := r.now()
	if !now.Before(u.nextFullScan) {
		u.scanFrom = [kindCount]uint64{}
		u.nextFullScan = now.Add(fullScanEvery)
	}

	// 1. 探测:不加锁,每种记录只读游标之后最老的一行的 created_ms(不读 payload)。停放的行到了重试时刻也算有活。
	var due [kindCount]bool
	anyDue := false
	for i, kind := range relayKinds {
		probeCtx, cancel := context.WithTimeout(ctx, statementTimeout)
		createdMs, found, err := store.Oldest(probeCtx, u.id.shard, kind, u.scanFrom[i])
		cancel()
		if err != nil {
			return r.storeFailure(metrics.AuditRelayStageRead, u.id.storageID, err)
		}
		if found {
			if oldest[i] == 0 || createdMs < oldest[i] {
				oldest[i] = createdMs
			}
		} else {
			u.idle(i, now)
		}
		if found || u.hasDueParked(i, now) {
			due[i], anyDue = true, true
		}
	}
	r.recovered(metrics.AuditRelayStageRead)
	if !anyDue {
		return outcome{}
	}

	// 2. 互斥:拿不到 = 另一个实例正在投这一片(分工表变化的窗口里会出现),这一轮让给它。
	lockCtx, cancel := context.WithTimeout(ctx, statementTimeout)
	lock, held, err := store.LockUnit(lockCtx, u.id.shard)
	cancel()
	if err != nil {
		return r.storeFailure(metrics.AuditRelayStageRead, u.id.storageID, err)
	}
	if !held {
		return outcome{}
	}
	defer lock.Release()

	// 3. 每种有活的记录:先重试到时候的停放行,再读一批 → 投 → 只删投成的、停放逐行被拒的。
	run := unitRun{deadline: deadline}
	var result outcome
	for i, kind := range relayKinds {
		if !due[i] {
			continue
		}
		result.merge(r.forwardKind(ctx, lock, u, i, kind, &run))
		if result.stopStore || result.stopPass {
			break
		}
	}
	return result
}

// forwardKind 把一个单位的一种记录做一轮(持锁调用):先重试到时候的停放行(retryParked),再从游标往后扫(scanKind)。
func (r *Relay) forwardKind(ctx context.Context, lock UnitLock, u *unitState, i int, kind storepb.PlayerAuditKind, run *unitRun) outcome {
	result := r.retryParked(ctx, lock, u, i, kind, run)
	if result.stopStore || result.stopPass {
		return result
	}
	result.merge(r.scanKind(ctx, lock, u, i, kind, run))
	return result
}

// retryParked 重投到了重试时刻的停放行,一种记录一轮至多一批(设计 §7.4)。
//   - 投成:删掉、出表;重读时已不在发件箱里(分工切换的窗口里别的副本投过):出表;
//   - 仍被逐行拒收:按被拒次数退避,留在表里。这是意料之中的(发往的分区多半还没恢复),不退避整轮、不挡后面的扫描;
//   - 投递调用整体失败(Kafka 不可用):这些行的重试时刻不变,下一轮仍先重试它们;整轮停下、退避。
func (r *Relay) retryParked(ctx context.Context, lock UnitLock, u *unitState, i int, kind storepb.PlayerAuditKind, run *unitRun) outcome {
	keys := u.dueParked(i, r.now(), batchSize(kind))
	if len(keys) == 0 {
		return outcome{}
	}
	if !run.startBatch(r.now()) {
		return outcome{more: true}
	}
	readCtx, cancel := context.WithTimeout(ctx, statementTimeout)
	rows, err := lock.ReadKeys(readCtx, kind, keys)
	cancel()
	if err != nil {
		return r.storeFailure(metrics.AuditRelayStageRead, u.id.storageID, err)
	}
	var result outcome
	var verdict batchVerdict
	if len(rows) > 0 {
		verdict = r.produce(ctx, kind, rows)
		deleted, ok := r.deleteAcked(ctx, lock, u, kind, verdict.acked)
		result.merge(deleted)
		if !ok {
			// 投出去了、没删掉:停放表不动,到时候再投一次,消费端去重。
			return result
		}
	}
	// 出表:投成删掉的,和重读时已不在发件箱里的。没投成的留着。
	notAcked := verdict.notAcked()
	for _, key := range keys {
		if !notAcked[key] {
			r.unpark(u, i, key)
		}
	}
	if len(verdict.unsettled) > 0 {
		r.fail(metrics.AuditRelayStageProduce, u.id.storageID, verdict.describe(kind))
		result.produceFailed, result.stopPass = true, true
		return result
	}
	if len(rows) > 0 {
		r.recovered(metrics.AuditRelayStageProduce)
	}
	if len(verdict.rejected) > 0 {
		metrics.CountAuditOutboxRelayError(metrics.AuditRelayStageProduce)
		result.rejected = len(verdict.rejected)
		now := r.now()
		for _, row := range verdict.rejected {
			u.rejectedAgain(i, row.Key(), now)
		}
	}
	// 这一批装不下的停放行也到了时候:下一轮不等。
	result.more = result.more || u.hasDueParked(i, r.now())
	return result
}

// scanKind 从游标往后读、投、删一种记录,至多 maxBatchesPerUnit 批;单位开始第一批之后到 deadline 不再开始新的一批。
// 一轮之内按主键接着上一批往后读(第一批从游标读),停放的行跳过、不再交给 Kafka。游标(跨轮保留)这样推:
//   - 一批里每一行都投成删掉或停放了:推到这一批最后一行的 created_ms(不超过「现在 − 余量」);
//     读到空或读到的一批不满(后面暂时没有可见的行):推到「现在 − 余量」,与停放的行无关;
//   - 投递调用整体失败(Kafka 不可用):停在第一条没投成的行上,整轮停下、退避;
//   - 逐行被拒而停放表满了:停在第一条停不下的行上,这一单位这种记录这一轮到此为止(退回排头阻塞)。
func (r *Relay) scanKind(ctx context.Context, lock UnitLock, u *unitState, i int, kind storepb.PlayerAuditKind, run *unitRun) outcome {
	var result outcome
	limit := batchSize(kind)
	var after *RowKey // nil:这一轮的第一批,从游标读
	for batch := 0; batch < maxBatchesPerUnit; batch++ {
		if !run.startBatch(r.now()) {
			// 这一轮的时间用完:剩下的行下一轮接着投(游标已推到上一批之后),不等下一拍。
			result.more = true
			return result
		}
		rows, err := readBatch(ctx, lock, kind, u.scanFrom[i], after, limit)
		if err != nil {
			result.merge(r.storeFailure(metrics.AuditRelayStageRead, u.id.storageID, err))
			return result
		}
		if len(rows) == 0 {
			u.idle(i, r.now())
			return result
		}
		forwarded, stop := r.forwardScanned(ctx, lock, u, i, kind, rows)
		result.merge(forwarded)
		if stop {
			return result
		}
		last := rows[len(rows)-1].Key()
		u.advance(i, last.CreatedMs, r.now())
		if len(rows) < limit {
			// 后面暂时没有可见的行了:同读到空。不这样的话,一片里最新的那行恰好停放着时,游标会一直停在它上面,
			// 每轮都为它取锁、重读。
			u.idle(i, r.now())
			return result
		}
		after = &last
	}
	// 扫满了本轮的批数还有剩。
	result.more = true
	return result
}

// readBatch 读扫描的下一批:一轮的第一批从游标读(created_ms >= from),之后接着上一批最后一行往后读。
func readBatch(ctx context.Context, lock UnitLock, kind storepb.PlayerAuditKind, from uint64, after *RowKey, limit int) ([]Row, error) {
	readCtx, cancel := context.WithTimeout(ctx, statementTimeout)
	defer cancel()
	if after == nil {
		return lock.Read(readCtx, kind, from, limit)
	}
	return lock.ReadAfter(readCtx, kind, *after, limit)
}

// forwardScanned 把扫描读到的一批里没停放的行投出去:投成的删掉,逐行被拒的停放。
// stop = 这一单位这种记录这一轮到此为止(删除失败、投递调用整体失败、停放表满),游标已按情形放好;
// 否则由调用方把游标推到这一批之后。
func (r *Relay) forwardScanned(ctx context.Context, lock UnitLock, u *unitState, i int, kind storepb.PlayerAuditKind, rows []Row) (outcome, bool) {
	fresh := make([]Row, 0, len(rows))
	for _, row := range rows {
		if !u.isParked(i, row.Key()) {
			fresh = append(fresh, row)
		}
	}
	if len(fresh) == 0 {
		return outcome{}, false
	}
	verdict := r.produce(ctx, kind, fresh)
	result, deleted := r.deleteAcked(ctx, lock, u, kind, verdict.acked)
	if !deleted {
		// 投出去了、没删掉:行留着,下一轮重投,消费端去重。游标不动。
		return result, true
	}
	now := r.now()
	if len(verdict.unsettled) > 0 {
		// 投递调用整体失败:多半是 Kafka 不可用,整轮停下退避,不在每个单位上各撞一次超时。
		// 游标停在第一条没投成的行上,它和它之后的行下一轮再投;这一批里逐行被拒的也不停放,下一轮重读时再判。
		u.advance(i, verdict.firstUnacked.CreatedMs, now)
		r.fail(metrics.AuditRelayStageProduce, u.id.storageID, verdict.describe(kind))
		result.produceFailed, result.stopPass = true, true
		return result, true
	}
	r.recovered(metrics.AuditRelayStageProduce)
	if len(verdict.rejected) == 0 {
		return result, false
	}
	// 逐行被拒(多半是发往的分区不可用,或 broker 拒收这一行):停放,别的行照投,游标越过它们。
	metrics.CountAuditOutboxRelayError(metrics.AuditRelayStageProduce)
	result.rejected = len(verdict.rejected)
	wasEmpty := r.parkedRows == 0
	for _, row := range verdict.rejected {
		if r.park(u, i, row.Key(), now) {
			continue
		}
		// 本副本的停放行满了:游标停在这一行上,它和它之后没投成的行下一轮重读再判;这个单位这种记录这一轮到此为止。
		u.advance(i, row.CreatedMs, now)
		r.reportParkFull(u, kind, verdict.firstErr)
		return result, true
	}
	if wasEmpty {
		// 本副本从没有停放到有停放时打一次;全部出表时 unpark 打 INFO。中间的数量看 db_audit_outbox_parked_rows。
		logx.Errorf("[audit_outbox] Kafka rejected %d %s row(s) of storage %d shard %d one by one; parking rejected rows for retry with backoff "+
			"while the other rows keep flowing: %v",
			len(verdict.rejected), playerstore.AuditKindName(kind), u.id.storageID, u.id.shard, verdict.firstErr)
	}
	return result, false
}

// reportParkFull 在本副本的停放行满额、扫描退回排头阻塞时打 ERROR;一段满额只打一次,停放的行全部出表之后再满再打。
func (r *Relay) reportParkFull(u *unitState, kind storepb.PlayerAuditKind, err error) {
	if r.parkFullReported {
		return
	}
	r.parkFullReported = true
	logx.Errorf("[audit_outbox] %d rows are parked on this replica already; scans stop at the next rejected row "+
		"(first: %s rows of storage %d shard %d) until parked rows are forwarded: %v",
		maxParkedRows, playerstore.AuditKindName(kind), u.id.storageID, u.id.shard, err)
}

// produce 投一批,按逐行结果分成投成、逐行被拒、没有结论三类。
func (r *Relay) produce(ctx context.Context, kind storepb.PlayerAuditKind, rows []Row) batchVerdict {
	produceCtx, cancel := context.WithTimeout(ctx, produceTimeout)
	errs := r.opts.Producer.Produce(produceCtx, kind, rows)
	cancel()
	return judgeBatch(rows, errs)
}

// deleteAcked 按主键删掉投成的行。删不掉时返回 false 与这个库这一轮停下的结局:行留着,下一轮重投,消费端去重。
func (r *Relay) deleteAcked(ctx context.Context, lock UnitLock, u *unitState, kind storepb.PlayerAuditKind, acked []Row) (outcome, bool) {
	if len(acked) == 0 {
		return outcome{}, true
	}
	deleteCtx, cancel := context.WithTimeout(ctx, statementTimeout)
	err := lock.Delete(deleteCtx, kind, acked)
	cancel()
	if err != nil {
		return r.storeFailure(metrics.AuditRelayStageDelete, u.id.storageID, err), false
	}
	r.recovered(metrics.AuditRelayStageDelete)
	metrics.ObserveAuditOutboxForwarded(playerstore.AuditKindName(kind), len(acked))
	return outcome{forwarded: len(acked)}, true
}

// batchVerdict 是投一批的逐行结局。
type batchVerdict struct {
	acked     []Row // broker 全副本确认
	rejected  []Row // 这一行自己没投成(broker 拒收、发往的分区不可用、行太大):停放,别的行不受影响
	unsettled []Row // 整次调用失败(ErrProduceCallFailed),没有逐行的结论
	// firstUnacked、firstErr:按批内顺序第一条没投成的行与它的错误。
	firstUnacked Row
	firstErr     error
}

// judgeBatch 按 Producer 的约定把逐行结果分类。
func judgeBatch(rows []Row, errs []error) batchVerdict {
	var v batchVerdict
	for j, row := range rows {
		err := rowResult(errs, j)
		switch {
		case err == nil:
			v.acked = append(v.acked, row)
			continue
		case errors.Is(err, ErrProduceCallFailed):
			v.unsettled = append(v.unsettled, row)
		default:
			v.rejected = append(v.rejected, row)
		}
		if v.firstErr == nil {
			v.firstUnacked, v.firstErr = row, err
		}
	}
	return v
}

// rowResult 是第 j 行的结果;生产者少回了结果(违反 Producer 的约定)按整次调用失败算。
func rowResult(errs []error, j int) error {
	if j < len(errs) {
		return errs[j]
	}
	return fmt.Errorf("%w: producer returned no result for this row", ErrProduceCallFailed)
}

// notAcked 是没投成的行(逐行被拒与没有结论)的主键集合。
func (v batchVerdict) notAcked() map[RowKey]bool {
	keys := make(map[RowKey]bool, len(v.rejected)+len(v.unsettled))
	for _, row := range v.rejected {
		keys[row.Key()] = true
	}
	for _, row := range v.unsettled {
		keys[row.Key()] = true
	}
	return keys
}

// describe 说明这一批没投成的部分,给日志。
func (v batchVerdict) describe(kind storepb.PlayerAuditKind) error {
	total := len(v.acked) + len(v.rejected) + len(v.unsettled)
	return fmt.Errorf("%d of %d %s row(s) not acknowledged: %w", total-len(v.acked), total, playerstore.AuditKindName(kind), v.firstErr)
}

// storeFailure 处理一次读、删失败:写者闸门冻结时这个库暂停一会儿(不算错误),其余计数、打日志。都停下这个库这一轮。
func (r *Relay) storeFailure(stage string, storageID uint32, err error) outcome {
	if authoritysql.IsWriterFrozen(err) {
		// 搬库切换窗口:这次确定没写。行都还在,窗口过了接着投。
		r.paused[storageID] = r.now().Add(frozenPause)
		logx.Infof("[audit_outbox] Writer gate of storage %d is frozen during relay %s; pausing this storage for %v", storageID, stage, frozenPause)
		return outcome{stopStore: true}
	}
	r.fail(stage, storageID, err)
	return outcome{stopStore: true}
}

// fail 计一次失败;连续失败时第一次和此后每 failureLogEvery 次打 ERROR。日志不带玩家数据。
func (r *Relay) fail(stage string, storageID uint32, err error) {
	metrics.CountAuditOutboxRelayError(stage)
	n := r.failures[stage] + 1
	r.failures[stage] = n
	if n == 1 || n%failureLogEvery == 0 {
		logx.Errorf("[audit_outbox] Relay %s failed on storage %d (consecutive=%d); the rows stay in the outbox and are retried: %v",
			stage, storageID, n, err)
	}
}

// recovered 在一个阶段连续失败之后第一次成功时打一行 INFO。
func (r *Relay) recovered(stage string) {
	if n := r.failures[stage]; n > 0 {
		logx.Infof("[audit_outbox] Relay %s recovered after %d consecutive failure(s)", stage, n)
		delete(r.failures, stage)
	}
}

// foldParkedAges 把本副本负责的各单位停放行的 created_ms 并进 oldest:停放的行还没投出去,积压年龄要算上它们,
// 游标越过了它们、探测看不见,告警也照样看得见。这一轮没轮到的单位也算(停放表在内存里,不用读库)。
func (r *Relay) foldParkedAges(oldest *[kindCount]uint64) {
	for _, u := range r.units {
		for i := range relayKinds {
			if ms := u.oldestParkedMs(i); ms != 0 && (oldest[i] == 0 || ms < oldest[i]) {
				oldest[i] = ms
			}
		}
	}
}

// publishOldest 把本轮看到的最老未投记录的年龄报给 db_audit_outbox_oldest_pending_age_seconds。
func (r *Relay) publishOldest(oldest [kindCount]uint64) {
	nowMs := r.now().UnixMilli()
	for i, kind := range relayKinds {
		age := 0.0
		if oldest[i] != 0 && nowMs > int64(oldest[i]) {
			age = float64(nowMs-int64(oldest[i])) / 1000
		}
		metrics.SetAuditOutboxOldestPendingAge(playerstore.AuditKindName(kind), age)
	}
}
