package authority

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// 金样:投榜来源的片数与片号写死字面值。rating_test.go 的用例都用 rankSourceShards、rankSourceShard 这两个符号凑期望值,
// 片数或算法被改时照样通过。片号写进 match_rank_source、match_rank_outbox 的主键,榜侧 rank_board_shard 也按它记游标:
// 减片会让高片号的来源行在停写(StopRankSource 只走 0..rankSourceShards-1)时漏标、漏计,封榜的批次总数对不上
// (docs/design/launch-irreversible-parameters.md §1)。
func TestRankSourceShardGolden(t *testing.T) {
	require.EqualValues(t, 64, rankSourceShards)
	for battle, want := range map[uint64]uint32{1: 1, 63: 63, 64: 0, 65: 1, 4242: 18, 6400: 0, 6401: 1, math.MaxInt64: 63} {
		require.Equalf(t, want, rankSourceShard(battle), "battle %d", battle)
	}
}
