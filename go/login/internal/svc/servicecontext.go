package svc

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	pb "proto/common/database"
	"shared/drainproof"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/panjf2000/ants/v2"
	"github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/zrpc"
	clientv3 "go.etcd.io/etcd/client/v3"

	"login/internal/config"
	"login/internal/kafka"
	"login/internal/logic/pkg/accountdeletion"
	"login/internal/logic/pkg/homezone"
	"login/internal/logic/pkg/loginqueue"
	"login/internal/logic/pkg/node"
	"login/internal/logic/pkg/passportsession"
	"login/internal/logic/pkg/playernamereg"
	"login/internal/logic/pkg/token"
	"login/internal/logic/pkg/zonepolicy"
	login_proto "proto/common/base"
	kafkapb "proto/contracts/kafka"
	dspb "proto/data_service"
	plpb "proto/player_locator"
	smpb "proto/scene_manager"
	"shared/accountdirectory"
	"shared/cellroute"
	"shared/clientendpoint"
	"shared/clusterredis"
	"shared/contentguard"
	"shared/generated/table"
	"shared/idsegment"
	"shared/playerredis"
	"shared/safego"
	"shared/tablebundle"
	"time"
)

type ServiceContext struct {
	lifecycleMu        sync.Mutex
	sourceMu           sync.Mutex
	rootAdmission      *drainproof.Session
	enterChains        *drainproof.Session
	stopOnce           sync.Once
	stopErr            error
	background         sync.WaitGroup
	backgroundCancel   context.CancelFunc
	backgroundDone     chan struct{}
	backgroundWait     sync.Once
	queueStarted       bool
	idSegmentNeverUsed bool
	idSegmentFrontier  []byte
	AccountDirectory   accountdirectory.Directory
	// AccountDeletions 与 AccountDirectory 是同一个目录客户端,多出账号注销那几个调用(docs/design/account-deletion.md);
	// AccountDeletion 编排申请、撤销与执行者。见 account_deletion.go 的 initAccountDeletion。单测替身不设时都为 nil。
	AccountDeletions accountdirectory.Deletions
	AccountDeletion  *accountdeletion.Service
	// RoleAppearances 请 data_service 把角色存档里已提交的永久外观投影到账号目录,与 AccountDirectory 是同一个目录客户端。
	// 只在目录副本说外观在删除名单里、要隐藏角色或拒绝进游戏之前用(clientplayerlogin/removed_appearance_recheck.go)。
	// 单测替身不设时为 nil:那时不对账,按副本判断。
	RoleAppearances accountdirectory.RoleAppearanceProjector
	// PassportSessions 把官方通行证里的改密、封禁、删除落到游戏登录上:登录与刷新前核对、通行证回调时吊销并踢线
	// (docs/design/official-passport-registration.md §3.6、§3.7)。没配通行证或没配管理凭据(只有 dev/test 允许)时为 nil,
	// 那时这些都不做,注销也不删通行证用户。
	PassportSessions *passportsession.Enforcer
	// ControlRedis 是控制集群句柄(shared/clusterredis,ControlClusterKeys 键策略;2026-11-12 取代不带守卫的 RedisClient):
	// gate 排空 / 已排空 / 停写标记(gm 族),以及排队(loginqueue.Queue)与放行锁(loginqueue.Dispatcher,q 族)。
	// 没写 ControlRedis.Addrs 时连的是 Node.RedisClient 那一个实例。
	ControlRedis redis.UniversalClient
	// queueAdmitRedis 是放行流水线专用的句柄:与 ControlRedis 连同一处,不挂发送前守卫(mustNewQueueAdmitRedis)。
	// 只在 Queue.Enabled 时建;nil 时 initLoginQueue 不换句柄(只构造了 ServiceContext 的单测,句柄本来就不带守卫)。
	queueAdmitRedis redis.UniversalClient
	// PlayerRedis 是玩家域句柄(shared/playerredis,生产是 Redis Cluster):player_locker、login_idempotent、login_generation。
	PlayerRedis redis.UniversalClient
	// LoginRedis 是登录域句柄(同上,部署上可以与玩家域共用一个 Cluster):连接栅栏、登录态、设备集、令牌。
	LoginRedis redis.UniversalClient
	// DataServiceClient 是 data_service 的 gRPC 客户端:SQL账号目录、PlayerId号段、HomeZone
	// 映射查询、角色名登记(PlayerNames)共用。IdSegment.Enabled=false 且 DataServiceRpc 没配目标时为 nil。
	DataServiceClient dspb.DataServiceClient
	// PlayerIDSegment 是 PlayerId 号段客户端(shared/idsegment,biz_tag="player");
	// IdSegment.Enabled=false 时为 nil。
	PlayerIDSegment *idsegment.Client
	// PlayerIDMinter 是建角发号的**唯一**入口:只走号段,没有回退号源,号段失败即建角失败。
	// handler 不许绕过它直接碰 PlayerIDSegment。
	PlayerIDMinter *idsegment.Minter
	// HomeZone 查 data_service 的 player_route 映射(合服后的真归属)。Login 用它
	// 修正角色列表的 zone_id,EnterGame 用它决定 EnterScene.ZoneId。永不为 nil;
	// 没配 DataServiceRpc 时内部 Client 为 nil,所有查询按「不可用→保留存量」处理。
	HomeZone *homezone.Resolver
	// PlayerNames 是 data_service 角色名登记表(全服唯一)的客户端,与 HomeZone 复用同一条
	// DataServiceClient 连接。永不为 nil;没配 DataServiceRpc 时内部客户端为 nil,所有方法
	// 返回 playernamereg.ErrUnavailable —— CreatePlayer 据此拒绝建角(登记是唯一性的提交点,
	// fail-closed),角色列表 / EnterGame 的名字回源则按「查不到」放行(展示数据,fail-open)。
	PlayerNames *playernamereg.Client
	// ContentGuard 把玩家自己起的角色名送内容安全服务判定(docs/design/rename-and-content-safety.md §6.6)。
	// 起服后永不为 nil;没配目标时是一个一律放行的客户端(只允许本机)。测试里直接构造 ServiceContext 时可以留 nil,
	// CreatePlayer 把 nil 当作没接内容安全。
	ContentGuard        contentguard.Checker
	NodeInfo            login_proto.NodeInfo
	KafkaClient         *kafka.CommandProducer
	PlayerLocatorClient plpb.PlayerLocatorClient
	SceneManagerClient  smpb.SceneManagerClient
	GateWatcher         *node.NodeWatcher
	TokenManager        *token.Manager

	// LoginQueue is the Redis ZSET-backed AssignGate queue. Nil when
	// Queue.Enabled=false in config — handlers MUST tolerate nil and fall
	// back to the legacy fast path. The dispatcher goroutine is owned by
	// this struct and started in Start() when LoginQueue != nil.
	LoginQueue       *loginqueue.Queue
	QueueDispatcher  *loginqueue.Dispatcher
	queueCapProvider loginqueue.CapacityProvider
	// gateInflight 是本进程交出去、还没反映进 gate 上报人数的票(按 gate 记,见 loginqueue/gate_inflight.go)。
	// 快速通道签票、dispatcher 挑定时记,CandidatesForZone 取候选时算进每台的负载;initLoginQueue 里与 queueCapProvider 一起建。
	gateInflight *loginqueue.GateInflight

	// EnterChainPool 是 EnterGame 异步入场链的并发准入:链跑在池的 worker 上,不为每次登录起一个无界的 goroutine。
	// 非阻塞,池满时 Submit 立即返回失败,不让调用方卡住。
	EnterChainPool *ants.Pool
	// 入场链中途停下来等待(enter_chain_pause.go)。pausedEnterChains 是此刻停着、把池的名额让了出来的链数,
	// pausedEnterChainsMu 让它与池的容量一起改;enterChainStop 在停机时关闭,停着的链立刻醒来收尾。
	pausedEnterChainsMu sync.Mutex
	pausedEnterChains   int
	enterChainStop      chan struct{}

	// bootInstance 是本次启动的身份,维护排空按它绑定同 boot 的控制输入。
	bootInstance uuid.UUID

	// enterChainSubmitted / enterChainDropped track pool throughput for periodic
	// stats logging. Atomic-only (no mutex) so the hot path stays cheap.
	enterChainSubmitted atomic.Uint64
	enterChainDropped   atomic.Uint64

	// enterChainStatsStop signals the stats logger goroutine to exit on shutdown.
	enterChainStatsStop chan struct{}

	// gateDrainStop 取消 startGateDrainMonitor 起的 gate 排空判定循环;nil = 没起。
	gateDrainStop context.CancelFunc
	// gateWatchStop 取消 startGateWatcher 起的 gate 目录 list-watch;nil = 没起。
	gateWatchStop context.CancelFunc
	// gateStaleStop 取消 startGateStalePublisher 起的停写标记发布循环(gate_stale_publisher.go);nil = 没起。
	gateStaleStop context.CancelFunc
	// ZonePolicy 读本区的区服策略(区容量、是否暂停创建新角色),见 zone_policy.go;没有 etcd 客户端时为 nil。
	ZonePolicy *zonepolicy.Reader
	// zonePolicyStop 取消 startZonePolicyReader 起的读循环;nil = 没起。
	zonePolicyStop context.CancelFunc
	// AntiAddiction 是实名与防沉迷的依赖(anti_addiction.go);部署没开防沉迷时为 nil。
	AntiAddiction *AntiAddiction
	// antiAddictionStop 取消 startAntiAddictionReporter 起的上下线上报循环;nil = 没起。
	antiAddictionStop context.CancelFunc
	// accountDeletionStop 取消 startAccountDeletionExecutor 起的注销执行者循环(account_deletion.go);nil = 没起。
	accountDeletionStop context.CancelFunc
	// authCleanup 只拥有生产口令的专用 Redis 池与只读 SQL 连接。
	authCleanup func()
	// CellRouter provides optional 4096-slot deterministic Region->Cell routing (nil when CellRoute.Mode is empty).
	CellRouter    *cellroute.Router
	cellRouteStop func()
	// TableBundle 负责 login 配表启动校验与运行期两阶段热更。
	TableBundle *tablebundle.Manager
}

