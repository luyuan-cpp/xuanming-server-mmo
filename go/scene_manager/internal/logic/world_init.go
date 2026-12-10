package logic

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"scene_manager/internal/constants"
	"scene_manager/internal/svc"

	"shared/generated/table"

	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

// Redis keys for world scene management.
// 以 zone 为键的格式里,第一个 %s 是 sceneControlTag(zone)(docs/design/redis-cluster-all-domains-20261110.md §3)。
const (
	// SET per (zone, confId): holds sceneId strings for each channel.
	WorldChannelsKeyFmt = "world_channels:%s:%d"

	// worldInitLockKeyFmt: zone 级补建互斥锁。initWorldScenesForZone 的
	// "数集合缺多少补多少"是无原子性的读改写,而它有两类并发入口:
	// 领导者的后台循环(fullSync / watch PUT / autoscaler 扩容)与**任意副本**
	// 上 CreateScene 的 on-demand 兜底(createscenelogic.go)。不加锁时
	// 两个实例同时看到 existing=0 就会把同一批频道位建两份。
	// 锁只负责不让两边白占名额、白发 RPC;「频道数不超过期望数」由登记脚本在同一步里判
	// (scene_registration.go 的 luaWorldChannelWithinDesired),主从切换丢锁或补建拖过 TTL 时也不会多建。
	worldInitLockKeyFmt = "world_init:lock:%s"
	// worldInitLockTTLSeconds: 锁 TTL。补建正常几百 ms 内完成,TTL 只是
	// 持有者进程死亡时的自愈上限。
	worldInitLockTTLSeconds = 60
	// worldInitLockWait / worldInitLockPoll: 锁忙时的等待预算与轮询间隔。
	// 等待预算按调用方拆分(initWorldScenesForZone 的 waitForLock 参数):
	//   - CreateScene 的 on-demand 兜底(任意副本)必须在返回前看到频道
	//     存在,用 worldInitLockWait 忙等;
	//   - 后台路径(fullSync / watch PUT / autoscaler)"锁忙"就意味着别人
	//     正在做同一件事,直接跳过、靠下一拍收敛 —— 尤其 watch PUT 跑在
	//     etcd 事件 goroutine 上,忙等 10s 会把 DELETE 事件和定时器全堵住。
	worldInitLockWait = 10 * time.Second
	worldInitLockPoll = 200 * time.Millisecond

	// worldInitCreateRPCTimeout: 锁内每个 CreateScene RPC 的时限。后台
	// 调用方传进来的是 main 的永不取消 ctx,黑洞节点(进程死了、etcd 租约
	// 还没过期)会让无时限 RPC 挂 ~20s(gRPC minConnectTimeout),几个僵尸
	// 节点就能把持锁时长顶过 60s TTL,互斥悄悄失效。CreateScene 按
	// scene_id 幂等,超时安全;DeadlineExceeded 只把节点记为「本轮不可达」(markNodeUnreachable),不据此判死。
	worldInitCreateRPCTimeout = 5 * time.Second
)

// luaReleaseWorldInitLock: 属主校验后释放,与仓内其它 Redis 锁的释放脚本一致。
const luaReleaseWorldInitLock = `
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1])
else
	return 0
end
`

// acquireWorldInitLock 串行化同一 zone 的世界频道补建。返回属主 token。
// maxWait=0 表示只试一次(后台路径:锁忙即跳过)。ok=false 的各种情况都
// 选择"跳过本轮补建":Redis 出错时无锁裸跑会复活双建竞态;等待超时说明
// 持有者异常(正常几百 ms 内放锁),下一拍会收敛。
func acquireWorldInitLock(ctx context.Context, svcCtx *svc.ServiceContext, zoneId uint32, maxWait time.Duration) (string, bool) {
	key := worldInitLockKey(zoneId)
	token := uuid.NewString()
	deadline := time.Now().Add(maxWait)
	for {
		ok, err := svcCtx.Redis.SetnxEx(key, token, worldInitLockTTLSeconds)
		if err != nil {
			logx.Errorf("[World] Zone %d: acquire init lock failed: %v", zoneId, err)
			// 结局未知:SET NX 可能已经写进去。按令牌放一次(没写进去就什么都不删),免得这把没人持有的锁空占到 TTL。
			// 这一步多半也失败(Redis 刚出过错),失败就等 TTL,不再重试。
			_, _ = svcCtx.Redis.Eval(luaReleaseWorldInitLock, []string{key}, token)
			return "", false
		}
		if !ok {
			// 回「已存在」不一定是别人持锁:首发已经写入、回包丢了又被重发时,重发看到的正是自己这次的值。2026-11-12 以前
			// go-zero 句柄会这样自动重发(MaxRetries 3);换成控制集群句柄后不再自动重发,这条核对留作防御。不核对的话这把锁没人放,空占到 TTL,期间本 zone 没有补建
			// (docs/design/infra-reconnect-overview.md §4.1 R8)。读错按「别人持锁」处理。
			if holder, getErr := svcCtx.Redis.Get(key); getErr == nil && holder == token {
				ok = true
			}
		}
		if ok {
			return token, true
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return "", false
		}
		time.Sleep(worldInitLockPoll)
	}
}

func releaseWorldInitLock(svcCtx *svc.ServiceContext, zoneId uint32, token string) {
	key := worldInitLockKey(zoneId)
	res, err := svcCtx.Redis.Eval(luaReleaseWorldInitLock, []string{key}, token)
	if err != nil {
		// 释放失败无碍正确性:锁到 TTL 自然过期,只是这段时间别的补建要等。
		logx.Errorf("[World] Zone %d: release init lock failed: %v", zoneId, err)
		return
	}
	if toInt64(res) == 0 {
		// 属主校验没通过 = 本次补建超过了 60s TTL,互斥在中途已经失效。
		// 这必须可见:说明有节点把 CreateScene 拖得极慢(黑洞节点超时不够
		// 用?),需要人查,而不是悄悄接受可能的双建。
		logx.Errorf("[World] Zone %d: init lock expired mid-run (TTL %ds) — mutual exclusion lapsed, investigate slow CreateScene RPCs",
			zoneId, worldInitLockTTLSeconds)
	}
}

type WorldChannelCandidate struct {
	SceneID uint64
	NodeID  string
	ZoneID  uint32
}

func worldChannelsKey(zoneID uint32, confId uint64) string {
	return fmt.Sprintf(WorldChannelsKeyFmt, sceneControlTag(zoneID), confId)
}

// worldInitLockKey 是 zone 级补建互斥锁 world_init:lock:{ctl:<z>}。
func worldInitLockKey(zoneID uint32) string {
	return fmt.Sprintf(worldInitLockKeyFmt, sceneControlTag(zoneID))
}

