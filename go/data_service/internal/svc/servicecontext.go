package svc

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"data_service/internal/clusteridentity"
	"data_service/internal/config"
	"data_service/internal/idissuer"
	"data_service/internal/metrics"
	"data_service/internal/routing"
	"data_service/internal/store"

	dspb "proto/data_service"
	"shared/accountdirectory"
	"shared/authoritysql"
	"shared/clusterredis"
	"shared/dbplacement"
	"shared/dirshard"
	"shared/drainproof"
	"shared/idsegment"
	"shared/mergedzonecopy"
	"shared/placement"
	"shared/safego"
	"shared/serviceauth"
	"shared/sqlpoolstats"

	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/service"
)

// SnapshotStore 描述 logic 层实际依赖的快照/审计能力。使用接口既让启动失败时
// 可以明确保持 nil，也允许单测注入失败实现验证 fail-closed 行为。
type SnapshotStore interface {
	Close() error
	// InsertSnapshotIfGuidAbsent 是 player_snapshot_topic 消费者的落库入口(source=1,按 guid 去重)。
	InsertSnapshotIfGuidAbsent(context.Context, *store.SnapshotRow) (uint64, bool, error)
	// InsertSnapshotsIfGuidAbsent 是 player_snapshot_topic 消费者的批量入口(G2a;返回新插入行数,批内与库内重复都不计)。
	// data_service.go 把本接口的值直接交给 kafka.Start 的 SnapshotSink,接口少了它就编译不过。
	InsertSnapshotsIfGuidAbsent(context.Context, []*store.SnapshotRow) (int64, error)
	ListSnapshotsMeta(context.Context, uint64, uint64, uint32) ([]*store.SnapshotMeta, error)
	InsertAuditLog(context.Context, *store.AuditLogRow) error
}

type TransactionLogStore interface {
	Close() error
	QueryLog(context.Context, *store.TransactionLogQuery) ([]*store.TransactionLogRow, uint32, error)
	// InsertBatchIgnore 是 transaction_log_topic 消费者的落库入口(tx_id 主键幂等)。
	InsertBatchIgnore(context.Context, []*store.TransactionLogRow) (int64, error)
}

// 两张表的行号走号段(biz_tag 要在 IdSegment.Tags 里)。快照量大,上限给到 10 万,
// 一段用不到 15 分钟才会涨上去;重启最多白发两段,63 位用不完。
const (
	snapshotRowBizTag   = "snapshot_row"
	rollbackAuditBizTag = "rollback_audit"
	rowIDSegmentStep    = 1000
	rowIDSegmentMinStep = 100
	rowIDSegmentMaxStep = 100000
)

// IdSegmentSource 是号段的发号源:AllocateIdSegment 和本服务自用的行号客户端(快照、回档审计、GM 追回的 op_id)都从它领段。
// 生产实现是 *idissuer.Issuer(内存切段 + etcd 三份预留记录),不是 SQL 存储:2026-10-30 之前它是全局库 id_segment 表的
// store,删表后改成现在的名字。
type IdSegmentSource interface {
	Close() error
	Allocate(ctx context.Context, bizTag string, step uint32) (lo, hi uint64, err error)
}

// PlayerNameStore 是玩家名字注册表的持久层(docs/design/guild-phase2/03-names.md §3.6a)。
//
// 之所以在这里再声明一次接口(而不是直接用 *store.PlayerNameStore):logic 的单测要能
// 注入一个假 store 验证"非法名字不碰库""缓存写失败仍返回成功"这类编排行为,而那些行为
// 与真 MySQL 无关。*store.PlayerNameStore 逐字满足本接口,装配处不需要任何适配。
//
// 【契约要点,换实现时必须一并满足】
//   - Reserve 的 name 是展示名、norm 是判重键,两者必须来自同一次 playername.Normalize;
//     返回 ReserveInserted / ReserveAlreadyOwned 时数据**已提交**,调用方可以安全写缓存。
//   - Release 只吃 norm;minCreatedMs=0 表示不限登记时间(仅限已过 admin 鉴权的路径)。
//   - BatchGet 返回**展示名**,缺席的 id 不出现在 map 里(不是错误),超过
//     store.PlayerNameBatchLimit 个 id 必须报错而不是截断。
//   - Release 只删预留态的行,已绑定的回 store.ReleaseBound;「角色永远不会提交」的证明不在这里,
//     调用方先调 PlayerRoleSealer(§3.4a)。
//   - NameRowState 只读 (player_id, name_norm) 那一行的 created_ms / bound_ms,found=false 是没有这一行:
//     释放之前先用它判有没有可删的预留态,没有就不去证明(证明可能写墓碑,不可逆)。
type PlayerNameStore interface {
	Close() error
	Reserve(ctx context.Context, playerID uint64, name, norm string, nowMs uint64) (store.ReserveOutcome, uint64, error)
	Release(ctx context.Context, playerID uint64, norm string, minCreatedMs uint64) (store.ReleaseOutcome, error)
	NameRowState(ctx context.Context, playerID uint64, norm string) (createdMs, boundMs uint64, found bool, err error)
	BatchGet(ctx context.Context, playerIDs []uint64) (map[uint64]string, error)
}

// PlayerRoleSealer 在释放预留态的名字之前,在玩家片证明这名角色永远不会提交(必要时写墓碑)。
// *store.AccountDirectoryStore 满足它;语义见 store.AccountDirectoryStore.SealUncommittedRole。
type PlayerRoleSealer interface {
	SealUncommittedRole(ctx context.Context, playerID uint64) (store.RoleSeal, error)
}

// PlayerStoreAssetReader 读 player_store 的写权行和 kWallet 行。*store.AccountDirectoryStore 满足它。
type PlayerStoreAssetReader interface {
	ReadPlayerStoreAsset(ctx context.Context, playerID uint64) (*store.PlayerAssetRow, error)
}

// PlayerStoreProfileReader 读 player_store 的写权行和 kProfile 行(物品获取封禁表在这一行)。*store.AccountDirectoryStore 满足它。
type PlayerStoreProfileReader interface {
	ReadPlayerStoreProfile(ctx context.Context, playerID uint64) (*store.PlayerProfileRow, error)
}

// PlayerStoreDisplayReader 读玩家展示资料。*store.AccountDirectoryStore 满足它。
type PlayerStoreDisplayReader interface {
	ReadPlayerDisplays(ctx context.Context, ids []uint64) (map[uint64]*dspb.PlayerDisplay, error)
}

// PlayerStoreHolderReleaser 在持有节点判死后释放写权。*store.AccountDirectoryStore 满足它。
// LeaveScene 判死释放走后两个方法(读 → scene_manager 复核持有实例 → 比较并写,store/player_store_dead_holder.go);
// 只按代次的 ReleaseDeadPlayerStoreHolder 留给无资格撤销之后的补释放。
type PlayerStoreHolderReleaser interface {
	ReleaseDeadPlayerStoreHolder(ctx context.Context, playerID, ownerEpoch uint64) error
	// ReadPlayerStoreHolder 普通读写权行判持有者用的三列;没有路由或写权行回 (nil, nil)。
	ReadPlayerStoreHolder(ctx context.Context, playerID uint64) (*dspb.PlayerStoreHolder, error)
	// ReleaseDeadPlayerStoreHolderIfUnchanged 写权行还是 seen 才释放;读之后有人认领过回 accountdirectory.ErrConflict。
	ReleaseDeadPlayerStoreHolderIfUnchanged(ctx context.Context, playerID, ownerEpoch uint64, seen *dspb.PlayerStoreHolder) error
}

