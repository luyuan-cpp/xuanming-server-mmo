package logic

import (
	"fmt"
	"testing"

	"match/internal/authority"
	"match/internal/constants"

	"github.com/stretchr/testify/require"
)

// 票或别的入场占用还没放是业务拒绝:入队、单人试炼与残局开局回「战斗中 / 已在排队」,不回内部错误
// (docs/design/cross-zone-matchmaking.md 文末 2026-12-13 一节)。别的冲突照旧按故障回。
func TestJoinRejectionAnswersHeldEntryAsBusyNotInternal(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		code uint32
	}{
		{"上一局的票还没放", fmt.Errorf("%w: %w", authority.ErrDirectConflict, authority.ErrTicketInBattle), constants.ErrInBattle},
		{"已在排队或成局中", fmt.Errorf("%w: %w", authority.ErrDirectConflict, authority.ErrTicketQueued), constants.ErrAlreadyQueued},
		{"整队或历练占着", authority.ErrMatchEntryOccupied, constants.ErrAlreadyQueued},
		{"别的冲突照旧按故障", authority.ErrDirectConflict, constants.ErrInternal},
	} {
		t.Run(c.name, func(t *testing.T) {
			reply := joinRejection(c.err, "fixture")
			require.Equal(t, c.code, reply.GetErrorCode())
			require.Equal(t, c.code, reply.GetErrorMessage().GetId())
		})
	}
}
