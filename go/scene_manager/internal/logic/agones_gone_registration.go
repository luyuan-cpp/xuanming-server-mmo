package logic

import (
	"context"
	"errors"
	"time"

	"scene_manager/internal/agones"
	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
	"shared/safego"

	"github.com/zeromicro/go-zero/core/logx"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// 撤销已经不存在的 GameServer 上的场景节点登记(docs/design/cross-zone-scene-travel.md §11.10)。
//
// Agones 部署下 scene 进程是 GameServer(restartPolicy: Never):崩溃后换新 Pod、新 IP,§11.9 那种「同一 IP 上重新拉起的进程
// 撤销旧登记」不会发生。旧登记挂到租约过期(NodeTTLSeconds 180 秒)才消失,再加 20 秒再入屏障,它上面的玩家约 200 秒进不去。
// 这里由本 zone 的领导者拿编排器给出的事实作证据,提前撤销那份租约:
//
//   - 证据只认 API 明确的答复:本 zone 的 GameServer 列表是完整的(请求成功、没有续页、不为空、每一台都有 PodIP),
//     而且其中没有任何一台的 PodIP 等于登记的 IP。判不了的一轮什么都不改,已有的观察也不清零。
//   - 只撤见过的:这条登记的 IP 先在一份完整列表里出现过(它归 Agones 管),之后才谈得上「已不在」。
//     从没在列表里出现过的登记(本机进程、别的命名空间、刚注册还没轮到)一律不碰。
//   - 同一条登记(etcd 键、创建修订号、实例号、IP 都相同)要有两次相隔不少于 30 秒的「已不在」观察,中间没再出现
//     (battle-instance-loss-early-abort.md §4.3 的复核,同一个时长)。
//   - 撤销之前向 etcd 线性一致地读回这条登记:还在、还是观察到的那一条、挂着租约,才按读到的租约号撤销。
//     之后与租约到期完全相同:watch DELETE → death_at → 20 秒再入屏障 → 接管。
//
// 误撤一个活进程时,它下一次续约(1 秒一次)收到 TTL<=0,保留原身份重新注册,1~2 秒回来,远短于屏障;屏障期间
// 它的写被 owner_epoch 与存档写权行挡住,只丢不盖。重新注册之后是另一条登记,要先在列表里见过才可能再被撤。

const (
	// agonesGoneRegistrationScanInterval:每轮列一次本 zone 的 GameServer,一次 LIST 覆盖全 zone 的节点。
	agonesGoneRegistrationScanInterval = 10 * time.Second
	// agonesGoneRegistrationSettle:同一条登记两次「已不在」的观察至少相隔这么久才撤。
	agonesGoneRegistrationSettle = 30 * time.Second
	// agonesGoneRegistrationEtcdTimeout:读回与撤销各自的 etcd 调用期限。
	agonesGoneRegistrationEtcdTimeout = 2 * time.Second
)

// gameServerLister 是这里用到的 Agones 读接口(agones.Allocator 的一部分;生产是 *agones.K8sAllocator)。
type gameServerLister interface {
	ListGameServerRooms(ctx context.Context, namespace, zoneLabel string) ([]agones.GameServerRooms, error)
}

// registrationLeaseStore 是读回登记、撤销租约用到的 etcd 接口(生产是 *clientv3.Client)。
type registrationLeaseStore interface {
	Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)
	Revoke(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error)
}

// observedRegistration 是镜像里一条本 zone 的登记。整个值就是「同一条登记」的身份:键删了再建(重新注册)换创建修订号,
// 实例号或 IP 变了也算另一条。nodeID 只用于日志。
type observedRegistration struct {
	etcdKey        string
	createRevision int64
	nodeUUID       string
	podIP          string
	nodeID         string
}

