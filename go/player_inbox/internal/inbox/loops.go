package inbox

import (
	"context"
	"errors"
	"shared/drainproof"
	"sync"
	"time"

	"player_inbox/internal/metrics"

	inboxpb "proto/player_inbox"
	"shared/authoritysql"
	"shared/dbguard"
	"shared/safego"

	"github.com/zeromicro/go-zero/core/logx"
)

// 后台循环(设计 §6.3、§9.1、§9.4、§10):提醒补发、好友赠礼退款补投与撤回、扫描型 gauge、终态载荷置空。
// 终态行是永久收据,不删(设计 §9.1);原来空转的清理循环、SweepTerminal 与它的两个配置项 2026-11-12 删除
// (数据覆写审计 r2-doc#2)。过了保留期只把终态行的载荷置空(payloadClearRound,2026-12-09),收据照留。
//
// 补发、退款补投、撤回、扫描型 gauge **只在领导者上跑**:领导者由 go/shared/leader 选举(控制集群 Redis 上的
// player_inbox:maintenance:leader)。它们的活只随异常增长(正常时近乎为零),单领导者加快速接任就够。
//   - 补发的每一步都是 next_seq CAS,重叠执行最多多发一次提醒。
//   - 退款补投每笔都按礼单号幂等入箱,落定是带 issued_at_ms 条件的单行写,换届前后两个副本重叠执行也只退一次。
//     每片每轮最多 giftRefundPerShardLimit 笔,吞吐上限 64 × 100 笔 / NotifyInterval,远高于被拒赠礼的量;
//     真要扩时照终态载荷置空按 HRW 分片归属分给每个副本即可,行已按送礼方分片,不用改表。
//   - 撤回(gift_ledger.go)同理:按礼单号幂等入箱,落定带撤回请求号与签发时刻条件;量只随渠道拒付增长,正常为零。
//   - gauge 只由领导者产出,卸任时归零,避免 max() 聚合里留着卸任副本的旧值。
//
// 终态载荷置空**按分片分给每个 stable 副本**(docs/design/no-single-node-horizontal-scaling-20261001.md §9):
// 它的活随业务量增长,只在领导者上跑时加副本扩不了吞吐。每个副本只清自己负责的分片(Ownership,
// HRW 归属见 internal/shardowner),各有一份每轮预算。成员表短暂不一致时两个副本可能同时清同一片、或一片这一轮没人清,
// 都不影响结果。
//
// 存档回退不在这里扫:换归属后头一次拉取时当场核对(checksCursorBehind)。
//
// 关停(设计 §10):先取消循环与选举,有界等待它们退出,再由装配层关连接池 —— Run 返回即全部轮次已结束。

// LoopConfig 是后台循环参数(来自 config.PlayerInboxConf)。
type LoopConfig struct {
	NotifyInterval time.Duration
	GaugeInterval  time.Duration
	// TerminalPayloadRetention 为 0 = 不置空;否则终结满这么久的终态行载荷置空(payloadClearRound)。
	TerminalPayloadRetention time.Duration
}

