// friend 服务 F1:好友申请 / 通过 / 拒绝 / 删除 / 列表 / 待处理列表(客户端经 gate → 路由服到达),
// 以及 F2 批将补齐的拉黑与推荐。
//
// 全局一份、多副本、进程无状态:数据在独占库 mmorpg_friend(port-decisions D-14),跨运行时契约 key
// (player:session:{id})读共享 Redis。注册按 C++ NodeInfo 约定写进 etcd(shared/noderegistry),
// 路由服按 FriendNodeService.rpc 前缀发现本服务(契约 microservice-zone-contract §2/§3)。
//
// 业务代码不读 cfg.ZoneId 做分支(契约:全局服务):ZoneId 只影响 etcd 注册路径。
//
// 两种运行形态:
//   - 常驻服务(默认):查表(只读核对,不建表)→ metrics → killswitch → gRPC → 注册 etcd;
//     申请代次复用 data_service 的 friend_request 号段，好友边仍用玩家对主键。
//   - `-migrate`:只连 MySQL 跑一次 schemamigrate.Up,按 D-14 退出码退出(K8s friend-migrate Job 用),
//     不起 gRPC;etcd 只在配了 DbPlacement 时读一次映射(state=MOVING 拒绝)。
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
	"shared/drainproof"
	"shared/rolefence"
	"strconv"
	"strings"
	"syscall"
	"time"

	"friend/internal/config"
	"friend/internal/constants"
	"friend/internal/data"
	"friend/internal/lifecycle"
	"friend/internal/logic"
	"friend/internal/metrics"
	"friend/internal/server"
	"friend/internal/svc"

	base "proto/common/base"
	friendpb "proto/friend"
	rfpb "proto/role_fence"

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
	"shared/workshard"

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
	configFile = flag.String("f", "etc/friend.yaml", "the config file")

	// migrateOnly 是生产用的显式建表入口(D-14 第 4 条):`friend -f <yaml> -migrate` 只对 mmorpg_friend
	// 用独立 Schema 能力执行一次正式迁移后退出；常驻启动仅核对表结构。
	// 退出码按 schemamigrate.ExitCode:0 成功 / 1 错误 / 3 锁被占(K8s Job 按 backoff 重试)/ 4 需人工。
	migrateOnly = flag.Bool("migrate", false, "run schemamigrate.Up on mmorpg_friend and exit (0 ok / 1 error / 3 lock busy / 4 manual)")
	// 改列授权只属于显式迁移:常驻启动不发任何 DDL(Schema.AutoMigrate=true 直接拒启),不带 -migrate 单用它也拒启。
	allowModify = flag.Bool("allow-modify", false, "only with -migrate: allow MODIFY COLUMN after manual review; never for resident startup")

	showVersion = flag.Bool("version", false, "print version and exit")
)

// nodeType 本服务的节点类型。FriendNodeService=27 早已在 node.proto 里,proto 不改。
const nodeType = base.ENodeType_FriendNodeService

const (
	// listenProbeTimeout:等本进程 gRPC 端口可连的上限。先探端口再注册,是为了不让路由服
	// 在监听建立前就选中本节点(拨号失败 = 客户端收到 kServiceUnavailable)。与 chat / trade 同值。
	listenProbeTimeout = 30 * time.Second
	// registerTimeout:注册整体(探端口 + etcd CAS)的上限,须大于 listenProbeTimeout。
	registerTimeout = 45 * time.Second
	// startupSchemaCheckTimeout:常驻启动只读查表(ensureSchema 的 Plan)的整体上限,与 match 启动查表同值,
	// 各常驻服务统一(取值依据见 docs/design/xuanming-port-decisions-20260910.md D-14 第 4 条)。
	startupSchemaCheckTimeout = 30 * time.Second
)

// migrateRemedyCommand 是 Schema.AutoMigrate=false 且库与 proto 不一致时打印给运维的补救命令。
const migrateRemedyCommand = "friend -f etc/friend.yaml -migrate"

