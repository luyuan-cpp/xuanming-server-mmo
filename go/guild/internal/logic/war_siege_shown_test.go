package logic

import (
	"testing"

	"github.com/stretchr/testify/require"

	pb "proto/guild"
)

// 灵脉图上的「踢馆中」只认这一任主人挨的打:警报早于占领说的是上一任,无主的灵脉没有人要被提醒。
func TestLeylineUnderSiege(t *testing.T) {
	const captured, alerted = uint64(1_000_000), uint64(2_000_000)
	for _, tc := range []struct {
		name                          string
		owner, captured, alerted, now uint64
		want                          bool
	}{
		{"刚被打", 9, captured, alerted, alerted, true},
		{"快到两分钟", 9, captured, alerted, alerted + leylineSiegeShownMs - 1, true},
		{"满两分钟", 9, captured, alerted, alerted + leylineSiegeShownMs, false},
		{"打的是上一任主人", 9, alerted + 1, alerted, alerted + 2, false},
		{"无主", 0, captured, alerted, alerted, false},
		{"没挨过打", 9, captured, 0, alerted, false},
	} {
		lr := &pb.GuildWarLeylineRecord{OwnerGuildId: tc.owner, CapturedAtMs: tc.captured, LastSiegeAlertMs: tc.alerted}
		require.Equal(t, tc.want, leylineUnderSiege(lr, tc.now), tc.name)
	}
}
