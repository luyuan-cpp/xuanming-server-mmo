// player_inbox 服务:玩家持久收件箱(docs/design/player-inbox-service.md,设计 v1.0;D3 独立进程)。
//
// 全局一份、多副本、进程无状态:数据在独占库 mmorpg_player_inbox(port-decisions D-14)。
// 调用方:
//   - C++ scene:PlayerInbox.FetchItems / AckItems(经 etcd 前缀 PlayerInboxNodeService.rpc 发现);
//   - 运维工具:PlayerInboxAdmin.*(直连,metadata x-admin-token;口令为空 = 运维面停用)。
//
// 两种运行形态(同 go/trade):
//   - 常驻服务(默认):查表(只读核对,不建表)→ metrics → 依赖(节点镜像、后台循环)→ killswitch → gRPC → 注册 etcd;
//   - `-migrate`:只连 MySQL 跑一次 schemamigrate.Up,按 D-14 退出码退出(K8s player-inbox-migrate Job 用),
//     不起 gRPC、不连 Redis / Kafka / data_service;etcd 只在配了 DbPlacement 时读一次映射(state=MOVING 拒绝)。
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
	"shared/drainproof"
	"shared/rolefence"
	"strconv"
	"strings"
	"syscall"
	"time"

	"player_inbox/internal/config"
	"player_inbox/internal/constants"
	"player_inbox/internal/data"
	"player_inbox/internal/inbox"
	"player_inbox/internal/lifecycle"
	"player_inbox/internal/logic"
	"player_inbox/internal/metrics"
	"player_inbox/internal/server"
	"player_inbox/internal/svc"

	base "proto/common/base"
	inboxpb "proto/player_inbox"
	rfpb "proto/role_fence"

	"schemamigrate"

	"shared/buildinfo"
	"shared/clockcheck"
	"shared/grpckeepalive"
	"shared/grpcstats"
	"shared/killswitch"
	"shared/noderegistry"
	"shared/serverbase"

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
	configFile = flag.String("f", "etc/player_inbox.yaml", "the config file")

	// migrateOnly 是生产用的显式建表入口(D-14 第 4 条):`player_inbox -f <yaml> -migrate` 只对 mmorpg_player_inbox
	// 用独立 Schema 能力执行一次正式迁移后退出；常驻启动仅核对表结构。
	// 退出码按 schemamigrate.ExitCode:0 成功 / 1 错误 / 3 锁被占(K8s Job 按 backoff 重试)/ 4 需人工。
	migrateOnly = flag.Bool("migrate", false, "run schemamigrate.Up on mmorpg_player_inbox and exit (0 ok / 1 error / 3 lock busy / 4 manual)")
	// 改列授权只属于显式迁移:常驻启动不发任何 DDL(Schema.AutoMigrate=true 直接拒启),不带 -migrate 单用它也拒启。
	allowModify = flag.Bool("allow-modify", false, "only with -migrate: allow MODIFY COLUMN after manual review; never for resident startup")

	showVersion = flag.Bool("version", false, "print version and exit")
)

// nodeType 本服务的节点类型(proto/common/base/node.proto = 30)。
const nodeType = base.ENodeType_PlayerInboxNodeService

const (
	// listenProbeTimeout:等本进程 gRPC 端口可连的上限。先探端口再注册,scene 才不会在监听建立前选中本节点。
	listenProbeTimeout = 30 * time.Second
	// registerTimeout:注册整体(探端口 + etcd CAS)的上限,须大于 listenProbeTimeout。
	registerTimeout = 45 * time.Second
	// startupSchemaCheckTimeout:常驻启动只读查表(ensureSchema 的 Plan)的整体上限,与 match 启动查表同值,
	// 各常驻服务统一(取值依据见 docs/design/xuanming-port-decisions-20260910.md D-14 第 4 条)。
	startupSchemaCheckTimeout = 30 * time.Second
)

// migrateRemedyCommand 是 Schema.AutoMigrate=false 且库与 proto 不一致时打印给运维的补救命令。
const migrateRemedyCommand = "player_inbox -f etc/player_inbox.yaml -migrate"