var maintenancePlan = flag.String("maintenance-drain-plan", "", "path to the formal typed maintenance drain runtime manifest")
var maintenanceDir = flag.String("maintenance-drain-dir", "", "private directory holding the drain originals")
var maintenanceSHA = flag.String("maintenance-drain-sha256", "", "SHA256 of the runtime manifest file")
var maintenanceControlDir = flag.String("maintenance-drain-control-dir", os.Getenv("MMORPG_MAINTENANCE_CONTROL_DIR"), "private directory where this boot receives drain requests")

func main() {
	flag.Parse()
	// 版本行直写 stdout,先于读配置与 logx 初始化:进程在配置 / 依赖阶段就崩溃时也已留下"跑的是哪一版"
	// (shared/buildinfo;理由同 cpp/nodes/gate/gate_version.h 头注释)。-migrate 形态同样先打,迁移 Job 日志可追溯。
	fmt.Println(buildinfo.StartupLine("friend"))
	if *showVersion {
		return
	}
	clockcheck.MustPass("friend")
	if err := validateMigrationFlags(*migrateOnly, *allowModify); err != nil {
		fmt.Fprintf(os.Stderr, "[friend] %v\n", err)
		os.Exit(schemamigrate.ExitFailed)
	}

	var c config.Config
	// conf.MustLoad 会自动调用 (*Config).Validate(go-zero v1.10.0),不合法即 Fatalf 退出,理由同 trade.go。
	conf.MustLoad(*configFile, &c)

	if *migrateOnly {
		openAuthority := func(mysqlConf config.MySQLConf) (*sql.DB, error) {
			return svc.OpenSchemaMySQL(mysqlConf, authoritysql.Backend(c.Backend))
		}
		os.Exit(runMigration(c, *allowModify, openAuthority, migrateUp))
	}
	// 共享 Redis 口令(SharedRedisPasswordEnv,K8s 上经 Secret redis-auth 注入)。-migrate 不连 Redis,迁移 Job 也不注入这个变量,
	// 所以放在它之后。
	if err := c.ResolveSharedRedisPassword(os.LookupEnv); err != nil {
		fmt.Fprintf(os.Stderr, "[friend] %v\n", err)
		os.Exit(1)
	}
	if err := runFriend(c); err != nil {
		fmt.Fprintf(os.Stderr, "[friend] %v\n", err)
		os.Exit(1)
	}
}

// validateMigrationFlags 在读配置、连接数据库之前拒绝意外的常驻改列授权。
func validateMigrationFlags(migrateOnly, allowModify bool) error {
	if allowModify && !migrateOnly {
		return errors.New("-allow-modify must be used together with -migrate; a resident start does not allow MODIFY COLUMN")
	}
	return nil
}

