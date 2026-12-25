// Package reconcile 是聚宝斋的资产指令管线:把 outbox(trade_asset_op)里"要对某个玩家做的资产改动"
// 由重投循环反复投递到玩家当前所在的 scene,直到拿到**已落盘的终局**。
//
// 协议与不变量的唯一权威是 docs/design/guild-phase2/04-asset-channel.md §S4;本包只做接线:
// 重投循环的参数、依赖与启停。
// 跨进程的正确性全部由 scene 侧的 seq 账本保证(同 seq 重复投递只会读到同一个结局),
// 所以多副本同时跑循环是安全的,行级租约只为省流量。
//
// 指令行由交易合同引擎写(commerce.Engine.advance:锁住合同行的同一个事务里分配 seq、插 outbox 行),本包负责把它们
// 投到终局;终局之后合同怎么走也由引擎决定。
//
// 落地恢复(docs/design/landing-recovery-sync-digest.md §5.3、§6)与 guild 同步补齐:离线读已落盘账本
// (Deps.Ledger)、落地唤醒(WakePlayer,由 svc 的 assetopwake 订阅调用)、离线停放档、日对账与自动放弃
// (RunMaintenance,由 svc 在 leader 选主下运行)。参数见 Recovery。
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"shared/drainproof"
	"time"

	"trade/internal/data"

	assetpb "proto/common/asset"

	"shared/assetop"

	"github.com/zeromicro/go-zero/core/logx"
)

// 重投循环的参数。全部取 §4.37 给的值;它们与 scene 侧 1024 的 seq 窗口、租约、预算是一条
// 正确性证明,不是可调业务数值,所以写在代码里而不是配置里(改之前先改证明)。
const (
	loopInterval          = 2 * time.Second
	loopBatch             = 100
	loopWorkers           = 8
	loopLease             = 10 * time.Second // 人工终结工具经 LeaseDuration 读它,算「安静」间隔
	loopOpBudget          = 2500 * time.Millisecond
	loopBaseBackoff       = time.Second
	loopMaxBackoff        = 60 * time.Second
	loopAwaitDurableDelay = 500 * time.Millisecond
	loopLedgerMinAttempts = 3

	// 毒行(payload 解不开)的推迟时长。**唯一事实源就是这里**:循环据它算出绝对时刻,
	// 经 Store.Claim 的 poisonUntilMs 传给 data 层,data 层不许再写一份常量。
	loopPoisonDelay = time.Hour

	// CallTimeout 是**单次**资产 RPC 的上限,装配层(internal/svc)建 assetop.Caller 时用它。
	// 与 guild 同值。
	//
	// 注意**投递拿不到整个 OpBudget**:assetop 从 OpBudget 里切走 settleBudget 留给落库
	// (否则 RPC 跑满预算后 Finalize 必定拿到已过期的 ctx —— scene 已经扣了钱、outbox 行
	// 却更新不了)。所以投递侧实际是 1800ms:够快路径跑完"一次 800ms + 重查 100/200/400ms",
	// 慢路径(每轮重查自己还要再发一次 RPC)约只容得下一轮,之后转 AwaitDurable 重排。
	// 放在本包而不是 svc:它与下面这组循环参数是同一条预算,改一个要连着看另一个。
	CallTimeout = 800 * time.Millisecond

	// AssetOpWorkKind 是资产指令重投按片分工的归属键前缀:片号 = player_id % 64(缺口清单第 25 条,
	// docs/design/assetop-redelivery-sharding-20261110.md)。同一份成员表还给合同推进(trade-commerce)和
	// 收据 ACK(trade-receipt-ack)用,类别键各不相同才各自独立分工。落地唤醒的订阅按同一个键分片(svc.AssetChannel.BindWorkOwner)。
	AssetOpWorkKind = "trade-assetop"
)

// LeaseDuration 是重投循环每领一行持有的租约时长。人工终结工具(cmd/assetopfix)按它和 assetop.ManualQuietFloor
// 取较大者算「安静」间隔:距最后一次可能的投递超过这个间隔,才能判一行「从未应用」。
func LeaseDuration() time.Duration {
	return loopLease
}

// TradeStreams 返回 trade 独占的两条资产流(不变量 I6:每条流只有一个服务分配 seq)。
// 每次返回新切片,调用方改了也影响不到别人。
func TradeStreams() []assetpb.AssetOpStream {
	return []assetpb.AssetOpStream{
		assetpb.AssetOpStream_ASSET_OP_STREAM_TRADE_DEBIT,
		assetpb.AssetOpStream_ASSET_OP_STREAM_TRADE_CREDIT,
	}
}

