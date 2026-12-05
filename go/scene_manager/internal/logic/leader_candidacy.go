package logic

import (
	"context"
	"errors"
	"time"

	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
	"shared/leader"

	"github.com/zeromicro/go-zero/core/logx"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// 读不到本 zone 注册表的副本不当领导者
// (docs/design/cross-zone-scene-travel.md §11.8,2026-12-05,第二轮审计第 5 轮 partition-core 的后续)。
//
// 问题:选主锁在 Redis 上,领导者的输入(哪些场景节点在册)却来自 etcd。一个够不着 etcd、够得着 Redis 的副本照样
// 续得上锁:它的注册表镜像停在失联那一刻,负载集(只有领导者写)跟着停住,而读得到 etcd 的副本当不上领导者、
// 纠正不了它。逐点的 etcd 复核(own_zone_gone_recheck.go、world_channel_owner_gone.go)保证没有人按停住的视图判死,
// 但管不了「让视图对的副本来当」:失租后重新注册的节点一直进不了负载集,它的频道进不去也搬不走;真死的节点一直
// 留在负载集里,请求照旧被派过去。这些要等到领导者自己恢复,或有人手工把它杀掉。
//
// 规则:领导权要同时满足两个条件 —— 持有选主锁(写的围栏,仍在 Redis),并且最近读到过 etcd(输入可信)。
// 每个可参选的副本每 leaderRegistryProbeInterval 对本 zone 的注册表前缀做一次线性一致读(只数个数,不取内容):
//   - 读到了:参选(已经在参选就不动);
//   - 连续 leaderRegistryUnreachableLimit 没读到:在任就让位(放锁),不在任就停止竞选,等读到了再参选;
//   - 进程启动后还没读到过:不参选。
//
// 实现不改共用的选主器:leader.Elector.Run 的 ctx 结束时本来就会放锁并返回(shared/leader 的
// TestElectorBecomesLeaderAndReleasesOnCtxCancel 钉着这一条),这里只按上面的结论起、停它。让位走的是带属主校验的
// 放锁,接任者不用等锁过期,一个竞选间隔(缺省 2 秒)内就能接上;分线目录的 TTL 本来就按这个间隔留了余量
// (world_channel_directory.go)。
//
// 取舍:没有任何副本读得到 etcd 时(etcd 整体不可用,或只有一个副本而它失联),本 zone 没有领导者,变更类后台动作
// 全部暂停(负载分刷新、补频道、rebalance、扩缩容、空闲副本销毁、拆除任务扫描、分线目录发布、神秘商人调度、
// 成员对账),RPC 数据面照常。这是有意的:那时领导者的输入已经无法核实,宁可不动。负载集成员没有 TTL,暂停期间
// 原样留着,在册的节点照常可路由;分线目录带 TTL,过期后客户端显示「线路信息暂不可用」,切线本身不受影响。
// etcd 恢复后第一次探测成功就重新参选。没有采用「没人接任就继续当」的软让位,理由见设计文档。
//
// 它不管、由别处管的:存活集闸门压住快照(闸门是有意的;etcd 读得到,换哪个副本来当都一样被压),以及 watch
// 静默停住(由 RequireLeader、keepalive 与定期全量对账管,docs/design/infra-reconnect-overview.md §4 R1)。
// 所以它是逐点复核之外的补充,不能代替复核。完整清单见设计文档「它不管、由别处管的情形」。

const (
	// leaderRegistryProbeInterval:两次探测的间隔,取选主的缺省竞选间隔(2 秒)。
	// 恢复之后最迟一个间隔重新参选,与别的副本竞选的节奏一致。
	leaderRegistryProbeInterval = leader.DefaultRetryPeriod

	// leaderRegistryProbeTimeout:单次探测的等待上限。线性一致读正常是毫秒级;等满一个探测间隔还没回来就算
	// 这一次没读到。探测在同一个 goroutine 里一次一次地做,不会叠在一起。
	leaderRegistryProbeTimeout = leaderRegistryProbeInterval

	// leaderRegistryUnreachableLimit:连续多久没读到就让位。取 client-go leaderelection 的缺省 RenewDeadline(10 秒):
	// 盖得住 etcd 自己换主的几秒抖动,不误让位;又小于再入屏障的下限(constants.SceneReentryBarrier,20 秒,只能调高),
	// 视图对的副本赶得上在判死的节点过屏障之前接任、把负载集补对。从最后一次读到算起,最迟约
	// 「上限 + 一个间隔 + 一次超时」(14 秒)让位。
	leaderRegistryUnreachableLimit = 10 * time.Second
)

// leaderCandidacy 按「读不读得到本 zone 的注册表」起、停本副本的参选。
// 只在 run 的那一个 goroutine 里用,不加锁。
type leaderCandidacy struct {
	// probe 做一次探测:返回 nil 表示这一刻线性一致地读到了本 zone 的注册表。
	probe func(ctx context.Context) error
	// campaign 阻塞参选,ctx 结束时让位并返回(leader.Elector.Run)。它在 ctx 结束之前自己返回,表示选主器已被停掉。
	campaign func(ctx context.Context)

	unreachableLimit time.Duration
	probeTimeout     time.Duration
	now              func() time.Time

	// onCampaigning 在开始(或恢复)参选时调用一次。
	onCampaigning func()
	// onSuspended 在暂停参选时调用一次。steppedDown 为真表示此前在参选(在任的话已经让位),unreachableFor 是距
	// 最后一次读到的时长;为假表示进程启动后还没读到过,unreachableFor 为 0。lastErr 是最近一次探测的错误。
	onSuspended func(steppedDown bool, unreachableFor time.Duration, lastErr error)

	lastReachableAt time.Time
	everReachable   bool
	// stopCampaign 与 campaignEnded 在参选期间非空;campaignEnded 在 campaign 返回时关闭。
	stopCampaign  context.CancelFunc
	campaignEnded chan struct{}
	// suspensionAnnounced:这一段暂停已经通报过(onSuspended),不再重复。
	suspensionAnnounced bool
}

// run 先探一次,之后每收到一个节拍探一次。两种情况下返回,返回前都收回参选:
// ctx 结束(进程退出);参选不是本循环收回的却结束了(选主器被 Elector.Stop 停掉,进程在退出)。
func (c *leaderCandidacy) run(ctx context.Context, ticks <-chan time.Time) {
	defer c.withdraw()
	for {
		c.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-c.campaignEnded:
			// 没在参选时这是 nil 通道,永不就绪。走到这里说明选主器自己停了:再起只会立刻返回,不再参选。
			return
		case <-ticks:
		}
	}
}

