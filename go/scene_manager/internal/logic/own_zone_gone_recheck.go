package logic

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"

	"github.com/zeromicro/go-zero/core/logx"
)

// 本 zone 判死接管 / 判整区下线放行之前的 etcd 复核
// (docs/design/cross-zone-scene-travel.md §11.6,2026-12-04,第二轮审计第 5 轮 partition-core#1)。
//
// 问题:本 zone 的 playerLocationOwnerDead / playerLocationOwnerGone 原来只看本副本的注册表镜像(knownNodes)。
// 「它不在镜像里」只说明本副本最后一次看到它时它不在。watch DELETE 把节点摘出镜像之后,只要镜像停住,
// 它重新注册的 PUT 本副本就看不到;镜像会停住的情形有两种:
//   - 本副本够不着 etcd:watch 断开,fullSync 每次读至多等 2 秒(zoneRegistryReadTimeout)、失败后隔 3 秒再试,
//     读不到就一直不换镜像(load_reporter.go StartLoadReporter);
//   - fullSync 被存活集闸门压住(node_view_gate.go):压住期间不换镜像,最长 60 秒,空快照时一直压。
//
// C++ 节点失租后几秒内就按原 node_id、原 UUID 重新注册(ReRegisterExistingNode)。身份一确认,它不再续持有者存活租约
// (至多再留 15 秒),也不再每 5 秒补存。镜像停住超过再入屏障(默认 20 秒)时,原判定会把一个在册、正在服务玩家的节点
// 判死:位置记录被当作无持有者,铸出新代次,玩家被派到别的节点,老节点上次提交之后的进度被存档写权行拒掉(只丢不盖)。
// 别的副本纠正不了它:选主锁在 Redis 上,够不着 etcd 的副本照样是领导者,负载集与 death_at 只有领导者写。
// (2026-12-05 起读不到注册表超过 10 秒的副本让位,见 leader_candidacy.go 与 §11.8;让位之前那十几秒、以及镜像被闸门
// 压住而 etcd 读得到的情形,仍靠这里的复核。)
//
// 修法:镜像只用来预筛,死亡的正面证据必须是放行那一刻对 etcd 的线性一致读。与 GO-3 顶替判定(owner_replaced.go)、
// 判死释放(dead_holder_release.go)、死节点收尾(reentry_barrier.go R1-I7)、别的 zone 的判定(foreign_zone_registry.go)
// 同一口径,本 zone 的判死接管是最后一处只看镜像的。三种结果:
//   - 不在册:证据成立,放行;
//   - 还在册:镜像滞后,不放行,并请 load reporter 尽快重同步;
//   - 读不到(etcd 不可达、超时、注册内容解析不了):拿不到证据,不放行。
//
// 后两种调用方都按「持有者还在」处理:位置记录与 owner_epoch 一个字节不动,请求照旧被 18 暂拒,上游重试。
// 代价是 etcd 不可用期间真死的节点也接管不了,名下玩家要等 etcd 恢复;这与上面四处的取舍相同。
//
// 读的次数:只在镜像、本副本观察屏障、负载集、death_at 都已放行之后才读,屏障没过的请求走不到这里。节点真崩溃时
// 名下几千名玩家一起回来,这些复核按 registryRecheck 的规则合并成一轮一轮的读,etcd 读次数与人数无关。

// ownZoneRecheckNoticeInterval 是同一个对象(一个节点,或整个 zone)的日志与重同步请求的最短间隔。
// 崩溃节点名下的玩家一起重试时不刷屏;重同步被存活集闸门压住的那段时间里,也不会每个请求都去踢一次 load reporter。
const ownZoneRecheckNoticeInterval = 30 * time.Second

// ownZoneRecheckNoticeLimit 只为给限频表的内存封顶:每个被复核过的节点一条,正常远到不了。
const ownZoneRecheckNoticeLimit = 4096

// ownZoneRegistryRecheck 合并对本 zone 注册表的复核读。一个进程只编排一个 zone(orchestrated_zones.go),全进程一份。
var ownZoneRegistryRecheck registryRecheck[[]nodeEntry]