var maintenancePlan = flag.String("maintenance-drain-plan", "", "path to the formal typed maintenance drain runtime manifest")
var maintenanceDir = flag.String("maintenance-drain-dir", "", "private directory holding the drain originals")
var maintenanceSHA = flag.String("maintenance-drain-sha256", "", "SHA256 of the runtime manifest file")
var maintenanceControlDir = flag.String("maintenance-drain-control-dir", os.Getenv("MMORPG_MAINTENANCE_CONTROL_DIR"), "private directory where this boot receives drain requests")

func main() {
	flag.Parse()
	// 版本行直写 stdout,先于读配置与 logx 初始化:进程在配置 / 依赖阶段就崩溃时也已留下"跑的是哪一版"。
	fmt.Println(buildinfo.StartupLine("player_inbox"))
	if *showVersion {
		return
	}
	clockcheck.MustPass("player_inbox")
	if err := validateMigrationFlags(*migrateOnly, *allowModify); err != nil {
		fmt.Fprintf(os.Stderr, "[player_inbox] %v\n", err)
		os.Exit(schemamigrate.ExitFailed)
	}

	var c config.Config
	// conf.MustLoad 会自动调用 (*Config).Validate(go-zero v1.10.0),不合法即 Fatalf 退出。
	conf.MustLoad(*configFile, &c)

	if *migrateOnly {
		os.Exit(runMigration(c, *allowModify, svc.OpenSchemaMySQL, migrateUp))
	}
	// 共享 Redis 口令(SharedRedisPasswordEnv,K8s 上经 Secret redis-auth 注入)。-migrate 不连 Redis,迁移 Job 也不注入这个变量,
	// 所以放在它之后。
	if err := c.ResolveSharedRedisPassword(os.LookupEnv); err != nil {
		fmt.Fprintf(os.Stderr, "[player_inbox] %v\n", err)
		os.Exit(1)
	}
	if err := runPlayerInbox(c); err != nil {
		fmt.Fprintf(os.Stderr, "[player_inbox] %v\n", err)
		os.Exit(1)
	}
}

// migrateUp 是 -migrate 的迁移动作:业务表之外,建本逻辑库自带的写者闸门表和角色护栏副本表(都跟着库走,见 docs/design/horizontal-scale-logical-db.md §2、§3)。
// 最后在 TiDB 上给流表、条目表、审计表设禁止合并并预切(inbox.PresplitTiDB;MySQL 上什么都不做);失败按迁移失败算,重跑幂等。
// 业务表有需人工项时停在那一步(schemamigrate.UpThen):接着往下跑,后面的步骤在结构不对的库上报错,退出码 4 就被盖成 1。
func migrateUp(ctx context.Context, db *sql.DB, opts schemamigrate.Options) (schemamigrate.Report, error) {
	return schemamigrate.UpThen(ctx, db, opts, func() error {
		if err := authoritysql.EnsureCatalogSchema(ctx, db, opts.Database); err != nil {
			return err
		}
		if err := rolefence.EnsureSchema(ctx, db); err != nil {
			return err
		}
		return inbox.PresplitTiDB(ctx, db, opts.Database)
	})
}

// validateMigrationFlags 在读配置、连接数据库之前拒绝意外的常驻改列授权。
func validateMigrationFlags(migrateOnly, allowModify bool) error {
	if allowModify && !migrateOnly {
		return errors.New("-allow-modify must be used together with -migrate; resident startup never allows MODIFY COLUMN")
	}
	return nil
}

