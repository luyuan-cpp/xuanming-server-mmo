// trade 服务 P1:聚宝斋浏览 / 详情 / 收藏 / 货架(客户端经 gate → 路由服到达)与内部 TradeAdmin.SeedListing。
//
// 全局一份、多副本、进程无状态:数据在独占库 mmorpg_trade(port-decisions D-14),玩家 home_zone 与
// listing_id 号段来自 data_service。注册按 C++ NodeInfo 约定写进 etcd(shared/noderegistry),
// 路由服按 TradeNodeService.rpc 前缀发现本服务(契约 microservice-zone-contract §2/§3)。
//
// 两种运行形态:
//   - 常驻服务(默认):查表(只读核对,不建表)→ metrics → killswitch → gRPC → 注册 etcd;
//   - `-migrate`:只连 MySQL 跑一次 schemamigrate.Up,按 D-14 退出码退出(K8s trade-migrate Job 用),
//     不起 gRPC、不连 data_service;etcd 只在配了 DbPlacement 时读一次映射(state=MOVING 拒绝)。
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"shared/authoritysql"
	"shared/callerauth"
	"shared/contentguard"
	"shared/drainproof"
	"shared/rolefence"
	"shared/tablebundle"
	"strconv"
	"strings"
	"syscall"
	"time"

	"trade/internal/commerce"
	"trade/internal/config"
	"trade/internal/constants"
	"trade/internal/data"
	"trade/internal/lifecycle"
	"trade/internal/logic"
	"trade/internal/server"
	"trade/internal/svc"

	base "proto/common/base"
	rfpb "proto/role_fence"
	tradepb "proto/trade"

	"schemamigrate"

	"shared/buildinfo"
	"shared/clockcheck"
	"shared/generated/clientrpc"
	"shared/grpckeepalive"
	"shared/grpcstats"
	"shared/killswitch"
	"shared/noderegistry"
	"shared/releasetrack"
	"shared/roleidentity"
	"shared/serverbase"
	"shared/sqlpoolstats"

	"github.com/zeromicro/go-zero/core/conf"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/netx"
	"github.com/zeromicro/go-zero/core/proc"
	"github.com/zeromicro/go-zero/zrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
	"google.golang.org/protobuf/encoding/protojson"
)

var (
	configFile = flag.String("f", "etc/trade.yaml", "the config file")

	// migrateOnly 是生产用的显式建表入口(D-14 第 4 条):`trade -f <yaml> -migrate` 只对 mmorpg_trade
	// 用独立 Schema 能力执行一次正式迁移后退出；常驻启动仅核对表结构。
	// 退出码按 schemamigrate.ExitCode:0 成功 / 1 错误 / 3 锁被占(K8s Job 按 backoff 重试)/ 4 需人工。
	migrateOnly = flag.Bool("migrate", false, "run schemamigrate.Up on mmorpg_trade and exit (0 ok / 1 error / 3 lock busy / 4 manual)")
	// 改列授权只属于显式迁移:常驻启动不发任何 DDL(Schema.AutoMigrate=true 直接拒启),不带 -migrate 单用它也拒启。
	allowModify = flag.Bool("allow-modify", false, "only with -migrate: allow MODIFY COLUMN after manual review; never for resident startup")

	showVersion = flag.Bool("version", false, "print version and exit")

	// validateTablesDir:表包 sidecar 校验候选表包用(docs/design/config-table-hot-reload.md;悬赏求书求购单要 Skill / SkillScrollCraft)。
	validateTablesDir = flag.String("validate-tables", "", "only validate the config table directory (manifest + parsing + the Skill/SkillScrollCraft check for wanted orders), then exit")
)

// nodeType 本服务的节点类型。TradeNodeService=12 早已在 node.proto 里,proto 不改(P1-1)。
const nodeType = base.ENodeType_TradeNodeService

const (
	// listenProbeTimeout:等本进程 gRPC 端口可连的上限。先探端口再注册,是为了不让路由服
	// 在监听建立前就选中本节点(拨号失败 = 客户端收到 kServiceUnavailable)。与 chat 同值。
	listenProbeTimeout = 30 * time.Second
	// registerTimeout:注册整体(探端口 + etcd CAS)的上限,须大于 listenProbeTimeout。
	registerTimeout = 45 * time.Second
	// mysqlFenceCheckTimeout:启动时核 role_fence 表的上限。
	mysqlFenceCheckTimeout = 5 * time.Second
	// startupSchemaCheckTimeout:常驻启动只读查表(ensureSchema 的 Plan)的整体上限,与 match 启动查表同值,
	// 各常驻服务统一(取值依据见 docs/design/xuanming-port-decisions-20260910.md D-14 第 4 条)。
	startupSchemaCheckTimeout = 30 * time.Second
)

// migrateRemedyCommand 是 Schema.AutoMigrate=false 且库与 proto 不一致时打印给运维的补救命令。
const migrateRemedyCommand = "trade -f etc/trade.yaml -migrate"

