package data

// sweep_test.go —— 过期清理按 mail_id 分片(缺口清单第 25 条第四批,docs/design/assetop-redelivery-sharding-20261110.md §14.2)
// 的 SQL 层回归:纯函数钉住条件的位置与占位符;TiDB 用例(门控同 repo_integration_test.go 的 MAIL_RANK_TEST_TIDB)钉住真库效果。

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	assetpb "proto/common/asset"
	mailpb "proto/mail"
	"shared/assetop"
	"shared/authoritysql"
	"shared/workshard"
)

// 一条删不掉不挡后面的;闸门冻结、预算用完就停。只回第一个错误:先失败后冻结的一轮不能被判成「确定没写」。
func TestSweepEachGoesPastOneBadCandidate(t *testing.T) {
	broken, other := errors.New("broken row"), errors.New("other row")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		outcomes []error
		visited  int
		want     error
		frozen   bool
	}{
		{"都删掉了", context.Background(), []error{nil, nil}, 2, nil, false},
		{"中间一条坏的,后面照删", context.Background(), []error{nil, broken, nil}, 3, broken, false},
		{"两条坏的,回第一条", context.Background(), []error{broken, other, nil}, 3, broken, false},
		{"冻结就停,确定没写", context.Background(), []error{nil, authoritysql.ErrWriterFrozen, nil}, 2, authoritysql.ErrWriterFrozen, true},
		{"先失败后冻结,不算确定没写", context.Background(), []error{broken, authoritysql.ErrWriterFrozen, nil}, 2, broken, false},
		{"预算用完就停", cancelled, []error{broken, nil}, 1, broken, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visited := 0
			err := sweepEach(tc.ctx, tc.outcomes, func(outcome error) error { visited++; return outcome })
			if visited != tc.visited || !errors.Is(err, tc.want) || authoritysql.IsWriterFrozen(err) != tc.frozen {
				t.Fatalf("visited=%d err=%v frozen=%v, want visited=%d err=%v frozen=%v",
					visited, err, authoritysql.IsWriterFrozen(err), tc.visited, tc.want, tc.frozen)
			}
		})
	}
}

// 候选读与非法行计数都带片号列的条件(清理索引以它打头),放在 LIMIT 之前,都不排序(读够就停);占位符个数与 Sweep 传的实参一致
// (候选读:cutoff、片号……、limit;计数:片号……、limit);零值条件不过滤;两条都是普通读。
func TestSweepQueriesPutShardFilterBeforeLimit(t *testing.T) {
	mine := map[string]bool{workshard.ShardKey(SweepWorkKind, 33): true, workshard.ShardKey(SweepWorkKind, 9): true}
	owned := workshard.SQLShardColumnFilter(func(key string) bool { return mine[key] }, SweepWorkKind, SweepShardColumn)
	if got := owned.SQL(); got != "m.work_shard IN(?,?)" {
		t.Fatalf("分片条件应落在片号列上: %q", got)
	}
	if got := fmt.Sprint(owned.Args()); got != "[9 33]" {
		t.Fatalf("片号应按升序只走绑定参数: %s", got)
	}
	candidates := sweepCandidateQuery(owned)
	if !strings.HasSuffix(candidates, " AND m.work_shard IN(?,?) LIMIT ?") {
		t.Fatalf("候选读的分片条件必须在 LIMIT 之前,而且不排序:\n  %s", candidates)
	}
	if got, want := strings.Count(candidates, "?"), 1+len(owned.Args())+1; got != want {
		t.Fatalf("候选读占位符 %d 个,Sweep 传 %d 个实参", got, want)
	}
	invalid := sweepInvalidCountQuery(owned)
	if !strings.Contains(invalid, " WHERE m.work_shard IN(?,?) AND m.expire_ms=0 LIMIT ?)") {
		t.Fatalf("非法行计数应走片号列加 expire_ms 等值、在 LIMIT 之前:\n  %s", invalid)
	}
	if got, want := strings.Count(invalid, "?"), len(owned.Args())+1; got != want {
		t.Fatalf("非法行计数占位符 %d 个,Sweep 传 %d 个实参", got, want)
	}
	for _, query := range []string{candidates, invalid} {
		if strings.Contains(strings.ToUpper(query), "FOR UPDATE") {
			t.Fatalf("候选读与非法行计数都必须是普通读: %s", query)
		}
	}
	if zero := sweepCandidateQuery(workshard.Filter{}); !strings.HasSuffix(zero, " AND 1=1 LIMIT ?") {
		t.Fatalf("零值条件不过滤: %s", zero)
	}
}