// Deps 是本包的显式依赖。全部由调用方装配(AGENTS §11.2 显式依赖)。
type Deps struct {
	// Ops 是 outbox / seq 的存储实现,同时是 assetop.Store(以及落地恢复的三个可选能力)。
	Ops *data.AssetOpRepo
	// Caller 一次投递 + durable 重查;必须已带 Signer,否则本包拒绝构造。
	Caller *assetop.Caller
	// Metrics assetop 的低基数指标;可为 nil。
	Metrics *assetop.Metrics
	// Ledger 读玩家已落盘的资产账本(生产是 assetop.DataServiceLedger):在线 / 离线终结和自动放弃都靠它。
	// 必填,缺了或读不了已提交账本时 New 拒绝构造(Loop.CheckWiring)。
	Ledger assetop.LedgerReader
	// Recovery 是落地恢复的循环参数(停放档 / 自动放弃 / 日对账);零值 = 全部关闭。
	Recovery Recovery
}

// Recovery 是落地恢复(docs/design/landing-recovery-sync-digest.md §6)在重投循环上的参数,
// 一一对应 assetop.LoopConfig 的同名字段,零值语义也相同(0 = 关闭)。默认值的唯一事实源是
// assetop.DefaultLoopConfig();trade 的配置项(config.AssetOpConf)与 guild 同名同默认,换算在 svc。
//
// 与本文件那组循环常量不同,这几项是**运维可调**的业务节律(停多久、放弃门槛、对账频率),不参与
// "seq 窗口 / 租约 / 预算"那条正确性证明;它们各自的硬边界由 assetop.NewLoop 校验(放弃门槛 ≥ 30 天、
// 安全间隔 ≥ max(10 分钟, Lease) 等),配错即拒启。
type Recovery struct {
	// OfflineAfterAttempts 连续投递几次之后,"玩家确实没有位置"的行进入停放档。0 = 关闭停放档。
	OfflineAfterAttempts uint32
	// OfflineBackoff 是停放档的间隔中值(±20% 抖动)。
	OfflineBackoff time.Duration
	// AbandonAfter 是自动放弃的年龄门槛。0 = 关闭自动放弃。
	AbandonAfter time.Duration
	// AbandonSafetyGap 是距最后一次可能的发送必须超过的安全间隔。
	AbandonSafetyGap time.Duration
	// AbandonBatch 是一轮放弃最多处理多少行。
	AbandonBatch int
	// AbandonInterval 是两轮放弃之间的间隔。
	AbandonInterval time.Duration
	// AuditInterval 是两轮日对账之间的间隔。0 = 不跑对账。
	AuditInterval time.Duration
}

// maintenanceEnabled 报告 RunMaintenance 有没有活可干(对账或放弃至少开了一个)。
func (r Recovery) maintenanceEnabled() bool {
	return r.AuditInterval > 0 || r.AbandonAfter > 0
}

// Pipeline 是本包的门面:重投循环,外加落地恢复的两个入口
// (WakePlayer 给唤醒订阅、RunMaintenance 给选主后的维护任务)。
type Pipeline struct {
	loop     *assetop.Loop
	recovery Recovery
}

// ErrSignerMissing:没有配 MMORPG_ASSET_OP_SECRET_TRADE(或密钥太短)。
// 资产路径一律 fail-closed,不做 dev 放行(§4.32),所以整条管线直接不构造。
//
// 它同时是**空管线**的错误:svc 在密钥缺失时把 Pipeline 留成 nil,业务侧拿着这个 nil
// 调进来时返回它,而不是 panic —— 降级形态必须以错误的形式被看见。
var ErrSignerMissing = errors.New("trade: asset channel caller secret is not configured, the pipeline does not start")

