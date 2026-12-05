package auditoutbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"db/internal/metrics"

	storepb "proto/player_store"
	"shared/authoritysql"
	"shared/drainproof"
	"shared/workshard"
)

const (
	txlogKind    = storepb.PlayerAuditKind_PLAYER_AUDIT_KIND_TRANSACTION_LOG
	snapshotKind = storepb.PlayerAuditKind_PLAYER_AUDIT_KIND_PLAYER_SNAPSHOT
	testStorage  = uint32(1000000)
)

// fakeOutbox 是内存里的一个存档库发件箱,带一张和 GET_LOCK 语义相同的锁表(每片至多一个持有者,不等待)。
// 几个 Relay 共用同一个 fakeOutbox,就是几个 go/db 副本连同一个库。
type fakeOutbox struct {
	mu    sync.Mutex
	rows  map[unitKind][]Row
	locks map[uint32]string
	// probes 记每片被探测的次数。
	probes    map[uint32]int
	deleteErr error
	// onProbe 非 nil 时每次探测都调一次(在锁内,只许推进假时钟之类不碰 fakeOutbox 的事)。
	onProbe func()
}

type unitKind struct {
	shard uint32
	kind  storepb.PlayerAuditKind
}

func newFakeOutbox() *fakeOutbox {
	return &fakeOutbox{rows: map[unitKind][]Row{}, locks: map[uint32]string{}, probes: map[uint32]int{}}
}

// add 按主键序插入行。
func (f *fakeOutbox) add(shard uint32, kind storepb.PlayerAuditKind, rows ...Row) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := unitKind{shard: shard, kind: kind}
	f.rows[key] = append(f.rows[key], rows...)
	slices.SortFunc(f.rows[key], func(a, b Row) int { return compareRowKey(a.Key(), b.Key()) })
}

// drop 删掉一片里的这些记录(模拟分工切换的窗口里别的副本已经投出并删掉)。
func (f *fakeOutbox) drop(shard uint32, kind storepb.PlayerAuditKind, recordIDs ...uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := unitKind{shard: shard, kind: kind}
	f.rows[key] = slices.DeleteFunc(f.rows[key], func(row Row) bool { return slices.Contains(recordIDs, row.RecordID) })
}

func (f *fakeOutbox) remaining(shard uint32, kind storepb.PlayerAuditKind) []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []uint64
	for _, row := range f.rows[unitKind{shard: shard, kind: kind}] {
		ids = append(ids, row.RecordID)
	}
	return ids
}

func (f *fakeOutbox) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, rows := range f.rows {
		n += len(rows)
	}
	return n
}

func (f *fakeOutbox) probeCount(shard uint32) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probes[shard]
}

// store 返回 holder 这个副本看到的 Store。
func (f *fakeOutbox) store(holder string) Store { return &fakeStore{outbox: f, holder: holder} }

type fakeStore struct {
	outbox *fakeOutbox
	holder string
}

func (s *fakeStore) Oldest(_ context.Context, shard uint32, kind storepb.PlayerAuditKind, from uint64) (uint64, bool, error) {
	f := s.outbox
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes[shard]++
	if f.onProbe != nil {
		f.onProbe()
	}
	for _, row := range f.rows[unitKind{shard: shard, kind: kind}] {
		if row.CreatedMs >= from {
			return row.CreatedMs, true, nil
		}
	}
	return 0, false, nil
}

func (s *fakeStore) LockUnit(_ context.Context, shard uint32) (UnitLock, bool, error) {
	f := s.outbox
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, busy := f.locks[shard]; busy {
		return nil, false, nil
	}
	f.locks[shard] = s.holder
	return &fakeLock{outbox: f, shard: shard}, true, nil
}

type fakeLock struct {
	outbox   *fakeOutbox
	shard    uint32
	released bool
}

func (l *fakeLock) Read(_ context.Context, kind storepb.PlayerAuditKind, from uint64, limit int) ([]Row, error) {
	f := l.outbox
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Row
	for _, row := range f.rows[unitKind{shard: l.shard, kind: kind}] {
		if row.CreatedMs >= from && len(out) < limit {
			out = append(out, row)
		}
	}
	return out, nil
}

func (l *fakeLock) ReadAfter(_ context.Context, kind storepb.PlayerAuditKind, after RowKey, limit int) ([]Row, error) {
	f := l.outbox
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Row
	for _, row := range f.rows[unitKind{shard: l.shard, kind: kind}] {
		if compareRowKey(row.Key(), after) > 0 && len(out) < limit {
			out = append(out, row)
		}
	}
	return out, nil
}

func (l *fakeLock) ReadKeys(_ context.Context, kind storepb.PlayerAuditKind, keys []RowKey) ([]Row, error) {
	f := l.outbox
	f.mu.Lock()
	defer f.mu.Unlock()
	want := make(map[RowKey]bool, len(keys))
	for _, key := range keys {
		want[key] = true
	}
	var out []Row
	for _, row := range f.rows[unitKind{shard: l.shard, kind: kind}] {
		if want[row.Key()] {
			out = append(out, row)
		}
	}
	return out, nil
}