// 终态资产指令清理的候选读:片按 player_id 取模(索引带着它)、在 LIMIT 之前,占位符与实参一致,是普通读。
// 回完整主键;表分了区时只读本副本负责的分区(别名接在 PARTITION 子句之后),没分区的库只差这个子句。
func TestTerminalAssetOpSweepQueryPutsShardFilterBeforeLimit(t *testing.T) {
	mine := map[string]bool{workshard.ShardKey(SweepWorkKind, 5): true}
	owned := workshard.SQLFilter(func(key string) bool { return mine[key] }, SweepWorkKind, AssetOpSweepShardColumn)
	query := assetOpSweepCandidateQuery(owned, true)
	if !strings.HasSuffix(query, " AND MOD(o.player_id,64) IN(?) LIMIT ?") {
		t.Fatalf("分片条件应按 player_id 取模、在 LIMIT 之前:\n  %s", query)
	}
	if !strings.HasPrefix(query, "SELECT o.op_id,o.player_id FROM mail_asset_op PARTITION (p5) o WHERE ") {
		t.Fatalf("候选读应回完整主键、只读本副本负责的分区:\n  %s", query)
	}
	if unpartitioned := assetOpSweepCandidateQuery(owned, false); unpartitioned != strings.Replace(query, " PARTITION (p5)", "", 1) {
		t.Fatalf("没分区的库只差 PARTITION 子句:\n  %s", unpartitioned)
	}
	if got, want := strings.Count(query, "?"), 1+len(owned.Args())+1; got != want {
		t.Fatalf("候选读占位符 %d 个,SweepTerminalAssetOps 传 %d 个实参", got, want)
	}
	if strings.Contains(strings.ToUpper(query), "FOR UPDATE") {
		t.Fatalf("候选读必须是普通读: %s", query)
	}
}

// 删一封邮件的三条语句:个人邮件的派生表都带收件人(只读他那一个分区),广播邮件按 mail_id 读遍各分区;
// 两套语句的占位符个数都与实参一致,复核都加锁,删状态行的条数上限都是 remaining。
func TestSweepDeleteSQLScopesPersonalMailToRecipient(t *testing.T) {
	const mailID, recipient, cutoff, remaining = uint64(700), uint64(42), uint64(9000), 5
	for name, owner := range map[string]uint64{"个人邮件": recipient, "广播邮件": 0} {
		recheck, deleteStates, deleteMessage := sweepDeleteSQL(mailID, owner, cutoff, remaining)
		for step, statement := range map[string]boundSQL{"复核": recheck, "删状态行": deleteStates, "删邮件行": deleteMessage} {
			if got, want := strings.Count(statement.query, "?"), len(statement.args); got != want {
				t.Fatalf("%s %s:占位符 %d 个,实参 %d 个:\n  %s", name, step, got, want, statement.query)
			}
			derived := strings.Count(statement.query, "mail_state") + strings.Count(statement.query, "mail_asset_op")
			scoped := strings.Count(statement.query, "player_id=?")
			if owner != 0 && scoped != derived {
				t.Fatalf("%s %s:%d 处派生表只有 %d 处带收件人:\n  %s", name, step, derived, scoped, statement.query)
			}
			if owner == 0 && scoped != 0 {
				t.Fatalf("%s %s:广播邮件的派生行不属于某一个玩家,不能带 player_id:\n  %s", name, step, statement.query)
			}
		}
		if !strings.HasSuffix(recheck.query, " FOR UPDATE") || recheck.args[0] != mailID || recheck.args[1] != cutoff {
			t.Fatalf("%s:复核应按 mail_id 点锁并带 cutoff: %s %v", name, recheck.query, recheck.args)
		}
		if last := deleteStates.args[len(deleteStates.args)-1]; last != remaining {
			t.Fatalf("%s:删状态行的条数上限应为 remaining: %v", name, deleteStates.args)
		}
	}
}

