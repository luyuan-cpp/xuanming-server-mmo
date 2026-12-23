package svc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"shared/drainproof"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/logx"
	clientv3 "go.etcd.io/etcd/client/v3"

	"guild/internal/config"
	"guild/internal/data"
	assetpb "proto/common/asset"
	base "proto/common/base"
	dspb "proto/data_service"
	"shared/assetop"
	"shared/assetopwake"
	"shared/idsegment"
	"shared/leader"
	"shared/noderegistry"
	"shared/safego"
	"shared/scenenode"
	"shared/workshard"
)

// 通用资产通道(docs/design/guild-phase2/04-asset-channel.md §S4)在 guild 侧的装配(B5b,05-economy.md §5.29)。
//
// 一句话:guild 在 mmorpg_guild 里写一行"待办资产指令"(guild_asset_op),按 player:{id}:location
// 找到玩家当前所在的 scene 节点,调它的 AssetDebit / AssetCredit / AssetAbortDebit,直到拿到
// **已落盘**的终局才把这一行结掉(对侧账在 data.GuildAssetStore.Finalize 里)。正确性在 scene 的
// seq 账本里,本文件只负责接线与启停;形状照 go/trade/internal/svc/assetchannel.go。
const (
	// AssetOpBizTag 是 op_id 的号段业务键(guild_db.proto 的 GuildAssetOpRecord.op_id)。
	// 与 guild_id 分开:两者值域各自连续,对账时一眼能看出这个 id 是帮会还是资产指令。
	// 已登记在 data_service 的 IdSegment.Tags(config.go DefaultIdSegmentTags、etc/data_service.yaml、k8s_deploy.ps1 三处)。
	AssetOpBizTag = "guild_asset_op"

	// AssetOpCaller 是本服务在资产 RPC 白名单里的名字。scene 按 (stream, caller) 双向校验:
	// GUILD_DEBIT / GUILD_CREDIT 只认 "guild",拿 trade 的密钥签 guild 的流会被拒。
	AssetOpCaller = "guild"

	// AssetOpSecretEnv 是签名密钥的环境变量名(§4.32 的 MMORPG_ASSET_OP_SECRET_<CALLER>)。
	// **不做 dev 放行**:本机由 tools/scripts/go_services.ps1 / start_game.ps1 从
	// run/secrets/assetop-dev.env 注入(与 scene 同一把),预发 / 生产由部署侧注入。
	AssetOpSecretEnv = "MMORPG_ASSET_OP_SECRET_GUILD"

	// sceneWatcherName 是 etcd 节点镜像的名字,进 scenenode_nodes{kind} 这一个 label。
	sceneWatcherName = "scene"

	// assetOpIDWarmTimeout 启动时同步领第一段 op_id 的预算,与 guildIDWarmTimeout 同值。
	assetOpIDWarmTimeout = 5 * time.Second

	// persistedLedgerReadTimeout 读已落盘账本(data_service.GetPlayerAssetOpLedger)的单次上限
	// (docs/design/guild-phase2/07-rollback-fail-closed.md §7.8.3)。调用方传入的是投递预算的剩余部分,
	// 单次读不值得吃掉其中的大头:读不到只是本轮不终结、下轮再读;data_service 一次 Redis 读远小于它。
	persistedLedgerReadTimeout = 300 * time.Millisecond

	// assetOpWorkKind 是资产指令重投按片分工的归属键前缀:片号 = player_id % 64(缺口清单第 25 条,
	// docs/design/assetop-redelivery-sharding-20261110.md)。成员表只给这一类工作用,写死成常量,不进配置。
	assetOpWorkKind = "guild-assetop"
)

// assetShardMembersPrefix 是重投分工的成员表圈住的 etcd 前缀:本 zone 注册的 guild 实例(GuildNodeService.rpc/zone/<z>/)。
// 与 internal/node 注册时的路径同形(rpcPrefix + /zone/<z>/node_type/…),那边改了路径,这里会读到空成员表、各副本做全部片,
// 只是重复,不会漏片。只圈本 zone 的理由见设计 §2.3:成员表只能圈住连同一个库的副本,圈多了某些片没人做,圈少了只是重复做。
func assetShardMembersPrefix(zoneID uint32) string {
	return noderegistry.RpcZonePrefix(base.ENodeType_name[int32(base.ENodeType_GuildNodeService)]+".rpc", zoneID)
}

// ErrAssetSecretMissing:没配 AssetOpSecretEnv,或密钥去首尾空白后短于 32 字节。
// AssetOp.Enabled=true 时它是**启动致命错**(guild.go 里 logx.Must):资产路径 fail-closed,
// 没有签名器就没有"先写进 outbox、以后再投"的中间态 —— 写进去也永远投不出去。
var ErrAssetSecretMissing = errors.New("guild: asset channel secret is not configured")

