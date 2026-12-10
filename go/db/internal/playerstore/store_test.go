package playerstore

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"db/internal/dbtest"

	rollbackpb "proto/common/rollback"
	storepb "proto/player_store"
)

// ownerValues 是写权行的一行查询结果。
func ownerValues(e, q uint64, gen uint32, holder []byte) *dbtest.Rows {
	return &dbtest.Rows{
		Columns: []string{"owner_epoch", "save_seq", "schema_gen", "holder_instance"},
		Values:  [][]driver.Value{{int64(e), int64(q), int64(gen), holder}},
	}
}

func openStore(t *testing.T, h dbtest.Handler) (*Store, *dbtest.Recorder) {
	t.Helper()
	db, rec := dbtest.OpenTx(t, h)
	store, err := New(db, testKnownGen, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return store, rec
}

// noQuery 用于「不该碰库」的用例。
func noQuery(t *testing.T) dbtest.Handler {
	return func(_ context.Context, query string, _ []driver.NamedValue) (*dbtest.Rows, error) {
		t.Errorf("unexpected statement: %s", query)
		return nil, nil
	}
}

func validSave() *storepb.SavePlayerRequest {
	return &storepb.SavePlayerRequest{
		PlayerId:   7,
		StorageId:  1,
		OwnerEpoch: 10,
		SaveSeq:    6,
		SchemaGen:  1,
		InstanceId: instanceA,
		Rows: []*storepb.PlayerStoreRow{
			{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER, Payload: []byte("hot")},
			{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_WALLET, Payload: nil},
		},
	}
}

// 进事务前的确定性拒绝不碰库。
func TestSave_RejectedBeforeTransaction(t *testing.T) {
	store, rec := openStore(t, noQuery(t))
	big := make([]byte, DefaultLimits().MaxRowBytes+1)
	row := DefaultLimits().MaxRowBytes
	cases := []struct {
		name string
		mut  func(*storepb.SavePlayerRequest)
		want storepb.SavePlayerResult
	}{
		{"玩家为 0", func(r *storepb.SavePlayerRequest) { r.PlayerId = 0 }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"代次为 0", func(r *storepb.SavePlayerRequest) { r.OwnerEpoch = 0 }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"序号为 0", func(r *storepb.SavePlayerRequest) { r.SaveSeq = 0 }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"实例为空", func(r *storepb.SavePlayerRequest) { r.InstanceId = nil }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"实例过长", func(r *storepb.SavePlayerRequest) { r.InstanceId = make([]byte, maxInstanceBytes+1) }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"kind 为写权行", func(r *storepb.SavePlayerRequest) {
			r.Rows[0].Kind = storepb.PlayerStoreKind_PLAYER_STORE_KIND_OWNER
		}, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"kind 为负数", func(r *storepb.SavePlayerRequest) { r.Rows[0].Kind = storepb.PlayerStoreKind(-1) }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		// 本 go/db 不认识的正数行种只会来自比它新的 scene:回可重试的 TOO_NEW,不是 INVALID(数据覆写审计 r2-ps#11)。
		{"kind 本 go/db 不认识:版本不一致,可重试", func(r *storepb.SavePlayerRequest) { r.Rows[0].Kind = storepb.PlayerStoreKind(99) }, storepb.SavePlayerResult_SAVE_PLAYER_SCHEMA_TOO_NEW},
		{"不认识的行种排在后面也一样", func(r *storepb.SavePlayerRequest) { r.Rows[1].Kind = storepb.PlayerStoreKind(99) }, storepb.SavePlayerResult_SAVE_PLAYER_SCHEMA_TOO_NEW},
		{"比已知最大号大一:已是更新版本的号", func(r *storepb.SavePlayerRequest) { r.Rows[0].Kind = storepb.PlayerStoreKind(newestKnownKind + 1) }, storepb.SavePlayerResult_SAVE_PLAYER_SCHEMA_TOO_NEW},
		// 退役号(旧布局的 1、2、5)哪个版本都不会再发,是请求坏了,不是版本不一致:与 C++ IsNewerKind 同口径(2026-11-20 独立评审)。
		{"退役号 1", func(r *storepb.SavePlayerRequest) { r.Rows[0].Kind = storepb.PlayerStoreKind(1) }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"退役号 2", func(r *storepb.SavePlayerRequest) { r.Rows[0].Kind = storepb.PlayerStoreKind(2) }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"退役号 5 排在后面", func(r *storepb.SavePlayerRequest) { r.Rows[1].Kind = storepb.PlayerStoreKind(5) }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"kind 重复", func(r *storepb.SavePlayerRequest) { r.Rows[1].Kind = r.Rows[0].Kind }, storepb.SavePlayerResult_SAVE_PLAYER_INVALID},
		{"单行超预算", func(r *storepb.SavePlayerRequest) { r.Rows[0].Payload = big }, storepb.SavePlayerResult_SAVE_PLAYER_TOO_LARGE},
		{"合计超预算", func(r *storepb.SavePlayerRequest) {
			r.Rows = []*storepb.PlayerStoreRow{
				{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER, Payload: make([]byte, row)},
				{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_WALLET, Payload: make([]byte, row)},
				{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_GROWTH, Payload: make([]byte, row)},
				{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_PROFILE, Payload: []byte{1}},
			}
		}, storepb.SavePlayerResult_SAVE_PLAYER_TOO_LARGE},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := validSave()
			tc.mut(req)
			resp, err := store.Save(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.GetResult() != tc.want {
				t.Fatalf("result = %v, want %v", resp.GetResult(), tc.want)
			}
		})
	}
	if got := rec.Statements(); len(got) != 0 {
		t.Fatalf("statements = %v", got)
	}
}

// 被拒绝和幂等成功都只读写权行,不写、不提交,并带回库里的值。
func TestSave_NoWriteWithoutCommitDecision(t *testing.T) {
	cases := []struct {
		name  string
		owner *dbtest.Rows
		want  storepb.SavePlayerResult
	}{
		{"被接管", ownerValues(20, 9, 1, instanceB), storepb.SavePlayerResult_SAVE_PLAYER_STALE_OWNER},
		{"同序号", ownerValues(10, 6, 1, instanceA), storepb.SavePlayerResult_SAVE_PLAYER_EQUAL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, rec := openStore(t, func(context.Context, string, []driver.NamedValue) (*dbtest.Rows, error) {
				return tc.owner, nil
			})
			resp, err := store.Save(context.Background(), validSave())
			if err != nil {
				t.Fatal(err)
			}
			if resp.GetResult() != tc.want {
				t.Fatalf("result = %v, want %v", resp.GetResult(), tc.want)
			}
			if resp.GetRowOwnerEpoch() != uint64(tc.owner.Values[0][0].(int64)) || resp.GetRowSaveSeq() != uint64(tc.owner.Values[0][1].(int64)) {
				t.Fatalf("response must carry the row values: %+v", resp)
			}
			if rec.Contains("INSERT") || rec.Contains(dbtest.StatementCommit) {
				t.Fatalf("must not write: %v", rec.Statements())
			}
			if !rec.Contains(dbtest.StatementRollback) {
				t.Fatalf("must release the row lock: %v", rec.Statements())
			}
		})
	}
}