// New 构造管线。Caller 为 nil(密钥缺失时 svc 不会构造它)或它没带 Signer,都返回 ErrSignerMissing。
//
// 为什么连"Caller 非 nil 但 Signer 为 nil"也要拒:assetop.Caller.Do 在那种情况下每次都回
// ErrNoSigner,decide.go 把它判成 ActionRetry,于是每一行都按退避无限重投、永不终结。
// 结果是一条"收得下托管、写得进 outbox、就是投不出去"的管线,比当场拒绝难查得多。
func New(d Deps) (*Pipeline, error) {
	if d.Ops == nil {
		return nil, errors.New("trade: asset pipeline is missing the outbox store")
	}
	if d.Caller == nil || d.Caller.Signer == nil {
		return nil, ErrSignerMissing
	}
	loop, err := assetop.NewLoop(loopConfig(d.Recovery), d.Ops, d.Caller, d.Metrics, time.Now)
	if err != nil {
		return nil, fmt.Errorf("trade: asset resend loop parameters are invalid: %w", err)
	}
	// 人工终结通道(§4.38):UNKNOWN 每 60s 重排、玩家长期离线的行不会自己走到终局。
	// 不挂它的话 Loop.ResolveManually 只会回"manual resolver not configured",卡死的行无路可走。
	// Manual 是 Loop 的可选字段(不在 LoopConfig 里),必须在 Run / ProcessOne 之前挂上。
	loop.Manual = d.Ops
	// Ledger / Locator 同为 Loop 的无锁可选字段,同样只能在这里(任何 goroutine 读它们之前)挂上。
	// 只在非 nil 时赋值:把一个装着 nil 指针的接口挂上去,"功能没装配齐"的判断就会被骗过。
	if d.Ledger != nil {
		loop.Ledger = d.Ledger
	}
	// 没有能读已提交账本的 Ledger:每笔终结都只能停在 AwaitDurable,必须在构造时拒绝。
	if err := loop.CheckWiring(); err != nil {
		return nil, fmt.Errorf("trade: %w", err)
	}
	return &Pipeline{loop: loop, recovery: d.Recovery}, nil
}

// loopConfig 拼重投循环的完整参数:正确性证明那一组取本文件的常量,落地恢复那一组取 Recovery。
func loopConfig(r Recovery) assetop.LoopConfig {
	return assetop.LoopConfig{
		Interval:              loopInterval,
		Batch:                 loopBatch,
		Workers:               loopWorkers,
		Lease:                 loopLease,
		OpBudget:              loopOpBudget,
		BaseBackoff:           loopBaseBackoff,
		MaxBackoff:            loopMaxBackoff,
		AwaitDurableDelay:     loopAwaitDurableDelay,
		PoisonDelay:           loopPoisonDelay,
		LedgerReadMinAttempts: loopLedgerMinAttempts,
		// 只报 trade 独占的两条流(不变量 I6):循环每 30s 按它们刷
		// assetop_pending_oldest_age_seconds,日对账按它们给每一类置值。漏写 = 积压告警永远没有序列。
		Streams: TradeStreams(),

		OfflineAfterAttempts: r.OfflineAfterAttempts,
		OfflineBackoff:       r.OfflineBackoff,
		AbandonAfter:         r.AbandonAfter,
		AbandonSafetyGap:     r.AbandonSafetyGap,
		AbandonBatch:         r.AbandonBatch,
		AbandonInterval:      r.AbandonInterval,
		AuditInterval:        r.AuditInterval,
	}
}

// Run **阻塞**运行后台重投循环,直到 ctx 结束才返回。调用方(svc.AssetChannel.Start)用 safego.Go 起它,
// 并在 WaitGroup 里记下这个 goroutine:停机时必须等 Run 返回之后才能关 scene 连接缓存、共享 Redis 与 MySQL。
//
// 为什么必须等(与 guild 的 AssetPipeline.Stop 同一理由):assetop.Loop.Run 在 ctx 取消后要等当前这一轮 Tick 的 worker
// 全部结束才返回,而每一行落库那一步用的是不继承取消的 settleContext(assetop)—— 取消 ctx 拦不住它。不等就去关连接,
// 终局写不回 outbox,行留在 PENDING、下一轮再投一次:钱不丢(scene 对同一 seq 只读答复,不变量 I2),但 Finalize 报错、白投一轮。
// 所以本方法不自己起 goroutine:"起"与"等"都归装配层,两者才对得上同一个 WaitGroup。
//
// 空接收者打 ERROR 后立刻返回:密钥缺失时 svc 把 Pipeline 留成 nil,启动路径照常调到这里。
func (p *Pipeline) Run(ctx context.Context) {
	if p == nil {
		logx.Error("[trade] Asset channel disabled (missing key); redelivery loop not started")
		return
	}
	logx.Infof("[trade] Asset redelivery loop started: interval=%v batch=%d workers=%d lease=%v "+
		"offline_after_attempts=%d offline_backoff=%v abandon_after=%v audit_interval=%v",
		loopInterval, loopBatch, loopWorkers, loopLease,
		p.recovery.OfflineAfterAttempts, p.recovery.OfflineBackoff, p.recovery.AbandonAfter, p.recovery.AuditInterval)
	p.loop.Run(ctx)
	logx.Info("[trade] Asset redelivery loop stopped")
}

