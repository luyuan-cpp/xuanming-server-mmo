package logic

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"proto/scene_manager"
	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
	"shared/handofffence"

	goredis "github.com/redis/go-redis/v9"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// ---------------------------------------------------------------------------
// GO-3:同号新进程顶替后的持有者判定(cross-zone-scene-travel.md §13.10)
//
// location 只记 node_id。C++ 分配 node_id 时从 1 往上取最小空号(node_allocator.cpp),所以 scene 进程崩溃、
// 租约到期后重启,几乎总会拿回原来的号。此时 location 指向的 (zone,node) 仍在册,playerLocationOwnerDead
// 不成立;落点又是同物理节点,不铸新 epoch。新进程按原 E 登记交接资格,而旧进程以同一个 E 盖过章,
// kRegisterFenceLua 对「同 E、不同实例」一律拒绝(防止两个进程同持一代),新进程永远进不了这名玩家;
// LeaveScene 也拿不到释放证据,等待预算不授权删除。结果是崩溃节点上的玩家被永久挡在门外。
//
// 判据用持有进程**自己盖的章**:交接资格(handoff hash 的 handoff_fence)里的 SceneInstance 是登记成功、
// 真正开始持有这名玩家的那个进程的启动 UUID(role_admission_system.cpp ReadLocalNode = NodeInfo.node_uuid)。
// 它回答「此刻谁持有」,不回答「路由当时想派给谁」—— 后者就是旧方案 R1 的毛病:滞留的路由事件
// 投给了同号新进程,按路由时的实例号判定会冤枉一个健康的持有者。这里没有这个问题:新进程若真的
// 登记成功,章就是它自己的,与在册实例一致,不判顶替。
//
// 放行与 §11.5 的「属主进程已从注册表消失」是同一个例外,只是把「进程」从 node_id 精确到实例:
//   - 持有实例在 etcd 注册表里**正面**消失:先看本副本镜像,再向 etcd 做一次线性一致读复核
//     (镜像可能滞后,滞后的方向恰好会让刚注册的持有者「看起来不在」);读不到 etcd 一律不放行;
//   - 再入屏障从本副本手里「持有实例此前已不在册」的最早证据起算,下面两种取早的:
//       a. 本副本观察到它消失的时刻(watch 删除 / 换实例时登记),与 playerLocationOwnerDead 的 nodeGoneObservedAt 同一口径;
//       b. location 那个节点号的现任实例在本副本镜像里连续在册的起点(nodeEntry.registeredSince)。现任实例占到这个号,
//          说明持有实例的占位键在那之前已经删掉;C++ 失租重注册只认领原号(etcd_service.cpp 重注册不重新选号),
//          号被占就冲突关停,持有实例此后不会以任何号回来。所以 b 不早于真实消失时刻,方向与 a 一样安全。
//          这一条的前提是「现任实例从那个起点起一直占着这个号」,而镜像会停住(own_zone_gone_recheck.go 文件头):
//          停住期间这个号可以已经换过一轮,镜像里的「现任」其实是持有实例的前任,它的在册起点早于持有实例的消失。
//          所以拿 b 放行之前还要向 etcd 线性一致读证实镜像里那一条注册仍在册、还是同一次存在
//          (incumbentRegistrationUnchanged);证实不了就当没有 b,只按 a 判。
//     两种都没有(别的 zone、镜像没有起点)时,以本次复核为首次观察。只有 a 的时候,与 scene 一起重启的
//     scene_manager 看不到旧实例消失,玩家第一次进场景才开始计屏障,整服重启后每名玩家都要被 17 挡一个屏障
//     (2026-12-09 本地日志,cross-zone-scene-travel.md §13.11);
//   - 放行后按无持有者落点,一定铸造新 epoch:旧实例若其实还活着,它手里的 E 之后每一次存盘都被
//     owner CAS 拒绝,交接标记也因资格已被新持有者轮换而写不出去 —— 只丢它未落盘的进度,不会旧盖新。
// ---------------------------------------------------------------------------