// ValidateLoginTables 校验 login 依赖的配表(RoleNameRule 与 Class 非空):热更与 --validate-tables 共用。
func ValidateLoginTables(ts *table.TableSet) error {
	if ts == nil || ts.Class == nil {
		return fmt.Errorf("login tables: TableSet missing Class manager")
	}
	if len(ts.Class.FindAll()) == 0 {
		return fmt.Errorf("login tables: Class table is empty")
	}
	return playernamereg.ValidateRulesIn(ts)
}

func NewServiceContext() *ServiceContext {
	if err := config.AppConfig.ValidateGlobalAuthority(os.Getenv); err != nil {
		panic(fmt.Errorf("global Login configuration rejected; refusing to start: %w", err))
	}
	if err := config.AppConfig.ValidateRedisDomains(); err != nil {
		panic(fmt.Errorf("invalid redis domain config: %w", err))
	}
	ctx := context.Background()

	tableMgr, err := tablebundle.LoadAtStartup(tablebundle.Options{
		ServiceName:           "login",
		ImageTableDir:         config.AppConfig.TableDir,
		UseBinary:             false,
		StrictStartupValidate: false,
		PrepareHook: func(_ string, ts *table.TableSet) (func(), error) {
			return nil, ValidateLoginTables(ts)
		},
	})
	if err != nil {
		panic(fmt.Errorf("login load config tables failed: %w", err))
	}

	// Register auth providers based on config
	authCleanup := InitAuthProviders()
	initialized := false
	defer func() {
		if !initialized {
			authCleanup()
		}
	}()

	// 控制集群句柄:gate 标记、排队与放行锁。三个域句柄都经 shared/clusterredis 建:
	// 发送前按各自的键策略核对键,结果未知的命令不由客户端重发;连不上或配置非法起服即失败。
	controlConf := config.AppConfig.EffectiveControlRedis()
	controlRedis := mustNewControlRedis(ctx, "ControlRedis", controlConf)
	var queueAdmitRedis redis.UniversalClient
	if config.AppConfig.Queue.Enabled {
		queueAdmitRedis = mustNewQueueAdmitRedis(ctx, controlConf)
	}
	playerRedis := mustNewDomainRedis(ctx, "PlayerRedis", config.AppConfig.EffectivePlayerRedis())
	loginRedis := mustNewDomainRedis(ctx, "LoginRedis", config.AppConfig.EffectiveLoginRedis())
	RegisterIdTokenProviders(loginRedis)

	kafkaClient, err := kafka.NewCommandProducer(config.AppConfig.Kafka)
	if err != nil {
		logx.Error(err)
		panic(err)
	}

	// Initialize player_locator gRPC client (discovered via etcd)
	plConn := zrpc.MustNewClient(config.AppConfig.PlayerLocatorRpc)
	plClient := plpb.NewPlayerLocatorClient(plConn.Conn())

	// Initialize scene_manager gRPC client (discovered via etcd)
	logx.Infof("[config-debug] SceneManagerRpc.Timeout=%d, PlayerLocatorRpc.Timeout=%d, ServerTimeout=%d",
		config.AppConfig.SceneManagerRpc.Timeout, config.AppConfig.PlayerLocatorRpc.Timeout, config.AppConfig.Timeout)
	smConn := zrpc.MustNewClient(config.AppConfig.SceneManagerRpc)
	smClient := smpb.NewSceneManagerClient(smConn.Conn())

	// Initialize GateWatcher for gate node discovery (load balancing)
	gateNodeType := uint32(login_proto.ENodeType_GateNodeService)
	gatePrefix := node.BuildRpcPrefix(
		node.GetRpcPrefix(gateNodeType),
		config.AppConfig.Node.ZoneId,
		gateNodeType,
	)
	etcdClient, err := node.NewEtcdClient()
	if err != nil {
		panic(fmt.Errorf("failed to create etcd client for GateWatcher: %w", err))
	}
	gateWatcher := node.NewNodeWatcher(etcdClient, gatePrefix)

	// Initialize token manager for access/refresh tokens
	tokenCfg, err := tokenConfigFrom(config.AppConfig.TokenConfig)
	if err != nil {
		panic(err)
	}
	if zeroGraceRevokes(tokenCfg) {
		logx.Errorf("[Token] RefreshReuseGrace=0 with RefreshReuseRevoke=true: a duplicated RefreshToken request revokes the whole login family")
	}
	tokenMgr := token.NewManager(loginRedis, tokenCfg)

	// Register access_token auth provider (requires TokenManager)
	RegisterAccessTokenProvider(tokenMgr)

	// Bounded background-task pool; Size is configurable.
	poolSize := config.AppConfig.EnterChainPool.Size
	if poolSize <= 0 {
		poolSize = 512 // 与 config.EnterChainPoolConf 的缺省一致:整块不配时 go-zero 不填内层缺省
	}
	enterChainPool, err := newEnterChainPool(poolSize)
	if err != nil {
		panic(fmt.Errorf("failed to create enter chain goroutine pool: %w", err))
	}

	sc := &ServiceContext{
		authCleanup:         authCleanup,
		rootAdmission:       drainproof.New(),
		enterChains:         drainproof.New(),
		ControlRedis:        controlRedis,
		queueAdmitRedis:     queueAdmitRedis,
		PlayerRedis:         playerRedis,
		LoginRedis:          loginRedis,
		KafkaClient:         kafkaClient,
		PlayerLocatorClient: plClient,
		SceneManagerClient:  smClient,
		GateWatcher:         gateWatcher,
		ZonePolicy:          newZonePolicyReader(etcdClient, config.AppConfig.Node.ZoneId),
		TokenManager:        tokenMgr,
		EnterChainPool:      enterChainPool,
		bootInstance:        uuid.New(),
		TableBundle:         tableMgr,
	}
	tableMgr.Start()
	sc.initLoginQueue()
	sc.initPlayerIDMinter()
	sc.initHomeZoneResolver() // 依赖 initPlayerIDMinter 可能已拨好的 DataServiceClient
	sc.initPlayerNames()      // 依赖 initHomeZoneResolver 兜底拨好的 DataServiceClient
	// 内容安全:没配目标(又不是本机的 Optional)、或客户端建不起来,起服即失败,不带着「名字不送检」对外服务。
	contentGuard, err := contentguard.New("login", config.AppConfig.ContentGuard)
	if err != nil {
		logx.Error(err)
		panic(err)
	}
	sc.ContentGuard = contentGuard
	directoryClient := accountdirectory.NewClient(sc.DataServiceClient, os.Getenv(accountdirectory.SecretEnv))
	sc.AccountDirectory = directoryClient
	sc.RoleAppearances = directoryClient
	sc.initAccountDeletion(directoryClient)
	sc.initAntiAddiction()
	cellRouter, cellStop, err := initCellRouter(ctx, config.AppConfig.CellRoute, etcdClient)
	if err != nil {
		panic(fmt.Errorf("login cellroute init failed: %w", err))
	}
	sc.CellRouter = cellRouter
	sc.cellRouteStop = cellStop
	initialized = true
	return sc
}

