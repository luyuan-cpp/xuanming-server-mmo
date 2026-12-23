package data

// commerce_repo_test.go —— trade_commerce.on_book(材料订单是否挂在盘口上)的投影规则与写入口,不连库
// (录制驱动 recovScript 见 asset_op_recovery_test.go)。钉的是「只有 kind=4 的买卖单在 market_open 才算在盘口上」
// 「Insert / Save 按 workflow 现算、不信记录上带来的旧值」「列、占位符、扫描三处对齐」。
// 盘口选单真正跳过托管中的订单在真库用例 commerce.TestTiDBOrderBookSkipsOrdersStillInEscrow。
// 文件后半(2026-12-21)钉只写不读的两列 work_shard、fill_settled_ms,以及按片号列读的两条语句。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"

	tradepb "proto/trade"
	"shared/workshard"

	"google.golang.org/protobuf/proto"
)

func TestOnBookIsOnlyABookOrderInMarketOpen(t *testing.T) {
	order := func(kind, side uint32) *tradepb.TradeCommerceRecord {
		return &tradepb.TradeCommerceRecord{Kind: kind, Side: side}
	}
	at := func(stage string) *tradepb.TradeCommerceWorkflow { return &tradepb.TradeCommerceWorkflow{Stage: stage} }
	for _, c := range []struct {
		name string
		r    *tradepb.TradeCommerceRecord
		w    *tradepb.TradeCommerceWorkflow
		want bool
	}{
		{"买单托管完成、挂在盘口上", order(4, 1), at("market_open"), true},
		{"卖单托管完成、挂在盘口上", order(4, 2), at("market_open"), true},
		{"托管扣款还在途", order(4, 2), at("escrow"), false},
		{"撤单退回中", order(4, 1), at("return"), false},
		{"撤单后等成交子单收尾", order(4, 1), at("market_wait"), false},
		{"已结案", order(4, 1), at("done"), false},
		{"转人工", order(4, 2), at("manual"), false},
		{"成交子单不论 stage 都不在盘口上", order(4, 0), at("market_open"), false},
		{"在架寄售不是盘口订单", order(3, 0), at("open"), false},
		{"在拍拍品不是盘口订单", order(5, 0), at("lot_open"), false},
		{"别的合同即使 stage 写成 market_open 也不算", order(3, 1), at("market_open"), false},
		{"没有 workflow", order(4, 1), nil, false},
	} {
		if got := OnBook(c.r, c.w); got != c.want {
			t.Errorf("%s: OnBook = %v,want %v", c.name, got, c.want)
		}
	}
}

func commerceRecordingRepo(t *testing.T, s *recovScript) *CommerceRepo {
	t.Helper()
	db := sql.OpenDB(recovConnector{s: s})
	t.Cleanup(func() { _ = db.Close() })
	return &CommerceRepo{DB: db}
}

