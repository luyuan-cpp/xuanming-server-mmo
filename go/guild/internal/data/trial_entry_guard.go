package data

import (
	"context"
	"database/sql"
	"errors"
)

// openTrialLaunchRoleSQL 判「这名角色还有没终结的历练开局」。只有 state=2 算终结,NULL 与没见过的取值一律按占用。
// guild_trial_launch_role 和开局原件在同一个事务里写、一起终结,它自己的 2 就是终局证据,所以只看它。原来还连原件再核一遍:
// 那样 (player_id, state) 索引只用得上 player_id,建房、同意、开局每次都要把这名角色开过的历练逐条读出来,而这时正锁着帮会行
// (docs/design/horizontal-scale-logical-db.md §8.7「按人读历史表,只读没终结的」)。
const openTrialLaunchRoleSQL = "(state IS NULL OR state<>2)"

// 已持全部原角色副本行锁；TTL、未知状态都不是终局证据。
// 票和整队开战不在这里读:guild 和 match 不再同一把 P,进事务之前由 match 的 AcquireTrialOccupancy 判
// (docs/design/horizontal-scale-logical-db.md §4)。这里只判 guild 自己的 launch 和大厅。
func (r *GuildRepo) requireTrialEntryFree(ctx context.Context, tx *sql.Tx, players []uint64, ownLobby uint64) error {
	for _, p := range players {
		var occupied uint64
		err := tx.QueryRowContext(ctx, "SELECT player_id FROM guild_trial_launch_role WHERE player_id=? AND "+openTrialLaunchRoleSQL+" LIMIT 1 FOR UPDATE", p).Scan(&occupied)
		if err == nil {
			return ErrWriteConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var id uint64
		err = tx.QueryRowContext(ctx, "SELECT lobby_id FROM guild_trial_lobby_slot WHERE player_id=? FOR UPDATE", p).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if id == 0 {
			continue
		}
		row, err := scanTrialLobby(tx.QueryRowContext(ctx, "SELECT "+trialLobbyColumns+" FROM guild_trial_lobby WHERE lobby_id=?", id))
		if err != nil {
			return err
		}
		_, o, _, err := lobbyView(row)
		if err != nil {
			return err
		}
		member := false
		for _, role := range o.Roster {
			if role.PlayerId == p {
				member = true
			}
		}
		if !member {
			return ErrWriteConflict
		}
		if row.State == 4 {
			continue
		}
		if ownLobby == 0 || id != ownLobby || row.State != 1 && row.State != 2 {
			return ErrWriteConflict
		}
	}
	return nil
}