// mustNewDomainRedis 按配置建玩家域或登录域句柄,配置非法或连不上起服即失败。错误与日志不带口令。
func mustNewDomainRedis(ctx context.Context, name string, c playerredis.Config) redis.UniversalClient {
	return mustNewGuardedRedis(ctx, name, c, clusterredis.PlayerDomainKeys)
}

// mustNewControlRedis 按配置建控制集群句柄(gate 标记、排队与放行锁),口径同 mustNewDomainRedis,只是键策略不同。
func mustNewControlRedis(ctx context.Context, name string, c clusterredis.Config) redis.UniversalClient {
	return mustNewGuardedRedis(ctx, name, c, clusterredis.ControlClusterKeys)
}

func mustNewGuardedRedis(ctx context.Context, name string, c clusterredis.Config, keys clusterredis.KeyPolicy) redis.UniversalClient {
	client, err := clusterredis.New(c, keys)
	if err != nil {
		panic(fmt.Errorf("%s: %w", name, err))
	}
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		panic(fmt.Errorf("failed to connect %s (%s): %w", name, c.Describe(), err))
	}
	logx.Infof("Redis %s client %s keys=%s", name, c.Describe(), keys)
	return client
}

// mustNewQueueAdmitRedis 建放行流水线专用的句柄(loginqueue.Queue.UseAdmitPipelineClient):与排队句柄连同一处,
// 不挂发送前守卫 —— 守卫拒绝 pipeline 里的 EVAL,而放行流水线只发给队列键所在槽的主节点、节点客户端不自动重发,
// 那条拒绝的理由在这里不成立(键的规则由 loginqueue 发送前自己核)。每个节点一条连接就够:只有本 zone 的 dispatcher leader
// 用它,一次只发一块;空闲 ConnMaxIdleSeconds 后回落到零连接,备机不占连接。
func mustNewQueueAdmitRedis(ctx context.Context, c clusterredis.Config) redis.UniversalClient {
	c.PoolSizePerNode = 1
	client, err := clusterredis.NewPinned(c)
	if err != nil {
		panic(fmt.Errorf("login queue admit pipeline redis: %w", err))
	}
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		panic(fmt.Errorf("failed to connect the login queue admit pipeline redis (%s): %w", c.Describe(), err))
	}
	logx.Infof("Redis queue admit pipeline client %s", c.Describe())
	return client
}

// initPlayerNames 给 CreatePlayer / Login / EnterGame 装上角色名登记表的客户端。
//
// 必须在 initHomeZoneResolver 之后调用:号段关着(IdSegment.Enabled=false)时是它兜底拨的
// DataServiceClient,这里只复用同一条连接、不再拨号。DataServiceClient 为 nil 的后果
// (建角整体被拒)已由 initHomeZoneResolver 按 ERROR 报过,这里不重复刷。
//
// 顺带在启动期把 RoleNameRule 配表自检一次:规则行缺失 / 不合法时,每一次建角都会被
// fail-closed 拒绝(见 createplayerlogic.go 6a'),运维必须在起服日志里就看到,而不是等
// 玩家来报「建不了角」。只报 ERROR 不 panic,与 home zone 接线缺失同一档:登录、进游戏
// 不依赖这张表,不该因为它把整个 login 拉下来。
//
// 建角回滚的释放要带 login 的调用证明(data_service 只认它,03-names.md §3.4a),密钥和账号目录客户端是同一把,
// 起服时已经校验过(config 的全球 Login 校验)。
func (s *ServiceContext) initPlayerNames() {
	s.PlayerNames = playernamereg.NewSigned(s.DataServiceClient, os.Getenv(accountdirectory.SecretEnv))
	rules, spec, attempts, err := playernamereg.Rules()
	if err != nil {
		logx.Errorf("[player-name] RoleNameRule config invalid: CreatePlayer will be REJECTED until the table is fixed: %v", err)
		return
	}
	logx.Infof("[player-name] registry client ready: name_len=[%d,%d] generated_prefix=%q suffix_len=%d max_generate_attempts=%d",
		rules.MinRunes, rules.MaxRunes, spec.Prefix, spec.SuffixLen, attempts)
}

// GateTokenSigningSecret 返回签发 gate 连接票据用的主密钥。
//
// 票据由 cpp gate 校验,login 只签不验,所以这里只需要主密钥;
// 轮换时 gate 侧要先认新旧两把,再由这边切主密钥。
func (s *ServiceContext) GateTokenSigningSecret() []byte {
	return activeSecrets().GateToken.Primary()
}

// QueueTokenSigningSecret 返回签发排队 token 的主密钥。
//
// **不再与 gate token 共用一把**:原来两者复用 GateTokenSecret
// (理由记在 docs/design/login-queue-2026-05.md:194),信任域没拆,
// 任一侧泄露另一侧同时失守。现在是独立的 Secrets.QueueToken。
func (s *ServiceContext) QueueTokenSigningSecret() []byte {
	return activeSecrets().QueueToken.Primary()
}

// QueueTokenVerifySecrets 返回校验排队 token 时要依次尝试的全部密钥:
// 主密钥在前,只验不签的旧密钥在后。轮换期新旧 token 都验得过靠的就是它。
func (s *ServiceContext) QueueTokenVerifySecrets() [][]byte {
	return activeSecrets().QueueToken.Candidates()
}

// activeSecrets 兜住「config.ActiveSecrets 还没被 main 赋值」的情况。
// 正常启动路径一定先 ResolveSecrets 再建 ServiceContext;这里返回空集合
// 而不是 panic,是为了让只构造 ServiceContext 的单测不被迫去搭密钥配置
// —— 空密钥集合下 Sign 返回 nil、Verify 恒 false,方向仍是 fail-closed。
func activeSecrets() *config.ResolvedSecrets {
	if config.ActiveSecrets != nil {
		return config.ActiveSecrets
	}
	return &config.ResolvedSecrets{
		GateToken:  &config.SecretSet{},
		QueueToken: &config.SecretSet{},
	}
}