func (l *fakeLock) Delete(_ context.Context, kind storepb.PlayerAuditKind, rows []Row) error {
	f := l.outbox
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	gone := make(map[RowKey]bool, len(rows))
	for _, row := range rows {
		gone[row.Key()] = true
	}
	key := unitKind{shard: l.shard, kind: kind}
	f.rows[key] = slices.DeleteFunc(f.rows[key], func(row Row) bool { return gone[row.Key()] })
	return nil
}

func (l *fakeLock) Release() {
	f := l.outbox
	f.mu.Lock()
	defer f.mu.Unlock()
	if l.released {
		panic("lock released twice")
	}
	l.released = true
	delete(f.locks, l.shard)
}

// fakeProducer 记下每条记录被确认的次数。fail 回非 nil 的行算没投成。
type fakeProducer struct {
	mu      sync.Mutex
	acked   map[uint64]int
	fail    func(kind storepb.PlayerAuditKind, row Row) error
	calls   int
	started chan struct{} // 非 nil:每次调用先通知一次
	proceed chan struct{} // 非 nil:通知之后等它放行
}

func newFakeProducer() *fakeProducer { return &fakeProducer{acked: map[uint64]int{}} }

func (p *fakeProducer) Produce(_ context.Context, kind storepb.PlayerAuditKind, rows []Row) []error {
	if p.started != nil {
		p.started <- struct{}{}
	}
	if p.proceed != nil {
		<-p.proceed
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	errs := make([]error, len(rows))
	for i, row := range rows {
		if p.fail != nil {
			if err := p.fail(kind, row); err != nil {
				errs[i] = err
				continue
			}
		}
		p.acked[row.RecordID]++
	}
	return errs
}

func (p *fakeProducer) ackCount(recordID uint64) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.acked[recordID]
}

// fakeClock 是单测的墙钟,只在测试 goroutine 里推进。
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newClock() *fakeClock { return &fakeClock{now: time.UnixMilli(1_800_000_000_000)} }

// rowsAt 造 n 行,created_ms 都是 createdMs,记录号从 firstRecord 起。
func rowsAt(createdMs uint64, firstRecord uint64, n int) []Row {
	rows := make([]Row, n)
	for i := range rows {
		rows[i] = Row{CreatedMs: createdMs, PlayerID: 7, RecordID: firstRecord + uint64(i), Payload: []byte("entry")}
	}
	return rows
}

func newTestRelay(t *testing.T, outbox *fakeOutbox, holder string, producer Producer, clock *fakeClock, mutate func(*Options)) *Relay {
	t.Helper()
	opts := Options{
		StorageIDs: func() []uint32 { return []uint32{testStorage} },
		Open:       func(context.Context, uint32) (Store, error) { return outbox.store(holder), nil },
		Producer:   producer,
		Interval:   time.Second,
		Now:        clock.Now,
		Jitter:     func() float64 { return 1 },
	}
	if mutate != nil {
		mutate(&opts)
	}
	relay, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return relay
}

// Kafka 没确认的行不删;确认之后才删,而且只删一次。整次调用失败(Kafka 不可用)时整轮退避。
func TestRelay_DeletesOnlyAfterKafkaAcknowledges(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(5, txlogKind, rowsAt(nowMs-1000, 1, 3)...)
	producer := newFakeProducer()
	producer.fail = func(storepb.PlayerAuditKind, Row) error { return fmt.Errorf("%w: broker down", ErrProduceCallFailed) }
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	result := relay.Pass(context.Background())
	if !result.ProduceFailed || result.Forwarded != 0 {
		t.Fatalf("result = %+v, want a failed produce with nothing forwarded", result)
	}
	if got := outbox.remaining(5, txlogKind); !slices.Equal(got, []uint64{1, 2, 3}) {
		t.Fatalf("rows not acknowledged by Kafka must stay, remaining = %v", got)
	}
	if delay := relay.delayAfter(result); delay != backoffMin {
		t.Fatalf("first backoff = %v, want %v", delay, backoffMin)
	}

	producer.fail = nil
	result = relay.Pass(context.Background())
	if result.ProduceFailed || result.Forwarded != 3 {
		t.Fatalf("result = %+v, want 3 forwarded", result)
	}
	if got := outbox.remaining(5, txlogKind); len(got) != 0 {
		t.Fatalf("acknowledged rows must be deleted, remaining = %v", got)
	}
	for record := uint64(1); record <= 3; record++ {
		if n := producer.ackCount(record); n != 1 {
			t.Fatalf("record %d acknowledged %d times, want 1", record, n)
		}
	}
}

// 一批里个别行被拒:投成功的照删,被拒的停放,不退避;到了重试时刻只重投被拒的那行。
func TestRelay_PartialFailureKeepsOnlyTheUnacknowledgedRows(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(2, txlogKind, rowsAt(nowMs-1000, 1, 3)...)
	producer := newFakeProducer()
	producer.fail = func(_ storepb.PlayerAuditKind, row Row) error {
		if row.RecordID == 2 {
			return errors.New("record rejected")
		}
		return nil
	}
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	result := relay.Pass(context.Background())
	if result.ProduceFailed || result.Forwarded != 2 || result.Rejected != 1 {
		t.Fatalf("result = %+v, want 2 forwarded, 1 rejected and no backoff", result)
	}
	if got := outbox.remaining(2, txlogKind); !slices.Equal(got, []uint64{2}) {
		t.Fatalf("remaining = %v, want only the rejected record", got)
	}
	producer.fail = nil
	clock.Advance(parkedRetryDelay(1))
	relay.Pass(context.Background())
	if got := outbox.remaining(2, txlogKind); len(got) != 0 {
		t.Fatalf("remaining = %v after the retry", got)
	}
	if producer.ackCount(1) != 1 || producer.ackCount(2) != 1 || producer.ackCount(3) != 1 {
		t.Fatalf("acks = %v, want each record exactly once", producer.acked)
	}
}