// PlayerRouteStore 是玩家归属 / 落点映射的持久层(docs/design/player-route-mapping-durability-proposal.md §15)。
//
// 读写那一半由消费方 routing 定义(routing.RouteStore:路由器只需要它),这里再加 Close 让 ServiceContext 能收尾;
// *store.RouteStore 逐字满足,装配处不需要任何适配。用接口而不是具体类型,理由同上面几个 store:
// 单测可以注入假实现验证编排与 fail-closed 行为。
type PlayerRouteStore interface {
	routing.RouteStore
	Close() error
}

type ServiceContext struct {
	// 与所有业务池共用的本boot；main必须先关闭接纳并join真实工作，再Seal。
	Writer           authoritysql.WriterConfig
	Writers          map[string]authoritysql.WriterConfig
	RootAdmission    *drainproof.Session
	RelayAdmission   *drainproof.Session
	RelayIngress     *drainproof.Session
	DrainRuntime     *drainproof.Runtime
	lifecycleMu      sync.Mutex
	closeOnce        sync.Once
	closeErr         error
	closeCompleted   bool
	upstreamClosers  []interface{ Close() error }
	AccountDirectory accountdirectory.Directory
	// AccountDeletions 是账号注销在目录上的动作(docs/design/account-deletion.md §4),鉴权同 AccountDirectory(只认 login)。
	// 冷静期配置非法时为 nil,四个注销 RPC 回 Unavailable,ReadAccountDirectory 照常、不带注销状态。DeletionCoolingOff 随它一起装配。
	AccountDeletions   AccountDeletionStore
	DeletionCoolingOff time.Duration
	// AccountRealNames 是账号行上的实名列(docs/design/real-name-anti-addiction.md §5.1):写只认 login,按玩家读只认 payment。
	AccountRealNames AccountRealNameStore
	// ChannelIdentities 读写第三方渠道身份与玩家画像(content_guard / chat 用)。
	ChannelIdentities ChannelIdentityStore
	// ChannelIdentityAuth 验 GetPlayerChannelIdentity 的调用证明,只认 content_guard 与 chat(channelIdentityVerifier);
	// 两把密钥都缺时为 nil,该 RPC 回 Unavailable。
	ChannelIdentityAuth *serviceauth.Verifier
	// PaymentDirectoryAuth 验 go/payment 的调用证明,只给 GetAccountRealName 用;密钥缺失时为 nil,该 RPC 回 Unavailable。
	PaymentDirectoryAuth      *serviceauth.Verifier
	AccountDirectoryAuth      *serviceauth.Verifier
	SceneManagerDirectoryAuth *serviceauth.Verifier
	AccountRoleTrades         accountdirectory.RoleTrades
	AccountRoleTradeAuth      *serviceauth.Verifier
	RoleAdmissions            accountdirectory.Admissions
	RoleAdmissionAuth         *serviceauth.Verifier
	// RoleFenceStates、RoleAdmissionChecks、RoleFenceAuth 给 GetRoleFenceState、VerifyRoleAdmission 用。RoleRemovals 是删角的后台收尾,协调者缺席时为 nil。
	// RoleRefs 是陈旧账号角色索引的后台清理,RolePreparing 撤销没人重放的超时 PREPARING,都不依赖协调者。见 configureRoleFence。
	RoleFenceStates     RoleFenceStateReader
	RoleAdmissionChecks RoleAdmissionChecker
	RoleFenceAuth       *serviceauth.Verifier
	RoleRemovals        RoleRemovalResumer
	RoleRefs            RoleRefSweeper
	RolePreparing       RolePreparingAborter
	// RoleRenames 是角色改名(RenameRole RPC 与后台续做),只认 scene 的调用证明(RoleAdmissionAuth)。见 configureRoleFence。
	RoleRenames RoleRenamer
	// RoleAppearances 是角色永久外观的目录投影(UpdateRoleAppearance RPC)。认 scene 的调用证明(RoleAdmissionAuth)和
	// login 的调用证明(AccountDirectoryAuth):写进目录的值取自存档,调用方带来的值只当触发(server/account_role_appearance.go)。
	RoleAppearances RoleAppearanceUpdater
	// AccountTradableQuota 是阶段一账号级可交易装备材料配额同步(SyncAccountStage1Tradable RPC),只认 scene 的调用证明。
	AccountTradableQuota   AccountTradableQuotaStore
	PlayerRouteAuth        *serviceauth.Verifier // GetPlayerRoute 的调用证明,缺席时回 Unavailable
	roleFenceCoordinator   io.Closer
	stopRemovalResumer     func(context.Context) error
	accountDirectoryCloser interface{ Close() error }
	Config                 config.Config
	Router                 *routing.Router
	PlayerNameCache        *routing.PlayerNameCache // 只放可丢弃的读缓存;nil 时名字读写直接走库
	SnapshotStore          SnapshotStore
	TxLogStore             TransactionLogStore
	IdSegmentSource        IdSegmentSource
	rowIDSegments          []*idsegment.Client // player_snapshot、rollback_audit_log 的行号来源,Close 时关
	PlayerNameStore        PlayerNameStore     // nil = 名字注册表不可用,Reserve/Release/BatchGet 全部 fail-closed
	// PlayerRoleSeals 是释放预留态名字之前的证明(账号目录)。目录没装配起来时为 nil,ReleasePlayerName 一律 fail-closed。
	PlayerRoleSeals PlayerRoleSealer
	// Recall 是 GM 批量回收的 outbox。RecallReady 只有资产通道装配起来才为真,为假时执行回 ErrCodeRecallDisabled。
	Recall      RecallStore
	RecallReady bool
	RecallOpIDs idsegment.Source
	recall      *RecallChannel
	recallStore *store.RecallStore

	// PlayerStoreAssets、PlayerStoreProfiles、PlayerStoreHolders、PlayerStoreDisplays 在账号目录装配不起来时为 nil,
	// 对应的读回 Unavailable。
	PlayerStoreAssets   PlayerStoreAssetReader
	PlayerStoreProfiles PlayerStoreProfileReader
	PlayerStoreHolders  PlayerStoreHolderReleaser
	PlayerStoreDisplays PlayerStoreDisplayReader
	// PlayerRouteStore 是 player_route 的读写(已经注入进 Router,这里只为 Close 与 MissingStores 留一份引用)。
	// nil = 没装配起来,此时 Router 的读写一律 fail-closed。
	PlayerRouteStore PlayerRouteStore

	// MergedZones 是合服映射的缓存,GetPlayerHomeZone / BatchGetPlayerHomeZone / GetMergedZones 用它回答合服映射。
	// 真源是目录第 0 片的 zone_merged_into;每个新版本先发布进 etcd 副本再用,第 0 片读不到时按副本回答(merged_zone_copy.go)。
	// 构造时读一次,定时重读由 main 调 Start 开始,CloseAndReport 里停。
	// nil = 没有读到能用的映射(main 据 MergedZonesUnassembled 拒启)。
	MergedZones *placement.MergedZoneCache

	// MissingWriterGrants 是这一代缺写资格的逻辑库(写者注册时连不上的,docs/design/data-service-startup-isolation.md §7),升序。
	// 这些库这一代都关着;非空时 Ready 回错误。构造后只读。
	MissingWriterGrants []string
	// serving 在 RPC 端口能接受连接、节点注册完成之后置上(MarkServing)。
	serving atomic.Bool
	// lazyPools 是按需核对的池的名单:启动时连不上的池后台重核(StartLazyPoolRetry),还关着时不就绪(Ready)。
	lazyPools     *store.LazyPools
	stopLazyRetry func()
}

// lazyPoolRetryPoint 是后台重核的 goroutine 点位名(safego)。
const lazyPoolRetryPoint = "data_service.lazy_pool_retry"