// runPlayerInbox 是常驻服务形态。启动失败与正常退出走同一条收尾(lifecycle.Shutdown),返回的 error 决定退出码。
// 停机顺序同 go/trade:① 注销 → ② 排空 gRPC(≤5s)→ ③ 停 killswitch / metrics,取消后台循环并有界等待,
// 关 Kafka / Redis / DB / etcd → ④ 框架收尾(≤2s);24s 硬截止兜底。
func runPlayerInbox(c config.Config) (runErr error) {
	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	lifecycle.Configure(&c.RpcServerConf) // 必须早于 zrpc.NewServer
	finished := make(chan struct{})
	defer close(finished)
	go watchHardDeadline(ctx, stopSignals, finished)
	if exitRequested(ctx) {
		return nil
	}
	sceneCaller, err := server.NewSceneCallerFromEnv()
	if err != nil {
		return err
	}
	// Match 结算生产面的密钥与场景消费密钥在同一处读;缺失不拒启(理由见 resolveMatchProducer)。
	matchProducer, err := resolveMatchProducer(c.PlayerInbox.EnqueueTypes, os.Getenv, metrics.SetBattleProducerReady)
	if err != nil {
		return err
	}

	listenHost, port, err := c.ListenHostPort()
	if err != nil {
		return err
	}
	// 运维口令:字面 AdminToken 或 AdminTokenEnv 指向的环境变量(Secret 注入);空 = 运维面停用(fail-closed)。
	adminToken, err := c.PlayerInbox.ResolveAdminToken(os.Getenv)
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
	svcCtx, err := svc.NewServiceContextWithAdmission(c, writer, root, relay)
	if err != nil {
		return err
	}

	stopKillSwitch := func() {}
	stopMetrics := func() {}
	var serverSlot lifecycle.ServerSlot
	shutdown := &lifecycle.Shutdown{
		DrainTimeout:  lifecycle.DrainTimeout,
		FinishTimeout: lifecycle.FinishTimeout,
		// killswitch watch、节点镜像与注销共用 svcCtx 的 etcd 客户端;后台循环跑在 MySQL / 核心 Redis 上:
		// 都必须在 svcCtx.Stop 关连接之前停(Stop 先取消循环并有界等待)。
		CloseAndReport: func() error {
			stopKillSwitch()
			stopMetrics()
			closeCtx, cancel := context.WithTimeout(context.Background(), lifecycle.DrainTimeout)
			defer cancel()
			return svcCtx.StopAndReport(closeCtx)
		},
		FinishFramework: proc.Shutdown,
	}
	defer func() {
		stopSignals()
		root.CloseAdmission()
		shutdown.Server = serverSlot.TakeForShutdown()
		if err := shutdown.Stop(); err != nil {
			logx.Errorf("[player_inbox] Shutdown cleanup exceeded its budget: %v", err)
			runErr = errors.Join(runErr, err)
		}
		_ = logx.Close()
	}()

	// 查表(D-14 第 4 条):只跑只读 Plan,不建表(表由 -migrate 预建)。放在起 gRPC 之前:表不对的收件箱一个请求都不该接。
	// 整体限时并接退出信号:Plan 只读,中途取消没有副作用;库或网络卡住时报错退出交给编排重启,不在注册之前无限挂住。
	schemaCtx, schemaCancel := context.WithTimeout(ctx, startupSchemaCheckTimeout)
	schemaErr := ensureSchema(schemaCtx, svcCtx.DB, c, schemamigrate.Plan)
	schemaCancel()
	if schemaErr != nil {
		return schemaErr
	}
	indexCtx, indexCancel := context.WithTimeout(context.Background(), 5*time.Second)
	indexErr := inbox.CheckAuthorityIndexes(indexCtx, svcCtx.DB)
	indexCancel()
	if indexErr != nil {
		return indexErr
	}
	// 没配协调者密钥拒启:参与者不可达时过户和删角会一直被拒,不如在启动时暴露。
	participant, err := rolefence.NewParticipantServer(svcCtx.DB, inbox.RolePending, inbox.RolePurge, os.Getenv(rolefence.CoordinatorSecretEnv))
	if err != nil {
		return fmt.Errorf("[player_inbox] role fence participant: %w", err)
	}
	if exitRequested(ctx) {
		return nil
	}

	metrics.Register(svcCtx.DB)
	stopMetrics = metrics.StartHTTP(c.MetricsListenAddr)

	// scene 节点镜像 + 选主后台循环(清理 / 提醒补发 / gauge / 对账)。必须在 ensureSchema 之后(表一定在)。
	svcCtx.Start(ctx)

	// RPC 级热关停(shared/killswitch):复用 svcCtx 的 etcd 客户端;Start 非阻塞,etcd 不可达一律放行。
	ksCtx, ksCancel := context.WithCancel(context.Background())
	stopKillSwitch = ksCancel
	// NodeTypes:认 type/PlayerInboxNodeService/ 下的规则;注册成功后再 AddInstance(docs/design/rpc-kill-switch.md §5)。
	// AckItems 是投递回执(受保护,§8):挡住它会让已经发出的条目重复投递,只有精确规则能关。
	ks := killswitch.New(killswitch.Config{
		Prefix:    c.KillSwitchPrefix,
		NodeTypes: []string{base.ENodeType_name[int32(nodeType)]},
		Protected: []string{inboxpb.PlayerInbox_AckItems_FullMethodName},
	})
	ks.Start(ksCtx, svcCtx.Etcd)

	budget := c.RequestBudget()
	sanction := logic.GmSanctionDeps{Store: svcCtx.Store, Audit: inbox.InsertAudit, Now: time.Now}
	serverReady := make(chan struct{})
	s, err := zrpc.NewServer(c.RpcServerConf, func(grpcServer *grpc.Server) {
		inboxpb.RegisterPlayerInboxServer(grpcServer, server.NewPlayerInboxServer(svcCtx.Store, budget, sceneCaller, matchProducer))
		inboxpb.RegisterPlayerInboxAdminServer(grpcServer, server.NewAdminServer(svcCtx.Store, sanction, svcCtx.Ledgers, svcCtx.ItemGainBlocks, budget,
			c.PlayerInbox.AdminAllowUnapproved))
		// 角色护栏的参与者接口:只有协调者(data_service)调,自带 ServiceCallAuth 鉴权。
		rfpb.RegisterRoleFenceParticipantServer(grpcServer, participant)
		if config.IsRelaxedMode(c.Mode) {
			reflection.Register(grpcServer)
		}
		serverSlot.Publish(grpcServer)
		close(serverReady)
	})
	if err != nil {
		return fmt.Errorf("player_inbox RPC construction failed: %w", err)
	}
	s.AddOptions(grpckeepalive.ServerOption(0, 0))
	s.AddUnaryInterceptors(serverbase.PublicationAdmission(root, relay, map[string]bool{
		inboxpb.PlayerInbox_FetchItems_FullMethodName:              true,
		inboxpb.PlayerInbox_AckItems_FullMethodName:                true,
		inboxpb.PlayerInbox_EnqueueBattleSettlement_FullMethodName: true,
		inboxpb.PlayerInbox_LookupBattleSettlement_FullMethodName:  true,
	}, svcCtx.RelayIngress))
	s.AddUnaryInterceptors(buildUnaryInterceptors(ks, adminToken)...)

	// **先起 gRPC,再注册**(契约 §2)。Start 在监听失败时 panic:recover 成错误交回主线程。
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
		return fmt.Errorf("player_inbox gRPC listener not ready: %v", err)
	}

	advertiseHost := advertisedHost(listenHost)
	regCtx, regCancel := context.WithTimeout(ctx, registerTimeout)
	nr, err := noderegistry.RegisterAfterListening(regCtx, svcCtx.Etcd, dialAddress(listenHost, port), listenProbeTimeout,
		noderegistry.Spec{
			// Prefix 由枚举名派生,不手写:"PlayerInboxNodeService.rpc"。
			Prefix:     base.ENodeType_name[int32(nodeType)] + ".rpc",
			NodeType:   uint32(nodeType),
			ZoneId:     c.ZoneId,
			LeaseTTL:   c.LeaseTTL,
			BuildValue: nodeInfoValueBuilder(c.ZoneId, advertiseHost, port, uint64(time.Now().Unix())),
			// 收件箱不以 node_id 派生任何持久身份(seq 来自流行,不是 snowflake),失租后换 id 继续服务即可。
			OnReclaimFailed: noderegistry.ReallocateNewID,
			OnNodeIDChanged: func(oldID, newID uint32) {
				logx.Errorf("[player_inbox] Could not reclaim original node_id=%d after etcd lease loss; continuing with new node_id=%d", oldID, newID)
			},
			LogPrefix: "[player_inbox]",
		})
	regCancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("player_inbox node registration in etcd failed: %w", err)
	}
	shutdown.Unregister = nr.Close
	nr.KeepAlive()
	ks.AddInstance(nr.NodeUUID) // 认 instance/<本进程 uuid>/ 下的热关停规则
	// 定时对账的分片成员表靠 node_uuid 认出自己;在这之前本副本不负责任何对账分片(svc.ServiceContext.SetNodeUUID)。
	svcCtx.SetNodeUUID(nr.NodeUUID)

	controlCtx, cancelControl := context.WithCancel(ctx)
	controlDone := make(chan struct{})
	go func() {
		defer close(controlDone)
		if err := serverbase.DriveDrainRuntime(controlCtx, runtime, *maintenanceControlDir, root, relay, svcCtx.BindDrainRuntime, svcCtx.CloseSource, svcCtx.StopAndReport, func(prepareCtx context.Context) (*serverbase.PreparedPublication, error) {
			if err := prepareCtx.Err(); err != nil {
				return nil, err
			}
			if svcCtx.Store == nil || svcCtx.DB == nil || root.Pending() != 0 {
				return nil, drainproof.ErrHold
			}
			return &serverbase.PreparedPublication{NoConsumers: true}, nil
		}); err != nil && controlCtx.Err() == nil {
			logx.Errorf("player_inbox drain HOLD: %v", err)
		}
	}()
	defer func() { cancelControl(); <-controlDone }()

	fmt.Println("\n=============================================================")
	fmt.Println("  PLAYER INBOX SERVICE STARTED SUCCESSFULLY")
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
	fmt.Printf("  control_redis: %s\n", c.EffectiveControlRedis().Describe())
	playerRedisConf := c.EffectivePlayerRedis()
	fmt.Printf("  player_redis:  %s\n", playerRedisConf.Describe())
	fmt.Printf("  kafka:         %v\n", c.Kafka.Brokers)
	fmt.Printf("  enqueue_types: %v (empty = all disabled)\n", c.PlayerInbox.EnqueueTypes)
	fmt.Printf("  battle_producer: %s\n", battleProducerLabel(matchProducer.Ready()))
	fmt.Printf("  admin:         %s\n", adminLabel(adminToken != ""))
	if c.MetricsListenAddr != "" {
		fmt.Printf("  metrics:       %s\n", c.MetricsListenAddr)
	}
	fmt.Println("=============================================================")

	select {
	case <-ctx.Done():
		logx.Info("[player_inbox] Received shutdown signal; deregistering before draining RPCs")
	case err := <-serveErr:
		return fmt.Errorf("player_inbox gRPC server exited early: %v", err)
	}
	return nil
}