// goneRegistrationRevoker 是领导者撤销循环的状态,只由循环自己的 goroutine 读写。
type goneRegistrationRevoker struct {
	lister    gameServerLister
	store     registrationLeaseStore
	namespace string
	now       func() time.Time
	// goneSince:按 zone,在完整列表里见过的登记 → 从哪一刻起连续「已不在」;零值 = 最近一次完整列表里它还在。
	// 不在表里 = 从没见过,不碰。
	goneSince map[uint32]map[observedRegistration]time.Time
	// lastEvidence:按 zone,上一轮列表的结论,只用来在结论变化时记一条日志。
	lastEvidence map[uint32]string
}

func newGoneRegistrationRevoker(lister gameServerLister, store registrationLeaseStore, namespace string) *goneRegistrationRevoker {
	return &goneRegistrationRevoker{
		lister:       lister,
		store:        store,
		namespace:    namespace,
		now:          time.Now,
		goneSince:    make(map[uint32]map[observedRegistration]time.Time),
		lastEvidence: make(map[uint32]string),
	}
}

// StartAgonesGoneRegistrationRevoker 起撤销循环,见文件头。Agones.RevokeGoneGameServerRegistrations 关着时直接返回。
// 只有本 zone 的领导者真正列 GameServer、撤销;不在任时清掉全部观察,接任之后从头观察。
func StartAgonesGoneRegistrationRevoker(ctx context.Context, svcCtx *svc.ServiceContext, lister gameServerLister) {
	if !svcCtx.Config.Agones.RevokeGoneGameServerRegistrations {
		logx.Info("[AgonesGoneRegistration] disabled (Agones.RevokeGoneGameServerRegistrations=false)")
		return
	}
	revoker := newGoneRegistrationRevoker(lister, svcCtx.Etcd, agonesNamespace(svcCtx))
	logx.Infof("[AgonesGoneRegistration] started: namespace=%s interval=%v settle=%v",
		revoker.namespace, agonesGoneRegistrationScanInterval, agonesGoneRegistrationSettle)
	safego.Loop(ctx, SafePointAgonesGoneRegistration, agonesGoneRegistrationScanInterval, func(ctx context.Context) {
		revoker.tick(ctx, orchestratedZones(svcCtx))
	})
}

// tick 是循环的一拍:不在任时清掉全部观察,在任时逐个 zone 跑一轮。
func (r *goneRegistrationRevoker) tick(ctx context.Context, zones []uint32) {
	if !isLeader() {
		r.forget()
		return
	}
	for _, zoneID := range zones {
		r.runRound(ctx, zoneID)
	}
}

// forget 清掉全部观察。哪一拍发现自己不在任就清:隔了一段不在任的时间,宁可等租约过期,也不接着用那之前的观察。
// 两拍之间丢了又拿回领导权、没赶上哪一拍不在任的,这里看不到,观察不清:观察本来就只在每一拍取,两拍之间谁在任
// 都不改变下一拍的列表答复,与一直在任时一样可靠(docs/design/cross-zone-scene-travel.md §11.10「水平扩展与领导权」)。
func (r *goneRegistrationRevoker) forget() {
	clear(r.goneSince)
	clear(r.lastEvidence)
}

// runRound 对一个 zone 跑一轮,见文件头。
func (r *goneRegistrationRevoker) runRound(ctx context.Context, zoneID uint32) {
	// 两个时刻夹住 API 作答的时刻:第一次「已不在」记作拿到答复之后,复核按发出请求之前算,
	// 两次答复之间的真实间隔一定不短于比出来的间隔。
	askedAt := r.now()
	servers, err := r.lister.ListGameServerRooms(ctx, r.namespace, agonesZoneLabel(zoneID))
	answeredBy := r.now()
	podIPs, evidence := gameServerPodIPs(servers, err)
	metrics.ObserveAgonesGameServerEvidence(zoneID, evidence)
	r.logEvidenceChange(zoneID, evidence, err)
	if evidence != metrics.AgonesGameServerEvidenceComplete {
		return
	}

	prev := r.goneSince[zoneID]
	// 只留镜像里还在的登记:删了、换了一条的不再跟踪。
	next := make(map[observedRegistration]time.Time, len(prev))
	for _, reg := range zoneRegistrationsWithPodIP(zoneID) {
		if _, onGameServer := podIPs[reg.podIP]; onGameServer {
			next[reg] = time.Time{}
			continue
		}
		since, seen := prev[reg]
		switch {
		case !seen:
			// 从没在完整列表里见过:不归 Agones 管,或者还没轮到,不碰。
		case since.IsZero():
			next[reg] = answeredBy
		case askedAt.Sub(since) < agonesGoneRegistrationSettle:
			next[reg] = since
		default:
			result := r.revokeIfStillRegistered(ctx, zoneID, reg)
			metrics.ObserveAgonesGoneRegistrationRevoke(zoneID, result)
			if result == metrics.AgonesGoneRegistrationError {
				// etcd 调用失败:观察照旧保留,下一轮重试。
				next[reg] = since
			}
		}
	}
	r.goneSince[zoneID] = next
}