// StartLazyPoolRetry 起后台重核:启动时连不上的目录片、流水库,不等第一次用到,每隔 store.LazyPoolRetryInterval 核一次,
// 集群恢复之后自己打开,进程自己变回就绪(docs/design/data-service-startup-isolation.md §6.1)。只读核对,不写库。
// main 通过启动自检之后调一次;CloseAndReport 在关池之前停它。
func (s *ServiceContext) StartLazyPoolRetry() {
	if s.lazyPools == nil || s.stopLazyRetry != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.stopLazyRetry = func() {
		cancel()
		<-done
	}
	safego.Go(lazyPoolRetryPoint, func() {
		defer close(done)
		ticker := time.NewTicker(store.LazyPoolRetryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.lazyPools.RetryClosed()
			}
		}
	})
}

// MissingDirectoryShardGrants 报告这一代缺不缺目录片的写资格。缺了时启动自检还可能过不了的只剩两种:全新空环境的空环境判据读不全,
// 以及 etcd 里还没有合服映射副本时读不到第 0 片(有副本就从副本起,docs/design/merged-zone-etcd-copy.md §4.4)。
// 写资格在 init 里定了,原地重启拿到的还是这一份,所以那两种要重建 Pod(data_service.go 的 errRebuildPod)。
func (s *ServiceContext) MissingDirectoryShardGrants() bool {
	for _, schema := range dirshard.DirectoryDBNames(s.Config.SnapshotMySQL.DBName, s.Config.Directory.Shards()) {
		if slices.Contains(s.MissingWriterGrants, schema) {
			return true
		}
	}
	return false
}

// autoMigrateTimeout 启动路径建表/补列的总时限。CreateOrUpdateTable 对存量大表的
// MODIFY COLUMN 会重建表,dev 库量小够用;生产不走这条路(Schema.AutoMigrate=false,
// 部署阶段跑 `data_service -migrate`,那条路不设时限)。
const autoMigrateTimeout = 5 * time.Minute

// mergedZoneInitialReadTimeout 是启动时读一次合服映射的时限:读 etcd 副本、读第 0 片、需要时发布,三步共用。
const mergedZoneInitialReadTimeout = 3 * time.Second

// MySQLConfigOf 把 yaml 的 SnapshotMySQL 段转成 store 的连接参数;main 的 -migrate 入口也用它。
// DBName 是基名,片库和流水库的名字由它派生(shared/dirshard)。
func MySQLConfigOf(c config.Config) store.MySQLConfig {
	return store.MySQLConfig{
		Host:          c.SnapshotMySQL.Host,
		User:          c.SnapshotMySQL.User,
		Password:      c.SnapshotMySQL.Password,
		DBName:        c.SnapshotMySQL.DBName,
		MaxOpenConn:   c.SnapshotMySQL.MaxOpenConn,
		MaxIdleConn:   c.SnapshotMySQL.MaxIdleConn,
		Backend:       authoritysql.Backend(c.SnapshotMySQL.Backend),
		LogicalShards: c.Directory.Shards(),
	}
}

// checkWriterSchemas 核写资格和要写的逻辑库:多出一份说明名册和配置不是同一次部署,拒绝;少的按升序回 missing。
// 少是因为写者注册跳过了当时连不上的库(docs/design/data-service-startup-isolation.md §7):缺的库这一代都关着、调用回不可用,
// 进程照常起、服务别的库,但不就绪(Ready);集群恢复之后重建这个 Pod,下一代补齐。
func checkWriterSchemas(writers map[string]authoritysql.WriterConfig, schemas []string) ([]string, error) {
	expected := make(map[string]bool, len(schemas))
	for _, schema := range schemas {
		expected[schema] = true
	}
	for schema := range writers {
		if !expected[schema] {
			return nil, fmt.Errorf("the writer boot grant covers logical database %s, which this config does not write: the roster and the config are not from the same deployment", schema)
		}
	}
	return authoritysql.MissingWriterGrants(writers, schemas), nil
}

// placementResolver 回答逻辑库当前的落点,*dbplacement.Watcher 满足它。单测换成替身。
type placementResolver interface {
	ResolvePlacement(logicalDB string) (addr string, version uint64, err error)
}

// requirePlacements 逐个问要写的逻辑库落点在哪,有一个解析不出就回错误。
// Watcher 会把问过的库记成「连过」,没有映射键的库从此上报版本 0,与它真实的落点相同,不影响 dbmove audit 的判断。
func requirePlacements(resolver placementResolver, schemas []string) error {
	for _, schema := range schemas {
		if _, _, err := resolver.ResolvePlacement(schema); err != nil {
			return fmt.Errorf("logical database %s has no usable placement: %w", schema, err)
		}
	}
	return nil
}

// MissingStores 返回没装配起来的依赖的名字(固定顺序):各个 MySQL store,外加发号器(id_issuer,不连 MySQL);全部就绪时返回 nil。
// main 在 Store.Required=true 时据此拒绝启动(见 config.StoreConfig)。
// 某个逻辑库启动时连不上不算缺:store 照常装配,那个库的池关着,用到时再核对(store.openCheckedPool)。
// 缺席只剩两种原因:配置非法,或者某个池连上了而核对不过。
func (s *ServiceContext) MissingStores() []string {
	var missing []string
	if s.AccountDirectory == nil || s.AccountDirectoryAuth == nil {
		missing = append(missing, "account_directory")
	}
	if s.SnapshotStore == nil {
		missing = append(missing, "snapshot")
	}
	if s.TxLogStore == nil {
		missing = append(missing, "transaction_log")
	}
	if s.IdSegmentSource == nil {
		missing = append(missing, "id_issuer")
	}
	if s.PlayerNameStore == nil {
		missing = append(missing, "player_name")
	}
	if s.PlayerRouteStore == nil {
		missing = append(missing, "player_route")
	}
	if s.Recall == nil {
		missing = append(missing, "recall")
	}
	return missing
}

// MergedZonesUnassembled 返回非 nil = 合服映射缓存没有装配起来(route store 或 etcd 副本的客户端没起来;或者启动时第 0 片和
// etcd 副本都给不出能用的映射,比如第 0 片读不到而副本还没有、第 0 片比副本旧,原因见此前的 ERROR)。
// main 据此**无条件**拒启,不看 Store.Required:没有映射就没法区分「没有合服」和「读不到」,带着它跑,每一次归属读都只能回 Unavailable。
func (s *ServiceContext) MergedZonesUnassembled() error {
	if s.MergedZones != nil {
		return nil
	}
	return errors.New("the merged zone cache is not assembled: neither directory shard 0 nor its etcd copy gave a usable mapping at startup")
}

// MarkServing 在节点注册完成(RPC 端口已经能接受连接)之后调,之后 Ready 才可能为真。
func (s *ServiceContext) MarkServing() { s.serving.Store(true) }

// Ready 是 /readyz 的判定(docs/design/data-service-startup-isolation.md §7.3):这一代缺写资格,或者 RPC 还没对外服务,都不算就绪。
// 不就绪的副本照常经 etcd 被发现、照常服务落在健康库上的请求;K8s 只是不把它算进就绪副本:滚动发布停在它这里,PDB 也把它当成不可用。
// 缺写资格只能靠重建 Pod 补齐,所以它不会自己变回就绪,也就是「集群恢复之后要重建哪些 Pod」的标记。
func (s *ServiceContext) Ready() error {
	if len(s.MissingWriterGrants) > 0 {
		return fmt.Errorf("this boot has no writer grant for %d logical database(s) %v; rebuild the pod after the cluster recovers",
			len(s.MissingWriterGrants), s.MissingWriterGrants)
	}
	// 启动时连不上、还没核对通过的库:后台每 store.LazyPoolRetryInterval 重核一次,恢复之后自己就绪。
	if closed := s.lazyPools.Closed(); len(closed) > 0 {
		return fmt.Errorf("logical database(s) %v have been unreachable since startup and stay closed; they are verified again every %v",
			closed, store.LazyPoolRetryInterval)
	}
	if !s.serving.Load() {
		return errors.New("the RPC server is not serving yet")
	}
	return nil
}