var maintenancePlan = flag.String("maintenance-drain-plan", "", "path to the formal typed maintenance drain runtime manifest")
var maintenanceDir = flag.String("maintenance-drain-dir", "", "private directory holding the drain originals")
var maintenanceSHA = flag.String("maintenance-drain-sha256", "", "SHA256 of the runtime manifest file")
var maintenanceControlDir = flag.String("maintenance-drain-control-dir", os.Getenv("MMORPG_MAINTENANCE_CONTROL_DIR"), "private directory where this boot receives drain requests")

func main() {
	flag.Parse()
	// 版本行直写 stdout,先于读配置与 logx 初始化:进程在配置 / 依赖阶段就崩溃时也已留下"跑的是哪一版"
	// (shared/buildinfo;理由同 cpp/nodes/gate/gate_version.h 头注释)。-migrate 形态同样先打,迁移 Job 日志可追溯。
	fmt.Println(buildinfo.StartupLine("trade"))
	if *showVersion {
		return
	}
	tablebundle.MaybeRunValidateTablesCLI("trade", *validateTablesDir, false, svc.ValidateTables)
	clockcheck.MustPass("trade")
	if err := validateMigrationFlags(*migrateOnly, *allowModify); err != nil {
		fmt.Fprintf(os.Stderr, "[trade] %v\n", err)
		os.Exit(schemamigrate.ExitFailed)
	}

	var c config.Config
	// conf.MustLoad 会自动调用 (*Config).Validate(go-zero v1.10.0),不合法即 Fatalf 退出,理由同 chat.go。
	conf.MustLoad(*configFile, &c)

	if *migrateOnly {
		os.Exit(runMigration(c, *allowModify, svc.OpenSchemaMySQL, migrateUp))
	}
	// 共享 Redis 口令(SharedRedisPasswordEnv,K8s 上经 Secret redis-auth 注入)。-migrate 不连 Redis,迁移 Job 也不注入这个变量,
	// 所以放在它之后。
	if err := c.ResolveSharedRedisPassword(os.LookupEnv); err != nil {
		fmt.Fprintf(os.Stderr, "[trade] %v\n", err)
		os.Exit(1)
	}
	if err := runTrade(c); err != nil {
		fmt.Fprintf(os.Stderr, "[trade] %v\n", err)
		os.Exit(1)
	}
}

// migrateUp 是 -migrate 的迁移动作:业务表之外,建本逻辑库自带的写者闸门表和角色护栏副本表(都跟着库走,见 docs/design/horizontal-scale-logical-db.md §2、§3)。
// 业务表有需人工项时停在那一步(schemamigrate.UpThen):接着往下跑,后面的步骤在结构不对的库上报错,退出码 4 就被盖成 1。
func migrateUp(ctx context.Context, db *sql.DB, opts schemamigrate.Options) (schemamigrate.Report, error) {
	return schemamigrate.UpThen(ctx, db, opts, func() error {
		// 分区表的表属性(PD 不合并空分区)紧跟在建表之后设,可重复执行,MySQL 上什么都不做。
		if err := data.KeepPartitionsApart(ctx, db); err != nil {
			return err
		}
		if err := authoritysql.EnsureCatalogSchema(ctx, db, opts.Database); err != nil {
			return err
		}
		return rolefence.EnsureSchema(ctx, db)
	})
}

// validateMigrationFlags 在读配置、连接数据库之前拒绝意外的常驻改列授权。
func validateMigrationFlags(migrateOnly, allowModify bool) error {
	if allowModify && !migrateOnly {
		return errors.New("-allow-modify must be used together with -migrate; a resident start does not allow MODIFY COLUMN")
	}
	return nil
}

