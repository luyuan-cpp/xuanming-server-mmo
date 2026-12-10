//go:build integration

package playerstore

// 真库用例(规格 §8)。默认不跑:
//
//	GODB_MYSQL_ITEST_DSN='root:pwd@tcp(127.0.0.1:3306)/' go test -tags=integration ./internal/playerstore/...
//
// 账号要能建库。每个用例建一个一次性库,结束后删掉。DSN 指向 TiDB 就是 TiDB 上的验证。
// GODB_IT_REQUIRE=1 时依赖缺失一律 Fatal,不 Skip。

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/luyuancpp/proto2mysql"

	dbpb "proto/common/database"
	storepb "proto/player_store"
)

const itDDL = "CREATE TABLE player_store (" +
	"player_id BIGINT UNSIGNED NOT NULL," +
	"kind INT UNSIGNED NOT NULL," +
	"owner_epoch BIGINT UNSIGNED NOT NULL," +
	"save_seq BIGINT UNSIGNED NOT NULL," +
	"schema_gen INT UNSIGNED NOT NULL," +
	"holder_instance VARBINARY(64) NOT NULL," +
	"released INT UNSIGNED NOT NULL," +
	"payload MEDIUMBLOB NOT NULL," +
	"claim_seq BIGINT UNSIGNED NOT NULL DEFAULT 0," +
	"PRIMARY KEY (player_id, kind))"

var itSeq atomic.Int64

func itStore(t *testing.T) (*Store, *sql.DB, context.Context) {
	t.Helper()
	dsn := os.Getenv("GODB_MYSQL_ITEST_DSN")
	if dsn == "" {
		if os.Getenv("GODB_IT_REQUIRE") == "1" {
			t.Fatal("GODB_IT_REQUIRE=1 but GODB_MYSQL_ITEST_DSN is empty")
		}
		t.Skip("GODB_MYSQL_ITEST_DSN is empty")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := fmt.Sprintf("playerstore_it_%d_%d", os.Getpid(), itSeq.Add(1))
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name) })
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, itDDL); err != nil {
		t.Fatal(err)
	}
	model := proto2mysql.NewDB()
	outbox := &dbpb.PlayerAuditOutbox{}
	model.RegisterTable(outbox)
	if _, err := db.ExecContext(ctx, model.GetCreateTableSQL(outbox)); err != nil {
		t.Fatal(err)
	}
	store, err := New(db, testKnownGen, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifySchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	return store, db, ctx
}

// seedOwner 模拟建角:写权行由建角事务写好,Save 和认领都不建它。
func seedOwner(t *testing.T, ctx context.Context, db *sql.DB, player uint64) {
	t.Helper()
	_, err := db.ExecContext(ctx, "INSERT INTO player_store (player_id,kind,owner_epoch,save_seq,schema_gen,holder_instance,released,payload) VALUES (?,0,1,0,1,'',0,'')", player)
	if err != nil {
		t.Fatal(err)
	}
}