// freshRegistryReadTimeout:etcd 复核的时限,同时用于一轮读本身与调用者的等待。EnterScene 的服务端超时预算
// (scene_manager_service.yaml 文件头)只给 Redis 留了 1500ms 余量,复核必须远小于它;超时按「复核不了」回可重试的 17。
const freshRegistryReadTimeout = 500 * time.Millisecond

// instanceGoneRetention:实例消失记录的保留期。实例 UUID 每次进程启动新生成、不会被别的进程复用,记录规模等于
// 这段时间里死掉的 scene 进程数,所以可以远长于 location 的寿命。不复用 death_at 的 10 分钟:记录被清掉后,
// 名下还留着 location 的长尾玩家会被重新压一个屏障(屏障对早已停笔的进程没有任何安全收益)。
const instanceGoneRetention = 24 * time.Hour

// replacedLogInterval:同一个持有实例的「复核失败 / 屏障起算」日志的最短间隔,崩溃节点上的几千名玩家
// 一起重试时不刷屏。被抑制的条数在下一条日志里带出。
const replacedLogInterval = 30 * time.Second

// sceneNodeAllocationPrefix 是 C++ scene 节点号占位键的前缀(etcd_manager.cpp MakeNodeAllocationPrefix):
// SceneNodeService.rpc/allocated/node_type/<T>/node_id/<N>,值是该进程的 node_uuid 原文(不是 JSON)。
// 占位键与服务注册键挂同一个租约、同生同灭,每个活进程恰有一条;失租重注册(ReRegisterExistingNode)保留同值。
// 所以「占位键里有这个 UUID」就是「这个进程的租约还活着」的正面证据,而且每条只有几十字节。
const sceneNodeAllocationPrefix = sceneNodePrefix + "allocated/"

// instanceGoneObservedAt:本副本观察到某个 scene 进程实例从注册表消失的时刻,键是实例 UUID。
// 与 nodeGoneObservedAt 同理只在进程内:每个副本各自从自己看到的那一刻起算屏障。
var (
	instanceGoneObservedMu sync.Mutex
	instanceGoneObservedAt = make(map[string]time.Time)
)

// freshRegistryInstancesOverride 非空时替代 etcd 复核,只供单测注入(返回在册实例 → 它占的节点号)。
var freshRegistryInstancesOverride func(ctx context.Context) (map[string]string, error)

// noteInstanceGoneFromRegistry 记下本副本观察到实例消失的时刻。覆盖写:实例失租后可能以同一 UUID 重注册
// (ReRegisterExistingNode 保留身份),之后再消失时屏障从最近一次起算。顺手清掉过期记录。
func noteInstanceGoneFromRegistry(instance string) {
	if instance == "" {
		return
	}
	now := time.Now()
	instanceGoneObservedMu.Lock()
	defer instanceGoneObservedMu.Unlock()
	for key, at := range instanceGoneObservedAt {
		if now.Sub(at) > instanceGoneRetention {
			delete(instanceGoneObservedAt, key)
		}
	}
	instanceGoneObservedAt[instance] = now
}

// forgetInstanceGoneObservation:实例重新在册,作废它旧的消失记录。之后再消失时由 watch DELETE / 差集重新起算;
// 漏掉的话以复核为首次观察,屏障只会更晚,方向安全。不清的话,漏掉一次「重注册 + 再消失」会拿陈旧时刻提前放行。
func forgetInstanceGoneObservation(instance string) {
	if instance == "" {
		return
	}
	instanceGoneObservedMu.Lock()
	delete(instanceGoneObservedAt, instance)
	instanceGoneObservedMu.Unlock()
}