// runFriend 是常驻服务形态。启动失败与正常退出走同一条收尾(lifecycle.Shutdown),返回的 error 决定退出码。
//
// 停机(契约 §2、§9.1、§16;照 chat / trade 已活体验证的做法):
//   - Linux 上 go-zero proc 在 init 就订阅 SIGTERM/SIGINT,默认收到信号 1s 后自行 GracefulStop、5.5s 强杀,
//     完全不等本服务注销。lifecycle.Configure 把这两个时刻推迟到 24s 硬截止,正常预算内由本函数串行收尾:
//     ① nr.Close() 注销尝试返回 → ② 真实 grpc.Server.GracefulStop 排空(≤5s,超时异步 Stop 并报错)
//     → ③ 停 killswitch watch、关 Kafka / DB / etcd → ④ proc.Shutdown 与等 Start 返回(≤2s)→ 刷日志。
//   - 到 24s 仍未收尾由 watchHardDeadline 强制退出:不保证在途请求完成;注销传输失败仍靠 LeaseTTL 兜底。
func runFriend(c config.Config) (runErr error) {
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
	// 不跑全局作用域的后台工作(这里是终态行与零好友行的清理)。取值非法就拒启,注册时 noderegistry 还会再核一次。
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
	var serverSlot lifecycle.ServerSlot
	shutdown := &lifecycle.Shutdown{
		DrainTimeout:  lifecycle.DrainTimeout,
		FinishTimeout: lifecycle.FinishTimeout,
		// killswitch watch 与注销共用 svcCtx 的 etcd 客户端,必须在 svcCtx.Stop 关连接之前停。
		CloseAndReport: func() error {
			stopKillSwitch()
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
			logx.Errorf("[friend] Shutdown cleanup exceeded its budget: %v", err)
			runErr = errors.Join(runErr, err)
		}
		_ = logx.Close()
	}()

	// 查表(D-14 第 4 条):只跑只读 Plan,不取迁移锁、不发 DDL,表由 `-migrate` 预建。放在起 gRPC 之前:表不对的 friend 一个请求都不该接。
	// 整体限时并接退出信号:Plan 只读、不写台账,中途取消没有副作用;库或网络卡住时报错退出交给编排重启,不在注册之前无限挂住。
	schemaCtx, schemaCancel := context.WithTimeout(ctx, startupSchemaCheckTimeout)
	schemaErr := ensureSchema(schemaCtx, svcCtx.DB, c, schemamigrate.Plan)
	schemaCancel()
	if schemaErr != nil {
		return schemaErr
	}
	indexCtx, indexCancel := context.WithTimeout(ctx, 5*time.Second)
	indexErr := data.CheckRequestIDLookupIndex(indexCtx, svcCtx.DB)
	if indexErr == nil {
		indexErr = rolefence.VerifySchema(indexCtx, svcCtx.DB)
	}
	indexCancel()
	if indexErr != nil {
		return indexErr
	}
	// 好友没有挂起全集,只冻结;删角收尾清两侧的关系行(data.RolePurge)。没配协调者密钥拒启:参与者不可达时过户和删角会一直被拒,不如在启动时暴露。
	participant, err := rolefence.NewParticipantServer(svcCtx.DB, rolefence.NoPending, data.RolePurge, os.Getenv(rolefence.CoordinatorSecretEnv))
	if err != nil {
		return fmt.Errorf("[friend] role fence participant setup failed: %w", err)
	}
	if exitRequested(ctx) {
		return nil
	}

	deps := logic.NewDeps(svcCtx)

	// 连接池指标 mmorpg_sql_pool_*{sql_client="friend",pool="primary"}:只有好友库这一个池,抓取时现取 DBStats。
	// 不放进 NewServiceContext:单测会多次构造它,默认注册表重复注册会失败。
	sqlpoolstats.Register("friend", []string{sqlpoolstats.PrimaryPool}, sqlpoolstats.Single(sqlpoolstats.PrimaryPool, svcCtx.DB))
	// Prometheus /metrics(MetricsListenAddr 为空则不开)。指标本身是懒注册的,不调 Start 也能安全 Inc。
	metrics.Start(c.MetricsListenAddr)

	// 后台清理循环,两类对象:friend_request 的终态行 + friend_capacity 的零好友行(同一份 Sweep 参数)。
	// 接法按 internal/logic/sweep.go 顶部注释给的位置:
	// `deps := logic.NewDeps(svcCtx)` 之后、metrics.Start 附近 —— 放在 metrics.Start 之后,
	// 是为了让第一轮刷出的 friend_sweep_pending_rows / friend_sweep_idle_capacity_rows 一开始就能被抓到。
	//
	// Sweep.Mode 出厂配置是 delete(etc/friend.yaml,2026-12-09);代码默认 report_only 只在段里漏写 Mode 时兜底,
	// 那时只 COUNT + 打 WARN + 刷 gauge、不删数据。当前模式与间隔在下面的启动横幅 "sweep:" 那一行,运维一眼可见。
	//
	// ctx 就是本函数顶部 signal.NotifyContext 的那个:收到 SIGTERM 即 cancel,循环自行退出。
	// **不新建 context.Background()** —— 那样的循环在停机时根本不会退,只能等 24s 硬截止强杀。
	//
	// 停机和正式排空均须等待 sweep 的实际停止；
	// 关闭只停止下一轮；已接纳轮次使用自己的预算，必须在关闭 SQL 池之前真实返回。
	// canary 副本不起清理(发布轨道设计 §2.5):不起就不绑停止函数,CloseSource 对没绑的情况本来就安全。
	//
	// 按片分工(2026-11-11,消除单节点总纲 §9):成员表圈本 zone 注册的 friend 实例。K8s 上 friend 是全局服务,
	// 全部副本同一份 ConfigMap(同一个 ZoneId)、同一个好友库,圈得住全部清理者;本机每个 zone 各起一份、
	// 连同一个库但注册前缀不同,各自做全部片,只是重复(与 mail 的附件重投同一判断)。
	// 本副本的身份在下面注册成功之后 SetSelf;canary 不起清理,sweepShards 留 nil,SetSelf 对 nil 是空操作。
	var sweepShards *workshard.Membership
	if releaseTrack.RunsGlobalBackgroundWork() {
		sweepShards = workshard.NewMembership(sweepMembersPrefix(c.ZoneId))
		stopSweep := logic.StartSweep(ctx, deps, sweepShards)
		if err := svcCtx.BindSourceStop(stopSweep); err != nil {
			return err
		}
	} else {
		logx.Infof("[friend] release_track=%s: background sweep disabled (canary serves client RPCs only)", releaseTrack)
	}

	// RPC 级热关停(shared/killswitch):复用 svcCtx 的 etcd 客户端;Start 非阻塞,etcd 不可达一律放行。
	ksCtx, ksCancel := context.WithCancel(context.Background())
	stopKillSwitch = ksCancel
	// NodeTypes:认 type/FriendNodeService/ 下的规则;注册成功后再 AddInstance(docs/design/rpc-kill-switch.md §5)。
	ks := killswitch.New(killswitch.Config{Prefix: c.KillSwitchPrefix, NodeTypes: []string{base.ENodeType_name[int32(nodeType)]}})
	ks.Start(ksCtx, svcCtx.Etcd)

	serverReady := make(chan struct{})
	s, err := zrpc.NewServer(c.RpcServerConf, func(grpcServer *grpc.Server) {
		// 客户端服务 ClientPlayerFriend 标了 OptionIsClientProtocolService=true;客户端来源的方法级准入由
		// 入口准入按生成的客户端方法集合负责(S2C 的 NotifyFriendEvent 标了 PUSH,带会话拨它被挡住)。
		friendpb.RegisterClientPlayerFriendServer(grpcServer, server.NewFriendServer(deps))
		// 角色护栏的参与者接口:只有协调者(data_service)调,自带 ServiceCallAuth 鉴权;带会话的调用被入口准入挡住。
		rfpb.RegisterRoleFenceParticipantServer(grpcServer, participant)
		if config.IsRelaxedMode(c.Mode) {
			reflection.Register(grpcServer)
		}
		// 把真实 grpc.Server 交给退出线程:go-zero 的 RpcServer.Stop() 只 logx.Close(),主动排空只能调它。
		serverSlot.Publish(grpcServer)
		close(serverReady)
	})
	if err != nil {
		return fmt.Errorf("friend RPC server construction failed: %w", err)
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
	s.AddUnaryInterceptors(serverbase.RootAdmission(root), gateIdentity)
	s.AddUnaryInterceptors(buildUnaryInterceptors(ks, onlineEntry)...)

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
		return fmt.Errorf("friend gRPC listener is not ready: %v", err)
	}

	advertiseHost := advertisedHost(listenHost)
	regCtx, regCancel := context.WithTimeout(ctx, registerTimeout)
	nr, err := noderegistry.RegisterAfterListening(regCtx, svcCtx.Etcd, dialAddress(listenHost, port), listenProbeTimeout,
		noderegistry.Spec{
			// Prefix 由枚举名派生,不手写(契约 §2):"FriendNodeService.rpc"。
			Prefix:     base.ENodeType_name[int32(nodeType)] + ".rpc",
			NodeType:   uint32(nodeType),
			ZoneId:     c.ZoneId,
			LeaseTTL:   c.LeaseTTL,
			BuildValue: nodeInfoValueBuilder(c.ZoneId, advertiseHost, port, uint64(time.Now().Unix())),
			// friend 不以 node_id 派生任何持久身份(好友关系的主键是两个 player_id,没有 snowflake),
			// 失租后换 id 继续服务即可(D-11)。
			OnReclaimFailed: noderegistry.ReallocateNewID,
			OnNodeIDChanged: func(oldID, newID uint32) {
				logx.Errorf("[friend] Could not reclaim original node_id=%d after etcd lease loss; continuing with new node_id=%d", oldID, newID)
			},
			LogPrefix: "[friend]",
		})
	regCancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil // 注册期间收到退出信号:按正常退出收尾
		}
		return fmt.Errorf("friend node registration in etcd failed: %w", err)
	}
	shutdown.Unregister = nr.Close
	nr.KeepAlive()
	ks.AddInstance(nr.NodeUUID) // 认 instance/<本进程 uuid>/ 下的热关停规则
	// 注册之后才知道本副本在成员表里的身份;NodeUUID 进程内不变,失租换 node_id 重注册也不变。
	sweepShards.SetSelf(nr.NodeUUID)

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
			// friend 没有 Kafka consumer；RPC 与 sweep 共用 prepared SOURCE 门禁。
			return &serverbase.PreparedPublication{NoConsumers: true}, nil
		}); err != nil && controlCtx.Err() == nil {
			logx.Errorf("friend drain HOLD: %v", err)
		}
	}()
	defer func() { cancelControl(); <-controlDone }()

	fmt.Println("\n=============================================================")
	// 这一行的字面量是 tools/scripts/go_services.ps1 的就绪判据(它在启动日志里找
	// "STARTED SUCCESSFULLY"),改字就等于让启动器永远等不到 friend 就绪。
	fmt.Println("  FRIEND SERVICE STARTED SUCCESSFULLY")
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
	// 两个 Redis 句柄的落点都打出来:控制集群(ControlRedis,friend 私有 key)与玩家域(PlayerRedis)。
	// PlayerRedis 没写 Addrs 时回落到 ControlRedis,那种形态下两者挤在同一个实例上。
	fmt.Printf("  friend_redis:  %s\n", svcCtx.FriendRedisTarget)
	playerRedisConf := c.EffectivePlayerRedis()
	fmt.Printf("  player_redis:  %s\n", playerRedisConf.Describe())
	fmt.Printf("  quota:         friends=%d blocks=%d pending_out=%d pending_in=%d\n",
		c.Friend.MaxFriends, c.Friend.MaxBlocks, c.Friend.MaxPendingRequests, c.Friend.MaxIncomingRequests)
	fmt.Printf("  sweep:         mode=%s interval=%v retention=%dd sharded=%t\n",
		c.Friend.Sweep.Mode, c.Friend.Sweep.Interval, c.Friend.Sweep.RetentionDays, sweepShards != nil)
	if c.MetricsListenAddr != "" {
		fmt.Printf("  metrics:       %s\n", c.MetricsListenAddr)
	}
	fmt.Println("=============================================================")

	select {
	case <-ctx.Done():
		logx.Info("[friend] Received shutdown signal; deregistering before draining RPCs")
	case err := <-serveErr:
		return fmt.Errorf("friend gRPC server exited early: %v", err)
	}
	return nil // 收尾在 defer 里按 注销 → 排空 → 关资源 → 框架收尾 执行
}