// 每轮的工作量上限。
const (
	// notifyPerShardLimit:补发每个分片每轮最多 100 条(设计 §6.3)。
	notifyPerShardLimit = 100
	// notifyGrace:补发只扫 notify_due_ms ≤ now − 5s 的行,不与请求内那次提醒抢(设计 §6.3)。
	notifyGrace = 5 * time.Second
	// notifyOverdue:提醒积压超过 5 分钟计入 player_inbox_notify_backlog(设计 §9.4 warning)。
	notifyOverdue = 5 * time.Minute
	// deliveredStaleAfter:最后一次投递早于 now − 24h 的已投递未确认行算陈旧(评审 M4):不进 delivered_unacked /
	// delivered_unacked_oldest_seconds / max_delivery_count(告警口径),只进 info 级的 delivered_unacked_stale。
	// 典型来源是 GM 处置后紧接着封号踢下线:实体销毁时 ackQueue 跟着丢,玩家不再上线,这一行就永远已投递未确认。
	// 取 24h:「卡住」告警(> 1h 持续 10 分钟)仍有约 23 小时可见;玩家一天内回来,落地 Fetch 会再投递、刷新它。
	deliveredStaleAfter = 24 * time.Hour
	// roundBudgetCap:单轮的整体上限,避免一轮拖到下一轮之后。关停或丢失领导权时不再起新的一轮,在跑的那一轮跑完或用完预算为止(every)。
	roundBudgetCap = 2 * time.Minute

	// 终态载荷置空(payloadClearRound):终态行按 updated_ms 单调越过保留期,10 分钟一轮跟得上。
	payloadClearInterval = 10 * time.Minute
	// payloadClearWindow:一条 UPDATE 只碰 updated_ms 落在一天之内的行,单条语句的扫描量只看一天的终结量,与历史总长无关。
	payloadClearWindow = 24 * time.Hour
	// payloadClearBatch:一条 UPDATE 至多改 500 行(载荷 ≤ 16 KiB,一条 ≤ 8 MiB 改动)。
	payloadClearBatch = 500
	// payloadClearStatementsPerShard:每片每轮至多 100 条 UPDATE。进程刚起时游标从最早的终态行重走(已置空的行只读不改),
	// 一年历史约 365 窗,几轮就追上。
	payloadClearStatementsPerShard = 100
	// payloadClearStatementBudget:离轮次截止不足 30 秒就不再发新语句 —— 一条被轮次超时截断的 UPDATE 结局未知,
	// 要打 HOLD 拦住排空证明;不发就没有截断。
	payloadClearStatementBudget = 30 * time.Second
	// payloadClearDBLabel:dbguard 保留期指标的库名标签(置空量计在 db_retention_deleted{db, table},单位 payloads)。
	payloadClearDBLabel = "mmorpg_player_inbox"
)

// Campaign 是「竞选领导者并在任期内运行 whileLeader」的函数形状,生产为 (*leader.Elector).Run。
// 抽成函数让「只在领导者上执行」可单测:假实现可以从不授予领导权。
type Campaign func(ctx context.Context, whileLeader func(ctx context.Context))

// MaintenanceStore 是后台循环需要的存储能力(*Store 实现它;单测注入假实现)。
type MaintenanceStore interface {
	DueNotifications(ctx context.Context, shard uint32, dueBeforeMs uint64, limit int) ([]NotifyDue, error)
	// ResendNotify 补发一条;ctx 是本轮的 ctx,单次提醒的预算由实现自己加(没落定时的推迟不能被提醒耗尽的预算拖累)。
	ResendNotify(ctx context.Context, d NotifyDue) NotifyResult
	ScanGauges(ctx context.Context, nowMs uint64, cut GaugeCutoffs) (metrics.ScanGauges, error)
	// DueGiftRefunds / RelayGiftRefund 是好友赠礼退款发件表的补投(gift_refund.go)。
	// RelayGiftRefund 自己落定这一行(删、推迟或换签发时刻),回 gift_refund_relay_total 的 result。
	DueGiftRefunds(ctx context.Context, shard uint32, nowMs uint64, limit int) ([]*inboxpb.PlayerInboxGiftRefundRow, error)
	RelayGiftRefund(ctx context.Context, row *inboxpb.PlayerInboxGiftRefundRow) string
	// DueGiftRevokes / RelayGiftRevoke 是渠道拒付之后的好友赠礼撤回(gift_ledger.go)。
	// RelayGiftRevoke 自己落定这一行(落定、推迟或换签发时刻),回 gift_revoke_relay_total 的 result。
	DueGiftRevokes(ctx context.Context, shard uint32, nowMs uint64, limit int) ([]*inboxpb.PlayerInboxGiftLedgerRow, error)
	RelayGiftRevoke(ctx context.Context, row *inboxpb.PlayerInboxGiftLedgerRow) string
	// OldestTerminalUpdatedMs / ClearTerminalPayloads 是终态载荷置空(store_maintenance.go)。
	OldestTerminalUpdatedMs(ctx context.Context, shard uint32) (oldest uint64, found bool, err error)
	ClearTerminalPayloads(ctx context.Context, shard uint32, fromMs, toMs uint64, limit int) (int64, error)
}