// gameServerPodIPs 把一份 GameServer 列表变成 PodIP 集合,并判这份列表能不能当证据(取 metrics.AgonesGameServerEvidence*)。
//   - 请求失败,含分页没取完(ListGameServerRooms 按失败回):判不了。
//   - 列表为空:判不了。整个 Fleet 被删、命名空间或标签配错都长这样,不能当成「所有节点都不在」。
//   - 任何一台缺 PodIP:判不了。那一台的进程可能正是某条登记,看不到它的 IP 就说不出那条登记不在。
func gameServerPodIPs(servers []agones.GameServerRooms, err error) (map[string]struct{}, string) {
	if err != nil {
		return nil, metrics.AgonesGameServerEvidenceListFailed
	}
	if len(servers) == 0 {
		return nil, metrics.AgonesGameServerEvidenceEmpty
	}
	podIPs := make(map[string]struct{}, len(servers))
	for _, gs := range servers {
		if gs.PodIP == "" {
			return nil, metrics.AgonesGameServerEvidenceMissingPodIP
		}
		podIPs[gs.PodIP] = struct{}{}
	}
	return podIPs, metrics.AgonesGameServerEvidenceComplete
}

// zoneRegistrationsWithPodIP 取镜像里本 zone 的登记。IP 拿不准的跳过:说不清它在哪,就不撤。
func zoneRegistrationsWithPodIP(zoneID uint32) []observedRegistration {
	knownNodesMu.RLock()
	defer knownNodesMu.RUnlock()
	out := make([]observedRegistration, 0, len(knownNodes))
	for key, entry := range knownNodes {
		if entry.reg.ZoneId != zoneID {
			continue
		}
		podIP, ok := registrationPodIP(entry.reg)
		if !ok {
			continue
		}
		out = append(out, observedRegistration{
			etcdKey:        key,
			createRevision: entry.createRevision,
			nodeUUID:       entry.reg.NodeUuid,
			podIP:          podIP,
			nodeID:         entry.nodeID,
		})
	}
	return out
}

// registrationPodIP 取登记的 IP。K8s 里 RPC 与 gRPC 端点都是 POD_IP;两个都填了却不相同、或者都没填,就拿不准。
func registrationPodIP(reg sceneNodeRegistration) (string, bool) {
	rpcIP, grpcIP := reg.Endpoint.IP, reg.GrpcEndpoint.IP
	switch {
	case rpcIP == "":
		return grpcIP, grpcIP != ""
	case grpcIP == "" || grpcIP == rpcIP:
		return rpcIP, true
	default:
		return "", false
	}
}