func TestSave_NoOwner(t *testing.T) {
	store, rec := openStore(t, func(context.Context, string, []driver.NamedValue) (*dbtest.Rows, error) {
		return &dbtest.Rows{Columns: []string{"owner_epoch", "save_seq", "schema_gen", "holder_instance"}}, nil
	})
	resp, err := store.Save(context.Background(), validSave())
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_NO_OWNER {
		t.Fatalf("result = %v", resp.GetResult())
	}
	if rec.Contains("INSERT") {
		t.Fatal("Save must never create the owner row")
	}
}

// 写权行在锁之下读,写权行和脏行一条语句提交;nil payload 绑定成非 nil 的空切片,否则驱动写 NULL。
func TestSave_CommitsOwnerAndRowsTogether(t *testing.T) {
	var insert []driver.NamedValue
	store, rec := openStore(t, func(_ context.Context, query string, args []driver.NamedValue) (*dbtest.Rows, error) {
		if strings.Contains(query, "FOR UPDATE") {
			return ownerValues(9, 5, 1, instanceA), nil
		}
		if strings.HasPrefix(query, "INSERT") {
			insert = args
		}
		return nil, nil
	})
	req := validSave()
	req.Release = true
	resp, err := store.Save(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED {
		t.Fatalf("result = %v", resp.GetResult())
	}
	if resp.GetRowOwnerEpoch() != 10 || resp.GetRowSaveSeq() != 6 {
		t.Fatalf("response = %+v, want the committed values", resp)
	}
	got := rec.Statements()
	if len(got) != 4 || got[0] != dbtest.StatementBegin || !strings.Contains(got[1], "FOR UPDATE") ||
		!strings.HasPrefix(got[2], "INSERT") || got[3] != dbtest.StatementCommit {
		t.Fatalf("statements = %v", got)
	}
	if len(insert) != 24 {
		t.Fatalf("insert args = %d, want 3 rows of 8", len(insert))
	}
	// 写权行:E 抬到请求值,released 按请求写,payload 为空而不是 NULL。
	if insert[1].Value != int64(0) || insert[2].Value != int64(10) || insert[3].Value != int64(6) || insert[6].Value != int64(1) {
		t.Fatalf("owner row args = %v", insert[:8])
	}
	if payload, ok := insert[7].Value.([]byte); !ok || payload == nil || len(payload) != 0 {
		t.Fatalf("owner payload = %#v, want a non-nil empty slice", insert[7].Value)
	}
	// 第二个数据行的 payload 是 nil,同样要归一。
	if payload, ok := insert[23].Value.([]byte); !ok || payload == nil || len(payload) != 0 {
		t.Fatalf("nil payload = %#v, want a non-nil empty slice", insert[23].Value)
	}
	if holder, ok := insert[13].Value.([]byte); !ok || holder == nil || len(holder) != 0 {
		t.Fatalf("data row holder = %#v, want a non-nil empty slice", insert[13].Value)
	}
}

// 空行存盘(下线快路径的 release)也要写写权行。
func TestSave_EmptyRowsStillWritesOwner(t *testing.T) {
	store, rec := openStore(t, func(_ context.Context, query string, _ []driver.NamedValue) (*dbtest.Rows, error) {
		if strings.Contains(query, "FOR UPDATE") {
			return ownerValues(10, 5, 1, instanceA), nil
		}
		return nil, nil
	})
	req := validSave()
	req.Rows = nil
	req.Release = true
	resp, err := store.Save(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED {
		t.Fatalf("result = %v", resp.GetResult())
	}
	if !rec.Contains("INSERT") || !rec.Contains(dbtest.StatementCommit) {
		t.Fatalf("statements = %v", rec.Statements())
	}
}

// detachedRelease 是会话结束凭证发的空行释放:不带落点、数据行和审计记录,代次比库里新。
func detachedRelease(saveSeq uint64) *storepb.SavePlayerRequest {
	return &storepb.SavePlayerRequest{PlayerId: 7, OwnerEpoch: 11, SaveSeq: saveSeq, SchemaGen: 1, InstanceId: instanceA, Release: true}
}

// 实体已经没了的空行释放代次比写权行新、持有者不是请求方(判定是 UNCLAIMED):围住并释放。代次抬到请求的、持有者清空、released=1、
// 序号取大,世代和数据行不动;回 COMMITTED,应答带围住之后的值(规格 §4、§9 第 8 条第二款)。
func TestSave_DetachedReleaseWithANewerEpochFencesAndReleases(t *testing.T) {
	cases := []struct {
		name            string
		rowSeq, reqSeq  uint64
		wantResponseSeq uint64
	}{
		{"请求的序号比库里大", 5, 9, 9},
		{"请求的序号比库里小:不回退", 50, 9, 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fenceQuery string
			var fenceArgs []driver.NamedValue
			store, rec := openStore(t, func(_ context.Context, query string, args []driver.NamedValue) (*dbtest.Rows, error) {
				switch {
				case strings.Contains(query, "FOR UPDATE"):
					return ownerValues(10, tc.rowSeq, 1, instanceB), nil
				case strings.HasPrefix(query, "UPDATE"):
					fenceQuery, fenceArgs = query, args
				}
				return nil, nil
			})
			resp, err := store.Save(context.Background(), detachedRelease(tc.reqSeq))
			if err != nil {
				t.Fatal(err)
			}
			if resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED {
				t.Fatalf("result = %v", resp.GetResult())
			}
			if resp.GetRowOwnerEpoch() != 11 || resp.GetRowSaveSeq() != tc.wantResponseSeq {
				t.Fatalf("response = %+v, want the values after the fence", resp)
			}
			got := rec.Statements()
			if len(got) != 4 || got[0] != dbtest.StatementBegin || !strings.Contains(got[1], "FOR UPDATE") ||
				!strings.HasPrefix(got[2], "UPDATE") || got[3] != dbtest.StatementCommit {
				t.Fatalf("statements = %v", got)
			}
			if !strings.Contains(fenceQuery, "released=1") || !strings.Contains(fenceQuery, "save_seq=GREATEST(save_seq,?)") ||
				strings.Contains(fenceQuery, "schema_gen") || strings.Contains(fenceQuery, "payload") {
				t.Fatalf("the fence must release, raise save_seq with GREATEST and leave schema_gen and payloads alone: %s", fenceQuery)
			}
			// 参数顺序:代次、持有者、序号、玩家。持有者是非 nil 的空切片(不写请求方;nil 会被写成 NULL)。
			if len(fenceArgs) != 4 || fenceArgs[0].Value != int64(11) || fenceArgs[2].Value != int64(tc.reqSeq) || fenceArgs[3].Value != int64(7) {
				t.Fatalf("fence args = %v", fenceArgs)
			}
			if holder, ok := fenceArgs[1].Value.([]byte); !ok || holder == nil || len(holder) != 0 {
				t.Fatalf("fence holder = %#v, want a non-nil empty slice", fenceArgs[1].Value)
			}
		})
	}
}

// 只有实体已经没了的空行释放才围。有状态的释放(带落点,不带数据行也算)、带数据行的存盘、带审计记录的请求在同一格照旧 UNCLAIMED、不写:发它们的实体没认领过这一代,
// 库里另有持有者,围住可能挤掉正在用写权行的合法持有者。同代次换了持有者是 NOT_HOLDER,也不围。
func TestSave_OnlyADetachedReleaseFencesAnUnclaimedRow(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*storepb.SavePlayerRequest)
		want storepb.SavePlayerResult
	}{
		{"有状态的释放(带落点)", func(r *storepb.SavePlayerRequest) { r.StorageId = 1 }, storepb.SavePlayerResult_SAVE_PLAYER_UNCLAIMED},
		{"带数据行的存盘", func(r *storepb.SavePlayerRequest) {
			r.StorageId, r.Release = 1, false
			r.Rows = []*storepb.PlayerStoreRow{{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER, Payload: []byte("hot")}}
		}, storepb.SavePlayerResult_SAVE_PLAYER_UNCLAIMED},
		{"带审计记录", func(r *storepb.SavePlayerRequest) { r.TransactionLogs = []*rollbackpb.TransactionLogEntry{txlog(501)} }, storepb.SavePlayerResult_SAVE_PLAYER_UNCLAIMED},
		{"同代次换了持有者", func(r *storepb.SavePlayerRequest) { r.OwnerEpoch = 10 }, storepb.SavePlayerResult_SAVE_PLAYER_NOT_HOLDER},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, rec := openStore(t, func(context.Context, string, []driver.NamedValue) (*dbtest.Rows, error) {
				return ownerValues(10, 5, 1, instanceB), nil
			})
			req := detachedRelease(9)
			tc.mut(req)
			resp, err := store.Save(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.GetResult() != tc.want {
				t.Fatalf("result = %v, want %v", resp.GetResult(), tc.want)
			}
			if resp.GetRowOwnerEpoch() != 10 || resp.GetRowSaveSeq() != 5 {
				t.Fatalf("response must carry the row values: %+v", resp)
			}
			// 读写权行的语句以 FOR UPDATE 结尾,所以按「UPDATE player_store」认写语句。
			if rec.Contains("UPDATE player_store") || rec.Contains("INSERT") || rec.Contains(dbtest.StatementCommit) {
				t.Fatalf("must not write: %v", rec.Statements())
			}
		})
	}
}

