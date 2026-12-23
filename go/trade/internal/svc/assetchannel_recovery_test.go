package svc

// 落地恢复(docs/design/landing-recovery-sync-digest.md §6.4)在 trade 装配层的回归,不连 Redis / MySQL / etcd:
// 配置 → reconcile.Recovery / assetopwake.Config / data.CleanupConf 的换算,离线读账本的挂载形态,
// 以及终态行清理与通道生命周期的启停。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trade/internal/config"
	"trade/internal/data"
	"trade/internal/reconcile"

	dspb "proto/data_service"

	"shared/assetop"
	"shared/assetopwake"
	"shared/drainproof"
	"shared/scenenode"
	"shared/workshard"

	"github.com/prometheus/client_golang/prometheus"
)

// TestAssetOpCleanupOwner:终态清理的按片分工(缺口清单第 25 条第二批)复用重投与合同推进那份成员表。
// 通道没装配(AssetOp.Enabled=false)时回 nil:清理不分工、清全部行;装配了就回成员表的判定,
// 成员表还没读到时做全部片(保活优先)。清理的类别键与同一份成员表上的其余工作都不同名。
func TestAssetOpCleanupOwner(t *testing.T) {
	if (&ServiceContext{}).AssetOpCleanupOwner() != nil {
		t.Fatal("通道没装配时清理不分工,应回 nil")
	}
	sc := &ServiceContext{Assets: &AssetChannel{Members: workshard.NewMembership("TradeNodeService.rpc/zone/1/")}}
	owns := sc.AssetOpCleanupOwner()
	if owns == nil || !owns(workshard.ShardKey(data.CleanupWorkKind, 7)) {
		t.Fatal("装配了成员表时应回它的判定,还没读到成员表时做全部片")
	}
	for _, other := range []string{"trade-assetop", "trade-commerce", "trade-receipt-ack"} {
		if data.CleanupWorkKind == other {
			t.Fatalf("清理的类别键 %q 与同一份成员表上的别的工作重名", other)
		}
	}
}

// recoveryDefaults 是 AssetOp 段落地恢复与清理键的默认值(与 etc/trade.yaml、guild 的同名键同值)。
func recoveryDefaults() config.AssetOpConf {
	return config.AssetOpConf{
		Enabled:                true,
		SecretEnv:              AssetOpSecretEnv,
		OfflineAfterAttempts:   5,
		OfflineBackoffMs:       1800000,
		AbandonAfterDays:       180,
		AbandonSafetyGapMs:     3600000,
		AbandonBatch:           200,
		AbandonIntervalMs:      3600000,
		AuditIntervalMs:        86400000,
		CleanupEnabled:         true,
		CleanupIntervalMinutes: 10,
		TerminalRetentionDays:  30,
	}
}

// fakeOpIDs 是假号段,只为满足 reconcile.Deps.OpIDs;本文件的用例不发号。
type fakeOpIDs struct{}

func (fakeOpIDs) Next(context.Context) (uint64, error) { return 1, nil }

// TestRecoveryFromMapsEveryKey:七个落地恢复键逐项换算(毫秒 → Duration、天 → Duration)。
// 漏一项的表现是"配置改了没反应",且全程零报错。
func TestRecoveryFromMapsEveryKey(t *testing.T) {
	c := config.AssetOpConf{
		OfflineAfterAttempts: 7,
		OfflineBackoffMs:     2700000,
		AbandonAfterDays:     90,
		AbandonSafetyGapMs:   7200000,
		AbandonBatch:         150,
		AbandonIntervalMs:    1800000,
		AuditIntervalMs:      43200000,
	}
	got := recoveryFrom(c)
	want := reconcile.Recovery{
		OfflineAfterAttempts: 7,
		OfflineBackoff:       45 * time.Minute,
		AbandonAfter:         90 * 24 * time.Hour,
		AbandonSafetyGap:     2 * time.Hour,
		AbandonBatch:         150,
		AbandonInterval:      30 * time.Minute,
		AuditInterval:        12 * time.Hour,
	}
	if got != want {
		t.Errorf("recoveryFrom = %+v\nwant          %+v", got, want)
	}
	if zero := recoveryFrom(config.AssetOpConf{}); zero != (reconcile.Recovery{}) {
		t.Errorf("全 0 的配置必须换算成全部关闭,得到 %+v", zero)
	}
}

