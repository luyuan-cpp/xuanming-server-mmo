package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"shared/authoritysql"
	"shared/callerauth"
	"shared/drainproof"
	"shared/kafkautil"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"match/internal/authority"
	"match/internal/config"
	"match/internal/metrics"
	"match/internal/noderegistry"
	"match/internal/server"
	"match/internal/svc"
	"match/internal/team"
	"schemamigrate"

	matchkafka "match/internal/kafka"
	matchlogic "match/internal/logic"

	base "proto/common/base"
	kafkapb "proto/contracts/kafka"
	matchpb "proto/match"
	rfpb "proto/role_fence"
	teampb "proto/team"

	"shared/accountdirectory"
	"shared/buildinfo"
	"shared/clockcheck"
	"shared/contentguard"
	"shared/generated/clientrpc"
	"shared/grpckeepalive"
	"shared/grpcstats"
	"shared/killswitch"
	sharedregistry "shared/noderegistry"
	"shared/releasetrack"
	"shared/rolefence"
	"shared/roleidentity"
	"shared/serverbase"
	"shared/serviceauth"
	"shared/sqlpoolstats"
	"shared/tablebundle"

	"github.com/zeromicro/go-zero/core/conf"
	"github.com/zeromicro/go-zero/core/discov"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/netx"
	"github.com/zeromicro/go-zero/core/service"
	"github.com/zeromicro/go-zero/zrpc"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
	"google.golang.org/protobuf/encoding/protojson"
)

var configFile = flag.String("f", "etc/match_service.yaml", "the config file")

var showVersion = flag.Bool("version", false, "print version and exit")
var validateTablesDir = flag.String("validate-tables", "", "only validate the config table directory (manifest + parsing + match template/battle script checks), then exit")

// 显式迁移先于服务装配，只由独立DDL账号运行；常驻形态始终只读核对schema。
var migrateOnly = flag.Bool("migrate", false, "only migrate the match and team SQL tables, then exit (0 ok / 1 error / 3 lock busy / 4 manual)")
var allowModify = flag.Bool("allow-modify", false, "only with -migrate: allow MODIFY COLUMN after manual review; never for resident startup")

const migrationUserEnv = "MATCH_MIGRATION_USER"
const migrationPasswordEnv = "MATCH_MIGRATION_PASSWORD"

const (
	// listenProbeTimeout:等本进程 gRPC 端口可连的上限(照 chat)。先探端口再注册,
	// 是为了不让路由服 / gate 在监听建立前就选中本节点。
	listenProbeTimeout = 30 * time.Second
	// registerTimeout:两次注册整体(探端口 + etcd CAS)的上限,须大于 listenProbeTimeout。
	registerTimeout = 45 * time.Second
	// shutdownDrainTimeout:注销后等 gRPC 服务退出的上限。Linux 上 SIGTERM/SIGINT 会触发
	// go-zero proc 在 1s 后 GracefulStop 并在 5.5s 强杀(core/proc/shutdown.go),5s 足够覆盖
	// 正常排空;Windows 本地 go-zero 不接管信号,等满这段就直接退出。
	shutdownDrainTimeout = 5 * time.Second
)

var maintenancePlan = flag.String("maintenance-drain-plan", "", "path to the formal typed maintenance drain runtime manifest")
var maintenanceDir = flag.String("maintenance-drain-dir", "", "private directory holding the drain originals")
var maintenanceSHA = flag.String("maintenance-drain-sha256", "", "SHA256 of the runtime manifest file")
var maintenanceControlDir = flag.String("maintenance-drain-control-dir", os.Getenv("MMORPG_MAINTENANCE_CONTROL_DIR"), "private directory where this boot receives drain requests")