// ShardOwnership 给出本副本此刻负责的分片(升序,值在 [0, 64) 内),终态载荷置空按它分工。ready 为 false:
// 成员表还没同步好,或本进程还没注册,本轮不置空。生产为 *shardowner.Tracker。
type ShardOwnership interface {
	OwnedShards() (shards []uint32, ready bool)
}

// Loops 持有后台循环的依赖。构造后只读。
type Loops struct {
	// 启动前显式绑定;通知与终态载荷置空承接历史工作,归 RELAY。后台循环里没有 SOURCE 类的写。
	RelayAdmission *drainproof.Session
	// CapacityGuard 可选：仅在维护领导者任期内每小时巡检一次 information_schema 容量与行宽预算（只读告警，不删数据）。
	CapacityGuard *dbguard.Guard
	// Ownership 在 Run 之前绑定,终态载荷置空按它分工。nil = 本副本负责全部分片,只用于单副本部署与单测;
	// 多副本部署时必须绑定,否则每个副本都会置空全部分片(幂等,结果不错,但读写量随副本数翻倍)。
	Ownership ShardOwnership
	store     MaintenanceStore
	cfg       LoopConfig
	campaign  Campaign
	now       func() time.Time
}

// NewLoops 校验参数并构造。now 为 nil 时取 time.Now。
func NewLoops(store MaintenanceStore, cfg LoopConfig, campaign Campaign, now func() time.Time) (*Loops, error) {
	if store == nil || campaign == nil {
		return nil, errors.New("inbox: NewLoops requires store and campaign")
	}
	if now == nil {
		now = time.Now
	}
	if cfg.NotifyInterval <= 0 || cfg.GaugeInterval <= 0 || cfg.TerminalPayloadRetention < 0 {
		return nil, errors.New("inbox: loop intervals must be positive (terminal payload retention may be 0 = disabled)")
	}
	return &Loops{store: store, cfg: cfg, campaign: campaign, now: now}, nil
}

// Run 阻塞运行直到 ctx 结束:终态载荷置空在每个副本上按分片归属跑(不看领导权);候选者循环当选后起补发、退款补投、撤回与
// gauge 几个循环,丢失领导权即等它们退出。ctx 结束后等全部轮次退出才返回。
func (l *Loops) Run(ctx context.Context) {
	// 当没当选都登记:没有领导者时扫描型 gauge 没人算,也要报。容得下连着四轮没扫成,每轮按间隔加最长的一轮算。
	metrics.ScanGaugesReading.Expect(5 * (l.cfg.GaugeInterval + min(l.cfg.GaugeInterval, roundBudgetCap)))
	var wg sync.WaitGroup
	if l.cfg.TerminalPayloadRetention > 0 {
		logx.Infof("[player_inbox] Terminal payloads are cleared %v after finalization, every %v (only the shards this replica owns)",
			l.cfg.TerminalPayloadRetention, payloadClearInterval)
		cursors := &payloadClearCursors{} // 只由置空这一个 goroutine 读写
		every(ctx, &wg, "player_inbox.terminal_payload_clear", payloadClearInterval,
			func(rctx context.Context) { l.payloadClearRound(rctx, cursors) })
	}
	l.campaign(ctx, l.whileLeader)
	wg.Wait()
	if l.cfg.TerminalPayloadRetention > 0 {
		metrics.SetPayloadClearOwnedShards(0) // 循环停了,不再负责任何分片
	}
}

// TableBudgets 返回 mmorpg_player_inbox 各业务表的只读容量巡检预算（广度+深度双监控）。
func TableBudgets() []dbguard.TableBudget {
	return []dbguard.TableBudget{
		{Table: streamTable, MaxRows: 5_000_000, MaxBytes: 2 << 30, MaxAvgRowBytes: 2048},
		{Table: itemTable, MaxRows: 50_000_000, MaxBytes: 40 << 30, MaxAvgRowBytes: 8192},
		{Table: auditTable, MaxRows: 50_000_000, MaxBytes: 20 << 30, MaxAvgRowBytes: 4096},
		// 退款发件表只装还没投进送礼方收件箱的退款,正常时近乎为空;行数上来说明退款循环卡住了。
		{Table: giftRefundTable, MaxRows: 1_000_000, MaxBytes: 1 << 30, MaxAvgRowBytes: 1024},
		// 赠礼台账每张付费赠礼一行、长期保留(撤回要按送礼方找礼单),随赠礼量线性增长;行很窄。
		{Table: giftLedgerTable, MaxRows: 50_000_000, MaxBytes: 20 << 30, MaxAvgRowBytes: 1024},
	}
}

