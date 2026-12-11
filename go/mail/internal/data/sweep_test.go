package data

// sweep_test.go —— 过期清理按 mail_id 分片(缺口清单第 25 条第四批,docs/design/assetop-redelivery-sharding-20261110.md §14.2)
// 的 SQL 层回归:纯函数钉住条件的位置与占位符;TiDB 用例(门控同 repo_integration_test.go 的 MAIL_RANK_TEST_TIDB)钉住真库效果。

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	mailpb "proto/mail"
	"shared/workshard"
)

// 候选读与无效行抽样都把分片条件放在 ORDER BY / LIMIT 之前;占位符个数与 Sweep 传的实参一致
// (候选读:cutoff、片号……、limit;抽样:片号……、limit);零值条件不过滤;两条都是普通读。
func TestSweepQueriesPutShardFilterBeforeLimit(t *testing.T) {
	mine := map[string]bool{workshard.ShardKey(SweepWorkKind, 33): true, workshard.ShardKey(SweepWorkKind, 9): true}
	owned := workshard.SQLFilter(func(key string) bool { return mine[key] }, SweepWorkKind, SweepShardColumn)
	if got := owned.SQL(); got != "MOD(m.mail_id,64) IN(?,?)" {
		t.Fatalf("分片条件应按 mail_id 取模: %q", got)
	}
	if got := fmt.Sprint(owned.Args()); got != "[9 33]" {
		t.Fatalf("片号应按升序只走绑定参数: %s", got)
	}
	candidates := sweepCandidateQuery(owned)
	if !strings.HasSuffix(candidates, " AND MOD(m.mail_id,64) IN(?,?) ORDER BY m.expire_ms,m.mail_id LIMIT ?") {
		t.Fatalf("候选读的分片条件必须在 ORDER BY / LIMIT 之前:\n  %s", candidates)
	}
	if got, want := strings.Count(candidates, "?"), 1+len(owned.Args())+1; got != want {
		t.Fatalf("候选读占位符 %d 个,Sweep 传 %d 个实参", got, want)
	}
	sample := sweepInvalidSampleQuery(owned)
	if !strings.Contains(sample, " WHERE MOD(m.mail_id,64) IN(?,?) ORDER BY m.mail_id LIMIT ?) sample WHERE expire_ms=0") {
		t.Fatalf("抽样的分片条件必须在 LIMIT 之前:\n  %s", sample)
	}
	if got, want := strings.Count(sample, "?"), len(owned.Args())+1; got != want {
		t.Fatalf("抽样占位符 %d 个,Sweep 传 %d 个实参", got, want)
	}
	for _, query := range []string{candidates, sample} {
		if strings.Contains(strings.ToUpper(query), "FOR UPDATE") {
			t.Fatalf("候选读与抽样都必须是普通读: %s", query)
		}
	}
	if zero := sweepCandidateQuery(workshard.Filter{}); !strings.HasSuffix(zero, " AND 1=1 ORDER BY m.expire_ms,m.mail_id LIMIT ?") {
		t.Fatalf("零值条件不过滤: %s", zero)
	}
}

// 终态资产指令清理的候选读:片按 player_id 取模(索引带着它)、在 LIMIT 之前,占位符与实参一致,是普通读。
func TestTerminalAssetOpSweepQueryPutsShardFilterBeforeLimit(t *testing.T) {
	mine := map[string]bool{workshard.ShardKey(SweepWorkKind, 5): true}
	owned := workshard.SQLFilter(func(key string) bool { return mine[key] }, SweepWorkKind, AssetOpSweepShardColumn)
	query := assetOpSweepCandidateQuery(owned)
	if !strings.HasSuffix(query, " AND MOD(o.player_id,64) IN(?) LIMIT ?") {
		t.Fatalf("分片条件应按 player_id 取模、在 LIMIT 之前:\n  %s", query)
	}
	if got, want := strings.Count(query, "?"), 1+len(owned.Args())+1; got != want {
		t.Fatalf("候选读占位符 %d 个,SweepTerminalAssetOps 传 %d 个实参", got, want)
	}
	if strings.Contains(strings.ToUpper(query), "FOR UPDATE") {
		t.Fatalf("候选读必须是普通读: %s", query)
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

	none := workshard.SQLFilter(func(string) bool { return false }, SweepWorkKind, SweepShardColumn)
	report, err := repo.Sweep(ctx, cutoff, 100, true, none)
	if err != nil || report.Personal.Candidates != 0 || report.Personal.Deleted != 0 {
		t.Fatalf("一片都不归本副本时不该读到、删到任何邮件: %+v %v", report, err)
	}
	report, err = repo.Sweep(ctx, cutoff, 100, true, workshard.SQLFilter(ownsA, SweepWorkKind, SweepShardColumn))
	if err != nil || report.Personal.Candidates != 3 || report.Personal.Deleted != 3 || report.SystemState.Deleted != 3 {
		t.Fatalf("副本 a 应只删自己片里的 3 封(连同 3 行 state): %+v %v", report, err)
	}
	if got, want := remainingMail(), fmt.Sprint(ids[3:]); got != want {
		t.Fatalf("副本 a 删完之后应只剩副本 b 的邮件: 剩 %s,应为 %s", got, want)
	}
	report, err = repo.Sweep(ctx, cutoff, 100, true, workshard.SQLFilter(ownsB, SweepWorkKind, SweepShardColumn))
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