func main() {
	flag.Parse()
	// 版本行直写 stdout,先于读配置与 logx 初始化:进程在配置 / 依赖阶段就崩溃时也已留下"跑的是哪一版"
	// (shared/buildinfo;理由同 cpp/nodes/gate/gate_version.h 头注释)。
	fmt.Println(buildinfo.StartupLine("match"))
	if *showVersion {
		return
	}
	tablebundle.MaybeRunValidateTablesCLI("match", *validateTablesDir, false, svc.ValidateTables)
	clockcheck.MustPass("match")
	if err := validateMigrationFlags(*migrateOnly, *allowModify); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(schemamigrate.ExitFailed)
	}

	var c config.Config
	conf.MustLoad(*configFile, &c)
	if *migrateOnly {
		os.Exit(runMigration(c, *allowModify, authority.Migrate))
	}
	// 共享 Redis 口令(SharedRedisPasswordEnv,K8s 上经 Secret redis-auth 注入)。-migrate 不连 Redis,迁移 Job 也不注入这个变量,
	// 所以放在它之后、建任何 Redis 客户端之前。
	logx.Must(c.ResolveSharedRedisPassword(os.LookupEnv))
	// 观战两把密钥(Spectate.TicketSecretEnv / OpsCallerSecretEnv,K8s 上经 Secret 注入):迁移入口已在上面返回,这里只管常驻启动。
	logx.Must(c.ResolveSpectateSecrets(os.LookupEnv))
	// 组队实时语音密钥(Team.Voice.*Env,默认关闭时为空操作):只管常驻启动。
	logx.Must(c.ResolveTeamVoiceSecrets(os.LookupEnv))
	// 发布轨道(docs/design/release-track-gray-canary.md §2.5):canary 副本只处理路由服转来的客户端请求,不跑全局作用域的后台:
	// 排名发布、终局发件箱、结果消费组、team 的 SQL 维护、观战恢复、撮合与恢复循环,也不登记为匹配池成员。取值非法就拒启。
	// 前提:线上 stable 已经是「match 镜像只收 stable」的版本(discovery.NodeWatcher.StableOnly),否则落到 canary 名下的池会停摆。
	releaseTrack, trackErr := releasetrack.FromEnv()
	logx.Must(trackErr)
	logx.Must(validateReleaseTrackRegistration(releaseTrack, c.Etcd))
	globalBackground := releaseTrack.RunsGlobalBackgroundWork()
	runtime, root, relay, err := serverbase.LoadPublicationRuntime(*maintenancePlan, *maintenanceDir, *maintenanceSHA)
	if err != nil {
		panic(err)
	}
	writer, err := authoritysql.LoadWriterConfig(os.Getenv)
	if err != nil {
		panic(err)
	}
	svcCtx := svc.NewServiceContextWithAdmission(c, writer, root, relay, globalBackground)
	// 赛事战队名别的玩家看得到,建队前送内容安全。没配目标(又不是本机的 Optional)或客户端建不起来,起服即失败,
	// 不带着「战队名不送检」对外服务。
	contentGuard, err := contentguard.New("match", c.ContentGuard)
	if err != nil {
		logx.Must(fmt.Errorf("content guard client: %w", err))
	}
	svcCtx.ContentGuard = contentGuard
	// guild 调 MatchInternal 的独立证明；未配置时保持nil并在RPC入口拒绝，绝不降级为无签名。
	if secret := strings.TrimSpace(os.Getenv("MMORPG_MATCH_INTERNAL_SECRET_GUILD")); secret != "" {
		verifier, err := serviceauth.New(map[string]string{"guild": secret})
		if err != nil {
			logx.Must(fmt.Errorf("invalid dedicated signing configuration for guild internal calls"))
		}
		svcCtx.GuildCallAuth = verifier
		svcCtx.GuildCallSecret = secret
	}
	// scene 调 MatchInternal.StartActivityBattle(瑞兽迎春)的独立签名校验；与 guild 严格分域，缺密钥则拒绝。
	if secret := strings.TrimSpace(os.Getenv(accountdirectory.SceneSecretEnv)); secret != "" {
		verifier, err := serviceauth.New(map[string]string{"scene": secret})
		if err != nil {
			logx.Must(fmt.Errorf("invalid dedicated signing configuration for scene internal calls"))
		}
		svcCtx.SceneCallAuth = verifier
	}

	ctx, cancel := context.WithCancel(context.Background())
	if err := svcCtx.BindBackgroundStop(cancel); err != nil {
		panic(err)
	}
	defer func() { root.CloseAdmission(); cancel() }()
	resultConfig := matchkafka.ResultConsumerConfig{
		RelayAdmission: relay, BindOwner: svcCtx.BindConsumerOwner, BindLagProbe: svcCtx.BindResultLagProbe,
		Brokers: c.Kafka.Brokers, Topic: c.ResultTopic,
		GroupID: c.ResultConsumerGroup, Partitions: c.ResultTopicPartitions,
		RequireDurability: c.ResultTopicRequiresDurability(),
	}
	// 成局之后 battle 会写结果，不能等到消费者启动时才发现主题不耐久。
	// 此门禁先于 matcher、节点发现和 RPC 注册；失败直接拒绝本进程启动。
	if err := matchkafka.EnsureResultTopic(resultConfig); err != nil {
		cancel()
		panic(fmt.Errorf("global match result topic does not meet the durability contract; refusing to start: %w", err))
	}

	// 连接池指标 mmorpg_sql_pool_*{sql_client="match",pool="primary"}:只有全球匹配权威库这一个池,抓取时现取 DBStats。
	// svcCtx.Authority 在 NewServiceContextWithAdmission 里必建(打不开就 panic),这里不会是 nil。
	sqlpoolstats.Register("match", []string{sqlpoolstats.PrimaryPool}, sqlpoolstats.Single(sqlpoolstats.PrimaryPool, svcCtx.Authority.DB))
	// Prometheus /metrics(MetricsListenAddr 为空则不开)。
	metrics.Start(c.MetricsListenAddr)
	// 本实例生效的组队跨区开关;多实例取值不一致 = 滚动切换中(team-system.md J-13a)。
	metrics.SetTeamCrossZoneAllowed(c.Team.AllowCrossZone)

	// scene / battle 节点发现:etcd list-watch 内存镜像
	// (gather 定位 PrepareBattle / CreateBattle 对端用,照 LoadReporter 模式;
	// 组队给 scene 发 PlayerTeamRefreshEvent 也从这里取 NodeUuid)。
	svcCtx.LaunchRelayTask("match.watch.scene", func() { svcCtx.SceneNodes.Run(ctx, svcCtx.Etcd) })
	svcCtx.LaunchRelayTask("match.watch.battle", func() { svcCtx.BattleNodes.Run(ctx, svcCtx.Etcd) })
	svcCtx.LaunchRelayTask("match.watch.battle.canary", func() { svcCtx.CanaryBattleNodes.Run(ctx, svcCtx.Etcd) })
	// match 实例自身的注册:按池撮合用它作成员表,决定每个池由哪个副本负责(internal/poolowner)。
	svcCtx.LaunchRelayTask("match.watch.match", func() { svcCtx.MatchNodes.Run(ctx, svcCtx.Etcd) })
	// 截止作废先向原 battle 实例取证(2026-11-06,cross-zone-matchmaking.md §13.3):到期恢复与帮会取消都读它,必须在起后台循环、
	// 注册 RPC 之前接好;stable 与 canary 都接(帮会取消是 RPC)。取证读上面的 battle 镜像。
	matchlogic.BindDeadlineAbortEvidence(svcCtx)

	// 结果来源归档独立于评分开关，PVE与不计分局也必须保全完整个人原件。
	// 启动接线先于matcher与RPC注册；来源归档必须同步装配成功。
	// 消费组 match-rating 是全局作用域,canary 副本不加入(发布轨道设计 §2.5),全部结果由 stable 归档与计分。
	startResultConsumer := func() error {
		return matchkafka.StartResultConsumer(ctx, resultConfig, func(_ context.Context, event *kafkapb.BattleResultEvent) error {
			mode := matchpb.MatchMode(event.GetMatchMode())
			if !c.RatingEnabled &&
				mode != matchpb.MatchMode_MATCH_MODE_SEASON_TOURNAMENT &&
				mode != matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL {
				return nil
			}
			_, err := matchlogic.ApplyBattleResult(svcCtx, event)
			return err
		}, svcCtx.Authority.ArchiveCompletion)
	}
	if globalBackground {
		if err := startResultConsumer(); err != nil {
			cancel()
			panic(fmt.Errorf("global match full-settlement source consumer not ready; refusing to start: %w", err))
		}
	}

	// 组队(team-system.md §A.3,port-decisions D-2 / feasibility D7):与 match 同进程、同一个
	// zrpc server,协议独立(ClientPlayerTeam service + TeamNodeService 第二次节点注册)。
	//   - home zone 查询经 data_service 读目录里的原始区(记录要写原始区,不解析合服);
	//   - 整队开战的票据域端口由 logic.TeamBattleStarter 实现,这一行同时是
	//     *logic.TeamBattleStarter 满足 team.BattleStarter 的编译期保证(team 与 logic 互不 import)。
	teamService := team.NewService(svcCtx,
		team.NewAuthorityHomeZone(svcCtx.Authority, team.DefaultHomeZoneLookupTimeout),
		matchlogic.NewTeamBattleStarter(svcCtx))
	svcCtx.SetPartyTeam(teamService)
	teamAuthority, teamAuthorityErr := team.NewAuthorityServer(svcCtx)
	if teamAuthorityErr != nil {
		logx.Errorf("SQL team scene read contract not ready; refusing to start: %v", teamAuthorityErr)
		cancel()
		svcCtx.Stop()
		os.Exit(1)
	}
	// 角色护栏参与者(docs/design/horizontal-scale-logical-db.md §3.4):data_service 过户、删角之前先冻结本库副本并核挂起。
	roleFence, roleFenceErr := rolefence.NewParticipantServer(svcCtx.Authority.DB, authority.RoleFencePending, authority.RoleFencePurge, os.Getenv(rolefence.CoordinatorSecretEnv))
	if roleFenceErr != nil {
		logx.Errorf("role fence participant not ready; refusing to start: %v", roleFenceErr)
		cancel()
		svcCtx.Stop()
		os.Exit(1)
	}
	// 原执行进程失效的提前作废(battle-instance-loss-early-abort.md §4):补签、建房、恢复问不到原实例时记可疑,按实例两次确认后写 ABORT。
	// 两条轨道都起:它只处理本副本自己记下的局,全员金丝雀的对局只会向 canary 副本补签。
	// 排在撮合与恢复循环(StartMatcherLoop)之前:恢复循环第一拍就可能记可疑,那时可疑表必须已经开好。
	matchlogic.StartBattleInstanceLossWatcher(ctx, svcCtx)
	if globalBackground {
		teamService.StartSQLMaintenance(ctx)
		matchlogic.StartGlobalSpectatorRecovery(ctx, svcCtx)
		// 完整结果归档与队伍反向端口均就绪后才开放成局。全球模式下单排、整队与 PVP 都由同一个按池撮合循环负责。
		matchlogic.StartMatcherLoop(ctx, svcCtx)
		matchlogic.StartTournamentLoop(ctx, svcCtx)
	} else {
		// canary 副本:撮合、恢复、巡检、观战与 team 维护都由 stable 承担;备战槽属于数据面,RPC 提交的成局要用,单独建。
		matchlogic.InitGatherSlots(svcCtx)
		logx.Infof("[match] release_track=%s: matcher, recovery, team maintenance and result consumer disabled (canary serves client RPCs only)", releaseTrack)
	}

	s := zrpc.MustNewServer(c.RpcServerConf, func(grpcServer *grpc.Server) {
		matchpb.RegisterMatchServiceServer(grpcServer, server.NewMatchServiceServer(svcCtx))
		// 内部服务(帮会同道历练开局,guild-phase2 §6.18.3):只给 go/guild 调,调用方验 serviceauth;
		// 带会话的客户端来源由入口准入 onlineEntry 拒绝(PermissionDenied)。
		matchpb.RegisterMatchInternalServer(grpcServer, server.NewMatchInternalServer(svcCtx))
		teampb.RegisterClientPlayerTeamServer(grpcServer, team.NewServer(teamService))
		teampb.RegisterTeamAuthorityServer(grpcServer, teamAuthority)
		rfpb.RegisterRoleFenceParticipantServer(grpcServer, matchlogic.RoleFreezeParticipant{ParticipantServer: roleFence, SvcCtx: svcCtx})

		if c.Mode == service.DevMode || c.Mode == service.TestMode {
			reflection.Register(grpcServer)
		}
	})
	s.AddOptions(grpckeepalive.ServerOption(0, 0))
	// 拦截器链作用于同一 server 上的全部 service(MatchService、MatchInternal、ClientPlayerTeam、TeamAuthority、
	// RoleFenceParticipant),顺序不变:gateIdentity 先验 gate 签名;onlineEntry 按生成的客户端方法集合准入
	// (docs/design/gate-online-identity.md §9.2):客户端方法必须带完整原身份,验签原件放进 ctx、原角色归属捕获进 ctx
	// (team 的调用者身份只从这里取),带会话调内部方法一律 PermissionDenied;grpcstats 在内层计流量。
	// zrpc 顶层 Timeout 保持 5000:改小会截断 WatchBattle 同步链;team 在每个方法入口自设 3500ms 预算(§A.3 第 7 条)。
	gateIdentity, authErr := callerauth.GateInterceptor(os.Getenv)
	if authErr != nil {
		panic(authErr)
	}
	onlineEntry, entryErr := roleidentity.EntryInterceptor(clientrpc.Callable)
	if entryErr != nil {
		panic(entryErr)
	}
	// 原角色归属预检(docs/design/gate-online-identity.md §9.3),紧跟入口准入:带原身份的客户端请求不加锁读一次本库护栏副本。
	// 战报列表与回放、作战脚本列表这些只读方法不经 Fenced,靠这一层核归属;角色已不归这份原身份 → PermissionDenied,
	// 这一次判不了 → Aborted。排队、应战、组队、网络探测等写入仍在提交点持副本行锁复核。不带会话的内部调用没有原身份,不受影响。
	ownership, ownershipErr := roleidentity.OwnershipInterceptor(svcCtx.Authority.VerifyOriginalOwner, authority.OwnerRejected)
	if ownershipErr != nil {
		panic(ownershipErr)
	}
	// 热关停(docs/design/rpc-kill-switch.md):本进程同时以 MatchNodeService 与 TeamNodeService 注册,两种类型的规则都认;
	// 注册成功后登记两个 uuid。放在链的最外层(与 login 同理):被关停的请求不白验签。
	// 受保护的方法(§8,只认精确规则)是已开始工作的收尾,与下面 PublicationAdmission 放行的收尾同一类:
	// 挡住它们会让参战玩家的冻结解不开、帮会历练的占用放不掉。
	ks := killswitch.New(killswitch.Config{
		NodeTypes: []string{
			base.ENodeType_name[int32(base.ENodeType_MatchNodeService)],
			base.ENodeType_name[int32(base.ENodeType_TeamNodeService)],
		},
		Protected: []string{
			matchpb.MatchInternal_CancelActivityBattle_FullMethodName,
			matchpb.MatchInternal_CommitBattleOutcome_FullMethodName,
			matchpb.MatchInternal_ReleaseTrialOccupancy_FullMethodName,
			matchpb.MatchInternal_GetBattleCompletion_FullMethodName,
			matchpb.MatchInternal_GetBattleTerminalDecision_FullMethodName,
		},
	})
	ks.Start(ctx, svcCtx.Etcd)
	s.AddUnaryInterceptors(
		ks.UnaryServerInterceptor(),
		gateIdentity,
		serverbase.PublicationAdmission(root, relay, map[string]bool{
			matchpb.MatchInternal_StartActivityBattle_FullMethodName:  true,
			matchpb.MatchInternal_CancelActivityBattle_FullMethodName: true,
			matchpb.MatchInternal_CommitBattleOutcome_FullMethodName:  true,
			// guild 收尾已开始的历练:放开占用、读终局。新占用(Acquire)和护栏冻结属于新工作,走 SOURCE。
			matchpb.MatchInternal_ReleaseTrialOccupancy_FullMethodName: true,
			matchpb.MatchInternal_GetBattleCompletion_FullMethodName:   true,
			// scene 收尾已开始的对局:冻结到期时只读查 SQL 终局(不是新工作,排空期间照常应答)。
			matchpb.MatchInternal_GetBattleTerminalDecision_FullMethodName: true,
		}, svcCtx.RelayIngress),
		onlineEntry,
		ownership,
		grpcstats.New(grpcstats.Options{}).UnaryServerInterceptor(),
		// in-band 故障定性,紧贴 handler:handler 一律 `return resp, nil`,这层读响应里的 tip 码按 Tip.xlsx 的 fault 列定性,
		// 故障打 rpc_inband_fault 日志并计数、业务拒绝只计数;写者闸门冻结也在这层改回 Unavailable。
		// JoinQueueResponse 的 error_code 填的也是 tip 码,所以 ErrorCodeClassifier 同样用 tip 轴(docs/design/tip-code-axis.md §2.12)。
		serverbase.UnaryInterceptor(serverbase.Options{ErrorCodeClassifier: serverbase.TipVerdict}),
	)

	// **先起 gRPC,再注册**(§A.3 第 2 条,照 chat):Start 阻塞到服务退出,所以放后台 goroutine;
	// 注册前由 RegisterAfterListening 探到端口可连才写 etcd。刻意用裸 go 而不是 safego.Go:
	// Start 在监听失败时 panic,那就应该让进程死掉,而不是以"已注册但不可达"的状态继续跑。
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		s.Start()
	}()

	// C++ NodeInfo 约定注册进 etcd:路由服按 TeamNodeService.rpc 发现组队,gate 按 MatchNodeService.rpc
	// 发现 match。写进 NodeInfo 的是对外地址(K8s 取 POD_IP),不是监听的 0.0.0.0。
	listenHost, port := parseListenOn(c.ListenOn)
	advertiseHost := advertisedHost(listenHost)
	regs, err := registerNodes(svcCtx.Etcd, c, advertiseHost, port)
	if err != nil {
		// §A.3 第 4 条:不用 logx.Must(直接 os.Exit,defer 不执行)。registerNodes 已把成功的那一次
		// 注册 Close(发现 key 立刻消失),这里再排空号段、刷 Kafka、刷日志后退出。
		logx.Errorf("[match] Failed to register node in etcd; exiting: %v", err)
		cancel()
		svcCtx.Stop()
		s.Stop() // go-zero RpcServer.Stop 只做 logx.Close
		os.Exit(1)
	}
	// 认 instance/<uuid>/ 下的热关停规则:两份注册各一个 uuid。
	ks.AddInstance(regs.match.Info.NodeUuid)
	ks.AddInstance(regs.team.NodeUUID)
	// 注册成功后才参与池归属:成员表来自 etcd 里的 MatchNodeService 注册,本实例用同一个 NodeUuid。
	// canary 副本不参与(发布轨道设计 §2.5):stable 的成员表本来就不收 canary(MatchNodes.StableOnly),它也不起撮合循环。
	if globalBackground {
		svcCtx.SetPoolMember(regs.match.Info.NodeUuid)
	}

	controlCtx, cancelControl := context.WithCancel(context.Background())
	controlDone := make(chan struct{})
	go func() {
		defer close(controlDone)
		prepared := func(prepareCtx context.Context) (*serverbase.PreparedPublication, error) {
			bound := svcCtx.DrainRuntime
			if bound == nil || root.Pending() != 0 {
				return nil, drainproof.ErrHold
			}
			// canary 副本不加入结果消费组(上面 globalBackground 一段),没有 ConsumerOwner 可等,按无消费者发布。
			if !globalBackground {
				return &serverbase.PreparedPublication{NoConsumers: true}, nil
			}
			owner := svcCtx.ConsumerOwner
			if owner == nil {
				return nil, drainproof.ErrHold
			}
			expected, err := owner.ExpectedPartitions(bound)
			if err != nil {
				return nil, err
			}
			digest, raw, err := owner.PreparedFrontier(prepareCtx, bound, "SOURCE", expected)
			if err != nil {
				return nil, err
			}
			return &serverbase.PreparedPublication{Digest: digest, Raw: raw, WithReady: func(openCtx context.Context, commit func() ([]byte, error)) ([]byte, error) {
				return kafkautil.WithConsumerReadiness(openCtx, raw, []*kafkautil.BoundConsumerGroup{owner}, commit)
			}}, nil
		}
		if err := serverbase.DriveDrainRuntime(controlCtx, runtime, *maintenanceControlDir, root, relay, svcCtx.BindDrainRuntime, svcCtx.CloseSource, svcCtx.StopAndReport, prepared); err != nil && controlCtx.Err() == nil {
			logx.Errorf("match drain HOLD: %v", err)
		}
	}()
	defer func() { cancelControl(); <-controlDone }()

	fmt.Println("\n=============================================================")
	fmt.Println("  MATCH SERVICE STARTED SUCCESSFULLY")
	fmt.Println("=============================================================")
	fmt.Printf("  Listen:      %s\n", c.ListenOn)
	fmt.Printf("  Advertise:   %s\n", net.JoinHostPort(advertiseHost, strconv.FormatUint(uint64(port), 10)))
	fmt.Printf("  Mode:        %s\n", c.Mode)
	if len(c.Etcd.Hosts) > 0 {
		fmt.Printf("  etcd:        %v\n", c.Etcd.Hosts)
	}
	fmt.Printf("  node_id:     %d (MatchNodeService, etcd CAS)\n", regs.match.Info.NodeId)
	fmt.Printf("  node_uuid:   %s\n", regs.match.Info.NodeUuid)
	fmt.Printf("  team node:   %d (TeamNodeService, uuid=%s)\n", regs.team.NodeID(), regs.team.NodeUUID)
	fmt.Printf("  team cross:  AllowCrossZone=%v\n", c.Team.AllowCrossZone)
	fmt.Printf("  kafka:       %v\n", c.Kafka.Brokers)
	fmt.Println("=============================================================")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		logx.Infof("[match] Received signal %v; shutting down", sig)
	case <-serveDone:
		logx.Error("[match] gRPC server exited unexpectedly; shutting down")
	}

	// 退出顺序(§A.3 第 3 条、shared/noderegistry 包注释「使用顺序」):
	//  ① regs.Close():两份注册都删 key + Revoke。必须先于 gRPC 停止 —— 路由服 PickRandom / gate
	//    不看连接状态,只要 key 还在就会继续选中本节点;
	//  ② 等 gRPC 排空:go-zero 的 RpcServer.Stop() 只 logx.Close(),真正的 GracefulStop 由 proc 的
	//    shutdown listener 在收到信号 1s 后执行,所以这里等 serveDone(有上限);
	//  ③ 停后台循环(节点发现 / matcher / 评分消费);
	//  ④ svcCtx.Stop()(排空号段、flush Kafka)→ s.Stop()(logx.Close 放最后,前面的错误日志不丢)。
	// 组队已接纳的异步推送与清锁由同 boot RELAY 等待；TTL 不作为完成证据。
	// 先放弃池归属再注销:其余副本在 watch 到注销后接手本实例负责的池。
	svcCtx.SetPoolMember("")
	regs.Close()
	select {
	case <-serveDone:
	case <-time.After(shutdownDrainTimeout):
		logx.Infof("[match] gRPC server did not exit within %v (go-zero does not handle signals on non-Linux platforms); exiting directly", shutdownDrainTimeout)
	}
	cancel()
	svcCtx.Stop()
	s.Stop()
}