// QueueCapacityProvider returns the CapacityProvider the AssignGate handler
// and the dispatcher both consume. It's lazily initialized in initLoginQueue
// so tests can override it (or skip queue setup entirely) without touching
// the GateWatcher.
func (s *ServiceContext) QueueCapacityProvider() loginqueue.CapacityProvider {
	return s.queueCapProvider
}

// GateInflight 返回本进程的在途票记账,快速通道签票时传给 PickAndSignGateToken;nil = 不记(没走 initLoginQueue 的测试)。
func (s *ServiceContext) GateInflight() *loginqueue.GateInflight {
	return s.gateInflight
}

// gateWatcherCapacityProvider adapts NodeWatcher to the loginqueue.CapacityProvider
// interface. 这里只产出本 zone 的候选集(按 zone 过滤、去重、给排空中的 gate 打标记,见 candidatesFromNodes),
// 不排序、不挑 gate。挑 gate 有两条规则,都在 loginqueue:快速通道经 PickAndSignGateToken → PickGate
// 在一份候选上随机抽两台、取负载少的那台;dispatcher 每个非空拍取一次候选,由 newBatchPickFn 在这一份上
// 逐条挑并记账(负载再加本拍已分给它的人数,取最少,同数取 NodeID 最小)。两条的负载都是上报人数加本进程在途票数,
// 在途票数在这里由 inflight 填(2026-11-11 起)。
// gate 节点读自 NodeWatcher 的进程内 list-watch 镜像,镜像不新鲜时回落直读 etcd(见 node.NodeWatcher.Nodes)。
type gateWatcherCapacityProvider struct {
	watcher *node.NodeWatcher
	// policy 给区容量:区服目录 zone_config.capacity,经 etcd 发布给本区 login(zone_policy.go)。区容量只有这一个来源,
	// 2026-11-10 起不再读 login 配置里的 Queue.ZoneCapacityOverride(已删)。
	policy *zonepolicy.Reader
	// drain 查 gate 排空标记:缩容前被标记 draining 的 gate 不再接新玩家(候选里打 Draining 标记,挑 gate 时分档)。
	// 按 zone 缓存 gateDrainMarkRefresh(缺口清单第 31 条),选 gate 的各条路径不再每次各打一次 MGET。
	// 它的 Redis 为 nil 时不打标记(早期初始化路径)。
	drain *loginqueue.DrainMarkCache
	// requireClientEndpoint 取自配置 RequireClientEndpoint:true 时没自报客户端地址的 gate
	// 不进候选集(见 buildGateCandidates)。启动期定值,运行中不变。
	requireClientEndpoint bool
	// inflight 给每台候选填上本进程的在途票数(GateCandidate.Inflight),两条挑法按它比负载;nil 时不填。
	inflight *loginqueue.GateInflight
}

func (g *gateWatcherCapacityProvider) CandidatesForZone(ctx context.Context, zoneID uint32) ([]loginqueue.GateCandidate, error) {
	nodes, err := g.watcher.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	return g.inflight.Annotate(candidatesFromNodes(ctx, g.drain, nodes, zoneID, g.requireClientEndpoint)), nil
}

// candidatesFromNodes 是 CandidatesForZone 取完节点之后的全部逻辑。单独拆出来,是为了让
// 「先去重、后打排空标记」这条顺序有单测守住:CandidatesForZone 依赖具体的 etcd NodeWatcher,测不到。
//
// 选客户端地址 + 按地址去重必须在读排空标记之前:排空标记按 node_id 打在活着的那台上,
// 若先按标记剔除,它被剔掉后,同地址上旧 node_id 的陈旧影子(没被标记)会顶上来被选中,
// 玩家连过去照样被新 gate 以 token_gate_node_mismatch 拒绝。
//
// 排空标记在这里读,是因为这是**所有** gate 选择路径的唯一收口(队列 dispatcher、非队列快路径、排队取走复核都经过它),
// 而 PickGate 是个纯函数、拿不到 Redis。这里只打标记(GateCandidate.Draining)、不剔除(2026-11-06 起):
// 容量记账(FreeSlots)要数到排空 gate 上还在线的人;挑哪台由 eligibleGates 分档,见 loginqueue.MarkDrainingGates。
// drain 为 nil(或它的 Redis 为 nil)时不打标记。失败方向是放行不是拦截。排空标记最多晚 gateDrainMarkRefresh 生效,
// 见 loginqueue.DrainMarkCache。
func candidatesFromNodes(ctx context.Context, drain *loginqueue.DrainMarkCache, nodes []node.WatchedNode,
	zoneID uint32, require bool) []loginqueue.GateCandidate {
	out := buildGateCandidates(nodes, zoneID, require)
	if drain != nil {
		loginqueue.MarkDrainingGates(out, drain.Draining(ctx, zoneID, out))
	}
	return out
}

// gateDrainMarkRefresh 是排空标记缓存的时长(2026-11-05,缺口清单第 31 条):每个 login 实例每个 zone 每秒至多
// 查一次排空标记(gate:{gm:<zone>}:<id>:draining)。排空是分钟级的计划内动作,晚 1 秒生效无关紧要;调大会让缩容前多分进来几秒的玩家
// (他们之后照常随排空流程改派),调小则回到每次都查。
const gateDrainMarkRefresh = time.Second

// ZoneCapacity 回区服目录给的区容量;读不到区服策略、或问的不是本 login 的区时回 0,FreeSlots 退回软上限
// (仍按 gate 承载封顶)。
func (g *gateWatcherCapacityProvider) ZoneCapacity(zoneID uint32) uint32 {
	if zoneID != g.policy.ZoneID() {
		return 0
	}
	p, ok := g.policy.Current()
	if !ok {
		return 0
	}
	return p.Capacity
}

// gateChoice 是 buildGateCandidates 的中间态:去重要用 launch_time,而 GateCandidate
// 刻意不带它(那是 loginqueue 的选择投影,不该为去重扩字段)。
type gateChoice struct {
	candidate  loginqueue.GateCandidate
	launchTime uint64
}

// buildGateCandidates 把 etcd 里的 gate NodeInfo 投影成下发候选。无 I/O,可直接单测;
// 副作用只有 shared/clientendpoint 的计数与本文件的节流 ERROR 日志。
//
// 顺序是契约(集群外入口 D78):
//
//  1. 丢掉没有 endpoint 的畸形记录与不属于 zoneID 的 gate(zoneID=0 表示不按 zone 过滤);
//  2. clientendpoint.Select 选客户端地址,选不出的 gate 跳过。GateCandidate.IP/Port 就是选中的
//     客户端地址:它们只下发给客户端,签票不绑地址(GateTokenPayload 只带 node_id / zone_id);
//  3. 按选中的地址 DedupeNewest,同一地址只留 launch_time 最大者,见 clientendpoint.DedupeNewest。
//
// 排空标记不在这里打,由调用方在本函数**之后**打(见 candidatesFromNodes)。
// 停写(WatchedNode.Stale)与自报上限(NodeInfo.max_connections)只原样透传进候选,这里不过滤:
// 容量记账(FreeSlots)要数到每台 gate 上的人,分档在 loginqueue 挑 gate 时做(eligibleGates)。
// 输出保持 nodes 的相对顺序;最终挑哪台由 loginqueue.PickGate 按负载决定,与顺序无关。
func buildGateCandidates(nodes []node.WatchedNode, zoneID uint32, require bool) []loginqueue.GateCandidate {
	choices := make([]gateChoice, 0, len(nodes))
	for _, w := range nodes {
		n := w.Info
		if n == nil || n.Endpoint == nil {
			continue
		}
		if zoneID != 0 && n.ZoneId != zoneID {
			continue
		}
		host, port, ok := clientendpoint.Select(
			n.GetClientEndpoint().GetIp(), n.GetClientEndpoint().GetPort(),
			n.Endpoint.Ip, n.Endpoint.Port, require)
		if !ok {
			logGateSkippedWithoutClientEndpoint(n, require)
			continue
		}
		choices = append(choices, gateChoice{
			candidate: loginqueue.GateCandidate{
				NodeID:         n.NodeId,
				IP:             host,
				Port:           port,
				WsURL:          n.GetClientWsUrl(),
				PlayerCount:    n.PlayerCount,
				ZoneID:         n.ZoneId,
				MaxConnections: n.MaxConnections,
				Stale:          w.Stale,
				Build:          n.GetBuild(),
			},
			launchTime: n.LaunchTime,
		})
	}

	choices = clientendpoint.DedupeNewest(choices,
		func(c gateChoice) string {
			return net.JoinHostPort(c.candidate.IP, strconv.FormatUint(uint64(c.candidate.Port), 10))
		},
		func(c gateChoice) uint64 { return c.launchTime })

	out := make([]loginqueue.GateCandidate, 0, len(choices))
	for _, c := range choices {
		out = append(out, c.candidate)
	}
	return out
}