// whileLeader 在任期内跑补发、gauge;lctx 取消(丢锁 / 关停)后等它们全部退出再返回,
// 这样选主器释放锁、装配层关库时不会有在途轮次。
func (l *Loops) whileLeader(lctx context.Context) {
	logx.Info("[player_inbox] Maintenance leader acquired: notify resend / gift refund relay / gift revoke relay / gauges run on this replica")
	var wg sync.WaitGroup
	every(lctx, &wg, "player_inbox.notify_resend", l.cfg.NotifyInterval, l.notifyRound)
	// 退款补投和提醒补发同节拍:都是领导者上补投积压,活只随异常增长。
	every(lctx, &wg, "player_inbox.gift_refund_relay", l.cfg.NotifyInterval, l.giftRefundRound)
	every(lctx, &wg, "player_inbox.gift_revoke_relay", l.cfg.NotifyInterval, l.giftRevokeRound)
	every(lctx, &wg, "player_inbox.gauges", l.cfg.GaugeInterval, l.gaugeRound)
	if l.CapacityGuard != nil {
		every(lctx, &wg, "player_inbox.db_capacity_guard", time.Hour, func(rctx context.Context) {
			l.CapacityGuard.Check(rctx)
		})
	}
	<-lctx.Done()
	wg.Wait()
	metrics.ResetScanGauges()
	logx.Info("[player_inbox] Maintenance leader released; loops stopped")
}

// every 起一个可等待的定时循环:先等一个间隔再跑第一轮(启动风暴期不抢库),之后每个节拍一轮,一轮拖长了就跳过错过的节拍。
// 每一轮各自 recover 并记活性(metrics.LoopLive),预算 min(interval, roundBudgetCap);ctx 取消即退出;wg 在 goroutine 退出时 Done。
func every(ctx context.Context, wg *sync.WaitGroup, point string, interval time.Duration, round func(context.Context)) {
	wg.Add(1)
	safego.Go(point, func() {
		defer wg.Done()
		live := metrics.LoopLive.For(point)
		live.Mark(time.Now())
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				live.Stop()
				return
			case <-ticker.C:
				live.Round(point, func() {
					roundCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(interval, roundBudgetCap))
					defer cancel()
					round(roundCtx)
				})
			}
		}
	})
}

// ownedShards 返回本副本此刻负责的分片。没有绑定 Ownership 时负责全部 64 片。
func (l *Loops) ownedShards() ([]uint32, bool) {
	if l.Ownership != nil {
		return l.Ownership.OwnedShards()
	}
	all := make([]uint32, ShardCount)
	for i := range all {
		all[i] = uint32(i)
	}
	return all, true
}

// payloadClearCursors 记每一片清到了哪儿:游标之下(updated_ms < 游标)的终态行载荷都已置空,0 = 还没定起点。
// 一片改归别的副本后游标照留:游标之下的行已清过,再归回来时接着清,不必重走。next 是下一轮起跑的位置,
// 每轮前移一片,预算不够清完全部负责的分片时各片轮流排头,不会总饿着排在后面的分片。
// 只由置空 goroutine 读写(every 串行跑各轮),不加锁。
type payloadClearCursors struct {
	byShard [ShardCount]uint64
	next    int
}