// BindWorkOwner 让重投循环的到期扫描只读本副本负责的片(缺口清单第 25 条,
// docs/design/assetop-redelivery-sharding-20261110.md)。owns 是本 zone stable trade 实例的成员表判定
// (svc 的 workshard.Membership.Owns,与合同推进同一份):成员表为空时全部归本副本,不在表里时一片都不归。
// 只影响后台 Tick;落地唤醒、日对账与自动放弃都不看归属。
//
// 必须在 Run 之前调用(assetop.Loop.BindWorkOwner 的约束)。nil 管线回 ErrSignerMissing;owns 为 nil 回错误。
func (p *Pipeline) BindWorkOwner(owns func(key string) bool) error {
	if p == nil {
		return ErrSignerMissing
	}
	return p.loop.BindWorkOwner(AssetOpWorkKind, owns)
}

// WakePlayer 立即重投某个玩家的全部 PENDING 行(落地唤醒,docs/design/landing-recovery-sync-digest.md §5.3),
// 返回实际领到并处理的行数。它满足 shared/assetopwake.Waker,由 svc 的唤醒订阅调用。
//
// 每一行走的是与退避重投完全相同的 Claim CAS + ProcessOne(assetop.Loop.WakePlayer),并发计入同一份
// Workers 预算 —— 唤醒只加速,不引入任何新的状态迁移(设计 L-4)。ctx 是这次唤醒的总预算。
// 空接收者回 ErrSignerMissing,不 panic。
func (p *Pipeline) WakePlayer(ctx context.Context, playerID uint64) (int, error) {
	if p == nil {
		return 0, ErrSignerMissing
	}
	return p.loop.WakePlayer(ctx, playerID)
}

// MaintenanceEnabled 报告日对账与自动放弃是否至少开了一个。都关着时装配层不必为 RunMaintenance 去竞选领导权。
func (p *Pipeline) MaintenanceEnabled() bool {
	return p != nil && p.recovery.maintenanceEnabled()
}

// RunMaintenance 阻塞运行日对账(AuditOnce)与自动放弃(AbandonOnce),直到 ctx 结束。
//
// **只该在一个副本上跑**:svc 用 shared/leader 选主,当选时以领导权的 ctx 调用、卸任时取消
// (设计 §6.2;多副本同时跑不会出错,只是按类 gauge 有多份、候选扫描重复)。
// 自动放弃另需 Deps.Ledger 能读 player_store(StoreLedgerReader),读不了时 assetop 只打一次 INFO、不运行(fail-closed)。
// 空接收者直接返回。
func (p *Pipeline) RunMaintenance(ctx context.Context) {
	if p == nil {
		return
	}
	p.loop.RunMaintenance(ctx)
}

// ResolveManually 把一行卡死的 outbox 按人工判定落成终局(§4.38)。
//
// 调用方(管理入口)必须**先**按玩家已提交的账本判定过真实结局(assetop.JudgeManual;scene 流水
// `correlation_id = op_id` 只是线索),并用读证据时的见证做条件写(AssetOpRepo.ResolveManuallyIfQuiet):
// 本方法不查证据、不猜结论。状态合法性与 operator / reason 的长度由 assetop 校验。
//
// 返回 false 表示这一行已经不在 PENDING(被循环抢先终结,或已被人工终结过),
// 不是错误,调用方不得重复入账。
func (p *Pipeline) ResolveManually(ctx context.Context, m assetop.ManualResolution) (bool, error) {
	if p == nil {
		return false, ErrSignerMissing
	}
	return p.loop.ResolveManually(ctx, m)
}

// 重投循环领取用的随机令牌由 shared/assetop 自己生成(Loop.claim → newLeaseToken),
// 本包不再提供第二份实现:两处各生成一份令牌只会让"这一行现在归谁"多一种说法。

// BindRelayAdmission 仅在 Start 之前装配，同一私有 Loop 覆盖重投、维护和唤醒。
func (p *Pipeline) BindRelayAdmission(relay *drainproof.Session) error {
	if p == nil || p.loop == nil || relay == nil || p.loop.Relay != nil {
		return drainproof.ErrHold
	}
	p.loop.Relay = relay
	return nil
}