// 一个单位排头的一批整次投递调用失败(比如这一批有发往一个挂起分区的行,整次调用等到超时),而 Kafka 别的地方是好的:
// 这一轮照旧在它身上停下并退避,但下一轮从它后面的单位起,排在它后面的单位不会一直轮不到;它自己每轮末尾再试一次。
func TestRelay_AUnitThatCannotProduceGoesToTheBackOfTheLine(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	const stuckShard, healthyShard = uint32(2), uint32(5)
	outbox.add(stuckShard, txlogKind, rowsAt(nowMs-1000, 20, 3)...)
	outbox.add(healthyShard, txlogKind, rowsAt(nowMs-1000, 50, 3)...)
	producer := newFakeProducer()
	stuck := true
	producer.fail = func(_ storepb.PlayerAuditKind, row Row) error {
		if stuck && row.RecordID >= 20 && row.RecordID < 30 {
			return fmt.Errorf("%w: a partition leader does not answer", ErrProduceCallFailed)
		}
		return nil
	}
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	// 第一轮:按片号升序先轮到投不动的那一片,整轮在它身上停下,后面的片还没轮到。
	result := relay.Pass(context.Background())
	if !result.ProduceFailed || result.Forwarded != 0 {
		t.Fatalf("first pass = %+v, want a failed produce with nothing forwarded", result)
	}
	if got := outbox.remaining(healthyShard, txlogKind); len(got) != 3 {
		t.Fatalf("the first pass stops at the stuck unit, remaining of the later unit = %v", got)
	}

	// 第二轮:从它后面的单位起,后面那一片投完;绕回来它还是投不动,仍报投递失败(照旧退避),行都留着。
	result = relay.Pass(context.Background())
	if !result.ProduceFailed || result.Forwarded != 3 {
		t.Fatalf("second pass = %+v, want the later unit forwarded and the stuck unit failing again", result)
	}
	if got := outbox.remaining(healthyShard, txlogKind); len(got) != 0 {
		t.Fatalf("a unit behind the stuck one must not starve, remaining = %v", got)
	}
	if got := outbox.remaining(stuckShard, txlogKind); !slices.Equal(got, []uint64{20, 21, 22}) {
		t.Fatalf("rows that were never acknowledged must stay, remaining = %v", got)
	}

	// 恢复之后:投不动的那一片照常投完,每条记录只确认一次。
	stuck = false
	result = relay.Pass(context.Background())
	if result.ProduceFailed || result.Forwarded != 3 {
		t.Fatalf("third pass = %+v, want the recovered unit forwarded", result)
	}
	if got := outbox.total(); got != 0 {
		t.Fatalf("outbox must be empty after recovery, %d row(s) left", got)
	}
	for _, record := range []uint64{20, 21, 22, 50, 51, 52} {
		if n := producer.ackCount(record); n != 1 {
			t.Fatalf("record %d acknowledged %d times, want 1", record, n)
		}
	}
}

// 发往一个不可用分区的行被逐行拒收:停放、按自己的退避重试,同一片里排在它们后面的行这一轮照投(不排头阻塞);
// 分区恢复之后停放的行投出,扫描不再把停放的行交给 Kafka,每条记录只确认一次,停放数回到 0。
func TestRelay_RejectedRowsAreParkedAndTheRestOfTheShardKeepsFlowing(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	const shard = uint32(3)
	outbox.add(shard, snapshotKind, rowsAt(nowMs-1000, 1, 10)...) // 玩家 7:发往不可用的分区
	healthy := rowsAt(nowMs-900, 11, 3)
	for i := range healthy {
		healthy[i].PlayerID = 8
	}
	outbox.add(shard, snapshotKind, healthy...)
	producer := newFakeProducer()
	partitionDown := true
	producer.fail = func(_ storepb.PlayerAuditKind, row Row) error {
		if partitionDown && row.PlayerID == 7 {
			return errors.New("leader not available")
		}
		return nil
	}
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	// 快照一批 8 行:头一批全被拒,接着往后读的第二批里玩家 8 的 3 行照投。
	result := relay.Pass(context.Background())
	if result.ProduceFailed || result.Forwarded != 3 || result.Rejected != 10 {
		t.Fatalf("first pass = %+v, want the 3 rows behind the rejected ones forwarded without backoff", result)
	}
	if got := outbox.remaining(shard, snapshotKind); !slices.Equal(got, []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}) {
		t.Fatalf("remaining = %v, want only the rejected rows", got)
	}
	if got := gaugeValue(t, "db_audit_outbox_parked_rows"); got != 10 {
		t.Fatalf("parked rows = %v, want 10", got)
	}

	// 分区恢复、到了重试时刻:停放的行一轮重试一批(8 行),还有到时候的就报 More。
	partitionDown = false
	clock.Advance(parkedRetryDelay(1))
	result = relay.Pass(context.Background())
	if !result.More || result.Forwarded != snapshotBatch {
		t.Fatalf("second pass = %+v, want one retry batch and More", result)
	}
	relay.Pass(context.Background())
	if got := outbox.total(); got != 0 {
		t.Fatalf("%d row(s) left after the parked rows were retried", got)
	}
	for record := uint64(1); record <= 13; record++ {
		if n := producer.ackCount(record); n != 1 {
			t.Fatalf("record %d acknowledged %d times, want 1", record, n)
		}
	}
	if got := gaugeValue(t, "db_audit_outbox_parked_rows"); got != 0 {
		t.Fatalf("parked rows = %v after recovery, want 0", got)
	}
}