// payloadClearRound 把本副本负责的各分片里终结满保留期的终态行载荷置空(ClearTerminalPayloads)。
// 每片从游标起按 payloadClearWindow 一窗一窗清到截止点(now − 保留期);一窗改满一批就原窗再来,没改满才前移游标。
// 游标为 0(进程刚起,或这片头一回归本副本)时从这片最早的终态行起:更早的行之前可能已清过,重走一遍只读不改,但不漏行。
// 写失败打 HOLD(结局未知,与邮件过期清理同口径);写者冻结是确定没写,不打;定起点的读失败没有写,也不打:
// HOLD 到进程退出都不清零,一次读抖动不该让这个副本之后给不出排空证明。
func (l *Loops) payloadClearRound(ctx context.Context, cursors *payloadClearCursors) {
	if l.RelayAdmission != nil {
		finish, err := l.RelayAdmission.Enter()
		if err != nil {
			return
		}
		defer finish()
		defer func() {
			if recovered := recover(); recovered != nil {
				l.RelayAdmission.Hold()
				panic(recovered)
			}
		}()
	}
	owned, ready := l.ownedShards()
	metrics.SetPayloadClearOwnedShards(len(owned))
	if !ready || len(owned) == 0 {
		return
	}
	retentionMs := uint64(l.cfg.TerminalPayloadRetention.Milliseconds())
	nowMs := l.nowMs()
	if nowMs <= retentionMs {
		return
	}
	cutoffMs := nowMs - retentionMs
	start := cursors.next % len(owned)
	cursors.next = start + 1
	var cleared int64
	for i := range owned {
		shard := owned[(start+i)%len(owned)]
		n, err := l.clearShardPayloads(ctx, cursors, shard, cutoffMs)
		cleared += n
		if err != nil {
			logx.WithContext(ctx).Errorf("[player_inbox] Terminal payload clear stopped at shard %d: %v", shard, err)
			break
		}
		if !hasStatementBudget(ctx) {
			break
		}
	}
	dbguard.ReportDeleted(ctx, payloadClearDBLabel, itemTable, "payloads", cleared)
}

// clearShardPayloads 清一片:从游标起一窗一窗清到 cutoffMs,至多 payloadClearStatementsPerShard 条 UPDATE,回本片改了几行。
func (l *Loops) clearShardPayloads(ctx context.Context, cursors *payloadClearCursors, shard uint32, cutoffMs uint64) (int64, error) {
	from := cursors.byShard[shard]
	if from == 0 {
		oldest, found, err := l.store.OldestTerminalUpdatedMs(ctx, shard)
		if err != nil || !found {
			return 0, err // 只读失败没有写,不打 HOLD;这片还没有终态行就下一轮再定起点
		}
		from = oldest
	}
	window := uint64(payloadClearWindow.Milliseconds())
	var cleared int64
	for statements := 0; from < cutoffMs && statements < payloadClearStatementsPerShard && hasStatementBudget(ctx); statements++ {
		to := min(from+window, cutoffMs)
		n, err := l.store.ClearTerminalPayloads(ctx, shard, from, to, payloadClearBatch)
		cleared += n
		if err != nil {
			cursors.byShard[shard] = from
			if l.RelayAdmission != nil && !authoritysql.IsWriterFrozen(err) {
				l.RelayAdmission.Hold()
			}
			return cleared, err
		}
		if n < payloadClearBatch {
			from = to // 这一窗清完了
		}
	}
	cursors.byShard[shard] = from
	return cleared, nil
}

// hasStatementBudget:离轮次截止至少还有 payloadClearStatementBudget,才发下一条写。
func hasStatementBudget(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) >= payloadClearStatementBudget
}

func (l *Loops) nowMs() uint64 {
	ms := l.now().UnixMilli()
	if ms < 0 {
		return 0
	}
	return uint64(ms)
}

// notifyRound 按分片轮转一轮补发到期提醒(设计 §6.3)。
func (l *Loops) notifyRound(ctx context.Context) {
	if l.RelayAdmission != nil {
		finish, err := l.RelayAdmission.Enter()
		if err != nil {
			return
		}
		defer finish()
		defer func() {
			if recovered := recover(); recovered != nil {
				l.RelayAdmission.Hold()
				panic(recovered)
			}
		}()
	}
	nowMs := l.nowMs()
	grace := uint64(notifyGrace.Milliseconds())
	if nowMs <= grace {
		return
	}
	for shard := uint32(0); shard < ShardCount; shard++ {
		if ctx.Err() != nil {
			return
		}
		due, err := l.store.DueNotifications(ctx, shard, nowMs-grace, notifyPerShardLimit)
		if err != nil {
			logx.Errorf("[player_inbox] Notify resend scan failed shard=%d: %v", shard, err)
			continue
		}
		for _, d := range due {
			if ctx.Err() != nil {
				return
			}
			// 单次提醒的预算在 ResendNotify 里加;没落定的行被推到 now + 退避,不会下一轮又排在队头(评审 L6)。
			if result := l.store.ResendNotify(ctx, d); result == NotifyError && l.RelayAdmission != nil {
				l.RelayAdmission.Hold()
			}
		}
	}
}