// initWorldScenesForZone ensures world scenes (with N channels each) exist for a single zone.
// Called by fullSync (on startup / re-sync) and handleWatchEvent (on node PUT).
// Two-layer idempotency:
//   - Redis layer: only creates missing channels (if existing < ChannelCount).
//   - C++ layer: CreateScene is idempotent by scene_id (returns existing entity).
//
// Always sends CreateScene RPC for all channels to handle C++ node restarts.
//
// Node selection uses the world-hosting pool (scene_node_type ∈
// {kMainSceneNode, kMainSceneCrossNode}) so instance-only nodes are never
// handed a persistent world channel. When StrictNodeTypeSeparation=false and
// the pool is empty, selection falls back to any available node in the zone
// (dev / single-process convenience).
// waitForLock:锁忙时是否忙等(预算 worldInitLockWait)。RPC 兜底传 true
// (必须在返回前看到频道存在),后台路径传 false(跳过,下一拍收敛)。
func initWorldScenesForZone(ctx context.Context, svcCtx *svc.ServiceContext, zoneId uint32, confIds []uint64, waitForLock bool) {
	// zone 级互斥:见 worldInitLockKeyFmt 的注释。拿不到锁就跳过本轮 ——
	// 等到锁的一方会重查集合、只补真正缺的;拿不到的调用方靠自身重试
	// (RPC 兜底会重查 SelectOrRecoverWorldChannel)或下一拍后台循环收敛。
	maxWait := time.Duration(0)
	if waitForLock {
		maxWait = worldInitLockWait
	}
	lockToken, locked := acquireWorldInitLock(ctx, svcCtx, zoneId, maxWait)
	if !locked {
		logx.Infof("[World] Zone %d: init lock busy/unavailable, skipping this init round", zoneId)
		return
	}
	defer releaseWorldInitLock(svcCtx, zoneId, lockToken)

	nodes := getNodesForPurpose(svcCtx, zoneId, constants.NodePurposeWorld)
	if len(nodes) == 0 {
		logx.Errorf("[World] Zone %d: no world-hosting nodes available (strict=%v), skipping",
			zoneId, svcCtx.Config.StrictNodeTypeSeparation)
		return
	}
	// assignNodeByHash needs a stable ordering independent of live load
	// scores, otherwise the same (confId, channel) could land on different
	// nodes across two scheduling runs whenever a node's score changed.
	sort.Strings(nodes)

	logx.Infof("[World] Zone %d: ensuring %d world scenes across %d world-hosting nodes",
		zoneId, len(confIds), len(nodes))

	// 本轮里 RPC 不可达(拒连 / 超时)的节点:后续场景不再对它白等一次超时 ——
	// 本段在 zone 锁内,黑洞节点每个场景等 5s 会把持锁时长顶过 TTL。
	// **不可达 ≠ 已死**:高负载下一个只是慢了的活节点同样会超时,所以这张表只用来
	// 「本轮跳过」,改写场景归属还要另看本副本的注册表镜像与负载集(见下面两处 isNodeGoneFromRegistry
	// 与 !IsNodeAlive),搬之前再对 etcd 现读一次(ownerGone)。
	unreachableNodes := make(map[string]struct{})
	liveNodes := make([]string, len(nodes))
	copy(liveNodes, nodes)
	// 死节点改派之前向 etcd 复核老属主确实不在册(world_channel_owner_gone.go)。镜像与负载集都可能滞后,
	// 没放行的节点本轮记住,不在 zone 锁里对它反复等读。
	ownerGone := newChannelOwnerGoneRound(svcCtx, zoneId)

	created, ensured := 0, 0

	for _, confId := range confIds {
		channelSetKey := worldChannelsKey(zoneId, confId)
		// 期望频道数的权威在 Redis,不是配置 —— 配置只是首次播种的种子。
		// 直接读 ChannelCountFor 的话,自动缩容刚摘掉的频道会在这里被
		// 重新补出来,缩容根本不成立。见 world_autoscale.go 顶部注释。
		// 期望数与现有集合任一读不到,就不知道缺几个:期望数读错当种子值会把缩掉的频道补回来,
		// 集合读错当 0 会把整组频道再建一遍(多铸 scene_id、多占 Agones 名额)。
		// 本 conf 本轮跳过,下一拍或 RPC 兜底的重查再补。
		channelCount, err := DesiredWorldChannelCount(svcCtx, zoneId, confId)
		if err != nil {
			noteReadUnknown(zoneId, readUnknownSiteWorldInit, fmt.Sprintf("desired channel count of conf %d", confId), err)
			continue
		}

		// Get existing channels for this confId.
		existingMembers, err := svcCtx.Redis.Smembers(channelSetKey)
		if err != nil {
			noteReadUnknown(zoneId, readUnknownSiteWorldInit, fmt.Sprintf("channel set of conf %d", confId), err)
			continue
		}
		existingCount := len(existingMembers)

		// Create missing channels — only assign to live nodes.
		for i := existingCount; i < channelCount; i++ {
			if len(liveNodes) == 0 {
				logx.Errorf("[World] No live nodes remaining for zone %d, stopping allocation", zoneId)
				break
			}

			// 这条路径由后台 goroutine(load_reporter / world_autoscale)周期驱动,
			// 不在 gRPC 请求链上。失租后发号器被 fence,这里必须停止铺频道 ——
			// 否则会用一个已被别人接管的 worker id 继续铸 scene_id。
			sceneId, genErr := svcCtx.SceneIDGen.Generate()
			if genErr != nil {
				logx.Errorf("[World] scene id generator unavailable for zone %d: %v; stopping allocation", zoneId, genErr)
				break
			}

			// Vary hash input per channel so channels may land on different nodes.
			targetNode := assignNodeByHash(confId*1000+uint64(i), liveNodes)

			// Agones 高密度模式:世界频道也要占一个 rooms 名额。
			//
			// 漏掉这一步的话 rooms 列表只统计副本,而 FleetAutoscaler 用的
			// 正是 List=rooms —— 大世界人数涨到要开新频道时,Pod 完全不会
			// 跟着扩。优先按哈希目标节点占,占不到才回落自由分配(落点可能偏离
			// 哈希目标,rebalance 之后会把它搬回去)。
			//
			// 占不到任何容量时 fail-closed:不建这个频道。建了也没有进程承载,
			// 只会得到一个 Agones 不认账的房间。
			actualNode, placement, ok := ReserveAgonesRoomForWorldChannel(ctx, svcCtx, sceneId, targetNode, zoneId)
			if !ok {
				logx.Errorf("[World] zone=%d conf=%d: no Agones room capacity for a new channel, skipping",
					zoneId, confId)
				break
			}
			targetNode = actualNode

			// 频道的全部 Redis 状态(映射、zone、频道集合、节点计数、节点场景集合、agones_gs)由一段脚本登记,
			// 见 scene_registration.go。节点场景集合让死节点收尾也知道这个频道:孤儿清理不销毁世界频道
			// (它们走 rebalance),但集合要准,诊断靠它。
			reg := sceneRegistration{SceneID: sceneId, ZoneID: zoneId, NodeID: targetNode}
			if placement != nil {
				reg.AgonesRoom = placement.room()
			}
			if outcome := registerWorldChannel(svcCtx, reg, confId, channelCount); outcome != registrationRegistered {
				if outcome.releasesReservation() {
					abandonAgonesPlacement(ctx, svcCtx, zoneId, placement, "scene_registration_"+outcome.String())
				}
				if outcome == registrationOverDesired {
					// 这张图的频道已经被别的补建者建够(登记脚本在同一步里数在役数,见 luaWorldChannelWithinDesired)。
					// 本轮按「缺几个」算的剩余几条同样会被拒,不再逐条占名额去试。
					logx.Infof("[World] conf %d in zone %d already has its desired %d channel(s); not creating more this round",
						confId, zoneId, channelCount)
					break
				}
				logx.Errorf("[World] channel %d (scene=%d, conf=%d) on node %s not registered: %s",
					i, sceneId, confId, targetNode, outcome)
				continue
			}

			created++
			logx.Infof("[World] Allocated channel %d (scene=%d, conf=%d) on node %s in zone %d",
				i, sceneId, confId, targetNode, zoneId)
		}

		// Always send CreateScene RPC for all channels — C++ deduplicates by scene_id.
		// If a channel's target node is dead, reassign to a live node.
		allMembers, err := svcCtx.Redis.Smembers(channelSetKey)
		if err != nil {
			noteReadUnknown(zoneId, readUnknownSiteWorldInit, fmt.Sprintf("channel set of conf %d", confId), err)
			continue
		}
		for _, sceneIdStr := range allMembers {
			sceneId, _ := strconv.ParseUint(sceneIdStr, 10, 64)
			// 属主与放置代次一条 MGET 读出(同一时刻的快照):对属主的补建带上频道当前的代次,
			// 节点据此认出它不是晚到的旧请求(docs/design/world-channel-placement-generation.md §3.3)。
			targetNode, generation, err := readWorldChannelPlacement(svcCtx, zoneId, sceneId)
			if err != nil {
				noteReadUnknown(zoneId, readUnknownSiteWorldInit, fmt.Sprintf("owner and placement generation of scene %d", sceneId), err)
				continue
			}
			if targetNode == "" {
				logx.Errorf("[World] Missing node for scene %d, skipping RPC", sceneId)
				continue
			}

			// 目标节点本轮已知不可达:不再对它发 RPC。
			if _, unreachable := unreachableNodes[targetNode]; unreachable {
				// 仍在 etcd 注册表里 = 拿不到它已死的证据(可能只是慢,也可能注册表尚未完成
				// 首次同步)。此时改写归属并在别的节点上建同一个 scene_id,会让同一个世界频道
				// 在两个节点上各有一份活副本:老节点上的玩家与新进来的玩家互相不可见,
				// 路由与 PlayerLocation 也对不上。归属不动,本轮跳过;节点若真死了,etcd 注销
				// 路径会先写 death_at 再摘负载集(写不进时推迟摘除,GO-6;改派同时要求已摘出
				// 负载集,见下一段),之后的 rebalance / 下一轮 init 再按屏障改派。
				if !isNodeGoneFromRegistry(zoneId, targetNode) {
					logx.Infof("[World] Scene %d stays on node %s: unreachable this round but still registered in etcd", sceneId, targetNode)
					continue
				}
				// 注册表里没了,但还在负载集里:领导者还没处理这次注销,或 death_at 写不进、摘除被推迟(GO-6),
				// 或本进程不是持有推迟队列的那个领导者(CreateScene 慢路径会在任意副本上跑到这里)。
				// 负载集成员资格是「death_at 已落地或已满一个屏障」唯一跨进程可见的证据,没摘就不改派。
				if IsNodeAlive(svcCtx, zoneId, targetNode) {
					logx.Infof("[World] Scene %d stays on node %s: gone from etcd but still in the load set (death_at not landed yet)", sceneId, targetNode)
					continue
				}
				if len(liveNodes) == 0 {
					logx.Errorf("[World] No live nodes remaining, skipping scene %d", sceneId)
					continue
				}
				newNode := assignNodeByHash(confId*1000+uint64(ensured), liveNodes)
				logx.Infof("[World] Reassigning scene %d from dead node %s to live node %s", sceneId, targetNode, newNode)
				// 占名额、建实体、改归属、提交名额都在 moveWorldChannelOffDeadNode 里做完(先占名额再搬、先建后改),
				// 下面对属主的 CreateScene 就不再发了。newNode 满了时实际落点可能换成别的节点(rpcNode)。
				rpcNode, rpcSent, createErr := moveWorldChannelOffDeadNode(ctx, svcCtx, zoneId, confId, sceneId, targetNode, newNode, ownerGone)
				if createErr != nil {
					logx.Errorf("[World] Failed to call CreateScene for conf %d scene %d on node %s: %v", confId, sceneId, rpcNode, createErr)
					// 与下面对属主发 RPC 失败同口径:记为本轮不可达,剩下的场景不再对它白等。
					if isNodeUnreachableError(createErr) {
						markNodeUnreachable(zoneId, rpcNode, unreachableNodes, &liveNodes)
					}
				}
				if rpcSent {
					ensured++
				}
				continue
			}

			// 每个 RPC 限时:本段在 zone 锁内,黑洞节点的无时限 RPC 会把
			// 持锁时长顶过 TTL(见 worldInitCreateRPCTimeout 注释)。
			// CreateScene 按 scene_id 幂等,超时安全。
			rpcCtx, rpcCancel := context.WithTimeout(ctx, worldInitCreateRPCTimeout)
			_, rpcErr := RequestNodeCreateSceneAtGeneration(rpcCtx, svcCtx, zoneId, targetNode, uint32(confId), sceneId, generation)
			rpcCancel()
			if rpcErr != nil {
				logx.Errorf("[World] Failed to call CreateScene for conf %d scene %d: %v", confId, sceneId, rpcErr)
				// 记为本轮不可达,剩下的场景不再对它白等。
				if isNodeUnreachableError(rpcErr) {
					markNodeUnreachable(zoneId, targetNode, unreachableNodes, &liveNodes)
					// 只有节点已确认从 etcd 注册表消失、且领导者已把它摘出负载集,才把这个场景
					// 改派到活节点并重试一次;仅仅超时/拒连不是死亡证据,「注册表没了但还在负载集」
					// 说明 death_at 可能还没落地(GO-6)。理由同上面 RPC 之前的那两段。
					if isNodeGoneFromRegistry(zoneId, targetNode) && !IsNodeAlive(svcCtx, zoneId, targetNode) && len(liveNodes) > 0 {
						newNode := assignNodeByHash(confId*1000+uint64(ensured), liveNodes)
						logx.Infof("[World] Retrying scene %d on live node %s after dead node %s", sceneId, newNode, targetNode)
						// 同上一段:先占名额再搬、先建后改,屏障未到、etcd 里它还在册、没有名额或归属已被别的写者改走时连 CreateScene 都不发。
						if retryNode, _, retryErr := moveWorldChannelOffDeadNode(ctx, svcCtx, zoneId, confId, sceneId, targetNode, newNode, ownerGone); retryErr != nil {
							logx.Errorf("[World] Retry also failed for conf %d scene %d on node %s: %v", confId, sceneId, retryNode, retryErr)
						}
					}
				}
			}
			ensured++
		}
	}

	logx.Infof("[World] Zone %d done: created=%d channels, ensured=%d RPCs, unreachable_nodes=%d",
		zoneId, created, ensured, len(unreachableNodes))
}