// reconcileInstanceGoneObservationsAfterResync 在 fullSync 换上新镜像之后调用:在册的实例作废记录;
// 仍不在册的已记录实例一律改记为此刻 —— 镜像断档期间可能发生过「回来又消失」,保守地后推一个屏障。
func reconcileInstanceGoneObservationsAfterResync(registered map[string]struct{}) {
	now := time.Now()
	instanceGoneObservedMu.Lock()
	defer instanceGoneObservedMu.Unlock()
	for instance := range instanceGoneObservedAt {
		if _, ok := registered[instance]; ok {
			delete(instanceGoneObservedAt, instance)
		} else {
			instanceGoneObservedAt[instance] = now
		}
	}
}

func instanceGoneObservedSince(instance string) (time.Time, bool) {
	instanceGoneObservedMu.Lock()
	defer instanceGoneObservedMu.Unlock()
	at, ok := instanceGoneObservedAt[instance]
	return at, ok
}

// noteInstanceRetiredIfGone:某个注册条目不再代表 gone 的实例时调用(watch DELETE、同一个键换了实例)。
// 实例已没有任何键在册才登记。调用前 knownNodes 必须已经反映这次变更。
func noteInstanceRetiredIfGone(gone nodeEntry) {
	if gone.reg.NodeUuid == "" || knownInstanceRegistered(gone.reg.NodeUuid) {
		return
	}
	noteInstanceGoneFromRegistry(gone.reg.NodeUuid)
}

// knownInstanceRegistered:本副本镜像里是否有任何键登记着这个实例(不论 zone / node_id)。
func knownInstanceRegistered(instance string) bool {
	knownNodesMu.RLock()
	defer knownNodesMu.RUnlock()
	for _, entry := range knownNodes {
		if entry.reg.NodeUuid == instance {
			return true
		}
	}
	return false
}

// knownNodeRegistration 返回本副本镜像里 (zone,node) 唯一一条注册。没有注册(走 playerLocationOwnerDead)、身份歧义、
// 或注册不带 UUID(旧版本)时返回 false。
func knownNodeRegistration(zoneID uint32, nodeID string) (nodeEntry, bool) {
	knownNodesMu.RLock()
	defer knownNodesMu.RUnlock()
	var found nodeEntry
	matches := 0
	for _, entry := range knownNodes {
		if entry.reg.ZoneId == zoneID && entry.nodeID == nodeID {
			found = entry
			matches++
		}
	}
	return found, matches == 1 && found.reg.NodeUuid != ""
}

// knownNodeRegisteredInstance 返回 knownNodeRegistration 那条注册的实例 UUID,以及它在本副本连续在册的起点
// (nodeEntry.registeredSince,没有时为零值)。
func knownNodeRegisteredInstance(zoneID uint32, nodeID string) (string, time.Time, bool) {
	entry, ok := knownNodeRegistration(zoneID, nodeID)
	return entry.reg.NodeUuid, entry.registeredSince, ok
}

// registrationSeenSince 给即将写进镜像的一条注册定 registeredSince:旧镜像里同一个键是同一个 createRevision、同一个实例时
// 沿用旧起点,否则从 now 起算。createRevision 相同说明这个键在 etcd 里没断过(键删了再建会换修订号),中间即使 watch
// 断档、重同步,它仍是同一段连续在册;认不出(修订号为 0、换了实例)一律重新起算,起点只会更晚。
// 调用方都在 LoadReporter 的 goroutine 上(镜像唯一的写者),这里读到的就是写入前的旧镜像。
func registrationSeenSince(key string, entry nodeEntry, now time.Time) time.Time {
	knownNodesMu.RLock()
	prev, ok := knownNodes[key]
	knownNodesMu.RUnlock()
	if ok && entry.createRevision != 0 && prev.createRevision == entry.createRevision &&
		prev.reg.NodeUuid == entry.reg.NodeUuid && !prev.registeredSince.IsZero() {
		return prev.registeredSince
	}
	return now
}