// TestRecoveryFromDefaultsMatchAssetopAndPassNewLoop:默认配置换算出的 Recovery 必须等于 assetop.DefaultLoopConfig
// 的同名项,并被 reconcile.New(内部 assetop.NewLoop)接受 —— 否则把通道打开的那一刻服务就起不来。
func TestRecoveryFromDefaultsMatchAssetopAndPassNewLoop(t *testing.T) {
	r := recoveryFrom(recoveryDefaults())
	d := assetop.DefaultLoopConfig()
	if r.OfflineAfterAttempts != d.OfflineAfterAttempts || r.OfflineBackoff != d.OfflineBackoff ||
		r.AbandonAfter != d.AbandonAfter || r.AbandonSafetyGap != d.AbandonSafetyGap ||
		r.AbandonBatch != d.AbandonBatch || r.AbandonInterval != d.AbandonInterval || r.AuditInterval != d.AuditInterval {
		t.Errorf("默认配置换算 = %+v,与 assetop.DefaultLoopConfig 不一致: %+v", r, d)
	}

	repo, err := data.NewAssetOpRepo(nil, time.Second)
	if err != nil {
		t.Fatalf("NewAssetOpRepo: %v", err)
	}
	signer, err := assetop.NewSigner(AssetOpCaller, testSecret32)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	p, err := reconcile.New(reconcile.Deps{
		Ops:      repo,
		Caller:   &assetop.Caller{Signer: signer},
		OpIDs:    fakeOpIDs{},
		Ledger:   persistedLedger(dspb.NewDataServiceClient(nil)),
		Recovery: r,
	})
	if err != nil {
		t.Fatalf("默认落地恢复参数被 reconcile.New 拒绝: %v", err)
	}
	if !p.MaintenanceEnabled() {
		t.Error("默认配置开着对账与放弃,装配层应为它竞选领导权")
	}
}

// TestWakeConfigFrom:没写的项留给 assetopwake 取默认值之前先取生效值(与 guild 同口径);
// Service 必须是本服务的调用方名 —— 它进跨副本去重键 assetop:wake:trade:{player_id},与 guild 互不去重。
func TestWakeConfigFrom(t *testing.T) {
	got := wakeConfigFrom(config.AssetOpWakeConf{})
	if got.Service != AssetOpCaller {
		t.Errorf("Service = %q, want %q", got.Service, AssetOpCaller)
	}
	if got.Concurrency != assetopwake.DefaultConcurrency || got.WakeTimeout != assetopwake.DefaultWakeTimeout {
		t.Errorf("没写时 = (%d, %v), want 默认 (%d, %v)", got.Concurrency, got.WakeTimeout,
			assetopwake.DefaultConcurrency, assetopwake.DefaultWakeTimeout)
	}
	if got.DedupTTL != 0 {
		t.Errorf("DedupTTL = %v:去重窗口不开放配置,留 0 让 assetopwake 取默认值", got.DedupTTL)
	}
	explicit := wakeConfigFrom(config.AssetOpWakeConf{Concurrency: 9, TimeoutMs: 20000})
	if explicit.Concurrency != 9 || explicit.WakeTimeout != 20*time.Second {
		t.Errorf("显式值 = (%d, %v), want (9, 20s)", explicit.Concurrency, explicit.WakeTimeout)
	}
	if !strings.HasPrefix(assetopwake.DedupKey(got.Service, 42), "assetop:wake:trade:") {
		t.Errorf("去重键 = %q,必须按服务名区分", assetopwake.DedupKey(got.Service, 42))
	}
}

// TestCleanupConfFrom:清理键与 guild 同名,分钟 / 天换算成 Duration。
func TestCleanupConfFrom(t *testing.T) {
	got := cleanupConfFrom(recoveryDefaults())
	if got.Interval != 10*time.Minute || got.TerminalRetention != 30*24*time.Hour {
		t.Errorf("cleanupConfFrom = %+v, want {10m, 720h}", got)
	}
}