// moveWorldChannelOffDeadNode 是 initWorldScenesForZone 的死节点改派(发 RPC 之前已知不可达、对属主的 RPC 失败后
// 重试,两处共用):把频道 sceneId 从已判死的 deadNode 搬到 newNode。顺序与 rebalance(migrateWorldChannel)、
// resolveScene 的死节点自愈、懒改派相同,先占名额再搬(2026-11-11)、先建后改(2026-11-05):
//  1. 重读属主,仍是 deadNode 才往下做,再过再入屏障。读错、属主已被别的写者改走、屏障未到,都本轮跳过:一个字节
//     不改,也不发 RPC。这一步只为不白建白拆(屏障窗口里每一轮 init 都会走到这里),不代替 CAS —— 重读到提交之间
//     仍可能被改,由第 4 步的 CAS 兜底。屏障在 CAS 之前还会再判一次(casReassignSceneNode),两次都记在 reassign 点位。
//     屏障过了再向 etcd 复核 deadNode 确实不在册(ownerGone,world_channel_owner_gone.go,2026-12-05):调用方看的
//     镜像与负载集都可能滞后,在册或读不到同样本轮跳过。这是死亡的正面证据,不是省 RPC 的预筛。
//  2. 先在 newNode 的 GameServer 上占 Agones 名额(docs/design/agones-scene-node-high-density.md §13.10):属主已死、
//     频道必须搬走,newNode 满了就让 GSA 在本 zone 另挑一台有空位的,落点改成它;哪台都占不到就本轮不搬、一个字节不改。
//  3. 分配这次放置的代次,带着它在落点上 CreateScene(按 scene_id 幂等;本函数跑在 zone 锁内,
//     限时 worldInitCreateRPCTimeout)。分配或建场景失败即放弃名额并返回,归属不变,下一轮 init 从头再来。
//  4. 按同一个代次改归属、提交名额,落空回收预建的实体并放弃名额:commitPreCreatedWorldChannel。
//
// 以前是「CAS → 转名额 → CreateScene」。CAS 落地之后、CreateScene 到达 newNode 之前,频道若被按新属主拆掉(排空
// 收尾先向属主发 DestroyScene 再原子删映射,显式 DestroyScene、孤儿清理同样按属主发),或被 rebalance 再次搬走,
// 晚到的 CreateScene 会在 newNode 上留下一个没有任何 Redis 状态的幽灵实体,不会有任何路径来收它;CreateScene
// 失败时归属也已经指了过去,要等下一轮 init 补建。先建后改之后,归属落地时实体已经在,之后的拆除按新属主拆得到它。
//
// 返回 rpcNode:实际落点(newNode 满了时可能是别的节点;没走到建场景时为空串);rpcSent:本次是否向 rpcNode 发过
// CreateScene(调用方据此累加本轮 ensured);createErr:CreateScene 的错误(调用方按 rpcNode 记不可达)。
func moveWorldChannelOffDeadNode(ctx context.Context, svcCtx *svc.ServiceContext, zoneId uint32, confId, sceneId uint64,
	deadNode, newNode string, ownerGone *channelOwnerGoneRound) (rpcNode string, rpcSent bool, createErr error) {
	owner, err := svcCtx.Redis.Get(sceneNodeKey(zoneId, sceneId))
	if err != nil {
		noteReadUnknown(zoneId, readUnknownSiteWorldInit,
			fmt.Sprintf("owner of scene %d before moving it off dead node %s", sceneId, deadNode), err)
		return "", false, nil
	}
	if owner != deadNode {
		logx.Infof("[World] Scene %d is no longer owned by dead node %s (owner %q); not moving it to %s this round",
			sceneId, deadNode, owner, newNode)
		return "", false, nil
	}
	if reentryBarrierBlocks(svcCtx, zoneId, deadNode, barrierSiteReassign) {
		return "", false, nil
	}
	if !ownerGone.confirmed(ctx, deadNode) {
		// 原因(在册 / 读不到)已由复核按节点限频记了日志与指标。
		return "", false, nil
	}
	node, placement, ok := reserveAgonesRoomForWorldChannel(ctx, svcCtx, zoneId, sceneId, newNode, true)
	if !ok {
		logx.Errorf("[World] Scene %d stays on dead node %s this round: no Agones room capacity in zone %d", sceneId, deadNode, zoneId)
		return "", false, nil
	}
	if node == deadNode {
		// 防御:回落分配挑中了属主自己就不搬,搬过去等于没搬。两个调用点都要求属主已不在注册表里,GSA 按 Pod 地址
		// 正常认不出它;与另外三条改派路径同一判断。
		abandonAgonesPlacement(ctx, svcCtx, zoneId, placement, "fallback_picked_old_owner")
		logx.Errorf("[World] Scene %d stays on dead node %s this round: free allocation picked the same node", sceneId, deadNode)
		return "", false, nil
	}
	generation, err := allocatePlacementGeneration(svcCtx, zoneId)
	if err != nil {
		// 计数器出错不是节点的问题,不当成 newNode 不可达。
		logx.Errorf("[World] Scene %d stays on dead node %s this round: %v", sceneId, deadNode, err)
		abandonAgonesPlacement(ctx, svcCtx, zoneId, placement, "placement_generation_unavailable")
		return "", false, nil
	}
	rpcCtx, rpcCancel := context.WithTimeout(ctx, worldInitCreateRPCTimeout)
	_, err = RequestNodeCreateSceneAtGeneration(rpcCtx, svcCtx, zoneId, node, uint32(confId), sceneId, generation)
	rpcCancel()
	if err != nil {
		abandonAgonesPlacement(ctx, svcCtx, zoneId, placement, "create_scene_failed")
		return node, true, err
	}
	commitPreCreatedWorldChannel(ctx, svcCtx, zoneId, confId, sceneId, deadNode, node, generation, placement)
	return node, true, nil
}

// SelectOrRecoverWorldChannel 返回该 zone 内指定 world confId 人数最少频道的 (sceneId, nodeId)。
// 没有频道时返回 (0, "", nil)。
//
// 没有可选的存活频道时，尝试向存活节点建场景并原子改派已确认失效的频道；因此本函数会写入并调用下游 RPC。
// 这覆盖新节点的 etcd PUT 与 initWorldScenesForZone 完成改派之间的竞态窗口。
//
// 属主(scene:{id}:node)读不到的频道既不当候选也不当陈旧,本轮跳过;一个频道都没选出来、
// 且有被跳过的,回可重试的 error(见 worldChannelOwnersUnknownError)。
func SelectOrRecoverWorldChannel(ctx context.Context, svcCtx *svc.ServiceContext, confId uint64, zoneId uint32) (uint64, string, error) {
	channelSetKey := worldChannelsKey(zoneId, confId)
	members, err := svcCtx.Redis.Smembers(channelSetKey)
	if err != nil || len(members) == 0 {
		return 0, "", err
	}

	type liveCandidate struct {
		WorldChannelCandidate
		count int64
	}
	var liveCandidates []liveCandidate

	var staleSceneIds []uint64
	// 属主读不到的频道数。它们既不是候选也不算陈旧;本次一个都没选出来时据此回错误(可重试),
	// 而不是「没有频道」。
	unknownOwners := 0

	for _, m := range members {
		sceneId, _ := strconv.ParseUint(m, 10, 64)
		if sceneId == 0 {
			continue
		}

		nid, getErr := svcCtx.Redis.Get(sceneNodeKey(zoneId, sceneId))
		if getErr != nil {
			// 读错不等于映射不存在:属主可能活着。当成陈旧会进懒改派,下一次读若成功就会拿着
			// 活属主做 CAS,把频道从活节点上搬走、在新节点上再建一份同 scene_id 的实体。
			noteReadUnknown(zoneId, readUnknownSiteWorldPick, fmt.Sprintf("owner of scene %d", sceneId), getErr)
			unknownOwners++
			continue
		}
		if nid != "" && isKnownNodeIdentityAmbiguous(zoneId, nid) {
			logx.Errorf("[World] scene %d maps to duplicate identity zone=%d node=%s; refusing stale-channel reassignment",
				sceneId, zoneId, nid)
			continue
		}
		if nid == "" || !IsNodeAlive(svcCtx, zoneId, nid) {
			staleSceneIds = append(staleSceneIds, sceneId)
			continue
		}

		liveCandidates = append(liveCandidates, liveCandidate{
			WorldChannelCandidate: WorldChannelCandidate{SceneID: sceneId, NodeID: nid, ZoneID: zoneId},
			count:                 readScenePlayerCount(svcCtx, zoneId, sceneId),
		})
	}

	if len(liveCandidates) > 0 {
		if len(liveCandidates) > 1 {
			lineNos := readWorldChannelLineNosBestEffort(svcCtx, zoneId, confId)
			sort.Slice(liveCandidates, func(i, j int) bool {
				return compareWorldChannelOrder(liveCandidates[i].SceneID, liveCandidates[j].SceneID, lineNos)
			})
		}
		softCap := svcCtx.Config.EffectiveChannelSoftFillThreshold()
		if softCap > 0 {
			for _, c := range liveCandidates {
				if c.count < softCap {
					return c.SceneID, c.NodeID, nil
				}
			}
		}
		best := liveCandidates[0]
		for _, c := range liveCandidates[1:] {
			if c.count < best.count {
				best = c
			}
		}
		return best.SceneID, best.NodeID, nil
	}

	// All channels mapped to dead nodes — lazy-reassign to live world-hosting
	// nodes. Mixing purposes here would put a persistent world onto an
	// instance-only node and future EnterScene requests would be rejected by
	// the C++ handler (see player_scene_handler.cpp).
	liveNodes := getNodesForPurpose(svcCtx, zoneId, constants.NodePurposeWorld)
	sort.Strings(liveNodes)
	if len(liveNodes) == 0 {
		logx.Errorf("[World] All %d channels for conf %d (zone %d) are stale and no live nodes available",
			len(staleSceneIds), confId, zoneId)
		return 0, "", worldChannelOwnersUnknownError(confId, zoneId, unknownOwners)
	}

	logx.Infof("[World] All %d channels for conf %d (zone %d) are stale, lazy-reassigning to %d live nodes",
		len(staleSceneIds), confId, zoneId, len(liveNodes))

	ownerGone := newChannelOwnerGoneRound(svcCtx, zoneId)
	for i, sceneId := range staleSceneIds {
		targetNode := assignNodeByHash(confId*1000+uint64(i), liveNodes)
		// 哈希目标满了时落点可能换成回落分配挑的节点,应答按实际落点给。
		movedTo, ok := lazyReassignStaleWorldChannel(ctx, svcCtx, zoneId, confId, sceneId, targetNode, ownerGone)
		if !ok {
			continue
		}
		logx.Infof("[World] Lazy-reassigned stale channel (scene=%d, conf=%d) to live node %s", sceneId, confId, movedTo)
		return sceneId, movedTo, nil
	}

	return 0, "", worldChannelOwnersUnknownError(confId, zoneId, unknownOwners)
}

