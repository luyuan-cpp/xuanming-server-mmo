package routing

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"shared/clusterredis"
	"shared/placement"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// purgeAt 是用例固定的「现在」:周次 2974。
var purgeAt = time.UnixMilli(1798027200000)

// newGuardedProjections 用与线上同一种句柄(控制集群守卫)接 miniredis:键形不合规矩的命令在这里同样发不出去。
func newGuardedProjections(t *testing.T, merges map[uint32]uint32) (*RemovedRoleProjections, redis.UniversalClient, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rds, err := clusterredis.New(clusterredis.Config{Addrs: []string{mr.Addr()}}, clusterredis.ControlClusterKeys)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rds.Close() })
	zones, err := placement.NewMergedZoneCache(context.Background(),
		func(context.Context) (map[uint32]uint32, error) { return merges, nil }, placement.MergedZoneCacheOptions{})
	require.NoError(t, err)
	projections := NewRemovedRoleProjections(rds, zones)
	projections.now = func() time.Time { return purgeAt }
	return projections, rds, mr
}

// 与 C++ season_rules.h、Java SeasonRules 的用例同一组:换周在周一 05:00(UTC+8)。
func TestRealmWeekIndexTurnsOverAtMondayFiveUtc8(t *testing.T) {
	for atMs, want := range map[int64]uint32{
		1795381199000: 2969, // 2026-11-22T20:59:59Z
		1795381200000: 2970, // 2026-11-22T21:00:00Z
		1797800399000: 2973, // 2026-12-20T20:59:59Z
		1797800400000: 2974, // 2026-12-20T21:00:00Z
		1798156800000: 2974, // 2026-12-25T00:00:00Z
	} {
		require.Equalf(t, want, realmWeekIndexAt(time.UnixMilli(atMs)), "at %d", atMs)
	}
}

// 三周、两张榜、归属区和合服最终区里他的条目全部消失;别人的(含号码以他的开头的)和别的区的一条不动。
func TestRemoveRoleTakesDownEveryPublicEntryOfOneRole(t *testing.T) {
	ctx := context.Background()
	projections, rds, _ := newGuardedProjections(t, map[uint32]uint32{3: 4})
	for week := uint32(2972); week <= 2974; week++ {
		for _, board := range []string{"self", "preset"} {
			for _, member := range []string{"77", "777"} {
				require.NoError(t, rds.ZAdd(ctx, realmBoardKey(week, board), redis.Z{Score: 1, Member: member}).Err())
				require.NoError(t, rds.HSet(ctx, realmBoardEntriesKey(week, board), member, "entry").Err())
			}
		}
	}
	for _, zone := range []uint32{3, 4, 5} {
		require.NoError(t, rds.HSet(ctx, craftProxyStallKey(zone), "77", "stall", "777", "stall").Err())
		require.NoError(t, rds.HSet(ctx, craftProxyReputationKey(zone),
			"77:o", 1, "77:s", 1, "77:r", 1, "77:g", 1, "77:b", "buyer", "777:o", 1).Err())
	}

	require.NoError(t, projections.RemoveRole(ctx, 77, 3))
	require.NoError(t, projections.RemoveRole(ctx, 77, 3), "重复摘也算成功")

	for week := uint32(2972); week <= 2974; week++ {
		for _, board := range []string{"self", "preset"} {
			require.Equal(t, []string{"777"}, rds.ZRange(ctx, realmBoardKey(week, board), 0, -1).Val(), "week %d %s", week, board)
			require.Equal(t, []string{"777"}, rds.HKeys(ctx, realmBoardEntriesKey(week, board)).Val(), "week %d %s", week, board)
		}
	}
	for _, zone := range []uint32{3, 4} {
		require.Equal(t, []string{"777"}, rds.HKeys(ctx, craftProxyStallKey(zone)).Val(), "zone %d", zone)
		require.Equal(t, []string{"777:o"}, rds.HKeys(ctx, craftProxyReputationKey(zone)).Val(), "zone %d", zone)
	}
	require.Len(t, rds.HKeys(ctx, craftProxyStallKey(5)).Val(), 2, "别的区不碰")
	require.Len(t, rds.HKeys(ctx, craftProxyReputationKey(5)).Val(), 6, "别的区不碰")
}

// 没有归属区就没有摊位,只摘榜。
func TestRemoveRoleWithoutHomeZoneOnlyTouchesTheBoards(t *testing.T) {
	ctx := context.Background()
	projections, rds, _ := newGuardedProjections(t, nil)
	require.NoError(t, rds.ZAdd(ctx, realmBoardKey(2974, "self"), redis.Z{Score: 1, Member: "77"}).Err())
	require.NoError(t, projections.RemoveRole(ctx, 77, 0))
	require.Zero(t, rds.ZCard(ctx, realmBoardKey(2974, "self")).Val())
}

// 没摘成一定要报出来:小表那一行才会留着,后台才会重来。
func TestRemoveRoleReportsWhatItCouldNotDo(t *testing.T) {
	ctx := context.Background()
	projections, _, mr := newGuardedProjections(t, nil)
	mr.Close()
	require.Error(t, projections.RemoveRole(ctx, 77, 3), "Redis 不可达")

	projections, _, _ = newGuardedProjections(t, nil)
	projections.zones = nil
	require.Error(t, projections.RemoveRole(ctx, 77, 3), "合服映射读不到时不能当成没有合服")
}

// 跨语言契约:键和字段由 C++ scene 写,这里只删。C++ 改了写法而这里没跟,DEL 照样回成功,已注销角色的名字却留在上面。
func TestRemovedRoleKeysMatchWhatSceneWrites(t *testing.T) {
	for file, fragments := range map[string][]string{
		"cpp/libs/services/scene/player/system/player_season.cpp": {
			`"wuxing:realm:lb:" +`, `"wuxing:realm:lb_meta:" +`, `(useFreePreset ? ":preset" : ":self")`,
			`redis_slot::ControlTag(redis_slot::ControlFamily::kRealmBoard, std::to_string(weekKey))`,
			`kRealmLeaderboardTtlSec = 14u * 24u * 3600u;`, // realmBoardLiveWeeks 按它算
		},
		"cpp/libs/services/scene/player/system/player_craft.cpp": {
			`"craft_proxy_stall:" + redis_slot::ZoneControlTag(redis_slot::ControlFamily::kSceneControl, zoneId)`,
			`"craft_proxy_reputation:" + redis_slot::ZoneControlTag(redis_slot::ControlFamily::kSceneControl, zoneId)`,
			`p..':o',p..':s',p..':r',p..':g',p..':b')`, // craftProxyReputationFields 是全部字段
		},
		"cpp/libs/services/battle/system/season_rules.h": {
			`kMonday05Utc8ToEpochMs = (3ULL * 24ULL + 3ULL) * 3600ULL * 1000ULL;`,
		},
	} {
		source, err := os.ReadFile(filepath.Join("..", "..", "..", "..", filepath.FromSlash(file)))
		require.NoError(t, err)
		for _, fragment := range fragments {
			require.Containsf(t, string(source), fragment, "%s 的写法变了,removed_role_projections.go 要跟着改", file)
		}
	}
	require.Equal(t, "wuxing:realm:lb:{wr:2974}:self", realmBoardKey(2974, "self"))
	require.Equal(t, "wuxing:realm:lb_meta:{wr:2974}:preset", realmBoardEntriesKey(2974, "preset"))
	require.Equal(t, "craft_proxy_stall:{ctl:3}", craftProxyStallKey(3))
	require.Equal(t, "craft_proxy_reputation:{ctl:3}", craftProxyReputationKey(3))
}