// skippedGateLogEvery 是「有 gate 因没有可下发的客户端地址被跳过」这条 ERROR 的最小间隔。
//
// CandidatesForZone 每次 AssignGate、dispatcher 每个 tick 都会跑,不节流就是按登录 QPS × gate 数
// 刷盘。持续性看 mmorpg_client_endpoint_select_total{result="rejected"},日志只负责告诉运维是哪台;
// 同一窗口内其余被跳过的 gate 不再逐条打印。
const skippedGateLogEvery = 30 * time.Second

var (
	// skippedGateLogClock 是节流计时的单调时钟基准:只用 time.Since 取差值,
	// 墙钟回拨不会把日志压住。
	skippedGateLogClock = time.Now()
	// skippedGateLogLast 是上一次打印时距基准的纳秒数;0 = 还没打过。CAS 保证并发下每个窗口只打一条。
	skippedGateLogLast atomic.Int64
)

func logGateSkippedWithoutClientEndpoint(n *login_proto.NodeInfo, require bool) {
	now := int64(time.Since(skippedGateLogClock)) + 1 // +1 让 0 专指「还没打过」
	last := skippedGateLogLast.Load()
	if last != 0 && now-last < int64(skippedGateLogEvery) {
		return
	}
	if !skippedGateLogLast.CompareAndSwap(last, now) {
		return
	}
	// require=true:gate 没自报 clientEndpoint(查它的 CLIENT_ENDPOINT_SOURCE / 版本);
	// require=false:连 endpoint 都不可用,是一条坏记录。
	logx.Errorf("[GateSelect] gate skipped: no client-reachable address "+
		"(node_id=%d zone=%d endpoint=%s:%d client_endpoint=%s:%d RequireClientEndpoint=%v); "+
		"further skips are not logged for %s, see mmorpg_client_endpoint_select_total{result=\"rejected\"}",
		n.GetNodeId(), n.GetZoneId(),
		n.GetEndpoint().GetIp(), n.GetEndpoint().GetPort(),
		n.GetClientEndpoint().GetIp(), n.GetClientEndpoint().GetPort(),
		require, skippedGateLogEvery)
}

// initLoginQueue is called from NewServiceContext when Queue.Enabled=true.
// Splitting it out keeps the no-queue path completely free of loginqueue
// imports and Redis writes (helpful for env-by-env rollout).
func (s *ServiceContext) initLoginQueue() {
	cfg := config.AppConfig.Queue

	// queueCapProvider is consumed by BOTH the queue path AND the fast path
	// (signFastPath in assigngatelogic.go), so it has to be wired up
	// regardless of cfg.Enabled. The original guard skipped it whenever the
	// queue was off, which made every AssignGate call to a Queue.Enabled=false
	// login crash on a nil-receiver method call inside CandidatesForZone.
	// Found during 3-zone × 15000 stress 2026-05.
	s.gateInflight = loginqueue.NewGateInflight(nil)
	s.queueCapProvider = &gateWatcherCapacityProvider{
		watcher:               s.GateWatcher,
		policy:                s.ZonePolicy,
		drain:                 loginqueue.NewDrainMarkCache(s.ControlRedis, config.AppConfig.Node.ZoneId, gateDrainMarkRefresh, nil),
		requireClientEndpoint: config.AppConfig.RequireClientEndpoint,
		inflight:              s.gateInflight,
	}
	logx.Infof("[GateSelect] RequireClientEndpoint=%v (true: gates without clientEndpoint are never handed to clients)",
		config.AppConfig.RequireClientEndpoint)

	if !cfg.Enabled {
		return
	}
	// (2026-10-15)QueueEntryTTL 必须为正、AdmitTTL 不小于 1ms,与下面 NewDispatcher 对 interval / lockTTL
	// 的校验同级、起服即失败。
	// 配置的 default 只在键缺省时生效,显式写 0s 不回落:QueueEntryTTL<=0 每次入队都会删掉整条队列,
	// AdmitTTL<=0 会让 PopAdmit 每拍拒绝出队。后果细节见 loginqueue.ValidateTTLs。
	// (2026-10-18 补注)QueueEntryTTL 收紧为 [1s, 24h](24h 即 loginqueue.queueTokenMaxAge,排队令牌的绝对上限),越界同样起服失败。
	if err := loginqueue.ValidateTTLs(cfg.QueueEntryTTL, cfg.AdmitTTL); err != nil {
		panic(fmt.Errorf("login queue: %w", err))
	}
	s.LoginQueue = loginqueue.New(
		s.ControlRedis,
		cfg.QueueEntryTTL,
		cfg.AdmitTTL,
		s.QueueTokenSigningSecret(),
	)
	s.LoginQueue.LimitLength(cfg.MaxQueueLength)
	// 放行流水线走专用句柄(不带守卫、发给槽位所在主节点),见 mustNewQueueAdmitRedis。
	if s.queueAdmitRedis != nil {
		s.LoginQueue.UseAdmitPipelineClient(s.queueAdmitRedis)
	}

	// 出队只能覆盖本 zone:GateWatcher 的前缀带 Node.ZoneId(见 NewServiceContext 的 gatePrefix),
	// FreeSlots 和挑 gate 都只看得见本 zone 的 gate。所以锁也只抢本 zone 那一把:同 zone 的副本
	// 互为主备,不同 zone 各有 leader。zoneID 必须与 gatePrefix 用同一个值(G1b:锁键原来全服
	// 一把,多 zone 共用 Redis 时只有 leader 所在 zone 出队)。
	// 变量不叫 dispatcher:本文件 import 了 login/internal/dispatcher 包,同名会遮蔽它。
	queueDispatcher, err := loginqueue.NewDispatcher(
		s.LoginQueue,
		s.queueCapProvider,
		s.ControlRedis, // 放行锁与队列同在控制集群:同一 zone 的 leader 只看这一处的锁
		// dispatcher 这条参数是给 gate token 签名用的(它只挑 gate、
		// 真正签名在 consume 时由 handler 做),所以传 gate 密钥不是队列密钥。
		s.GateTokenSigningSecret(),
		10*time.Minute, // gateTokenTTL — must match assigngatelogic.gateTokenTTL (Round 19, R17 R2 收尾)
		cfg.DispatchInterval,
		cfg.SoftCapMultiplier,
		cfg.DispatcherLockTTL,
		cfg.DispatcherLockKey,
		config.AppConfig.Node.ZoneId,
	)
	if err != nil {
		// 开了排队却造不出 dispatcher,本 zone 的队列就只进不出。起服即失败,不带病上线。
		panic(fmt.Errorf("login queue dispatcher: %w", err))
	}
	s.QueueDispatcher = queueDispatcher
	// dispatcher 挑定的 gate 记进同一份在途票,下一拍与快速通道都能看到(Start 之前接上)。
	s.QueueDispatcher.SetGateInflight(s.gateInflight)
	s.QueueDispatcher.LimitAdmitPerTick(cfg.MaxAdmitPerTick)
	// Identify this pod in the dispatcher_is_leader gauge so Grafana can
	// answer "which replica is leading right now". Hostname is the simplest
	// stable identifier across both bare-metal and K8s deployments; falling
	// back to the etcd-allocated NodeUuid would also work but isn't known
	// until startGRPCServer registers the node later in startup.
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		s.QueueDispatcher.SetPodID(hostname)
	}
}