func validateMigrationFlags(migrateOnly, allowModify bool) error {
	if allowModify && !migrateOnly {
		return fmt.Errorf("-allow-modify can only be used with -migrate, the long-running process does not execute DDL")
	}
	return nil
}

// canaryRegistrationKeySuffix:canary 副本登记 go-zero 服务键要带的后缀。guild 按 stable 的键(配置里的 matchservice.rpc)
// 发现 match 做内部调用;go-zero 按「键 + /」前缀发现,canary 登记在 <stable 键>.canary 下,guild 就发现不到它
// (内部调用只走 stable,docs/design/release-track-gray-canary.md §2.5)。
const canaryRegistrationKeySuffix = ".canary"

// validateReleaseTrackRegistration:canary 副本登记了 go-zero 服务键(Etcd.Hosts 非空)时,键必须以 .canary 结尾,否则拒启。
// 键来自 canary 自己的运行配置(boot 目录的 <ns>/match-canary 条目),配错的后果是 guild 的历练开战与占用落到新版本上,
// 而且全程没有任何报错。stable 和不登记 go-zero 键的进程不受影响。
func validateReleaseTrackRegistration(track releasetrack.Track, etcd discov.EtcdConf) error {
	if !track.IsCanary() || len(etcd.Hosts) == 0 {
		return nil
	}
	if !strings.HasSuffix(etcd.Key, canaryRegistrationKeySuffix) {
		return fmt.Errorf("release track canary: go-zero registration key %q must end with %q, otherwise guild's internal calls would reach the canary (release-track-gray-canary.md section 2.5)",
			etcd.Key, canaryRegistrationKeySuffix)
	}
	return nil
}

