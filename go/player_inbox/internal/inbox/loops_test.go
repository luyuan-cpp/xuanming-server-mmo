package inbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"player_inbox/internal/metrics"

	inboxpb "proto/player_inbox"
	"shared/drainproof"
)

// fakeMaintenance 记录每类后台操作被调用的次数与参数。
type fakeMaintenance struct {
	mu             sync.Mutex
	dueScans       []uint32 // shard
	dueBefore      []uint64
	resends        []NotifyDue
	gaugeScans     int
	gaugeNow       []uint64
	gaugeCuts      []GaugeCutoffs
	due            map[uint32][]NotifyDue
	refundScans    []uint32 // shard
	refundNow      []uint64
	refundDue      map[uint32][]*inboxpb.PlayerInboxGiftRefundRow
	relayed        []*inboxpb.PlayerInboxGiftRefundRow
	revokeScans    []uint32 // shard
	revokeNow      []uint64
	revokeDue      map[uint32][]*inboxpb.PlayerInboxGiftLedgerRow
	revoked        []*inboxpb.PlayerInboxGiftLedgerRow
	oldestTerminal map[uint32]uint64 // 分片 → 最早终态行的 updated_ms;缺席 = 这片没有终态行
	oldestErr      error             // 非 nil = 定起点的读一律失败
	clears         []payloadClear
	clearResult    func(payloadClear) (int64, error) // nil = 每条都没改满(回 0)
	calls          atomic.Int64
}

// payloadClear 是一次 ClearTerminalPayloads 的参数。
type payloadClear struct {
	shard        uint32
	fromMs, toMs uint64
}

func (f *fakeMaintenance) OldestTerminalUpdatedMs(_ context.Context, shard uint32) (uint64, bool, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	ms, ok := f.oldestTerminal[shard]
	return ms, ok, f.oldestErr
}

func (f *fakeMaintenance) ClearTerminalPayloads(_ context.Context, shard uint32, fromMs, toMs uint64, limit int) (int64, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit != payloadClearBatch {
		return 0, fmt.Errorf("limit = %d", limit)
	}
	call := payloadClear{shard: shard, fromMs: fromMs, toMs: toMs}
	f.clears = append(f.clears, call)
	if f.clearResult != nil {
		return f.clearResult(call)
	}
	return 0, nil
}

func (f *fakeMaintenance) DueGiftRefunds(_ context.Context, shard uint32, nowMs uint64, limit int) ([]*inboxpb.PlayerInboxGiftRefundRow, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit != giftRefundPerShardLimit {
		return nil, fmt.Errorf("limit = %d", limit)
	}
	f.refundScans = append(f.refundScans, shard)
	f.refundNow = append(f.refundNow, nowMs)
	return f.refundDue[shard], nil
}

func (f *fakeMaintenance) RelayGiftRefund(_ context.Context, row *inboxpb.PlayerInboxGiftRefundRow) string {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.relayed = append(f.relayed, row)
	return giftRefundDelivered
}

func (f *fakeMaintenance) DueGiftRevokes(_ context.Context, shard uint32, nowMs uint64, limit int) ([]*inboxpb.PlayerInboxGiftLedgerRow, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit != giftRevokePerShardLimit {
		return nil, fmt.Errorf("limit = %d", limit)
	}
	f.revokeScans = append(f.revokeScans, shard)
	f.revokeNow = append(f.revokeNow, nowMs)
	return f.revokeDue[shard], nil
}

func (f *fakeMaintenance) RelayGiftRevoke(_ context.Context, row *inboxpb.PlayerInboxGiftLedgerRow) string {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, row)
	return giftRevokeDelivered
}

func (f *fakeMaintenance) DueNotifications(_ context.Context, shard uint32, dueBeforeMs uint64, _ int) ([]NotifyDue, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dueScans = append(f.dueScans, shard)
	f.dueBefore = append(f.dueBefore, dueBeforeMs)
	return f.due[shard], nil
}