// giftRefundRound 按分片把到期的好友赠礼退款投进送礼方的收件箱(gift_refund.go)。
// 每笔的结局(删行、推迟、换签发时刻)由 RelayGiftRefund 自己落定;投不进的行已推迟,下一轮不会又排在队头。
// 投递结局未知的行留在表里,下一轮按礼单号幂等重投,不需要 Hold;只有本轮自己 panic 才 Hold(同 notifyRound)。
func (l *Loops) giftRefundRound(ctx context.Context) {
	if l.RelayAdmission != nil {
		finish, err := l.RelayAdmission.Enter()
		if err != nil {
			return
		}
		defer finish()
		defer func() {
			if recovered := recover(); recovered != nil {
				l.RelayAdmission.Hold()
				panic(recovered)
			}
		}()
	}
	nowMs := l.nowMs()
	for shard := uint32(0); shard < ShardCount; shard++ {
		if ctx.Err() != nil {
			return
		}
		due, err := l.store.DueGiftRefunds(ctx, shard, nowMs, giftRefundPerShardLimit)
		if err != nil {
			logx.Errorf("[player_inbox] Gift refund relay scan failed shard=%d: %v", shard, err)
			continue
		}
		for _, row := range due {
			if ctx.Err() != nil {
				return
			}
			l.store.RelayGiftRefund(ctx, row)
		}
	}
}

// giftRevokeRound 按分片处理到期的好友赠礼撤回(gift_ledger.go),写法与 giftRefundRound 相同:
// 每行的结局由 RelayGiftRevoke 自己落定,投递结局未知的行下一轮按礼单号幂等重投。
func (l *Loops) giftRevokeRound(ctx context.Context) {
	if l.RelayAdmission != nil {
		finish, err := l.RelayAdmission.Enter()
		if err != nil {
			return
		}
		defer finish()
		defer func() {
			if recovered := recover(); recovered != nil {
				l.RelayAdmission.Hold()
				panic(recovered)
			}
		}()
	}
	nowMs := l.nowMs()
	for shard := uint32(0); shard < ShardCount; shard++ {
		if ctx.Err() != nil {
			return
		}
		due, err := l.store.DueGiftRevokes(ctx, shard, nowMs, giftRevokePerShardLimit)
		if err != nil {
			logx.Errorf("[player_inbox] Gift revoke relay scan failed shard=%d: %v", shard, err)
			continue
		}
		for _, row := range due {
			if ctx.Err() != nil {
				return
			}
			l.store.RelayGiftRevoke(ctx, row)
		}
	}
}

// gaugeCutoffs 按 now 算出一次扫描型 gauge 的截止:提醒积压 = 悬了 notifyOverdue 以上;
// 已投递未确认的陈旧截止 = now − deliveredStaleAfter(评审 M4)。now 早于对应时长时截止取 0。
func gaugeCutoffs(nowMs uint64) GaugeCutoffs {
	before := func(d time.Duration) uint64 {
		if ms := uint64(d.Milliseconds()); nowMs > ms {
			return nowMs - ms
		}
		return 0
	}
	return GaugeCutoffs{NotifyOverdueBeforeMs: before(notifyOverdue), DeliveredStaleBeforeMs: before(deliveredStaleAfter)}
}

// gaugeRound 刷新扫描型 gauge(设计 §9.4)。
func (l *Loops) gaugeRound(ctx context.Context) {
	nowMs := l.nowMs()
	overdue := uint64(notifyOverdue.Milliseconds())
	if nowMs <= overdue {
		return
	}
	g, err := l.store.ScanGauges(ctx, nowMs, gaugeCutoffs(nowMs))
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			logx.Errorf("[player_inbox] Gauge scan failed: %v", err)
		}
		return
	}
	metrics.SetScanGauges(g)
	metrics.ScanGaugesReading.Refreshed()
}