// NewAssetOpSigner 从环境变量取密钥建签名器。密钥值绝不进日志 / 指标 / 错误文本(AGENTS §11.3):
// 错误里只有变量名与 assetop 给出的"太短",没有值、也没有值的长度。
func NewAssetOpSigner() (*assetop.Signer, error) {
	secret := os.Getenv(AssetOpSecretEnv)
	if secret == "" {
		return nil, fmt.Errorf("%w: environment variable %s is not set", ErrAssetSecretMissing, AssetOpSecretEnv)
	}
	signer, err := assetop.NewSigner(AssetOpCaller, secret)
	if err != nil {
		return nil, fmt.Errorf("%w: environment variable %s: %w", ErrAssetSecretMissing, AssetOpSecretEnv, err)
	}
	return signer, nil
}

// GuildAssetStreams 返回 guild 独占的两条资产流(不变量 I6:每条流只有一个服务分配 seq)。
// 每次返回新切片,调用方改了也影响不到别人。
func GuildAssetStreams() []assetpb.AssetOpStream {
	return []assetpb.AssetOpStream{
		assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_DEBIT,
		assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT,
	}
}

// LoopConfigFrom 把 AssetOp 配置换算成 assetop.LoopConfig。
//
// retryBase 来自配表 GuildRule.asset_op_retry_base_ms(logic.AssetOpRetryBase,须在
// logic.ValidateEconomyTables 之后取):它是策划口径的"多久重试一次",不进 yaml。
//
// AwaitDurableDelay 不在 Y-06 的配置项里,取 assetop.DefaultLoopConfig 的值(唯一事实源在那边)。
// Streams 必须填:留空时循环不刷 assetop_pending_oldest_age_seconds,卡死行的年龄告警永远没有序列;
// 日对账的按类 gauge 也按它逐流置值。
// 落地恢复的停放档 / 自动放弃 / 日对账(设计 §6)逐项照搬,0 = 关闭的语义两边一致(配置字面量没写这些键时即全关)。
// 合法性由 assetop.NewLoop 校验;config.Validate 已按同形约束先拦一道。
func LoopConfigFrom(c config.AssetOpConf, retryBase time.Duration) assetop.LoopConfig {
	return assetop.LoopConfig{
		Interval:              msToDuration(c.ReconcileIntervalMs),
		Batch:                 c.ReconcileBatch,
		Workers:               c.Workers,
		Lease:                 msToDuration(c.LeaseMs),
		OpBudget:              msToDuration(c.OpBudgetMs),
		BaseBackoff:           retryBase,
		MaxBackoff:            msToDuration(c.MaxBackoffMs),
		AwaitDurableDelay:     assetop.DefaultLoopConfig().AwaitDurableDelay,
		PoisonDelay:           msToDuration(c.PoisonDelayMs),
		LedgerReadMinAttempts: uint32(c.LedgerReadMinAttempts),
		Streams:               GuildAssetStreams(),
		OfflineAfterAttempts:  uint32(c.OfflineAfterAttempts),
		OfflineBackoff:        msToDuration(c.OfflineBackoffMs),
		AbandonAfter:          time.Duration(c.AbandonAfterDays) * 24 * time.Hour,
		AbandonSafetyGap:      msToDuration(c.AbandonSafetyGapMs),
		AbandonBatch:          c.AbandonBatch,
		AbandonInterval:       msToDuration(c.AbandonIntervalMs),
		AuditInterval:         msToDuration(c.AuditIntervalMs),
	}
}

// CleanupConfFrom 把 AssetOp 的清理参数换算成 data.CleanupConf(§5.22)。
func CleanupConfFrom(c config.AssetOpConf) data.CleanupConf {
	const day = 24 * time.Hour
	return data.CleanupConf{
		Interval:          time.Duration(c.CleanupIntervalMinutes) * time.Minute,
		TerminalRetention: time.Duration(c.TerminalRetentionDays) * day,
		CounterRetention:  time.Duration(c.CounterRetentionDays) * day,
	}
}