// ownZoneRecheckNotices 记每个对象上一次打日志 / 请求重同步的时刻,键见 allowOwnZoneRecheckNotice 的调用方。
var ownZoneRecheckNotices = struct {
	mu   sync.Mutex
	last map[string]time.Time
}{last: make(map[string]time.Time)}

// allowOwnZoneRecheckNotice 报告 key 这个对象现在能不能再打一条日志(或再请一次重同步)。墙钟回拨按「可以」处理。
func allowOwnZoneRecheckNotice(key string) bool {
	now := time.Now()
	ownZoneRecheckNotices.mu.Lock()
	defer ownZoneRecheckNotices.mu.Unlock()
	if at, ok := ownZoneRecheckNotices.last[key]; ok {
		if elapsed := now.Sub(at); elapsed >= 0 && elapsed < ownZoneRecheckNoticeInterval {
			return false
		}
	}
	if len(ownZoneRecheckNotices.last) >= ownZoneRecheckNoticeLimit {
		ownZoneRecheckNotices.last = make(map[string]time.Time)
	}
	ownZoneRecheckNotices.last[key] = now
	return true
}

// freshOwnZoneRegistry 返回 etcd 里此刻本 zone 在册的场景节点(线性一致读;同一时刻的调用合并成一轮,见 owner_replaced.go)。
// 任何一条注册拿不准都整体报错(fetchZoneRegistry):漏看一条在册的节点,就会把活的持有者判成已消失。
func freshOwnZoneRegistry(ctx context.Context, svcCtx *svc.ServiceContext) ([]nodeEntry, error) {
	zoneID := svcCtx.Config.ZoneId
	if zoneRegistryFetchOverride != nil {
		return zoneRegistryFetchOverride(ctx, zoneID)
	}
	if svcCtx.Etcd == nil {
		return nil, errors.New("etcd client not configured")
	}
	return ownZoneRegistryRecheck.await(ctx, func(readCtx context.Context) ([]nodeEntry, error) {
		return fetchZoneRegistry(readCtx, svcCtx, zoneID)
	})
}

// nodeGoneRecheckUse 说明一次「本 zone 的这个 node_id 还在不在册」的复核是替哪一种接管做的。判定是同一个
// (nodeGoneConfirmedByEtcd),不同的只有指标的 scope 标签和日志里的两处说明。
type nodeGoneRecheckUse struct {
	// scope:own_zone_gone_recheck_total 的 scope 标签(metrics.OwnZoneGoneRecheckScope* 常量),
	// 同时把两种用途的日志限频键分开。
	scope string
	// staleView:日志里「哪一份视图说它没了」。etcd 说它在册,所以滞后的是这份视图。
	staleView string
	// withheld:日志里「因此没有做的事」。
	withheld string
}

var (
	// nodeGoneForPlayerTakeover:玩家位置的判死接管(playerLocationOwnerDead),预筛是本副本的注册表镜像。
	nodeGoneForPlayerTakeover = nodeGoneRecheckUse{
		scope:     metrics.OwnZoneGoneRecheckScopeNode,
		staleView: "the registry mirror of this replica",
		withheld:  "taking over its players",
	}
	// nodeGoneForChannelOwner:把世界频道按「属主已死」处理(改派到别的节点,或排空收尾时不等人走光直接拆;
	// world_channel_owner_gone.go),预筛是负载集。
	nodeGoneForChannelOwner = nodeGoneRecheckUse{
		scope:     metrics.OwnZoneGoneRecheckScopeChannelOwner,
		staleView: "the load set of the zone",
		withheld:  "moving or tearing down its world channels",
	}
)