// incumbentRegistrationUnchanged 向 etcd 线性一致读证实:镜像里的这一条注册(incumbent)此刻仍在册,而且还是同一次存在
// (同一个节点号、同一个实例、同一个 createRevision)。这是证据 b 放行前的复核,理由见本文件开头;读的是本 zone 的注册表,
// 与本 zone 判死接管共用一份合并读(own_zone_gone_recheck.go freshOwnZoneRegistry)。
//
// 为什么这样就够:createRevision 没变,说明这个注册键从镜像第一次看到它起没删过,它挂的租约一直活着;占位键与它挂同一个
// 租约、先于它写入(etcd_manager.cpp RegisterNodeService 两段式),所以这个节点号从那时起一直被现任实例占着,持有实例
// 只可能在那之前就让出了号。对不上(键没了、换了实例、删了再建、同号两条)或镜像条目没有修订号时返回 false;读不到返回错误。
func incumbentRegistrationUnchanged(ctx context.Context, svcCtx *svc.ServiceContext, incumbent nodeEntry) (bool, error) {
	if incumbent.createRevision == 0 {
		return false, nil
	}
	entries, err := freshOwnZoneRegistry(ctx, svcCtx)
	if err != nil {
		return false, err
	}
	matches, unchanged := 0, false
	for _, entry := range entries {
		if entry.nodeID != incumbent.nodeID {
			continue
		}
		matches++
		unchanged = entry.reg.NodeUuid == incumbent.reg.NodeUuid && entry.createRevision == incumbent.createRevision
	}
	return matches == 1 && unchanged, nil
}

// allocationInstances 把占位键集合成「在册实例 UUID → 它占的节点号」。值是 UUID 原文,空值跳过(不是任何进程)。
// 节点号取键名最后一段(etcd_manager.cpp MakeNodeAllocationKey:.../node_id/<N>,十进制,与 location 的 node_id 同一写法)。
// 认不出时记成 "",调用方按「不知道它在哪个节点」处理:键名不是这个形状,或同一个实例占着两个不同的号(按协议不会出现)。
func allocationInstances(kvs []*mvccpb.KeyValue) map[string]string {
	instances := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		if len(kv.Value) == 0 {
			continue
		}
		instance, node := string(kv.Value), allocationNodeID(string(kv.Key))
		if seen, ok := instances[instance]; ok && seen != node {
			node = ""
		}
		instances[instance] = node
	}
	return instances
}

// allocationNodeID 取占位键名里的节点号;不是 .../node_id/<十进制> 的形状回 ""。
func allocationNodeID(key string) string {
	const marker = "/node_id/"
	index := strings.LastIndex(key, marker)
	if index < 0 {
		return ""
	}
	node := key[index+len(marker):]
	if _, err := strconv.ParseUint(node, 10, 32); err != nil {
		return ""
	}
	return node
}

// ---------------------------------------------------------------------------
// etcd 复核的合并读
//
// 节点崩溃后几千名玩家几乎同时回来,各自复核会对 etcd 打几千次前缀读。这里把同一时刻的复核合并成一轮,
// 但**只复用在调用者到达之后才发出的那一轮读**:调用者加入「下一轮」,下一轮在当前这轮结束后才发出,所以每一轮读
// 的线性化点都晚于它的每个加入者的镜像检查,与逐请求各读一次等价(按时间缓存「不在册」的结论则不等价:
// 同一个 UUID 可以重注册回来)。
//
// 按读出的内容参数化(T),两处在用:
//   - allocationRecheck:读占位键,得到在册的进程实例和各自占的节点号(GO-3 顶替判定只看在不在册,判死释放还看节点号);
//   - ownZoneRegistryRecheck:读本 zone 的注册键,得到在册的场景节点(本 zone 判死接管,own_zone_gone_recheck.go)。
// ---------------------------------------------------------------------------

type registryRecheckRound[T any] struct {
	done  chan struct{}
	value T
	err   error
}

type registryRecheck[T any] struct {
	mu      sync.Mutex
	running bool
	next    *registryRecheckRound[T]
	read    func(ctx context.Context) (T, error)
}

