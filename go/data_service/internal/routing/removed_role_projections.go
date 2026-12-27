package routing

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"shared/placement"
	"shared/redisslot"

	"github.com/redis/go-redis/v9"
)

// 已删角色在控制集群里的公开条目(docs/design/account-deletion.md §6.2)。
//
// C++ scene 把两样给别的玩家看的东西放在控制集群,都带着角色名:五行幻境周榜、代工摊位目录与口碑台账。它们不属于任何一个
// 角色护栏参与者,摊位和台账又没有过期时间:删角收尾不摘,已经注销的角色就一直挂在上面。
// 近 24 小时代工热榜不用摘:小时桶里只有玩家号,25 小时内过期,而且要在摊位目录里找得到他才会显示。
//
// 键的写法归 C++(player_season.cpp 的 RealmLeaderboardZsetKey / RealmLeaderboardMetaKey,player_craft.cpp 的
// ProxyStallDirectoryKey / ProxyReputationLedgerKey);removed_role_projections_test.go 读 C++ 源核对两边一致。

const (
	weekMs = int64(7 * 24 * time.Hour / time.Millisecond)
	// mondayFiveToEpochMs:1970-01-01 00:00 UTC 是 UTC+8 的周四 08:00,离它之前最近的周一 05:00 是 3 天零 3 小时。
	mondayFiveToEpochMs = int64((3*24 + 3) * time.Hour / time.Millisecond)
	// realmBoardLiveWeeks:榜的键每次写入续 14 天,所以还可能在的是本周、上周、上上周。
	realmBoardLiveWeeks = 3
)

// realmBoards 是每周的两张榜:本人阵容、公平试炼。
var realmBoards = [...]string{"self", "preset"}

// craftProxyReputationFields 是口碑台账里一名宗师的全部字段后缀:单数、极品、稀有、净收益、最近的买家。
var craftProxyReputationFields = [...]string{":o", ":s", ":r", ":g", ":b"}

// realmWeekIndexAt 是周榜的周次,每周一 05:00(UTC+8)换周。与 C++ season_rules.h 的 WeekIndexAt、Java 的
// GameDay.weekIndexAt 同一个算法,三处钉同一组边界用例。
func realmWeekIndexAt(at time.Time) uint32 {
	return uint32((at.UnixMilli()+mondayFiveToEpochMs)/weekMs) + 1
}

func realmBoardKey(week uint32, board string) string {
	return "wuxing:realm:lb:" + realmBoardTag(week) + ":" + board
}

func realmBoardEntriesKey(week uint32, board string) string {
	return "wuxing:realm:lb_meta:" + realmBoardTag(week) + ":" + board
}

func realmBoardTag(week uint32) string {
	return redisslot.ControlTag(redisslot.ControlFamilyRealmBoard, strconv.FormatUint(uint64(week), 10))
}

func craftProxyStallKey(zone uint32) string {
	return "craft_proxy_stall:" + redisslot.ZoneControlTag(redisslot.ControlFamilySceneControl, zone)
}

func craftProxyReputationKey(zone uint32) string {
	return "craft_proxy_reputation:" + redisslot.ZoneControlTag(redisslot.ControlFamilySceneControl, zone)
}

// RemovedRoleProjections 摘掉已删角色的公开条目(store.RemovedRoleProjections)。并发安全;句柄不归这里关闭。
type RemovedRoleProjections struct {
	rds   redis.UniversalClient
	zones *placement.MergedZoneCache
	now   func() time.Time
}

// NewRemovedRoleProjections 用控制集群句柄(clusterredis.ControlClusterKeys)和合服映射缓存建一个。
func NewRemovedRoleProjections(rds redis.UniversalClient, zones *placement.MergedZoneCache) *RemovedRoleProjections {
	return &RemovedRoleProjections{rds: rds, zones: zones, now: time.Now}
}

// RemoveRole 摘掉这名角色的全部公开条目。homeZone 是他的归属区原值,0 表示没有归属区(没进过场,也就没有摊位)。
// 摘不存在的条目也算成功,可以重复调用;回错误时可能只摘了一部分,整个重来即可。
//
// 摊位按归属区登记;合服之后源区的条目由最终区的场景节点陆续搬走,所以原值和最终区两处都摘。
func (p *RemovedRoleProjections) RemoveRole(ctx context.Context, playerID uint64, homeZone uint32) error {
	merged := p.zones.Snapshot()
	if merged == nil {
		return errors.New("the merged zone mapping is unavailable")
	}
	var stallZones []uint32
	if homeZone != 0 {
		stallZones = slices.Compact([]uint32{homeZone, merged.Final(homeZone)})
	}
	member := strconv.FormatUint(playerID, 10)
	reputation := make([]string, 0, len(craftProxyReputationFields))
	for _, suffix := range craftProxyReputationFields {
		reputation = append(reputation, member+suffix)
	}
	thisWeek := realmWeekIndexAt(p.now())
	_, err := p.rds.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for week := thisWeek; week > thisWeek-realmBoardLiveWeeks; week-- {
			for _, board := range realmBoards {
				pipe.ZRem(ctx, realmBoardKey(week, board), member)
				pipe.HDel(ctx, realmBoardEntriesKey(week, board), member)
			}
		}
		for _, zone := range stallZones {
			pipe.HDel(ctx, craftProxyStallKey(zone), member)
			pipe.HDel(ctx, craftProxyReputationKey(zone), reputation...)
		}
		return nil
	})
	return err
}
