package data

// inbox_test.go —— 开信箱只读自己该看的邮件(docs/design/mail-system.md 2026-12-22 一节):候选的四段各从一条索引的等值进,
// 而且一封该看见的都不能漏。前者不连库钉语句文本;后者连真 TiDB(门控同 repo_integration_test.go),拿不带候选的原条件逐人对答案。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"

	mailpb "proto/mail"
	"shared/workshard"
)

// 候选每一段都从索引的首列等值进;少了它就退回「把全服的共享邮件读一遍再过滤」。占位符个数与实参一致。
func TestInboxCandidatesEnterEachIndexByEquality(t *testing.T) {
	segments := strings.Split(inboxCandidates, "UNION ")
	entries := []string{
		"FROM mail_message WHERE owner_player_id=? AND guild_id=0 AND expire_ms>?",
		"FROM mail_message WHERE owner_player_id=0 AND guild_id IN (0,?) AND expire_ms>?",
		"FROM mail_campaign_recipient WHERE player_id=? AND expire_ms>?",
		"FROM mail_state WHERE player_id=? AND claim_state NOT IN (0,1,3)",
	}
	if len(segments) != len(entries) {
		t.Fatalf("候选应是 %d 段,得到 %d 段:\n%s", len(entries), len(segments), inboxCandidates)
	}
	for i, entry := range entries {
		if !strings.Contains(segments[i], entry) {
			t.Fatalf("第 %d 段应从索引首列的等值进(%s):\n%s", i+1, entry, segments[i])
		}
	}
	rowsSQL, args := inboxRows(7, 77, 1000)
	if got := strings.Count(rowsSQL, "?"); got != len(args) {
		t.Fatalf("占位符 %d 个,实参 %d 个:\n%s", got, len(args), rowsSQL)
	}
	if !strings.Contains(rowsSQL, visiblePredicate) {
		t.Fatal("候选只管少读,能不能看见仍要由 visiblePredicate 判")
	}
}