// runTrade 是常驻服务形态。启动失败与正常退出走同一条收尾(lifecycle.Shutdown),返回的 error 决定退出码。
//
// 停机(契约 §2、§14.1 第 5 条、§16;照 chat 已活体验证的做法):
//   - Linux 上 go-zero proc 在 init 就订阅 SIGTERM/SIGINT,默认收到信号 1s 后自行 GracefulStop、5.5s 强杀,
//     完全不等本服务注销。lifecycle.Configure 把这两个时刻推迟到 24s 硬截止,正常预算内由本函数串行收尾:
//     ① nr.Close() 注销尝试返回 → ② 真实 grpc.Server.GracefulStop 排空(≤5s,超时异步 Stop 并报错)
//     → ③ 停 killswitch watch、关号段 / DB / etcd → ④ proc.Shutdown 与等 Start 返回(≤2s)→ 刷日志。
//   - 到 24s 仍未收尾由 watchHardDeadline 强制退出:不保证在途请求完成;注销传输失败仍靠 LeaseTTL 兜底。
func runTrade(c config.Config) (runErr error) {
	// 从启动阶段起接管退出信号:信号会打断注册;启动失败也执行同一条收尾。
	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	lifecycle.Configure(&c.RpcServerConf) // 必须早于 zrpc.NewServer(其 SetUp 会再次 proc.Setup 同一份值)
	finished := make(chan struct{})
	defer close(finished)
	go watchHardDeadline(ctx, stopSignals, finished)
	if exitRequested(ctx) {
		return nil // 配置加载期间已收到退出:不建依赖、不注册
	}

	listenHost, port, err := c.ListenHostPort()
	if err != nil {
		return err
	}
	// 发布轨道(docs/design/release-track-gray-canary.md §2.5):canary 副本只处理路由服转来的客户端请求,
	// 不跑全局作用域的后台(重投、商务推进、维护选主、唤醒订阅、终态清理)。取值非法就拒启。
	releaseTrack, err := releasetrack.FromEnv()
	if err != nil {
		return err
	}

	runtime, root, relay, err := serverbase.LoadPublicationRuntime(*maintenancePlan, *maintenanceDir, *maintenanceSHA)
	if err != nil {
		return err
	}
	writer, err := authoritysql.LoadWriterConfig(os.Getenv)
	if err != nil {
		return err
	}
	svcCtx := svc.NewServiceContextWithAdmission(c, writer, root, relay)

	// 收尾所有权从这里开始:之后任何 return 都会 注销(若已注册)→ 排空(若已起服)→ 关资源 → 框架收尾。
	stopKillSwitch := func() {}
	stopAssetOpCleanup := func() {}
	if err := svcCtx.BindSourceStop(func(closeCtx context.Context) error {
		done := make(chan struct{})
		go func() { stopAssetOpCleanup(); close(done) }()
		select {
		case <-done:
			return nil
		case <-closeCtx.Done():
			return closeCtx.Err()
		}
	}); err != nil {
		return err
	}
	var serverSlot lifecycle.ServerSlot
	shutdown := &lifecycle.Shutdown{
		DrainTimeout:  lifecycle.DrainTimeout,
		FinishTimeout: lifecycle.FinishTimeout,
		// killswitch watch 与注销共用 svcCtx 的 etcd 客户端,必须在 svcCtx.Stop 关连接之前停;
		// 终态资产指令清理跑在 MySQL 上,同样必须在 svcCtx.Stop 关库之前停(stop 会等 goroutine 退出)。
		CloseAndReport: func() error {
			stopKillSwitch()
			stopAssetOpCleanup()
			closeCtx, cancel := context.WithTimeout(context.Background(), lifecycle.DrainTimeout)
			defer cancel()
			return svcCtx.StopAndReport(closeCtx)
		},
		FinishFramework: proc.Shutdown,
	}
	defer func() {
		stopSignals() // 启动失败时也从这里触发同一个 24s 硬截止
		root.CloseAdmission()
		shutdown.Server = serverSlot.TakeForShutdown()
		if err := shutdown.Stop(); err != nil {
			logx.Errorf("[trade] Shutdown cleanup exceeded its budget: %v", err)
			runErr = errors.Join(runErr, err)
		}
		_ = logx.Close()
	}()

	// 查表(D-14 第 4 条):只跑只读 Plan,不取迁移锁、不发 DDL,表由 `-migrate` 预建。放在起 gRPC 之前:表不对的 trade 一个请求都不该接。
	// 整体限时并接退出信号:Plan 只读、不写台账,中途取消没有副作用;库或网络卡住时报错退出交给编排重启,不在注册之前无限挂住。
	schemaCtx, schemaCancel := context.WithTimeout(ctx, startupSchemaCheckTimeout)
	schemaErr := ensureSchema(schemaCtx, svcCtx.DB, c, schemamigrate.Plan)
	schemaCancel()
	if schemaErr != nil {
		return schemaErr
	}
	fenceCtx, fenceCancel := context.WithTimeout(context.Background(), mysqlFenceCheckTimeout)
	fenceErr := rolefence.VerifySchema(fenceCtx, svcCtx.DB)
	fenceCancel()
	if fenceErr != nil {
		return fmt.Errorf("[trade] role_fence table is unavailable, run %s first: %w", migrateRemedyCommand, fenceErr)
	}
	// 没配协调者密钥拒启:参与者不可达时过户和删角会一直被拒,不如在启动时暴露。
	participant, err := rolefence.NewParticipantServer(svcCtx.DB, commerce.RolePending, commerce.RolePurge, os.Getenv(rolefence.CoordinatorSecretEnv))
	if err != nil {
		return fmt.Errorf("[trade] role fence participant setup failed: %w", err)
	}
	if exitRequested(ctx) {
		return nil
	}

	// 合服映射(docs/design/player-data-tidb-scaling-plan.md §7.1):可见性判定和按区查询都按它解析。
	// trade 没有全局库连接,从 data_service 取,读不到拒绝启动。放在起 gRPC 之前:不带映射的 trade 一个请求都不该接。
	if err := svcCtx.LoadMergedZones(ctx); err != nil {
		if exitRequested(ctx) {
			return nil
		}
		return err
	}

	// 启动时领第一段 listing_id / op_id:只为尽早暴露"IdSegment.Tags 漏登记 / data_service 不通",失败只告警。
	if finish, err := root.Enter(); err == nil {
		func() { defer finish(); svcCtx.WarmListingIDSegment() }()
	} else if !errors.Is(err, drainproof.ErrClosed) {
		return err
	}
	svcCtx.Assets.WarmAssetOpIDSegment()

	// 资产通道:scene 节点镜像 + outbox 重投循环,以及落地恢复的唤醒订阅与选主维护(日对账 + 自动放弃)。
	// 先于 gRPC 起,把上一轮留下的未决指令尽早投出去;ctx 取消(收到退出信号)即全部退出,连接在 svcCtx.Stop() 里关。
	svcCtx.StartAssetChannel(ctx, releaseTrack.RunsGlobalBackgroundWork())

	// 终态资产指令清理(trade.asset_op_cleanup,保留期外的终态行逐行删):与 AssetOp.Enabled 独立(同 guild),
	// 通道关着时历史终态行照样要清。必须在 ensureSchema 之后(表一定在)。装配失败即拒启:配置说要清却没在清,
	// 表会无界增长且没有任何报错。canary 副本不清(发布轨道设计 §2.5),由 stable 副本清。
	// 通道开着时按玩家分片,与重投、合同推进共用一份成员表(缺口清单第 25 条第二批);通道关着时没有成员表,清全部行。
	if c.AssetOp.CleanupEnabled && releaseTrack.RunsGlobalBackgroundWork() {
		hashPartitioned := authoritysql.Backend(c.MySQL.Backend) != authoritysql.BackendMySQL
		stop, err := svc.StartAssetOpCleanup(svcCtx.DB, c.AssetOp, hashPartitioned, svcCtx.AssetOpCleanupOwner(), root)
		if err != nil {
			return err
		}
		stopAssetOpCleanup = stop
	}

	// 连接池指标 mmorpg_sql_pool_*{sql_client="trade",pool="primary"}:只有交易库这一个池,抓取时现取 DBStats。
	// 不放进 NewServiceContext:单测会多次构造它,默认注册表重复注册会失败。
	sqlpoolstats.Register("trade", []string{sqlpoolstats.PrimaryPool}, sqlpoolstats.Single(sqlpoolstats.PrimaryPool, svcCtx.DB))
	// Prometheus /metrics(MetricsListenAddr 为空则不开)。
	svc.StartMetrics(c.MetricsListenAddr)

	// RPC 级热关停(shared/killswitch):复用 svcCtx 的 etcd 客户端;Start 非阻塞,etcd 不可达一律放行。
	ksCtx, ksCancel := context.WithCancel(context.Background())
	stopKillSwitch = ksCancel
	// NodeTypes:认 type/TradeNodeService/ 下的规则;注册成功后再 AddInstance(docs/design/rpc-kill-switch.md §5)。
	ks := killswitch.New(killswitch.Config{Prefix: c.KillSwitchPrefix, NodeTypes: []string{base.ENodeType_name[int32(nodeType)]}})
	ks.Start(ksCtx, svcCtx.Etcd)

	contentGuard, cgErr := contentguard.New("trade", c.ContentGuard)
	if cgErr != nil {
		return fmt.Errorf("trade content guard wiring failed: %w", cgErr)
	}
	deps := logic.NewDeps(svcCtx)
	deps.ContentGuard = contentGuard
	serverReady := make(chan struct{})
	s, err := zrpc.NewServer(c.RpcServerConf, func(grpcServer *grpc.Server) {
		// 两个服务挂在同一个 gRPC server 上:客户端协议与内部 TradeAdmin 的隔离靠会话拦截器的
		// 方法白名单(internal/session),以及 gate / 路由服不认 TradeAdmin 的消息号。
		tradepb.RegisterClientPlayerJubaozhaiServer(grpcServer, server.NewJubaozhaiServer(deps))
		tradepb.RegisterTradeAdminServer(grpcServer, server.NewAdminServer(deps))
		// 角色护栏的参与者接口:只有协调者(data_service)调,自带 ServiceCallAuth 鉴权;带会话的调用被 ③ 挡住。
		rfpb.RegisterRoleFenceParticipantServer(grpcServer, participant)
		if config.IsRelaxedMode(c.Mode) {
			reflection.Register(grpcServer)
		}
		// 把真实 grpc.Server 交给退出线程:go-zero 的 RpcServer.Stop() 只 logx.Close(),主动排空只能调它。
		serverSlot.Publish(grpcServer)
		close(serverReady)
	})
	if err != nil {
		return fmt.Errorf("trade RPC server construction failed: %w", err)
	}
	s.AddOptions(grpckeepalive.ServerOption(0, 0))
	// go-zero 自带拦截器在 NewServer 里已先加入,位于下面这条链的外层。
	gateIdentity, authErr := callerauth.GateInterceptor(os.Getenv)
	if authErr != nil {
		return authErr
	}
	onlineEntry, entryErr := roleidentity.EntryInterceptor(clientrpc.Callable)
	if entryErr != nil {
		return entryErr
	}
	ownership, ownershipErr := roleidentity.OwnershipInterceptor(svcCtx.Roles.VerifyOriginalOwner, commerce.OwnerRejected)
	if ownershipErr != nil {
		return ownershipErr
	}
	s.AddUnaryInterceptors(serverbase.RootAdmission(root), gateIdentity)
	s.AddUnaryInterceptors(buildUnaryInterceptors(ks, onlineEntry, ownership)...)

	// **先起 gRPC,再注册**(契约 §2)。Start 在监听失败时 panic:recover 成错误交回主线程,
	// 走同一条收尾后以非 0 退出(进程拉起方 / K8s 仍可见),不带着已创建的资源直接崩。
	serveDone := make(chan struct{})
	serveErr := make(chan error, 1)
	shutdown.ServeDone = serveDone
	go func() {
		var startErr error
		defer func() {
			if recovered := recover(); recovered != nil {
				startErr = fmt.Errorf("gRPC Start failed: %v", recovered)
			}
			serveErr <- startErr
			close(serveDone)
		}()
		s.Start()
	}()
	select {
	case <-serverReady:
	case <-ctx.Done():
		return nil
	case err := <-serveErr:
		return fmt.Errorf("trade gRPC listener is not ready: %v", err)
	}

	advertiseHost := advertisedHost(listenHost)
	regCtx, regCancel := context.WithTimeout(ctx, registerTimeout)
	nr, err := noderegistry.RegisterAfterListening(regCtx, svcCtx.Etcd, dialAddress(listenHost, port), listenProbeTimeout,
		noderegistry.Spec{
			// Prefix 由枚举名派生,不手写(契约 §2):"TradeNodeService.rpc"。合同推进分工的成员表读同一个前缀。
			Prefix:     svc.TradeNodeRpcPrefix(),
			NodeType:   uint32(nodeType),
			ZoneId:     c.ZoneId,
			LeaseTTL:   c.LeaseTTL,
			BuildValue: nodeInfoValueBuilder(c.ZoneId, advertiseHost, port, uint64(time.Now().Unix())),
			// trade 不以 node_id 派生任何持久身份(listing_id 来自号段,不是 snowflake),失租后换 id 继续服务即可。
			OnReclaimFailed: noderegistry.ReallocateNewID,
			OnNodeIDChanged: func(oldID, newID uint32) {
				logx.Errorf("[trade] Could not reclaim original node_id=%d after etcd lease loss; continuing with new node_id=%d", oldID, newID)
			},
			LogPrefix: "[trade]",
		})
	regCancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil // 注册期间收到退出信号:按正常退出收尾
		}
		return fmt.Errorf("trade node registration in etcd failed: %w", err)
	}
	shutdown.Unregister = nr.Close
	nr.KeepAlive()
	ks.AddInstance(nr.NodeUUID) // 认 instance/<本进程 uuid>/ 下的热关停规则
	// 注册拿到 node_uuid 之后合同推进才按片分工;之前成员表里若已有别的副本,本副本不推进任何片。
	svcCtx.BindWorkMember(nr.NodeUUID)

	controlCtx, cancelControl := context.WithCancel(ctx)
	controlDone := make(chan struct{})
	go func() {
		defer close(controlDone)
		if err := serverbase.DriveDrainRuntime(controlCtx, runtime, *maintenanceControlDir, root, relay, svcCtx.BindDrainRuntime, svcCtx.CloseSource, svcCtx.StopAndReport, func(prepareCtx context.Context) (*serverbase.PreparedPublication, error) {
			if err := prepareCtx.Err(); err != nil {
				return nil, err
			}
			if svcCtx.DB == nil || root.Pending() != 0 {
				return nil, drainproof.ErrHold
			}
			// 交易没有持久 Kafka consumer；Mall 拉新订单与清理都受 prepared SOURCE 拦截。
			return &serverbase.PreparedPublication{NoConsumers: true}, nil
		}); err != nil && controlCtx.Err() == nil {
			logx.Errorf("trade drain HOLD: %v", err)
		}
	}()
	defer func() { cancelControl(); <-controlDone }()

	fmt.Println("\n=============================================================")
	fmt.Println("  TRADE SERVICE STARTED SUCCESSFULLY")
	fmt.Println("=============================================================")
	fmt.Printf("  Listen:        %s\n", c.ListenOn)
	fmt.Printf("  Advertise:     %s\n", net.JoinHostPort(advertiseHost, strconv.FormatUint(uint64(port), 10)))
	fmt.Printf("  Mode:          %s\n", c.Mode)
	fmt.Printf("  etcd:          %v\n", c.Etcd.Hosts)
	fmt.Printf("  node_id:       %d (etcd CAS)\n", nr.NodeID())
	fmt.Printf("  node_uuid:     %s\n", nr.NodeUUID)
	fmt.Printf("  zone:          %d (affects registration path only)\n", c.ZoneId)
	// MySQLTarget 只含 host / 库名 / 用户名,绝不含密码。
	fmt.Printf("  mysql:         %s\n", svc.MySQLTarget(c.MySQL))
	fmt.Printf("  schema:        %s\n", schemaModeLabel(c))
	fmt.Printf("  market_scope:  %s\n", c.Market.Scope)
	fmt.Printf("  seed_enabled:  %v (TradeAdmin.SeedListing available only in Mode=dev|test)\n", config.IsRelaxedMode(c.Mode))
	fmt.Printf("  asset_channel: %s\n", assetChannelLabel(svcCtx))
	if c.MetricsListenAddr != "" {
		fmt.Printf("  metrics:       %s\n", c.MetricsListenAddr)
	}
	fmt.Println("=============================================================")

	select {
	case <-ctx.Done():
		logx.Info("[trade] Received shutdown signal; deregistering before draining RPCs")
	case err := <-serveErr:
		return fmt.Errorf("trade gRPC server exited early: %v", err)
	}
	return nil // 收尾在 defer 里按 注销 → 排空 → 关资源 → 框架收尾 执行
}

