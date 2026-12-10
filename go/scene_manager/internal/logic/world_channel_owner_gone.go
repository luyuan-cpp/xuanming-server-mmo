package logic

import (
	"context"
	"errors"
	"fmt"

	"scene_manager/internal/svc"

	"github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/logx"
)

// 把世界频道按「属主已死」处理之前的 etcd 复核
// (docs/design/cross-zone-scene-travel.md §11.7,2026-12-05,第二轮审计第 5 轮 partition-core 的后续)。
//
// 问题:按「属主已死」处理一个世界频道的地方有五处,判死的依据都是负载集里没有它(init 另看本副本的镜像)。
// 前四处把频道搬到别的节点,第五处不等人走光就把频道拆掉:
//   - init 的死节点改派(moveWorldChannelOffDeadNode,任意副本,zone 锁内);
//   - rebalance 的 node_gone 迁移(RebalanceWorldChannelsForZone,只在领导者上);
//   - 进场时的懒改派(lazyReassignStaleWorldChannel,任意副本);
//   - EnterScene 指定场景时的死节点自愈(reassignSceneOffDeadNode,任意副本);
//   - 缩容排空的死属主收尾(drainOrDestroyChannel,只在领导者上):不发 DestroyScene、不等人数归零,直接删映射与成员集合。
//
// 负载集不是独立的证据。成员只由领导者按它自己的注册表镜像增删(load_refresh.go 的 ZADD、removeNodeFromRedis 的摘除),
// 是 etcd 注册的派生物。领导者的镜像停住时(够不着 etcd;选主锁在 Redis 上,它照样是领导者),一个失租后按原
// node_id 重新注册的节点会一直留在负载集之外:它活着、在册、频道上有玩家,再入屏障一过,
//   - 前四处会把它的频道在别的节点上再建一份并改走归属:同一个频道两个节点各有一份活实体,老节点上的玩家与
//     新进来的玩家互相不可见,路由与 PlayerLocation 也对不上;
//   - 第五处会把一个还有人的排空频道的 Redis 状态删光:节点从没收到 DestroyScene,上面的玩家被留在一个没有映射、
//     也没有任何路径来拆的实体里。
//
// 这不动存档写权(那由 owner_epoch 与写权行管),是拓扑与玩法上的损坏。
//
// 修法与玩家位置的判死接管(own_zone_gone_recheck.go)同一口径:负载集、镜像、屏障只用来预筛,动手之前必须对
// etcd 做一次线性一致读:
//   - 不在册:证据成立,照常搬(或收尾);
//   - 还在册:负载集滞后,不动,并请 load reporter 重同步(本副本是领导者时负载集随之补回来);
//   - 读不到:拿不到证据,不动。
//
// 不动就是一个字节不改:不占名额、不分配代次、不发 CreateScene,归属原样;排空中的频道留在排空集合。频道在领导者的
// 视图恢复之前既不可路由(负载集里没有属主)也不搬走,进这个频道的请求得到「暂无可用频道 / 没有可用节点」,由上游
// 重试或回落默认大世界;这是有意的取舍(宁可暂时进不去,不要一个频道裂成两份),与 init 路径原有的「仍在 etcd
// 注册表里就不改派」相同。视图恢复后,排空中的频道按活属主那一支继续(发 DestroyScene、等人走光再收尾)。
//
// 同号新进程顶上来(老进程真死了、新进程用同一个 node_id 注册)时这个 node_id 也在册:同样不动。频道本来就该留在
// 这个 node_id 上,领导者把它加回负载集之后,init 对属主的 CreateScene 会在新进程上补建实体。
//
// 读的位置:排在负载集与再入屏障之后,屏障没过的请求走不到这里,节点刚消失的那几十秒不给 etcd 加读。
// 读与归属 CAS(或拆除认领)之间仍隔着几步(占名额、一次 CreateScene),节点恰在这段时间重新注册的窗口没有关死
// (CAS 只比属主与屏障);它比原来「领导者镜像停多久就错多久」窄得多,见设计文档的残留项。
//
// 没有接这道复核的判活点:拆除副本 / 孤儿频道 / 建场景回滚时「属主不在负载集就不发 DestroyScene」
// (instance_lifecycle.go、orphan_cleanup.go、createscenelogic.go),以及 rebalance 迁走之后拆老实体(world_rebalance.go)。
// 那里拆不拆由别的依据定(空闲、显式销毁、图已下架、建场景失败),判活只决定要不要对一个多半已死的节点白等一次拨号。
// 误判的后果是活节点上留下一份没有映射的实体,不产生第二份归属。它由 C++ 场景节点的归属对账收掉
// (docs/design/scene-node-ownership-reconcile.md):连续两次读到「映射不存在 / 已是别的节点」就走与 DestroyScene
// 相同的排空,住户先存盘再改派,约 20 秒内开始(刚建不满 60 秒的实体等满 60 秒)。
// 根因是领导者的视图停住而它仍在任,§11.7 的后续项已在 §11.8 做掉(读不到本 zone 注册表的副本让位)。