// TestPersistedLedger:有 data_service 客户端时挂 DataServiceLedger(单次上限与 guild 同值);
// 没有时必须回 **nil 接口** —— 装着 nil 指针的接口会骗过 reconcile.New 的"非 nil 才挂"判断。
func TestPersistedLedger(t *testing.T) {
	if l := persistedLedger(nil); l != nil {
		t.Errorf("没有客户端时应回 nil 接口,得到 %#v", l)
	}
	l := persistedLedger(dspb.NewDataServiceClient(nil))
	ds, ok := l.(*assetop.DataServiceLedger)
	if !ok || ds == nil {
		t.Fatalf("有客户端时应回 *assetop.DataServiceLedger,得到 %#v", l)
	}
	if ds.Client == nil || ds.Timeout != persistedLedgerReadTimeout {
		t.Errorf("DataServiceLedger = %+v, want 带客户端、单次上限 %v", ds, persistedLedgerReadTimeout)
	}
}

// TestMaintenanceLeaderKeyAndID:选主锁键带服务前缀(与 guild 的 guild:assetop:maintenance:leader 互不相干),
// 竞选者标识非空(只进锁值与日志)。
func TestMaintenanceLeaderKeyAndID(t *testing.T) {
	if !strings.HasPrefix(maintenanceLeaderKey, "trade:") {
		t.Errorf("maintenanceLeaderKey = %q,必须以 trade: 打头", maintenanceLeaderKey)
	}
	if maintenanceLeaderID() == "" {
		t.Error("maintenanceLeaderID 不得为空")
	}
}

// TestStartAssetOpCleanupRejectsNilDB:没有连接池时拒绝装配(调用方据此拒启),而不是起一个必然 panic 的 goroutine。
func TestStartAssetOpCleanupRejectsNilDB(t *testing.T) {
	if stop, err := StartAssetOpCleanup(nil, recoveryDefaults(), false, nil); err == nil || stop != nil {
		t.Errorf("nil 连接池 = (stop!=nil:%v, %v), want 报错且不返回 stop", stop != nil, err)
	}
}

// TestStartAssetOpCleanupStopWaits:stop 取消清理并等 goroutine 退出 —— 清理语句跑在 MySQL 上,必须在关库之前停下。
// sql.Open 不建连;间隔取最大值,随机初始延迟在本用例里不会到点,于是不会真去连库。
func TestStartAssetOpCleanupStopWaits(t *testing.T) {
	db, err := sql.Open("mysql", "user:pw@tcp(127.0.0.1:1)/"+data.DatabaseName)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c := recoveryDefaults()
	c.CleanupIntervalMinutes = 1440
	stop, err := StartAssetOpCleanup(db, c, false, nil)
	if err != nil {
		t.Fatalf("StartAssetOpCleanup: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		stop()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stop 没有在取消后返回")
	}
}

// cleanupLive 报清理循环的活性序列此刻在不在。
func cleanupLive() bool {
	_, ok := data.CleanupLive.Value()
	return ok
}

// sourceHeld 报告排空 SOURCE 是否被打过 HOLD(结局未知)。会关掉它的入口,只在用例收尾时调。
func sourceHeld(t *testing.T, owner *drainproof.Session) bool {
	t.Helper()
	owner.CloseAdmission()
	err := owner.Wait(context.Background())
	if err != nil && !errors.Is(err, drainproof.ErrHold) {
		t.Fatalf("夹具前提:关掉入口后 Wait 只该回 nil 或 ErrHold,实际 %v", err)
	}
	return err != nil
}