// runMigration 不构造ServiceContext，因此不申请号源、不连接etcd/Redis/Kafka、不监听RPC。
func runMigration(c config.Config, allowModify bool, migrate func(context.Context, config.GlobalMatchConf, bool) (schemamigrate.Report, error)) int {
	if _, err := authoritysql.ParseBackend(c.GlobalMatch.Backend); err != nil {
		fmt.Fprintf(os.Stderr, "GlobalMatch.Backend: %v\n", err)
		return schemamigrate.ExitFailed
	}
	// 迁移凭据不进入常驻配置；缺少任一项都不能拿runtime账号补做DDL。
	user := os.Getenv(migrationUserEnv)
	if strings.TrimSpace(user) == "" || os.Getenv(migrationPasswordEnv) == "" {
		fmt.Fprintln(os.Stderr, "Explicit match migration requires dedicated MATCH_MIGRATION_USER and MATCH_MIGRATION_PASSWORD environment variables")
		return schemamigrate.ExitFailed
	}
	c.GlobalMatch.User, c.GlobalMatch.PasswordEnv = user, migrationPasswordEnv
	report, err := migrate(context.Background(), c.GlobalMatch, allowModify)
	for _, statement := range report.Statements {
		fmt.Printf("Migration statement: %s\n", statement)
	}
	for _, warning := range report.Warnings {
		fmt.Printf("Migration warning: %s\n", warning)
	}
	for _, manual := range report.Manual {
		fmt.Printf("Manual action required: %s\n", manual)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Match schema migration failed: %v\n", err)
	}
	return schemamigrate.ExitCode(report, err)
}