// 游标越过了停放的行、探测看不见它们,积压年龄照样算上它们:一直投不出去的行会让积压告警响。
func TestRelay_ParkedRowsCountTowardsTheBacklogAge(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	old := uint64(clock.Now().Add(-5 * time.Minute).UnixMilli())
	outbox.add(1, txlogKind, rowsAt(old, 1, 1)...)
	producer := newFakeProducer()
	producer.fail = func(storepb.PlayerAuditKind, Row) error { return errors.New("record rejected") }
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	relay.Pass(context.Background()) // 停放,游标推到「现在 − 余量」,越过了它
	relay.Pass(context.Background()) // 探测看不见它,也还没到重试时刻
	if got := labeledGaugeValue(t, "db_audit_outbox_oldest_pending_age_seconds", "kind", "transaction_log"); got != 300 {
		t.Fatalf("oldest pending age = %v, want 300 s from the parked row", got)
	}
}

// 停放的行仍被拒收时按被拒次数退避(1 秒起翻倍,封顶 30 秒),没到时候不重投;
// 一轮里只有被拒、一行都没投成时整轮也退避,不在故障期间一轮接一轮地重读重投。
func TestRelay_ParkedRowsBackOffOnTheirOwn(t *testing.T) {
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	for i, w := range want {
		if got := parkedRetryDelay(i + 1); got != w {
			t.Fatalf("retry delay after %d rejection(s) = %v, want %v", i+1, got, w)
		}
	}

	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(1, txlogKind, rowsAt(nowMs-1000, 1, 1)...)
	producer := newFakeProducer()
	producer.fail = func(storepb.PlayerAuditKind, Row) error { return errors.New("record rejected") }
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	result := relay.Pass(context.Background()) // 第 1 次被拒:1 秒后重试
	if !result.ProduceFailed || result.Rejected != 1 || result.Forwarded != 0 {
		t.Fatalf("result = %+v: rejections with nothing forwarded back off the whole loop", result)
	}
	clock.Advance(time.Second)
	relay.Pass(context.Background()) // 第 2 次被拒:2 秒后重试
	calls := producer.calls
	clock.Advance(time.Second)
	relay.Pass(context.Background())
	if producer.calls != calls {
		t.Fatal("a parked row must not be retried before its backoff ends")
	}
	clock.Advance(time.Second)
	relay.Pass(context.Background())
	if producer.calls != calls+1 {
		t.Fatalf("the parked row must be retried once its backoff ends, calls = %d, want %d", producer.calls, calls+1)
	}
}

// 停放的行在重试之前已经不在发件箱里(分工切换的窗口里别的副本投出并删掉了):出表,不重投。
func TestRelay_ParkedRowGoneFromTheOutboxIsForgotten(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(1, txlogKind, rowsAt(nowMs-1000, 1, 1)...)
	producer := newFakeProducer()
	producer.fail = func(storepb.PlayerAuditKind, Row) error { return errors.New("record rejected") }
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	relay.Pass(context.Background())
	outbox.drop(1, txlogKind, 1)
	producer.fail = nil
	clock.Advance(parkedRetryDelay(1))
	relay.Pass(context.Background())
	if producer.ackCount(1) != 0 || producer.calls != 1 {
		t.Fatalf("a row gone from the outbox must not be produced again: acks=%d calls=%d", producer.ackCount(1), producer.calls)
	}
	if got := gaugeValue(t, "db_audit_outbox_parked_rows"); got != 0 {
		t.Fatalf("parked rows = %v, want 0", got)
	}
}