// watchHardDeadline 从进入退出(本进程收到信号、启动失败触发 stopSignals,或 go-zero proc 先于
// NotifyContext 收到的信号)开始计 lifecycle.HardTimeout,到点仍未收尾就强制退出。
// finished 在 runFriend 返回时关闭。go-zero 在 24s 时会给自己补发一次信号,但本进程的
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
		fmt.Fprintf(os.Stderr, "[friend] Shutdown hard deadline of %v reached; forcing exit, completion of in-flight requests cannot be confirmed\n", lifecycle.HardTimeout)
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
// 抽成函数是为了让链本身可测(friend_test.go)——
// main() 无法在单测里跑起来,而"哪次重构顺手把 killswitch / session 那行删了"是最容易发生、
// 又最难被发现的回归:删掉之后一切照常工作,只有真出事那天才发现止血阀 / 准入是假的。
//
// onlineEntry 是在线域共用的入口准入(roleidentity.EntryInterceptor),由装配层传入。
// 入口不再做原角色归属预检(docs/design/gate-online-identity.md §9.3):写方法在业务事务里锁 role_fence
// 复核原件,读方法经 roleReader 复核,核不过回 ErrRoleNotVerified;每个 handler 自己套整请求预算。
func buildUnaryInterceptors(ks *killswitch.Switch, onlineEntry grpc.UnaryServerInterceptor) []grpc.UnaryServerInterceptor {
	return []grpc.UnaryServerInterceptor{
		// ① 流量统计最外层:被热关停短路、被会话准入拒绝的请求也要被统计到。
		//    否则"关停生效后这个方法的 QPS 归零"会被误读成客户端不再调用了。
		grpcstats.New(grpcstats.Options{}).UnaryServerInterceptor(),

		// ② 热关停紧跟其后,尽早短路:命中后会话解码、in-band 定性、Redis / MySQL 访问统统不做。
		//    被关停的调用不进 rpc_duration_seconds —— 它们的账记在 killswitch_blocked_total{method} 上。
		ks.UnaryServerInterceptor(),

		// ③ 入口准入(docs/design/gate-online-identity.md §9.2):客户端方法必须带 gate 签名的完整原身份;
		//    带会话调非客户端方法(S2C 的 NotifyFriendEvent、RoleFenceParticipant)→ PermissionDenied;会话未验签 → Unauthenticated;
		//    不带会话的内部调用放行。放在 serverbase 之前:被拒绝的调用没进业务链路,不计入业务耗时。
		onlineEntry,

		// ④ in-band 故障定性:handler 一律 `return resp, nil`,这层读 TipInfoMessage.id 按 Tip.xlsx 的
		//    fault 列定性(kServiceUnavailable = 故障告警,其余 = 业务拒绝)。紧贴 handler。
		serverbase.UnaryInterceptor(serverbase.Options{
			TipClassifier: constants.TipClassifier(),
		}),
	}
}