// nodeRegistrations 本进程在 etcd 的两份节点注册。Close 幂等、可并发调用。
type nodeRegistrations struct {
	team  *sharedregistry.Registration // TeamNodeService:shared/noderegistry
	match *noderegistry.NodeRegistration

	closeOnce sync.Once
}

// Close 先注销 TeamNodeService 再注销 MatchNodeService(与注册顺序相反)。
func (r *nodeRegistrations) Close() {
	r.closeOnce.Do(func() {
		if r.team != nil {
			r.team.Close()
		}
		if r.match != nil {
			r.match.Close()
		}
	})
}

// registerNodes 按 §A.3 第 3 条的固定顺序注册,两者都在端口可连之后:
//
//  1. TeamNodeService:shared/noderegistry.RegisterAfterListening,先探端口,连不上就拒绝注册。
//     失租策略 ReallocateNewID —— team 不以 node_id 派生任何持久身份或 per-node topic,换号安全;
//  2. MatchNodeService:沿用 match 自己的 internal/noderegistry.Register(上一步已确认端口可连,
//     不另探测;不迁 shared registry,避免顺手改变 match 的 node_id 失租语义)。
//
// 任一步失败返回 error,且已成功的注册已被 Close(撤销租约,发现 key 立刻消失),调用方直接退出即可。
func registerNodes(etcd *clientv3.Client, c config.Config, advertiseHost string, port uint32) (*nodeRegistrations, error) {
	regCtx, regCancel := context.WithTimeout(context.Background(), registerTimeout)
	defer regCancel()

	teamNodeType := base.ENodeType_TeamNodeService
	teamReg, err := sharedregistry.RegisterAfterListening(regCtx, etcd, c.ListenOn, listenProbeTimeout,
		sharedregistry.Spec{
			// Prefix 由枚举名派生,不手写:"TeamNodeService.rpc"。
			Prefix:          base.ENodeType_name[int32(teamNodeType)] + ".rpc",
			NodeType:        uint32(teamNodeType),
			ZoneId:          c.ZoneId,
			LeaseTTL:        c.LeaseTTL,
			BuildValue:      nodeInfoValueBuilder(teamNodeType, c.ZoneId, advertiseHost, port, uint64(time.Now().Unix())),
			OnReclaimFailed: sharedregistry.ReallocateNewID,
			OnNodeIDChanged: func(oldID, newID uint32) {
				logx.Errorf("[match.team] Could not reclaim original TeamNodeService node_id=%d after etcd lease loss; continuing with new node_id=%d", oldID, newID)
			},
			LogPrefix: "[match.team]",
		})
	if err != nil {
		return nil, fmt.Errorf("register TeamNodeService: %w", err)
	}
	teamReg.KeepAlive()

	matchReg, err := noderegistry.Register(
		etcd,
		uint32(base.ENodeType_MatchNodeService),
		c.ZoneId,
		advertiseHost, port,
		c.LeaseTTL,
	)
	if err != nil {
		teamReg.Close()
		return nil, fmt.Errorf("register MatchNodeService: %w", err)
	}
	matchReg.KeepAlive()
	return &nodeRegistrations{team: teamReg, match: matchReg}, nil
}