// 本副本的停放行满了(maxParkedRows):新的被拒行不再停放,扫描停在第一条停不下的行上(退回排头阻塞),
// 它后面的行要等停放的行投出去腾出位置;不丢,恢复之后都投出、每条只一次。
func TestRelay_ParkingIsBoundedAndFallsBackToHeadOfLineBlocking(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(3, snapshotKind, rowsAt(nowMs-1000, 1, snapshotBatch)...) // 玩家 7:被拒
	behind := rowsAt(nowMs-900, 100, 1)
	behind[0].PlayerID = 8
	outbox.add(3, snapshotKind, behind...)
	producer := newFakeProducer()
	partitionDown := true
	producer.fail = func(_ storepb.PlayerAuditKind, row Row) error {
		if partitionDown && row.PlayerID == 7 {
			return errors.New("leader not available")
		}
		return nil
	}
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)
	relay.parkedRows = maxParkedRows - 2 // 模拟别的单位已经停放到只剩两个空位

	for pass := 1; pass <= 2; pass++ {
		relay.Pass(context.Background())
		if producer.ackCount(100) != 0 {
			t.Fatalf("pass %d: the row behind an unparkable rejected row must wait (head-of-line blocking)", pass)
		}
	}
	if relay.parkedRows != maxParkedRows {
		t.Fatalf("parked rows = %d, want the cap %d", relay.parkedRows, maxParkedRows)
	}

	partitionDown = false
	clock.Advance(parkedRetryDelay(1))
	for pass := 0; pass < 3 && outbox.total() > 0; pass++ {
		relay.Pass(context.Background())
	}
	if got := outbox.total(); got != 0 {
		t.Fatalf("%d row(s) left after recovery", got)
	}
	for _, record := range []uint64{1, 2, 3, 4, 5, 6, 7, 8, 100} {
		if n := producer.ackCount(record); n != 1 {
			t.Fatalf("record %d acknowledged %d times, want 1", record, n)
		}
	}
}

// 另一个实例持有一片的锁:这一片整轮不碰(不投、不删),别的片照常;锁放了之后这一片照常投。
func TestRelay_SkipsAUnitLockedByAnotherInstance(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(1, txlogKind, rowsAt(nowMs-1000, 10, 2)...)
	outbox.add(2, txlogKind, rowsAt(nowMs-1000, 20, 2)...)
	outbox.locks[1] = "other"
	producer := newFakeProducer()
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	relay.Pass(context.Background())
	if got := outbox.remaining(1, txlogKind); !slices.Equal(got, []uint64{10, 11}) {
		t.Fatalf("a unit locked by another instance must not be touched, remaining = %v", got)
	}
	if producer.ackCount(10) != 0 || producer.ackCount(11) != 0 {
		t.Fatal("rows of a locked unit must not be produced")
	}
	if got := outbox.remaining(2, txlogKind); len(got) != 0 {
		t.Fatalf("unlocked unit must be forwarded, remaining = %v", got)
	}

	delete(outbox.locks, 1)
	relay.Pass(context.Background())
	if got := outbox.remaining(1, txlogKind); len(got) != 0 {
		t.Fatalf("after the other instance released the lock, remaining = %v", got)
	}
}

// 两个副本都认为自己负责全部片(分工表变化的窗口),并发转发:每片的锁保证每条记录只被投一次,发件箱最后清空。
func TestRelay_ConcurrentReplicasForwardEachRecordOnce(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	record := uint64(1)
	for shard := uint32(0); shard < 16; shard++ {
		outbox.add(shard, txlogKind, rowsAt(nowMs-1000, record, 30)...)
		record += 30
		outbox.add(shard, snapshotKind, rowsAt(nowMs-1000, record, 5)...)
		record += 5
	}
	producer := newFakeProducer()
	relays := []*Relay{
		newTestRelay(t, outbox, "a", producer, clock, nil),
		newTestRelay(t, outbox, "b", producer, clock, nil),
	}
	var wg sync.WaitGroup
	for _, relay := range relays {
		wg.Add(1)
		go func(relay *Relay) {
			defer wg.Done()
			for pass := 0; pass < 20 && outbox.total() > 0; pass++ {
				relay.Pass(context.Background())
			}
		}(relay)
	}
	wg.Wait()
	if n := outbox.total(); n != 0 {
		t.Fatalf("%d rows left after both replicas drained the outbox", n)
	}
	for id := uint64(1); id < record; id++ {
		if n := producer.ackCount(id); n != 1 {
			t.Fatalf("record %d produced %d times, want exactly once", id, n)
		}
	}
	if len(outbox.locks) != 0 {
		t.Fatalf("locks still held: %v", outbox.locks)
	}
}

// 按最高随机权重哈希分工:两个副本各做各的片,不重叠、不遗漏;不负责的片连探测都不做。
func TestRelay_ShardOwnershipSplitsUnitsWithoutOverlap(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	for shard := uint32(0); shard < 16; shard++ {
		outbox.add(shard, txlogKind, rowsAt(nowMs-1000, uint64(shard)*100+1, 1)...)
	}
	members := []string{"replica-a", "replica-b"}
	producers := map[string]*fakeProducer{"replica-a": newFakeProducer(), "replica-b": newFakeProducer()}
	for _, self := range members {
		relay := newTestRelay(t, outbox, self, producers[self], clock, func(o *Options) {
			o.Owns = func(key string) bool { return workshard.Owns(self, key, members) }
		})
		relay.Pass(context.Background())
	}
	if n := outbox.total(); n != 0 {
		t.Fatalf("%d rows left: some unit is owned by nobody", n)
	}
	for shard := uint32(0); shard < 16; shard++ {
		// 只有负责的副本探测这一片(每种记录一次):不负责的片不读库。
		if got := outbox.probeCount(shard); got != kindCount {
			t.Fatalf("shard %d probed %d times, want %d (only by its owner)", shard, got, kindCount)
		}
		owner := workshard.Owner(UnitKey(testStorage, shard), members)
		record := uint64(shard)*100 + 1
		for _, self := range members {
			want := 0
			if self == owner {
				want = 1
			}
			if got := producers[self].ackCount(record); got != want {
				t.Fatalf("shard %d: %s produced record %d %d times, want %d (owner %s)", shard, self, record, got, want, owner)
			}
		}
	}
}