// resolveMatchProducer 在装配层读 Match 结算生产面(EnqueueBattleSettlement / LookupBattleSettlement)的签名密钥,
// 并把装配状态写进 gauge(setReady,生产为 metrics.SetBattleProducerReady)。
//
// 密钥缺失或不足 32 字节时**不拒启**,这是有意的取舍:k8s_deploy.ps1 只在全球匹配启用时注入它
// (Add-PlayerInboxMatchSecretEnv),而仓库默认的 PlayerInbox.EnqueueTypes 列了 PLAYER_INBOX_MSG_BATTLE_SETTLEMENT;
// 拒启会让没开全球匹配的部署连 GM 处置与 scene 消费一起起不来。所以两个 Battle 方法照旧回 Unavailable
// (Match 侧按原件重试,不丢),白名单里有 BATTLE 时启动打一条 ERROR、gauge 置 0,值班看得见,不再静默。
// scene 密钥缺失仍拒启(server.NewSceneCallerFromEnv):没有它收件箱对 scene 毫无用处,两者口径不同。
// 返回的 error 只来自白名单解析(config.Validate 已先拦过,这里不会真的走到)。
func resolveMatchProducer(enqueueTypes []string, getenv func(string) string, setReady func(bool)) (server.MatchProducer, error) {
	allowed, err := config.ParseEnqueueTypes(enqueueTypes)
	if err != nil {
		return server.MatchProducer{}, err
	}
	producer, keyErr := server.NewMatchProducer(getenv(server.MatchProducerSecretEnv))
	setReady(keyErr == nil)
	if keyErr == nil {
		return producer, nil
	}
	if _, battle := allowed[inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_BATTLE_SETTLEMENT]; battle {
		logx.Errorf("[player_inbox] %s is missing or shorter than 32 bytes while PlayerInbox.EnqueueTypes lists "+
			"PLAYER_INBOX_MSG_BATTLE_SETTLEMENT: battle settlement enqueue is unavailable (EnqueueBattleSettlement / "+
			"LookupBattleSettlement return Unavailable and Match keeps retrying); k8s_deploy.ps1 injects it only when global "+
			"match is enabled (Secret domain-service-secrets key player-inbox-match)", server.MatchProducerSecretEnv)
	} else {
		logx.Infof("[player_inbox] %s not set; battle settlement producer disabled (PLAYER_INBOX_MSG_BATTLE_SETTLEMENT is not in EnqueueTypes)",
			server.MatchProducerSecretEnv)
	}
	return producer, nil
}