// nodeInfoValueBuilder 返回 shared/noderegistry 的 BuildValue 回调:按 C++ NodeInfo 约定生成 protojson
// (lowerCamelCase 字段名)。字段填法与 internal/noderegistry.Register、go/chat/chat.go 一致;
// 注册前 shared/noderegistry 会用镜像 struct 校验 nodeId / nodeType / zoneId / nodeUuid / 两个 port /
// protocolType,不合格拒注册 —— match_service_test.go 钉住这些字段。
func nodeInfoValueBuilder(nodeType base.ENodeType, zoneId uint32, host string, port uint32, launchTime uint64) func(nodeID uint32, nodeUUID string) ([]byte, error) {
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

// parseListenOn splits "host:port" into its components.
func parseListenOn(listenOn string) (string, uint32) {
	parts := strings.SplitN(listenOn, ":", 2)
	host := parts[0]
	port := uint32(0)
	if len(parts) == 2 {
		fmt.Sscanf(parts[1], "%d", &port)
	}
	return host, port
}

// isUnspecifiedHost:""、0.0.0.0、:: 这类"监听所有网卡"的 host,不能原样写进 NodeInfo。
func isUnspecifiedHost(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// advertisedHost 决定写进 NodeInfo 的 IP(照 go/chat/chat.go advertisedHost,§A.3 第 3 条):
//  1. POD_IP 环境变量(K8s Downward API,deploy/k8s/manifests/go-svc/match.yaml 注入)优先 ——
//     容器里 ListenOn 恒为 0.0.0.0,原样注册的话别的 Pod 连不上;
//  2. 否则 ListenOn 写了具体 host 就用它(本地 127.0.0.1:50500);
//  3. 否则取本机第一个非 loopback IP;拿不到退回 127.0.0.1(至少本机的路由服 / gate 还连得上)。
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
