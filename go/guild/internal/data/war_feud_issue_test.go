package data

// 约战战书的发、应、随解散了结。一个帮同时至多一封待应答或进行中的战书(IssueFeud)。真库用例,夹具与跳过条件同 war_repo_test.go。

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "proto/guild"

	"guild/internal/war"
)

// 两个帮同时向同一个帮下战书,只成一封:先由用例占住目标帮的帮会行,两封都停在锁上,放开以后才一先一后往下走。
func TestIssueFeud_TwoChallengesAtOnceLeaveOne(t *testing.T) {
	f := openWarFixture(t)
	hold, err := f.db.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer hold.Rollback()
	_, err = lockGuildRow(f.ctx, hold, warTestTargetGuild)
	require.NoError(t, err)

	done := make(chan error, 2)
	for i, issuer := range []uint64{warTestIssuerGuild, warTestHunterGuild} {
		go func() {
			_, err := f.war.IssueFeud(f.ctx, &pb.GuildWarFeudRecord{
				FeudId: 66101 + uint64(i), ZoneId: warTestZone,
				IssuerGuildId: issuer, IssuerGuildName: "issuer",
				TargetGuildId: warTestTargetGuild, TargetGuildName: "target",
				CreatedAtMs: testNowMs, AcceptDeadlineMs: testNowMs + 600_000,
			}, war.DefaultFeudCooldownSec, testNowMs)
			done <- err
		}()
	}
	select {
	case err := <-done:
		t.Fatalf("a challenge finished while the target guild row was locked: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	require.NoError(t, hold.Commit())

	first, second := <-done, <-done
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first, "先拿到锁的一封成了")
	require.ErrorIs(t, second, ErrWarFeudAlreadyActive)
	var rows int
	require.NoError(t, f.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM guild_war_feud WHERE target_guild_id=?", warTestTargetGuild).Scan(&rows))
	assert.Equal(t, 1, rows)
}

// 应战书:只有收到战书的帮能应战,发书方只能撤回;过了应答时限、应过一次的都当作不在,行不变。
func TestRespondFeud(t *testing.T) {
	const (
		feudID   uint64 = 66301
		deadline        = testNowMs + 600_000
		pending         = pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_PENDING
		active          = pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE
		declined        = pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_DECLINED
	)
	// warSeedFeud 种的战书:目标帮发给猎手帮。
	cases := []struct {
		name       string
		responder  uint64
		accept     bool
		nowMs      uint64
		wantStatus pb.GuildWarFeudStatus
	}{
		{"收书方应战", warTestHunterGuild, true, testNowMs, active},
		{"收书方拒战", warTestHunterGuild, false, testNowMs, declined},
		{"发书方撤回", warTestTargetGuild, false, testNowMs, declined},
		{"发书方不能替对方应战", warTestTargetGuild, true, testNowMs, pending},
		{"不相干的帮", warTestIssuerGuild, false, testNowMs, pending},
		{"过了应答时限", warTestHunterGuild, true, deadline, pending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := openWarFixture(t)
			warSeedPendingFeud(t, f, feudID, deadline)
			rec, err := f.war.RespondFeud(f.ctx, feudID, tc.responder, tc.accept, war.DefaultFeudDurationSec, tc.nowMs)
			if tc.wantStatus == pending {
				require.ErrorIs(t, err, ErrWarFeudNotFound)
			} else {
				require.NoError(t, err)
				assert.Equal(t, uint32(tc.wantStatus), rec.GetStatus())
				_, err = f.war.RespondFeud(f.ctx, feudID, warTestHunterGuild, true, war.DefaultFeudDurationSec, tc.nowMs)
				require.ErrorIs(t, err, ErrWarFeudNotFound, "应过一次就不再认")
			}
			status, _, endsAtMs := warFeudOutcome(t, f, feudID)
			assert.Equal(t, uint32(tc.wantStatus), status)
			if tc.wantStatus == active {
				assert.Equal(t, tc.nowMs+uint64(war.DefaultFeudDurationSec)*1000, endsAtMs)
			}
		})
	}
}

// 帮会解散时它没打完的约战随之了结:没应的战书作废,正在打的当场收官、算对手赢,对手马上又能接战书;
// 已经到点、只等结果的不动,照常过了宽限按比分收官。
func TestDisbandGuild_ClosesItsOpenFeud(t *testing.T) {
	const (
		feudID   uint64 = 66401
		pending         = pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_PENDING
		active          = pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE
		finished        = pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_FINISHED
		expired         = pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_EXPIRED
	)
	cases := []struct {
		name                       string
		guildID, leader, opponent  uint64
		status                     pb.GuildWarFeudStatus
		endsAtMs                   uint64
		wantStatus                 pb.GuildWarFeudStatus
		wantWinner, wantEndsAtMs   uint64
		opponentTakesANewChallenge bool
	}{
		{"发书方解散,没应的战书作废", warTestTargetGuild, warTestTarget, warTestHunterGuild, pending, 0, expired, 0, 0, true},
		{"收书方解散,没应的战书作废", warTestHunterGuild, warTestHunter, warTestTargetGuild, pending, 0, expired, 0, 0, true},
		{"发书方打到一半解散,收书方赢", warTestTargetGuild, warTestTarget, warTestHunterGuild, active, testNowMs + 3_600_000, finished, warTestHunterGuild, testNowMs, true},
		{"收书方打到一半解散,发书方赢", warTestHunterGuild, warTestHunter, warTestTargetGuild, active, testNowMs + 3_600_000, finished, warTestTargetGuild, testNowMs, true},
		{"已经到点,等结果", warTestHunterGuild, warTestHunter, warTestTargetGuild, active, testNowMs, active, 0, testNowMs, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := openWarFixture(t)
			if tc.status == pending {
				warSeedPendingFeud(t, f, feudID, testNowMs+600_000)
			} else {
				warSeedFeud(t, f, feudID, tc.endsAtMs)
			}
			out, err := f.repo.DisbandGuild(f.ctx, tc.guildID, tc.leader, testNowMs)
			require.NoError(t, err)

			status, winner, endsAtMs := warFeudOutcome(t, f, feudID)
			assert.Equal(t, uint32(tc.wantStatus), status)
			assert.Equal(t, tc.wantWinner, winner)
			assert.Equal(t, tc.wantEndsAtMs, endsAtMs)
			if tc.wantStatus == finished {
				assert.Equal(t, feudID, out.ForfeitedFeud.GetFeudId(), "判给对手的那场交给调用方播报")
				assert.Equal(t, tc.opponent, out.ForfeitedFeud.GetWinnerGuildId())
			} else {
				assert.Nil(t, out.ForfeitedFeud)
			}

			_, err = f.war.IssueFeud(f.ctx, &pb.GuildWarFeudRecord{
				FeudId: feudID + 1, ZoneId: warTestZone,
				IssuerGuildId: warTestIssuerGuild, IssuerGuildName: "issuer",
				TargetGuildId: tc.opponent, TargetGuildName: "opponent",
				CreatedAtMs: testNowMs, AcceptDeadlineMs: testNowMs + 600_000,
			}, war.DefaultFeudCooldownSec, testNowMs)
			if tc.opponentTakesANewChallenge {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrWarFeudAlreadyActive)
			}
		})
	}
}

// warSeedPendingFeud 种一封还没应的战书:目标帮发给猎手帮。
func warSeedPendingFeud(t *testing.T, f warFixture, feudID, deadlineMs uint64) {
	t.Helper()
	warSeedFeud(t, f, feudID, testNowMs)
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_feud SET status=?,accept_deadline_ms=?,started_at_ms=0,ends_at_ms=0 WHERE feud_id=?",
		uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_PENDING), deadlineMs, feudID)
}

func warFeudOutcome(t *testing.T, f warFixture, feudID uint64) (status uint32, winner, endsAtMs uint64) {
	t.Helper()
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		"SELECT status,winner_guild_id,ends_at_ms FROM guild_war_feud WHERE feud_id=?", feudID).Scan(&status, &winner, &endsAtMs))
	return status, winner, endsAtMs
}
