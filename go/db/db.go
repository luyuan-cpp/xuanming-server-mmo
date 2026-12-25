package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"db/internal/config"
	dbdrain "db/internal/drain"
	"db/internal/logic/pkg/proto_sql"
	"db/internal/metrics"
	"db/internal/playerstore"
	server "db/internal/server/db"
	"db/internal/svc"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/signal"
	db_grpc "proto/db"
	storepb "proto/player_store"
	"shared/authoritysql"
	"shared/buildinfo"
	"shared/clockcheck"
	"shared/drainproof"
	"shared/etcdwatch"
	"shared/grpckeepalive"
	"shared/grpcstats"
	"shared/killswitch"
	"shared/serverbase"
	"shared/shutdownbudget"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zeromicro/go-zero/core/conf"
	"github.com/zeromicro/go-zero/core/discov"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/service"
	"github.com/zeromicro/go-zero/zrpc"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	databasepb "proto/common/database"
)

var configFile = flag.String("f", "etc/db.yaml", "the config file")

var maintenanceControlDir = flag.String("maintenance-drain-control-dir", os.Getenv("MMORPG_MAINTENANCE_CONTROL_DIR"), "private directory where this boot receives drain requests; the drain does not rely on a restart that poses as the old boot")
var maintenancePlan = flag.String("maintenance-drain-plan", "", "path to the formal typed maintenance drain runtime manifest; before SQL_RELEASED the process only runs the drain and exits without serving, at SQL_RELEASED it starts with the RPC entry closed until the formal open")
var maintenanceDir = flag.String("maintenance-drain-dir", "", "private directory holding the drain originals (stop / report files)")
var maintenanceSHA = flag.String("maintenance-drain-sha256", "", "SHA256 of the runtime manifest file")

var showVersion = flag.Bool("version", false, "print version and exit")

// killSwitchEtcdDialTimeout 与 scene_manager 建 etcd 客户端时的取值一致(5s)。
// 只影响 killswitch 自己的 watch 连接,拨不通也只是退回全放行。
const killSwitchEtcdDialTimeout = 5 * time.Second