// watchHardDeadline 从进入退出开始计 lifecycle.HardTimeout,到点仍未收尾就强制退出(同 go/trade)。
func watchHardDeadline(ctx context.Context, stopSignals context.CancelFunc, finished <-chan struct{}) {
	select {
	case <-finished:
		return
	case <-ctx.Done():
	case <-proc.Done():
		stopSignals()
	}
	timer := time.NewTimer(lifecycle.HardTimeout)
	defer timer.Stop()
	select {
	case <-finished:
	case <-timer.C:
		fmt.Fprintf(os.Stderr, "[player_inbox] Shutdown hard deadline of %v reached; forcing exit, completion of in-flight requests cannot be confirmed\n", lifecycle.HardTimeout)
		os.Exit(1)
	}
}

// exitRequested 报告是否已经收到退出(本进程 ctx 或 go-zero proc)。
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
func buildUnaryInterceptors(ks *killswitch.Switch, adminToken string) []grpc.UnaryServerInterceptor {
	return []grpc.UnaryServerInterceptor{
		// ① 流量统计最外层:被热关停短路、被运维鉴权拒绝的请求也要被统计到。
		grpcstats.New(grpcstats.Options{}).UnaryServerInterceptor(),

		// ② 热关停紧跟其后,尽早短路:命中后鉴权、MySQL / Redis 访问统统不做。
		ks.UnaryServerInterceptor(),

		// ③ 运维面鉴权:只拦 PlayerInboxAdmin.*;口令为空 = 运维面停用,错误 / 缺失 → PermissionDenied。
		//    放在 serverbase 之前:被拒绝的调用没进业务链路,不计入业务耗时。
		server.AdminAuthInterceptor(adminToken),

		// ④ in-band 故障定性:handler 一律 `return resp, nil`,这层读 TipInfoMessage.id 按 Tip.xlsx 的
		//    fault 列定性(kPlayerInboxStoreUnavailable = 故障告警,其余 = 业务拒绝)。紧贴 handler。
		serverbase.UnaryInterceptor(serverbase.Options{
			TipClassifier: constants.TipClassifier(),
		}),
	}
}