// RollbackProofRetention 返回回档检查(GuildInternal.ListAppliedAssetOpsSince)用的终态行保留期。
//
// 与 CleanupConfFrom 的区别只在"没有配置保留期"这一种形态:AssetOp 整段缺失时 go-zero 不回填 default,
// TerminalRetentionDays 是 0。这是文档化的合法形态(通道关闭,见 config.AssetOpConf),此时本副本不清理任何终态行,
// 但回档检查仍要答得出来 —— 把 0 原样交给 GuildInternalServer 会让它恒回 Unavailable,data_service 的所有回档
// 被拒且放行无效,唯一出路是改 guild 配置并重启(2026-10-08 评审)。
// 这里回落到与"段出现时"相同的默认值:判定与正常配置的副本一致(多拒:早于默认保留期的快照按"不可证明"处理,
// 可被合法放行覆盖),不引入新的口径;清理水位照常参与下界(server.provableCutoffMs)。
// 配了值的(> 0)原样使用,是否越界由 config.Validate 在 CleanupEnabled 时把关。
func RollbackProofRetention(c config.AssetOpConf) time.Duration {
	days := c.TerminalRetentionDays
	if days <= 0 {
		days = config.DefaultTerminalRetentionDays
	}
	return time.Duration(days) * 24 * time.Hour
}

func msToDuration(ms int) time.Duration {
	return time.Duration(ms) * time.Millisecond
}

// AssetPipeline 是资产通道在进程内的一整套运行件:scene 节点镜像(watcher)、连接缓存、
// 重投循环,以及落地恢复追加的落地唤醒订阅与"日对账 + 自动放弃"的选主维护(设计 §5.3 / §6)。
// Loop 同时供 logic 的同步投递使用(EconomyDeps.Loop)。
//
// 生命周期:NewAssetPipeline → AttachPersistedLedger / AttachMaintenanceLeader / AttachWorkShards → Start → Stop。
// Stop 会等全部后台 goroutine 真正退出,**必须先于** etcd 客户端、Redis 与 MySQL 的关闭(guild.go 的 defer 顺序)。
type AssetPipeline struct {
	// Loop 重投循环;构造后只读。
	Loop *assetop.Loop

	watcher *scenenode.Watcher
	conns   *scenenode.ConnCache
	// locator 按 player:{id}:location 找玩家所在的 scene 节点;资产 Caller 与守旗阵抓拍(SceneLocator)共用。构造后只读。
	locator *scenenode.Locator

	// wake 订阅 scene 发布的落地唤醒(控制集群上的分片频道 assetop:wake:{aw:<player_id % 64>},AttachWorkShards 之后只订本副本负责的片);AssetOp.Wake 关闭时为 nil。构造后只读。
	wake *assetopwake.Subscriber
	// maintenanceOn:本副本的配置是否开了日对账或自动放弃(两项都关时不竞选,省一把锁)。构造后只读。
	maintenanceOn bool
	// maintenance 是对账 + 放弃的选主器(go/shared/leader);只有当选副本跑 Loop.RunMaintenance。
	// 由 AttachMaintenanceLeader 在 Start 之前设置,之后只读;nil = 本副本不跑维护。受 mu 保护的只是"Start 之前才能设"这一约束。
	maintenance *leader.Elector
	// members 是重投循环按片分工的成员表(本 zone 注册的 stable guild 实例,缺口清单第 25 条)。
	// 由 AttachWorkShards 在 Start 之前设置,之后只读;nil = 不分工,重投循环扫全部行。
	members *workshard.Membership

	// mu 只保护 started / stopped / cancel(以及 Start 之前的 Attach*),让 Start 与 Stop 的先后无论怎么交错都不会
	// 在 Stop 的 wg.Wait 之后再 wg.Add(WaitGroup 不允许 Add 与 Wait 并发)。
	mu       sync.Mutex
	started  bool
	stopped  bool
	cancel   context.CancelFunc
	stopDone chan struct{}
	wg       sync.WaitGroup
}

// maintenanceLeaderKey 是"资产通道维护(日对账 + 自动放弃)"选主锁的键,放在控制集群(ControlRedis,全体副本共享)。
// 单键锁,不带 hash tag(docs/design/redis-cluster-all-domains-20261110.md §3.2「不带 tag 的单键族」)。
// 与历练巡检租约 guild:trial:sweep:lease 同一个前缀风格;值是竞选者的节点 uuid + 随机串,排障时 GET 一眼看出谁在跑。
const maintenanceLeaderKey = "guild:assetop:maintenance:leader"