// lazyReassignStaleWorldChannel 把一个已判陈旧的世界频道懒改派走,回实际落点与是否成功:ok 为 true 表示频道已经由
// 返回的节点承载(实体已建、归属已改)。落点先按 targetNode,它满了时换成回落分配挑的节点。两个懒改派调用方
// (SelectOrRecoverWorldChannel / ReserveBestWorldChannelForEnter)共用它,顺序与 rebalance 的 migrateWorldChannel、
// resolveScene 的死节点自愈一致:先占名额再搬(2026-11-11)、先建后改(2026-10-23)。
//  1. staleWorldChannelOwner:重读属主并复核存活、身份歧义与再入屏障,廉价的判断都在发 RPC 之前做完 ——
//     刚判死的节点在屏障窗口里会挡住每一个进场请求,不能让每个请求都白建白拆一次。
//     属主有值时再向 etcd 复核它确实不在册(ownerGone.confirmed,2026-12-05):「存活」看的是负载集,
//     领导者的镜像停住时它会把一个在册的活节点当成死的。在册或读不到就不搬,调用方换下一个陈旧频道试。
//     ownerGone 由调用方每个请求建一份:同一个请求里同一个属主「没放行」只问一次,etcd 慢时请求至多为每个属主
//     等一次 500ms,而不是按陈旧频道数累加(2026-12-07,独立复核 review-own-zone 建议 1)。
//     映射不存在(空串)时没有节点可复核,照旧交给 CAS。
//  2. 先占 Agones 名额(reserveAgonesRoomForWorldChannel,docs/design/agones-scene-node-high-density.md §13.10):
//     属主已死、频道必须搬走,targetNode 满了就交给 GSA 在本 zone 另挑一台有空位的;哪台都占不到就不搬,调用方换下一个
//     陈旧频道试。回落挑中老属主自己时同样不搬。
//  3. 分配放置代次,带着它在落点上 CreateScene(按 scene_id 幂等):归属一旦落地就有实体可进,不会出现「映射指向一个
//     还没建出实体的节点」。分配或建场景失败就放弃第 2 步占的名额。
//  4. reassignWorldChannelNode:属主 CAS、在役成员资格与代次在同一个脚本里判定。在役核对是正确性前提:调用方读到
//     频道列表之后,排空收尾或孤儿清理可能已经原子地拆掉了这个频道(删映射并摘出集合,见 atomicTeardownScene)。
//     此时映射不存在,只比属主的 CAS(期望空串)会把它复活成一个哪个集合都不列的频道 —— 实体、记账与
//     Agones 名额从此没有任何路径能收回。落空(属主已变或已不在役)就回收第 3 步预建的实体、放弃名额。
//  5. 提交名额:把第 2 步占的条目写进记录,删老 GameServer 上的旧条目(以前懒改派漏了转名额 —— agones_gs 仍指向
//     老 GameServer,新节点的 rooms 列表不记账)。
//
// 第 1 步每个请求自己做(复核按请求记住「没放行」的属主,见上);第 2~5 步(moveStaleWorldChannel)在本进程里按频道合并(joinChannelMove,2026-11-11):
// 同时到的进场请求、以及同一频道上的 EnterScene 死节点自愈只跑一次,其余的等它的结果,落点可能与自己算的 targetNode
// 不同,一律以回的落点为准。第 4、5 步与 init 的死节点改派共用 commitPreCreatedWorldChannel(2026-11-05 抽出),
// 落空回收与提交名额的 ctx 见该函数。
func lazyReassignStaleWorldChannel(ctx context.Context, svcCtx *svc.ServiceContext, zoneId uint32, confId, sceneId uint64,
	targetNode string, ownerGone *channelOwnerGoneRound) (string, bool) {
	oldNode, ok := staleWorldChannelOwner(svcCtx, zoneId, sceneId)
	if !ok || oldNode == targetNode {
		return "", false
	}
	if oldNode != "" && !ownerGone.confirmed(ctx, oldNode) {
		return "", false
	}
	movedTo, err := joinChannelMove(ctx, sceneId, func() (string, error) {
		if node, moved := moveStaleWorldChannel(ctx, svcCtx, zoneId, confId, sceneId, oldNode, targetNode); moved {
			return node, nil
		}
		return "", errStaleChannelNotMoved
	})
	if err != nil {
		return "", false
	}
	return movedTo, true
}

// errStaleChannelNotMoved:懒改派这一次没搬成(没有名额、回落挑中老属主、分配代次或建场景失败、CAS 落空),
// 原因已由跑的那一次记了日志。
var errStaleChannelNotMoved = errors.New("stale world channel not moved")

// moveStaleWorldChannel 是 lazyReassignStaleWorldChannel 的第 2~5 步:先占名额、建实体、改派 CAS、提交名额。
// oldNode 是第 1 步重读到的属主(空串 = 映射不存在)。回实际落点与是否搬成。
func moveStaleWorldChannel(ctx context.Context, svcCtx *svc.ServiceContext, zoneId uint32, confId, sceneId uint64,
	oldNode, targetNode string) (string, bool) {
	node, placement, reserved := reserveAgonesRoomForWorldChannel(ctx, svcCtx, zoneId, sceneId, targetNode, true)
	if !reserved {
		logx.Errorf("[World] Lazy-reassign: scene %d not moved: no Agones room capacity in zone %d", sceneId, zoneId)
		return "", false
	}
	if node == oldNode {
		// 回落分配挑中了老属主自己:搬过去等于没搬。调用方刚向 etcd 复核过它不在册,走到这里是它的 GameServer 还在、
		// 本副本的镜像还留着它的 Pod 地址(GSA 按镜像里的 Pod 地址认节点),或它恰在复核之后注册了回来。
		abandonAgonesPlacement(ctx, svcCtx, zoneId, placement, "fallback_picked_old_owner")
		logx.Errorf("[World] Lazy-reassign: scene %d not moved: free allocation picked its dead owner %s", sceneId, oldNode)
		return "", false
	}
	generation, err := allocatePlacementGeneration(svcCtx, zoneId)
	if err != nil {
		logx.Errorf("[World] Lazy-reassign: scene %d not moved to node %s: %v", sceneId, node, err)
		abandonAgonesPlacement(ctx, svcCtx, zoneId, placement, "placement_generation_unavailable")
		return "", false
	}
	if _, err := RequestNodeCreateSceneAtGeneration(ctx, svcCtx, zoneId, node, uint32(confId), sceneId, generation); err != nil {
		logx.Errorf("[World] Lazy-reassign: CreateScene failed for scene %d on node %s: %v", sceneId, node, err)
		abandonAgonesPlacement(ctx, svcCtx, zoneId, placement, "create_scene_failed")
		return "", false
	}
	if !commitPreCreatedWorldChannel(ctx, svcCtx, zoneId, confId, sceneId, oldNode, node, generation, placement) {
		return "", false
	}
	return node, true
}

// commitPreCreatedWorldChannel 是世界频道换节点「先占名额再搬、先建后改」的提交一半:调用方已经在 newNode 的 GameServer
// 上占好名额(placement,没开 Agones 时为 nil),并按放置代次 generation 在 newNode 上 CreateScene 成功(按 scene_id 幂等);
// 这里按同一个代次改归属,再提交名额。懒改派与 init 的死节点改派共用;rebalance(迁移后还要拆老实体、级联镜像)与
// resolveScene 的死节点自愈(落空后要按回收时读到的属主定应答)各自另写。
//  1. reassignWorldChannelNode:属主 CAS、在役成员资格与代次同一个脚本判定(在役核对为什么必要见该函数注释)。
//     落空(属主已变、已不在役、代次过期、屏障未到,或 Redis 出错、结论未知)交给 settleLostChannelMove:
//     按 generation 回收预建的实体,回收脚本比对属主,恰是 newNode(别的写者派到了同一个节点,或脚本其实已执行)
//     时实体留着、名额照常提交,否则放弃名额。
//  2. CAS 落地:commitReservedAgonesRoom 把名额写进记录、删旧条目。
//
// 回收与名额都是 K8s / RPC 写入,不挂调用方 ctx:取消或超时时写入可能已经生效、本端却拿到错误(实体没回收,
// 或名额白占一份)。用 WithoutCancel(ctx) 加 deadNodeReassignFollowUpTimeout,与 resolveScene 的死节点自愈同一时限。
// 返回 true 表示归属已落到 newNode。
func commitPreCreatedWorldChannel(ctx context.Context, svcCtx *svc.ServiceContext, zoneId uint32, confId, sceneId uint64,
	oldNode, newNode string, generation uint64, placement *agonesPlacement) bool {
	followCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deadNodeReassignFollowUpTimeout)
	defer cancel()
	if !reassignWorldChannelNode(svcCtx, zoneId, sceneId, oldNode, newNode, worldChannelsKey(zoneId, confId), generation) {
		settleLostChannelMove(followCtx, svcCtx, zoneId, confId, sceneId, newNode, generation, placement)
		return false
	}
	commitReservedAgonesRoom(followCtx, svcCtx, zoneId, sceneId, newNode, placement)
	return true
}