// schemaRunner 是 schemamigrate.Up / schemamigrate.Plan 的函数形状;抽出来让启动期建表策略可单测。
type schemaRunner func(ctx context.Context, db *sql.DB, opts schemamigrate.Options) (schemamigrate.Report, error)

// schemaOptions 是启动路径与 -migrate 共用的迁移选项:库名断言用代码常量(Validate 已保证配置与之相等),
// 表清单只来自 data.Tables();锁等待 / 语句超时取 schemamigrate 默认值。
func schemaOptions() schemamigrate.Options {
	return schemamigrate.Options{
		Database: data.DatabaseName,
		Tables:   data.Tables(),
		Logf:     logx.Infof,
	}
}

// missingIndexWarnings 挑出缺普通索引的告警原文。判断按 schemamigrate 报告项的结构化类别
// (Report.MissingIndexes),不匹配告警文案:文案只给人看,改措辞不能改变拒启行为。
//
// schemamigrate 对**已存在的表**只 ADD COLUMN,不会补建 proto 新声明的普通索引 —— 它把这件事
// 记成 Warning,而 Warning 不进 ExitCode。放过去等于带着缺索引的表对外服务:friend 这边最直接的
// 受害者是 friend_capacity 的回收(sweep_repo.go 的 listIdleCapacityRowsBefore 依赖
// (friend_count, created_ms) 复合索引),缺了它每轮候选读都是全表扫,而且 report_only 模式下
// 同样在扫 —— 全程零报错,只有翻慢查询日志才看得出来。
// 口径与 guild 一致(go/guild/guild.go 的同名函数),别在 friend 这边单独放宽。
func missingIndexWarnings(r schemamigrate.Report) []string {
	return schemamigrate.Messages(r.MissingIndexes())
}