func (s *ServiceContext) Start() {
	_, cancel := context.WithCancel(context.Background())
	s.backgroundCancel = cancel
	s.startEnterChainPoolStatsLogger()
	s.warmPlayerIDSegment()
	if s.QueueDispatcher != nil {
		s.QueueDispatcher.Start()
		s.queueStarted = true
	}
	s.startGateWatcher()
	s.startGateDrainMonitor()
	s.startGateStalePublisher()
	s.startZonePolicyReader()
	s.startAntiAddictionReporter()
	s.startAccountDeletionExecutor()
}

// startGateWatcher 起 gate 目录的 list-watch,让 AssignGate 与排队 dispatcher 读进程内镜像,
// 不再每个请求打一次 etcd 前缀 Range(容量模型 A0-7)。镜像完成第一次全量同步之前,读路径照旧直读 etcd,
// 所以这里不阻塞起服。排空监视不读镜像(见 startGateDrainMonitor)。
func (s *ServiceContext) startGateWatcher() {
	if s.GateWatcher == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.gateWatchStop = cancel
	watcher := s.GateWatcher
	s.background.Add(1)
	safego.Go("login.gate_watcher", func() { defer s.background.Done(); watcher.Run(ctx) })
}

// startGateDrainMonitor 起 gate 排空判定循环(集群外入口 D87:标 draining → 等 drained → 删 Pod
// 的中间一步)。k8s_gate_drain.ps1 标完排空标记(gate:{gm:<zone>}:<id>:draining)后,靠它在在线掉到阈值或等到期限时
// 写上 drained 标记,脚本见到标记才删 Pod。不起它,drained 永远不会出现,gate 滚动只能等脚本超时。
//
// 快照取 GateWatcher 的原始节点,**不能**复用 CandidatesForZone / buildGateCandidates:那条链会跳过
// 缺客户端地址的 gate、按地址去重、剔除 draining,而正在排空的 gate 恰恰是这里要看的。
// 也不读 list-watch 镜像(NodeWatcher.Nodes),只用直读的 FetchAllNodes:写 drained 会让脚本删 Pod,
// 这一步要 fail-closed,读不到 etcd 就本轮不判,不能拿可能过期的镜像判定(2026-10-18)。
//
// 每个 login 副本各跑一份,不抢 dispatcher 锁:一轮判定只按 draining 标记写 / 清 drained 标记,
// 幂等,多副本并发写的是同一个值。GateWatcher 按本 login 的 zone 前缀建,只判本 zone 的 gate。
func (s *ServiceContext) startGateDrainMonitor() {
	cfg := config.AppConfig.GateDrain
	if s.GateWatcher == nil || cfg.Interval <= 0 {
		logx.Errorf("[GateDrain] monitor NOT started (GateDrain.Interval=%s, gate watcher present=%v): "+
			"the drained mark will never be written and k8s_gate_drain.ps1 can only time out",
			cfg.Interval, s.GateWatcher != nil)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.gateDrainStop = cancel
	// 只在本owner管理ticker/退出；业务判定仍复用唯一EvaluateDrainingGates。
	snapshot, policy := newGateDrainSnapshotFunc(s.GateWatcher.FetchAllNodes), gateDrainPolicy(cfg)
	// 排空迁移的许可与排空判定同一拍、同一份快照(gate_migration.go,docs/design/gate-drain-session-migration.md §4.4)。
	migratePolicy := gateDrainMigratePolicy(cfg)
	logx.Infof("[GateDrain] migration: enabled=%v rate=%d/s start_after=%ds lease=%dms",
		migratePolicy.Enabled, migratePolicy.RatePerSecond, migratePolicy.StartAfterSeconds, migratePolicy.LeaseMs)
	s.background.Add(1)
	safego.Go("login.gate_drain_monitor", func() {
		defer s.background.Done()
		ticker := time.NewTicker(cfg.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				safego.Run("login.gate_drain_monitor", func() {
					gates, err := snapshot(ctx)
					if err != nil {
						logx.Errorf("gate drain snapshot failed: %v", err)
						return
					}
					loginqueue.EvaluateDrainingGates(ctx, s.ControlRedis, config.AppConfig.Node.ZoneId, gates, policy, time.Now().Unix())
					s.sendDrainMigrationLeases(ctx, gates, migratePolicy)
				})
			}
		}
	})
}

// newGateDrainSnapshotFunc 把「取 gate 原始节点」包成排空判定的快照函数。
// fetch 以函数注入而不是直接拿 *node.NodeWatcher,是为了让接线测试不依赖 etcd。
// 传进来的 ctx 不往下传:FetchAllNodes 自带 ServiceDiscoveryTimeout 上界。
func newGateDrainSnapshotFunc(fetch func() ([]*login_proto.NodeInfo, error)) loginqueue.GateSnapshotFunc {
	return func(context.Context) ([]loginqueue.GateOnline, error) {
		nodes, err := fetch()
		if err != nil {
			return nil, err
		}
		return gateDrainSnapshot(nodes), nil
	}
}

// gateDrainSnapshot 按 node_id 投影 gate 的在线数。除 nil 外一条不丢:陈旧记录、缺客户端地址、
// 正在排空的 gate 都要留下 —— 排空标记按 node_id 打,判定也按 node_id 做,
// 没在排空的那些由 EvaluateDrainingGates 顺手清掉残留的 drained 标记。
// etcd 键是 .../node_id/<id>,同一前缀下一个 node_id 只有一条,所以不再按 node_id 去重。
func gateDrainSnapshot(nodes []*login_proto.NodeInfo) []loginqueue.GateOnline {
	out := make([]loginqueue.GateOnline, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		// 实例 uuid 只给排空迁移的许可定向用(gate_migration.go);排空判定本身按 node_id。
		out = append(out, loginqueue.GateOnline{NodeID: n.NodeId, PlayerCount: n.PlayerCount, InstanceID: n.NodeUuid})
	}
	return out
}

// gateDrainPolicy 把配置换成 loginqueue 的判定参数。
// Deadline 向上取整到秒:不足 1s 的正数若截成 0,会被读成「永不因超时放行」,语义反了;
// <=0 一律按 0(永不因超时放行)处理 —— 负数不能被理解成「立刻放行」。
func gateDrainPolicy(cfg config.GateDrainConf) loginqueue.GateDrainPolicy {
	var deadlineSeconds int64
	if cfg.Deadline > 0 {
		deadlineSeconds = int64((cfg.Deadline + time.Second - 1) / time.Second)
	}
	return loginqueue.GateDrainPolicy{
		DrainedBelowPlayers: cfg.DrainedBelowPlayers,
		DeadlineSeconds:     deadlineSeconds,
	}
}