// 维护排空:RELAY 关了之后不再开始新的单位;Wait 等在途的那个单位做完才返回。
func TestRelay_DrainWaitsForTheInFlightUnitThenStops(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(0, txlogKind, rowsAt(nowMs-1000, 1, 1)...)
	outbox.add(9, txlogKind, rowsAt(nowMs-1000, 2, 1)...)
	producer := newFakeProducer()
	producer.started = make(chan struct{})
	producer.proceed = make(chan struct{})
	session := drainproof.New()
	relay := newTestRelay(t, outbox, "a", producer, clock, func(o *Options) { o.Relay = session })

	passDone := make(chan PassResult)
	go func() { passDone <- relay.Pass(context.Background()) }()
	<-producer.started // 第 0 片的那一批正在投
	session.CloseAdmission()
	waitDone := make(chan error)
	go func() { waitDone <- session.Wait(context.Background()) }()
	select {
	case err := <-waitDone:
		t.Fatalf("drain returned (%v) while a unit was still being forwarded", err)
	case <-time.After(50 * time.Millisecond):
	}
	producer.proceed <- struct{}{}
	result := <-passDone
	if err := <-waitDone; err != nil {
		t.Fatalf("drain = %v", err)
	}
	if result.Forwarded != 1 {
		t.Fatalf("result = %+v, want only the in-flight unit forwarded", result)
	}
	if got := outbox.remaining(9, txlogKind); !slices.Equal(got, []uint64{2}) {
		t.Fatalf("no new unit may start after the drain closed the relay, remaining = %v", got)
	}
	probes := outbox.probeCount(9)
	relay.Pass(context.Background())
	if outbox.probeCount(9) != probes {
		t.Fatal("a pass after the drain must not touch the outbox")
	}
}

// 写者闸门冻结(搬库切换窗口):删不掉的行留着,不算 Kafka 故障;这个库暂停一会儿,不在窗口里反复投。
func TestRelay_FrozenWriterGatePausesTheStorage(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(4, txlogKind, rowsAt(nowMs-1000, 1, 2)...)
	outbox.deleteErr = authoritysql.ErrWriterFrozen
	producer := newFakeProducer()
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	result := relay.Pass(context.Background())
	if result.ProduceFailed || result.Forwarded != 0 {
		t.Fatalf("result = %+v: a frozen gate is neither a Kafka failure nor a forward", result)
	}
	if got := outbox.remaining(4, txlogKind); len(got) != 2 {
		t.Fatalf("rows must stay while the gate is frozen, remaining = %v", got)
	}
	probes := outbox.probeCount(4)
	relay.Pass(context.Background())
	if outbox.probeCount(4) != probes {
		t.Fatal("a frozen storage must be paused, not probed again right away")
	}
	outbox.deleteErr = nil
	clock.Advance(frozenPause + time.Millisecond)
	relay.Pass(context.Background())
	if got := outbox.remaining(4, txlogKind); len(got) != 0 {
		t.Fatalf("after the pause the rows are forwarded, remaining = %v", got)
	}
}

// created_ms 早于游标的迟到行(提交晚于余量,或时钟跳变)由每 10 分钟一次的全扫接住。
func TestRelay_FullScanPicksUpRowsBehindTheCursor(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	producer := newFakeProducer()
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	relay.Pass(context.Background()) // 空:游标推到「现在 − 余量」
	late := uint64(clock.Now().Add(-5 * time.Minute).UnixMilli())
	outbox.add(3, txlogKind, rowsAt(late, 1, 1)...)
	relay.Pass(context.Background())
	if got := outbox.remaining(3, txlogKind); len(got) != 1 {
		t.Fatalf("a row behind the cursor is not expected before the full scan, remaining = %v", got)
	}
	clock.Advance(fullScanEvery)
	relay.Pass(context.Background())
	if got := outbox.remaining(3, txlogKind); len(got) != 0 {
		t.Fatalf("the full scan must pick up the late row, remaining = %v", got)
	}
}

// 一个单位一轮最多投 maxBatchesPerUnit 批;还有剩时 Pass 报 More,下一轮不等。
func TestRelay_ReportsMoreWhenAUnitHasMoreThanOnePass(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(6, txlogKind, rowsAt(nowMs-1000, 1, maxBatchesPerUnit*txlogBatch+1)...)
	relay := newTestRelay(t, outbox, "a", newFakeProducer(), clock, nil)

	result := relay.Pass(context.Background())
	if !result.More || result.Forwarded != maxBatchesPerUnit*txlogBatch {
		t.Fatalf("result = %+v, want More with %d forwarded", result, maxBatchesPerUnit*txlogBatch)
	}
	if delay := relay.delayAfter(result); delay != 0 {
		t.Fatalf("delay after a full pass = %v, want 0", delay)
	}
	result = relay.Pass(context.Background())
	if result.More || result.Forwarded != 1 || outbox.total() != 0 {
		t.Fatalf("result = %+v, remaining %d", result, outbox.total())
	}
	if delay := relay.delayAfter(result); delay != time.Second {
		t.Fatalf("idle delay = %v, want the interval", delay)
	}
}