// worldChannelOwnersUnknownError:本次一个频道都没选出来时,若有频道是因为属主读不到而被跳过,
// 回一个可重试的错误,而不是「没有频道」。EnterScene 把它翻成「暂无可用频道」,CreateScene 回 ErrRedis,
// 都由上游退避重试,不会触发按需补建。
// 没有读不到的频道时回 nil,保持原来「确实没有可用频道」的语义。
func worldChannelOwnersUnknownError(confId uint64, zoneId uint32, unknownOwners int) error {
	if unknownOwners == 0 {
		return nil
	}
	return fmt.Errorf("world channel owners unreadable: conf=%d zone=%d channels=%d", confId, zoneId, unknownOwners)
}

// staleWorldChannelOwner 在懒改派动手之前重读一个已判陈旧的世界频道的属主,判断它此刻是否仍可被接管。
// ok=true 时 oldNode 是重读到的属主(空串 = 映射不存在),调用方拿它做 reassignWorldChannelNode 的期望值;
// ok=false 表示本轮不接管,什么都没写。
//
// 判陈旧那次读与这里隔着别的频道的读与 RPC,所以重读,按读到的结果分开处理:
//   - 读错:不知道当前属主,本轮放弃。以前读错被当成「没有属主」,随后的 CAS(期望值为空串)
//     恰好挡住了写,但这是巧合,不是契约;
//   - 有值且属主活着(或身份有歧义):频道已经不陈旧了(判陈旧时映射还不存在、之后被补建,或被
//     rebalance 改派到活节点)。CAS 只比属主、不看存活,放过去就会把它从活节点上搬走,同一 scene_id
//     两份实体;
//   - 有值且属主已死:老属主刚判死时仍可能在 SavePlayer,再入屏障没走完就不抢;
//   - 不存在(Nil):没有活着的属主在写它,交给 CAS。映射不存在也可能是因为频道刚被排空收尾或孤儿清理
//     原子拆掉,所以调用方的 CAS 必须同时核对在役成员资格(reassignWorldChannelNode),不能只比属主。
//
// 归属的写入在调用方走 reassignWorldChannelNode 的 CAS:这条路径在任意副本的 EnterScene 上跑,与领导者的
// rebalance、initWorldScenesForZone、排空收尾、孤儿清理并发,归属已被别人改走或频道已不在役就落空。存活判定
// 没法放进 CAS 脚本 —— 同一脚本也服务 rebalance 从活节点主动迁出 —— 所以「重读 + 存活复核」与 CAS 之间仍有
// 一条缝(中间隔着一次 CreateScene),比原来的「跨多个频道与 RPC」窄得多。
func staleWorldChannelOwner(svcCtx *svc.ServiceContext, zoneId uint32, sceneId uint64) (string, bool) {
	oldNode, err := svcCtx.Redis.Get(sceneNodeKey(zoneId, sceneId))
	if err != nil {
		noteReadUnknown(zoneId, readUnknownSiteWorldLazy, fmt.Sprintf("owner of scene %d before lazy reassign", sceneId), err)
		return "", false
	}
	if oldNode != "" && (isKnownNodeIdentityAmbiguous(zoneId, oldNode) || IsNodeAlive(svcCtx, zoneId, oldNode)) {
		logx.Infof("[World] scene %d is no longer stale (owner %s alive or ambiguous in zone %d); skipping lazy reassign",
			sceneId, oldNode, zoneId)
		return "", false
	}
	// 再入屏障:老属主刚判死时仍可能在 SavePlayer,懒改派同样不能抢。
	// 换下一个陈旧频道试,全都被挡住就返回"没有可用频道",上游退避重试。
	if oldNode != "" && reentryBarrierBlocks(svcCtx, zoneId, oldNode, barrierSiteWorldChannelLazy) {
		return "", false
	}
	return oldNode, true
}

// ReserveBestWorldChannelForEnter selects and reserves a world channel for an
// EnterScene request. It preserves SelectOrRecoverWorldChannel's stale-channel healing,
// then performs the final least-loaded choice and member reservation in
// one Redis Lua script.
func ReserveBestWorldChannelForEnter(ctx context.Context, svcCtx *svc.ServiceContext, confId uint64, zoneId uint32, playerId uint64) (uint64, string, error) {
	return reserveWorldChannelForEnter(ctx, svcCtx, confId, zoneId, playerId, worldChannelPick{})
}

// worldChannelPick 是挑频道时的额外约束(docs/design/scene-node-planned-drain.md §4.2、§4.4)。零值 = 普通进场。
type worldChannelPick struct {
	// evacuation:疏散请求。属主排空中的频道一律不选 —— 玩家正被从排空节点上搬走,不能搬回去;
	// 普通进场只是把它们排到最后,别无选择时仍用(玩家能进来,随后再被疏散一次)。
	evacuation bool
}

// tierWorldChannelCandidates 按落点偏好分层,返回第一个非空层(层内仍由 ReserveBestWorldChannel 挑最空的):
//  1. 属主没在排空、构建不是外出构建;
//  2. 属主没在排空;
//  3. 属主排空中(只有普通进场才有这一层)。
//
// 只是在候选集合里取子集,不改候选本身;admission 是调用方取的一份快照。
func tierWorldChannelCandidates(candidates []WorldChannelCandidate, admission nodeAdmissionView, pick worldChannelPick) []WorldChannelCandidate {
	var preferred, open, draining []WorldChannelCandidate
	for _, c := range candidates {
		switch {
		case admission.isDraining(c.NodeID):
			draining = append(draining, c)
		case admission.isPreferred(c.NodeID):
			preferred = append(preferred, c)
		default:
			open = append(open, c)
		}
	}
	if len(preferred) > 0 {
		return preferred
	}
	if len(open) > 0 {
		return open
	}
	if pick.evacuation {
		return nil
	}
	return draining
}

// reserveWorldChannelForEnter 是 ReserveBestWorldChannelForEnter 的本体,多一个 pick 约束(疏散请求用)。
func reserveWorldChannelForEnter(ctx context.Context, svcCtx *svc.ServiceContext, confId uint64, zoneId uint32, playerId uint64,
	pick worldChannelPick) (uint64, string, error) {
	channelSetKey := worldChannelsKey(zoneId, confId)
	members, err := svcCtx.Redis.Smembers(channelSetKey)
	if err != nil || len(members) == 0 {
		return 0, "", err
	}

	var candidates []WorldChannelCandidate
	var staleSceneIds []uint64
	// 同 SelectOrRecoverWorldChannel:属主读不到的频道既不是候选也不算陈旧。
	unknownOwners := 0

	for _, m := range members {
		sceneId, _ := strconv.ParseUint(m, 10, 64)
		if sceneId == 0 {
			continue
		}

		nid, getErr := svcCtx.Redis.Get(sceneNodeKey(zoneId, sceneId))
		if getErr != nil {
			// 同 SelectOrRecoverWorldChannel:读错不当陈旧,否则可能把活属主的频道懒改派走。
			noteReadUnknown(zoneId, readUnknownSiteWorldPick, fmt.Sprintf("owner of scene %d", sceneId), getErr)
			unknownOwners++
			continue
		}
		if nid != "" && isKnownNodeIdentityAmbiguous(zoneId, nid) {
			logx.Errorf("[World] scene %d maps to duplicate identity zone=%d node=%s; refusing reservation-time reassignment",
				sceneId, zoneId, nid)
			continue
		}
		if nid == "" || !IsNodeAlive(svcCtx, zoneId, nid) {
			staleSceneIds = append(staleSceneIds, sceneId)
			continue
		}
		candidates = append(candidates, WorldChannelCandidate{SceneID: sceneId, NodeID: nid, ZoneID: zoneId})
	}

	if len(candidates) == 0 {
		liveNodes := getNodesForPurpose(svcCtx, zoneId, constants.NodePurposeWorld)
		sort.Strings(liveNodes)
		if len(liveNodes) == 0 {
			logx.Errorf("[World] All %d channels for conf %d (zone %d) are stale and no live nodes available",
				len(staleSceneIds), confId, zoneId)
			return 0, "", worldChannelOwnersUnknownError(confId, zoneId, unknownOwners)
		}

		logx.Infof("[World] All %d channels for conf %d (zone %d) are stale, lazy-reassigning to %d live nodes",
			len(staleSceneIds), confId, zoneId, len(liveNodes))

		ownerGone := newChannelOwnerGoneRound(svcCtx, zoneId)
		for i, sceneId := range staleSceneIds {
			targetNode := assignNodeByHash(confId*1000+uint64(i), liveNodes)
			// 同 SelectOrRecoverWorldChannel:重读属主并复核、先占名额、CreateScene、CAS(落空回收预建实体)、提交名额。
			// 候选按实际落点记:哈希目标满了时落点是回落分配挑的节点。
			movedTo, ok := lazyReassignStaleWorldChannel(ctx, svcCtx, zoneId, confId, sceneId, targetNode, ownerGone)
			if !ok {
				continue
			}
			candidates = append(candidates, WorldChannelCandidate{SceneID: sceneId, NodeID: movedTo, ZoneID: zoneId})
		}
	}

	if len(candidates) == 0 {
		if unknownErr := worldChannelOwnersUnknownError(confId, zoneId, unknownOwners); unknownErr != nil {
			return 0, "", unknownErr
		}
	}

	// 计划排空与新版本优先(§4.2、§4.6):排空节点上的频道排最后(疏散不选),外出构建上的频道其次。
	candidates = tierWorldChannelCandidates(candidates, snapshotNodeAdmission(zoneId), pick)
	if len(candidates) == 0 && pick.evacuation {
		return 0, "", fmt.Errorf("no world channel of conf %d in zone %d outside draining nodes", confId, zoneId)
	}
	// Fill-First 依赖确定性的线号顺序(优先 1 线,缺线号时按 scene_id 升序回退),避免 SMEMBERS 无序把玩家打散。
	if len(candidates) > 1 {
		lineNos := readWorldChannelLineNosBestEffort(svcCtx, zoneId, confId)
		sort.Slice(candidates, func(i, j int) bool {
			return compareWorldChannelOrder(candidates[i].SceneID, candidates[j].SceneID, lineNos)
		})
	}

	sceneId, nodeId, _, err := ReserveBestWorldChannel(svcCtx, candidates, playerId)
	if err != nil {
		return 0, "", err
	}
	return sceneId, nodeId, nil
}