func NewServiceContext(c config.Config) *ServiceContext {
	return NewServiceContextWithAdmission(c, drainproof.New(), drainproof.New())
}

// 门禁必须在构造前确定；prepared SOURCE 与正常服务复用同一 SQL boot，不能运行中换 gate。
func NewServiceContextWithAdmission(c config.Config, root, relay *drainproof.Session) *ServiceContext {
	if root == nil || relay == nil || root == relay {
		panic("data_service missing independent SOURCE/RELAY admission gates")
	}
	resolved, err := c.ResolveGlobalAuthority(os.Getenv)
	if err != nil {
		panic(fmt.Sprintf("global SQL wiring rejected: %v", err))
	}
	c = resolved
	if err := validateGlobalCallerSecrets(os.Getenv); err != nil {
		panic(err.Error())
	}
	// PlayerName 段的零值**全是危险值**(CacheTTL=0 会让每次缓存回填都失败,
	// ReleaseWindow=0 会让建角失败后的条件释放什么都删不掉),而 go-zero 不下钻一个
	// 未出现的 optional 结构、填不了 default 标签。所以默认值在这里一次性补齐:
	// ServiceContext.Config 是 logic 层唯一的配置来源,规范化放在这里,读取点就不必
	// 各自兜底(那种兜底迟早有人漏掉,而漏掉的症状是缓存静默失效,没人会注意到)。
	c.PlayerName = c.PlayerName.Normalize()
	// RouteStore 段同理(零值 = 没配);合法性 main 启动时已校验,newPlayerRouteStore 还会再校验一次(非法就不装配)。
	c.RouteStore = c.RouteStore.Normalize()

	mysqlCfg := MySQLConfigOf(c)
	// 常驻进程:目录各片和流水库启动时连不上不算失败,那个库先关着,第一次用到时再核对,通过才给连接;
	// 连上了而核对不过照旧拒启(docs/design/data-service-startup-isolation.md)。-migrate 与工具走自己的装配,不置它。
	mysqlCfg.Lazy = true
	lazyPools := &store.LazyPools{}
	mysqlCfg.LazyPools = lazyPools
	var writerConfigs map[string]authoritysql.WriterConfig
	var writerConfig authoritysql.WriterConfig
	// missingGrants 是这一代缺写资格的逻辑库(checkWriterSchemas),非空时进程不就绪(Ready)。
	var missingGrants []string
	// 常驻进程没有 schema 凭据。历史上缺省启动迁移的行为在这里收口，
	// 显式要求自动迁移则拒启；未配置时仅使用部署阶段已准备的表。
	if c.Schema.AutoMigrate != nil && *c.Schema.AutoMigrate {
		panic("resident data_service forbids Schema.AutoMigrate; use the standalone -migrate deployment entry")
	}
	if mysqlCfg.Host != "" {
		// 全部 store 共用一个映射 Watcher,先于消费一次性写资格:etcd 读不到时不白烧 boot grant。
		dbPlacement, err := dbplacement.Start(context.Background(), c.SnapshotMySQL.DbPlacement)
		if err != nil {
			panic(fmt.Sprintf("data_service failed to read logical database placement: %v", err))
		}
		poolOptions := dbPlacement.OpenOptions()
		// 按逻辑库建连熔断:目录各片、流水库与按需打开的存档库经 MySQLConfig.ForSchema 共享这一份选项,
		// 单个集群失联时只快速拒绝落在它上面的逻辑库,不影响健康库(docs/design/data-service-breaker-per-logical-db.md §5.1)。
		mysqlCfg.PoolOptions = append(poolOptions[:len(poolOptions):len(poolOptions)], authoritysql.WithConnectGate(newLogicalDBConnectGate()))
		// 目录各片、流水库、存档库各一份写资格。
		writers, err := authoritysql.LoadWriterConfigs(os.Getenv)
		if err != nil {
			panic(fmt.Sprintf("data_service writer boot authorization rejected: %v", err))
		}
		schemas, err := c.WriterSchemas()
		if err != nil {
			panic(fmt.Sprintf("data_service invalid logical database list: %v", err))
		}
		missing, err := checkWriterSchemas(writers, schemas)
		if err != nil {
			panic(fmt.Sprintf("data_service %v", err))
		}
		if len(missing) > 0 {
			logx.Errorf("[startup] this boot has no writer grant for %d logical database(s) %v: the writer registration could not reach them; "+
				"they stay closed for this boot and the pod reports not ready; rebuild the pod after the cluster recovers", len(missing), missing)
		}
		authoritysql.ObserveMissingWriterGrants(len(missing))
		missingGrants = missing
		// 按需打开之后,开池时解析不出落点会被当成「连不上」、那个库先关着。可它是配置错误(映射是坏值,
		// 或指向本进程 SqlClusters 里没有的集群),所以在连任何库之前逐库问一次,当场拒启。没有映射时都连 DSN 里的地址,不用问。
		if dbPlacement != nil {
			if err := requirePlacements(dbPlacement, schemas); err != nil {
				panic(fmt.Sprintf("data_service %v", err))
			}
		}
		writerConfigs = writers
		// 一个 boot 的写者身份在每个库上相同,取哪一份都一样;按库名顺序取第一份有的(缺写资格的库跳过)。
		for _, schema := range schemas {
			if writer, ok := writers[schema]; ok {
				writerConfig = writer
				break
			}
		}
		mysqlCfg.Permission = authoritysql.Writer(writerConfig)
		mysqlCfg.PermissionFor = func(schema string) (authoritysql.Permission, error) {
			writer, ok := writers[schema]
			if !ok {
				// 常驻进程里这个库的池按关着装配(store.MySQLConfig.Closed),不算装配失败。
				return authoritysql.Permission{}, fmt.Errorf("%w: %s", store.ErrNoWriterGrant, schema)
			}
			return authoritysql.Writer(writer), nil
		}
	}
	schemaReady := true
	logx.Info("[ServiceContext] Resident startup only verifies table shapes read-only; schema must be pre-created by the standalone -migrate entry")

	var (
		snapshotStore       SnapshotStore
		transactionLogStore TransactionLogStore
		idSegmentSource     IdSegmentSource
		rowIDSegments       []*idsegment.Client
		playerNameStore     PlayerNameStore
		// nameRegistry 是同一个名字 store 的具体类型:账号目录建角绑定名字、删角释放名字要它(ConfigurePlayerNames)。
		nameRegistry *store.PlayerNameStore
	)
	// 发号器不依赖 MySQL。这里只校验配置、不连 etcd:etcd 暂时不可达时进程照常起,
	// 只有真要预留新块的那次领段才会失败,恢复后自动好。
	if issuer, err := NewIdIssuer(c); err != nil {
		logx.Errorf("[ServiceContext] id issuer init failed (AllocateIdSegment disabled): %v", err)
	} else {
		idSegmentSource = issuer
	}
	if schemaReady {
		// 流水和快照写入量大,在单独的流水库,不和目录抢闸门和写入。
		if ledgerCfg, err := mysqlCfg.ForSchema(dirshard.LedgerDBName(mysqlCfg.DBName)); err != nil {
			logx.Errorf("[ServiceContext] ledger database unavailable (rollback, recall and query disabled): %v", err)
		} else {
			if ss, err := store.NewSnapshotStore(ledgerCfg); err != nil {
				logx.Errorf("[ServiceContext] snapshot store init failed (rollback disabled): %v", err)
			} else if ss != nil {
				snapshotStore = ss
				rowIDSegments = useSnapshotRowIDs(ss, idSegmentSource)
			}

			if txLog, err := store.NewTransactionLogStore(ledgerCfg); err != nil {
				logx.Errorf("[ServiceContext] transaction log store init failed (recall/query disabled): %v", err)
			} else if txLog != nil {
				transactionLogStore = txLog
			}
		}

		// 名字注册表用**独立连接池**(每片一个):建角路径上每次都有同步写,与别的 store 共用连接时会互相拖慢。
		// 只覆盖池大小,库/账号不变。
		//
		// 配置非法时**不装配**(nil),而不是纠正成默认值:那三个时间窗里有一个是安全
		// 边界(ReleaseWindow),被悄悄放宽了谁都不知道;nil 的症状是建角当场全线拒绝,
		// 启动日志里写清楚是哪个键 —— 这正是 fail-closed 该有的样子。
		if err := c.PlayerName.Validate(); err != nil {
			logx.Errorf("[ServiceContext] player name store init failed (CreatePlayer disabled): invalid PlayerName config: %v", err)
		} else {
			nameCfg := mysqlCfg
			nameCfg.MaxOpenConn = c.PlayerName.MaxOpenConn
			nameCfg.MaxIdleConn = c.PlayerName.MaxIdleConn
			if names, err := store.NewPlayerNameStore(nameCfg); err != nil {
				logx.Errorf("[ServiceContext] player name store init failed (CreatePlayer disabled): %v", err)
			} else if names != nil {
				playerNameStore = names
				nameRegistry = names
				logx.Infof("[ServiceContext] player name registry ready: release_window=%v cache_ttl=%v negative_cache_ttl=%v",
					c.PlayerName.ReleaseWindow, c.PlayerName.CacheTTL, c.PlayerName.NegativeCacheTTL)
			}
		}
	}
	var directory *store.AccountDirectoryStore
	var directoryAuth *serviceauth.Verifier
	if schemaReady {
		// 池上限非法时不装配(不纠正成默认值,理由见 config.AccountDirectoryConfig.MaxOpenConn):MissingStores 带上 account_directory,
		// 全球服务恒为 Store.Required=true,main 拒启。
		if auth, err := serviceauth.New(map[string]string{"login": os.Getenv(accountdirectory.SecretEnv)}); err != nil {
			logx.Errorf("[account-directory] internal caller key is unavailable; account directory RPCs disabled")
		} else if maxOpen, err := c.AccountDirectory.PoolMaxOpenConn(); err != nil {
			logx.Errorf("[account-directory] invalid AccountDirectory config; account directory RPCs disabled: %v", err)
		} else if ds, err := store.NewAccountDirectoryStore(mysqlCfg, mysqlCfg.Backend, c.AccountDirectory.MaxRoles(), maxOpen); err != nil {
			logx.Errorf("[account-directory] SQL store init failed: %v", err)
		} else {
			if err := ds.ConfigurePlayerStores(c.AccountDirectory.RoleTradeSQLProof.AllowedStorageIDs, store.PlayerStorePoolOptions{
				MaxOpenConn:     c.Directory.StoragePools.MaxOpenConn,
				MaxIdleConn:     c.Directory.StoragePools.MaxIdleConn,
				ConnMaxIdleTime: time.Duration(c.Directory.StoragePools.ConnMaxIdleSeconds) * time.Second,
			}); err != nil {
				_ = ds.Close()
				logx.Errorf("[account-directory] player store pools unavailable: %v", err)
			} else {
				directory = ds
				directoryAuth = auth
			}
		}
	}

	// player_route 的库(docs/design/player-route-mapping-durability-proposal.md §15)。失败只记 ERROR、保持 nil:
	// 路由读写届时 fail-closed,Store.Required=true 时 MissingStores 带上 "player_route",main 拒启;
	// 合服映射缓存也跟着装配不起来,main 据 MergedZonesUnassembled 无论 Store.Required 都拒启。
	//
	// 判空之后才赋给接口(「nil 接口陷阱」:把 nil 的 *store.RouteStore 直接转成接口,就是「非 nil 接口包着 nil 指针」,
	// 判空拦不住、调用即 panic)。routerStore 同理:Router 的 RouteStore 是另一个接口类型。
	routeStore := newPlayerRouteStore(c, mysqlCfg, directory)
	var (
		playerRouteStore PlayerRouteStore
		routerStore      routing.RouteStore
	)
	if routeStore != nil {
		playerRouteStore = routeStore
		routerStore = routeStore
	}

	var upstreamClosers []interface{ Close() error }

	// 名字读缓存走控制集群(ControlRedis,键守卫 ControlClusterKeys;docs/design/redis-cluster-all-domains-20261110.md §4.8)。
	// 建句柄不拨号;配置不合法就拒启,与原 go-zero MustNewRedis 同口径。句柄随服务关闭。
	nameCacheRedis, err := clusterredis.New(c.EffectiveControlRedis(), clusterredis.ControlClusterKeys)
	if err != nil {
		panic(fmt.Sprintf("data_service cannot build the player name cache client (ControlRedis): %v", err))
	}
	upstreamClosers = append(upstreamClosers, nameCacheRedis)

	// 合服映射的 etcd 副本(docs/design/merged-zone-etcd-copy.md):建不出来只记 ERROR,缓存随之装配不起来,main 拒启。
	mergedZoneEtcd, mergedZoneCopies, err := openMergedZoneCopies(c)
	if err != nil {
		logx.Errorf("[ServiceContext] etcd copy of the merged zone mapping unavailable: %v", err)
	} else {
		upstreamClosers = append(upstreamClosers, mergedZoneEtcd)
	}

	s := &ServiceContext{
		upstreamClosers:      upstreamClosers,
		Writer:               writerConfig,
		Writers:              writerConfigs,
		RootAdmission:        root,
		RelayAdmission:       relay,
		RelayIngress:         drainproof.New(),
		Config:               c,
		Router:               routing.NewRouter(routerStore),
		PlayerNameCache:      routing.NewPlayerNameCache(nameCacheRedis),
		SnapshotStore:        snapshotStore,
		AccountDirectoryAuth: directoryAuth,
		TxLogStore:           transactionLogStore,
		IdSegmentSource:      idSegmentSource,
		rowIDSegments:        rowIDSegments,
		PlayerNameStore:      playerNameStore,
		PlayerRouteStore:     playerRouteStore,
		MergedZones:          newMergedZoneCache(c, routeStore, mergedZoneCopies),
		MissingWriterGrants:  missingGrants,
		lazyPools:            lazyPools,
	}
	if auth, err := serviceauth.New(map[string]string{accountdirectory.RouteCaller: os.Getenv(accountdirectory.RouteSecretEnv)}); err != nil {
		logx.Errorf("[player-route] %s is unavailable; GetPlayerRoute disabled", accountdirectory.RouteSecretEnv)
	} else {
		s.PlayerRouteAuth = auth
	}
	if directory != nil {
		s.AccountDirectory = directory
		if coolingOff, err := c.AccountDirectory.DeletionCoolingOff(); err != nil {
			logx.Errorf("[account-deletion] invalid AccountDirectory config; account deletion RPCs disabled: %v", err)
		} else {
			s.AccountDeletions = directory
			s.DeletionCoolingOff = coolingOff
			logx.Infof("[account-deletion] account deletion enabled: cooling_off=%s", coolingOff)
		}
		s.AccountRealNames = directory
		s.ChannelIdentities = directory
		s.ChannelIdentityAuth = channelIdentityVerifier(os.Getenv)
		if auth, err := serviceauth.New(map[string]string{accountdirectory.PaymentCaller: os.Getenv(accountdirectory.PaymentSecretEnv)}); err != nil {
			logx.Errorf("[real-name] %s unavailable; GetAccountRealName disabled", accountdirectory.PaymentSecretEnv)
		} else {
			s.PaymentDirectoryAuth = auth
		}
		s.accountDirectoryCloser = directory
		s.PlayerStoreAssets = directory
		s.PlayerStoreProfiles = directory
		s.PlayerStoreHolders = directory
		s.PlayerStoreDisplays = directory
		// 名字行「预留 → 绑定」(docs/design/guild-phase2/03-names.md §3.4a):目录建角提交之后绑定、删角之后释放,
		// ReleasePlayerName 释放预留态之前由目录证明角色永远不会提交。两边用同一份 mysqlCfg 开,是同一组目录逻辑库。
		directory.ConfigurePlayerNames(nameRegistry)
		// 绑定、删角收尾没做完时计数告警,补回或删掉名字行之后删名字缓存(directory_events.go)。
		s.configureDirectoryObservers(directory)
		s.PlayerRoleSeals = directory
		var verifier store.RoleFreezeVerifier
		if c.AccountDirectory.RoleTradeSQLProof.Enabled {
			if v, err := store.NewSQLRoleFreezeVerifier(directory, c.AccountDirectory.RoleTradeSQLProof.AllowedStorageIDs); err != nil {
				logx.Errorf("[account-role-trade] SQL proof storage allowlist invalid; Confirm disabled")
			} else {
				verifier = v
			}
		} else {
			logx.Info("[account-role-trade] explicit SQL proof configuration absent; Confirm disabled")
		}
		s.configureRecall(c, mysqlCfg, directory, os.Getenv)
		s.configureRoleFence(c, directory, os.Getenv)
		s.AccountRoleTrades = store.NewAccountRoleTradeStore(directory, verifier)
		s.RoleAdmissions = store.NewAccountRoleAdmissionStore(directory)
		if auth, err := serviceauth.New(map[string]string{"scene_manager": os.Getenv("MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE_MANAGER")}); err != nil {
			logx.Error("[account-directory] scene_manager dedicated read-only key unavailable; only its Lookup is disabled")
		} else {
			s.SceneManagerDirectoryAuth = auth
		}
		if auth, err := serviceauth.New(map[string]string{"scene": os.Getenv(accountdirectory.SceneSecretEnv)}); err != nil {
			logx.Errorf("[role-admission] internal scene key unavailable; admission/drain RPCs disabled")
		} else {
			s.RoleAdmissionAuth = auth
		}
		if auth, err := serviceauth.New(map[string]string{"trade": os.Getenv(accountdirectory.TradeSecretEnv)}); err != nil {
			logx.Errorf("[account-role-trade] internal trade key unavailable; role trade RPCs disabled")
		} else {
			s.AccountRoleTradeAuth = auth
		}
	}
	return s
}