// schemaRunner 是 schemamigrate.Up / schemamigrate.Plan 的函数形状。
type schemaRunner func(ctx context.Context, db *sql.DB, opts schemamigrate.Options) (schemamigrate.Report, error)

// schemaOptions 是启动路径与 -migrate 共用的迁移选项:库名断言用代码常量,表清单只来自 data.Tables()。
func schemaOptions() schemamigrate.Options {
	return schemamigrate.Options{
		Database: data.DatabaseName,
		Tables:   data.Tables(),
		Logf:     logx.Infof,
	}
}

// ensureSchema 只核对常驻进程依赖的表结构；显式请求自动 DDL 时拒绝启动。
// false 只跑只读 Plan,有待执行语句或需人工项即拒启并带补救命令;缺普通索引从 Warning 升级成阻断(见 missingIndexError)。
// 参数里只有 plan、没有 Up:常驻路径发不出 DDL 由签名保证。整体时限由调用方的 ctx 给(runPlayerInbox 用 startupSchemaCheckTimeout)。
func ensureSchema(ctx context.Context, db *sql.DB, c config.Config, plan schemaRunner) error {
	opts := schemaOptions()
	if c.AutoMigrateRequested() {
		return errors.New("resident service must not run automatic DDL, disable AutoMigrate and run -migrate explicitly")
	}

	report, err := plan(ctx, db, opts)
	logReport("schemamigrate.Plan", report)
	if err != nil {
		return fmt.Errorf("[player_inbox] Schema.AutoMigrate=false and schema check failed (database %s), refusing to start; "+
			"once the database is reachable run %s: %w", data.DatabaseName, migrateRemedyCommand, err)
	}
	if !report.Clean() {
		return fmt.Errorf("[player_inbox] Schema.AutoMigrate=false and database %s differs from proto/player_inbox/player_inbox_table.proto "+
			"(%d pending statement(s), %d manual item(s)), refusing to start; run %s first",
			data.DatabaseName, len(report.Statements), len(report.Manual), migrateRemedyCommand)
	}
	// Report.Clean() 只看 Statements 与 Manual,缺索引落在 Warnings 里,所以单独判。
	return missingIndexError(report)
}