func claim(t *testing.T, ctx context.Context, store *Store, player, epoch uint64, instance []byte) *storepb.LoadAndClaimResponse {
	t.Helper()
	resp, err := store.LoadAndClaim(ctx, &storepb.LoadAndClaimRequest{PlayerId: player, OwnerEpoch: epoch, InstanceId: instance, BinarySchemaGen: testKnownGen})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// claimWithFloor 是带存盘序号下限的认领(规格 §3.1)。
func claimWithFloor(t *testing.T, ctx context.Context, store *Store, player, epoch uint64, instance []byte, floor uint64) *storepb.LoadAndClaimResponse {
	t.Helper()
	resp, err := store.LoadAndClaim(ctx, &storepb.LoadAndClaimRequest{PlayerId: player, OwnerEpoch: epoch, InstanceId: instance, BinarySchemaGen: testKnownGen, SaveSeqFloor: floor})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func save(t *testing.T, ctx context.Context, store *Store, player, epoch, seq uint64, instance []byte, release bool, rows ...*storepb.PlayerStoreRow) storepb.SavePlayerResult {
	t.Helper()
	resp, err := store.Save(ctx, &storepb.SavePlayerRequest{PlayerId: player, OwnerEpoch: epoch, SaveSeq: seq, SchemaGen: 1, InstanceId: instance, Rows: rows, Release: release})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetResult()
}

func hot(payload string) *storepb.PlayerStoreRow {
	return &storepb.PlayerStoreRow{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER, Payload: []byte(payload)}
}

func asset(payload string) *storepb.PlayerStoreRow {
	return &storepb.PlayerStoreRow{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_WALLET, Payload: []byte(payload)}
}

func wantSave(t *testing.T, got, want storepb.SavePlayerResult) {
	t.Helper()
	if got != want {
		t.Fatalf("save = %v, want %v", got, want)
	}
}

func wantClaim(t *testing.T, got *storepb.LoadAndClaimResponse, want storepb.LoadAndClaimResult) {
	t.Helper()
	if got.GetResult() != want {
		t.Fatalf("claim = %v, want %v", got.GetResult(), want)
	}
}

func payloadOf(rows []*storepb.PlayerStoreRow, kind storepb.PlayerStoreKind) string {
	for _, row := range rows {
		if row.GetKind() == kind {
			return string(row.GetPayload())
		}
	}
	return "<missing>"
}

// 同实例同代次重新认领:前两列写回原值,claim_seq 照样加 1。存盘不动它。判死靠这一列比得出来(horizontal-scale-logical-db.md §6)。
func TestIT_ReclaimBySameHolderBumpsClaimSeq(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	readOwnerColumns := func() (epoch uint64, holder []byte, claimSeq uint64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, "SELECT owner_epoch,holder_instance,claim_seq FROM player_store WHERE player_id=7 AND kind=0").Scan(&epoch, &holder, &claimSeq); err != nil {
			t.Fatal(err)
		}
		return epoch, holder, claimSeq
	}
	if _, _, claimSeq := readOwnerColumns(); claimSeq != 0 {
		t.Fatalf("a new role starts at 0, got %d", claimSeq)
	}
	wantClaim(t, claim(t, ctx, store, 7, 100, instanceA), storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	epoch, holder, first := readOwnerColumns()
	wantSave(t, save(t, ctx, store, 7, 100, 1, instanceA, false, hot("h1")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	if _, _, afterSave := readOwnerColumns(); afterSave != first {
		t.Fatalf("save changed claim_seq: %d -> %d", first, afterSave)
	}
	wantClaim(t, claim(t, ctx, store, 7, 100, instanceA), storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	sameEpoch, sameHolder, second := readOwnerColumns()
	if sameEpoch != epoch || string(sameHolder) != string(holder) {
		t.Fatalf("reclaim by the same holder must keep (epoch, holder): (%d,%q) -> (%d,%q)", epoch, holder, sameEpoch, sameHolder)
	}
	if second != first+1 {
		t.Fatalf("claim_seq = %d, want %d", second, first+1)
	}
}

// 同实例同代次重新认领带着存盘序号下限(规格 §3.1、§9 第 12 条):认领之前发出、当时没提交的请求晚到时不再落库。
// 序号 20(带行的存盘)和 30(空行释放)代表「发出去了、没确认提交」的两笔,这里留到认领之后才执行,就是卡在路上的副本。
func TestIT_ClaimFloorVoidsLateRequestsOfTheClaimant(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	ownerHead := func() (saveSeq uint64, released int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, "SELECT save_seq,released FROM player_store WHERE player_id=7 AND kind=0").Scan(&saveSeq, &released); err != nil {
			t.Fatal(err)
		}
		return saveSeq, released
	}
	wantClaim(t, claim(t, ctx, store, 7, 100, instanceA), storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	wantSave(t, save(t, ctx, store, 7, 100, 10, instanceA, false, hot("committed"), asset("a-committed")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)

	reclaimed := claimWithFloor(t, ctx, store, 7, 100, instanceA, 30)
	wantClaim(t, reclaimed, storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	if reclaimed.GetSaveSeq() != 30 {
		t.Fatalf("response save_seq = %d, want the raised value 30", reclaimed.GetSaveSeq())
	}
	if seq, _ := ownerHead(); seq != 30 {
		t.Fatalf("owner save_seq = %d, want 30", seq)
	}
	if payloadOf(reclaimed.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER) != "committed" {
		t.Fatalf("the claim only raises the sequence, data rows stay: %v", reclaimed.GetRows())
	}

	// 晚到的副本:等于下限的判 EQUAL,比它小的判 OLDER_SEQ,都不写。
	wantSave(t, save(t, ctx, store, 7, 100, 30, instanceA, true), storepb.SavePlayerResult_SAVE_PLAYER_EQUAL)
	wantSave(t, save(t, ctx, store, 7, 100, 20, instanceA, false, hot("late")), storepb.SavePlayerResult_SAVE_PLAYER_OLDER_SEQ)
	if seq, released := ownerHead(); seq != 30 || released != 0 {
		t.Fatalf("late requests must not land: save_seq=%d released=%d", seq, released)
	}

	// 新实体的序号比下限大(scene 用响应里的序号给发号器播种),照常提交;只写它改了的行。
	wantSave(t, save(t, ctx, store, 7, 100, 31, instanceA, false, asset("a-new")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	final := claim(t, ctx, store, 7, 100, instanceA)
	if payloadOf(final.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER) != "committed" ||
		payloadOf(final.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_WALLET) != "a-new" {
		t.Fatalf("rows = %v, want the rows of one snapshot lineage, nothing from the late save", final.GetRows())
	}
}

// 下限只升不降:比库里小的下限(重复的、晚到的认领带着旧值)不动序号;不带下限的认领(旧 scene)也不动。
func TestIT_ClaimFloorNeverLowersSaveSeq(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	wantClaim(t, claim(t, ctx, store, 7, 100, instanceA), storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	wantSave(t, save(t, ctx, store, 7, 100, 50, instanceA, false, hot("v50")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	for _, floor := range []uint64{30, 50, 0} {
		resp := claimWithFloor(t, ctx, store, 7, 100, instanceA, floor)
		wantClaim(t, resp, storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
		if resp.GetSaveSeq() != 50 {
			t.Fatalf("floor %d: response save_seq = %d, want 50", floor, resp.GetSaveSeq())
		}
		var seq uint64
		if err := db.QueryRowContext(ctx, "SELECT save_seq FROM player_store WHERE player_id=7 AND kind=0").Scan(&seq); err != nil || seq != 50 {
			t.Fatalf("floor %d: owner save_seq = %d err = %v, want 50", floor, seq, err)
		}
	}
	// 持有者在这些认领之间发出的下一笔照常提交。
	wantSave(t, save(t, ctx, store, 7, 100, 51, instanceA, false, hot("v51")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
}

// 被拒的认领不抬序号:别的实例拿着同一个代次来认领(NOT_HOLDER),带多大的下限都不生效,现任照常提交。
func TestIT_RejectedClaimDoesNotApplyTheFloor(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	wantClaim(t, claim(t, ctx, store, 7, 100, instanceA), storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	wantSave(t, save(t, ctx, store, 7, 100, 10, instanceA, false, hot("v10")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	rejected := claimWithFloor(t, ctx, store, 7, 100, instanceB, 1000)
	wantClaim(t, rejected, storepb.LoadAndClaimResult_LOAD_AND_CLAIM_NOT_HOLDER)
	if rejected.GetSaveSeq() != 10 {
		t.Fatalf("response save_seq = %d, want the row value 10", rejected.GetSaveSeq())
	}
	wantSave(t, save(t, ctx, store, 7, 100, 11, instanceA, false, hot("v11")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
}

func TestIT_ClaimSaveAndReadBack(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	first := claim(t, ctx, store, 7, 100, instanceA)
	wantClaim(t, first, storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	if len(first.GetRows()) != 0 {
		t.Fatalf("a new role has no data rows: %v", first.GetRows())
	}
	wantSave(t, save(t, ctx, store, 7, 100, 1, instanceA, false, hot("h1"), asset("a1")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	// 只写有变化的行,没写的行保持原样。
	wantSave(t, save(t, ctx, store, 7, 100, 2, instanceA, false, hot("h2")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	again := claim(t, ctx, store, 7, 100, instanceA)
	wantClaim(t, again, storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	if payloadOf(again.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER) != "h2" ||
		payloadOf(again.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_WALLET) != "a1" {
		t.Fatalf("rows = %v", again.GetRows())
	}
	if again.GetSaveSeq() != 2 {
		t.Fatalf("save_seq = %d", again.GetSaveSeq())
	}
}

// 认领之后,旧持有者的写被拒;新持有者读到的是旧持有者最后提交的状态。
func TestIT_OldHolderRejectedAfterClaim(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceA)
	wantSave(t, save(t, ctx, store, 7, 100, 1, instanceA, false, hot("from-a")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	taken := claim(t, ctx, store, 7, 200, instanceB)
	wantClaim(t, taken, storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	if payloadOf(taken.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER) != "from-a" {
		t.Fatalf("rows = %v", taken.GetRows())
	}
	wantSave(t, save(t, ctx, store, 7, 100, 2, instanceA, false, hot("late")), storepb.SavePlayerResult_SAVE_PLAYER_STALE_OWNER)
	// 旧持有者拿到更高的代次也不行:它没认领过。
	wantSave(t, save(t, ctx, store, 7, 300, 2, instanceA, false, hot("late")), storepb.SavePlayerResult_SAVE_PLAYER_UNCLAIMED)
	wantSave(t, save(t, ctx, store, 7, 200, 2, instanceA, false, hot("late")), storepb.SavePlayerResult_SAVE_PLAYER_NOT_HOLDER)
	final := claim(t, ctx, store, 7, 200, instanceB)
	if payloadOf(final.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER) != "from-a" {
		t.Fatalf("rejected writes must not land: %v", final.GetRows())
	}
}

// 结果未知后重试:同序号不写两次;旧请求晚到不覆盖新内容。
func TestIT_RetryAndLateRequest(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceA)
	wantSave(t, save(t, ctx, store, 7, 100, 5, instanceA, false, hot("v5")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	wantSave(t, save(t, ctx, store, 7, 100, 5, instanceA, false, hot("v5")), storepb.SavePlayerResult_SAVE_PLAYER_EQUAL)
	wantSave(t, save(t, ctx, store, 7, 100, 6, instanceA, false, hot("v6")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	wantSave(t, save(t, ctx, store, 7, 100, 5, instanceA, false, hot("v5")), storepb.SavePlayerResult_SAVE_PLAYER_OLDER_SEQ)
	final := claim(t, ctx, store, 7, 100, instanceA)
	if payloadOf(final.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER) != "v6" {
		t.Fatalf("rows = %v", final.GetRows())
	}
}

// 代次更高且持有者是自己:放行并抬代次,之后低代次的写被拒。
func TestIT_HigherEpochSameHolderRaisesEpoch(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceA)
	wantSave(t, save(t, ctx, store, 7, 150, 1, instanceA, false, hot("h")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	wantSave(t, save(t, ctx, store, 7, 100, 2, instanceA, false, hot("old")), storepb.SavePlayerResult_SAVE_PLAYER_STALE_OWNER)
	wantClaim(t, claim(t, ctx, store, 7, 149, instanceB), storepb.LoadAndClaimResult_LOAD_AND_CLAIM_STALE_OWNER)
}

// 释放不是终态:同实例可以继续写并清除 released;别的实例认领之后,原实例被拒。
func TestIT_ReleaseIsNotTerminal(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceA)
	released := func() int {
		var v int
		if err := db.QueryRowContext(ctx, "SELECT released FROM player_store WHERE player_id=7 AND kind=0").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	wantSave(t, save(t, ctx, store, 7, 100, 1, instanceA, true), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	if released() != 1 {
		t.Fatal("release must set released=1")
	}
	wantSave(t, save(t, ctx, store, 7, 100, 1, instanceA, true), storepb.SavePlayerResult_SAVE_PLAYER_EQUAL)
	wantSave(t, save(t, ctx, store, 7, 100, 2, instanceA, false, hot("back")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	if released() != 0 {
		t.Fatal("a later save must clear released")
	}
	wantSave(t, save(t, ctx, store, 7, 100, 3, instanceA, true), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	wantClaim(t, claim(t, ctx, store, 7, 200, instanceB), storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	if released() != 0 {
		t.Fatal("a claim must clear released")
	}
	wantSave(t, save(t, ctx, store, 7, 100, 4, instanceA, false, hot("late")), storepb.SavePlayerResult_SAVE_PLAYER_STALE_OWNER)
}

// 会话结束凭证的空行释放:代次比写权行新、持有者是别人(判定 UNCLAIMED)时围住并释放(规格 §9 第 8 条第二款)。
// 有状态的释放在同一格照旧 UNCLAIMED、不写;围住之后原持有者的存盘被拒,同一笔重放是 NOT_HOLDER,更新代次的认领照常。
func TestIT_DetachedReleaseFencesAnUnclaimedRow(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceB)
	wantSave(t, save(t, ctx, store, 7, 100, 40, instanceB, false, hot("b")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	ownerColumns := func() (epoch, seq uint64, holder []byte, released int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, "SELECT owner_epoch,save_seq,holder_instance,released FROM player_store WHERE player_id=7 AND kind=0").
			Scan(&epoch, &seq, &holder, &released); err != nil {
			t.Fatal(err)
		}
		return epoch, seq, holder, released
	}

	stateful, err := store.Save(ctx, &storepb.SavePlayerRequest{PlayerId: 7, StorageId: 1, OwnerEpoch: 150, SaveSeq: 9, SchemaGen: 1, InstanceId: instanceA, Release: true})
	if err != nil || stateful.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_UNCLAIMED {
		t.Fatalf("a stateful release must not fence: resp=%+v err=%v", stateful, err)
	}
	if epoch, _, holder, _ := ownerColumns(); epoch != 100 || string(holder) != string(instanceB) {
		t.Fatalf("owner row changed by a refused request: epoch=%d holder=%q", epoch, holder)
	}

	detached := &storepb.SavePlayerRequest{PlayerId: 7, OwnerEpoch: 150, SaveSeq: 9, SchemaGen: 1, InstanceId: instanceA, Release: true}
	resp, err := store.Save(ctx, detached)
	if err != nil || resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED || resp.GetRowOwnerEpoch() != 150 || resp.GetRowSaveSeq() != 40 {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if epoch, seq, holder, released := ownerColumns(); epoch != 150 || seq != 40 || len(holder) != 0 || released != 1 {
		t.Fatalf("owner row = (%d, %d, %q, %d), want (150, 40, empty, 1)", epoch, seq, holder, released)
	}
	var payload string
	if err := db.QueryRowContext(ctx, "SELECT payload FROM player_store WHERE player_id=7 AND kind=?", int32(storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER)).Scan(&payload); err != nil || payload != "b" {
		t.Fatalf("data rows must stay: payload=%q err=%v", payload, err)
	}

	replay, err := store.Save(ctx, detached)
	if err != nil || replay.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_NOT_HOLDER {
		t.Fatalf("replay: resp=%+v err=%v", replay, err)
	}
	wantSave(t, save(t, ctx, store, 7, 100, 41, instanceB, false, hot("late")), storepb.SavePlayerResult_SAVE_PLAYER_STALE_OWNER)
	wantClaim(t, claim(t, ctx, store, 7, 200, instanceB), storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
}

func TestIT_NoOwnerAndSchemaChecks(t *testing.T) {
	store, db, ctx := itStore(t)
	wantClaim(t, claim(t, ctx, store, 8, 100, instanceA), storepb.LoadAndClaimResult_LOAD_AND_CLAIM_NO_OWNER)
	wantSave(t, save(t, ctx, store, 8, 100, 1, instanceA, false, hot("h")), storepb.SavePlayerResult_SAVE_PLAYER_NO_OWNER)
	var rows int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM player_store").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatal("Save and claim must not create rows for a role that does not exist")
	}
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceA)
	resp, err := store.Save(ctx, &storepb.SavePlayerRequest{PlayerId: 7, OwnerEpoch: 100, SaveSeq: 1, SchemaGen: 3, InstanceId: instanceA})
	if err != nil || resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	// 带数据行、世代却低于写权行记下的:倒退,拒写。
	resp, err = store.Save(ctx, &storepb.SavePlayerRequest{PlayerId: 7, OwnerEpoch: 100, SaveSeq: 2, SchemaGen: 2, InstanceId: instanceA,
		Rows: []*storepb.PlayerStoreRow{hot("regressed")}})
	if err != nil || resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_SCHEMA_REGRESSED {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	// 旧 scene(世代 2)接手世代 3 写过的存档:放行,回包带着库里的世代。它把不认识的内容原样带回,存盘世代不低于加载到的。
	old, err := store.LoadAndClaim(ctx, &storepb.LoadAndClaimRequest{PlayerId: 7, OwnerEpoch: 200, InstanceId: instanceB, BinarySchemaGen: 2})
	if err != nil || old.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED || old.GetSchemaGen() != 3 {
		t.Fatalf("resp=%+v err=%v", old, err)
	}
	resp, err = store.Save(ctx, &storepb.SavePlayerRequest{PlayerId: 7, OwnerEpoch: 200, SaveSeq: 3, SchemaGen: 3, InstanceId: instanceB,
		Rows: []*storepb.PlayerStoreRow{hot("carried-by-the-older-scene")}})
	if err != nil || resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	// 没把加载到的世代带回来的存盘照旧被拒(save 助手盖的是世代 1)。
	wantSave(t, save(t, ctx, store, 7, 200, 4, instanceB, false, hot("stamped-too-low")), storepb.SavePlayerResult_SAVE_PLAYER_SCHEMA_REGRESSED)
	// 不带行的存盘(实体已经没了的空行释放)不算倒退,写权行的世代也不会被它拉低。
	wantSave(t, save(t, ctx, store, 7, 200, 5, instanceB, true), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	var keptGen uint32
	if err := db.QueryRowContext(ctx, "SELECT schema_gen FROM player_store WHERE player_id=7 AND kind=0").Scan(&keptGen); err != nil || keptGen != 3 {
		t.Fatalf("a rowless save must not lower the generation: gen=%d err=%v", keptGen, err)
	}
	// go/db 回退到比存档更旧的版本:认领就拒、不抬代次,现任还是 B。
	if _, err := db.ExecContext(ctx, "UPDATE player_store SET schema_gen=? WHERE player_id=7 AND kind=0", testKnownGen+1); err != nil {
		t.Fatal(err)
	}
	tooNew, err := store.LoadAndClaim(ctx, &storepb.LoadAndClaimRequest{PlayerId: 7, OwnerEpoch: 300, InstanceId: instanceA, BinarySchemaGen: testKnownGen})
	if err != nil || tooNew.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_SCHEMA_TOO_NEW || tooNew.GetOwnerEpoch() != 200 {
		t.Fatalf("resp=%+v err=%v", tooNew, err)
	}
}

// scene 比本 go/db 新(数据覆写审计 r2-ps#11):认领回 TOO_NEW、不抬代次,旧持有者照常提交;
// 带本 go/db 不认识的行种存盘回 TOO_NEW(可重试),整笔不写。
func TestIT_SceneNewerThanStore(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceA)
	wantSave(t, save(t, ctx, store, 7, 100, 1, instanceA, false, hot("from-a")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	newer, err := store.LoadAndClaim(ctx, &storepb.LoadAndClaimRequest{PlayerId: 7, OwnerEpoch: 200, InstanceId: instanceB, BinarySchemaGen: testKnownGen + 1})
	if err != nil || newer.GetResult() != storepb.LoadAndClaimResult_LOAD_AND_CLAIM_SCHEMA_TOO_NEW || newer.GetOwnerEpoch() != 100 {
		t.Fatalf("resp=%+v err=%v", newer, err)
	}
	// 没抬代次:A 仍是现任,照常提交。
	wantSave(t, save(t, ctx, store, 7, 100, 2, instanceA, false, hot("still-a")), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	unknown := &storepb.PlayerStoreRow{Kind: storepb.PlayerStoreKind(999), Payload: []byte("from-a-newer-binary")}
	resp, err := store.Save(ctx, &storepb.SavePlayerRequest{PlayerId: 7, OwnerEpoch: 100, SaveSeq: 3, SchemaGen: testKnownGen + 1,
		InstanceId: instanceA, Rows: []*storepb.PlayerStoreRow{hot("with-new-kind"), unknown}})
	if err != nil || resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_SCHEMA_TOO_NEW {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	final := claim(t, ctx, store, 7, 100, instanceA)
	if len(final.GetRows()) != 1 || payloadOf(final.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER) != "still-a" {
		t.Fatalf("a TOO_NEW save must not land: %v", final.GetRows())
	}
}

// nil payload 能写进 NOT NULL 列,读回来是空。
func TestIT_EmptyPayload(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceA)
	row := &storepb.PlayerStoreRow{Kind: storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER}
	wantSave(t, save(t, ctx, store, 7, 100, 1, instanceA, false, row), storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED)
	final := claim(t, ctx, store, 7, 100, instanceA)
	if payloadOf(final.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER) != "" {
		t.Fatalf("rows = %v", final.GetRows())
	}
}

// 两个实例同时认领同一个代次:只有一个成功。
func TestIT_ConcurrentClaimsSameEpoch(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	results := make([]storepb.LoadAndClaimResult, 2)
	var wg sync.WaitGroup
	for i, instance := range [][]byte{instanceA, instanceB} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := store.LoadAndClaim(ctx, &storepb.LoadAndClaimRequest{PlayerId: 7, OwnerEpoch: 100, InstanceId: instance, BinarySchemaGen: testKnownGen})
			if err != nil {
				t.Error(err)
				return
			}
			results[i] = resp.GetResult()
		}()
	}
	wg.Wait()
	claimed := 0
	for _, result := range results {
		if result == storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED {
			claimed++
		}
	}
	if claimed != 1 {
		t.Fatalf("results = %v, want exactly one claim", results)
	}
}

// 存盘与认领交错:认领成功之后,旧持有者不可能再提交;新持有者读到的序号就是最终序号。
// 这是「不回档」的核心性质。
func TestIT_ConcurrentSavesAndTakeover(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceA)

	var lastCommitted atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for q := uint64(1); ; q++ {
			select {
			case <-stop:
				return
			default:
			}
			resp, err := store.Save(ctx, &storepb.SavePlayerRequest{
				PlayerId: 7, OwnerEpoch: 100, SaveSeq: q, SchemaGen: 1, InstanceId: instanceA,
				Rows: []*storepb.PlayerStoreRow{hot(fmt.Sprintf("q%d", q))},
			})
			if err != nil {
				t.Error(err)
				return
			}
			if resp.GetResult() != storepb.SavePlayerResult_SAVE_PLAYER_COMMITTED {
				return // 被接管了
			}
			lastCommitted.Store(q)
		}
	}()
	time.Sleep(200 * time.Millisecond)
	taken := claim(t, ctx, store, 7, 200, instanceB)
	wantClaim(t, taken, storepb.LoadAndClaimResult_LOAD_AND_CLAIM_CLAIMED)
	close(stop)
	<-done
	last := lastCommitted.Load()
	if taken.GetSaveSeq() != last {
		t.Fatalf("claim read seq %d, but the old holder's last commit was %d", taken.GetSaveSeq(), last)
	}
	if want := fmt.Sprintf("q%d", last); last > 0 && payloadOf(taken.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER) != want {
		t.Fatalf("claim read %q, want %q", payloadOf(taken.GetRows(), storepb.PlayerStoreKind_PLAYER_STORE_KIND_CHARACTER), want)
	}
}

// 一笔存盘的多行要么全提交,要么全不提交:用取消的 ctx 模拟事务中断,断言库里没有部分写入。
func TestIT_CanceledSaveLeavesNothing(t *testing.T) {
	store, db, ctx := itStore(t)
	seedOwner(t, ctx, db, 7)
	claim(t, ctx, store, 7, 100, instanceA)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Save(canceled, &storepb.SavePlayerRequest{PlayerId: 7, OwnerEpoch: 100, SaveSeq: 1, SchemaGen: 1, InstanceId: instanceA, Rows: []*storepb.PlayerStoreRow{hot("x"), asset("y")}}); err == nil {
		t.Fatal("a canceled save must report an error")
	}
	final := claim(t, ctx, store, 7, 100, instanceA)
	if len(final.GetRows()) != 0 || final.GetSaveSeq() != 0 {
		t.Fatalf("response = %+v", final)
	}
}

// 表不存在:VerifySchema 拒绝打开这个存档库。
func TestIT_VerifySchemaRejectsMissingTable(t *testing.T) {
	store, db, ctx := itStore(t)
	if _, err := db.ExecContext(ctx, "DROP TABLE player_store"); err != nil {
		t.Fatal(err)
	}
	if err := VerifySchema(ctx, db); err == nil {
		t.Fatal("missing table must be rejected")
	}
	if _, err := store.Save(ctx, &storepb.SavePlayerRequest{PlayerId: 7, OwnerEpoch: 100, SaveSeq: 1, SchemaGen: 1, InstanceId: instanceA}); err == nil {
		t.Fatal("a save on a missing table must report an error")
	}
}