// useSnapshotRowIDs 给 player_snapshot、rollback_audit_log 接上行号来源:直接调本进程的发号器,不走 RPC。
// 发号器不可用时不接,这两张表的插入返回 ErrNoRowIDSource,快照消费者停在当前 offset,修好重启后接着落。
func useSnapshotRowIDs(ss *store.SnapshotStore, issuer IdSegmentSource) []*idsegment.Client {
	if issuer == nil {
		logx.Errorf("[ServiceContext] id issuer unavailable: player_snapshot and rollback_audit_log inserts will fail until it is fixed")
		return nil
	}
	snapshots, err := newRowIDSegment(issuer, snapshotRowBizTag)
	if err != nil {
		logx.Errorf("[ServiceContext] snapshot row id segment init failed: %v", err)
		return nil
	}
	audits, err := newRowIDSegment(issuer, rollbackAuditBizTag)
	if err != nil {
		snapshots.Close()
		logx.Errorf("[ServiceContext] rollback audit row id segment init failed: %v", err)
		return nil
	}
	ss.UseRowIDs(snapshots, audits)
	return []*idsegment.Client{snapshots, audits}
}

func newRowIDSegment(issuer IdSegmentSource, bizTag string) (*idsegment.Client, error) {
	return idsegment.New(issuer.Allocate, idsegment.Options{
		BizTag:  bizTag,
		Step:    rowIDSegmentStep,
		MinStep: rowIDSegmentMinStep,
		MaxStep: rowIDSegmentMaxStep,
	})
}

