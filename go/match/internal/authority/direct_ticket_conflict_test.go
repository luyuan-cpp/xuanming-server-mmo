package authority

import (
	"testing"

	"github.com/stretchr/testify/require"
	pb "proto/match"
)

// 点名成局提交点遇到成员的票还被占着:仍是 ErrDirectConflict(各入口既有的判断不变),同时说得出占用的原因。
func TestDirectTicketConflictKeepsConflictAndSaysWhy(t *testing.T) {
	inBattle := directTicketConflict(&pb.MatchAuthorityTicketRecord{State: 3})
	require.ErrorIs(t, inBattle, ErrDirectConflict)
	require.ErrorIs(t, inBattle, ErrTicketInBattle)
	require.ErrorIs(t, inBattle, ErrMatchEntryOccupied)

	queued := directTicketConflict(&pb.MatchAuthorityTicketRecord{State: 1})
	require.ErrorIs(t, queued, ErrDirectConflict)
	require.ErrorIs(t, queued, ErrTicketQueued)
	require.NotErrorIs(t, queued, ErrTicketInBattle)
}