func main() {
	flag.Parse()
	// 版本行直写 stdout,先于读配置与 logx 初始化:进程在配置 / 依赖阶段就崩溃时也已留下"跑的是哪一版"
	// (shared/buildinfo;理由同 cpp/nodes/gate/gate_version.h 头注释)。
	fmt.Println(buildinfo.StartupLine("db"))
	if *showVersion {
		return
	}
	clockcheck.MustPass("db")

	// Load config
	conf.MustLoad(*configFile, &config.AppConfig)
	// 回填 optional 段的默认值(迁移超时、连接池)。见 config.Normalize 注释。
	config.AppConfig.Normalize()

	// conf.Load 在 Normalize 之前已自动调过一次;这里按回填默认值之后的生效值再判一次,非法即拒启。
	if err := config.AppConfig.Validate(); err != nil {
		panic(fmt.Sprintf("config rejected: %v", err))
	}

	// ZoneId 只用于注册发现(scene 按区找 go/db 分摊负载);go/db 不再有本区库,不从它派生任何库名
	// (docs/design/player-data-tidb-scaling-plan.md §7.2 A17c)。
	if config.AppConfig.ZoneId == 0 {
		panic("ZoneId must be set in config (> 0)")
	}

	var maintenanceRuntime *drainproof.Runtime
	if *maintenancePlan != "" {
		var err error
		maintenanceRuntime, err = drainproof.LoadRuntime(*maintenancePlan, *maintenanceDir, *maintenanceSHA)
		if err != nil {
			panic(fmt.Sprintf("maintenance runtime artifact rejected: %v", err))
		}
	} else if *maintenanceDir != "" || *maintenanceSHA != "" {
		panic("maintenance parameters must be provided in full")
	}
	ctx := svc.NewServiceContext()

	// InitDB 只装配写资格(每个存档库一份,都必须是地域存档库)和逻辑库映射,不连任何库,**不跑任何 DDL**。
	// 建表/补列由部署阶段的 `go run ./cmd/migrate -storage-id <编号> -command up` 负责,运维步骤见 go/db/README.md。
	if err := proto_sql.InitDB(); err != nil {
		panic(fmt.Sprintf("database init rejected: %v", err))
	}

	// 存档库注册表(docs/design/player-storage-placement.md §6.1):建出来是空的,每个存档库在第一次被指向时
	// 按需打开(只 Ping + 断言连上的库 + 只读 schema 闸,从不建库);库名清单里有 zone 库名就拒启。必须在 InitDB 之后。
	stores, err := proto_sql.NewStoreRegistryFromConfig()
	if err != nil {
		panic(fmt.Sprintf("placement store registry rejected: %v", err))
	}
	defer func() {
		if err := stores.Close(); err != nil {
			logx.Errorf("Failed to close DB physical pools; UNKNOWN cannot be declared withdrawn on this basis: %v", err)
		}
	}()
	// 连接池指标(mmorpg_sql_pool_*{sql_client="db",pool="store"},G2b):所有地域存档库的池聚合成一类,
	// 每次抓取时现取 sql.DBStats。必须在 metrics.Start 之前注册;注册失败只记日志,不挡落库。
	metrics.RegisterSQLPools(stores.PoolSamples)

	if maintenanceRuntime != nil {
		writerConfigs, err := proto_sql.CurrentWriterConfigs()
		if err != nil {
			panic(fmt.Sprintf("maintenance writer identity HOLD: %v", err))
		}
		if err = bindMaintenanceRuntime(maintenanceRuntime, writerConfigs); err != nil {
			panic(fmt.Sprintf("maintenance same-boot identity HOLD: %v", err))
		}
	}
	if maintenanceRuntime != nil && maintenanceRuntime.Request.RunPhase != databasepb.SqlWriterDrainRun_SQL_RELEASED {
		maintenanceCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := dbdrain.Run(maintenanceCtx, maintenanceRuntime, stores); err != nil {
			panic(fmt.Sprintf("maintenance drain HOLD: %v", err))
		}
		return
	}

	// 这一代缺写资格的存档库(写者注册时连不上的,docs/design/data-service-startup-isolation.md §7):这些库这一代都打不开,
	// 落在上面的玩家存盘回不可用;副本照常注册、服务别的库,但不就绪,集群恢复之后重建这个 Pod 补齐。
	missingGrants := stores.MissingWriterGrants()
	if len(missingGrants) > 0 {
		logx.Errorf("[startup] this boot has no writer grant for %d player store database(s) %v: the writer registration could not reach them; "+
			"they stay closed for this boot and the pod reports not ready; rebuild the pod after the cluster recovers", len(missingGrants), missingGrants)
	}
	authoritysql.ObserveMissingWriterGrants(len(missingGrants))
	// serving 在端口能接受连接、节点注册完成之后置上(registerPlayerStoreNode 的回调)。
	var serving atomic.Bool

	// Start Prometheus /metrics endpoint (no-op when MetricsListenAddr empty).
	// /readyz 是 K8s 就绪探针:缺写资格或者还没对外服务都回 503;存活探针照旧走 gRPC 健康检查,不就绪的副本不会被重启。
	metrics.Start(config.AppConfig.MetricsListenAddr, func() error {
		if len(missingGrants) > 0 {
			return fmt.Errorf("this boot has no writer grant for %d player store database(s) %v; rebuild the pod after the cluster recovers", len(missingGrants), missingGrants)
		}
		if !serving.Load() {
			return fmt.Errorf("the RPC server is not serving yet")
		}
		return nil
	})

	// ── 热关停(killswitch)────────────────────────────────────────────
	// db 是玩家权威数据的写入方,真出事时最缺的是"秒级止血阀":往 etcd 前缀
	// /mmorpg/killswitch/ 下写一个 key 就能把某个方法立刻短路掉,而不必走一遍
	// 构建-发布-滚动更新。规则布局与优先级见 shared/killswitch 包注释。
	//
	// New 出来立刻可用(规则为空 = 全放行),Start 非阻塞、etcd 为 nil 也合法,
	// 所以整段接线不会让 db 的启动多出任何一个失败点。节点类型与受保护方法见 newPlayerStoreKillSwitch。
	ks := newPlayerStoreKillSwitch()
	ksCtx, ksCancel := context.WithCancel(context.Background())
	defer ksCancel()
	etcdCli := newKillSwitchEtcdClient(config.AppConfig.Etcd)
	if etcdCli != nil {
		defer etcdCli.Close()
	}
	ks.Start(ksCtx, etcdCli)

	controlCtx, stopControl := context.WithCancel(context.Background())
	defer stopControl()
	rootAdmission := drainproof.New()
	if maintenanceRuntime != nil {
		rootAdmission = drainproof.NewPrepared()
	}
	// RELAY:审计发件箱转发循环(audit_outbox_wiring.go)每处理一个单位进一次。维护排空先关 SOURCE(上面的 RPC 入口),
	// 再关它、等在途的单位做完,然后才封写资格、关连接池(internal/drain)。与别的服务一样,它不跟着 SOURCE 预备。
	auditRelayAdmission := drainproof.New()
	// 存盘(docs/design/player-save-direct-commit.md)。
	playerStoreServer, err := newPlayerStoreServer(&config.AppConfig, stores)
	if err != nil {
		panic(fmt.Sprintf("player store rejected: %v", err))
	}
	// 熔断按存档库做(internal/playerstore 的 enterStore),关掉 zrpc 自带的按方法那一层,yaml 里写开也不认:
	// 存储侧的失败这里一律回 Unavailable、被那一层计成失败,一个库失联且流量占比过三分之一时,它会把同一方法上
	// 指向健康库的调用也几乎全部挡掉(docs/design/db-task-store-unavailable-deferral.md 文首 2026-11-20)。
	config.AppConfig.Middlewares.Breaker = false
	serviceKey := config.AppConfig.Etcd.Key
	config.AppConfig.Etcd.Key = "" // 非空时 go-zero 会自己再登记一份,见 shared/noderegistry 包注释「服务地址」
	// Start gRPC server
	s := zrpc.MustNewServer(config.AppConfig.RpcServerConf, func(grpcServer *grpc.Server) {
		db_grpc.RegisterDbServer(grpcServer, server.NewDbServer(ctx))
		storepb.RegisterPlayerStoreServer(grpcServer, playerStoreServer)
		if config.AppConfig.Mode == service.DevMode || config.AppConfig.Mode == service.TestMode {
			reflection.Register(grpcServer)
		}
	})
	// 存盘请求带着这名玩家排着的全部审计记录,可以超过 gRPC 缺省的 4 MiB 接收上限(docs/design/player-audit-outbox.md §5.1)。
	s.AddOptions(grpc.MaxRecvMsgSize(playerstore.MaxSaveRequestBytes), grpckeepalive.ServerOption(0, 0))
	// 拦截器顺序是有意的(先加的在外层):
	//   grpcstats → killswitch → serverbase → handler
	// grpcstats 放最外层,被关停的请求也照样计入总量(否则一开闸就像"没人调用");
	// killswitch 命中即短路,handler 根本不会被调用;
	// serverbase 放最内层,只观测真正跑过 handler 的结果,不会把"被人为关停"
	// 误记成一次业务故障。
	s.AddUnaryInterceptors(func(callCtx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		done, err := rootAdmission.Enter()
		if err != nil {
			return nil, status.Error(codes.Unavailable, "maintenance drain admission closed")
		}
		defer done()
		return handler(callCtx, req)
	})
	s.AddUnaryInterceptors(grpcstats.New(grpcstats.Options{}).UnaryServerInterceptor())
	s.AddUnaryInterceptors(ks.UnaryServerInterceptor())
	// in-band 故障拦截器。
	//
	// 这里**刻意不传任何 Classifier**,依据是 proto 事实而不是照抄别的服务:
	// db 的 gRPC 面只有 db.Test 一个方法(见 proto/db/db.proto),它的
	// TestResponse 里既没有 `uint32 error_code`,也没有 `TipInfoMessage
	// error_message` —— 压根没有 in-band 业务码字段,serverbase 会判成
	// SourceNone 一律记成成功。传 Classifier 只会是自欺欺人的装饰。
	//
	// 那为什么还挂?两条真实收益:
	//   1. handler 返回 error 时记一条 transport_error + 耗时,与其他服务同口径;
	//   2. 以后 db 真加出带业务码的 RPC 时,这层已经在链上,不会再漏一遍
	//      "gRPC status 恒 OK、故障全部静默"的老坑。
	// 存盘接口的结局由 internal/metrics 的 db_player_store_requests_total 统计。
	s.AddUnaryInterceptors(serverbase.UnaryInterceptor(serverbase.Options{}))
	defer s.Stop()

	// 真正把 gRPC 服务跑起来。fc9377336(asynq→kafka)之后这里只剩 MustNewServer
	// 没有 Start:进程打印 "STARTED SUCCESSFULLY" 却什么端口都不监听,也不向 etcd
	// 注册 db.rpc。本地 compose 没探针所以一直没暴露;K8s(deploy/k8s/manifests/go-svc/db.yaml)
	// 的 grpc readiness/liveness 探 6000 端口永远超时,db Pod 永远 0/1 并被反复重启
	// (2026-09-03 kind 实跑)。go-zero 的 Start() 是阻塞的(监听失败直接退出进程),
	// 放到 goroutine 里,主 goroutine 仍按下面的信号退出。
	go s.Start()
	var playerStoreNodeUUID string
	unregister, err := registerPlayerStoreNode(&config.AppConfig, serviceKey, func(nodeUUID string) {
		ks.AddInstance(nodeUUID) // 认 instance/<本进程 uuid>/ 下的热关停规则
		playerStoreNodeUUID = nodeUUID
		serving.Store(true) // 端口已经能接受连接、节点已注册:/readyz 才可能回就绪
	})
	if err != nil {
		panic(fmt.Sprintf("player store node registration failed: %v", err))
	}
	defer unregister()
	// 审计发件箱转发(docs/design/player-audit-outbox.md §7):分工按本进程的注册身份算,所以在注册之后起;
	// 停机时在注销和存盘排空(stopServing)之后停:注销后别的副本接手它的片,撞在同一片上由命名锁互斥(§7.1)。
	// 没配 Kafka 或 canary 副本不起,发件箱只积不丢。
	auditRelay := startAuditOutboxRelay(&config.AppConfig, stores, auditRelayAdmission, etcdCli, playerStoreNodeUUID)
	defer auditRelay.Stop()
	if maintenanceRuntime != nil {
		go func() {
			// 没有消费者要追平,存盘接口开放之前没有别的前沿。
			digest := sha256.Sum256([]byte("DB_PLAYER_STORE_READY_V1"))
			ready, err := maintenanceRuntime.Readiness("SOURCE", digest[:])
			if err != nil {
				logx.Errorf("maintenance new-boot formal identity HOLD: %v", err)
				return
			}
			if err = maintenanceRuntime.AwaitOpen(context.Background(), ready, func(ctx context.Context) ([]byte, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if err := rootAdmission.OpenPrepared(); err != nil {
					return nil, err
				}
				return rootAdmission.SnapshotDigest(), nil
			}); err != nil {
				logx.Errorf("maintenance new-boot open HOLD: %v", err)
			}
		}()
	}

	if *maintenanceControlDir != "" {
		go func() {
			runtime, err := drainproof.WaitRuntime(controlCtx, *maintenanceControlDir)
			if err != nil {
				if controlCtx.Err() == nil {
					rootAdmission.CloseAdmission()
					logx.Errorf("maintenance control input HOLD: %v", err)
				}
				return
			}
			writers, err := proto_sql.CurrentWriterConfigs()
			if err == nil {
				err = bindMaintenanceRuntime(runtime, writers)
			}
			if err != nil {
				rootAdmission.CloseAdmission()
				logx.Errorf("maintenance same-boot control identity HOLD: %v", err)
				return
			}
			if err = dbdrain.RunExisting(controlCtx, runtime, stores, func(ctx context.Context) ([]byte, error) {
				rootAdmission.CloseAdmission()
				if err := rootAdmission.Wait(ctx); err != nil {
					return nil, err
				}
				return rootAdmission.SettledDigest(ctx)
			}, auditRelayAdmission); err != nil {
				rootAdmission.CloseAdmission()
				// 排空结局不明时转发循环也停下,和 RPC 入口一样不再开始新的写;发件箱里的行留给接手的 boot。
				auditRelayAdmission.CloseAdmission()
				logx.Errorf("maintenance same-boot drain HOLD: %v", err)
			}
		}()
	}

	// Wait for shutdown signal
	fmt.Println("\n=============================================================")
	fmt.Println("  DB SERVICE STARTED SUCCESSFULLY")
	fmt.Println("=============================================================")
	fmt.Printf("  ZoneId:      %d\n", config.AppConfig.ZoneId)
	fmt.Printf("  Listen:      %s\n", config.AppConfig.ListenOn)
	fmt.Printf("  Mode:        %s\n", config.AppConfig.Mode)
	if len(config.AppConfig.Etcd.Hosts) > 0 {
		fmt.Printf("  etcd:        %v\n", config.AppConfig.Etcd.Hosts)
	}
	pc := config.AppConfig.Placement
	fmt.Printf("  placement:   storeFamilies=%v storePool=%d/%d storeIdleTimeout=%v (player stores open on demand)\n",
		pc.StoreFamiliesAllowed(), pc.StoreMaxOpenConn, pc.StoreMaxIdleConn,
		time.Duration(pc.StoreConnMaxIdleSeconds)*time.Second)
	fmt.Printf("  mysql:       %s@%s\n", config.AppConfig.ServerConfig.Database.User, config.AppConfig.ServerConfig.Database.Hosts)
	fmt.Println("=============================================================")
	// 不要对 quit 调 signal.Stop / signal.Reset:Linux 上 go-zero 收到 SIGTERM 后会在约 5.5 秒后向自身重发一次
	// (core/proc 的 gracefulStop)。quit 仍在注册时信号只进这个通道,不会走默认处理杀掉进程。
	// Windows 上 go-zero 的 proc 是空实现,本机 go_services.ps1 发的 Ctrl+C 以 os.Interrupt(SIGINT)到达这里。
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	fmt.Println("Shutting down gracefully...")
	drainLimit := shutdownbudget.LongestRequestTimeout(config.AppConfig.RpcServerConf) + shutdownbudget.Slack
	if err := stopServing(unregister, rootAdmission, drainLimit); err != nil {
		logx.Errorf("Shutdown: %d player store request(s) still running after %v; scene sees an unknown result and retries with the same save sequence", rootAdmission.Pending(), drainLimit)
	}
}