// readWorldChannelLineNosBestEffort 只读线号映射;Redis 读错或尚未分配时返回 nil,调用方按 scene_id 升序兜底。
func readWorldChannelLineNosBestEffort(svcCtx *svc.ServiceContext, zoneId uint32, confId uint64) map[uint64]uint32 {
	raw, err := svcCtx.Redis.Hgetall(worldChannelLineNoKey(zoneId, confId))
	if err != nil || len(raw) == 0 {
		return nil
	}
	out := make(map[uint64]uint32, len(raw))
	for sidStr, lineStr := range raw {
		sid, sidErr := strconv.ParseUint(sidStr, 10, 64)
		lineNo, lineErr := strconv.ParseUint(lineStr, 10, 32)
		if sidErr == nil && lineErr == nil && sid > 0 && lineNo > 0 {
			out[sid] = uint32(lineNo)
		}
	}
	return out
}

func compareWorldChannelOrder(a, b uint64, lineNos map[uint64]uint32) bool {
	la := uint32(math.MaxUint32)
	lb := uint32(math.MaxUint32)
	if v, ok := lineNos[a]; ok {
		la = v
	}
	if v, ok := lineNos[b]; ok {
		lb = v
	}
	if la != lb {
		return la < lb
	}
	return a < b
}

// luaReassignSceneNode 是 scene:{id}:node 的比较并交换:只有当前属主仍是调用方
// 规划时看到的 oldNode,才把归属改到 newNode,并在同一个脚本里同步两侧的反向索引
// 与 scene_count。比较和写入之间没有缝,并发的两个改派者只有一个能落地。
//
// KEYS[1] = scene:{ctl:<z>}:<id>:node
// KEYS[2] = node:{ctl:<z>}:<oldNode>:scenes
// KEYS[3] = node:{ctl:<z>}:<newNode>:scenes
// KEYS[4] = node:{ctl:<z>}:<oldNode>:scene_count
// KEYS[5] = node:{ctl:<z>}:<newNode>:scene_count
// KEYS[6] = scene:{ctl:<z>}:<id>:reassign_receipt:<token>,本次调用的回执(见下)
// KEYS[7] = scene:{ctl:<z>}:<id>:placement_gen,频道的放置代次高水位(见 scenePlacementGenKey)
// KEYS[8] = (可选)world_channels:{ctl:<z>}:<confId>;传了就要求 sceneId 仍是它的成员
// (全部 KEYS 同一个 zone 的 tag,同槽。)
// ARGV[1] = oldNode;空串表示期望映射不存在(懒改派里没有属主的频道)
// ARGV[2] = newNode
// ARGV[3] = sceneId
// ARGV[4] = 回执存活秒数
// ARGV[5] = 这次放置的代次(十进制),调用方已经带着它在 newNode 上 CreateScene
// 返回 1 = 已改派;0 = 当前属主不是 oldNode,或这次调用已被作废;2 = 频道已不在役(KEYS[8] 里没有它);
// 3 = 代次过期(不比高水位新)。0、2、3 都一个键没动。
//
// 回执(2026-11-05,与销毁认领的 luaSceneClaimPrelude、新场景登记的 luaAbortSceneRegistration 同一思路)。
// go-redis 对读超时 / EOF 会原样重发 EVAL;第一次已经改派、回包丢了,重发时属主已是 newNode、不等于 oldNode,
// 没有回执会回 0:调用方按「抢输」走,转名额、rebalance 拆老实体与级联镜像都被跳过,老节点上的活实体与映射分家。
//   - 改派成功时写回执 'applied',同一 token 再来直接回 1、什么都不动。落空(0 / 2)不写:那两种什么都没改,
//     重发时重新判定就是对的。
//   - Eval 最终回错时调用方用 luaResolveCasReceipt 问清结局:还没执行就写下 'aborted',这个 token 的 EVAL
//     之后即使晚到也回 0、一个键不动。
//
// 回执键按 token 分开,不与同一场景的其它改派共用一把键:共用的话,并发的另一次改派会覆盖掉本次的回执。
//
// 放置代次(2026-11-06,docs/design/world-channel-placement-generation.md):ARGV[5] 必须比高水位新,落地时同一步把
// 高水位写成它。回收预建实体之前,回收方先把高水位抬到那次尝试的代次(luaFenceReclaim),所以这里落地的放置,代次一定
// 比之前发出的任何回收都新;节点按代次忽略比自己见过的建场景更旧的拆场景,晚到多久的回收都拆不到本次的实体。
// 代次过期回 3、一个键不动,调用方按落空处理,照常按自己的代次回收预建的那份。
//
// 新节点的 INCR 放在所有其它写之前:Lua 脚本中途报错时已执行的写不会回滚,计数键里
// 若是非整数(INCR 唯一会失败的情形),要在动归属之前就失败,不留半截改派。
// 老节点的 scene_count 只在 > 0 时才减:判死的节点由死节点收尾(finishDeadNodeReconcile)删掉计数键,
// 这里无条件 DECR 会把键重建成 -1,再被复用同 id 的新节点继承。
const luaReassignSceneNode = luaPlacementGenerationAfter + `
local receipt = redis.call('GET', KEYS[6])
if receipt == 'applied' then
    return 1
end
if receipt == 'aborted' then
    return 0
end
local cur = redis.call('GET', KEYS[1])
if not cur then
    cur = ''
end
if cur ~= ARGV[1] then
    return 0
end
if #KEYS >= 8 and redis.call('SISMEMBER', KEYS[8], ARGV[3]) == 0 then
    return 2
end
if not generation_after(ARGV[5], redis.call('GET', KEYS[7]) or '0') then
    return 3
end
redis.call('INCR', KEYS[5])
redis.call('SET', KEYS[1], ARGV[2])
redis.call('SET', KEYS[7], ARGV[5])
redis.call('SADD', KEYS[3], ARGV[3])
if ARGV[1] ~= '' then
    redis.call('SREM', KEYS[2], ARGV[3])
    local n = tonumber(redis.call('GET', KEYS[4]) or '0') or 0
    if n > 0 then
        redis.call('DECR', KEYS[4])
    end
end
redis.call('SET', KEYS[6], 'applied', 'EX', ARGV[4])
return 1
`

// sceneReassignReceiptKey 是 luaReassignSceneNode 一次调用的回执键,存活 sceneClaimRecordTTLSeconds(与认领记录
// 同一个口径:长过 go-redis 的重发,也长过一个卡在旧连接里的 EVAL)。
// 键是 scene:{ctl:<z>}:<id>:reassign_receipt:<token>,与脚本里的其余键同一个 zone 的 tag。
func sceneReassignReceiptKey(zoneID uint32, sceneID uint64, token string) string {
	return fmt.Sprintf("scene:%s:%d:reassign_receipt:%s", sceneControlTag(zoneID), sceneID, token)
}

// 放置代次(docs/design/world-channel-placement-generation.md)。
//
// 世界频道每次被放到一个节点上(换节点的四条路径:rebalance、懒改派、init 的死节点改派、resolveScene 的死节点自愈),
// 先分配一个代次,这次尝试的建场景、改派 CAS、落空回收、rebalance 拆老实体都带它。scene 节点按场景记下见过的代次:
// 拆场景只拆不比请求新的实体,建场景不复活已按同代或更新的代次拆掉的放置。网络分区恢复后才送到的旧请求,晚多久都只作用在
// 它自己那一次放置上。
//
// scene_manager 这边两把控制域键:
//   - worldPlacementSeqKey:本 zone 的代次计数器。INCR 分配,从 1 开始严格递增(go-redis 重发 INCR 只会跳号)。
//     代次只在同一个场景内比较,计数器按 zone 而不是按场景,省掉每个场景一把要清理的计数键。
//   - scenePlacementGenKey:频道的代次高水位。改派 CAS 要求自己的代次比它新、落地时写成自己的代次;回收预建实体之前抬到
//     那次尝试的代次。不存在 = 0(登记之后从没换过节点)。世界频道的拆除任务删它。

// WorldPlacementSeqKeyFmt / ScenePlacementGenKeyFmt 是上面两把键的格式。
const (
	WorldPlacementSeqKeyFmt = "world_channels:placement_seq:%s"
	ScenePlacementGenKeyFmt = "scene:%s:%d:placement_gen"
)

func worldPlacementSeqKey(zoneID uint32) string {
	return fmt.Sprintf(WorldPlacementSeqKeyFmt, sceneControlTag(zoneID))
}

func scenePlacementGenKey(zoneID uint32, sceneID uint64) string {
	return fmt.Sprintf(ScenePlacementGenKeyFmt, sceneControlTag(zoneID), sceneID)
}

// deletePlacementGeneration 删频道的代次高水位。世界频道的拆除任务(排空收尾、孤儿清理)在认领之后调用:认领脚本已删映射、
// 摘出集合,之后没有写者会再写它(luaFenceReclaim 只在频道还在时写,改派 CAS 要比属主)。这把键没有 TTL,删不掉时调用方
// 把任务留给扫描重做。
func deletePlacementGeneration(svcCtx *svc.ServiceContext, zoneId uint32, sceneId uint64) error {
	_, err := svcCtx.Redis.Del(scenePlacementGenKey(zoneId, sceneId))
	return err
}