// 终态资产指令清理只删终结早于 cutoff 的 APPLIED / REJECTED / ABANDONED;PENDING、MANUAL、未指定、未知状态与
// 还在保留期内的都留。report_only 只数不删;片不归本副本时不读不删。
func TestTiDBSweepTerminalAssetOpsKeepsUnfinishedAndRecentOps(t *testing.T) {
	ctx, db, repo := mailFixture(t)
	for i, status := range []uint32{1, 2, 3, 4, 5, 0, 99} { // op 9100..9106,终结时刻(next_attempt_ms)都是 0
		insertMailAssetOp(t, ctx, db, uint64(9100+i), uint64(i+1), status)
	}
	cutoff := uint64(time.Now().UnixMilli())
	insertMailAssetOp(t, ctx, db, 9107, 8, 2)
	if _, err := db.ExecContext(ctx, "UPDATE mail_asset_op SET next_attempt_ms=? WHERE op_id=9107", cutoff+1); err != nil {
		t.Fatal(err)
	}
	none := workshard.SQLFilter(func(string) bool { return false }, SweepWorkKind, AssetOpSweepShardColumn)
	if stats, err := repo.SweepTerminalAssetOps(ctx, cutoff, 100, true, none); err != nil || stats != (SweepStats{}) {
		t.Fatalf("一片都不归本副本时不该读到、删到任何指令: %+v %v", stats, err)
	}
	if stats, err := repo.SweepTerminalAssetOps(ctx, cutoff, 100, false, workshard.Filter{}); err != nil || stats.Candidates != 3 || stats.Deleted != 0 {
		t.Fatalf("report_only 应只数出 3 条、不删: %+v %v", stats, err)
	}
	if stats, err := repo.SweepTerminalAssetOps(ctx, cutoff, 100, true, workshard.Filter{}); err != nil || stats.Candidates != 3 || stats.Deleted != 3 {
		t.Fatalf("应删掉 APPLIED / REJECTED / ABANDONED 3 条: %+v %v", stats, err)
	}
	rows, err := db.QueryContext(ctx, "SELECT op_id FROM mail_asset_op ORDER BY op_id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var left []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		left = append(left, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(left); got != "[9100 9103 9105 9106 9107]" {
		t.Fatalf("PENDING、MANUAL、未指定、未知状态与保留期内的终态都该留下: 剩 %s", got)
	}
}

// 「最老未决行」只看这条流的 PENDING 行:别的流更老的、已终结的都不算;没有这条流的行时回 false。
func TestTiDBOldestPendingLooksOnlyAtThePendingRowsOfTheStream(t *testing.T) {
	ctx, db, repo := mailFixture(t)
	for i, row := range []struct {
		stream, status uint32
		createdMs      uint64
	}{{5, 1, 3000}, {5, 1, 2000}, {5, 2, 100}, {4, 1, 1000}} {
		opID := uint64(9200 + i)
		insertMailAssetOp(t, ctx, db, opID, uint64(i+1), row.status)
		if _, err := db.ExecContext(ctx, "UPDATE mail_asset_op SET stream=?,created_ms=? WHERE op_id=?", row.stream, row.createdMs, opID); err != nil {
			t.Fatal(err)
		}
	}
	for stream, want := range map[assetpb.AssetOpStream]uint64{5: 2000, 4: 1000, 3: 0} {
		got, found, err := repo.OldestPendingCreatedMs(ctx, stream)
		if err != nil || got != want || found != (want != 0) {
			t.Fatalf("流 %d 最老的未决行应是 %d: got=%d found=%t err=%v", stream, want, got, found, err)
		}
	}
}