// watchHardDeadline 从进入退出(本进程收到信号、启动失败触发 stopSignals,或 go-zero proc 先于
// NotifyContext 收到的信号)开始计 lifecycle.HardTimeout,到点仍未收尾就强制退出。
// finished 在 runTrade 返回时关闭。go-zero 在 24s 时会给自己补发一次信号,但本进程的
// NotifyContext 若仍在订阅会吞掉它,所以不能指望框架强杀,必须自己兜底。
func watchHardDeadline(ctx context.Context, stopSignals context.CancelFunc, finished <-chan struct{}) {
	select {
	case <-finished:
		return
	case <-ctx.Done():
	case <-proc.Done():
		// proc 在 init 已接管信号;补收配置加载期发生、NotifyContext 未看到的退出。Windows 上是 nil 通道。
		stopSignals()
	}
	timer := time.NewTimer(lifecycle.HardTimeout)
	defer timer.Stop()
	select {
	case <-finished:
	case <-timer.C:
		fmt.Fprintf(os.Stderr, "[trade] Shutdown hard deadline of %v reached; forcing exit, completion of in-flight requests cannot be confirmed\n", lifecycle.HardTimeout)
		os.Exit(1)
	}
}

// exitRequested 报告是否已经收到退出(本进程 ctx 或 go-zero proc),用于在建依赖 / 起服 / 注册之前短路。
func exitRequested(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	case <-proc.Done():
		return true
	default:
		return false
	}
}