// 任何一步出错都返回错误(结果未知),不伪装成明确结局,也不提交。
func TestSave_ErrorsAreUnknownOutcome(t *testing.T) {
	boom := errors.New("connection lost")
	cases := []struct {
		name   string
		failOn string
	}{
		{"读写权行", "FOR UPDATE"},
		{"写入", "INSERT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, rec := openStore(t, func(_ context.Context, query string, _ []driver.NamedValue) (*dbtest.Rows, error) {
				if strings.Contains(query, tc.failOn) {
					return nil, boom
				}
				if strings.Contains(query, "FOR UPDATE") {
					return ownerValues(10, 5, 1, instanceA), nil
				}
				return nil, nil
			})
			resp, err := store.Save(context.Background(), validSave())
			if !errors.Is(err, boom) || resp != nil {
				t.Fatalf("resp=%+v err=%v", resp, err)
			}
			if rec.Contains(dbtest.StatementCommit) {
				t.Fatalf("must not commit: %v", rec.Statements())
			}
		})
	}
}

func validClaim() *storepb.LoadAndClaimRequest {
	return &storepb.LoadAndClaimRequest{PlayerId: 7, OwnerEpoch: 11, InstanceId: instanceA, BinarySchemaGen: testKnownGen}
}

func TestLoadAndClaim_RejectedBeforeTransaction(t *testing.T) {
	store, rec := openStore(t, noQuery(t))
	for name, mut := range map[string]func(*storepb.LoadAndClaimRequest){
		"玩家为 0": func(r *storepb.LoadAndClaimRequest) { r.PlayerId = 0 },
		"代次为 0": func(r *storepb.LoadAndClaimRequest) { r.OwnerEpoch = 0 },
		"实例为空":  func(r *storepb.LoadAndClaimRequest) { r.InstanceId = nil },
	} {
		req := validClaim()
		mut(req)
		resp, err := store.LoadAndClaim(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_INVALID {
			t.Fatalf("%s: result = %v", name, resp.GetResult())
		}
	}
	if got := rec.Statements(); len(got) != 0 {
		t.Fatalf("statements = %v", got)
	}
}

// 认领成功:先锁写权行,再抬代次,再读全部数据行,同一个事务。
func TestLoadAndClaim_ClaimsThenReadsInOneTransaction(t *testing.T) {
	var claimArgs []driver.NamedValue
	store, rec := openStore(t, func(_ context.Context, query string, args []driver.NamedValue) (*dbtest.Rows, error) {
		switch {
		case strings.Contains(query, "FOR UPDATE"):
			return ownerValues(10, 5, 2, instanceB), nil
		case strings.HasPrefix(query, "UPDATE"):
			claimArgs = args
			return nil, nil
		case strings.Contains(query, "kind>0"):
			return &dbtest.Rows{Columns: []string{"kind", "payload"}, Values: [][]driver.Value{
				{int64(storepb.PlayerStoreKind_PLAYER_STORE_KIND_WALLET), []byte("asset")},
				{int64(storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER), []byte("hot")},
			}}, nil
		}
		return nil, nil
	})
	resp, err := store.LoadAndClaim(context.Background(), validClaim())
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED {
		t.Fatalf("result = %v", resp.GetResult())
	}
	if resp.GetOwnerEpoch() != 11 || resp.GetSaveSeq() != 5 || resp.GetSchemaGen() != 2 {
		t.Fatalf("response = %+v", resp)
	}
	// 片段按 kind 排好序,调用方拼接的结果才确定。
	if len(resp.GetRows()) != 2 || resp.GetRows()[0].GetKind() != storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER ||
		string(resp.GetRows()[1].GetPayload()) != "asset" {
		t.Fatalf("rows = %v", resp.GetRows())
	}
	// 参数顺序:代次、实例、存盘序号下限、玩家。不带下限的请求下限是 0,序号不变。
	if len(claimArgs) != 4 || claimArgs[0].Value != int64(11) || string(claimArgs[1].Value.([]byte)) != string(instanceA) ||
		claimArgs[2].Value != int64(0) || claimArgs[3].Value != int64(7) {
		t.Fatalf("claim args = %v", claimArgs)
	}
	got := rec.Statements()
	if len(got) != 5 || got[0] != dbtest.StatementBegin || got[4] != dbtest.StatementCommit {
		t.Fatalf("statements = %v", got)
	}
}

// 认领把写权行的序号抬到不低于请求的下限(规格 §3.1):语句里取大,响应带抬过之后的值。
// 下限比库里小、相等、为 0 时序号不变:重复的或晚到的认领带着旧下限,不能把后来提交的序号拉回去。
func TestLoadAndClaim_RaisesSaveSeqToTheFloor(t *testing.T) {
	cases := []struct {
		name            string
		rowSeq, floor   uint64
		wantResponseSeq uint64
	}{
		{"下限比库里大:抬到下限", 5, 9, 9},
		{"下限和库里相等:不变", 5, 5, 5},
		{"下限比库里小:不回退", 5, 3, 5},
		{"不带下限:不变", 5, 0, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var claimQuery string
			var claimArgs []driver.NamedValue
			store, _ := openStore(t, func(_ context.Context, query string, args []driver.NamedValue) (*dbtest.Rows, error) {
				switch {
				case strings.Contains(query, "FOR UPDATE"):
					return ownerValues(11, tc.rowSeq, 1, instanceA), nil
				case strings.HasPrefix(query, "UPDATE"):
					claimQuery, claimArgs = query, args
					return nil, nil
				case strings.Contains(query, "kind>0"):
					return &dbtest.Rows{Columns: []string{"kind", "payload"}}, nil
				}
				return nil, nil
			})
			req := validClaim()
			req.SaveSeqFloor = tc.floor
			resp, err := store.LoadAndClaim(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED {
				t.Fatalf("result = %v", resp.GetResult())
			}
			// 取大由库来算:赋值的话,带着旧下限的认领会把序号拉回去。
			if !strings.Contains(claimQuery, "save_seq=GREATEST(save_seq,?)") {
				t.Fatalf("claim must raise save_seq with GREATEST: %s", claimQuery)
			}
			if len(claimArgs) != 4 || claimArgs[2].Value != int64(tc.floor) {
				t.Fatalf("claim args = %v, want the floor %d as the third argument", claimArgs, tc.floor)
			}
			if resp.GetSaveSeq() != tc.wantResponseSeq {
				t.Fatalf("response save_seq = %d, want %d (the value after the claim)", resp.GetSaveSeq(), tc.wantResponseSeq)
			}
		})
	}
}

// 认领被拒时下限不生效:不写写权行,响应里是库里原来的序号。
func TestLoadAndClaim_RejectedClaimDoesNotApplyTheFloor(t *testing.T) {
	store, rec := openStore(t, func(context.Context, string, []driver.NamedValue) (*dbtest.Rows, error) {
		return ownerValues(20, 5, 1, instanceB), nil
	})
	req := validClaim()
	req.SaveSeqFloor = 99
	resp, err := store.LoadAndClaim(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_STALE_OWNER || resp.GetSaveSeq() != 5 {
		t.Fatalf("response = %+v", resp)
	}
	if rec.Contains("UPDATE player_store") || rec.Contains(dbtest.StatementCommit) {
		t.Fatalf("statements = %v", rec.Statements())
	}
}

// 同实例同代次重新认领:判定放行,写入照样带 claim_seq+1。不带的话 (owner_epoch, holder_instance) 写回原值,挂住的判死比不出来。
func TestLoadAndClaim_ReclaimBySameHolderBumpsClaimSeq(t *testing.T) {
	var claimQuery string
	var claimArgs []driver.NamedValue
	store, _ := openStore(t, func(_ context.Context, query string, args []driver.NamedValue) (*dbtest.Rows, error) {
		switch {
		case strings.Contains(query, "FOR UPDATE"):
			return ownerValues(11, 5, 1, instanceA), nil
		case strings.HasPrefix(query, "UPDATE"):
			claimQuery, claimArgs = query, args
			return nil, nil
		case strings.Contains(query, "kind>0"):
			return &dbtest.Rows{Columns: []string{"kind", "payload"}}, nil
		}
		return nil, nil
	})
	resp, err := store.LoadAndClaim(context.Background(), validClaim())
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED {
		t.Fatalf("result = %v", resp.GetResult())
	}
	if !strings.Contains(claimQuery, "claim_seq=claim_seq+1") {
		t.Fatalf("claim must bump claim_seq: %s", claimQuery)
	}
	if claimArgs[0].Value != int64(11) || string(claimArgs[1].Value.([]byte)) != string(instanceA) {
		t.Fatalf("claim args = %v", claimArgs)
	}
}

// 存盘不是认领,不动 claim_seq:判死比较的是有没有人重新认领过,不是有没有人存过盘。
func TestSave_DoesNotTouchClaimSeq(t *testing.T) {
	query, _ := buildSave(validSave())
	if strings.Contains(query, "claim_seq") {
		t.Fatalf("save must leave claim_seq alone: %s", query)
	}
}

// scene 比本 go/db 认识的世代新(发布窗口里新 scene 先于 go/db 换版本):回 TOO_NEW,不抬代次、不读数据、不提交,
// 旧持有者不被围住,新 scene 按进场失败处理(数据覆写审计 r2-ps#11)。
func TestLoadAndClaim_SceneNewerThanStoreDoesNotClaim(t *testing.T) {
	store, rec := openStore(t, func(context.Context, string, []driver.NamedValue) (*dbtest.Rows, error) {
		return ownerValues(10, 5, 1, instanceB), nil
	})
	req := validClaim()
	req.BinarySchemaGen = testKnownGen + 1
	resp, err := store.LoadAndClaim(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_SCHEMA_TOO_NEW || resp.GetOwnerEpoch() != 10 {
		t.Fatalf("response = %+v", resp)
	}
	if rec.Contains("UPDATE player_store") || rec.Contains("kind>0") || rec.Contains(dbtest.StatementCommit) {
		t.Fatalf("statements = %v", rec.Statements())
	}
}

// 被拒绝时不抬代次、不读数据。
func TestLoadAndClaim_RejectionDoesNotTouchRows(t *testing.T) {
	store, rec := openStore(t, func(context.Context, string, []driver.NamedValue) (*dbtest.Rows, error) {
		return ownerValues(20, 5, 1, instanceB), nil
	})
	resp, err := store.LoadAndClaim(context.Background(), validClaim())
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_STALE_OWNER || resp.GetOwnerEpoch() != 20 {
		t.Fatalf("response = %+v", resp)
	}
	if rec.Contains("UPDATE player_store") || rec.Contains("kind>0") || rec.Contains(dbtest.StatementCommit) {
		t.Fatalf("statements = %v", rec.Statements())
	}
}

func TestVerifySchema(t *testing.T) {
	columns := func(names ...string) dbtest.Handler {
		return func(_ context.Context, query string, _ []driver.NamedValue) (*dbtest.Rows, error) {
			out := &dbtest.Rows{Columns: []string{"COLUMN_NAME"}}
			tableColumns := names
			if query == sqlSelectAuditOutboxColumns {
				tableColumns = requiredAuditOutboxColumns
			}
			for _, name := range tableColumns {
				out.Values = append(out.Values, []driver.Value{name})
			}
			return out, nil
		}
	}
	store, _ := openStore(t, columns("player_id", "kind", "owner_epoch", "save_seq", "schema_gen", "holder_instance", "released", "PAYLOAD", "claim_seq"))
	if err := VerifySchema(context.Background(), store.db); err != nil {
		t.Fatal(err)
	}
	missingColumn, _ := openStore(t, columns("player_id", "kind"))
	if err := VerifySchema(context.Background(), missingColumn.db); err == nil {
		t.Fatal("missing columns must be rejected")
	}
	// 缺 claim_seq:判死比不出同实例重新认领,会踢掉在线玩家。
	noClaimSeq, _ := openStore(t, columns("player_id", "kind", "owner_epoch", "save_seq", "schema_gen", "holder_instance", "released", "payload"))
	if err := VerifySchema(context.Background(), noClaimSeq.db); err == nil {
		t.Fatal("missing claim_seq must be rejected")
	}
	noTable, _ := openStore(t, columns())
	if err := VerifySchema(context.Background(), noTable.db); err == nil {
		t.Fatal("missing table must be rejected")
	}
}

func TestNew_RejectsBadArguments(t *testing.T) {
	db, _ := dbtest.OpenTx(t, noQuery(t))
	if _, err := New(nil, 1, DefaultLimits()); err == nil {
		t.Fatal("nil db must be rejected")
	}
	if _, err := New(db, 1, Limits{}); err == nil {
		t.Fatal("zero limits must be rejected")
	}
	if _, err := New(db, 1, Limits{MaxRowBytes: 10, MaxRequestBytes: 5}); err == nil {
		t.Fatal("request budget below the row budget must be rejected")
	}
	if _, err := New(db, 1, Limits{MaxRowBytes: 2 << 20, MaxRequestBytes: 3 << 20}); err == nil {
		t.Fatal("a row budget whose claim response cannot fit must be rejected")
	}
}

// C++ 收端的上限和这里要同一个值:这里算得比那边大,scene 收不下,角色就再也进不来了。
func TestMaxClaimResponseBytes_MatchesCpp(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "cpp", "libs", "engine", "config", "player_store_path.h"))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("kMaxClaimResponseBytes = %d * 1024 * 1024", MaxClaimResponseBytes>>20)
	if !strings.Contains(string(raw), want) {
		t.Fatalf("player_store_path.h must declare %q", want)
	}
}

// 存盘请求的传输上限两边同一个值:scene 的发送上限比这里的接收上限大,带满审计记录的一笔会被 go/db 拒收,
// 按结果未知永远重试,这名玩家再也存不进去。
func TestMaxSaveRequestBytes_MatchesCpp(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "cpp", "libs", "engine", "config", "player_store_path.h"))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("kMaxSaveRequestBytes = %d * 1024 * 1024", MaxSaveRequestBytes>>20)
	if !strings.Contains(string(raw), want) {
		t.Fatalf("player_store_path.h must declare %q", want)
	}
}