// NewAssetPipeline 建签名器、scene 定位件、Caller 与重投循环。只在 AssetOp.Enabled=true 时调用;
// 返回错误一律启动致命(密钥缺失 / 过短、循环参数非法、退避基数大于 MaxBackoffMs 等)。
//
// playerRedis 读 player:{id}:location:必须是 scene / scene_manager 写这把键的同一个玩家域(svcCtx.PlayerRedis),指错的表现是所有玩家
// "不在线"、资产指令永远 PENDING,且没有任何报错。
//
// 落地唤醒(AssetOp.Wake 开启时)订阅的是控制域的 wakeRedis:scene 向控制集群 SPUBLISH 分片频道 assetop:wake:{aw:<player_id % 64>},
// 本服务里指向它的是 ControlRedis 这一份配置(设计 §2「唤醒通道」;2026-11-12 起取代 PlayerLocatorRedis 段)。Pub/Sub 不分 DB,但实例指错的表现同样是
// 永远收不到唤醒、只剩原退避,且不报错。
//
// 不连任何东西:ConnCache 惰性拨号,watcher 在 Start 里才连 etcd,Redis 在第一次定位 / Start 订阅时才连。
func NewAssetPipeline(c config.AssetOpConf, retryBase time.Duration, playerRedis, wakeRedis redis.UniversalClient, store assetop.Store) (*AssetPipeline, error) {
	if store == nil {
		return nil, errors.New("guild: asset pipeline is missing the outbox store (GuildAssetStore)")
	}
	if playerRedis == nil {
		return nil, errors.New("guild: asset pipeline is missing the location key Redis (player:{id}:location)")
	}
	if wakeRedis == nil {
		return nil, errors.New("guild: asset pipeline is missing the wakeup channel Redis (assetop:wake:{aw:N} sharded channel)")
	}
	signer, err := NewAssetOpSigner()
	if err != nil {
		return nil, err
	}

	assetMetrics, nodeMetrics := assetChannelMetrics()
	conns := scenenode.NewConnCache()
	watcher := scenenode.NewWatcher(sceneWatcherName, scenenode.SceneNodeRpcPrefix, nodeMetrics.SetNodes,
		// 节点从 etcd 消失时丢掉它的连接:留着只会让下一次投递卡在一个已经没人听的地址上。
		func(e scenenode.NodeEntry) { conns.Remove(e.Endpoint) })
	locator := &scenenode.Locator{
		Reader:  scenenode.GoRedisReader{Client: playerRedis},
		Watcher: watcher,
		Conns:   conns,
		Metrics: nodeMetrics,
	}
	caller := &assetop.Caller{
		Resolver: locator,
		Signer:   signer,
		// 单次资产 RPC 上限 800ms(= assetop.DefaultCallTimeout);投递侧实际拿 OpBudget − 700ms,
		// 装得下"一次调用 + 快路径重查",慢路径转 AwaitDurable 重排(assetop settleBudget 注释)。
		CallTimeout: assetop.DefaultCallTimeout,
		Requery:     assetop.DefaultRequery,
		Metrics:     assetMetrics,
	}
	loopCfg := LoopConfigFrom(c, retryBase)
	loop, err := assetop.NewLoop(loopCfg, store, caller, assetMetrics, time.Now)
	if err != nil {
		conns.Close()
		return nil, fmt.Errorf("guild: asset retry loop parameters are invalid (AssetOp section + GuildRule.asset_op_retry_base_ms): %w", err)
	}
	// Loop.Ledger 在这里先留 nil,由装配方在 Start 之前调 AttachPersistedLedger 接上(B5d-1,Y-06):
	// 本函数拿不到 data_service 客户端(它挂在 ServiceContext 上),不为此改签名。没有 Ledger 时自动放弃不运行(fail-closed)。
	// Loop.Manual 不挂:人工终结 v1 只做离线 CLI(90 清单 D4),进程里没有调用者;
	// assetopfix 走包级 assetop.ResolveManually,不经 Loop。

	// 落地唤醒(设计 §5.3)。counter 必须是 Loop 用的同一个 assetop.Metrics:assetop_wake_total 在一个注册表里只能注册一次,
	// 订阅端与 Loop.WakePlayer 各管一段 result。Service 进跨副本去重键 assetop:wake:guild:{player_id},取本服务的调用方名。
	var wake *assetopwake.Subscriber
	if c.Wake.On() {
		wake, err = assetopwake.New(wakeRedis, assetopwake.Config{
			Service:     AssetOpCaller,
			Concurrency: c.Wake.EffectiveConcurrency(),
			WakeTimeout: c.Wake.EffectiveTimeout(),
		}, loop, assetMetrics)
		if err != nil {
			conns.Close()
			return nil, fmt.Errorf("guild: landing wakeup subscription parameters are invalid (AssetOp.Wake): %w", err)
		}
	} else {
		logx.Info("[guild] AssetOp.Wake.Enabled=false: landing wake not subscribed; pending rows of returning players wait for their own backoff (up to OfflineBackoffMs when parked)")
	}
	return &AssetPipeline{
		Loop:          loop,
		watcher:       watcher,
		conns:         conns,
		locator:       locator,
		wake:          wake,
		maintenanceOn: loopCfg.AuditInterval > 0 || loopCfg.AbandonAfter > 0,
	}, nil
}