// buildUnaryInterceptors 组装本服务的一元拦截器链。返回的切片顺序**就是执行顺序**(第一个是最外层)。
// 抽成函数是为了让链本身可测(trade_test.go),理由同 chat / guild。
// onlineEntry 是在线域共用的入口准入(roleidentity.EntryInterceptor),ownership 是其后的原角色归属预检
// (roleidentity.OwnershipInterceptor),都由装配层传入,不得为 nil。
func buildUnaryInterceptors(ks *killswitch.Switch, onlineEntry, ownership grpc.UnaryServerInterceptor) []grpc.UnaryServerInterceptor {
	return []grpc.UnaryServerInterceptor{
		// ① 流量统计最外层:被热关停短路、被会话准入拒绝的请求也要被统计到。
		grpcstats.New(grpcstats.Options{}).UnaryServerInterceptor(),

		// ② 热关停紧跟其后,尽早短路:命中后会话解码、in-band 定性、MySQL / data_service 访问统统不做。
		ks.UnaryServerInterceptor(),

		// ③ 入口准入(docs/design/gate-online-identity.md §9.2):客户端方法必须带 gate 签名的完整原身份;
		//    带会话调非客户端方法(TradeAdmin.*、RoleFenceParticipant.*)→ PermissionDenied;会话未验签 → Unauthenticated;
		//    不带会话的内部调用放行。放在 serverbase 之前:被拒绝的调用没进业务链路,不计入业务耗时。
		onlineEntry,

		// ④ 原角色归属预检(§9.3):带原身份的客户端请求不加锁读一次本库护栏副本,角色已不归这份原身份 → PermissionDenied,
		//    这一次判不了 → Aborted。浏览、详情、我的货架、收藏、盘口挂单列表不进合同事务,靠这一层核归属;
		//    合同写入仍在提交点持锁复核。紧跟入口准入:它要用 ③ 捕获的原身份,被拒绝的调用同样没进业务链路。
		ownership,

		// ⑤ in-band 故障定性:handler 一律 `return resp, nil`,这层读 TipInfoMessage.id 按 Tip.xlsx 的
		//    fault 列定性(kServiceUnavailable = 故障告警,其余 = 业务拒绝)。紧贴 handler。
		serverbase.UnaryInterceptor(serverbase.Options{
			TipClassifier: constants.TipClassifier(),
		}),
	}
}

