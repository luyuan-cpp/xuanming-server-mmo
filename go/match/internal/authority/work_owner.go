package authority

import (
	"strconv"
	"strings"
)

// 后台工作按片分工(docs/design/global-match-hierarchical-pools.md §5.2,缺口清单第 24 条):
// 成局恢复(Pending)、整队维护(TeamLaunchesAfter)、闲置队伍到期、投榜(PublishRankOnce),以及终局发件箱
// (PublishBattleOutcomes,缺口清单第 25 条,docs/design/assetop-redelivery-sharding-20261110.md §2.5)这几项,
// 每个副本只做自己负责的片,加副本就分摊,不再每个副本把全部工作各做一遍。
//
// 归属判定由装配层绑定(BindWorkOwner,生产是 svc.OwnsWork:etcd 注册的 match 实例上的最高随机权重哈希)。
// 它只管分工、不承担正确性:这些工作的互斥都在各自的 SQL 提交点(工作租约、行锁、CAS)。成员表变化的瞬间
// 某一片可能两个副本都做(多几次冲突)或暂时没人做(下一拍补上),都不影响结果。
// 没绑(单测)= 全部片都归本副本,行为与分工前相同。

// WorkShards 是按片分工的片数,也是 TiDB 上热表的哈希分区数(table_placement.go):一片正好是一个分区。
// 片号 = 业务实体 id 对它取模:发号器发的 id 已经打散(AGENTS §7 不变量 1),取模足够均匀;id 都小于 2^63,和 TiDB 算的分区号一致。
// 上线后不要改:分区数跟着它走,改一次要把九张热表整表重拷一遍(docs/design/launch-irreversible-parameters.md)。
const WorkShards = 64

// 各项工作的归属键前缀。键 = 前缀 + ":" + 片号;投榜按 (模式, 来源片) 再细分,见 rankWorkKey。
const (
	workFormationRecovery = "formation"   // 成局恢复:片号 = battle_id % WorkShards
	workTeamLaunch        = "team-launch" // 整队维护:片号 = 发起者 actor_id % WorkShards
	workTeamIdle          = "team-idle"   // 闲置队伍到期:片号 = team_id % WorkShards
	workRankSource        = "rank-source" // 投榜:每个 (计分模式, 来源片) 一个键
	// workReadyTicket 已建房票巡检(ReadyAfter):片号 = player_id % WorkShards,条件在 ready_recovery.go ReadyAfter 的
	// ORDER BY 之前接入(2026-11-10,数据覆盖审计批 B5)。
	workReadyTicket = "ready-ticket"
	// 终局发件箱(outcome_outbox.go,缺口清单第 25 条)。整局结果表 match_battle_completion 一局一行、没有 player_id 列,
	// 按 battle_id 分;个人结算按玩家分,首投与等待两页共用一个键,同一玩家的首投和之后的 Lookup 归同一个副本。
	workOutcomeResult     = "outcome-result"     // 整局结果发 Kafka:片号 = battle_id % WorkShards
	workOutcomeSettlement = "outcome-settlement" // 个人结算入 Inbox / 等 APPLIED:片号 = player_id % WorkShards
	workCompletionPayload = "completion-payload" // 已发布终局原件的保留期清空:片号 = battle_id % WorkShards
	workRequestReceipt    = "request-receipt"    // 请求收据的保留期清理:片号 = 发起请求的玩家 id % WorkShards

	// workRankedSeason 是论剑排位的赛季后台(ranked_rollover.go):全服只有一个当前赛季,整件事一个键,不分片。
	workRankedSeason = "ranked-season"
	// workRankedTicketClose 换季关旧季的排队票:张数随在线人数涨,单独分片。片号 = player_id % WorkShards。
	workRankedTicketClose = "ranked-ticket-close"
)

// BindWorkOwner 接入按片分工的归属判定。启动时写一次,在 Store 交给任何后台循环之前;之后只读。
func (s *Store) BindWorkOwner(owns func(key string) bool) { s.workOwner = owns }

// ownsWork 报告本副本是否负责 key 这份工作。没绑归属判定时全部归本副本。
func (s *Store) ownsWork(key string) bool { return s == nil || s.workOwner == nil || s.workOwner(key) }

func workShardKey(kind string, shard int) string { return kind + ":" + strconv.Itoa(shard) }

func rankWorkKey(mode, shard uint32) string {
	return workRankSource + ":" + strconv.FormatUint(uint64(mode), 10) + ":" + strconv.FormatUint(uint64(shard), 10)
}

// WorkShardScan 给 kind 这项工作扫 table 的语句拼三样东西:FROM 后面的来源、用 AND 接在 WHERE 里的归属条件、条件的绑定参数。
// table 必须在 hashPartitionColumns 里,片号就是它的分区列对 WorkShards 取模;表名列名都写死在代码里,片号只走绑定参数。
//
// 归属只由条件决定,而且放在 LIMIT 之前:各副本只看自己的片,一个副本积压的工作占不住别的副本的名额。
// 来源里的 PARTITION 子句只为少读:TiDB 不会从 MOD 条件推出要读哪几个分区,不写的话每个副本每一页都读遍全部分区。
// 全部片都归本副本时条件是 "1=1"(不过滤),一片都不归时是 "1=0",这两种来源都是整张表。
func (s *Store) WorkShardScan(kind, table string) (source, owned string, args []any) {
	var shards []int
	for shard := 0; shard < WorkShards; shard++ {
		if s.ownsWork(workShardKey(kind, shard)) {
			shards = append(shards, shard)
			args = append(args, shard)
		}
	}
	switch len(shards) {
	case WorkShards:
		return table, "1=1", nil
	case 0:
		return table, "1=0", nil
	}
	owned = "MOD(" + hashPartitionColumns[table] + "," + strconv.Itoa(WorkShards) + ") IN(" + strings.TrimSuffix(strings.Repeat("?,", len(shards)), ",") + ")"
	return s.fromPartitions(table, shards), owned, args
}

// TeamIdleWorkScan 是闲置队伍到期扫描的来源与归属条件(team 包的到期循环用;片号 = team_id)。
func (s *Store) TeamIdleWorkScan() (source, owned string, args []any) {
	return s.WorkShardScan(workTeamIdle, "team_authority")
}

// moduloSource 给「只要分区列对 divisor 取模等于 remainder 的行」的语句(撮合子池、到期恢复车道)拼 table 的 FROM 来源。
// divisor 整除 WorkShards 时,这些行只落在每隔 divisor 个的那几个分区里,只读它们;不写的话每一页都要把 64 个分区各读一遍,
// 子池、车道拆得越细总共读得越多。不取模(divisor ≤ 1)或不整除时行散在全部分区,来源是整张表。
// 取模条件照旧由调用方写在 WHERE 里,这里只为少读。
func (s *Store) moduloSource(table string, divisor, remainder uint64) string {
	if divisor <= 1 || WorkShards%divisor != 0 {
		return table
	}
	var partitions []int
	for partition := remainder; partition < WorkShards; partition += divisor {
		partitions = append(partitions, int(partition))
	}
	return s.fromPartitions(table, partitions)
}

// fromPartitions 是只读 table 这几个分区的 FROM 来源;没按分区建的库(MySQL、多数测试夹具)上是整张表。
func (s *Store) fromPartitions(table string, partitions []int) string {
	if !s.partitioned {
		return table
	}
	names := make([]string, len(partitions))
	for i, partition := range partitions {
		names[i] = "p" + strconv.Itoa(partition)
	}
	return table + " PARTITION (" + strings.Join(names, ",") + ")"
}