// SendBindSessionToGate sends a BindSession command to the target Gate via Kafka.
// This replaces Centre's BindSessionToGate RPC.
//
// 寻址与两道 fail-closed 守卫都在 buildGateCommandMessage 里(gate_command.go),
// 这里只负责组业务字段并把算好的 (topic, partition) 原样交给生产者。
// loginGeneration 是本条登录链铸出的代次,随 BindSessionEvent 下发给 gate(scene-enter-session-fence.md §4)。
//
// ctx 只用来取 trace 写进消息头(docs/design/distributed-tracing.md §6.2),gate 处理这条命令时接上同一次 EnterGame;
// 它不控制发送超时(sarama 同步发送不收 ctx,上界由生产者自身的超时配置决定),已取消的 ctx 也照常发送。
// 本文件里 KickSessionOnGate、PushTipToSession 与 gate_command.go 的 PushTipToUnboundSession 同口径。
func (s *ServiceContext) SendBindSessionToGate(ctx context.Context, gateID string, gateInstanceID string,
	event *kafkapb.BindSessionEvent) error {

	msg, err := buildBindSessionCommand(gateID, gateInstanceID, event)
	if err != nil {
		return err
	}

	if err := s.KafkaClient.SendToTopicPartitionContext(ctx, msg.Topic, msg.Partition, msg.Payload, msg.PartitionKey); err != nil {
		return fmt.Errorf("send gate bind session command to %s/%d: %w", msg.Topic, msg.Partition, err)
	}

	return nil
}

// KickSessionOnGate sends a KickPlayer command to the target Gate via Kafka.
//
// playerID 是被踢会话所属玩家,loginGeneration 是发起踢线、已提交的那条登录链铸出的代次;
// 两者都写进 KickPlayerEvent payload,由 gate 的 ClassifyKick 核对后才踢
// (docs/design/scene-enter-chain-residuals.md §2.2 ③④)。调用方只能在会话记录提交之后调用。
func (s *ServiceContext) KickSessionOnGate(ctx context.Context, gateID string, gateInstanceID string, sessionID uint32, playerID uint64, loginGeneration uint64) error {
	msg, err := buildKickPlayerCommand(gateID, gateInstanceID, sessionID, playerID, loginGeneration)
	if err != nil {
		return err
	}

	if err := s.KafkaClient.SendToTopicPartitionContext(ctx, msg.Topic, msg.Partition, msg.Payload, msg.PartitionKey); err != nil {
		return fmt.Errorf("send gate kick command to %s/%d: %w", msg.Topic, msg.Partition, err)
	}

	return nil
}

// KickSessionWithReason 踢掉一条 gate 连接,并告诉客户端原因(防沉迷到点下线等,docs/design/real-name-anti-addiction.md §5.4)。
// 不比较登录代次;playerID 为 0 时 gate 按 session_id 踢。
func (s *ServiceContext) KickSessionWithReason(ctx context.Context, gateID string, gateInstanceID string, sessionID uint32, playerID uint64, reasonTip uint32) error {
	msg, err := buildKickPlayerCommandWithReason(gateID, gateInstanceID, sessionID, playerID, 0, reasonTip)
	if err != nil {
		return err
	}
	if err := s.KafkaClient.SendToTopicPartitionContext(ctx, msg.Topic, msg.Partition, msg.Payload, msg.PartitionKey); err != nil {
		return fmt.Errorf("send gate kick command to %s/%d: %w", msg.Topic, msg.Partition, err)
	}
	return nil
}

// PushTipToSession 经 gate 给指定会话的客户端推一条 tip(SendTipToClient)。
//
// 这是 login 唯一的"面向客户端的异步通知"原语:EnterGame 的 gRPC 应答在提交预加载后就已
// 同步回了成功,之后异步链上的失败只能靠它告诉客户端(契约见 entergamelogic.go 的
// notifyEnterGameFailed)。它只送通知、不改任何状态 —— 踢线请用 KickSessionOnGate。
//
// 与 Bind / Kick 同一个生产者、同一条寻址收口(buildGateCommandMessage 的三道 fail-closed
// 守卫照样生效)。发送是同步的,时长上界由 sarama 生产者自身的超时与重试配置决定,这里不另加
// 重试:目标会话可能已经断开,重发没有意义。tipID 必须来自导表器生成的枚举,不许手写数字。
func (s *ServiceContext) PushTipToSession(ctx context.Context, gateID string, gateInstanceID string, sessionID uint32, playerID uint64, tipID uint32) error {
	msg, err := buildPushTipCommand(gateID, gateInstanceID, sessionID, playerID, tipID)
	if err != nil {
		return err
	}

	if err := s.KafkaClient.SendToTopicPartitionContext(ctx, msg.Topic, msg.Partition, msg.Payload, msg.PartitionKey); err != nil {
		return fmt.Errorf("send gate push tip command to %s/%d: %w", msg.Topic, msg.Partition, err)
	}

	return nil
}

// CloseRootAdmission永久关闭RPC根入口；同boot Kafka生产者仍服务已接收的异步收尾。
func (s *ServiceContext) CloseRootAdmission() {
	s.lifecycleMu.Lock()
	if s.rootAdmission == nil {
		s.rootAdmission = drainproof.New()
	}
	s.rootAdmission.CloseAdmission()
	s.lifecycleMu.Unlock()
}
func (s *ServiceContext) EnterRoot() (func(), error) {
	s.lifecycleMu.Lock()
	if s.rootAdmission == nil {
		s.rootAdmission = drainproof.New()
	}
	gate := s.rootAdmission
	s.lifecycleMu.Unlock()
	return gate.Enter()
}
func (s *ServiceContext) Stop() {
	if err := s.StopAndReport(context.Background()); err != nil {
		logx.Errorf("login drain HOLD: %v", err)
	}
}