// schemaRunner 是 schemamigrate.Up / schemamigrate.Plan 的函数形状;抽出来让启动期建表策略可单测。
type schemaRunner func(ctx context.Context, db *sql.DB, opts schemamigrate.Options) (schemamigrate.Report, error)

// schemaOptions 是启动路径与 -migrate 共用的迁移选项:库名断言用代码常量(Validate 已保证配置与之相等),
// 表清单只来自 data.Tables(),热表在 TiDB 上的哈希分区只来自 data.HashPartitions();锁等待 / 语句超时取 schemamigrate 默认值。
func schemaOptions() schemamigrate.Options {
	return schemamigrate.Options{
		Database:       data.DatabaseName,
		Tables:         data.Tables(),
		HashPartitions: data.HashPartitions(),
		Logf:           logx.Infof,
	}
}

// ensureSchema 是常驻启动的查表策略(D-14 第 4 条),只读、不发 DDL:
//   - 常驻入口拒绝 AutoMigrate=true；表结构必须先由独立迁移命令准备。
//   - 不写或 false:只跑只读 Plan(不取迁移锁,多副本同时起也不互等);有待执行语句或需人工项 → 返回错误,并带上补救命令。
//   - 缺普通索引从 Warning 升级成阻断(见 missingIndexError)。
//
// 参数里只有 plan、没有 Up:常驻路径发不出 DDL 由签名保证。整体时限由调用方的 ctx 给(runTrade 用 startupSchemaCheckTimeout)。
func ensureSchema(ctx context.Context, db *sql.DB, c config.Config, plan schemaRunner) error {
	opts := schemaOptions()
	if c.AutoMigrateRequested() {
		return errors.New("resident service must not run automatic DDL, disable AutoMigrate and run -migrate explicitly")
	}

	report, err := plan(ctx, db, opts)
	logReport("schemamigrate.Plan", report)
	if err != nil {
		return fmt.Errorf("[trade] Schema.AutoMigrate=false, startup schema check failed (database %s), refusing to start; once the database is reachable run %s: %w",
			data.DatabaseName, migrateRemedyCommand, err)
	}
	if !report.Clean() {
		return fmt.Errorf("[trade] Schema.AutoMigrate=false and database %s does not match proto/trade/trade_table.proto"+
			" (%d pending statements, %d manual items), refusing to start; run %s first",
			data.DatabaseName, len(report.Statements), len(report.Manual), migrateRemedyCommand)
	}
	// Report.Clean() 只看 Statements 与 Manual,缺索引落在 Warnings 里,所以单独判。
	return missingIndexError(report)
}