// SceneLocator 返回资产通道的 scene 定位件:帮战守旗阵登记经它把抓拍发到玩家所在的 scene 节点(GarrisonSnapshots),
// 不另起一套 etcd 节点镜像。镜像在 Start 之后才完成首次同步,之前定位一律回 scenenode.ErrNodeUnknown(调用方稍后重试)。
func (p *AssetPipeline) SceneLocator() *scenenode.Locator {
	return p.locator
}

// AttachMaintenanceLeader 给"日对账 + 自动放弃"(Loop.RunMaintenance,设计 §6.2 / §6.3)接上选主:全体副本竞选
// guild 全局 Redis 上的同一把锁(maintenanceLeaderKey),只有当选的副本跑维护,卸任即停(领导权 ctx 取消)。
//
// 为什么要选主:对账只读、放弃靠 Claim CAS 与令牌互斥,多副本同时跑不会出错;但按类 gauge 会有多份、候选扫描会重复,
// 告警 `max(...)` 的口径也会被多份序列搅乱(设计 §6.2)。
//
// 必须在 Start 之前调用(同 AttachPersistedLedger:Start 之后再写字段就是数据竞争,这里打 ERROR、不生效);nil 接收者安全。
// rdb 为 nil 时不竞选、打 ERROR:维护不跑只会少对账、不放弃(fail-closed),不影响资产正确性。
// 配置里对账与放弃都关着时不竞选,只打 INFO。id 是竞选者标识(节点 uuid),只进锁值与日志。
func (p *AssetPipeline) AttachMaintenanceLeader(rdb redis.UniversalClient, id string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started || p.stopped {
		logx.Error("[guild] AttachMaintenanceLeader called after asset channel Start / Stop; ignored: maintenance leader can only be set before Start")
		return
	}
	if !p.maintenanceOn {
		logx.Info("[guild] Asset channel maintenance disabled (AssetOp.AuditIntervalMs=0 and AssetOp.AbandonAfterDays=0): no leader election, no pending audit, no automatic abandon")
		return
	}
	if rdb == nil {
		logx.Error("[guild] Asset channel maintenance not started: no Redis client for leader election; pending audit and automatic abandon will not run")
		return
	}
	p.maintenance = leader.New(leader.NewUniversalStore(rdb), maintenanceLeaderKey, leader.Options{
		ID: id,
		OnStateChange: func(leading bool) {
			if leading {
				logx.Infof("[guild] Asset channel maintenance leader acquired (pending audit + automatic abandon run on this replica) id=%s", id)
				return
			}
			logx.Infof("[guild] Asset channel maintenance leader released id=%s", id)
		},
	})
}

// AttachPersistedLedger 给重投循环接上已落盘账本(docs/design/guild-phase2/07-rollback-fail-closed.md §7.8.3):
// 投递连续失败 LedgerReadMinAttempts 次之后,Loop 经 data_service.GetPlayerAssetOpLedger 读玩家已落盘的
// 账本,读到"已应用 / 已拒绝"就提前终结,不必等玩家再上线;自动放弃也靠它确认 scene 从未见过这条 seq。
//
// 必须紧跟 NewAssetPipeline 调用:在 Start 之前,也在把 Loop 交给同步投递路径(EconomyDeps.Loop,
// 其 ProcessOne 同样会读账本)与 gRPC 开始服务之前。Loop.Ledger 是无锁字段,有 goroutine 读它之后
// 再写就是数据竞争。本方法只能拦住"Start / Stop 之后"这一种误用(打 ERROR、不生效);nil 接收者安全。
//
// 在线 / 离线终结都只认已提交账本,没有它所有终结都停在 AwaitDurable。client 为 nil 时这里只打 ERROR,
// 由装配方随后调 Loop.CheckWiring 拒启(guild.go)。
func (p *AssetPipeline) AttachPersistedLedger(client dspb.DataServiceClient) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started || p.stopped {
		logx.Error("[guild] AttachPersistedLedger called after asset channel Start / Stop; ignored: Loop.Ledger can only be set before Start")
		return
	}
	if client == nil {
		logx.Error("[guild] DataServiceRpc not configured: the committed asset ledger cannot be read; startup must be refused by Loop.CheckWiring")
		return
	}
	p.Loop.Ledger = &assetop.DataServiceLedger{Client: client, Timeout: persistedLedgerReadTimeout}
	logx.Infof("[guild] Asset redelivery loop wired to persisted ledger reads: data_service.GetPlayerAssetOpLedger (per-call limit %v)",
		persistedLedgerReadTimeout)
}