// stopServing 停止对外服务,顺序不能换:先从发现里消失(leaveDiscovery 等到调用方都看到了才返回),再关入口,
// 再等已经收下的存盘和认领做完(至多 limit)。
// 还登记着就关入口,scene 会一直挑中本副本、一直挨拒;不等在途就退出,scene 拿到的是结果未知,只能再存一次。
func stopServing(leaveDiscovery func(), admission *drainproof.Session, limit time.Duration) error {
	leaveDiscovery()
	admission.CloseAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return admission.WaitIdle(ctx)
}

// newPlayerStoreKillSwitch 装配本进程的热关停(docs/design/rpc-kill-switch.md §5、§8)。
//   - NodeTypes:本进程以 PlayerStoreNodeService 注册(player_store_wiring.go),认 type/PlayerStoreNodeService/ 下的规则;
//     注册成功后再 AddInstance。
//   - Protected:SavePlayer 是周期存盘、下线与停机的最后一笔存盘、实体已没时的空行释放共用的方法,挡住它玩家下线存不了盘,
//     停机存盘等到看门狗截止就丢掉自上次提交以来的进度。所以 `*`、`服务/*`、类型通配都关不掉它,只有精确到方法的规则能关
//     (存盘本身打爆存档库时运维还有手段)。LoadAndClaim 是进场认领写权,属于新工作,不保护。
func newPlayerStoreKillSwitch() *killswitch.Switch {
	return killswitch.New(killswitch.Config{
		NodeTypes: []string{playerStoreNodeTypeName()},
		Protected: []string{storepb.PlayerStore_SavePlayer_FullMethodName},
	})
}