// 候选不漏:各种邮件都造一份,每个人、每个帮看到的必须与「不带候选、只按可见条件扫整张表」逐封相同。
func TestTiDBInboxCandidatesCoverEveryVisibleMail(t *testing.T) {
	ctx, db, r := mailFixture(t)
	directory := r.guilds.(*mailTestDirectory)
	const player, other, outsider = uint64(7), uint64(9), uint64(8) // 7、9 在活动名单里,8 不在
	mustSend := func(caller string, kind mailpb.MailKind, in *mailpb.SendMailRequest) uint64 {
		t.Helper()
		sent, err := r.Send(ctx, caller, kind, in)
		if err != nil {
			t.Fatal(err)
		}
		return sent.MailId
	}
	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const personalKind, guildKind, systemKind = mailpb.MailKind_MAIL_KIND_PERSONAL, mailpb.MailKind_MAIL_KIND_GUILD, mailpb.MailKind_MAIL_KIND_SYSTEM

	live := mustSend("rank", personalKind, personal(1, player))
	mustSend("rank", personalKind, personal(2, other))
	expired := mustSend("rank", personalKind, personal(3, player))
	claiming := mustSend("rank", personalKind, personal(4, player)) // 过期了,但领取还在途:仍要显示
	mustExec("UPDATE mail_message SET expire_ms=1 WHERE mail_id IN (?,?)", expired, claiming)
	mustExec("UPDATE mail_state SET claim_state=2 WHERE player_id=? AND mail_id=?", player, claiming)
	deleted := mustSend("rank", personalKind, personal(5, player))
	if _, _, err := r.Read(ctx, player, deleted); err != nil {
		t.Fatal(err)
	}
	mustExec("UPDATE mail_state SET deleted_ms=1 WHERE player_id=? AND mail_id=?", player, deleted)

	system := mustSend("admin", systemKind, &mailpb.SendMailRequest{SenderKind: 1, RequestId: 10, Title: "公告", Body: "全服可见"})
	systemExpired := mustSend("admin", systemKind, &mailpb.SendMailRequest{SenderKind: 1, RequestId: 11, Title: "公告", Body: "已过期"})
	mustExec("UPDATE mail_message SET expire_ms=1 WHERE mail_id=?", systemExpired)
	mine := mustSend("guild", guildKind, &mailpb.SendMailRequest{SenderKind: 2, RequestId: 20, GuildId: 77, Title: "本帮", Body: "77 可见"})
	mustSend("guild", guildKind, &mailpb.SendMailRequest{SenderKind: 2, RequestId: 21, GuildId: 78, Title: "别的帮", Body: "78 可见"})

	mailCampaign(t, ctx, r, 11, 100, true)  // 名单里有 7、9
	mailCampaign(t, ctx, r, 12, 101, false) // 还没封存:谁都看不见
	mailCampaign(t, ctx, r, 13, 102, true)  // 过期,7 的领取转了人工:只有 7 还看得见
	campaign := func(id uint64) (mailID uint64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, "SELECT mail_id FROM mail_campaign WHERE campaign_id=?", id).Scan(&mailID); err != nil {
			t.Fatal(err)
		}
		return mailID
	}
	manual := campaign(13)
	if _, err := r.Read(ctx, player, manual); err != nil {
		t.Fatal(err)
	}
	mustExec("UPDATE mail_state SET claim_state=4 WHERE player_id=? AND mail_id=?", player, manual)
	mustExec("UPDATE mail_message SET expire_ms=1 WHERE mail_id=?", manual)
	mustExec("UPDATE mail_campaign_recipient SET expire_ms=1 WHERE mail_id=?", manual)
	// 帮会活动:名单里有 7,看的时候他可能已经不在那个帮。
	hash, _, err := ShardHash([]uint64{player})
	if err != nil {
		t.Fatal(err)
	}
	manifest := sha256.Sum256([]byte(fmt.Sprintf("v1\n0:%s:1\n", hash)))
	guildReward := mustSend("guild", guildKind, &mailpb.SendMailRequest{SenderKind: 2, RequestId: 22, GuildId: 77, Title: "帮会奖励", Body: "退帮仍可领",
		Attachments: &mailpb.MailAttachments{Currencies: []*mailpb.MailCurrency{{Amount: 1}}}, CampaignId: 14, ManifestGeneration: 1,
		ExpectedRecipientCount: 1, ExpectedShardCount: 1, ManifestHash: hex.EncodeToString(manifest[:])})
	if _, err = r.Import(ctx, "guild", &mailpb.ImportMailRecipientsRequest{SenderKind: 2, CampaignId: 14, ManifestGeneration: 1, PlayerIds: []uint64{player}}); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Seal(ctx, "guild", &mailpb.SealMailCampaignRequest{SenderKind: 2, CampaignId: 14, ManifestGeneration: 1}); err != nil {
		t.Fatal(err)
	}

	listed := func(who uint64) map[uint64]bool {
		t.Helper()
		page, err := r.List(ctx, who, &mailpb.ListMailsRequest{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		got := map[uint64]bool{}
		for _, mail := range page.Mails {
			if got[mail.MailId] {
				t.Fatalf("玩家 %d 的信箱里 %d 出现两次", who, mail.MailId)
			}
			got[mail.MailId] = true
		}
		return got
	}
	// 对答案:候选那一层拿掉,只按可见条件扫整张表。
	scanned := func(who, guild uint64) map[uint64]bool {
		t.Helper()
		now := uint64(r.now().UnixMilli())
		rows, err := db.QueryContext(ctx, "SELECT m.mail_id FROM mail_message m LEFT JOIN mail_state s ON s.player_id=? AND s.mail_id=m.mail_id WHERE "+visiblePredicate+
			" AND COALESCE(s.deleted_ms,0)=0 AND (m.expire_ms>? OR s.claim_state NOT IN (0,1,3))", who, who, who, guild, now)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		want := map[uint64]bool{}
		for rows.Next() {
			var id uint64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			want[id] = true
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return want
	}
	for _, guild := range []uint64{0, 77, 78} {
		for _, who := range []uint64{player, other, outsider} {
			directory.setGuild(who, guild)
			if got, want := fmt.Sprint(listed(who)), fmt.Sprint(scanned(who, guild)); got != want {
				t.Fatalf("玩家 %d 在帮 %d:信箱 %s,按可见条件应为 %s", who, guild, got, want)
			}
		}
	}
	// 上面两边用的是同一个可见条件,再拿写死的期望核一次,免得两边一起错。
	directory.setGuild(player, 77)
	want := map[uint64]bool{live: true, claiming: true, system: true, mine: true, campaign(11): true, manual: true, guildReward: true}
	if got := listed(player); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("玩家 7 在帮 77 应看到 %v,得到 %v", want, got)
	}
	directory.setGuild(player, 0)
	delete(want, mine) // 帮会文本跟着当前的帮走;活动资格不跟
	if got := listed(player); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("玩家 7 退帮之后应看到 %v,得到 %v", want, got)
	}

	// 清理索引的片号两处发件都写了;漏写的行全落在第 0 片,清理照样删得掉,只是写入又挤回一个末尾,所以单独核。
	rows, err := db.QueryContext(ctx, "SELECT mail_id,work_shard FROM mail_message")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uint64
		var shard int
		if err := rows.Scan(&id, &shard); err != nil {
			t.Fatal(err)
		}
		if shard != workshard.ShardOf(id) {
			t.Fatalf("邮件 %d 的 work_shard = %d,应为 %d", id, shard, workshard.ShardOf(id))
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// 一键清空:读过的一次删完,附件没领完的、没读过的、别人的都留着。过期的信箱里本来就不显示,不去碰,留给清扫回收。
func TestTiDBClearReadMailsKeepsUnclaimedAndUnread(t *testing.T) {
	ctx, db, r := mailFixture(t)
	const player, other = uint64(7), uint64(9)
	send := func(request, recipient uint64) uint64 {
		t.Helper()
		sent, err := r.Send(ctx, "rank", mailpb.MailKind_MAIL_KIND_PERSONAL, personal(request, recipient))
		if err != nil {
			t.Fatal(err)
		}
		return sent.MailId
	}
	read := func(who, id uint64) {
		t.Helper()
		if _, err := r.Read(ctx, who, id); err != nil {
			t.Fatal(err)
		}
	}
	setClaim := func(who, id uint64, state int) {
		t.Helper()
		if _, err := db.ExecContext(ctx, "UPDATE mail_state SET claim_state=? WHERE player_id=? AND mail_id=?", state, who, id); err != nil {
			t.Fatal(err)
		}
	}
	readAndClaimed := func(request, recipient uint64) uint64 {
		t.Helper()
		id := send(request, recipient)
		read(recipient, id)
		setClaim(recipient, id, 3)
		return id
	}

	notice, err := r.Send(ctx, "admin", mailpb.MailKind_MAIL_KIND_SYSTEM, &mailpb.SendMailRequest{SenderKind: 1, RequestId: 10, Title: "公告", Body: "全服可见"})
	if err != nil {
		t.Fatal(err)
	}
	read(player, notice.MailId)
	wantDeleted := []uint64{notice.MailId, readAndClaimed(1, player), readAndClaimed(2, player), readAndClaimed(3, player)}
	unclaimed, claiming := send(4, player), send(5, player)
	read(player, unclaimed)
	read(player, claiming)
	setClaim(player, claiming, 2)
	wantProtected := []uint64{unclaimed, claiming}
	unread, expired, others := send(6, player), readAndClaimed(7, player), readAndClaimed(8, other)
	if _, err = db.ExecContext(ctx, "UPDATE mail_message SET expire_ms=1 WHERE mail_id=?", expired); err != nil {
		t.Fatal(err)
	}
	slices.Sort(wantDeleted)
	slices.Sort(wantProtected)

	deleted, protected, err := r.Delete(ctx, player, nil, true)
	if err != nil || !slices.Equal(deleted, wantDeleted) || !slices.Equal(protected, wantProtected) {
		t.Fatalf("清空应删 %v、留 %v,得到 %v、%v(%v)", wantDeleted, wantProtected, deleted, protected, err)
	}
	deleted, protected, err = r.Delete(ctx, player, nil, true)
	if err != nil || len(deleted) != 0 || !slices.Equal(protected, wantProtected) {
		t.Fatalf("再点一次没有可删的,得到 %v、%v(%v)", deleted, protected, err)
	}
	page, err := r.List(ctx, player, &mailpb.ListMailsRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var left []uint64
	for _, mail := range page.Mails {
		left = append(left, mail.MailId)
	}
	slices.Sort(left)
	want := append(slices.Clone(wantProtected), unread)
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Fatalf("信箱里应剩 %v,得到 %v", want, left)
	}
	var untouched int
	if err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_state WHERE deleted_ms=0 AND (player_id=? AND mail_id=? OR player_id=? AND mail_id=?)", player, expired, other, others).Scan(&untouched); err != nil || untouched != 2 {
		t.Fatalf("过期的和别人的不该动,还在的有 %d 封(%v)", untouched, err)
	}
}