// 读失败只跳过那个库这一轮,别的库照常。
func TestRelay_ReadFailureSkipsOnlyThatStorage(t *testing.T) {
	clock := newClock()
	good, broken := newFakeOutbox(), uint32(1000001)
	nowMs := uint64(clock.Now().UnixMilli())
	good.add(0, txlogKind, rowsAt(nowMs-1000, 1, 1)...)
	relay := newTestRelay(t, good, "a", newFakeProducer(), clock, func(o *Options) {
		o.StorageIDs = func() []uint32 { return []uint32{broken, testStorage} }
		o.Open = func(_ context.Context, storageID uint32) (Store, error) {
			if storageID == broken {
				return nil, errors.New("store unavailable")
			}
			return good.store("a"), nil
		}
	})
	result := relay.Pass(context.Background())
	if result.Forwarded != 1 || good.total() != 0 {
		t.Fatalf("result = %+v: a broken storage must not stop the others", result)
	}
}

// Kafka 一直不可用时退避翻倍,封顶 backoffMax;投成功之后归零。
func TestRelay_BackoffDoublesUpToTheCapAndResets(t *testing.T) {
	relay := newTestRelay(t, newFakeOutbox(), "a", newFakeProducer(), newClock(), nil)
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	for i, w := range want {
		if got := relay.delayAfter(PassResult{ProduceFailed: true}); got != w {
			t.Fatalf("backoff #%d = %v, want %v", i+1, got, w)
		}
	}
	if got := relay.delayAfter(PassResult{}); got != time.Second {
		t.Fatalf("delay after a good pass = %v, want the interval", got)
	}
	if got := relay.delayAfter(PassResult{ProduceFailed: true}); got != time.Second {
		t.Fatalf("backoff must restart from %v after a good pass, got %v", backoffMin, got)
	}
}

func TestNew_RejectsMissingDependencies(t *testing.T) {
	ok := Options{
		StorageIDs: func() []uint32 { return nil },
		Open:       func(context.Context, uint32) (Store, error) { return nil, nil },
		Producer:   newFakeProducer(),
		Interval:   time.Second,
	}
	cases := map[string]func(*Options){
		"no storage list": func(o *Options) { o.StorageIDs = nil },
		"no opener":       func(o *Options) { o.Open = nil },
		"no producer":     func(o *Options) { o.Producer = nil },
		"no interval":     func(o *Options) { o.Interval = 0 },
	}
	for name, mutate := range cases {
		opts := ok
		mutate(&opts)
		if _, err := New(opts); err == nil {
			t.Fatalf("%s: New must fail", name)
		}
	}
	if _, err := New(ok); err != nil {
		t.Fatal(err)
	}
}

func TestUnitKey(t *testing.T) {
	if got := UnitKey(1000000, 15); got != "audit-outbox:1000000:15" {
		t.Fatalf("UnitKey = %q", got)
	}
	if UnitKey(1000000, 1) == UnitKey(100000, 1) {
		t.Fatal("unit keys of different storages must differ")
	}
}

// 一轮到点(passBudget)就不再开始新的单位,报 More;下一轮从断点接着做,清单靠后的单位不会因为前面慢而一直轮不到。
func TestRelay_PassBudgetResumesWhereItStopped(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	// 每次探测假装花 4 秒:一个单位探两种记录 8 秒,30 秒的一轮做到第 4 个单位就到点。
	outbox.onProbe = func() { clock.Advance(4 * time.Second) }
	relay := newTestRelay(t, outbox, "a", newFakeProducer(), clock, nil)

	result := relay.Pass(context.Background())
	if !result.More {
		t.Fatalf("result = %+v, want More when the pass budget runs out", result)
	}
	for shard := uint32(0); shard < 16; shard++ {
		want := 0
		if shard < 4 {
			want = kindCount
		}
		if got := outbox.probeCount(shard); got != want {
			t.Fatalf("first pass probed shard %d %d times, want %d", shard, got, want)
		}
	}
	relay.Pass(context.Background())
	for shard := uint32(4); shard < 8; shard++ {
		if got := outbox.probeCount(shard); got != kindCount {
			t.Fatalf("second pass must resume at shard 4: shard %d probed %d times", shard, got)
		}
	}
	if got := outbox.probeCount(0); got != kindCount {
		t.Fatalf("shard 0 must wait for its turn, probed %d times", got)
	}
}

// 一个单位里积压很多批时,到点之后不再开始新的一批,剩下的下一轮接着投。
func TestRelay_PassBudgetStopsAUnitBetweenBatches(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(2, txlogKind, rowsAt(nowMs-1000, 1, 5*txlogBatch)...)
	producer := newFakeProducer()
	producer.fail = func(_ storepb.PlayerAuditKind, row Row) error {
		if row.RecordID%txlogBatch == 1 {
			clock.Advance(20 * time.Second) // 每批(在批首那一行上)假装投 20 秒:投完两批就过了 30 秒的一轮
		}
		return nil
	}
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	result := relay.Pass(context.Background())
	if !result.More || result.Forwarded >= 5*txlogBatch || result.Forwarded == 0 {
		t.Fatalf("result = %+v, want a partial forward and More", result)
	}
	for pass := 0; pass < 10 && outbox.total() > 0; pass++ {
		relay.Pass(context.Background())
	}
	if n := outbox.total(); n != 0 {
		t.Fatalf("%d rows left after the following passes", n)
	}
}