// TestStartAssetOpCleanupWithSourceMarksLiveness:生产路径(带排空 SOURCE)的清理循环一起来就写活性时刻,stop 之后删掉序列
// (缺口清单第 25 条第五批)。间隔取最大值,随机初始延迟在本用例里不会到点,不会真去连库。
func TestStartAssetOpCleanupWithSourceMarksLiveness(t *testing.T) {
	db, err := sql.Open("mysql", "user:pw@tcp(127.0.0.1:1)/"+data.DatabaseName)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c := recoveryDefaults()
	c.CleanupIntervalMinutes = 1440
	data.CleanupLive.Stop()
	stop, err := StartAssetOpCleanup(db, c, false, nil, drainproof.New())
	if err != nil {
		t.Fatalf("StartAssetOpCleanup: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !cleanupLive() {
		if time.Now().After(deadline) {
			stop()
			t.Fatal("清理循环起来之后应先写一次活性时刻")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	if cleanupLive() {
		t.Fatal("stop 之后应删掉活性序列")
	}
}

// TestSourcedCleanupSurvivesAPanickingRound:一轮 panic 之后清理循环接着跑后面的轮次(缺口清单第 25 条第五批的缺陷修复)。
// 原来整个 goroutine 共用一个 recover:第一轮 panic,循环就退出了,进程还活着、还在成员表里,它名下的片从此没人清。
// 同时钉住:panic 的那一轮打了 HOLD(结局未知);循环停止后删掉活性序列。
func TestSourcedCleanupSurvivesAPanickingRound(t *testing.T) {
	owner := drainproof.New()
	var rounds atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	data.CleanupLive.Stop()
	go func() {
		defer close(done)
		runSourcedCleanup(ctx, owner, 2*time.Millisecond, func(context.Context) error {
			if rounds.Add(1) == 1 {
				panic("test: poisoned asset op row")
			}
			return nil
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for rounds.Load() < 3 {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("第一轮 panic 之后循环应接着跑,2 秒内只跑了 %d 轮", rounds.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !cleanupLive() {
		t.Error("循环还在跑,活性序列应当在")
	}
	cancel()
	<-done
	if cleanupLive() {
		t.Error("循环停止之后应删掉活性序列")
	}
	if !sourceHeld(t, owner) {
		t.Error("panic 的那一轮结局未知,排空证明应停在 HOLD")
	}
}

// TestSourcedCleanupRound:一轮清理与排空 SOURCE 的三种交互 —— 入口已关就跳过;出错打 HOLD;闸门冻结不打(确定没写)。
// 每一轮拿到的 ctx 带自己的预算,不随循环的 ctx 取消(停机不会把一笔删除截在半路)。
func TestSourcedCleanupRound(t *testing.T) {
	closed := drainproof.New()
	closed.CloseAdmission()
	ran := false
	sourcedCleanupRound(context.Background(), closed, func(context.Context) error { ran = true; return nil })
	if ran {
		t.Error("入口关了之后不该再开新的一轮")
	}

	failing := drainproof.New()
	sourcedCleanupRound(context.Background(), failing, func(context.Context) error { return errors.New("database unavailable") })
	if !sourceHeld(t, failing) {
		t.Error("清理出错:这一轮删到哪一步不知道,排空证明应停在 HOLD")
	}

	healthy := drainproof.New()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	var roundErr error
	var hasDeadline bool
	sourcedCleanupRound(cancelled, healthy, func(budget context.Context) error {
		roundErr = budget.Err()
		_, hasDeadline = budget.Deadline()
		return nil
	})
	if roundErr != nil || !hasDeadline {
		t.Errorf("进了入口的一轮用自己的预算跑完,不随循环的 ctx 取消:err=%v 有期限=%t", roundErr, hasDeadline)
	}
	if sourceHeld(t, healthy) {
		t.Error("正常跑完的一轮不该打 HOLD")
	}
}

// TestAssetChannelStartThenCloseReturns:Start 起的节点镜像与重投循环都记进 wg,Close 取消之后等它们退出才去关连接
// (与 guild 的 AssetPipeline.Stop 同序)。每个 wg.Add 都必须有对应的 Done —— 漏一个,Close 就永远等下去,这里限时判红;
// Pipeline.Run 若不阻塞(自己另起 goroutine 立刻返回),wg 会等了个空,那一条由 reconcile 的 TestRunBlocksUntilCancel 守住。
// etcd 客户端为 nil 时镜像打 ERROR 后直接返回;重投循环第一轮要等满 Interval(2s),本用例在那之前就关,不会碰没有连接池的仓库。
func TestAssetChannelStartThenCloseReturns(t *testing.T) {
	ch := newStartableAssetChannel(t, nil)
	ch.Start(context.Background(), nil, true)
	if ch.stopLoops == nil {
		t.Fatal("Start 应当起了后台 goroutine")
	}
	requireCloseReturns(t, ch)
	ch.Close() // 幂等
}

// TestAssetChannelCanaryStartsOnlySceneWatcher:发布轨道 canary(globalBackground=false,release-track-gray-canary.md §2.5)
// 只起节点镜像;重投循环这类全局后台归 stable 副本,canary 也起就成了两份循环抢同一批行。重投循环一进 Run 就写
// assetop_loop_last_run_unixtime,用私有注册表上的这条序列判它起没起:stable 起、canary 不起,两种都要按时 Close。
func TestAssetChannelCanaryStartsOnlySceneWatcher(t *testing.T) {
	for _, tc := range []struct {
		name   string
		global bool
	}{{"stable", true}, {"canary", false}} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			ch := newStartableAssetChannel(t, assetop.NewMetrics(reg, "trade"))
			ch.Start(context.Background(), nil, tc.global)
			// stable 的循环几毫秒内就写活性;canary 等满这一秒也不该出现。都早于循环第一轮(Interval 2s),不碰没有连接池的仓库。
			deadline := time.Now().Add(time.Second)
			for !redeliveryLoopLive(t, reg) && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if got := redeliveryLoopLive(t, reg); got != tc.global {
				t.Errorf("globalBackground=%t:重投循环在跑 = %t", tc.global, got)
			}
			requireCloseReturns(t, ch)
		})
	}
}

// newStartableAssetChannel 装一个只有节点镜像与重投循环的通道,不连 etcd / MySQL;metrics 为 nil 时循环不写指标。
func newStartableAssetChannel(t *testing.T, metrics *assetop.Metrics) *AssetChannel {
	t.Helper()
	repo, err := data.NewAssetOpRepo(nil, time.Second)
	if err != nil {
		t.Fatalf("NewAssetOpRepo: %v", err)
	}
	signer, err := assetop.NewSigner(AssetOpCaller, testSecret32)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	p, err := reconcile.New(reconcile.Deps{Ops: repo, Caller: &assetop.Caller{Signer: signer}, OpIDs: fakeOpIDs{},
		Ledger: persistedLedger(dspb.NewDataServiceClient(nil)), Metrics: metrics})
	if err != nil {
		t.Fatalf("reconcile.New: %v", err)
	}
	return &AssetChannel{
		Conns:    scenenode.NewConnCache(),
		Watcher:  scenenode.NewWatcher(sceneWatcherName, scenenode.SceneNodeRpcPrefix, nil, nil),
		Pipeline: p,
	}
}

// requireCloseReturns:Close 要在限时内返回 —— 漏配的 wg.Done 或不响应取消的后台 goroutine 都会让它永远等下去。
func requireCloseReturns(t *testing.T, ch *AssetChannel) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ch.Close()
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close 没有返回:Start 里有 wg.Add 没配上 Done,或某个后台 goroutine 不响应取消")
	}
}

// redeliveryLoopLive 报私有注册表里重投循环的活性序列此刻在不在(Loop.Run 进来时写、退出时删)。
func redeliveryLoopLive(t *testing.T, reg *prometheus.Registry) bool {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() == "assetop_loop_last_run_unixtime" && len(mf.GetMetric()) > 0 {
			return true
		}
	}
	return false
}

// TestAssetChannelStartAfterCloseIsNoop:Close 之后的 Start 是空操作 —— 否则会在 wg.Wait 之后再 wg.Add,
// 或在已关掉的连接上起新的后台 goroutine。用 stopLoops 是否被设置来判断 Start 有没有真的起东西。
func TestAssetChannelStartAfterCloseIsNoop(t *testing.T) {
	ch := &AssetChannel{}
	ch.Close()
	ch.Start(context.Background(), nil, true)
	if ch.stopLoops != nil {
		t.Error("Close 之后 Start 不得再起任何后台 goroutine")
	}
	ch.Close() // 幂等
}