// 日对账按类计数:只数未决行,翻页不漏不重,分类用 assetop 的口径(投过且回 UNKNOWN 的归 alert,还没投过的不算)。
func TestTiDBCountPendingByClassPagesThroughEveryPendingRow(t *testing.T) {
	ctx, db, repo := mailFixture(t)
	const now = uint64(10_000)
	const unknown, retry, notHere = assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN, assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_RETRY, assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_NOT_HERE
	for i, row := range []struct {
		status, attempts uint32
		outcome          assetpb.AssetOpOutcome
		reason           uint32
		createdMs        uint64
	}{
		{1, 0, unknown, 0, 9000},                           // 还没投过:在线重试
		{1, 3, unknown, 0, 4000},                           // 投过、scene 答不上来:要人看
		{1, 5, retry, 0, 7000},                             // 在线重试
		{2, 1, unknown, 0, 1000},                           // 已终结,不数
		{1, 9, notHere, 0, 6000},                           // 找不到人:离线
		{1, 9, notHere, assetop.ReasonPlayerNotHere, 8000}, // scene 自己说人不在:在线重试
	} {
		opID := uint64(9300 + i)
		insertMailAssetOp(t, ctx, db, opID, uint64(i+1), row.status)
		if _, err := db.ExecContext(ctx, "UPDATE mail_asset_op SET stream=5,attempts=?,last_outcome=?,last_reason=?,created_ms=? WHERE op_id=?",
			row.attempts, uint32(row.outcome), row.reason, row.createdMs, opID); err != nil {
			t.Fatal(err)
		}
	}
	want := []assetop.ClassCount{
		{Stream: 5, Class: assetop.PendingOnlineRetry, Rows: 3, OldestAgeMs: 3000},
		{Stream: 5, Class: assetop.PendingOffline, Rows: 1, OldestAgeMs: 4000},
		{Stream: 5, Class: assetop.PendingAlert, Rows: 1, OldestAgeMs: 6000},
	}
	for _, pageRows := range []int{1, 2, 5, pendingAuditPageRows} { // 5 = 恰好读满一页,还要再读一页空的
		got, err := repo.countPendingByClass(ctx, now, 0, pageRows)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("每页 %d 行: got=%+v err=%v, want %+v", pageRows, got, err, want)
		}
	}
}