// worldChannelOwnerGoneConfirmedByEtcd 在负载集已判 (zoneID, nodeID) 不在、再入屏障也已过之后调用:只有 etcd 此刻
// 确实没有这个 node_id 的注册才返回 true,调用方才能把它名下的世界频道按「属主已死」处理(搬走,或排空收尾直接拆)。
func worldChannelOwnerGoneConfirmedByEtcd(ctx context.Context, svcCtx *svc.ServiceContext, zoneID uint32, nodeID string) bool {
	if !ownsControlZone(svcCtx, zoneID) {
		// 防御:调用方读写的都是本 zone 的控制域键(orchestrated_zones.go),别的 zone 走不到这里。
		// 真走到了也只读得到本 zone 的注册表,不能拿它给别的 zone 的节点作证。
		logx.Errorf("[World] Refusing to treat a node of another zone as a dead world-channel owner: zone=%d node=%s own_zone=%d",
			zoneID, nodeID, svcCtx.Config.ZoneId)
		return false
	}
	return nodeGoneConfirmedByEtcd(ctx, svcCtx, nodeID, nodeGoneForChannelOwner)
}

// channelOwnerGoneRound 是一轮世界频道编排(一次 init、一次 rebalance、一拍排空收尾,或一次进场请求的懒改派)
// 里对老属主的 etcd 复核。
//
// 一轮里同一个死节点名下可能有几十个频道。「不放行」的结论(还在册、读不到)本轮记住:再问一次多半还是同一个
// 答案,而每问一次最多等 freshRegistryReadTimeout,init 又跑在 zone 锁里,进场请求还要赶调用方的期限。
// 记住之后一个节点一轮最多白等一次。
// 「不在册」不记:它是破坏性一侧的证据,每次动手各读各的,读到动手之间的窗口不因为这一轮做得久而变宽。
// 只在一个 goroutine 里用,不加锁。
type channelOwnerGoneRound struct {
	svcCtx *svc.ServiceContext
	zoneID uint32
	// withheld:本轮复核没放行的节点。
	withheld map[string]struct{}
}

func newChannelOwnerGoneRound(svcCtx *svc.ServiceContext, zoneID uint32) *channelOwnerGoneRound {
	return &channelOwnerGoneRound{svcCtx: svcCtx, zoneID: zoneID, withheld: make(map[string]struct{})}
}

// confirmed 报告 nodeID 此刻是不是确实不在 etcd 注册表里(可以把它名下的频道按「属主已死」处理)。
func (r *channelOwnerGoneRound) confirmed(ctx context.Context, nodeID string) bool {
	if _, known := r.withheld[nodeID]; known {
		return false
	}
	if worldChannelOwnerGoneConfirmedByEtcd(ctx, r.svcCtx, r.zoneID, nodeID) {
		return true
	}
	r.withheld[nodeID] = struct{}{}
	return false
}

// nodeGoneMoveConfirmed 在 rebalance 执行一条迁移之前复核它的前提。只管 node_gone:这个理由同时覆盖两种老节点,
// 要分开处理。
//   - 还在负载集里:活着、只是不再托主世界(角色改了),规划器只在频道没人时才排它。这是从活节点上的普通迁出,
//     不涉及判死,放行;
//   - 不在负载集里:按已死搬。搬之前要 etcd 确认它确实不在册;
//   - 负载集读不到:分不清是哪一种,这一条本轮不搬。
//
// 放在执行阶段而不是规划阶段:复核离改归属越近越好,规划结果(待迁数量)也照常发布,
// 卡在「在册但不在负载集」上的频道在看板上看得见。
func nodeGoneMoveConfirmed(ctx context.Context, svcCtx *svc.ServiceContext, zoneID uint32, move channelMigration,
	ownerGone *channelOwnerGoneRound) bool {
	if move.Reason != reasonNodeGone || move.OldNode == "" {
		return true
	}
	_, err := svcCtx.Redis.Zscore(nodeLoadKey(zoneID), move.OldNode)
	if err == nil {
		return true
	}
	if !errors.Is(err, redis.Nil) {
		noteReadUnknown(zoneID, readUnknownSiteRebalancePlan,
			fmt.Sprintf("load-set membership of node %s before moving scene %d off it", move.OldNode, move.SceneId), err)
		return false
	}
	return ownerGone.confirmed(ctx, move.OldNode)
}