// StopAndReport先闭根入口，等入场链全部实际返回后才关闭生产者。
// ctx截止不等于server undo；返回错误时不关闭SQL/Redis或伪造已静止报告。
func (s *ServiceContext) CloseSource(ctx context.Context) error {
	s.sourceMu.Lock()
	defer s.sourceMu.Unlock()
	s.CloseRootAdmission()
	if s.KafkaClient != nil {
		s.KafkaClient.BeginDrain()
	}
	if err := s.rootAdmission.Wait(ctx); err != nil {
		return err
	}
	s.stopOnce.Do(func() {
		// 最先叫醒停着等待的入场链:下面等它们收尾的时间有限(EnterGameShutdownDrain)。
		close(s.enterChainStopSignal())
		if s.backgroundCancel != nil {
			s.backgroundCancel()
		}
		if s.QueueDispatcher != nil && s.queueStarted {
			s.QueueDispatcher.Stop()
		}
		if s.gateDrainStop != nil {
			s.gateDrainStop()
		}
		if s.gateWatchStop != nil {
			s.gateWatchStop()
		}
		if s.gateStaleStop != nil {
			s.gateStaleStop()
		}
		if s.zonePolicyStop != nil {
			s.zonePolicyStop()
		}
		if s.accountDeletionStop != nil {
			s.accountDeletionStop()
		}
		if s.antiAddictionStop != nil {
			s.antiAddictionStop()
		}
		if s.cellRouteStop != nil {
			s.cellRouteStop()
		}
		if s.enterChainStatsStop != nil {
			close(s.enterChainStatsStop)
		}
		s.TableBundle.Stop()
	})
	s.backgroundWait.Do(func() {
		s.backgroundDone = make(chan struct{})
		go func() { s.background.Wait(); close(s.backgroundDone) }()
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.backgroundDone:
	}
	s.lifecycleMu.Lock()
	if s.enterChains == nil {
		s.enterChains = drainproof.New()
	}
	enterChains := s.enterChains
	s.lifecycleMu.Unlock()
	enterChains.CloseAdmission()
	if err := enterChains.Wait(ctx); err != nil {
		return err
	}
	if s.EnterChainPool != nil {
		s.EnterChainPool.Release()
	}
	if s.PlayerIDSegment != nil {
		if s.idSegmentNeverUsed {
			s.PlayerIDSegment.Close()
			empty := drainproof.New()
			empty.CloseAdmission()
			digest, err := empty.SettledDigest(ctx)
			if err != nil {
				return err
			}
			s.idSegmentFrontier = digest
		} else {
			owner, ok := any(s.PlayerIDSegment).(interface {
				DrainAndReport(context.Context) ([]byte, error)
			})
			if !ok {
				return fmt.Errorf("player ID segment prefetch has no real drain owner; staying in HOLD")
			}
			digest, err := owner.DrainAndReport(ctx)
			if err != nil {
				return err
			}
			if len(digest) != 32 {
				return drainproof.ErrHold
			}
			s.idSegmentFrontier = digest
		}
	}
	return nil
}

func (s *ServiceContext) StopAndReport(ctx context.Context) error {
	if err := s.CloseSource(ctx); err != nil {
		return err
	}
	if s.KafkaClient != nil {
		if err := s.KafkaClient.StopAndReport(ctx); err != nil {
			return err
		}
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.authCleanup != nil {
		s.authCleanup()
		s.authCleanup = nil
	}
	return s.stopErr
}

// SourceFrontier包括已接收RPC与入场链的实际前沿。
func (s *ServiceContext) SourceFrontier(ctx context.Context) ([]byte, error) {
	if err := s.CloseSource(ctx); err != nil {
		return nil, err
	}
	combined := drainproof.New()
	for _, owner := range []*drainproof.Session{s.rootAdmission, s.enterChains} {
		digest, err := owner.SettledDigest(ctx)
		if err != nil {
			return nil, err
		}
		if err = combined.MergeSettled(digest); err != nil {
			return nil, err
		}
	}
	if len(s.idSegmentFrontier) != 0 {
		if err := combined.MergeSettled(s.idSegmentFrontier); err != nil {
			return nil, err
		}
	}
	combined.CloseAdmission()
	return combined.SettledDigest(ctx)
}
func (s *ServiceContext) RelayFrontier(ctx context.Context) ([]byte, error) {
	if err := s.StopAndReport(ctx); err != nil {
		return nil, err
	}
	if s.KafkaClient == nil {
		return nil, drainproof.ErrHold
	}
	return s.KafkaClient.FrontierDigest(ctx)
}

// SubmitEnterChain submits a background task to the enter chain pool and updates
// throughput counters. Returns false if the pool is saturated: the task is
// NOT queued and never runs, and nothing downstream compensates for it. The
// only caller (EnterGame) then does not start the chain, answers
// kLoginEnterGameBusy (definitely not accepted; the player enters again later), and counts
// entergame_total{result="pool_saturated"}. The drop counter kept here only
// feeds the periodic [enter-chain-pool] log.
func (s *ServiceContext) SubmitEnterChain(task func()) bool {
	s.lifecycleMu.Lock()
	if s.enterChains == nil {
		s.enterChains = drainproof.New()
	}
	enterChains := s.enterChains
	s.lifecycleMu.Unlock()
	done, err := enterChains.Enter()
	if err != nil {
		s.enterChainDropped.Add(1)
		return false
	}
	if s.EnterChainPool == nil {
		done()
		s.enterChainDropped.Add(1)
		return false
	}
	if err := s.EnterChainPool.Submit(func() {
		defer func() {
			if fault := recover(); fault != nil {
				enterChains.Hold()
				done()
				panic(fault)
			}
			done()
		}()
		task()
	}); err != nil {
		done()
		s.enterChainDropped.Add(1)
		return false
	}
	s.enterChainSubmitted.Add(1)
	return true
}

// startEnterChainPoolStatsLogger emits a periodic snapshot of pool utilization and
// the cumulative submit/drop counters. Disabled when StatsInterval <= 0.
func (s *ServiceContext) startEnterChainPoolStatsLogger() {
	interval := config.AppConfig.EnterChainPool.StatsInterval
	if interval <= 0 || s.EnterChainPool == nil {
		return
	}
	s.enterChainStatsStop = make(chan struct{})
	stop := s.enterChainStatsStop
	s.background.Add(1)
	safego.Go("login.enter_chain_pool_stats_logger", func() {
		defer s.background.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var lastSubmitted, lastDropped uint64
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				submitted := s.enterChainSubmitted.Load()
				dropped := s.enterChainDropped.Load()
				dSubmitted := submitted - lastSubmitted
				dDropped := dropped - lastDropped
				lastSubmitted, lastDropped = submitted, dropped
				// cap = EnterChainPool.Size + paused:停着等待的链把名额让了出来(PauseEnterChain)。
				logx.Infof("[enter-chain-pool] running=%d free=%d cap=%d paused=%d submitted_total=%d dropped_total=%d submitted_delta=%d dropped_delta=%d",
					s.EnterChainPool.Running(), s.EnterChainPool.Free(), s.EnterChainPool.Cap(), s.pausedEnterChainCount(),
					submitted, dropped, dSubmitted, dDropped)
			}
		}
	})
}

func NewServiceContextForDrain(runtime *drainproof.Runtime) (*ServiceContext, error) {
	if runtime == nil {
		return nil, drainproof.ErrHold
	}
	seed := runtime.Seed("SOURCE")
	if seed == nil {
		return nil, drainproof.ErrHold
	}
	if err := runtime.BindBoot(seed.InstanceId, nil); err != nil {
		return nil, err
	}
	service := NewServiceContext()
	if runtime.Request.RunPhase == pb.SqlWriterDrainRun_SQL_RELEASED {
		service.rootAdmission = drainproof.NewPrepared()
	} else {
		service.idSegmentNeverUsed = true
	}
	return service, nil
}
func (s *ServiceContext) PreparedFrontier(ctx context.Context) ([]byte, error) {
	if s.rootAdmission == nil || s.rootAdmission.Pending() != 0 {
		return nil, drainproof.ErrHold
	}
	producer, err := s.KafkaClient.ReadyFrontier(ctx)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write(producer)
	h.Write(s.rootAdmission.SnapshotDigest())
	return h.Sum(nil), nil
}
func (s *ServiceContext) OpenPreparedRoot(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.rootAdmission == nil {
		return nil, drainproof.ErrHold
	}
	if err := s.rootAdmission.OpenPrepared(); err != nil {
		return nil, err
	}
	return s.rootAdmission.SnapshotDigest(), nil
}

// StartForDrain不warm号段，也不启动会发新根命令的登录队列。
func (s *ServiceContext) StartForDrain() {
	if !s.idSegmentNeverUsed {
		panic("dedicated drain startup must be a fixed boot that has never served")
	}
}

// BootInstance 返回本次启动的身份(16 字节)。
func (s *ServiceContext) BootInstance() []byte {
	instance := s.bootInstance
	return instance[:]
}

func initCellRouter(ctx context.Context, cfg cellroute.Conf, etcdClient *clientv3.Client) (*cellroute.Router, func(), error) {
	router, stop, err := cellroute.BuildRouter(ctx, cfg, etcdClient)
	if err != nil {
		return nil, nil, err
	}
	if router != nil {
		logx.Infof("[login] cellroute router ready: mode=%s cells=%d etcd_key=%q", cfg.Mode, len(cfg.Cells), cfg.EtcdKey)
	}
	return router, stop, nil
}