// revokeIfStillRegistered 向 etcd 读回这条登记,还是观察到的那一条才撤销它的租约。回 metrics.AgonesGoneRegistration* 之一。
//
// 读回与撤销之间登记若换了一条(进程失租后重新注册),新的一条挂的是新租约;撤销读到的旧租约号只会回「租约不在」,伤不到它。
// 两个副本都以为自己是领导者时各撤一次也一样:后到的那次回「租约不在」。
func (r *goneRegistrationRevoker) revokeIfStillRegistered(ctx context.Context, zoneID uint32, reg observedRegistration) string {
	readCtx, cancel := context.WithTimeout(ctx, agonesGoneRegistrationEtcdTimeout)
	resp, err := r.store.Get(readCtx, reg.etcdKey)
	cancel()
	if err != nil {
		logx.Errorf("[AgonesGoneRegistration] Cannot read the registration back from etcd; not revoking this round: zone=%d node=%s key=%s err=%v",
			zoneID, reg.nodeID, reg.etcdKey, err)
		return metrics.AgonesGoneRegistrationError
	}
	if len(resp.Kvs) == 0 {
		return metrics.AgonesGoneRegistrationGone
	}
	kv := resp.Kvs[0]
	current, ok := parseNodeEntry(kv.Value)
	if !ok || !sameRegistration(reg, zoneID, current, kv.CreateRevision) {
		logx.Infof("[AgonesGoneRegistration] The registration read back is not the one observed gone; not revoking: zone=%d node=%s key=%s observed_uuid=%s observed_ip=%s",
			zoneID, reg.nodeID, reg.etcdKey, reg.nodeUUID, reg.podIP)
		return metrics.AgonesGoneRegistrationChanged
	}
	if kv.Lease == 0 {
		logx.Errorf("[AgonesGoneRegistration] The registration carries no lease; nothing to revoke: zone=%d node=%s key=%s",
			zoneID, reg.nodeID, reg.etcdKey)
		return metrics.AgonesGoneRegistrationNoLease
	}
	revokeCtx, cancel := context.WithTimeout(ctx, agonesGoneRegistrationEtcdTimeout)
	_, err = r.store.Revoke(revokeCtx, clientv3.LeaseID(kv.Lease))
	cancel()
	if errors.Is(err, rpctypes.ErrLeaseNotFound) {
		return metrics.AgonesGoneRegistrationGone
	}
	if err != nil {
		logx.Errorf("[AgonesGoneRegistration] Failed to revoke the lease; retrying next round: zone=%d node=%s key=%s lease=%x err=%v",
			zoneID, reg.nodeID, reg.etcdKey, kv.Lease, err)
		return metrics.AgonesGoneRegistrationError
	}
	logx.Infof("[AgonesGoneRegistration] Revoked the registration of a scene node whose GameServer is gone (its IP is on no GameServer in namespace %s in two complete listings at least %v apart); the dead node handling follows the deletion: zone=%d node=%s uuid=%s ip=%s key=%s lease=%x",
		r.namespace, agonesGoneRegistrationSettle, zoneID, reg.nodeID, reg.nodeUUID, reg.podIP, reg.etcdKey, kv.Lease)
	return metrics.AgonesGoneRegistrationRevoked
}

// sameRegistration:读回的登记与观察到的是同一条 —— 创建修订号、zone、实例号、IP 都对得上。
func sameRegistration(observed observedRegistration, zoneID uint32, current nodeEntry, createRevision int64) bool {
	podIP, ok := registrationPodIP(current.reg)
	return ok && podIP == observed.podIP &&
		createRevision == observed.createRevision &&
		current.reg.ZoneId == zoneID &&
		current.reg.NodeUuid == observed.nodeUUID
}

// logEvidenceChange 只在一个 zone 的列表结论变化时记一条,判不了的状态持续时不刷屏;持续多久看 agones_gameserver_evidence_total。
func (r *goneRegistrationRevoker) logEvidenceChange(zoneID uint32, evidence string, listErr error) {
	if r.lastEvidence[zoneID] == evidence {
		return
	}
	r.lastEvidence[zoneID] = evidence
	if evidence == metrics.AgonesGameServerEvidenceComplete {
		logx.Infof("[AgonesGoneRegistration] GameServer list is usable as evidence: zone=%d namespace=%s", zoneID, r.namespace)
		return
	}
	logx.Errorf("[AgonesGoneRegistration] GameServer list is not usable as evidence; registrations of crashed scene nodes wait for their lease to expire: zone=%d namespace=%s result=%s err=%v",
		zoneID, r.namespace, evidence, listErr)
}