// 到点之后,已经开始的单位也不再开始另一种记录的第一批:一轮最多越过 passBudget 在途的一批(活性告警的阈值按这个算)。
func TestRelay_PassBudgetAlsoHoldsBackTheOtherKind(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(2, txlogKind, rowsAt(nowMs-1000, 1, 1)...)
	outbox.add(2, snapshotKind, rowsAt(nowMs-1000, 100, 1)...)
	producer := newFakeProducer()
	producer.fail = func(kind storepb.PlayerAuditKind, _ Row) error {
		if kind == txlogKind {
			clock.Advance(passBudget + time.Second) // 流水这一批投完就过了这一轮的时限
		}
		return nil
	}
	relay := newTestRelay(t, outbox, "a", producer, clock, nil)

	result := relay.Pass(context.Background())
	if !result.More || result.Forwarded != 1 {
		t.Fatalf("result = %+v, want only the in-flight batch forwarded and More", result)
	}
	if got := outbox.remaining(2, snapshotKind); !slices.Equal(got, []uint64{100}) {
		t.Fatalf("no new batch may start after the pass budget, remaining snapshots = %v", got)
	}
	relay.Pass(context.Background())
	if got := outbox.total(); got != 0 {
		t.Fatalf("%d row(s) left after the next pass", got)
	}
}

// 分工覆盖:本副本负责的单位数与它知道的单位总数(库数 × 16)每轮都报;两个副本按哈希分工,加起来正好是总数。
func TestRelay_ReportsOwnedAndTotalUnits(t *testing.T) {
	clock := newClock()
	members := []string{"replica-a", "replica-b"}
	sum := 0.0
	for _, self := range members {
		relay := newTestRelay(t, newFakeOutbox(), self, newFakeProducer(), clock, func(o *Options) {
			o.StorageIDs = func() []uint32 { return []uint32{testStorage, testStorage + 1} }
			o.Owns = func(key string) bool { return workshard.Owns(self, key, members) }
		})
		relay.Pass(context.Background())
		sum += gaugeValue(t, "db_audit_outbox_relay_owned_units")
		if total := gaugeValue(t, "db_audit_outbox_relay_units"); total != 32 {
			t.Fatalf("units = %v, want 2 stores x 16 shards", total)
		}
	}
	if sum != 32 {
		t.Fatalf("owned units add up to %v, want 32", sum)
	}
}

// Run:起来时写活性;一轮 panic 被兜住、退避之后接着跑;停机删掉活性序列。
func TestRelay_RunSurvivesAPanickingPassAndReportsLiveness(t *testing.T) {
	clock := newClock()
	outbox := newFakeOutbox()
	nowMs := uint64(clock.Now().UnixMilli())
	outbox.add(1, txlogKind, rowsAt(nowMs-1000, 1, 3)...)
	producer := &panickingProducer{inner: newFakeProducer(), panicsLeft: 1}
	relay := newTestRelay(t, outbox, "a", producer, clock, func(o *Options) {
		o.Interval = 10 * time.Millisecond
		o.Jitter = func() float64 { return 0.01 } // 退避 1 秒 × 0.01:单测不等满一秒
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); relay.Run(ctx) }()

	waitUntil(t, "the relay to write its liveness", func() bool { _, ok := metricsLiveValue(); return ok })
	waitUntil(t, "the rows to be forwarded after the panicking pass", func() bool { return outbox.total() == 0 })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after ctx was canceled")
	}
	if _, ok := metricsLiveValue(); ok {
		t.Fatal("an intentional stop must remove the liveness series")
	}
	if producer.inner.ackCount(1) != 1 {
		t.Fatalf("record 1 acknowledged %d times after the panic, want 1", producer.inner.ackCount(1))
	}
}

// panickingProducer 前 panicsLeft 次调用 panic,之后交给 inner。
type panickingProducer struct {
	mu         sync.Mutex
	inner      *fakeProducer
	panicsLeft int
}

func (p *panickingProducer) Produce(ctx context.Context, kind storepb.PlayerAuditKind, rows []Row) []error {
	p.mu.Lock()
	panicNow := p.panicsLeft > 0
	if panicNow {
		p.panicsLeft--
	}
	p.mu.Unlock()
	if panicNow {
		panic("test: producer panics once")
	}
	return p.inner.Produce(ctx, kind, rows)
}

func metricsLiveValue() (float64, bool) { return metrics.AuditOutboxRelayLive().Value() }

// waitUntil 等条件成立,至多 5 秒。
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// gaugeValue 从默认注册表读一个不带 label 的 gauge。
func gaugeValue(t *testing.T, name string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == name && len(family.GetMetric()) == 1 {
			return family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("gauge %s is not registered", name)
	return 0
}

// labeledGaugeValue 从默认注册表读一个 gauge 在 label=value 那条序列上的值。
func labeledGaugeValue(t *testing.T, name, label, value string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, pair := range metric.GetLabel() {
				if pair.GetName() == label && pair.GetValue() == value {
					return metric.GetGauge().GetValue()
				}
			}
		}
	}
	t.Fatalf("gauge %s{%s=%q} is not registered", name, label, value)
	return 0
}