// 两个副本按 mail_id 互补分片:各自只删自己片里的过期邮件(连同 state 行),合起来一封不漏;一片都不归本副本时什么都不读、不删。
func TestTiDBSweepDeletesOnlyOwnedShards(t *testing.T) {
	ctx, db, repo := mailFixture(t)
	var ids []uint64
	for request := uint64(1); request <= 6; request++ {
		sent, err := repo.Send(ctx, "rank", mailpb.MailKind_MAIL_KIND_PERSONAL, personal(1100+request, 7))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sent.MailId)
	}
	if _, err := db.ExecContext(ctx, "UPDATE mail_message SET expire_ms=1"); err != nil {
		t.Fatal(err)
	}
	// 副本 a 负责前三封所在的片,副本 b 负责其余全部片。
	aShards := map[int]bool{}
	for _, id := range ids[:3] {
		aShards[workshard.ShardOf(id)] = true
	}
	for _, id := range ids[3:] {
		if aShards[workshard.ShardOf(id)] {
			t.Fatalf("夹具前提:前三封与后三封不在同一片(mail_id %v)", ids)
		}
	}
	ownsA := func(key string) bool {
		for shard := range aShards {
			if key == workshard.ShardKey(SweepWorkKind, shard) {
				return true
			}
		}
		return false
	}
	ownsB := func(key string) bool { return !ownsA(key) }
	cutoff := uint64(time.Now().UnixMilli())
	remainingMail := func() string {
		rows, err := db.QueryContext(ctx, "SELECT mail_id FROM mail_message ORDER BY mail_id")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var left []uint64
		for rows.Next() {
			var id uint64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			left = append(left, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(left)
	}

	none := workshard.SQLShardColumnFilter(func(string) bool { return false }, SweepWorkKind, SweepShardColumn)
	report, err := repo.Sweep(ctx, cutoff, 100, true, none)
	if err != nil || report.Personal.Candidates != 0 || report.Personal.Deleted != 0 {
		t.Fatalf("一片都不归本副本时不该读到、删到任何邮件: %+v %v", report, err)
	}
	report, err = repo.Sweep(ctx, cutoff, 100, true, workshard.SQLShardColumnFilter(ownsA, SweepWorkKind, SweepShardColumn))
	if err != nil || report.Personal.Candidates != 3 || report.Personal.Deleted != 3 || report.SystemState.Deleted != 3 {
		t.Fatalf("副本 a 应只删自己片里的 3 封(连同 3 行 state): %+v %v", report, err)
	}
	if got, want := remainingMail(), fmt.Sprint(ids[3:]); got != want {
		t.Fatalf("副本 a 删完之后应只剩副本 b 的邮件: 剩 %s,应为 %s", got, want)
	}
	report, err = repo.Sweep(ctx, cutoff, 100, true, workshard.SQLShardColumnFilter(ownsB, SweepWorkKind, SweepShardColumn))
	if err != nil || report.Personal.Deleted != 3 {
		t.Fatalf("副本 b 应删掉其余 3 封: %+v %v", report, err)
	}
	if got := remainingMail(); got != "[]" {
		t.Fatalf("两个副本合起来应一封不漏: 剩 %s", got)
	}
	var states int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_state").Scan(&states); err != nil || states != 0 {
		t.Fatalf("state 行应随邮件一起删掉: %d %v", states, err)
	}
}

// r2-craft#3:过期清理把邮件行连同 state 删掉之后,同一 (sender_kind, request_id) 重寄仍回原 mail_id、不再建第二封;
// 同键换了内容按冲突回。判重依据是收据表,清理不碰它(docs/design/mail-system.md §2.4)。
func TestTiDBResendAfterSweepReturnsOriginalMail(t *testing.T) {
	ctx, db, repo := mailFixture(t)
	first, err := repo.Send(ctx, "rank", mailpb.MailKind_MAIL_KIND_PERSONAL, personal(1201, 7))
	if err != nil || first.Duplicated {
		t.Fatalf("首发应建新信: %+v %v", first, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE mail_message SET expire_ms=1 WHERE mail_id=?", first.MailId); err != nil {
		t.Fatal(err)
	}
	report, err := repo.Sweep(ctx, uint64(time.Now().UnixMilli()), 100, true, workshard.Filter{})
	if err != nil || report.Personal.Deleted != 1 {
		t.Fatalf("过期清理应删掉这封: %+v %v", report, err)
	}
	again, err := repo.Send(ctx, "rank", mailpb.MailKind_MAIL_KIND_PERSONAL, personal(1201, 7))
	if err != nil || !again.Duplicated || again.MailId != first.MailId {
		t.Fatalf("清理之后重寄应回原 mail_id %d、不再建信: %+v %v", first.MailId, again, err)
	}
	var messages int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_message WHERE sender_kind=3 AND request_id=1201").Scan(&messages); err != nil || messages != 0 {
		t.Fatalf("重寄不应新建邮件行: %d %v", messages, err)
	}
	changed := personal(1201, 7)
	changed.Body = "换了正文"
	if _, err := repo.Send(ctx, "rank", mailpb.MailKind_MAIL_KIND_PERSONAL, changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("同键换了内容应按冲突回: %v", err)
	}
}