// missingIndexError 把缺普通索引从告警升级成阻断错误;没有缺索引时返回 nil。
//
// schemamigrate 对**已存在的表**只 ADD COLUMN,不会补建 proto 新声明的普通索引 —— 它把这件事记成 Warning,
// 而 Warning 不进 ExitCode。放过去等于带着缺索引的表对外服务:依赖这些索引的查询与后台扫描退化成全表扫,全程零报错。
// 判断按报告项的结构化类别(Report.MissingIndexes),不匹配告警文案。
// 这是全仓口径(friend / guild / mail / rank 相同;trade 2026-11-12 补齐):缺索引即拒启,-migrate 以 4 退出。
// 补救命令不指向 -migrate:它同样不补建索引,指过去只会让人白跑一趟。
func missingIndexError(r schemamigrate.Report) error {
	missing := schemamigrate.Messages(r.MissingIndexes())
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("[trade] database %s is missing %d plain indexes declared in proto, refusing to start"+
		" (schemamigrate does not create them on existing tables; using the table and index names from the warnings, run "+
		"`ALTER TABLE <table> ADD INDEX <index> (<columns...>);` by hand, or drop and recreate the database during development): %s",
		data.DatabaseName, len(missing), strings.Join(missing, "; "))
}

// runMigration 是 -migrate 的实现:只连 MySQL(配了 DbPlacement 时先读一次 etcd 里的映射),不起 gRPC、不连 data_service。
// allowModify 只接收本次显式迁移的命令行授权,启动期 ensureSchema 不使用它。
// 输出走 stdout / stderr,退出码按 schemamigrate.ExitCode(D-14),部署脚本与 K8s Job 直接读。
func runMigration(c config.Config, allowModify bool, openMySQL func(config.MySQLConf) (*sql.DB, error), up schemaRunner) int {
	fmt.Printf("trade schema migration: %s\n", svc.MySQLTarget(c.MySQL))
	db, err := openMySQL(c.MySQL)
	if err != nil {
		code := schemamigrate.ExitCode(schemamigrate.Report{}, err)
		fmt.Fprintf(os.Stderr, "schema migration FAILED (exit %d): %v\n", code, err)
		return code
	}
	defer func() { _ = db.Close() }()

	opts := schemaOptions()
	opts.AllowModifyColumn = allowModify
	report, err := up(context.Background(), db, opts)
	printReport(os.Stdout, report)
	code := schemamigrate.ExitCode(report, err)
	// 缺索引在 schemamigrate 里只是 Warning,不进 ExitCode。trade-migrate Job 只看退出码:这里不升级成 ExitManual 的话,
	// Job 会绿着结束,随后起来的 trade Pod 又被 ensureSchema 拦下。两条路径用同一个判据;迁移本身已失败时不改退出码。
	if code == schemamigrate.ExitOK {
		if missErr := missingIndexError(report); missErr != nil {
			fmt.Fprintf(os.Stderr, "schema migration needs manual action (exit %d): %v\n", schemamigrate.ExitManual, missErr)
			return schemamigrate.ExitManual
		}
	}
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "schema migration FAILED (exit %d): %v\n", code, err)
	case code != 0:
		fmt.Fprintf(os.Stderr, "schema migration needs manual action (exit %d): %d item(s) listed above\n", code, len(report.Manual))
	default:
		fmt.Printf("schema migration OK: %s synced from proto/trade/trade_table.proto (%d statement(s) executed)\n",
			data.DatabaseName, len(report.Statements))
	}
	return code
}