func (f *fakeMaintenance) ResendNotify(_ context.Context, d NotifyDue) NotifyResult {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resends = append(f.resends, d)
	return NotifySent
}

func (f *fakeMaintenance) ScanGauges(_ context.Context, nowMs uint64, cut GaugeCutoffs) (metrics.ScanGauges, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gaugeScans++
	f.gaugeNow = append(f.gaugeNow, nowMs)
	f.gaugeCuts = append(f.gaugeCuts, cut)
	return metrics.ScanGauges{OpenItems: 3}, nil
}

// fakeOwnership 是固定的分片归属。
type fakeOwnership struct {
	shards []uint32
	ready  bool
}

func (f fakeOwnership) OwnedShards() ([]uint32, bool) { return f.shards, f.ready }

func testLoopConfig() LoopConfig {
	return LoopConfig{NotifyInterval: time.Millisecond, GaugeInterval: time.Millisecond}
}

func fixedNow() time.Time { return time.UnixMilli(int64(testNowMs)) }

// TestLoopsNeverRunWithoutLeadership:选主没当选,补发、gauge 都不执行(设计 §6.3、§10:只在领导者上跑)。
func TestLoopsNeverRunWithoutLeadership(t *testing.T) {
	store := &fakeMaintenance{}
	follower := func(ctx context.Context, _ func(context.Context)) { <-ctx.Done() } // 永远当跟随者
	l, err := NewLoops(store, testLoopConfig(), follower, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	time.Sleep(50 * time.Millisecond) // 足以跑几十个 1ms 间隔 —— 如果它会跑的话
	cancel()
	<-done
	if n := store.calls.Load(); n != 0 {
		t.Fatalf("跟随者执行了 %d 次后台操作", n)
	}
}

// TestLoopsRunWhileLeaderAndStopOnLoss:当选后补发、gauge 都跑,并各报活性;任期结束 whileLeader 等全部轮次退出才返回,
// 活性序列随之删掉(留着旧时刻会被停摆告警当成停住的循环)。
func TestLoopsRunWhileLeaderAndStopOnLoss(t *testing.T) {
	store := &fakeMaintenance{}
	leaderCtx, loseLeadership := context.WithCancel(context.Background())
	returned := make(chan struct{})
	campaign := func(ctx context.Context, whileLeader func(context.Context)) {
		whileLeader(leaderCtx)
		close(returned)
		<-ctx.Done()
	}
	l, err := NewLoops(store, testLoopConfig(), campaign, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for {
		store.mu.Lock()
		ok := len(store.dueScans) > 0 && store.gaugeScans > 0
		store.mu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("当选后 5s 内各循环没有全部跑过")
		}
		time.Sleep(time.Millisecond)
	}
	live := metrics.LoopLive.For("player_inbox.gauges")
	if _, ok := live.Value(); !ok {
		t.Fatal("任期内的扫描循环没有报活性")
	}
	loseLeadership()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("丢失领导权后 whileLeader 没有返回")
	}
	if _, ok := live.Value(); ok {
		t.Fatal("卸任后扫描循环的活性序列还在")
	}
	after := store.calls.Load()
	time.Sleep(20 * time.Millisecond)
	if store.calls.Load() != after {
		t.Fatal("whileLeader 返回之后仍有后台操作在执行")
	}
}