// allocatePlacementGeneration 为一次把世界频道放到新节点上的尝试分配放置代次。在 CreateScene 之前调用;出错时调用方放弃
// 这次尝试,此时什么都还没发。
func allocatePlacementGeneration(svcCtx *svc.ServiceContext, zoneId uint32) (uint64, error) {
	n, err := svcCtx.Redis.Incr(worldPlacementSeqKey(zoneId))
	if err != nil {
		return 0, fmt.Errorf("allocate a placement generation in zone %d: %w", zoneId, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("allocate a placement generation in zone %d: counter returned %d", zoneId, n)
	}
	return uint64(n), nil
}

// readWorldChannelPlacement 用一条 MGET 读频道的属主与放置代次(同一时刻的快照)。属主不存在时 owner 为空串;
// 代次不存在时为 0,值损坏时回错误(不能按 0 去建:节点若已记下更新的拆除,代次 0 的建场景会被拒)。
func readWorldChannelPlacement(svcCtx *svc.ServiceContext, zoneId uint32, sceneId uint64) (owner string, generation uint64, err error) {
	vals, err := svcCtx.Redis.Mget(sceneNodeKey(zoneId, sceneId), scenePlacementGenKey(zoneId, sceneId))
	if err != nil {
		return "", 0, err
	}
	if len(vals) != 2 {
		return "", 0, fmt.Errorf("MGET owner and placement generation of scene %d: got %d values", sceneId, len(vals))
	}
	if vals[1] != "" {
		if generation, err = strconv.ParseUint(vals[1], 10, 64); err != nil {
			return "", 0, fmt.Errorf("placement generation of scene %d is corrupt (%q): %w", sceneId, vals[1], err)
		}
	}
	return vals[0], generation, nil
}

// luaPlacementGenerationAfter 定义 Lua 函数 generation_after(a, b):十进制代次串 a 是否比 b 新。拼在用到它的脚本前面。
// 先比长度再比字典序,不经 tonumber:Lua 的数是双精度,大于 2^53 会丢精度。代次串只由 Go 的 FormatUint 与 INCR 产生,
// 不带前导零;不存在的高水位按 '0' 传进来。
const luaPlacementGenerationAfter = `
local function generation_after(a, b)
    if #a ~= #b then
        return #a > #b
    end
    return a > b
end
`

// luaFenceReclaim 是回收预建实体之前的「比对属主 + 抬代次」,在一个脚本里。
//
// KEYS[1] = scene:{ctl:<z>}:<id>:node,KEYS[2] = scene:{ctl:<z>}:<id>:placement_gen,KEYS[3] = world_channels:{ctl:<z>}:<confId>
// (同一个 zone 的 tag,同槽)。
// ARGV[1] = node,ARGV[2] = 这次尝试的代次(十进制),ARGV[3] = sceneId。
// 返回 {0, owner}:node 就是现任属主,实体在用,不回收;{1, owner}:可以按 ARGV[2] 发 DestroyScene。
// owner 是比对时读到的属主(映射不存在时为空串)。
//
// 频道还在(有属主,或仍在在役集合里)时,两种结局都把高水位抬到 max(高水位, ARGV[2]):
//   - 要回收时:之后落地的改派必须用比这次回收更新的代次,节点就会把晚到的这次 DestroyScene 当成过期的忽略;
//   - node 就是属主时:node 上的实体可能正是这次按 ARGV[2] 建的(别的写者以更旧的代次把频道派到了同一个节点、
//     它的 CreateScene 复用了这份实体)。高水位不低于它,之后迁出时按更新代次发的拆除才拆得到它。
//
// 频道已被拆除(没有属主,也不在在役集合)时不写:拆除任务已经删过高水位,再写就没人删;此后也不会再有改派落地。
// 重发时再抬一次,幂等。
const luaFenceReclaim = luaPlacementGenerationAfter + `
local owner = redis.call('GET', KEYS[1]) or ''
if owner ~= '' or redis.call('SISMEMBER', KEYS[3], ARGV[3]) == 1 then
    if generation_after(ARGV[2], redis.call('GET', KEYS[2]) or '0') then
        redis.call('SET', KEYS[2], ARGV[2])
    end
end
if owner == ARGV[1] then
    return {0, owner}
end
return {1, owner}
`

// worldChannelReclaim 是 reclaimUnownedWorldChannelEntity 比对之后的结果。
type worldChannelReclaim struct {
	// Owner 是比对时读到的属主(映射不存在时为空串)。
	Owner string
	// Kept 为 true 表示 node 就是属主,实体在用,没有发 DestroyScene。
	Kept bool
	// DestroyErr 是 DestroyScene 的错误。为 nil 也不代表实体一定被拆了:节点若已按更新的代次建过这个场景,
	// 会把这次拆除当成过期的忽略、照常回 OK。
	DestroyErr error
}

// reclaimUnownedWorldChannelEntity 回收 node 上一份没拿到归属的预建实体(CreateScene 按 scene_id 幂等建出的那一份),
// generation 是那次尝试的放置代次。rebalance、懒改派、init 的死节点改派(经 destroyUnownedMigrationTarget)与
// resolveScene 的死节点自愈(adoptOwnerAfterLostReassign)共用。
//
// 先跑 luaFenceReclaim:比对属主,并把高水位抬到 generation;node 不是属主才按 generation 发 DestroyScene
// (限时 deadNodeReassignFollowUpTimeout)。这次 DestroyScene 晚到多久都拆不到之后合法落到 node 上的实体:那次改派的
// 代次一定比 generation 新(CAS 要求比高水位新),节点忽略比自己见过的建场景更旧的拆场景。
//
// error 是比对脚本的错误:结局未知,没有发 DestroyScene,留下的空实体没有映射指向它,不影响路由。
func reclaimUnownedWorldChannelEntity(ctx context.Context, svcCtx *svc.ServiceContext, zoneId uint32, confId, sceneId uint64,
	node string, generation uint64) (worldChannelReclaim, error) {
	keys := []string{sceneNodeKey(zoneId, sceneId), scenePlacementGenKey(zoneId, sceneId), worldChannelsKey(zoneId, confId)}
	raw, err := svcCtx.Redis.Eval(luaFenceReclaim, keys, node, strconv.FormatUint(generation, 10), strconv.FormatUint(sceneId, 10))
	if err != nil {
		return worldChannelReclaim{}, fmt.Errorf("fence the reclaim of scene %d on %s at placement generation %d: %w",
			sceneId, node, generation, err)
	}
	parts := toSlice(raw)
	if len(parts) < 2 {
		return worldChannelReclaim{}, fmt.Errorf("fence the reclaim of scene %d on %s: unexpected reply %v", sceneId, node, raw)
	}
	result := worldChannelReclaim{Owner: toString(parts[1])}
	if toInt64(parts[0]) == 0 {
		result.Kept = true
		return result, nil
	}
	rpcCtx, cancel := context.WithTimeout(ctx, deadNodeReassignFollowUpTimeout)
	defer cancel()
	if err := RequestNodeDestroySceneAtGeneration(rpcCtx, svcCtx, zoneId, node, sceneId, generation); err != nil {
		result.DestroyErr = fmt.Errorf("DestroyScene of scene %d on %s at placement generation %d: %w", sceneId, node, generation, err)
	}
	return result, nil
}

// casReceiptApplied / casReceiptAborted 是两种 CAS 回执(改派、名额转移)里的状态字面量,要与脚本里的一致。
// 名额转移成功时回执里是 cjson,只有作废标记是这个字面量。
const (
	casReceiptApplied = "applied"
	casReceiptAborted = "aborted"
)

// luaResolveCasReceipt 在改派 / 名额转移的 Eval 结论未知时问清结局,并保证它之后不会再落地:
// 本次 token 的回执已在,原样返回(已经落地,或上一次问的时候已经作废);不在就写下作废标记再返回它。
// 这个 token 的 EVAL 之后即使才到,读到作废标记也一个键不动。只读一下回执判断不了「没落地」:
// 原来那次 EVAL 可能还在路上,读完之后才执行(与 luaAbortSceneRegistration 同一理由)。
//
// KEYS[1] = 本次 token 的回执键,ARGV[1] = 存活秒数。
const luaResolveCasReceipt = `
local receipt = redis.call('GET', KEYS[1])
if receipt then
    return receipt
end
redis.call('SET', KEYS[1], 'aborted', 'EX', ARGV[1])
return 'aborted'
`

// resolveCasReceipt 跑 luaResolveCasReceipt,返回回执内容:作废时是 casReceiptAborted,改派落地时是
// casReceiptApplied,名额转移落地时是它的 cjson 回执。出错时结局仍未知。
func resolveCasReceipt(svcCtx *svc.ServiceContext, receiptKey string) (string, error) {
	raw, err := svcCtx.Redis.Eval(luaResolveCasReceipt, []string{receiptKey}, sceneClaimRecordTTLSeconds)
	if err != nil {
		return "", err
	}
	return toString(raw), nil
}

// reassignSceneNode 把场景归属从 oldNode 原子地改到 newNode:scene:{id}:node、两侧的
// node:{ctl:<z>}:<nodeId>:scenes 反向索引、两侧的 scene_count 在一个 Lua 脚本里一起改。
//
// 这是**所有权改写的收口点**:全模块改写已有场景的 scene:{id}:node 的路径都经过它
// (建场景时的首次写入不算改写,见 scene_registration.go)。
// 再入屏障在这里再判一次 —— 调用方在计划阶段判过的那次可能已经隔了几个
// RPC,期间老节点的死亡时刻才刚写进 Redis。
//
// 写入是比较并交换。改派者不止一个,彼此也不共用锁:领导者的 rebalance
// (migrateWorldChannel,不持 zone 锁)、任意副本上的 initWorldScenesForZone(持 zone 锁)、
// EnterScene 路径上的懒改派(SelectOrRecoverWorldChannel / ReserveBestWorldChannelForEnter),以及
// EnterScene 指定场景时的死节点自愈(enterscenelogic.go reassignSceneOffDeadNode,2026-10-22 起,
// 2026-10-23 起经带在役核对的 reassignWorldChannelNode)。
// 它们选新节点的依据不同(前三者按各自的哈希输入,死节点自愈按最低负载),同时判定老节点
// 已死时会把同一个场景派给两个不同的节点。
// 以前无条件 SET 的结果是两边都以为自己成功:各建一份实体、各转一次 Agones 名额、
// scene_count 双减。现在只有 scene:{id}:node 仍等于 oldNode 时才写,后到的一方拿到 false。
//
// 返回 true 表示归属、反向索引与 scene_count 都已改到 newNode,调用方负责其余副作用
// (Agones 名额、CreateScene 等),而且只有它负责。
// generation 是这次放置的代次(allocatePlacementGeneration 分配,调用方已经带着它在 newNode 上 CreateScene):
// 必须比频道的代次高水位新,落地时高水位写成它(docs/design/world-channel-placement-generation.md)。
//
// 返回 false 表示**本次调用什么都没写**:屏障未到、归属已不是 oldNode(别的写者先改了)、
// 代次过期(别的写者以更新的代次改派过或回收过这个频道,2026-11-06),或参数无效。调用方必须跳过 Agones 名额转移、CreateScene 与计数调整,否则会在没有
// 归属的节点上建实体。例外是 Redis 出错:脚本可能已经执行,结论未知,所以调用方
// 想回收自己预建的实体前,必须先比对归属(回收脚本里做,见 reclaimUnownedWorldChannelEntity)。2026-11-05 起 Redis 出错时先用同一个 token
// 问清结局(见 casReassignSceneNode):落地了返回 true;没落地就同时作废,以后也不会落地。false 里剩下的
// 「结论未知」只有问清结局也出错的情形。
func reassignSceneNode(svcCtx *svc.ServiceContext, zoneId uint32, sceneId uint64, oldNode, newNode string, generation uint64) bool {
	return casReassignSceneNode(svcCtx, zoneId, sceneId, oldNode, newNode, "", generation)
}

// reassignWorldChannelNode 与 reassignSceneNode 相同,另在同一个脚本里要求 sceneId 仍是在役频道
// (channelSetKey = world_channels:{ctl:<z>}:<conf> 的成员),不在就什么都不写、返回 false。
//
// 缩容排空(world_autoscale.go)先把频道从在役集合里 SREM,之后才读属主、再由 atomicTeardownScene 按读到的属主
// 原子删映射;孤儿清理(orphan_cleanup.go)同样用 atomicTeardownScene,在删映射的同一步把频道摘出集合。
// 调用方在改派前单独读一次成员资格的话,读与提交之间排空 / 拆除恰好发生,CAS 仍会落地:
//   - 改派落在拆除之前:拆除按读到的属主比对,落空、一个键不动,排空下一拍按新属主收尾(这一侧不依赖本核对);
//   - 改派落在拆除之后:映射已删,只比属主的 CAS(期望空串)会落地,把频道复活成一个哪个集合都不列的频道,
//     新节点上的实体、记账与 Agones 名额从此没有路径能收回 —— 这一侧只有本核对挡得住。
//
// 成员资格与改归属在同一个脚本里判定,CAS 落地就说明频道此刻仍在役。
func reassignWorldChannelNode(svcCtx *svc.ServiceContext, zoneId uint32, sceneId uint64, oldNode, newNode, channelSetKey string,
	generation uint64) bool {
	return casReassignSceneNode(svcCtx, zoneId, sceneId, oldNode, newNode, channelSetKey, generation)
}

// luaReassignSceneNode 的返回值。
const (
	reassignOwnerChanged        = 0
	reassignApplied             = 1
	reassignChannelOutOfService = 2
	reassignStaleGeneration     = 3
)

// casReassignSceneNode 是 reassignSceneNode / reassignWorldChannelNode 的共同实现;channelSetKey 为空
// 表示不核对在役成员资格。
func casReassignSceneNode(svcCtx *svc.ServiceContext, zoneId uint32, sceneId uint64, oldNode, newNode, channelSetKey string,
	generation uint64) bool {
	if newNode == "" || newNode == oldNode {
		return false
	}
	if generation == 0 {
		// 代次从 1 起分配;0 只会是漏了分配,脚本也会按「不比高水位新」拒绝,这里先拦下并留日志。
		logx.Errorf("[reassign] zone=%d scene=%d: move %q -> %q has no placement generation; not applied",
			zoneId, sceneId, oldNode, newNode)
		return false
	}
	if oldNode != "" && reentryBarrierBlocks(svcCtx, zoneId, oldNode, barrierSiteReassign) {
		return false
	}
	// 每次调用一个新 token、一把自己的回执键:go-redis 内部重发带的是同一个,脚本据此认出重发(见 luaReassignSceneNode)。
	receiptKey := sceneReassignReceiptKey(zoneId, sceneId, uuid.NewString())
	keys := []string{
		sceneNodeKey(zoneId, sceneId),
		nodeScenesKey(zoneId, oldNode),
		nodeScenesKey(zoneId, newNode),
		nodeSceneCountKey(zoneId, oldNode),
		nodeSceneCountKey(zoneId, newNode),
		receiptKey,
		scenePlacementGenKey(zoneId, sceneId),
	}
	if channelSetKey != "" {
		keys = append(keys, channelSetKey)
	}
	res, err := svcCtx.Redis.Eval(luaReassignSceneNode, keys, oldNode, newNode, strconv.FormatUint(sceneId, 10),
		sceneClaimRecordTTLSeconds, strconv.FormatUint(generation, 10))
	if err != nil {
		// go-redis 的重发也都没拿到应答,脚本可能已经执行。用同一个 token 问清结局:落地了就按已改派返回,调用方照常
		// 做后续(不然 rebalance 会把带着玩家的老实体留在老节点上);没落地的话问的同时作废了它,以后也不会落地,
		// 按落空返回。问也出错才是结论未知,按落空返回(调用方怎么处理见 reassignSceneNode)。
		verdict, resolveErr := resolveCasReceipt(svcCtx, receiptKey)
		switch {
		case resolveErr != nil:
			logx.Errorf("[reassign] zone=%d scene=%d: CAS %q -> %q failed and its outcome could not be resolved, outcome unknown: %v / %v",
				zoneId, sceneId, oldNode, newNode, err, resolveErr)
		case verdict == casReceiptApplied:
			logx.Infof("[reassign] zone=%d scene=%d: CAS %q -> %q lost its reply; resolved as applied: %v",
				zoneId, sceneId, oldNode, newNode, err)
			return true
		default:
			// 用 Errorf:脚本自己报错(例如计数键不是整数,INCR 失败)也走到这里,不能降成 Info 埋掉。
			logx.Errorf("[reassign] zone=%d scene=%d: CAS %q -> %q failed; resolved as not applied (now fenced off): %v",
				zoneId, sceneId, oldNode, newNode, err)
		}
		return false
	}
	switch toInt64(res) {
	case reassignApplied:
		return true
	case reassignChannelOutOfService:
		logx.Infof("[reassign] zone=%d scene=%d: channel is no longer in service (%s); move %q -> %q not applied",
			zoneId, sceneId, channelSetKey, oldNode, newNode)
	case reassignStaleGeneration:
		logx.Infof("[reassign] zone=%d scene=%d: placement generation %d is stale (another writer moved or reclaimed it at a newer one); move %q -> %q not applied",
			zoneId, sceneId, generation, oldNode, newNode)
	default:
		logx.Infof("[reassign] zone=%d scene=%d: owner is no longer %q (another writer reassigned it first); move to %q not applied",
			zoneId, sceneId, oldNode, newNode)
	}
	return false
}

// GetAllWorldChannels returns all channel sceneIds for a confId in a zone.
func GetAllWorldChannels(ctx context.Context, svcCtx *svc.ServiceContext, confId uint64, zoneId uint32) ([]uint64, error) {
	channelSetKey := worldChannelsKey(zoneId, confId)
	members, err := svcCtx.Redis.Smembers(channelSetKey)
	if err != nil {
		return nil, err
	}
	ids := make([]uint64, 0, len(members))
	for _, m := range members {
		id, _ := strconv.ParseUint(m, 10, 64)
		if id > 0 {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// worldConfIds extracts base scene config IDs from the loaded World table.
// worldConfIdsOverride, when non-nil, replaces the World-table lookup.
// Same test-seam pattern as nodeDialer / nodeEndpointOverride: the World
// table is empty in unit tests, so anything that iterates world maps
// (autoscaler, orphan cleanup) would be a no-op without this.
// Production never sets it.
var worldConfIdsOverride []uint64

// SetWorldConfIdsForTest installs a fake World-table id list and returns a
// restore func. MUST be paired with t.Cleanup.
func SetWorldConfIdsForTest(ids []uint64) (restore func()) {
	prev := worldConfIdsOverride
	worldConfIdsOverride = ids
	return func() { worldConfIdsOverride = prev }
}

func worldConfIds() []uint64 {
	if worldConfIdsOverride != nil {
		return worldConfIdsOverride
	}
	rows := table.WorldTableManagerInstance.FindAll()
	ids := make([]uint64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, uint64(row.SceneId))
	}
	return ids
}

// IsWorldConf checks if a scene_conf_id is a world scene.
func IsWorldConf(confId uint64) bool {
	for _, row := range table.WorldTableManagerInstance.FindAll() {
		if uint64(row.SceneId) == confId {
			return true
		}
	}
	return false
}

// assignNodeByHash uses FNV-1a to consistently map a key to a node.
// Deterministic: same key + same node list -> same node.
func assignNodeByHash(key uint64, sortedNodes []string) string {
	h := fnv.New32a()
	h.Write([]byte(fmt.Sprintf("%d", key)))
	idx := int(h.Sum32()) % len(sortedNodes)
	return sortedNodes[idx]
}

// isNodeUnreachableError returns true if the error indicates the node process is
// not reachable (connection refused, unavailable). This identifies zombie nodes
// whose etcd lease hasn't expired yet but whose process is dead.
func isNodeUnreachableError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "Unavailable") ||
		strings.Contains(s, "connection refused") ||
		strings.Contains(s, "connectex") ||
		strings.Contains(s, "not found in etcd") ||
		// 锁内 CreateScene 加了 5s 时限后,黑洞节点(进程死、租约未过期)
		// 的失败形态从 Unavailable 变成超时 —— 同样按"不可达"处理,
		// 否则僵尸节点每轮都要白等一次超时。
		strings.Contains(s, "DeadlineExceeded") ||
		strings.Contains(s, "context deadline exceeded")
}

// markNodeUnreachable 把节点记入本轮的不可达集合,并从本轮的候选列表里拿掉,
// 让后续场景不再对它白等一次 RPC 超时;同时丢掉它的 gRPC 连接缓存(端点可能已陈旧,
// 下次用到时重新解析重拨,代价可忽略)。
//
// **刻意不碰 Redis 负载集。** IsNodeAlive 把「不在负载集」当作断言节点已死的唯一证据,
// 而再入屏障对没有 death_at 的节点一律放行;旧实现(markNodeDead)在一次 5s 超时后就
// ZREM,于是一个只是慢了的活节点会在负载上报把它加回来之前(最长一个 LoadReportInterval)
// 被 rebalance / 孤儿清理当成死节点,名下场景被改派或销毁。节点真死时,负载集由 etcd
// 注销路径(removeNodeFromRedis / 周期巡检)负责摘除,那条路径会先写 death_at;写不进时
// 推迟摘除(GO-6),本文件的改派同时要求节点已摘出负载集。
func markNodeUnreachable(zoneId uint32, nodeId string, unreachableNodes map[string]struct{}, liveNodes *[]string) {
	if _, already := unreachableNodes[nodeId]; already {
		return
	}
	unreachableNodes[nodeId] = struct{}{}

	// 从本轮候选列表里拿掉:后面给新频道挑节点时不再选它。
	filtered := (*liveNodes)[:0]
	for _, n := range *liveNodes {
		if n != nodeId {
			filtered = append(filtered, n)
		}
	}
	*liveNodes = filtered

	RemoveNodeConn(zoneId, nodeId)

	logx.Infof("[World] Node %s unreachable this round (zone %d); load set and scene ownership left untouched", nodeId, zoneId)
}