// missingIndexError 把"缺索引"从告警升级成阻断错误;没有缺索引时返回 nil。
//
// 补救给的是 ALTER 而不是"删库重建":friend 库虽然从未上线(全新空库走 CREATE TABLE,索引随表建出,
// 走不到这条路径),但真在存量库上撞见时,ALTER 是唯一不丢数据的办法。
func missingIndexError(r schemamigrate.Report) error {
	missing := missingIndexWarnings(r)
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("[friend] database %s is missing %d plain indexes declared in proto, refusing to start"+
		" (schemamigrate does not create them on existing tables; using the table and index names from the warnings, run "+
		"`ALTER TABLE <table> ADD INDEX <index> (<columns...>);` by hand, or drop and recreate the database during development): %s",
		data.DatabaseName, len(missing), strings.Join(missing, "; "))
}

// ensureSchema 是常驻启动的查表策略(D-14 第 4 条),只读、不发 DDL:
//   - 常驻入口拒绝 AutoMigrate=true；表结构必须先由独立迁移命令准备。
//   - 不写或 false:只跑只读 Plan(不取迁移锁,多副本同时起也不互等);有待执行语句或需人工项 → 返回错误,并带上补救命令。
//   - 核对时额外把"缺普通索引"从 Warning 升级成阻断(见 missingIndexWarnings;-migrate 的 runMigration 同样升级)。
//
// 参数里只有 plan、没有 Up:常驻路径发不出 DDL 由签名保证。整体时限由调用方的 ctx 给(runFriend 用 startupSchemaCheckTimeout)。
func ensureSchema(ctx context.Context, db *sql.DB, c config.Config, plan schemaRunner) error {
	opts := schemaOptions()
	if c.AutoMigrateRequested() {
		return errors.New("resident service must not run automatic DDL, disable AutoMigrate and run -migrate explicitly")
	}

	report, err := plan(ctx, db, opts)
	logReport("schemamigrate.Plan", report)
	if err != nil {
		return fmt.Errorf("[friend] Schema.AutoMigrate=false, startup schema check failed (database %s), refusing to start; once the database is reachable run %s: %w",
			data.DatabaseName, migrateRemedyCommand, err)
	}
	if !report.Clean() {
		return fmt.Errorf("[friend] Schema.AutoMigrate=false and database %s does not match proto/friend/friend_table.proto"+
			" (%d pending statements, %d manual items), refusing to start; run %s first",
			data.DatabaseName, len(report.Statements), len(report.Manual), migrateRemedyCommand)
	}
	// Report.Clean() 只看 Statements 与 Manual,不看 Warnings —— 缺索引落在 Warnings 里,
	// 所以这一步必须单独判,否则 AutoMigrate=false 的只读核对会把缺索引放行。
	return missingIndexError(report)
}