// missingIndexError 把缺普通索引从告警升级成阻断错误;没有缺索引时返回 nil。
//
// schemamigrate 对已存在的表只 ADD COLUMN,不补建 proto 新声明的普通索引,只记一条 Warning,而 Warning 不进 ExitCode。
// 收件箱有五条路径各靠一条普通索引按分片取行(提醒补发、对账的终结窗口、角色挂起域查询、赠礼退款、赠礼撤回),
// 缺了就退化成整片扫描,全程零报错。inbox.CheckAuthorityIndexes 只核其中挂起域那一条。
// 全仓口径(friend / guild / mail / rank / trade / payment 相同;player_inbox 2026-12-18 补齐):缺索引即拒启,-migrate 以 4 退出。
// 判断按报告项的结构化类别(Report.MissingIndexes),不匹配告警文案。
// 补救命令不指向 -migrate:它同样不补建索引,指过去只会让人白跑一趟。
func missingIndexError(r schemamigrate.Report) error {
	missing := schemamigrate.Messages(r.MissingIndexes())
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("[player_inbox] database %s is missing %d plain indexes declared in proto, refusing to start"+
		" (schemamigrate does not create them on existing tables; using the table and index names from the warnings, run "+
		"`ALTER TABLE <table> ADD INDEX <index> (<columns...>);` by hand, or drop and recreate the database during development): %s",
		data.DatabaseName, len(missing), strings.Join(missing, "; "))
}

// runMigration 是 -migrate 的实现:只连 MySQL。输出走 stdout / stderr,退出码按 schemamigrate.ExitCode(D-14)。
func runMigration(c config.Config, allowModify bool, openMySQL func(config.MySQLConf) (*sql.DB, error), up schemaRunner) int {
	fmt.Printf("player_inbox schema migration: %s\n", svc.MySQLTarget(c.MySQL))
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
	// 缺索引在 schemamigrate 里只是 Warning,不进 ExitCode。迁移 Job 只看退出码:这里不升级成 ExitManual 的话,
	// Job 会绿着结束,随后起来的 Pod 又被 ensureSchema 拦下。两条路径用同一个判据;迁移本身已失败时不改退出码。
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
		fmt.Printf("schema migration OK: %s synced from proto/player_inbox/player_inbox_table.proto (%d statement(s) executed)\n",
			data.DatabaseName, len(report.Statements))
	}
	return code
}

// reportLines 把迁移报告展开成可读行。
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
		logx.Infof("[player_inbox] %s statement: %s", stage, s)
	}
	for _, w := range r.Warnings {
		logx.Errorf("[player_inbox] %s warning: %s", stage, w)
	}
	for _, m := range r.Manual {
		logx.Errorf("[player_inbox] %s MANUAL: %s", stage, m)
	}
}

// schemaModeLabel 是横幅里的建表策略描述。
func schemaModeLabel(c config.Config) string {
	if c.AutoMigrateRequested() {
		return "resident auto-migration refused; run standalone -migrate first"
	}
	return "plan-only (tables owned by " + migrateRemedyCommand + ")"
}

// adminLabel 是横幅里的运维面状态。**不打印口令**,只说开没开。
func adminLabel(enabled bool) string {
	if enabled {
		return "enabled (PlayerInboxAdmin requires metadata " + server.AdminTokenMetadataKey + ")"
	}
	return "DISABLED (no admin token resolved from PlayerInbox.AdminToken / AdminTokenEnv; every PlayerInboxAdmin call returns PermissionDenied)"
}

// battleProducerLabel 是横幅里的 Match 结算生产面状态。**不打印密钥**,只说装没装配。
func battleProducerLabel(ready bool) string {
	if ready {
		return "ready (EnqueueBattleSettlement / LookupBattleSettlement verify the Match signature)"
	}
	return "DISABLED (" + server.MatchProducerSecretEnv + " missing or shorter than 32 bytes; both battle settlement methods return Unavailable)"
}

// nodeInfoValueBuilder 返回 noderegistry 的 BuildValue 回调:按 C++ NodeInfo 约定生成 protojson(字段填法同 go/trade)。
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

// advertisedHost 决定写进 NodeInfo 的 IP:POD_IP 优先 → ListenOn 的具体 host → 本机第一个非 loopback IP → 127.0.0.1。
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