// newMergedZoneCache 装配合服映射缓存:真源是 route store 的第 0 片,第 0 片读不到时按 etcd 副本(merged_zone_copy.go)。
// 启动读一次,两边都给不出能用的映射(含 rs、copies 为 nil)只记 ERROR、回 nil,由 main 据 MergedZonesUnassembled 拒启。
// 两个入参都是具体类型:nil 指针转成接口就是「非 nil 接口包着 nil 指针」,判空拦不住。
func newMergedZoneCache(c config.Config, rs *store.RouteStore, copies *mergedzonecopy.EtcdCopies) *placement.MergedZoneCache {
	if rs == nil {
		logx.Errorf("[ServiceContext] merged zone cache not assembled: the route store is not assembled, see the route store error above")
		return nil
	}
	if copies == nil {
		logx.Errorf("[ServiceContext] merged zone cache not assembled: the etcd copy is unavailable, see the error above")
		return nil
	}
	return loadMergedZoneCache(&mergedZoneSource{truth: rs, copies: copies}, time.Duration(c.RouteStore.MergedZoneRefreshSec)*time.Second)
}

// loadMergedZoneCache 是 newMergedZoneCache 读数的那一半(单测注入假的真源与副本)。指标名 merged_zone_refresh_total{result}。
func loadMergedZoneCache(source *mergedZoneSource, interval time.Duration) *placement.MergedZoneCache {
	metrics.PrimeMergedZoneRefresh()
	ctx, cancel := context.WithTimeout(context.Background(), mergedZoneInitialReadTimeout)
	defer cancel()
	cache, err := placement.NewMergedZoneCache(ctx, source.read, placement.MergedZoneCacheOptions{
		Interval:  interval,
		OnRefresh: observeMergedZoneRefresh,
		OnChange: func(zones *placement.MergedZones) {
			logx.Infof("[MergedZoneCache] mapping changed: %d merged zone(s)", len(zones.Merges()))
		},
	})
	if err != nil {
		logx.Errorf("[ServiceContext] merged zone cache not assembled: %v", err)
		return nil
	}
	return cache
}

// observeMergedZoneRefresh 记一次定时重读的结局。失败时缓存保留旧值继续回答,这里只留痕。
func observeMergedZoneRefresh(err error) {
	if err != nil {
		metrics.ObserveMergedZoneRefresh(metrics.MergedZoneRefreshError)
		logx.Errorf("[MergedZoneCache] refresh failed, keeping the previous mapping: %v", err)
		return
	}
	metrics.ObserveMergedZoneRefresh(metrics.MergedZoneRefreshOK)
}