// newKillSwitchEtcdClient 按 RpcServerConf.Etcd 建一个只给热关停 watch 用的
// etcd 客户端。**返回 nil 是合法结果**,调用方直接把 nil 传给
// killswitch.Start 即可(它会打一条 Info 后全部放行)。
//
// 为什么不和节点注册(registerPlayerStoreNode)共用一个客户端:那边建不出来就拒绝启动,这边建不出来照常启动。
//
// 为什么任何失败都只记日志不 panic:fail-open 是 killswitch 的铁律 ——
// 管控组件自身故障绝不能拖垮业务。db 是玩家权威数据的写入方,
// 因为一个"止血阀连不上 etcd"就拒启,等于用小故障换一次全服停写。
//
// 注意 clientv3.New 不带 WithBlock,不会在这里真的去拨号,因此也不会拖慢启动;
// 连不通的后果只是 killswitch 的全量同步失败并按 ResyncBackoff 重试(期间放行)。
func newKillSwitchEtcdClient(cfg discov.EtcdConf) *clientv3.Client {
	if len(cfg.Hosts) == 0 {
		logx.Info("[killswitch] db etcd Hosts not configured; kill switch inactive (all requests allowed)")
		return nil
	}

	c := clientv3.Config{
		Endpoints:   cfg.Hosts,
		DialTimeout: killSwitchEtcdDialTimeout,
	}
	if cfg.HasAccount() {
		c.Username = cfg.User
		c.Password = cfg.Pass
	}

	// WithFailover:连着的 etcd 成员坏了会换一个,killswitch 的 watch 不会静默停住(etcdwatch 包注释)。
	cli, err := clientv3.New(etcdwatch.WithFailover(c))
	if err != nil {
		logx.Errorf("[killswitch] db failed to create etcd client; kill switch inactive (all requests allowed): %v", err)
		return nil
	}
	return cli
}

// 一次排空 run 只管一个逻辑库：绑 Plan 指的那一份写资格，本 boot 没有那一份就不是这个 run 的写者。
func bindMaintenanceRuntime(runtime *drainproof.Runtime, writers map[string]authoritysql.WriterConfig) error {
	physical, err := hex.DecodeString(os.Getenv("MMORPG_SQL_PHYSICAL_AUTHORITY_SHA256"))
	if err != nil {
		return err
	}
	writer, ok := writers[runtime.Plan.AuthoritySchema]
	if !ok {
		return drainproof.ErrHold
	}
	if !bytes.Equal(physical, runtime.Plan.PhysicalClusterIdentity) || writer.Generation() != runtime.Request.Generation || strings.Join(writer.ProtectedSchemas(), ",") != strings.Join(runtime.Plan.ProtectedSchemas, ",") {
		return drainproof.ErrHold
	}
	return runtime.BindBoot(writer.InstanceID(), writer.WriterKey())
}
