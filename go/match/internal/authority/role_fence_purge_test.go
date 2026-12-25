package authority

import (
	"context"
	"database/sql/driver"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 赛季只增不删,所以一次收尾发几条语句不能跟着赛季数涨:涨到一轮 2 秒做不完,账号就永远注销不掉
// (docs/design/account-deletion.md §6.1)。不带参数的查询读的是全服共有的表,这里让它们回一季或一千季;带参数的都没有行。
// 红了就是有一步按全服的行逐行发语句:改成一条语句带上全部赛季(playerSeasonRows);非逐行不可的,先挑出他有行的,再分批清(rolePurgeBatches)。
func TestRoleFencePurgeStatementsDoNotGrowWithSeasonCount(t *testing.T) {
	statements := func(seasons uint64) int {
		recorder := newSQLTraceRecorder()
		recorder.query = func(statement string) *sqlTraceRows {
			if strings.HasPrefix(statement, "SELECT COUNT(") {
				return sqlTraceRow(uint64(0))
			}
			if !slices.ContainsFunc(strings.Split(statement, " UNION "), func(part string) bool { return !strings.Contains(part, "?") }) {
				return nil
			}
			rows := &sqlTraceRows{}
			for season := range seasons {
				rows.values = append(rows.values, []driver.Value{season + 1})
			}
			return rows
		}
		ctx := context.Background()
		tx, err := recorder.openDB(t).BeginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		more, err := RoleFencePurge(ctx, tx, 31)
		require.NoError(t, err)
		require.False(t, more)
		return len(recorder.recorded())
	}
	require.Equal(t, statements(1), statements(1000))
}