// nodeGoneConfirmedByEtcd 报告 etcd 此刻是不是确实没有 (本 zone, nodeID) 的注册。只有「不在册」返回 true;
// 还在册(预筛用的那份视图滞后)与读不到都返回 false,调用方一律按「节点还在」处理、一个字节不改。
// 还在册时顺带请 load reporter 重同步:本副本是领导者的话,负载集随之补回来。
func nodeGoneConfirmedByEtcd(ctx context.Context, svcCtx *svc.ServiceContext, nodeID string, use nodeGoneRecheckUse) bool {
	zoneID := svcCtx.Config.ZoneId
	noticeKey := use.scope + "/" + nodeGoneObservedKey(zoneID, nodeID)
	entries, err := freshOwnZoneRegistry(ctx, svcCtx)
	if err != nil {
		metrics.ObserveOwnZoneGoneRecheck(zoneID, use.scope, metrics.OwnZoneGoneRecheckError)
		if allowOwnZoneRecheckNotice("unverified/" + noticeKey) {
			logx.Errorf("[OwnZoneRecheck] Cannot re-check the node registration in etcd; not %s (fail-closed): zone=%d node=%s err=%v",
				use.withheld, zoneID, nodeID, err)
		}
		return false
	}
	for _, entry := range entries {
		if entry.nodeID != nodeID {
			continue
		}
		metrics.ObserveOwnZoneGoneRecheck(zoneID, use.scope, metrics.OwnZoneGoneRecheckPresent)
		if allowOwnZoneRecheckNotice("stale/" + noticeKey) {
			logx.Errorf("[OwnZoneRecheck] Stale liveness view: etcd shows the node registered while %s has dropped it; not %s, requesting a full resync: zone=%d node=%s instance=%s",
				use.staleView, use.withheld, zoneID, nodeID, entry.reg.NodeUuid)
			RequestLoadReporterResync()
		}
		return false
	}
	metrics.ObserveOwnZoneGoneRecheck(zoneID, use.scope, metrics.OwnZoneGoneRecheckAbsent)
	return true
}

// ownZoneNodeGoneConfirmedByEtcd 在本副本镜像已判 (本 zone, nodeID) 不在册、屏障也已过之后调用:只有 etcd 此刻确实
// 没有这个 node_id 的注册才返回 true。
// 同号新进程顶上来时这个 node_id 在册,返回 false;镜像重同步之后由 GO-3(playerLocationOwnerReplaced)按实例判。
func ownZoneNodeGoneConfirmedByEtcd(ctx context.Context, svcCtx *svc.ServiceContext, nodeID string) bool {
	return nodeGoneConfirmedByEtcd(ctx, svcCtx, nodeID, nodeGoneForPlayerTakeover)
}

// ownZoneEmptyConfirmedByEtcd 在本副本镜像已判本 zone 一个场景节点都没有之后调用:只有 etcd 此刻确实没有本 zone 的
// 任何注册才返回 true(整 zone 下线的正面证据,playerLocationOwnerGone)。
func ownZoneEmptyConfirmedByEtcd(ctx context.Context, svcCtx *svc.ServiceContext) bool {
	zoneID := svcCtx.Config.ZoneId
	zoneKey := strconv.FormatUint(uint64(zoneID), 10)
	entries, err := freshOwnZoneRegistry(ctx, svcCtx)
	if err != nil {
		metrics.ObserveOwnZoneGoneRecheck(zoneID, metrics.OwnZoneGoneRecheckScopeZone, metrics.OwnZoneGoneRecheckError)
		if allowOwnZoneRecheckNotice("unverified/" + zoneKey) {
			logx.Errorf("[OwnZoneRecheck] Cannot re-check the zone registry in etcd; locations in the zone stay as they are (fail-closed): zone=%d err=%v",
				zoneID, err)
		}
		return false
	}
	if len(entries) > 0 {
		metrics.ObserveOwnZoneGoneRecheck(zoneID, metrics.OwnZoneGoneRecheckScopeZone, metrics.OwnZoneGoneRecheckPresent)
		if allowOwnZoneRecheckNotice("stale/" + zoneKey) {
			logx.Errorf("[OwnZoneRecheck] Registry mirror of this replica is stale: etcd shows %d scene node(s) registered in the zone while the mirror is empty; not treating its locations as stale, requesting a full resync: zone=%d",
				len(entries), zoneID)
			RequestLoadReporterResync()
		}
		return false
	}
	metrics.ObserveOwnZoneGoneRecheck(zoneID, metrics.OwnZoneGoneRecheckScopeZone, metrics.OwnZoneGoneRecheckAbsent)
	return true
}