// newPlayerRouteStore 装配 player_route 的读写。配置非法、开库失败或空环境判据不过时只记 ERROR、回 nil。
//
// 连接参数用目录(MySQLConfigOf),池大小覆盖为 RouteStore 段的值,每片一个池 —— route store 的会话变量(RC + 锁等待 1s)
// 不能带给别的 store,所以它总是自己开池(store.NewRouteStore)。写者标识 "data_service@{hostname}" 写进
// player_route.updated_by,排障时能看出是哪个副本写的;hostname 取不到时 NewRouteWriterID 用 "unknown"。
// directory 回答空环境判据里的角色历史,没有它判不了,不装配。
// 返回具体类型(失败为 nil):同一个实例要交给 Router 与 ServiceContext 两个接口,调用方判空之后再分别赋值。
func newPlayerRouteStore(c config.Config, mysqlCfg store.MySQLConfig, directory *store.AccountDirectoryStore) *store.RouteStore {
	if directory == nil {
		logx.Errorf("[ServiceContext] route store init failed (RegisterPlayerZone will fail closed): the account directory is not assembled, see the error above")
		return nil
	}
	if err := c.RouteStore.Validate(); err != nil {
		logx.Errorf("[ServiceContext] route store init failed (RegisterPlayerZone will fail closed): invalid RouteStore config: %v", err)
		return nil
	}
	routeCfg := mysqlCfg
	routeCfg.MaxOpenConn = c.RouteStore.MaxOpenConn
	routeCfg.MaxIdleConn = c.RouteStore.MaxIdleConn
	host, err := os.Hostname()
	if err != nil {
		logx.Errorf("[ServiceContext] os.Hostname failed, route writer id falls back to unknown: %v", err)
	}
	rs, err := store.NewRouteStore(routeCfg, store.RouteStoreOptions{
		Writer: store.NewRouteWriterID("data_service", host),
	})
	if err != nil {
		logx.Errorf("[ServiceContext] route store init failed (RegisterPlayerZone will fail closed; %s): %v", store.OpenRouteStoreHint("<yaml>", err), err)
		return nil
	}
	if err := checkEmptyRouteBootstrap(context.Background(), rs, directory, c.AccountDirectory.RoleTradeSQLProof.AllowedStorageIDs); err != nil {
		_ = rs.Close()
		logx.Errorf("[route-bootstrap] global route startup rejected: %v", err)
		return nil
	}
	logx.Infof("[ServiceContext] route store ready: max_open_conn=%d max_idle_conn=%d", c.RouteStore.MaxOpenConn, c.RouteStore.MaxIdleConn)
	return rs
}

// SQLPoolSamples 是 /metrics 的连接池快照来源(shared/sqlpoolstats.Source,G2b):只报装配成功的 store,一个 store 一个池,
// 类别即 store 名(metrics.Pool*)。字段在 NewServiceContext 之后不再写,
// 抓取时并发读是安全的;sql.DB.Stats 只取一把内存锁,不做 I/O。
func (s *ServiceContext) SQLPoolSamples() []sqlpoolstats.Sample {
	if s == nil {
		return nil
	}
	return sqlPoolSamples(s.namedStores(), store.DBStatsOf)
}

// 两份本地预留记录的键。生产在两套 etcd 上,dev 可以在同一套上,所以键名也要不同。
// 登记处的键由 idissuer.RegistryKey 给出(/id_registry/v1/region/NN),和这两个键也不同。
const (
	idIssuerPrimaryKey   = "/id_issuer/counter/primary"
	idIssuerSecondaryKey = "/id_issuer/counter/secondary"
)

// envExpectedIdRegion 是部署脚本注入的发号器地域码(k8s_deploy.ps1 的 -IdIssuerRegion,缺省等于 -Region;
// 换码之后两者不同,见 docs/ops/id-issuer-runbook.md §4.5)。
const envExpectedIdRegion = "MMORPG_ID_ISSUER_EXPECTED_REGION"

// checkExpectedRegion 比部署参数和配置里的地域码。staging、prod 的配置来自运维预置的 Secret,抄错了不报错,只会和别的地域撞号。
// 本机路径没有这个环境变量,不比。
func checkExpectedRegion(expected string, region uint32) error {
	if expected != "" && expected != fmt.Sprint(region) {
		return fmt.Errorf("IdSegment.Issuer.Region = %d but the deployment's id issuer region (-IdIssuerRegion, defaults to -Region) is %s: fix the runtime config", region, expected)
	}
	return nil
}

// NewIdIssuer 按配置装配发号器。只校验配置、读登记处的 TLS 证书文件,不连 etcd。服务启动和 -id-issuer-init 等运维入口共用。
// 配置里的地域码要和部署注入的一致(checkExpectedRegion)。
func NewIdIssuer(c config.Config) (*idissuer.Issuer, error) {
	if err := checkExpectedRegion(os.Getenv(envExpectedIdRegion), c.IdSegment.Issuer.Region); err != nil {
		return nil, err
	}
	return newIdIssuer(c)
}

// NewIdIssuerForRegionCode 装配一个操作指定地域码的发号器,只给运维入口用(data_service -id-issuer-retire-code):
// 给别的码补墓碑、跳过下一个可认领的码、退役一个已经不在的地域。操作的本来就不是本地域的码,所以不和部署注入的地域码比。
// 它用的仍是本环境的两套 etcd 和部署身份:码还在用时,本地记录属于别的地域,绑定核对照样拒绝,除非显式 unbound。
func NewIdIssuerForRegionCode(c config.Config, code uint32) (*idissuer.Issuer, error) {
	c.IdSegment.Issuer.Region = code
	return newIdIssuer(c)
}

// newIdIssuer 是装配本身:地域码范围、档位、三组 etcd 地址、登记处 TLS、部署身份读取器。
func newIdIssuer(c config.Config) (*idissuer.Issuer, error) {
	if c.IdSegment.Issuer.Region > uint32(idissuer.MaxRegion) {
		return nil, fmt.Errorf("IdSegment.Issuer.Region = %d exceeds %d", c.IdSegment.Issuer.Region, idissuer.MaxRegion)
	}
	// 地域码 0 只给 dev、test。Region 是可选字段,漏写就是 0;生产也能用 0 的话,两个地域都漏写时 ID 会撞,而且不报错。
	if c.IdSegment.Issuer.Region == 0 && c.Mode != service.DevMode && c.Mode != service.TestMode {
		return nil, fmt.Errorf("IdSegment.Issuer.Region must be 1..%d when Mode=%q: 0 is reserved for dev and test", idissuer.MaxRegion, c.Mode)
	}
	// 两套独立 etcd 是强规定(AGENTS §7)。AllowAutoSeed 会让三份记录回落到同一套,只有 dev、test 能开。
	if c.IdSegment.AllowAutoSeed && c.Mode != service.DevMode && c.Mode != service.TestMode {
		return nil, fmt.Errorf("IdSegment.AllowAutoSeed=true requires Mode=dev or test, got %q", c.Mode)
	}
	primaryHosts, secondaryHosts, registryHosts, err := c.IdSegment.IssuerEndpoints(c.Etcd.Hosts)
	if err != nil {
		return nil, err
	}
	// 登记处只走双向 TLS(生产);dev、test 的登记处是本地 etcd 上的键,不开 TLS。证书在建任何连接之前读,错了在装配时就报。
	registryTLSFiles, err := c.IdSegment.RegistryTLSFiles()
	if err != nil {
		return nil, err
	}
	var registryTLS *tls.Config
	if registryTLSFiles.CAFile != "" {
		if registryTLS, err = idissuer.LoadRegistryTLS(registryTLSFiles.CAFile, registryTLSFiles.CertFile, registryTLSFiles.KeyFile); err != nil {
			return nil, err
		}
	}
	primary, err := idissuer.NewEtcdStore(primaryHosts, idIssuerPrimaryKey)
	if err != nil {
		return nil, err
	}
	secondary, err := idissuer.NewEtcdStore(secondaryHosts, idIssuerSecondaryKey)
	if err != nil {
		return nil, errors.Join(err, primary.Close())
	}
	registry, err := idissuer.NewEtcdRegistry(registryHosts, registryTLS)
	if err != nil {
		return nil, errors.Join(err, primary.Close(), secondary.Close())
	}
	// 地域码绑定到本部署环境(K8s 集群)的身份,运行期从集群读(internal/clusteridentity);dev 不核绑定,不读。
	// 这里只接上读取器、不读:构造不做 IO,第一次预留或运维操作才读,读不到那一次失败,不写任何记录。
	// 同一个读取器还给出 API server 的时钟,登记处丢码重新登记时和本机时钟取较晚的那个。
	var deployment func(context.Context) (string, error)
	var referenceNow func(context.Context) (time.Time, error)
	if !c.IdSegment.AllowAutoSeed {
		cluster := clusteridentity.InCluster()
		deployment, referenceNow = cluster.Read, cluster.Now
	}
	issuer, err := idissuer.New(idissuer.Options{
		Primary:        primary,
		Secondary:      secondary,
		Registry:       registry,
		Region:         uint8(c.IdSegment.Issuer.Region),
		AllowBootstrap: c.IdSegment.AllowAutoSeed,
		Tags:           c.IdSegment.EffectiveTags(),
		Deployment:     deployment,
		ReferenceNow:   referenceNow,
		OnReserve:      metrics.ObserveIdIssuerReserve,
	})
	if err != nil {
		return nil, errors.Join(err, primary.Close(), secondary.Close(), registry.Close())
	}
	return issuer, nil
}