// reportLines 把迁移报告展开成可读行(Statements / Warnings / Manual 各一段)。
func reportLines(r schemamigrate.Report) []string {
	var lines []string
	for _, s := range r.Statements {
		lines = append(lines, "  statement: "+s)
	}
	for _, w := range r.Warnings {
		lines = append(lines, "  warning:   "+w)
	}
	for _, m := range r.Manual {
		lines = append(lines, "  MANUAL:    "+m)
	}
	return lines
}

func printReport(w io.Writer, r schemamigrate.Report) {
	for _, line := range reportLines(r) {
		fmt.Fprintln(w, line)
	}
}

// logReport 把启动期只读核对(Plan)的报告写进日志:需人工项与告警用 Error,待执行语句用 Info。
func logReport(stage string, r schemamigrate.Report) {
	for _, s := range r.Statements {
		logx.Infof("[trade] %s statement: %s", stage, s)
	}
	for _, w := range r.Warnings {
		logx.Errorf("[trade] %s warning: %s", stage, w)
	}
	for _, m := range r.Manual {
		logx.Errorf("[trade] %s MANUAL: %s", stage, m)
	}
}

// assetChannelLabel 是横幅里的资产通道状态:启用 / 关闭各一行,**不打印密钥**,
// 只打印它该来自哪个环境变量名。这一行是运维在启动日志里唯一能一眼看到这件事的地方。
//
// 只有两种形态到得了这里:AssetOp.Enabled=false(默认,通道根本没装配),
// 或通道已装配且可签名。Enabled=true 而密钥缺失 / 过短时 svc.NewServiceContext 已经拒启
// (fail-closed),进程走不到横幅 —— 所以这里不再有"开着但不可用"的第三种说法。
func assetChannelLabel(svcCtx *svc.ServiceContext) string {
	if svcCtx.Assets.Enabled() {
		return "enabled (caller=" + svc.AssetOpCaller + ", secret from environment variable " + svc.AssetOpSecretEnv +
			"; scene node mirror + outbox redelivery loop started)"
	}
	return "disabled (AssetOp.Enabled=false; no shared Redis dial, no scene node mirror, no redelivery loop; " +
		"browse / detail / favorites unaffected, listing escrow and delivery are all rejected)"
}

// schemaModeLabel 是横幅里的建表策略描述。
func schemaModeLabel(c config.Config) string {
	if c.AutoMigrateRequested() {
		return "resident auto-migration refused; run standalone -migrate first"
	}
	return "plan-only (tables owned by " + migrateRemedyCommand + ")"
}

// nodeInfoValueBuilder 返回 noderegistry 的 BuildValue 回调:按 C++ NodeInfo 约定生成 protojson。
// shared 不 import proto 模块(契约 §2),所以 NodeInfo 由调用方拼;字段填法与 chat.go 相同。
// trade_test.go 的 TestNodeInfoValueMatchesRegistryContract 钉住注册前校验要求的字段。
func nodeInfoValueBuilder(zoneId uint32, host string, port uint32, launchTime uint64) func(nodeID uint32, nodeUUID string) ([]byte, error) {
	return func(nodeID uint32, nodeUUID string) ([]byte, error) {
		info := &base.NodeInfo{
			NodeId:       nodeID,
			NodeType:     uint32(nodeType),
			ZoneId:       zoneId,
			NodeUuid:     nodeUUID,
			LaunchTime:   launchTime,
			ProtocolType: uint32(base.ENodeProtocolType_PROTOCOL_GRPC),
			Endpoint:     &base.EndpointComp{Ip: host, Port: port},
			GrpcEndpoint: &base.EndpointComp{Ip: host, Port: port},
		}
		return protojson.Marshal(info)
	}
}

// dialAddress 是注册前"探端口"用的拨号地址:监听 0.0.0.0 / :: 时本机只能拨 loopback。
func dialAddress(listenHost string, port uint32) string {
	host := listenHost
	if isUnspecifiedHost(host) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.FormatUint(uint64(port), 10))
}

// isUnspecifiedHost:""、0.0.0.0、:: 这类"监听所有网卡"的 host,不能原样写进 NodeInfo。
func isUnspecifiedHost(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// advertisedHost 决定写进 NodeInfo 的 IP(与 chat.go advertisedHost 同一口径):
// POD_IP 优先 → ListenOn 的具体 host → 本机第一个非 loopback IP → 127.0.0.1。
func advertisedHost(listenHost string) string {
	if podIP := os.Getenv("POD_IP"); podIP != "" {
		return podIP
	}
	if !isUnspecifiedHost(listenHost) {
		return listenHost
	}
	if ip := netx.InternalIp(); ip != "" {
		return ip
	}
	return "127.0.0.1"
}