// AttachWorkShards 让重投循环的到期扫描按玩家分片,分给本 zone 注册的 stable guild 副本(缺口清单第 25 条,
// docs/design/assetop-redelivery-sharding-20261110.md):每个副本只扫自己负责的片,不再都读同一个到期队头、在 Claim 上空撞。
// 正确性仍由 Claim 的租约 CAS 与 Finalize 的 status CAS 保证,分工只省重复劳动。
//
// zoneID、self 是本副本注册 etcd 用的 Node.ZoneId 与 node_uuid(guild 在建资产管线之前就已注册)。成员表在 Start 里
// 随重投循环一起起(canary 副本两样都不起),每 5 秒整表读一次;读到之前、或连续 30 秒读不到时成员表为空,本副本做全部片。
//
// 必须在 Start 之前调用(Loop 的分工字段没有锁):Start / Stop 之后调用、self 为空、Store 不支持按片列到期行
// (assetop.OwnedDueLister)都回错误,装配方据此拒启。self 为空会让本副本在成员表不空时一片都不做,所以不放过。
// nil 接收者回 nil:没有资产管线就没有要分工的循环。
func (p *AssetPipeline) AttachWorkShards(zoneID uint32, self string) error {
	if p == nil {
		return nil
	}
	if self == "" {
		return errors.New("guild: AttachWorkShards needs the registered node uuid")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started || p.stopped {
		return errors.New("guild: AttachWorkShards must be called before the asset channel starts")
	}
	prefix := assetShardMembersPrefix(zoneID)
	members := workshard.NewMembership(prefix)
	members.SetSelf(self)
	if err := p.Loop.BindWorkOwner(assetOpWorkKind, members.Owns); err != nil {
		return fmt.Errorf("guild: shard asset redelivery: %w", err)
	}
	// 落地唤醒只订本副本负责的片,与重投同一张分工表、同一个类别键(redis-cluster-all-domains-20261110.md §4.6)。
	// 唤醒关着(wake 为 nil)时是空操作。
	if err := p.wake.BindShardOwner(func(shard int) bool { return members.Owns(workshard.ShardKey(assetOpWorkKind, shard)) }); err != nil {
		return fmt.Errorf("guild: shard landing wake: %w", err)
	}
	p.members = members
	logx.Infof("[guild] Asset redelivery due scan sharded by player_id: kind=%s members_prefix=%s", assetOpWorkKind, prefix)
	return nil
}

// CleanupOwner 返回终态清理按片分工用的归属判定(data.CleanupConf.Owns,缺口清单第 25 条第二批,设计 §11):
// 与重投循环共用 AttachWorkShards 建的那份成员表(本 zone 注册的 stable guild 副本),类别键另起(data.CleanupWorkKind)。
// 成员表的整表读随重投循环在 Start 里起;清理只在 stable 副本上跑,canary 两样都不起,所以圈法与重投相同。
// 没装配分工(nil 管线 = AssetOp.Enabled=false,或没调 AttachWorkShards)时回 nil:清理不分工,本副本清全部行。
// 必须在 AttachWorkShards 之后调用;返回的函数可在任意 goroutine 调用。
func (p *AssetPipeline) CleanupOwner() func(key string) bool {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.members == nil {
		return nil
	}
	return p.members.Owns
}

// Start 起 scene 节点镜像与重投循环两个后台 goroutine,以及(装配了的话)维护选主与落地唤醒订阅。
// ctx 取消或 Stop 都会让它们退出;重复调用、Stop 之后再调都是空操作;nil 接收者安全。
//
// 先起 watcher 再起循环:反过来也能工作(镜像没同步时定位回 node_unknown,循环按退避重来),只是白跑一轮。
// etcdCli 为 nil 时 watcher 打 ERROR 后直接返回、节点镜像永不同步:有位置记录的玩家一律定位成 node_unknown,
// 投递发不出去(fail-closed),循环照跑但这些行都留在 PENDING。
// 自动放弃不看节点镜像:写权行和账本都来自 data_service。要停掉放弃只能把 AssetOp.AbandonAfterDays 写 0。
// 唤醒订阅最后起:它调的 Loop.WakePlayer 与 Tick 共用 Workers 预算,早起晚起都不改变任何正确性论证(设计 L-4)。
// 装配了重投分工(AttachWorkShards)时另起一个成员表整表读的 goroutine(guild.asset_op_members),与重投循环同生共死。
//
// globalBackground 为 false(发布轨道 canary,docs/design/release-track-gray-canary.md §2.5)时只起 scene 节点镜像:
// 捐献、兑换、活动奖励提交后的同步投递(Loop.ProcessOne)要靠它定位 scene;outbox 重投、维护选主与唤醒订阅是全局作用域的后台,
// 由 stable 副本承担,canary 同步投递没终结的行过了插行租约后由 stable 的重投循环接手。
func (p *AssetPipeline) Start(ctx context.Context, etcdCli *clientv3.Client, globalBackground bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started || p.stopped {
		return
	}
	p.started = true
	runCtx, cancel := context.WithCancel(ctx)
	p.cancel = cancel

	p.wg.Add(1)
	// wg.Done 放在 fn 自己的 defer 里:safego 兜住 panic 时 defer 照样执行,Stop 不会因为
	// 一条 goroutine 炸掉而永远等下去。
	safego.Go("guild.scene_node_watch", func() {
		defer p.wg.Done()
		defer func() {
			if recovered := recover(); recovered != nil {
				if p.Loop != nil && p.Loop.Relay != nil {
					p.Loop.Relay.Hold()
				}
				panic(recovered)
			}
		}()
		p.watcher.Run(runCtx, etcdCli)
	})
	if !globalBackground {
		logx.Info("[guild] Asset channel on a canary replica: scene node mirror only; redelivery, maintenance and wake run on stable replicas")
		return
	}
	if members := p.members; members != nil {
		// 重投分工的成员表(AttachWorkShards)先于重投循环起:第一拍读到之前成员表为空,本副本做全部片(保活优先)。
		// etcdCli 为 nil 时 Run 打 ERROR 后返回,成员表一直为空,同样是全部片。
		p.wg.Add(1)
		safego.Go("guild.asset_op_members", func() {
			defer p.wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					if p.Loop != nil && p.Loop.Relay != nil {
						p.Loop.Relay.Hold()
					}
					panic(recovered)
				}
			}()
			members.Run(runCtx, etcdCli)
		})
	}
	p.wg.Add(1)
	safego.Go("guild.asset_op_reconcile", func() {
		defer p.wg.Done()
		defer func() {
			if recovered := recover(); recovered != nil {
				if p.Loop != nil && p.Loop.Relay != nil {
					p.Loop.Relay.Hold()
				}
				panic(recovered)
			}
		}()
		p.Loop.Run(runCtx)
	})
	if p.maintenance != nil {
		p.wg.Add(1)
		// 当选时以领导权 ctx 跑 RunMaintenance(启动先对账一轮,之后按间隔对账 / 放弃),丢锁或 runCtx 取消即返回、
		// 释放锁(leader.Elector.Run 的收尾,自带 2s 预算 —— 所以 Stop 必须早于关 Redis)。
		safego.Go("guild.asset_op_maintenance", func() {
			defer p.wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					if p.Loop != nil && p.Loop.Relay != nil {
						p.Loop.Relay.Hold()
					}
					panic(recovered)
				}
			}()
			p.maintenance.Run(runCtx, p.Loop.RunMaintenance)
		})
	}
	p.wake.Start(runCtx) // nil 接收者安全:Wake 关闭时什么都不做
	logx.Infof("[guild] Asset channel started: goroutine guild.scene_node_watch + guild.asset_op_reconcile(caller=%s) maintenance_election=%t landing_wake=%t work_shards=%t",
		AssetOpCaller, p.maintenance != nil, p.wake != nil, p.members != nil)
}

