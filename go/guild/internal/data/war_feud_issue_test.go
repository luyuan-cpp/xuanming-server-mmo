package data

// 一个帮同时至多一封待应答或进行中的约战战书(IssueFeud)。真库用例,夹具与跳过条件同 war_repo_test.go。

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