// join 加入下一轮,必要时启动读循环。read 取第一个触发读循环的调用者给的(生产上全进程只有一个 svcCtx)。
func (r *registryRecheck[T]) join(read func(ctx context.Context) (T, error)) *registryRecheckRound[T] {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.next == nil {
		r.next = &registryRecheckRound[T]{done: make(chan struct{})}
	}
	round := r.next
	if !r.running {
		r.running = true
		r.read = read
		go r.run()
	}
	return round
}

func (r *registryRecheck[T]) run() {
	for {
		r.mu.Lock()
		round, read := r.next, r.read
		r.next = nil
		if round == nil {
			r.running = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
		// 这一轮的读在此刻发出,晚于本轮每个加入者的到达。不挂任何调用者的 ctx:调用者可以先放弃等待,读本身照常收尾。
		ctx, cancel := context.WithTimeout(context.Background(), freshRegistryReadTimeout)
		round.value, round.err = read(ctx)
		cancel()
		close(round.done)
	}
}

// await 加入下一轮并等它的结果,最多等 freshRegistryReadTimeout。等不到按「复核不了」回错误(调用方 fail-closed),
// 那一轮读照常收尾,留给同轮别的调用者。
func (r *registryRecheck[T]) await(ctx context.Context, read func(ctx context.Context) (T, error)) (T, error) {
	round := r.join(read)
	waitCtx, cancel := context.WithTimeout(ctx, freshRegistryReadTimeout)
	defer cancel()
	select {
	case <-round.done:
		return round.value, round.err
	case <-waitCtx.Done():
		var none T
		return none, waitCtx.Err()
	}
}

var allocationRecheck registryRecheck[map[string]string]

// freshRegistryInstances 返回 etcd 里此刻在册的 scene 进程实例 → 它占的节点号(线性一致读,见上面的合并规则;
// 节点号认不出时为 "",见 allocationInstances)。
func freshRegistryInstances(ctx context.Context, svcCtx *svc.ServiceContext) (map[string]string, error) {
	if freshRegistryInstancesOverride != nil {
		return freshRegistryInstancesOverride(ctx)
	}
	if svcCtx.Etcd == nil {
		return nil, errors.New("etcd client not configured")
	}
	client := svcCtx.Etcd
	return allocationRecheck.await(ctx, func(readCtx context.Context) (map[string]string, error) {
		resp, err := client.Get(readCtx, sceneNodeAllocationPrefix, clientv3.WithPrefix())
		if err != nil {
			return nil, err
		}
		return allocationInstances(resp.Kvs), nil
	})
}

// readHandoffFence 读玩家屏障 hash 里的交接资格。没有该字段返回 ok=false、err=nil;原文不规范返回错误。
func readHandoffFence(svcCtx *svc.ServiceContext, playerID uint64) (handofffence.HandoffFence, bool, error) {
	raw, err := playerRedisHget(svcCtx, handofffence.Key(playerID), handofffence.HandoffFenceField)
	if errors.Is(err, goredis.Nil) {
		return handofffence.HandoffFence{}, false, nil
	}
	if err != nil {
		return handofffence.HandoffFence{}, false, err
	}
	fence, err := handofffence.ParseHandoffFence(raw)
	if err != nil {
		return handofffence.HandoffFence{}, false, fmt.Errorf("%w: %q", err, raw)
	}
	return fence, true, nil
}

// replacedLogLimiter 让同一持有实例的日志每 replacedLogInterval 最多一条,返回此前被抑制的条数。
var replacedLogLimiter = struct {
	mu   sync.Mutex
	last map[string]time.Time
	held map[string]int
}{last: make(map[string]time.Time), held: make(map[string]int)}

func allowReplacedLog(instance string) (bool, int) {
	now := time.Now()
	replacedLogLimiter.mu.Lock()
	defer replacedLogLimiter.mu.Unlock()
	if at, ok := replacedLogLimiter.last[instance]; ok && now.Sub(at) < replacedLogInterval && now.Sub(at) >= 0 {
		replacedLogLimiter.held[instance]++
		return false, 0
	}
	if len(replacedLogLimiter.last) > 4096 {
		// 上限只为给内存封顶:每个消失的实例一条,正常远到不了。
		replacedLogLimiter.last = make(map[string]time.Time)
		replacedLogLimiter.held = make(map[string]int)
	}
	suppressed := replacedLogLimiter.held[instance]
	replacedLogLimiter.last[instance] = now
	delete(replacedLogLimiter.held, instance)
	return true, suppressed
}

// ownerReplacedVerdict 是 playerLocationOwnerReplaced 的结论。底层类型 uint8 数的是结论种类数(现 4 种)。
type ownerReplacedVerdict uint8

const (
	// ownerNotReplaced:没有「持有进程已被顶替」的证据,沿用原来的判定。
	ownerNotReplaced ownerReplacedVerdict = iota
	// ownerReplacedBarrierPending:持有实例已不在册,但本副本观察到它消失还不满一个再入屏障。
	// EnterScene 一个字节都不改地以可重试的 17 拒绝 —— 照旧路由只会让同号新进程按原 epoch 登记、必被拒。
	ownerReplacedBarrierPending
	// ownerReplacedUnverified:镜像已表明持有实例不是现任、也不在任何键下,但 etcd 复核没做成(超时 / 不可达)。
	// EnterScene 同样回 17、一个字节不改:照旧路由同样注定被拒,下一次重试再复核。
	ownerReplacedUnverified
	// ownerReplacedTakeover:持有实例已不在册且屏障已过,按无持有者落点。
	ownerReplacedTakeover
)

// playerLocationOwnerReplaced 判定 loc 记录的节点号虽然仍在册,但这名玩家的持有进程已经不在了(GO-3)。
// site 是再入屏障计数的点位名(EnterScene 与 LeaveScene 分开记,两者的重试节奏不同)。
//
// 以下全部成立才不是 ownerNotReplaced,任何一步拿不准都返回 ownerNotReplaced(沿用原判定,fail-closed):
//  1. loc 指向具体节点、zone 已知、owner_epoch 非 0,本副本已完成首次 etcd 全量同步;
//  2. 本副本镜像里 (zone,node) 恰有一条带 UUID 的注册(没有注册的走 playerLocationOwnerDead);
//  3. 交接资格存在、可解析、点名了一个实例,且 epoch 等于当前 owner_epoch —— epoch 不等说明铸造之后新持有者
//     还没登记,章说明不了当前这一代(这一类的残余见 §13.10)。状态 H / F / R 都算:kRegisterFenceLua 对
//     「同 E、不同实例」一律拒绝,撤销态(R)同样挡住新进程按原 E 登记;不点名实例的恢复墓碑(generation 0)不算;
//  4. 盖章的实例不是在册实例,也不在本副本镜像的任何键下;
//  5. etcd 线性一致复核:占位键里没有这个实例。复核做不成返回 ownerReplacedUnverified。
//
// 都成立之后看再入屏障:起点取本文件开头 a、b 两种证据里早的那个(都没有时以本次复核为首次观察),
// 满一个屏障时长才是 ownerReplacedTakeover,否则是 ownerReplacedBarrierPending。
// 屏障未过且已有起点时不再复核 etcd,重试期间不给 etcd 加压。
// 证据 b 出自镜像,凭它放行之前再向 etcd 证实一次(incumbentRegistrationUnchanged);证实不了就当没有它,只按证据 a 判。
// 两次复核共用一个 freshRegistryReadTimeout 的等待期限。
// 例外:资格是 F(持有者已在同一段 Lua 里原子写出交接标记、不再写这一代)时,屏障内不拦,交给换手门凭标记判断
// —— 否则失租进程的疏散改派会在屏障内全部被 17 挡住。
//
// 第二个返回值是屏障还剩多久,只在 ownerReplacedBarrierPending 时非 0;LeaveScene 拿它给重试提示(leave_release.go)。
func (l *EnterSceneLogic) playerLocationOwnerReplaced(playerID uint64, loc *scene_manager.PlayerLocation,
	zoneID uint32, observedEpoch uint64, site string) (ownerReplacedVerdict, time.Duration) {
	if loc == nil || zoneID == 0 || loc.GetNodeId() == "" || observedEpoch == 0 {
		return ownerNotReplaced, 0
	}
	nodeID := loc.GetNodeId()
	// 在册实例的来源:本 zone 读 watch 镜像(要先完成首次全量同步);别的 zone 本副本没有镜像,直读那个 zone 的 etcd 注册表
	// (docs/design/control-plane-zone-scoping-20261105.md §3.5)。读不到按「没有证据」处理。
	foreign := !ownsControlZone(l.svcCtx, zoneID)
	var (
		registered     string
		incumbent      nodeEntry // 本 zone 镜像里这个节点号的那一条注册,证据 b 的来源;别的 zone 直读注册表,没有它
		ok             bool
		foreignEntries []nodeEntry
	)
	if foreign {
		registered, foreignEntries, ok = foreignRegisteredInstance(l.ctx, l.svcCtx, zoneID, nodeID)
	} else if knownNodesSynced.Load() {
		incumbent, ok = knownNodeRegistration(zoneID, nodeID)
		registered = incumbent.reg.NodeUuid
	}
	if !ok {
		return ownerNotReplaced, 0
	}
	instanceRegistered := func(instance string) bool {
		if foreign {
			return entriesRegisterInstance(foreignEntries, instance)
		}
		return knownInstanceRegistered(instance)
	}
	fence, ok, err := readHandoffFence(l.svcCtx, playerID)
	if err != nil {
		l.Logger.Errorf("[OwnerReplaced] cannot read the holder's handoff fence; keeping the location: player=%d zone=%d node=%s err=%v",
			playerID, zoneID, nodeID, err)
		return ownerNotReplaced, 0
	}
	if !ok || fence.SceneInstance == "" || fence.OwnerEpoch != observedEpoch || fence.SceneInstance == registered ||
		instanceRegistered(fence.SceneInstance) {
		return ownerNotReplaced, 0
	}
	holder := fence.SceneInstance
	frozenWithMarker := fence.State == handofffence.HandoffFenceFrozen

	barrier := sceneReentryBarrier(l.svcCtx)
	barrierLeft := func(since time.Time) time.Duration { return barrierLeftSince(l.svcCtx, since, time.Now()) }
	// barrierPending:屏障未过(还剩 left)时的结论。资格是 F 时不拦(函数注释里的例外)。
	barrierPending := func(left time.Duration) (ownerReplacedVerdict, time.Duration) {
		if frozenWithMarker {
			return ownerNotReplaced, 0
		}
		metrics.ObserveReentryBarrierBlocked(zoneID, site)
		return ownerReplacedBarrierPending, left
	}
	// 屏障起点 goneBy:证据 a(本副本的消失记录)与证据 b(同号现任实例的在册起点)取早的。a 可能被重同步保守地后推
	// (reconcileInstanceGoneObservationsAfterResync),b 只要这个键没断过就不动。
	observedAt, observed := instanceGoneObservedSince(holder)
	goneBy := observedAt
	countedFromRegistration := !incumbent.registeredSince.IsZero() && (!observed || incumbent.registeredSince.Before(observedAt))
	if countedFromRegistration {
		goneBy = incumbent.registeredSince
	}
	if observed || countedFromRegistration {
		if left := barrierLeft(goneBy); left > 0 {
			return barrierPending(left)
		}
	}
	// 下面至多两次 etcd 复核,共用一个等待期限:EnterScene 的超时预算只按一个 freshRegistryReadTimeout 给复核留了余量。
	recheckCtx, cancelRecheck := context.WithTimeout(l.ctx, freshRegistryReadTimeout)
	defer cancelRecheck()
	instances, err := freshRegistryInstances(recheckCtx, l.svcCtx)
	if err != nil {
		metrics.ObserveOwnerReplacedRecheck(zoneID, metrics.OwnerReplacedRecheckError)
		if allowed, suppressed := allowReplacedLog(holder); allowed {
			l.Logger.Errorf("[OwnerReplaced] etcd re-check failed; rejecting retryably without any write: player=%d zone=%d node=%s holder_instance=%s suppressed=%d err=%v",
				playerID, zoneID, nodeID, holder, suppressed, err)
		}
		return ownerReplacedUnverified, 0
	}
	if _, present := instances[holder]; present {
		// 镜像滞后:持有实例其实在册(多半是刚注册,watch 还没送到)。它回来了,旧的消失记录作废。
		metrics.ObserveOwnerReplacedRecheck(zoneID, metrics.OwnerReplacedRecheckPresent)
		forgetInstanceGoneObservation(holder)
		l.Logger.Infof("[OwnerReplaced] holder instance is still registered in etcd although this replica's mirror misses it; keeping the location: player=%d zone=%d node=%s holder_instance=%s",
			playerID, zoneID, nodeID, holder)
		return ownerNotReplaced, 0
	}
	metrics.ObserveOwnerReplacedRecheck(zoneID, metrics.OwnerReplacedRecheckAbsent)
	if countedFromRegistration {
		// 证据 b 出自镜像,凭它放行之前同样要 etcd 证实。证实不了(对不上、读不到)就当没有它,只按证据 a 判。
		if unchanged, err := incumbentRegistrationUnchanged(recheckCtx, l.svcCtx, incumbent); !unchanged {
			if allowed, suppressed := allowReplacedLog(holder); allowed {
				l.Logger.Errorf("[OwnerReplaced] etcd does not confirm that node %s is still held by the registration in this replica's mirror (instance %s, create_revision %d); the reentry barrier is not counted from that registration: player=%d zone=%d holder_instance=%s owner_epoch=%d suppressed=%d err=%v",
					nodeID, registered, incumbent.createRevision, playerID, zoneID, holder, observedEpoch, suppressed, err)
				if err == nil {
					// 读到了、对不上:镜像滞后,请 load reporter 尽快重同步(与 own_zone_gone_recheck.go 同一处理,同样限频)。
					RequestLoadReporterResync()
				}
			}
			countedFromRegistration = false
			if observed {
				if left := barrierLeft(observedAt); left > 0 {
					return barrierPending(left)
				}
			}
		}
	}
	if !observed && !countedFromRegistration {
		// 两种证据都没有,本副本第一次确认它不在册:屏障从此刻起算(实际消失只会更早,方向安全)。
		noteInstanceGoneFromRegistry(holder)
		if allowed, suppressed := allowReplacedLog(holder); allowed {
			l.Logger.Infof("[OwnerReplaced] holder instance is gone from etcd while node %s is now registered by instance %s; reentry barrier %v starts now: player=%d zone=%d holder_instance=%s owner_epoch=%d suppressed=%d",
				nodeID, registered, barrier, playerID, zoneID, holder, observedEpoch, suppressed)
		}
		return barrierPending(barrier)
	}
	if countedFromRegistration {
		if allowed, suppressed := allowReplacedLog(holder); allowed {
			l.Logger.Infof("[OwnerReplaced] holder instance is gone from etcd; node %s has been registered by instance %s since %s in this replica's mirror, so the holder was gone before then and the reentry barrier %v has elapsed: player=%d zone=%d holder_instance=%s owner_epoch=%d suppressed=%d",
				nodeID, registered, goneBy.Format(time.RFC3339Nano), barrier, playerID, zoneID, holder, observedEpoch, suppressed)
		}
	}
	return ownerReplacedTakeover, 0
}