// inTx 在录制库上开一个事务跑 body 并提交;录制驱动不碰真库,事务只为满足 Insert / Save 的签名。
func inTx(t *testing.T, repo *CommerceRepo, body func(*sql.Tx) error) {
	t.Helper()
	tx, err := repo.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := body(tx); err != nil {
		_ = tx.Rollback()
		t.Fatalf("事务体失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

// lastCall 返回最后一条以 prefix 打头的录音。
func lastCall(t *testing.T, s *recovScript, prefix string) recovCall {
	t.Helper()
	calls := s.callsWithPrefix(prefix)
	if len(calls) == 0 {
		t.Fatalf("没有录到以 %q 打头的语句: %+v", prefix, s.recordedCalls())
	}
	return calls[len(calls)-1]
}

// Save 写的 on_book 按要写的 workflow 现算,记录上带来的旧值不算数;写成功之后记录跟库一致。
func TestCommerceSaveWritesOnBookFromTheWorkflow(t *testing.T) {
	// seller_player_id 2026-11-11 起也写:人工改绑(redirect)会换卖方(jubaozhai-market.md §15.7.1 第 1 类)。
	const wantSQL = "UPDATE trade_commerce SET status=?,seller_player_id=?,buyer_player_id=?,filled_quantity=?,expires_ms=?,updated_ms=?,version=version+1,workflow_proto=?,on_book=?,fill_settled_ms=?,seller_history_ms=?,buyer_history_ms=? WHERE commerce_id=? AND version=?"
	for _, c := range []struct {
		name  string
		stage string
		stale bool
		want  bool
	}{
		{"托管完成进盘口", "market_open", false, true},
		{"撤单离开盘口", "return", true, false},
		{"转人工离开盘口", "manual", true, false},
	} {
		s := &recovScript{affected: 1}
		repo := commerceRecordingRepo(t, s)
		v := &tradepb.TradeCommerceRecord{CommerceId: 7, Kind: 4, Side: 2, Status: 3, Version: 3, OnBook: c.stale}
		inTx(t, repo, func(tx *sql.Tx) error {
			return repo.Save(context.Background(), tx, v, &tradepb.TradeCommerceWorkflow{Stage: c.stage}, 1000)
		})
		call := lastCall(t, s, "UPDATE trade_commerce SET")
		if call.sql != wantSQL {
			t.Fatalf("%s: 语句 =\n  %s\nwant\n  %s", c.name, call.sql, wantSQL)
		}
		if got := call.args[7]; got != c.want {
			t.Fatalf("%s: 写入的 on_book = %v,want %v(全部实参 %v)", c.name, got, c.want, call.args)
		}
		if v.OnBook != c.want {
			t.Fatalf("%s: 写成功之后记录上的 OnBook = %v,want %v", c.name, v.OnBook, c.want)
		}
	}
}

// Insert 按 v.WorkflowProto 现算 on_book;解不开的 workflow 不进盘口,插入照常。列数与占位符个数一致
// (CommerceColumns 之后另写四个只写的列,见 TestCommerceWritesShardAndFillSettledMs 与 TestCommerceWritesHistoryMsOfPresentParties)。
func TestCommerceInsertDerivesOnBookFromTheStoredWorkflow(t *testing.T) {
	marshal := func(stage string) []byte {
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(&tradepb.TradeCommerceWorkflow{Stage: stage})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		return raw
	}
	columns := strings.Split(CommerceColumns, ",")
	if columns[len(columns)-1] != "on_book" {
		t.Fatalf("on_book 应是 CommerceColumns 的最后一列,实际最后一列是 %q", columns[len(columns)-1])
	}
	for _, c := range []struct {
		name  string
		side  uint32
		raw   []byte
		stale bool
		want  bool
	}{
		{"直接插入的在盘口订单", 1, marshal("market_open"), false, true},
		{"新下的订单还在托管", 2, marshal("escrow"), true, false},
		{"成交子单", 0, marshal("deliver"), true, false},
		{"workflow 解不开", 1, []byte{0xff, 0xff, 0xff}, true, false},
	} {
		s := &recovScript{affected: 1}
		repo := commerceRecordingRepo(t, s)
		v := &tradepb.TradeCommerceRecord{CommerceId: 9, RequestKey: "k", Kind: 4, Side: c.side, WorkflowProto: c.raw, OnBook: c.stale}
		inTx(t, repo, func(tx *sql.Tx) error { return repo.Insert(context.Background(), tx, v) })
		call := lastCall(t, s, "INSERT INTO trade_commerce")
		if !strings.HasPrefix(call.sql, "INSERT INTO trade_commerce ("+CommerceColumns+",work_shard,fill_settled_ms,seller_history_ms,buyer_history_ms) VALUES") {
			t.Fatalf("%s: 列清单不是 CommerceColumns 加四个只写的列: %s", c.name, call.sql)
		}
		if placeholders := strings.Count(call.sql, "?"); placeholders != len(columns)+4 || len(call.args) != len(columns)+4 {
			t.Fatalf("%s: %d 列,占位符 %d 个,实参 %d 个", c.name, len(columns)+4, placeholders, len(call.args))
		}
		if got := call.args[len(columns)-1]; got != c.want {
			t.Fatalf("%s: 写入的 on_book = %v,want %v", c.name, got, c.want)
		}
		if v.OnBook != c.want {
			t.Fatalf("%s: 插入之后记录上的 OnBook = %v,want %v", c.name, v.OnBook, c.want)
		}
	}
}

// ScanCommerce 按 CommerceColumns 的顺序把 on_book 扫回记录(库里 TINYINT(1),驱动交上来的是整数)。
func TestScanCommerceReadsOnBook(t *testing.T) {
	columns := strings.Split(CommerceColumns, ",")
	for _, onBook := range []int64{1, 0} {
		s := &recovScript{rowsFor: func(string, []driver.Value) ([]string, [][]driver.Value) {
			row := make([]driver.Value, len(columns))
			for i, col := range columns {
				switch col {
				case "request_key":
					row[i] = "k"
				case "request_digest", "workflow_proto":
					row[i] = []byte{}
				case "on_book":
					row[i] = onBook
				default:
					row[i] = int64(0)
				}
			}
			return columns, [][]driver.Value{row}
		}}
		r, err := commerceRecordingRepo(t, s).Get(context.Background(), 9)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if r.OnBook != (onBook == 1) {
			t.Fatalf("库里 on_book=%d,扫回的 OnBook = %v", onBook, r.OnBook)
		}
	}
}

// Insert 把片号(commerce_id % 64)写进 work_shard;fill_settled_ms 跟 status 在同一条语句里写:
// 撮合子单(kind=4、side=0)以结案状态落库时是这次写的时刻,其余一律 0。
// SaveStatus 按要写的新状态算:结案的成交被转人工,就得从参考价的索引里退出来。
func TestCommerceWritesShardAndFillSettledMs(t *testing.T) {
	const delivering, manual = 4, 10
	record := func(kind, side, status uint32) *tradepb.TradeCommerceRecord {
		return &tradepb.TradeCommerceRecord{CommerceId: 64*5 + 9, RequestKey: "k", Kind: kind, Side: side, Status: status, Version: 3, UpdatedMs: 700}
	}
	columns := len(strings.Split(CommerceColumns, ","))
	for _, c := range []struct {
		name               string
		kind, side, status uint32
		settledFill        bool
	}{
		{"结案的撮合子单", 4, 0, settledFillStatus, true},
		{"还在交付的撮合子单", 4, 0, delivering, false},
		{"结案的买卖单", 4, 2, settledFillStatus, false},
		{"结案的寄售", 3, 0, settledFillStatus, false},
	} {
		want := func(atMs uint64) uint64 {
			if c.settledFill {
				return atMs
			}
			return 0
		}
		s := &recovScript{affected: 1}
		repo := commerceRecordingRepo(t, s)
		inTx(t, repo, func(tx *sql.Tx) error {
			return repo.Insert(context.Background(), tx, record(c.kind, c.side, c.status))
		})
		insert := lastCall(t, s, "INSERT INTO trade_commerce")
		if got := argInt(t, insert.args[columns]); got != 9 {
			t.Fatalf("%s: Insert 写的 work_shard = %d,want 9", c.name, got)
		}
		if got := argInt(t, insert.args[columns+1]); got != want(700) {
			t.Fatalf("%s: Insert 写的 fill_settled_ms = %d,want %d(记录的 updated_ms)", c.name, got, want(700))
		}
		inTx(t, repo, func(tx *sql.Tx) error {
			return repo.Save(context.Background(), tx, record(c.kind, c.side, c.status), &tradepb.TradeCommerceWorkflow{Stage: "deliver"}, 1000)
		})
		if got := argInt(t, lastCall(t, s, "UPDATE trade_commerce SET status=?,seller_player_id=?").args[8]); got != want(1000) {
			t.Fatalf("%s: Save 写的 fill_settled_ms = %d,want %d", c.name, got, want(1000))
		}
	}
	for _, c := range []struct {
		name     string
		from, to uint32
		want     uint64
	}{
		{"结案的成交被转人工", settledFillStatus, manual, 0},
		{"交付中的成交直接记结案", delivering, settledFillStatus, 1000},
	} {
		s := &recovScript{affected: 1}
		repo := commerceRecordingRepo(t, s)
		inTx(t, repo, func(tx *sql.Tx) error {
			return repo.SaveStatus(context.Background(), tx, record(4, 0, c.from), c.to, 1000)
		})
		call := lastCall(t, s, "UPDATE trade_commerce SET status=?,updated_ms=?")
		if got := argInt(t, call.args[2]); got != c.want {
			t.Fatalf("%s: SaveStatus 写的 fill_settled_ms = %d,want %d", c.name, got, c.want)
		}
	}
}

// seller_history_ms / buyer_history_ms 跟当事人在同一条语句里写:有当事人时是建单时刻,没有时是 0。
// 没有买家的挂单要是写了建单时刻,全服新单就会一起写在索引里「买家 0」那一段的末尾。
func TestCommerceWritesHistoryMsOfPresentParties(t *testing.T) {
	columns := len(strings.Split(CommerceColumns, ","))
	for _, c := range []struct {
		name                  string
		seller, buyer         uint64
		wantSeller, wantBuyer uint64
	}{
		{"挂单还没有买家", 11, 0, 500, 0},
		{"被买下之后两侧都有", 11, 12, 500, 500},
		{"求购单等人揭榜,没有卖家", 0, 12, 0, 500},
	} {
		record := func() *tradepb.TradeCommerceRecord {
			return &tradepb.TradeCommerceRecord{CommerceId: 7, RequestKey: "k", Kind: 3, Status: 3, SellerPlayerId: c.seller, BuyerPlayerId: c.buyer, CreatedMs: 500, UpdatedMs: 700, Version: 3}
		}
		s := &recovScript{affected: 1}
		repo := commerceRecordingRepo(t, s)
		inTx(t, repo, func(tx *sql.Tx) error { return repo.Insert(context.Background(), tx, record()) })
		insert := lastCall(t, s, "INSERT INTO trade_commerce")
		if seller, buyer := argInt(t, insert.args[columns+2]), argInt(t, insert.args[columns+3]); seller != c.wantSeller || buyer != c.wantBuyer {
			t.Fatalf("%s: Insert 写的历史时刻 = 卖家 %d、买家 %d,want %d、%d", c.name, seller, buyer, c.wantSeller, c.wantBuyer)
		}
		inTx(t, repo, func(tx *sql.Tx) error {
			return repo.Save(context.Background(), tx, record(), &tradepb.TradeCommerceWorkflow{Stage: "deliver"}, 1000)
		})
		save := lastCall(t, s, "UPDATE trade_commerce SET status=?,seller_player_id=?")
		if seller, buyer := argInt(t, save.args[9]), argInt(t, save.args[10]); seller != c.wantSeller || buyer != c.wantBuyer {
			t.Fatalf("%s: Save 写的历史时刻 = 卖家 %d、买家 %d,want %d、%d", c.name, seller, buyer, c.wantSeller, c.wantBuyer)
		}
	}
}

// 翻历史时两侧各沿自己的索引取一页再归并:每一侧都要带游标、自己的排序和条数,缺一样就会读完这名玩家的全部历史。
func TestCommerceListReadsOnePagePerSide(t *testing.T) {
	s := &recovScript{}
	repo := commerceRecordingRepo(t, s)
	if _, err := repo.List(context.Background(), 11, CommerceCursor{CreatedMs: 500, CommerceId: 7}, 8); err != nil {
		t.Fatalf("List: %v", err)
	}
	call := lastCall(t, s, "(SELECT")
	for _, side := range []string{"seller", "buyer"} {
		want := " FROM trade_commerce WHERE " + side + "_player_id=? AND kind<>1 AND (" + side + "_history_ms>? OR (" + side + "_history_ms=? AND commerce_id>?)) ORDER BY " + side + "_history_ms,commerce_id LIMIT ?)"
		if !strings.Contains(call.sql, want) {
			t.Fatalf("%s 一侧没有各自翻页:\n  %s\n缺\n  %s", side, call.sql, want)
		}
	}
	if !strings.HasSuffix(call.sql, ") ORDER BY created_ms,commerce_id LIMIT ?") {
		t.Fatalf("归并之后要重排并截断: %s", call.sql)
	}
	want := []uint64{11, 500, 500, 7, 8, 11, 500, 500, 7, 8, 8}
	if len(call.args) != len(want) {
		t.Fatalf("实参个数 = %d,want %d", len(call.args), len(want))
	}
	for i, v := range want {
		if got := argInt(t, call.args[i]); got != v {
			t.Fatalf("第 %d 个实参 = %d,want %d", i, got, v)
		}
	}
}

// 到期扫描与转人工列表走 (work_shard, status, updated_ms):语句里必须有片号列的等值,实参与占位符的次序对得上。
func TestCommerceShardedReadsCarryTheShardColumn(t *testing.T) {
	s := &recovScript{}
	repo := commerceRecordingRepo(t, s)
	owned := workshard.SQLShardColumnFilter(func(key string) bool {
		return key == workshard.ShardKey("k", 3) || key == workshard.ShardKey("k", 40)
	}, "k", CommerceWorkShardColumn)
	if _, err := repo.Due(context.Background(), 5000, 20, owned); err != nil {
		t.Fatalf("Due: %v", err)
	}
	due := lastCall(t, s, "SELECT")
	if !strings.Contains(due.sql, " AND updated_ms<=? AND work_shard IN(?,?) ORDER BY updated_ms,commerce_id LIMIT ?") {
		t.Fatalf("Due 的语句不对: %s", due.sql)
	}
	if len(due.args) != 4 || argInt(t, due.args[0]) != 5000 || argInt(t, due.args[1]) != 3 || argInt(t, due.args[2]) != 40 || argInt(t, due.args[3]) != 20 {
		t.Fatalf("Due 的实参应是 到期时刻、片号…、条数: %v", due.args)
	}

	if _, err := repo.ListManual(context.Background(), 7, 8, 30); err != nil {
		t.Fatalf("ListManual: %v", err)
	}
	manual := lastCall(t, s, "SELECT")
	everyShard := "work_shard IN(" + strings.TrimSuffix(strings.Repeat("?,", workshard.Shards), ",") + ")"
	if !strings.Contains(manual.sql, " WHERE "+everyShard+" AND status=10 AND (updated_ms>? OR (updated_ms=? AND commerce_id>?)) ORDER BY updated_ms,commerce_id LIMIT ?") {
		t.Fatalf("ListManual 的语句不对: %s", manual.sql)
	}
	if len(manual.args) != workshard.Shards+4 {
		t.Fatalf("ListManual 的实参个数 = %d,want %d", len(manual.args), workshard.Shards+4)
	}
	for shard := 0; shard < workshard.Shards; shard++ {
		if got := argInt(t, manual.args[shard]); got != uint64(shard) {
			t.Fatalf("ListManual 第 %d 个实参应是片号 %d,得到 %d", shard, shard, got)
		}
	}
	tail := manual.args[workshard.Shards:]
	if argInt(t, tail[0]) != 7 || argInt(t, tail[1]) != 7 || argInt(t, tail[2]) != 8 || argInt(t, tail[3]) != 30 {
		t.Fatalf("ListManual 片号之后的实参应是 游标时刻、游标时刻、游标合同号、条数: %v", tail)
	}
}
