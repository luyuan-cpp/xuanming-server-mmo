package inbox

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	inboxpb "proto/player_inbox"
)

var errPurgeStatement = errors.New("scripted statement failure")

// purgeTrace 是只够 RolePurge 用的假库:SELECT 回摆好的条目行;写语句按先后记进 steps,第 failAt 条(从 0 数)报错,-1 = 都成功。
type purgeTrace struct {
	items  [][]driver.Value
	failAt int
	steps  []string
}

func (p *purgeTrace) Connect(context.Context) (driver.Conn, error) { return p, nil }
func (p *purgeTrace) Driver() driver.Driver                        { return nil }
func (p *purgeTrace) Prepare(string) (driver.Stmt, error)          { return nil, errPurgeStatement }
func (p *purgeTrace) Begin() (driver.Tx, error)                    { return p, nil }
func (p *purgeTrace) Commit() error                                { return nil }
func (p *purgeTrace) Rollback() error                              { return nil }
func (p *purgeTrace) Close() error                                 { return nil }

func (p *purgeTrace) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &purgeTraceRows{rows: p.items}, nil
}

func (p *purgeTrace) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if len(p.steps) == p.failAt {
		return nil, errPurgeStatement
	}
	step := query
	switch {
	case strings.HasPrefix(query, "DELETE FROM "+streamTable+" "):
		step = "delete streams"
	case strings.HasPrefix(query, "UPDATE "+itemTable+" SET `state` = ?"):
		step = fmt.Sprintf("void seq=%v", args[6].Value)
	case strings.HasPrefix(query, "INSERT IGNORE INTO "+giftRefundTable+" "):
		step = fmt.Sprintf("refund gift=%v diamond=%v %v", args[2].Value, args[4].Value, args[5].Value)
	case strings.HasPrefix(query, "UPDATE "+itemTable+" SET `payload` = ?"):
		step = "de-identify items"
	}
	p.steps = append(p.steps, step)
	return driver.RowsAffected(1), nil
}

type purgeTraceRows struct{ rows [][]driver.Value }

func (r *purgeTraceRows) Columns() []string { return strings.Split(itemColumns, ",") }
func (r *purgeTraceRows) Close() error      { return nil }
func (r *purgeTraceRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

// 删角收尾的写次序照本库的锁序(player-inbox-service.md §10):先删流行,每条先作废、再记它的退款,最后去标识(退款要读载荷)。
// 退款只认付过灵石的到账:没付的到账、退给他本人的退款、拒付撤回、Battle 结算都只作废。
// 任何一步失败都当场回错误、不再往下写:参与者据此整笔回滚,不会作废了到账却没记退款。
// 没终结的条目满一批时先提交这一批、回还有剩,不去标识:退款要读载荷,都作废了才能清。
func TestRolePurgeWritesInLockOrderAndStopsAtFirstFailure(t *testing.T) {
	const removed, sender = uint64(8441), uint64(8442)
	const gift = inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT
	const battle = inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT
	// 每条的载荷都能当成到账解开:没退款只能是因为它的类型,不是因为载荷读不出。
	item := func(domain inboxpb.PlayerInboxDomain, seq uint64, msgType inboxpb.PlayerInboxMessageType, paid uint64) []driver.Value {
		t.Helper()
		row := make([]driver.Value, strings.Count(itemColumns, ",")+1)
		for i := range row {
			row[i] = int64(0)
		}
		row[0], row[1], row[2], row[3], row[4] = int64(RowShard(removed)), int64(removed), int64(domain), int64(seq), int64(msgType)
		row[8] = marshal(t, &inboxpb.CosmeticGiftCreditPayload{GiftId: 9500 + seq, SenderPlayerId: sender, PaidDiamond: paid})
		return row
	}
	items := [][]driver.Value{
		item(gift, 1, inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT, 300),
		item(gift, 2, inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT, 0),
		item(gift, 3, inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REFUND, 300),
		item(gift, 4, inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REVOKE, 300),
		item(battle, 5, inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_BATTLE_SETTLEMENT, 300),
	}
	want := []string{"delete streams", "void seq=1", "refund gift=9501 diamond=300 recipient_removed",
		"void seq=2", "void seq=3", "void seq=4", "void seq=5", "de-identify items"}
	purge := func(trace *purgeTrace) (bool, error) {
		t.Helper()
		db := sql.OpenDB(trace)
		defer db.Close()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return RolePurge(context.Background(), tx, removed)
	}

	trace := &purgeTrace{items: items, failAt: -1}
	if more, err := purge(trace); err != nil || more || !slices.Equal(trace.steps, want) {
		t.Fatalf("写次序 = %q, want %q, more=%v err=%v", trace.steps, want, more, err)
	}
	for i, step := range want {
		trace := &purgeTrace{items: items, failAt: i}
		if _, err := purge(trace); !errors.Is(err, errPurgeStatement) || !slices.Equal(trace.steps, want[:i]) {
			t.Errorf("%q 失败时应当场回错误: steps=%q err=%v", step, trace.steps, err)
		}
	}
	broken := slices.Clone(items[0])
	broken[8] = []byte{0xff}
	if _, err := purge(&purgeTrace{items: [][]driver.Value{broken}, failAt: -1}); err == nil {
		t.Error("到账载荷解不开时应回错误,不能当成没付灵石放过去")
	}

	full := &purgeTrace{failAt: -1}
	for seq := range uint64(rolePurgeItemsPerBatch) {
		full.items = append(full.items, item(gift, seq+1, inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT, 0))
	}
	if more, err := purge(full); err != nil || !more || len(full.steps) != 1+rolePurgeItemsPerBatch || slices.Contains(full.steps, "de-identify items") {
		t.Errorf("满一批应先提交、回还有剩: more=%v err=%v steps=%q", more, err, full.steps)
	}
}