// Stop 取消全部后台 goroutine、**等它们退出**,再关到各 scene 节点的连接。幂等;nil 接收者安全;
// 没 Start 过也可以调(只关连接缓存)。
//
// 为什么必须等:Loop 落库那一步用 context.WithoutCancel + 700ms(assetop settleContext),
// 取消 ctx 拦不住它。不等就去关 DB,终局写不回 outbox,行留在 PENDING、下一轮再投一次 ——
// 钱不丢(scene 对同一 seq 只读答复),但 Finalize 报错、白投一轮。等待时长有上界:
// Tick 等本批 worker 结束,每行最多 OpBudget(投递 + 落库),Store 的每条 SQL 都有自己的子预算;
// 在途唤醒最坏再等 WakeTimeout 加落库预留(assetopwake.Subscriber.Stop);放弃那一行的提交同样走 settleContext;
// 维护选主卸任时带属主校验释放锁(≤ 2s)。
// 唤醒订阅先停:它的在途唤醒用的是 Loop 与连接缓存,必须在关连接之前结束。
//
// 在途的资产 RPC 被连接关闭打断不会丢数据:那一行仍是 PENDING,下次循环照常重投(不变量 I2)。
func (p *AssetPipeline) StopAndReport(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if !p.stopped {
		p.stopped = true
		p.stopDone = make(chan struct{})
		cancel := p.cancel
		if cancel != nil {
			cancel()
		}
		go func() {
			p.wake.Stop()
			p.wg.Wait()
			if p.conns != nil {
				p.conns.Close()
			}
			close(p.stopDone)
		}()
	}
	done := p.stopDone
	p.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		if p.Loop != nil && p.Loop.Relay != nil {
			p.Loop.Relay.Hold()
		}
		return errors.Join(drainproof.ErrHold, ctx.Err())
	}
}
func (p *AssetPipeline) Stop() {
	if err := p.StopAndReport(context.Background()); err != nil {
		logx.Errorf("guild asset owner HOLD: %v", err)
	}
}