// migrateUp 是 -migrate 的迁移动作:业务表之外,建本逻辑库自带的写者闸门表和角色护栏副本表(都跟着库走,见 docs/design/horizontal-scale-logical-db.md §2、§3)。
// 业务表有需人工项时停在那一步(schemamigrate.UpThen):接着往下跑,后面的步骤在结构不对的库上报错,退出码 4 就被盖成 1。
func migrateUp(ctx context.Context, db *sql.DB, opts schemamigrate.Options) (schemamigrate.Report, error) {
	return schemamigrate.UpThen(ctx, db, opts, func() error {
		if err := authoritysql.EnsureCatalogSchema(ctx, db, opts.Database); err != nil {
			return err
		}
		return rolefence.EnsureSchema(ctx, db)
	})
}

// runMigration 是 -migrate 的实现:只连 MySQL(配了 DbPlacement 时先读一次 etcd 里的映射),不起 gRPC。
// allowModify 只接收本次显式迁移的命令行授权,启动期 ensureSchema 不使用它。
// 输出走 stdout / stderr,退出码按 schemamigrate.ExitCode(D-14),部署脚本与 K8s Job 直接读。
func runMigration(c config.Config, allowModify bool, openMySQL func(config.MySQLConf) (*sql.DB, error), up schemaRunner) int {
	fmt.Printf("friend schema migration: %s\n", svc.MySQLTarget(c.MySQL))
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
	// 缺索引在 schemamigrate 里只是 Warning,不进 ExitCode(见 missingIndexWarnings)。
	// K8s 的 friend-migrate Job 只看退出码:这里不升级成 ExitManual 的话,Job 会绿着结束,
	// 随后起来的 friend Pod 又会被 ensureSchema 拦下 —— 现象是"迁移成功但服务起不来",
	// 排查要多绕一圈。所以两条路径用同一个判据。
	if code == schemamigrate.ExitOK {
		if missErr := missingIndexError(report); missErr != nil {
			fmt.Fprintf(os.Stderr, "schema migration needs manual action (exit %d): %v\n",
				schemamigrate.ExitManual, missErr)
			return schemamigrate.ExitManual
		}
	}
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "schema migration FAILED (exit %d): %v\n", code, err)
	case code != 0:
		fmt.Fprintf(os.Stderr, "schema migration needs manual action (exit %d): %d item(s) listed above\n", code, len(report.Manual))
	default:
		fmt.Printf("schema migration OK: %s synced from proto/friend/friend_table.proto (%d statement(s) executed)\n",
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
		logx.Infof("[friend] %s statement: %s", stage, s)
	}
	for _, w := range r.Warnings {
		logx.Errorf("[friend] %s warning: %s", stage, w)
	}
	for _, m := range r.Manual {
		logx.Errorf("[friend] %s MANUAL: %s", stage, m)
	}
}