// namedStores 列出用 SQL 连接池的 store 与各自的池类别(固定顺序)。单测据此核对「哪个字段报成哪个类别」。
func (s *ServiceContext) namedStores() []namedStore {
	return []namedStore{
		{pool: metrics.PoolSnapshot, store: s.SnapshotStore},
		{pool: metrics.PoolTransactionLog, store: s.TxLogStore},
		{pool: metrics.PoolRecall, store: s.Recall},
		{pool: metrics.PoolPlayerName, store: s.PlayerNameStore},
		{pool: metrics.PoolPlayerRoute, store: s.PlayerRouteStore},
	}
}

// namedStore 是一个 store 与它的池类别。store 是接口字段转成的 any:接口为 nil 时 any 也是 nil,
// DBStatsOf 返回 false;单测的假实现不命中 DBStatsOf 的类型分支,同样跳过。
type namedStore struct {
	pool  string
	store any
}

// sqlPoolSamples 是 SQLPoolSamples 的纯逻辑部分;statsOf 显式传入,单测用假实现(真 store 的 db 字段在包外造不出来)。
func sqlPoolSamples(stores []namedStore, statsOf func(any) (sql.DBStats, bool)) []sqlpoolstats.Sample {
	samples := make([]sqlpoolstats.Sample, 0, len(stores))
	for _, ns := range stores {
		stats, ok := statsOf(ns.store)
		if !ok {
			continue
		}
		samples = append(samples, sqlpoolstats.Sample{Pool: ns.pool, Stats: stats})
	}
	return samples
}

// BindDrainRuntime 只认已消费的 Writer 身份；进程所有池与角色共用该 boot，不重读 grant。
func (s *ServiceContext) BindDrainRuntime(runtime *drainproof.Runtime) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if runtime == nil || s.DrainRuntime != nil || s.RootAdmission == nil || s.RelayAdmission == nil ||
		runtime.Seed("SOURCE") == nil || runtime.Seed("RELAY") == nil {
		return drainproof.ErrHold
	}
	if err := runtime.BindBoot(s.Writer.InstanceID(), s.Writer.WriterKey()); err != nil {
		return err
	}
	s.DrainRuntime = runtime
	return nil
}

// CloseRootAndRelayIngress 是 worker 可同步调用的止血接缝；不等待 worker 自身，也不关闭已接受工作需要的池。
func (s *ServiceContext) CloseRootAndRelayIngress() {
	if s.RootAdmission != nil {
		s.RootAdmission.CloseAdmission()
	}
	if s.RelayIngress != nil {
		s.RelayIngress.CloseAdmission()
	}
}

// Close 保留旧入口，但不能把未完成的关闭结果吞成成功或提前销毁 SQL。
func (s *ServiceContext) Close() {
	if err := s.CloseAndReport(); err != nil {
		logx.Errorf("data_service shutdown HOLD, retaining pending owner/SQL: %v", err)
	}
}

// CloseAndReport 只释放已经由进程 owner 真实 join 的资源；超时、未知或角色未关闭时保留池。
func (s *ServiceContext) CloseAndReport() error {
	if s == nil {
		return nil
	}
	s.lifecycleMu.Lock()
	if s.closeCompleted {
		previous := s.closeErr
		s.lifecycleMu.Unlock()
		return previous
	}
	s.lifecycleMu.Unlock()
	if s.RootAdmission == nil || s.RelayAdmission == nil || s.RelayIngress == nil ||
		!s.RootAdmission.Closed() || !s.RelayAdmission.Closed() || !s.RelayIngress.Closed() ||
		s.RootAdmission.Pending() != 0 || s.RelayAdmission.Pending() != 0 || s.RelayIngress.Pending() != 0 {
		return drainproof.ErrHold
	}
	for _, gate := range []*drainproof.Session{s.RootAdmission, s.RelayIngress, s.RelayAdmission} {
		if err := gate.Wait(context.Background()); err != nil {
			return err
		}
	}
	s.closeOnce.Do(func() {
		// 先停合服映射的定时重读:它读 route store 的池和 etcd 副本(副本的客户端在 upstreamClosers 里),关了之后的那一拍只会报假故障。
		s.MergedZones.Stop()
		// 同理先停关着的池的后台重核:它用写资格建连核对,要在封写资格、关池之前停下。
		if s.stopLazyRetry != nil {
			s.stopLazyRetry()
		}
		for _, writer := range s.Writers {
			writer.Seal()
		}
		for _, closer := range s.upstreamClosers {
			if closer != nil {
				s.closeErr = errors.Join(s.closeErr, closer.Close())
			}
		}
		if s.roleFenceCoordinator != nil {
			s.closeErr = errors.Join(s.closeErr, s.roleFenceCoordinator.Close())
		}
		if s.accountDirectoryCloser != nil {
			s.closeErr = errors.Join(s.closeErr, s.accountDirectoryCloser.Close())
		}
		for _, segment := range s.rowIDSegments {
			segment.Close()
		}
		if s.SnapshotStore != nil {
			s.closeErr = errors.Join(s.closeErr, s.SnapshotStore.Close())
		}
		if s.TxLogStore != nil {
			s.closeErr = errors.Join(s.closeErr, s.TxLogStore.Close())
		}
		if s.recall != nil {
			s.closeErr = errors.Join(s.closeErr, s.recall.closeResources())
		}
		if s.Recall != nil {
			s.closeErr = errors.Join(s.closeErr, s.Recall.Close())
		}
		if s.IdSegmentSource != nil {
			s.closeErr = errors.Join(s.closeErr, s.IdSegmentSource.Close())
		}
		if s.PlayerNameStore != nil {
			s.closeErr = errors.Join(s.closeErr, s.PlayerNameStore.Close())
		}
		if s.PlayerRouteStore != nil {
			s.closeErr = errors.Join(s.closeErr, s.PlayerRouteStore.Close())
		}
		if s.closeErr != nil {
			s.RelayAdmission.Hold()
		}
		s.lifecycleMu.Lock()
		s.closeCompleted = true
		s.lifecycleMu.Unlock()
	})
	return s.closeErr
}