// initAssetOpIDSegment 按 IdSegment 配置建 op_id 号段客户端(biz_tag = guild_asset_op),写法同
// initGuildIDSegment。必须在 initGuildIDSegment 之后调:"开了号段却没配 data_service"已在那里拒启。
//
// 号段关闭(或没有 data_service 客户端)时保持 nil:guild.go 据此把 EconomyDeps.OpIDs 留成 **nil 接口**,
// 捐献 / 兑换回 kGuildIdGenUnavailable。没有 snowflake 回退 —— op_id 是 outbox 主键,自造 id 会撞主键。
// AssetOp.Enabled=true 时 config.Validate 已要求号段开启,走不到 nil 分支。
func (s *ServiceContext) initAssetOpIDSegment() {
	cfg := s.Config.IdSegment
	if !cfg.Enabled || s.DataServiceClient == nil {
		logx.Infof("[id-segment] %s minting: disabled (IdSegment.Enabled=%v, data_service client configured=%v); "+
			"guild donate / shop requests cannot mint op ids", AssetOpBizTag, cfg.Enabled, s.DataServiceClient != nil)
		return
	}
	seg, err := idsegment.New(
		idsegment.Adapt(s.DataServiceClient.AllocateIdSegment,
			func(bizTag string, step uint32) *dspb.AllocateIdSegmentRequest {
				return &dspb.AllocateIdSegmentRequest{BizTag: bizTag, Step: step}
			}),
		// 与 guild_id 共用同一份 Step / MinStep / MaxStep:初值之后客户端按消耗速度在界内自适应,
		// 捐献比建帮频繁得多,会自己走到较大的 step。
		idsegment.Options{
			BizTag:  AssetOpBizTag,
			Step:    cfg.StepOrDefault(),
			MinStep: cfg.MinStepOrDefault(),
			MaxStep: cfg.MaxStepOrDefault(),
		},
	)
	if err != nil {
		panic(fmt.Errorf("guild asset op id segment client: %w", err))
	}
	s.AssetOpIDSegment = seg
	logx.Infof("[id-segment] %s minting: segment initial_step=%d step_bounds=[%d, %d] (no snowflake fallback)",
		AssetOpBizTag, cfg.StepOrDefault(), cfg.MinStepOrDefault(), cfg.MaxStepOrDefault())
}

// WarmAssetOpIDSegment 启动时同步领第一段 op_id;失败只告警(之后每次 Next 会自己再试)。
// 目的同 WarmGuildIDSegment:把"data_service 的 IdSegment.Tags 漏登记 guild_asset_op"尽早暴露在启动日志里。
func (s *ServiceContext) WarmAssetOpIDSegment() {
	if s.AssetOpIDSegment == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), assetOpIDWarmTimeout)
	defer cancel()
	if err := s.AssetOpIDSegment.Warm(ctx); err != nil {
		logx.Errorf("[id-segment] %s first segment not available yet (data_service.AllocateIdSegment): %v "+
			"— donate / shop fail with kGuildIdGenUnavailable until data_service answers; "+
			"also confirm %s is listed in data_service IdSegment.Tags", AssetOpBizTag, err, AssetOpBizTag)
	}
}

// ---------------------------------------------------------------------------
// 指标
// ---------------------------------------------------------------------------

// assetop / scenenode 的指标句柄在包级建一次:两者都用 promauto,重复构造会因指标重名 panic,
// 而单测可能多次调 NewAssetPipeline。service label 固定为 "guild"。
var (
	assetChannelMetricsOnce sync.Once
	assetOpMetrics          *assetop.Metrics
	sceneNodeMetrics        *scenenode.Metrics
)

func assetChannelMetrics() (*assetop.Metrics, *scenenode.Metrics) {
	assetChannelMetricsOnce.Do(func() {
		assetOpMetrics = assetop.NewMetrics(prometheus.DefaultRegisterer, AssetOpCaller)
		sceneNodeMetrics = scenenode.NewMetrics(prometheus.DefaultRegisterer, AssetOpCaller)
	})
	return assetOpMetrics, sceneNodeMetrics
}