// schemaModeLabel 是横幅里的建表策略描述。
func schemaModeLabel(c config.Config) string {
	if c.AutoMigrateRequested() {
		return "resident auto-migration refused; run standalone -migrate first"
	}
	return "plan-only (tables owned by " + migrateRemedyCommand + ")"
}

// sweepMembersPrefix 是清理按片分工的成员表圈住的 etcd 前缀:本 zone 注册的 friend 实例
// (FriendNodeService.rpc/zone/<z>/),与下面注册时用的前缀同形。圈法的理由见 runFriend 里起清理的那段注释。
func sweepMembersPrefix(zoneID uint32) string {
	return noderegistry.RpcZonePrefix(base.ENodeType_name[int32(nodeType)]+".rpc", zoneID)
}

// nodeInfoValueBuilder 返回 noderegistry 的 BuildValue 回调:按 C++ NodeInfo 约定生成 protojson。
// shared 不 import proto 模块(契约 §2),所以 NodeInfo 由调用方拼;字段填法与 chat.go / trade.go 相同。
// Endpoint 与 GrpcEndpoint **必须都填**:只填 Endpoint 时路由服拨不通(guild 踩过),
// friend_test.go 的 TestNodeInfoValueMatchesRegistryContract 钉住这一点。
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

// advertisedHost 决定写进 NodeInfo 的 IP(与 chat.go / trade.go advertisedHost 同一口径):
// POD_IP 优先 → ListenOn 的具体 host → 本机第一个非 loopback IP → 127.0.0.1。
// 顺序颠倒的后果:K8s 里通告了 Pod 内看到的 0.0.0.0 / 节点 IP,路由服拨到别的副本上。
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