// round 探一次,并按结论起、停参选。
func (c *leaderCandidacy) round(ctx context.Context) {
	probeCtx, cancel := context.WithTimeout(ctx, c.probeTimeout)
	err := c.probe(probeCtx)
	cancel()

	now := c.now()
	if err == nil {
		c.lastReachableAt, c.everReachable = now, true
	}
	reachable := c.everReachable && now.Sub(c.lastReachableAt) <= c.unreachableLimit
	campaigning := c.campaignEnded != nil

	switch {
	case reachable && !campaigning:
		c.startCampaign(ctx)
		c.suspensionAnnounced = false
		c.onCampaigning()
	case !reachable && campaigning:
		c.withdraw()
		c.suspensionAnnounced = true
		c.onSuspended(true, now.Sub(c.lastReachableAt), err)
	case !reachable && !campaigning && !c.suspensionAnnounced:
		// 只会是进程启动后还没读到过:读到过一次就已经参选,之后的暂停走上一支。
		c.suspensionAnnounced = true
		c.onSuspended(false, 0, err)
	}
}

// startCampaign 起一条参选。调用方保证此刻没有在参选。
func (c *leaderCandidacy) startCampaign(ctx context.Context) {
	campaignCtx, stop := context.WithCancel(ctx)
	ended := make(chan struct{})
	// 刻意用裸 go(与原来的 go elector.Run 相同):选主器 panic 时让进程死掉重启,好过进程活着却不再参选。
	go func() {
		defer close(ended)
		c.campaign(campaignCtx)
	}()
	c.stopCampaign, c.campaignEnded = stop, ended
}

// withdraw 收回参选:取消参选的 ctx,等选主器放完锁返回。没在参选时什么都不做。
// 等待有界:选主器收尾只剩一次在途的续期与一次放锁,各自带超时(shared/leader)。
func (c *leaderCandidacy) withdraw() {
	if c.campaignEnded == nil {
		return
	}
	c.stopCampaign()
	<-c.campaignEnded
	c.stopCampaign, c.campaignEnded = nil, nil
}

// RunLeaderCandidacy 阻塞运行本副本的参选循环,直到 ctx 结束或选主器被停掉;通常 `go RunLeaderCandidacy(...)`。
// campaign 传 leader.Elector.Run 的包装:阻塞参选,ctx 结束时让位并返回。须在 SetLeaderElection 之后调用。
func RunLeaderCandidacy(ctx context.Context, svcCtx *svc.ServiceContext, campaign func(ctx context.Context)) {
	zoneID := svcCtx.Config.ZoneId
	candidacy := &leaderCandidacy{
		probe: func(probeCtx context.Context) error {
			return probeOwnZoneRegistryReadable(probeCtx, svcCtx)
		},
		campaign:         campaign,
		unreachableLimit: leaderRegistryUnreachableLimit,
		probeTimeout:     leaderRegistryProbeTimeout,
		now:              time.Now,
		onCampaigning: func() {
			metrics.SetLeaderCandidacySuspended(false)
			logx.Infof("[LeaderCandidacy] Zone registry is readable from etcd; campaigning for leadership: zone=%d", zoneID)
		},
		onSuspended: func(steppedDown bool, unreachableFor time.Duration, lastErr error) {
			metrics.SetLeaderCandidacySuspended(true)
			if !steppedDown {
				logx.Errorf("[LeaderCandidacy] Zone registry is not readable from etcd yet; not campaigning for leadership until it is: zone=%d err=%v",
					zoneID, lastErr)
				return
			}
			metrics.ObserveLeaderCandidacyWithdrawal()
			logx.Errorf("[LeaderCandidacy] Zone registry has been unreadable from etcd for %s (limit %s); withdrew from the election "+
				"(leadership released if held) until it is readable again: zone=%d last_err=%v",
				unreachableFor, leaderRegistryUnreachableLimit, zoneID, lastErr)
		},
	}
	ticker := time.NewTicker(leaderRegistryProbeInterval)
	defer ticker.Stop()
	candidacy.run(ctx, ticker.C)
}

// probeOwnZoneRegistryReadable 对本 zone 的注册表前缀做一次线性一致读,只数个数、不取内容。clientv3 的 Get 缺省就是
// 线性一致读(要 etcd 的领导者确认,够不着多数派时读不出来)。读到了返回 nil。
// 它只回答「此刻够不够得着 etcd」,不比对镜像:镜像与 etcd 的对账由 watch 和定期全量同步做。
func probeOwnZoneRegistryReadable(ctx context.Context, svcCtx *svc.ServiceContext) error {
	if svcCtx.Etcd == nil {
		return errors.New("etcd client not configured")
	}
	_, err := svcCtx.Etcd.Get(ctx, sceneNodeZonePrefix(svcCtx.Config.ZoneId), clientv3.WithPrefix(), clientv3.WithCountOnly())
	return err
}