// TestNotifyRoundScansAllShardsWithGrace:补发一轮按 64 个分片轮转,只扫 now−5s 之前到期的行,并逐条补发。
func TestNotifyRoundScansAllShardsWithGrace(t *testing.T) {
	store := &fakeMaintenance{due: map[uint32][]NotifyDue{
		3:  {{PlayerID: 3, Domain: gmDomain, NextSeq: 10}},
		63: {{PlayerID: 127, Domain: gmDomain, NextSeq: 20}, {PlayerID: 191, Domain: gmDomain, NextSeq: 30}},
	}}
	l, err := NewLoops(store, testLoopConfig(), func(context.Context, func(context.Context)) {}, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	l.notifyRound(context.Background())
	if len(store.dueScans) != ShardCount {
		t.Fatalf("扫了 %d 个分片,want %d", len(store.dueScans), ShardCount)
	}
	for _, before := range store.dueBefore {
		if before != testNowMs-5000 {
			t.Fatalf("dueBefore = %d, want now-5000 = %d", before, testNowMs-5000)
		}
	}
	if len(store.resends) != 3 {
		t.Fatalf("补发 %d 条,want 3", len(store.resends))
	}
	// 令牌必须是读出时的 next_seq,原样传给 CAS。
	if store.resends[1].NextSeq != 20 || store.resends[2].NextSeq != 30 {
		t.Fatalf("补发令牌 = %+v", store.resends)
	}
}

// TestGiftRefundRoundScansAllShards:退款补投一轮按 64 个分片轮转,只取 next_attempt_ms ≤ now 的行(按 now 扫),逐笔交给 RelayGiftRefund。
func TestGiftRefundRoundScansAllShards(t *testing.T) {
	store := &fakeMaintenance{refundDue: map[uint32][]*inboxpb.PlayerInboxGiftRefundRow{
		5:  {{Shard: 5, SenderPlayerId: 5, GiftId: 1}},
		62: {{Shard: 62, SenderPlayerId: 126, GiftId: 2}, {Shard: 62, SenderPlayerId: 190, GiftId: 3}},
	}}
	l, err := NewLoops(store, testLoopConfig(), func(context.Context, func(context.Context)) {}, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	l.giftRefundRound(context.Background())
	if len(store.refundScans) != ShardCount {
		t.Fatalf("扫了 %d 个分片,want %d", len(store.refundScans), ShardCount)
	}
	for _, now := range store.refundNow {
		if now != testNowMs {
			t.Fatalf("到期截止 = %d, want now = %d", now, testNowMs)
		}
	}
	if len(store.relayed) != 3 || store.relayed[0].GetGiftId() != 1 || store.relayed[2].GetGiftId() != 3 {
		t.Fatalf("补投 %+v,want 礼单 1、2、3", store.relayed)
	}
}

// TestGiftRevokeRoundScansAllShards:撤回一轮按 64 个分片轮转,只取 revoke_due_ms ≤ now 的行(按 now 扫),逐行交给 RelayGiftRevoke。
func TestGiftRevokeRoundScansAllShards(t *testing.T) {
	store := &fakeMaintenance{revokeDue: map[uint32][]*inboxpb.PlayerInboxGiftLedgerRow{
		3:  {{Shard: 3, SenderPlayerId: 3, GiftId: 7}},
		63: {{Shard: 63, SenderPlayerId: 127, GiftId: 8}},
	}}
	l, err := NewLoops(store, testLoopConfig(), func(context.Context, func(context.Context)) {}, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	l.giftRevokeRound(context.Background())
	if len(store.revokeScans) != ShardCount {
		t.Fatalf("扫了 %d 个分片,want %d", len(store.revokeScans), ShardCount)
	}
	for _, now := range store.revokeNow {
		if now != testNowMs {
			t.Fatalf("到期截止 = %d, want now = %d", now, testNowMs)
		}
	}
	if len(store.revoked) != 2 || store.revoked[0].GetGiftId() != 7 || store.revoked[1].GetGiftId() != 8 {
		t.Fatalf("撤回 %+v,want 礼单 7、8", store.revoked)
	}
}

// TestGaugeRoundCutoffs:扫描型 gauge 的两个截止都按 now 算 —— 提醒积压 = 悬了 5 分钟以上;
// 已投递未确认的告警口径只看最后投递在 24 小时内的行,更早的归入 delivered_unacked_stale(评审 M4)。
func TestGaugeRoundCutoffs(t *testing.T) {
	store := &fakeMaintenance{}
	l, err := NewLoops(store, testLoopConfig(), func(context.Context, func(context.Context)) {}, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	l.gaugeRound(context.Background())
	want := GaugeCutoffs{
		NotifyOverdueBeforeMs:  testNowMs - uint64((5 * time.Minute).Milliseconds()),
		DeliveredStaleBeforeMs: testNowMs - uint64((24 * time.Hour).Milliseconds()),
	}
	if len(store.gaugeCuts) != 1 || store.gaugeCuts[0] != want || store.gaugeNow[0] != testNowMs {
		t.Fatalf("ScanGauges(now=%v, cut=%+v), want now=%d cut=%+v", store.gaugeNow, store.gaugeCuts, testNowMs, want)
	}
	if metrics.ScanGaugesReading.LastSuccessUnix() == 0 {
		t.Fatal("扫成一轮要记下刷新时刻,否则扫描停了没人知道")
	}
	// 时钟早于窗口(只可能是测试或时钟错乱):截止取 0,不下溢成一个巨大的数。
	if got := gaugeCutoffs(uint64((time.Hour).Milliseconds())); got.DeliveredStaleBeforeMs != 0 ||
		got.NotifyOverdueBeforeMs != uint64((55*time.Minute).Milliseconds()) {
		t.Fatalf("gaugeCutoffs(1h) = %+v", got)
	}
}

// TestNewLoopsValidates:间隔必须为正,置空保留期不能为负(0 = 不置空);缺 store 或选主函数拒绝。
func TestNewLoopsValidates(t *testing.T) {
	campaign := func(context.Context, func(context.Context)) {}
	store := &fakeMaintenance{}
	bad := []func(c *LoopConfig){
		func(c *LoopConfig) { c.NotifyInterval = 0 },
		func(c *LoopConfig) { c.GaugeInterval = -1 },
		func(c *LoopConfig) { c.TerminalPayloadRetention = -1 },
	}
	for i, mutate := range bad {
		cfg := testLoopConfig()
		mutate(&cfg)
		if _, err := NewLoops(store, cfg, campaign, fixedNow); err == nil {
			t.Errorf("第 %d 个非法配置应被拒绝", i)
		}
	}
	if _, err := NewLoops(store, testLoopConfig(), campaign, fixedNow); err != nil {
		t.Errorf("合法配置应通过: %v", err)
	}
	if _, err := NewLoops(nil, testLoopConfig(), campaign, fixedNow); err == nil {
		t.Error("缺 store 应被拒绝")
	}
	if _, err := NewLoops(store, testLoopConfig(), nil, fixedNow); err == nil {
		t.Error("缺选主函数应被拒绝")
	}
}

// ── 终态载荷置空 ─────────────────────────────────────────────────────────────

func newPayloadClearLoops(t *testing.T, store *fakeMaintenance, nowMs *uint64) *Loops {
	t.Helper()
	cfg := testLoopConfig()
	cfg.TerminalPayloadRetention = 14 * 24 * time.Hour
	l, err := NewLoops(store, cfg, func(context.Context, func(context.Context)) {},
		func() time.Time { return time.UnixMilli(int64(*nowMs)) })
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// 游标从这片最早的终态行起,一天一窗清到截止点(now − 保留期),最后一窗截在截止点;追上之后不再发语句,
// 时间往前走多少就只清多少。
func TestPayloadClearRoundWalksDayWindowsFromOldestToCutoff(t *testing.T) {
	const day = uint64(24 * time.Hour / time.Millisecond)
	now := testNowMs
	cutoff := now - 14*day
	oldest := cutoff - 2*day - day/2
	store := &fakeMaintenance{oldestTerminal: map[uint32]uint64{7: oldest}}
	l := newPayloadClearLoops(t, store, &now)
	l.Ownership = fakeOwnership{shards: []uint32{7}, ready: true}
	cursors := &payloadClearCursors{}

	l.payloadClearRound(context.Background(), cursors)
	want := []payloadClear{{7, oldest, oldest + day}, {7, oldest + day, oldest + 2*day}, {7, oldest + 2*day, cutoff}}
	if !slices.Equal(store.clears, want) {
		t.Fatalf("窗口 = %v, want %v", store.clears, want)
	}
	if cursors.byShard[7] != cutoff {
		t.Fatalf("游标 = %d, want 截止点 %d", cursors.byShard[7], cutoff)
	}

	l.payloadClearRound(context.Background(), cursors)
	if len(store.clears) != 3 {
		t.Fatalf("已追上截止点时不该再发语句,又发了 %v", store.clears[3:])
	}
	now += 10 * 60 * 1000
	l.payloadClearRound(context.Background(), cursors)
	if got := store.clears[3:]; !slices.Equal(got, []payloadClear{{7, cutoff, cutoff + 10*60*1000}}) {
		t.Fatalf("时间前进 10 分钟只该清这 10 分钟: %v", got)
	}
}

// 一窗改满一批说明窗里可能还有没清的行:原窗再来,没改满才前移。
func TestPayloadClearRoundRepeatsAWindowThatFilledTheBatch(t *testing.T) {
	const day = uint64(24 * time.Hour / time.Millisecond)
	now := testNowMs
	cutoff := now - 14*day
	store := &fakeMaintenance{oldestTerminal: map[uint32]uint64{3: cutoff - day/2}}
	full := 2
	store.clearResult = func(payloadClear) (int64, error) {
		if full > 0 {
			full--
			return payloadClearBatch, nil
		}
		return 1, nil
	}
	l := newPayloadClearLoops(t, store, &now)
	l.Ownership = fakeOwnership{shards: []uint32{3}, ready: true}
	l.payloadClearRound(context.Background(), &payloadClearCursors{})
	w := payloadClear{3, cutoff - day/2, cutoff}
	if !slices.Equal(store.clears, []payloadClear{w, w, w}) {
		t.Fatalf("改满两批应原窗重来两次: %v", store.clears)
	}
}

// 没就绪不碰库;这片没有终态行时游标不定,下一轮再查起点;只清本副本负责的分片,起跑分片逐轮前移。
func TestPayloadClearRoundOwnershipAndRotation(t *testing.T) {
	now := testNowMs
	store := &fakeMaintenance{oldestTerminal: map[uint32]uint64{}}
	l := newPayloadClearLoops(t, store, &now)
	cursors := &payloadClearCursors{}

	l.Ownership = fakeOwnership{shards: []uint32{1, 2, 3}, ready: false}
	l.payloadClearRound(context.Background(), cursors)
	if store.calls.Load() != 0 {
		t.Fatalf("成员表没就绪时不该碰库,调用了 %d 次", store.calls.Load())
	}

	l.Ownership = fakeOwnership{shards: []uint32{1, 2, 3}, ready: true}
	l.payloadClearRound(context.Background(), cursors)
	if len(store.clears) != 0 || cursors.byShard[1] != 0 {
		t.Fatalf("没有终态行的分片不该发置空、不该定游标: clears=%v cursor=%d", store.clears, cursors.byShard[1])
	}

	const day = uint64(24 * time.Hour / time.Millisecond)
	cutoff := now - 14*day
	for _, shard := range []uint32{1, 2, 3, 9} {
		store.oldestTerminal[shard] = cutoff - 1
	}
	l.payloadClearRound(context.Background(), cursors)
	first := []uint32{store.clears[0].shard}
	for _, shard := range []uint32{1, 2, 3} {
		cursors.byShard[shard] = 0 // 让下一轮每片都再发一条,好看起跑顺序
	}
	l.payloadClearRound(context.Background(), cursors)
	first = append(first, store.clears[3].shard)
	// 没就绪的一轮不算(没走到起跑);就绪的头一轮起于第 1 个(分片 1),之后两轮依次起于分片 2、分片 3。
	if !slices.Equal(first, []uint32{2, 3}) {
		t.Fatalf("起跑分片应逐轮前移: %v", first)
	}
	for _, c := range store.clears {
		if c.shard == 9 {
			t.Fatalf("不负责的分片 9 被清了: %v", store.clears)
		}
	}
}

// 写失败:这一片的游标停在出错的窗口,本轮后面的分片不再清(下一轮从这里重来)。
func TestPayloadClearRoundStopsAtTheFirstError(t *testing.T) {
	const day = uint64(24 * time.Hour / time.Millisecond)
	now := testNowMs
	cutoff := now - 14*day
	store := &fakeMaintenance{oldestTerminal: map[uint32]uint64{4: cutoff - 2*day, 5: cutoff - 2*day}}
	store.clearResult = func(c payloadClear) (int64, error) {
		if c.fromMs == cutoff-day {
			return 0, errors.New("tidb unavailable")
		}
		return 0, nil
	}
	l := newPayloadClearLoops(t, store, &now)
	l.RelayAdmission = drainproof.New()
	l.Ownership = fakeOwnership{shards: []uint32{4, 5}, ready: true}
	cursors := &payloadClearCursors{}
	l.payloadClearRound(context.Background(), cursors)
	l.RelayAdmission.CloseAdmission()
	if err := l.RelayAdmission.Wait(context.Background()); !errors.Is(err, drainproof.ErrHold) {
		t.Fatalf("写失败结局未知,应挡住排空证明: %v", err)
	}
	if cursors.byShard[4] != cutoff-day {
		t.Fatalf("游标应停在出错的窗口起点 %d,实际 %d", cutoff-day, cursors.byShard[4])
	}
	for _, c := range store.clears {
		if c.shard == 5 {
			t.Fatalf("出错之后本轮不该再清别的分片: %v", store.clears)
		}
	}
}

// 定起点的读失败:没有写,不挡排空证明;本轮就此停下,游标不动。
func TestPayloadClearRoundReadFailureDoesNotHold(t *testing.T) {
	now := testNowMs
	store := &fakeMaintenance{oldestErr: errors.New("tidb unavailable")}
	l := newPayloadClearLoops(t, store, &now)
	l.RelayAdmission = drainproof.New()
	l.Ownership = fakeOwnership{shards: []uint32{4, 5}, ready: true}
	cursors := &payloadClearCursors{}
	l.payloadClearRound(context.Background(), cursors)
	if store.calls.Load() != 1 || len(store.clears) != 0 || cursors.byShard[4] != 0 {
		t.Fatalf("读失败应停在第一片、不发写: calls=%d clears=%v cursor=%d", store.calls.Load(), store.clears, cursors.byShard[4])
	}
	l.RelayAdmission.CloseAdmission()
	if err := l.RelayAdmission.Wait(context.Background()); err != nil {
		t.Fatalf("只读失败不该挡住排空证明: %v", err)
	}
}

// 离轮次截止不足一条语句的预算就不再发写:被轮次超时截断的 UPDATE 结局未知。
func TestHasStatementBudget(t *testing.T) {
	if !hasStatementBudget(context.Background()) {
		t.Fatal("没有截止的 ctx 预算无限")
	}
	short, cancel := context.WithTimeout(context.Background(), payloadClearStatementBudget/2)
	defer cancel()
	if hasStatementBudget(short) {
		t.Fatal("离截止不足一条语句的预算时不该再发写")
	}
	long, cancelLong := context.WithTimeout(context.Background(), 2*payloadClearStatementBudget)
	defer cancelLong()
	if !hasStatementBudget(long) {
		t.Fatal("预算够时应能发写")
	}
}
