package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"shared/authoritysql"
	"shared/callerauth"
	"shared/drainproof"
	"strconv"
	"strings"
	"time"

	"github.com/zeromicro/go-zero/core/conf"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/netx"
	"github.com/zeromicro/go-zero/core/service"
	"github.com/zeromicro/go-zero/zrpc"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	"guild/internal/activity"
	"guild/internal/config"
	"guild/internal/constants"
	"guild/internal/data"
	guildkafka "guild/internal/kafka"
	"guild/internal/logic"
	"guild/internal/node"
	"guild/internal/server"
	"guild/internal/svc"
	"guild/internal/war"
	battlepb "proto/battle"
	base "proto/common/base"
	kafkapb "proto/contracts/kafka"
	pb "proto/guild"
	matchpb "proto/match"
	rfpb "proto/role_fence"
	"schemamigrate"
	"shared/buildinfo"
	"shared/clockcheck"
	"shared/clusterredis"
	"shared/contentguard"
	"shared/etcdwatch"
	"shared/generated/clientrpc"
	"shared/generated/table"
	"shared/grpckeepalive"
	"shared/grpcstats"
	"shared/idsegment"
	"shared/kafkautil"
	"shared/killswitch"
	"shared/releasetrack"
	"shared/rolefence"
	"shared/roleidentity"
	"shared/safego"
	"shared/serverbase"
	"shared/shutdownbudget"
	"shared/sqlpoolstats"
	"shared/tablebundle"
)

var configFile = flag.String("f", "etc/guild.yaml", "the config file")

// guildShutdownDrain 是计划停机时 main 末尾的 StopAndReport(关入口、等中继排空、结果消费者提交位点、号段收尾)
// 最多再等多久。go-zero 缺省 5.5 秒就强杀,这段有序收尾常常做不完:位点没提交的结果消费者重启后重投一遍,
// 靠幂等兜住,但白做一轮。18 秒让强退时限 = wrap-up 1 + 请求超时 4 + 18 + 余量 1 = 24 秒,与 friend / trade / chat /
// player_inbox / mail / rank 的 24 秒硬截止同一口径,在 guild 35 秒的宽限期之内
// (docs/design/scene-node-planned-drain.md §9「Go 服务停机时限」)。
const guildShutdownDrain = 18 * time.Second

// guildAnonymousReads 是不带会话也受理的客户端方法(入口准入的匿名只读例外)。只能放只读方法:
// mail 领附件时经 GuildRPCDirectory 读玩家当前所在帮(go/mail/internal/data/guild_directory.go),按内部调用走。
// 写方法不带会话一律拒绝(docs/design/gate-online-identity.md §7.5)。
var guildAnonymousReads = []string{pb.GuildService_GetPlayerGuild_FullMethodName}

var showVersion = flag.Bool("version", false, "print version and exit")
var validateTablesDir = flag.String("validate-tables", "", "only validate the config table directory (manifest + parsing + guild management/economy/activity/war checks), then exit")

func validateGuildTableSet(_ string, ts *table.TableSet) (func(), error) {
	if err := logic.ValidateEconomyTablesIn(ts); err != nil {
		return nil, fmt.Errorf("guild economy/management tables invalid: %w", err)
	}
	if err := activity.ValidateTablesIn(ts); err != nil {
		return nil, fmt.Errorf("guild activity tables invalid: %w", err)
	}
	if err := war.ValidateTablesIn(ts); err != nil {
		return nil, fmt.Errorf("guild war tables invalid: %w", err)
	}
	return nil, nil
}

// migrateOnly:`guild -f <yaml> -migrate` 只对 mmorpg_guild 跑一次 schemamigrate.Up 后退出
// (退出码 0 成功 / 1 错误 / 3 锁忙 / 4 需人工),不连 Redis / data_service,etcd 只在配了 DbPlacement 时读一次映射。
// 这是 guild 唯一的建表入口(常驻启动只读核对):本机由 start_game.ps1 的写者启动目录生成器
// (tools/scripts/lib/sql_boot_catalog_local.ps1)跑,也可单独用 go_services.ps1 -Command migrate;K8s 由 guild-migrate Job 跑
// (port-decisions D-14 §4,形状照 go/trade)。
var migrateOnly = flag.Bool("migrate", false, "run schemamigrate.Up on mmorpg_guild and exit (0 ok / 1 error / 3 lock busy / 4 manual)")

const migrateRemedyCommand = "guild -f etc/guild.yaml -migrate"

// startupSchemaCheckTimeout 是常驻启动只读查表(ensureSchema 的 Plan)的整体上限,与 match 启动查表同值,
// 各常驻服务统一(取值依据见 docs/design/xuanming-port-decisions-20260910.md D-14 第 4 条)。
const startupSchemaCheckTimeout = 30 * time.Second

const nodeType = uint32(base.ENodeType_GuildNodeService)

// economySyncBudget 是捐献 / 兑换提交后同步投递一次的预算上限(05-economy.md §5.25 第 8 步)。
// 实际预算还会被请求截止时间截短(RequestBudget − 1000ms 尾部余量,见 logic.EconomyDeps),
// 不足 300ms 就不同步投递、交给重投循环。与 AssetOp.OpBudgetMs 默认值同为 2500ms 只是巧合:
// ProcessOne 内部自己按 OpBudget 切投递 / 落库,这里只限"本请求最多陪它等多久"。
const economySyncBudget = 2500 * time.Millisecond

var maintenancePlan = flag.String("maintenance-drain-plan", "", "path to the formal typed maintenance drain runtime manifest")
var maintenanceDir = flag.String("maintenance-drain-dir", "", "private directory holding the drain originals")
var maintenanceSHA = flag.String("maintenance-drain-sha256", "", "SHA256 of the runtime manifest file")
var maintenanceControlDir = flag.String("maintenance-drain-control-dir", os.Getenv("MMORPG_MAINTENANCE_CONTROL_DIR"), "private directory where this boot receives drain requests")

func main() {
	flag.Parse()
	// 版本行直写 stdout,先于读配置与 logx 初始化:进程在配置 / 依赖阶段就崩溃时也已留下"跑的是哪一版"
	// (shared/buildinfo;理由同 cpp/nodes/gate/gate_version.h 头注释)。
	fmt.Println(buildinfo.StartupLine("guild"))
	if *showVersion {
		return
	}
	tablebundle.MaybeRunValidateTablesCLI("guild", *validateTablesDir, false, validateGuildTableSet)
	clockcheck.MustPass("guild")
	conf.MustLoad(*configFile, &config.AppConfig)
	// 停机强退时限要盖住在途请求与 StopAndReport 的有序收尾(guildShutdownDrain);必须在建 zrpc 服务之前。
	shutdownbudget.ApplyWithBackgroundDrain(&config.AppConfig.RpcServerConf, guildShutdownDrain)

	// -migrate:只建表然后退出,不碰 Redis / etcd / Kafka。
	if *migrateOnly {
		os.Exit(runMigration(config.AppConfig))
	}
	// 共享 Redis 口令(SharedRedisPasswordEnv,K8s 上经 Secret redis-auth 注入)。迁移 Job 不注入这个变量,所以放在 -migrate 之后、
	// 建任何 Redis 客户端之前。
	if err := config.AppConfig.ResolveSharedRedisPassword(os.LookupEnv); err != nil {
		logx.Must(fmt.Errorf("shared Redis password: %w", err))
	}
	// 全局历练不能在结果topic只有单副本时先注册服务、开放开战，再后台重试。
	if err := ensureTrialResultTopic(config.AppConfig, kafkautil.EnsureTopics); err != nil {
		logx.Must(fmt.Errorf("guild global result topic durability: %w", err))
	}
	// 发布轨道(docs/design/release-track-gray-canary.md §2.5):canary 副本只处理路由服转来的客户端请求,不跑全局作用域的后台:
	// 启动重建榜单、资产 outbox 重投 / 维护选主 / 唤醒 / 终态清理、历练的后台循环与结果消费组。取值非法就拒启。
	// scene 节点镜像照起:捐献、兑换、活动奖励提交后的同步投递要靠它定位 scene。
	releaseTrack, trackErr := releasetrack.FromEnv()
	logx.Must(trackErr)
	globalBackground := releaseTrack.RunsGlobalBackgroundWork()

	runtime, root, relay, err := serverbase.LoadPublicationRuntime(*maintenancePlan, *maintenanceDir, *maintenanceSHA)
	if err != nil {
		panic(err)
	}
	writer, err := authoritysql.LoadWriterConfig(os.Getenv)
	if err != nil {
		panic(err)
	}
	svcCtx := svc.NewServiceContextWithAdmission(config.AppConfig, writer, root, relay)

	// 主生命周期接管后，只有真实 join 成功才释放外层依赖。
	ownerReady, shutdownComplete := false, false
	defer func() {
		if !ownerReady {
			svcCtx.Stop()
		}
	}()

	// 帮会规则表 / 等级表自洽校验(设计 docs/design/guild-phase2/02-management.md §3.3):
	// 缺行或数值越界一律拒启,**不降级成警告**。
	//
	// 理由:成员上限、长老上限、申请上限全部是"用时现查配表",查不到时这些判据会静默取到 0,
	// 表现成"谁都进不去 / 长老名额无限",而不是一条报错 —— 带着错配表活着比崩掉危险得多。
	// 位置:NewServiceContext 刚 LoadTables,所以校验只能在它之后;又放在建表与节点注册之前,
	// 配置不对的实例连 etcd 都不该注册进去,免得流量先被路由过来再出问题。
	if err := logic.ValidateGuildTables(); err != nil {
		logx.Must(fmt.Errorf("guild config tables invalid: %w", err))
	}
	// 帮会经济(B5b)配表:GuildDonate / GuildShop / 物品堆叠,以及 GuildRule 的资产列
	// (asset_op_deadline_seconds、asset_op_retry_base_ms)。同样拒启不降级:截止时长查成 0 = 捐献永不中止,
	// 退避基数查成 0 = 重投循环构造失败。它内部会先重跑 validateGuildTables,与上一条重复无害。
	if err := logic.ValidateEconomyTables(); err != nil {
		logx.Must(fmt.Errorf("guild economy tables invalid: %w", err))
	}
	// 帮会活动(B6a)配表:GuildActivity 全表 + GuildRule 的三列活动参数(06-activities.md §6.2.4、90 X-16)。
	// 同样拒启不降级:同类型两行档期重叠 = 帮会资金发两次;奖励物品不在 Item 表 = scene 永久拒收而帮贡已经发出。
	// 这类错误在运行期只会静默发生、且不可逆。
	if err := activity.ValidateTables(); err != nil {
		logx.Must(fmt.Errorf("guild activity tables invalid: %w", err))
	}
	if err := war.ValidateTables(); err != nil {
		logx.Must(fmt.Errorf("guild war tables invalid: %w", err))
	}
	svcCtx.TableBundle.SetPrepareHook(validateGuildTableSet)
	svcCtx.TableBundle.Start()

	// 表结构不对的实例不能对外服务,也不能注册进 etcd:只读核对放在节点注册之前(常驻进程不建表)。
	// 整体限时:Plan 只读、不写台账,中途取消没有副作用;库或网络卡住时报错退出交给编排重启,不在注册之前无限挂住。
	schemaCtx, schemaCancel := context.WithTimeout(context.Background(), startupSchemaCheckTimeout)
	schemaErr := ensureSchema(schemaCtx, svcCtx.DB, config.AppConfig, schemamigrate.Plan)
	schemaCancel()
	if schemaErr != nil {
		logx.Must(schemaErr)
	}

	// Initialize data repo with singleflight + cache-aside
	repo := data.NewGuildRepo(svcCtx.ControlRedis, svcCtx.DB, config.AppConfig.Cache.DefaultTTL)
	if err := repo.BindPublication(relay); err != nil {
		panic(err)
	}
	// 合服映射(docs/design/player-data-tidb-scaling-plan.md §7.1):同区比较、按区查询、公会榜都按它解析。
	// guild 没有全局库连接,从 data_service 取,读不到拒绝启动。放在榜单重建之前:重建要按它算最终区。
	mergedZones, err := svc.LoadMergedZones(context.Background(), svcCtx.DataServiceClient)
	if err != nil {
		logx.Must(fmt.Errorf("guild merged zones: %w", err))
	}
	repo.BindMergedZones(mergedZones)
	mergedZones.Start()
	defer mergedZones.Stop()
	// 角色归属锁本库的护栏副本,副本判不了时读目录的权威状态(docs/design/horizontal-scale-logical-db.md §3)。
	fenceStates, err := rolefence.NewDirectoryReader(svcCtx.DataServiceClient, "guild", os.Getenv(rolefence.SecretEnv("guild")))
	if err != nil {
		logx.Must(fmt.Errorf("guild role fence reader: %w", err))
	}
	if err := repo.ConfigureRoleFence(fenceStates, authoritysql.Backend(config.AppConfig.MySQL.Backend)); err != nil {
		logx.Must(err)
	}
	// 角色护栏参与者要等 guildLogic 建好才装配(删角收尾提交后要推送),那时节点已经注册进 etcd;协调者密钥在这里先核一遍,
	// 配置错的实例不注册。
	if err := rolefence.ValidateCoordinatorSecret(os.Getenv(rolefence.CoordinatorSecretEnv)); err != nil {
		logx.Must(fmt.Errorf("guild role fence participant: %w", err))
	}

	// 数据库版本下限(纵深防御,2026-09-21 死锁修复第四轮;判定与理由见 data/server_version.go):
	// 帮会写事务"不成环"的推演只对 TiDB(悲观 + RC)与 MySQL 8.0.29+ 成立 —— 审批通过重插删除标记成员行的 S → X 升级
	// 依赖 InnoDB Bug #11745929 的修复。低于下限、MariaDB 或版本串解析不出一律拒启,不降级成告警:
	// 带着会成环的锁语义上线,出事时只表现为偶发的 1213 与"稍后重试",很难回溯到版本。
	// 版本不对的实例不该注册进 etcd。
	verCtx, verCancel := context.WithTimeout(context.Background(), 5*time.Second)
	dbVersion, verErr := repo.CheckServerVersion(verCtx)
	verCancel()
	if verErr != nil {
		logx.Must(fmt.Errorf("guild database version check: %w", verErr))
	}
	logx.Infof("[guild] Database version %s meets minimum requirement (TiDB or MySQL 8.0.29+)", dbVersion)

	// Register node with etcd
	host, port, err := splitHostPort(config.AppConfig.ListenOn)
	if err != nil {
		logx.Must(fmt.Errorf("parse listen address: %w", err))
	}
	host, err = nodeAdvertiseHost(host)
	if err != nil {
		logx.Must(err)
	}

	// 写进 NodeInfo 的是对外可拨的 IP,不是监听地址:K8s 上 ListenOn 是 0.0.0.0(监听所有网卡),原样写进去路由服拨不通
	// (2026-10-16 补 K8s 清单时发现;本地 127.0.0.1 不受影响)。口径与 trade / chat / client_rpc_router 相同。
	n, err := node.NewNode(nodeType, advertisedHost(host), port)
	if err != nil {
		logx.Must(fmt.Errorf("create node: %w", err))
	}
	defer func() {
		if !ownerReady || shutdownComplete {
			n.Close()
		}
	}()

	n.KeepAlive()
	logx.Infof("Guild node registered: id=%d uuid=%s", n.Info.NodeId, n.Info.NodeUuid)

	// 这个客户端给 killswitch 与场景节点镜像做 watch;WithFailover 让 watch 不会停在坏掉的 etcd 成员上(etcdwatch 包注释)。
	// guild_id 与 op_id 只由发号器发(号段),guild 不申领 snowflake 槽位、不写水位,也没有失槽退出(2026-11-12 删)。
	etcdCli, err := clientv3.New(etcdwatch.WithFailover(clientv3.Config{
		Endpoints:   config.AppConfig.Registry.Etcd.Hosts,
		DialTimeout: config.AppConfig.Registry.Etcd.DialTimeout,
	}))
	if err != nil {
		logx.Must(fmt.Errorf("etcd client: %w", err))
	}
	defer func() {
		if !ownerReady || shutdownComplete {
			etcdCli.Close()
		}
	}()

	// RPC 级热关停(shared/killswitch):线上某个方法把 DB 打爆时,往 etcd 写一个
	// key 就能秒级把它短路掉,不必走一遍构建-发布-滚动更新。
	//
	// 复用上面这个 etcdCli,不另开第三条 —— 连的是同一个集群。
	// Start 非阻塞:客户端为 nil、etcd 连不上、前缀下没有 key,
	// 一律放行(fail-open),因此这里既不需要判错也不需要 logx.Must。
	ksCtx, ksCancel := context.WithCancel(context.Background())
	// ⚠️ 这个 defer 必须写在 `defer etcdCli.Close()` 之后:defer 是后进先出,
	// 先取消 watch 循环,再关 etcd 客户端,否则 watch 会撞上一个已经 Close 的 client。
	defer ksCancel()
	// NodeTypes:认 type/GuildNodeService/ 下的规则;本进程的 uuid 上面注册时已经拿到(docs/design/rpc-kill-switch.md §5)。
	ks := killswitch.New(killswitch.Config{
		Prefix:    config.AppConfig.KillSwitchPrefix,
		NodeTypes: []string{base.ENodeType_name[int32(nodeType)]},
	})
	ks.AddInstance(n.Info.NodeUuid)
	ks.Start(ksCtx, etcdCli)

	// repo 已在建表之后创建。
	// 每次启动按 MySQL 权威快照与版本把各区帮会榜对齐(没有全服榜);失败拒绝启动,避免对外提供不完整榜单。
	// canary 副本不重建:重建扫全表、逐项改全部区的榜,作用于全部玩家的榜单,由 stable 副本承担(发布轨道设计 §2.5)。
	if globalBackground {
		if err := repo.RebuildRanks(context.Background()); err != nil {
			panic(fmt.Errorf("rebuild guild ranks from MySQL: %w", err))
		}
	} else {
		logx.Infof("[guild] release_track=%s: skip startup rank rebuild (stable replicas own it)", releaseTrack)
	}
	onlineResolver := logic.NewOnlineStatusResolver(svcCtx.PlayerRedis)

	// guild_id 只由号段发(svcCtx.GuildIDSegment,IdSegment.Enabled 时已在 NewServiceContext
	// 里接好 data_service),号段失败即建帮失败。
	guildIDs := svc.NewGuildIDMinter(svcCtx.GuildIDSegment)
	if finish, err := root.Enter(); err == nil {
		func() { defer finish(); svcCtx.WarmGuildIDSegment() }()
	}

	// ── 帮会经济:资产通道(B5b,docs/design/guild-phase2/05-economy.md §5.29)──
	// 经济仓储与 outbox Store 无论通道开关都建:升级与两个读接口不经资产通道,关着通道也照常服务;
	// 清理任务也只依赖 Store。
	economyRepo, err := data.NewEconomyRepo(repo)
	if err != nil {
		logx.Must(fmt.Errorf("guild economy repo: %w", err))
	}
	assetStore, err := data.NewGuildAssetStore(repo)
	if err != nil {
		logx.Must(fmt.Errorf("guild asset store: %w", err))
	}
	// TiDB 档的三张热表按玩家哈希分区(data.HashPartitions),重投与清理的候选读只读本副本负责的分区;MySQL 档不分区。
	assetStore.ConfigureHashPartitions(authoritysql.Backend(config.AppConfig.MySQL.Backend) != authoritysql.BackendMySQL)

	// op_id 发号器。号段关着时 svcCtx.AssetOpIDSegment 是 nil *Client:必须让 assetOpIDs 保持
	// **nil 接口**,不能把 nil 指针包进 Minter 或直接赋给接口 —— 那样 logic 里 `OpIDs == nil` 为 false,
	// 每次捐献都会去调一个空客户端。op_id 是 outbox 主键,
	// 号段失败就整体拒绝(kGuildIdGenUnavailable),绝不自造 id。
	var assetOpIDs logic.IDMinter
	if svcCtx.AssetOpIDSegment != nil {
		assetOpIDs = &idsegment.Minter{Name: svc.AssetOpBizTag, Segment: svcCtx.AssetOpIDSegment}
	}

	// 资产通道只在 AssetOp.Enabled 时装配(裁决 D):关着时不建签名器 / 定位件 / 循环,
	// EconomyDeps.Loop 为 nil,捐献与兑换在发号与建行之前就回 kGuildAssetPending。
	// 开着时密钥缺失 / 过短、循环参数非法都在这里拒启(资产路径 fail-closed,不降级)。
	var assetPipe *svc.AssetPipeline
	if config.AppConfig.AssetOp.Enabled {
		// 配置与配表的交叉约束(插行租约 vs 捐献截止、退避基数 vs 封顶):两边各自校验都过、组合起来却会让
		// 同步投递被跳过的捐献未扣款即被中止。只在通道开启时判 —— 关着时不插行也不起循环。
		assetOp := config.AppConfig.AssetOp
		if err := logic.ValidateAssetOpTiming(
			time.Duration(assetOp.LeaseMs)*time.Millisecond,
			time.Duration(assetOp.ReconcileIntervalMs)*time.Millisecond,
			time.Duration(assetOp.MaxBackoffMs)*time.Millisecond,
		); err != nil {
			logx.Must(fmt.Errorf("guild asset op timing invalid: %w", err))
		}
		assetPipe, err = svc.NewAssetPipeline(config.AppConfig.AssetOp, logic.AssetOpRetryBase(),
			svcCtx.PlayerRedis, svcCtx.ControlRedis, assetStore)
		if err != nil {
			logx.Must(fmt.Errorf("guild asset pipeline: %w", err))
		}
		// 已落盘账本(在线 / 离线终结与自动放弃都靠它)必须紧跟建管线、在把 Loop 交给同步投递路径
		// (下面的 EconomyDeps.Loop / ActivityDeps.Loop)与 Start 之前接上 —— Loop.Ledger 是无锁字段。
		// 没配 DataServiceRpc 时随后的 CheckWiring 拒启。
		assetPipe.Loop.Relay = relay
		assetPipe.AttachPersistedLedger(svcCtx.DataServiceClient)
		if err := assetPipe.Loop.CheckWiring(); err != nil {
			logx.Must(fmt.Errorf("guild asset pipeline wiring: %w", err))
		}
		// 日对账 + 自动放弃(落地恢复 §6.2 / §6.3)的选主:锁在 guild 全局 Redis(全体副本共享),只有当选副本跑维护。
		// 同样必须在 Start 之前接上。竞选者标识用节点 uuid(每个进程实例唯一,与历练巡检租约的持有者标识同源)。
		// 自动放弃另需 Loop.Ledger(上一行)。
		assetPipe.AttachMaintenanceLeader(svcCtx.ControlRedis, n.Info.NodeUuid)
		// 重投循环的到期扫描按玩家分片,分给本 zone 注册的 stable guild 副本(缺口清单第 25 条,
		// docs/design/assetop-redelivery-sharding-20261110.md)。同样必须在 Start 之前;身份取上面注册拿到的 zone 与 uuid。
		if err := assetPipe.AttachWorkShards(n.Info.ZoneId, n.Info.NodeUuid); err != nil {
			logx.Must(fmt.Errorf("guild asset redelivery sharding: %w", err))
		}
		if finish, err := relay.Enter(); err == nil {
			func() { defer finish(); svcCtx.WarmAssetOpIDSegment() }()
		}
	} else {
		// go-zero logx 没有 WARN 级;沿用本文件"降级形态打一条 ERROR"的写法(同 DataServiceRpc 未配置)。
		logx.Error("Guild: AssetOp.Enabled=false; asset channel disabled: guild donations / shop exchanges all return kGuildAssetPending, " +
			"upgrades and read APIs remain available (08-save-owner-fence.md section 8.3 gates must pass before enabling in shared / staging environments)")
	}
	economy := logic.EconomyDeps{
		Repo:       economyRepo,
		OpIDs:      assetOpIDs,
		Now:        time.Now,
		SyncBudget: economySyncBudget,
		// 插行租约与重投循环同一个值(裁决 G):通道关着时这里是 0,logic 取自己的默认值,但那时也不会插行。
		Lease: time.Duration(config.AppConfig.AssetOp.LeaseMs) * time.Millisecond,
	}
	if assetPipe != nil {
		economy.Loop = assetPipe.Loop
	}

	// ── 帮会活动(B6a:元宵灯会 / 中秋团圆,docs/design/guild-phase2/06-activities.md §6.6)──
	// **无条件装配,不设配置开关**:活动开不开由配表决定(GuildActivity.enabled 与档期),关着时写 RPC 回
	// kGuildActivityNotOpen、视图显示 DISABLED,客户端看到的是一句明确的提示。依赖经 WithActivities 写进
	// GuildLogic.activities 字段(90 Y-02,不是包级状态)。反过来不装配,五个 RPC 虽也回 kGuildActivityNotOpen
	// (logic.activitiesNotWiredTip),但那是"装配被改坏"的兜底:每次打 ERROR、活动页整页拿不到、故障指标看不见 ——
	// 它不是开关,"关活动"只许改表(紧急止血另有 killswitch)。
	// 物品奖励与经济共用同一条资产通道:同一个 Loop(AssetOp.Enabled=false 时为 nil → 带物品的活动在发号前
	// 回 kGuildAssetPending,不带物品的灯会照常)、同一个 op_id 发号器、同一个插行租约。
	activityRepo, err := data.NewActivityRepo(repo)
	if err != nil {
		logx.Must(fmt.Errorf("guild activity repo: %w", err))
	}
	// ── 同道历练(B6b,06-activities.md §6.22–§6.33)──
	// 邀请SQL权威无条件装配：历练此刻开不开,只由下面的
	// trialMatch 是不是 nil 决定;而结算、巡检器、待入队循环在历练关着时也要跑(关之前留下的在途对局与待入队物品
	// 仍要处理完),它们需要这个仓储。
	//   - 邀请/同意/占位使用本库角色副本行锁，Redis只保留巡检租约，清空不会丢失原件；
	//   - 占用和结果记录都经 match 内部服务(docs/design/horizontal-scale-logical-db.md §4)。没配 MatchRpc 时没有这两样:
	//     历练关着,在途对局的结算只靠 Kafka 结果事件;
	//   - 战斗锁在玩家域(PlayerRedis):它必须与 scene 写 battle:lock:{id} 的是同一个存储域。
	// guild 调 MatchInternal 只有这一把密钥:开局、取消、占用、终局读。
	matchSecret := os.Getenv("MMORPG_MATCH_INTERNAL_SECRET_GUILD")
	matchConfigured := svcCtx.MatchInternal != nil
	var trialResults logic.TrialResultSource
	if matchConfigured {
		occupancy, err := data.NewMatchOccupancyClient(svcCtx.MatchInternal, matchSecret)
		if err != nil {
			logx.Must(fmt.Errorf("guild trial occupancy client: %w", err))
		}
		repo.BindTrialOccupancy(occupancy)
		records, err := data.NewTrialResultRecords(svcCtx.MatchInternal, matchSecret)
		if err != nil {
			logx.Must(fmt.Errorf("guild trial result records: %w", err))
		}
		trialResults = records
	}
	trialLobby, err := data.NewSQLTrialLobbyRepo(svcCtx.ControlRedis, repo, guildIDs.Mint)
	if err != nil {
		logx.Must(fmt.Errorf("guild trial lobby repo: %w", err))
	}
	// **没有结算就不许开战**:结果消费跑不起来(没显式开 Activity.TrialResult.Enabled,或没配 Kafka.Brokers)时,
	// 把 Match 留成 nil 接口 → 视图显示未开放、两个历练写 RPC 回 kGuildActivityNotOpen。否则玩家打完一局,
	// 帮贡、资金、物品都无人发放。
	// 注意 nil 接口的坑(同上面的 assetOpIDs):svcCtx.MatchInternal 本身是接口类型,没配 MatchRpc 时
	// 是 nil 接口;这里显式判过再赋值,trialMatch 要么是可用的客户端、要么是 nil 接口,不会出现"装着 nil 指针的非 nil 接口"。
	trialResultActive := config.AppConfig.TrialResultActive()
	var trialMatch logic.TrialBattleStarter
	if trialResultActive && matchConfigured {
		trialMatch, err = logic.NewSignedTrialStarter(svcCtx.MatchInternal, matchSecret)
		if err != nil {
			logx.Must(errors.New("trial battle start signing dependency not ready"))
		}
	}
	var trialCancellation logic.TrialCancellation
	if matchConfigured {
		trialCancellation, err = logic.NewTrialCancellation(svcCtx.MatchInternal, matchSecret)
		if err != nil {
			logx.Must(errors.New("trial original-request cancellation signing dependency not ready"))
		}
	}
	activities := logic.ActivityDeps{
		Repo:         activityRepo,
		Loop:         economy.Loop,
		OpIDs:        assetOpIDs,
		Now:          time.Now,
		SyncBudget:   economySyncBudget,
		Lease:        economy.Lease,
		Lobby:        trialLobby,
		Match:        trialMatch,
		Cancellation: trialCancellation,
		Results:      trialResults,
		BattleLocks:  svcCtx.PlayerRedis,
		// 没配 MatchRpc 时 Timeout 是 0,logic 取自己的默认值(1500ms),但那时也不会调 match。
		MatchBudget: time.Duration(config.AppConfig.MatchRpc.Timeout) * time.Millisecond,
	}
	logx.Infof("[guild] Guild activities wired (Lantern Festival / Mid-Autumn Reunion / Guild Trial): item_reward_channel=%t trial_enabled=%t (MatchRpc_configured=%t result_consumer=%t)",
		activities.Loop != nil, trialMatch != nil, matchConfigured, trialResultActive)
	logTrialClosedReason(config.AppConfig, matchConfigured)

	// 帮会按 zone 隔离:客户端请求的 zone 取 data_service 的玩家归属映射(logic/home_zone.go)。
	// 成员 / 帮主展示名走同一个 data_service 客户端(logic/player_name_resolver.go,B3b)。两者语义不同 ——
	// 归属区查不到要拒绝请求(fail-closed),名字取不到只是少显示几个字(fail-open)。
	// 走到这里 DataServiceClient 一定不是 nil:上面读合服映射时没有客户端已经拒绝启动。
	homeZones := logic.NewDataServiceHomeZone(svcCtx.DataServiceClient, logic.DefaultHomeZoneLookupTimeout)
	playerNames := logic.NewDataServicePlayerNames(svcCtx.DataServiceClient, logic.DefaultPlayerNameLookupTimeout)
	// 推送出口与"申请推送冷却"在这里一次装配(设计 §13.7 / §10.1)。
	//
	// NewGuildNotifier 自己判 nil:没配 Kafka(Brokers 为空 → KafkaWriter 为 nil)时它退回
	// NoopNotifier,所以这里不必再包一层 if:这里拿到的已经是接口值,没有"具体类型的 nil 指针装进接口后 != nil"这个坑。
	//
	// TryMarkApplyPush 是 Redis SetNX 冷却键,挡的是"申请 → 撤回 → 申请"对审批人的刷屏;
	// 不注入 = 总是放行,只有单测才会走那条默认。
	//
	// WithPlayerNames 收到 nil 接口时什么都不做(90-consistency.md Y-02:依赖只经函数式 Option 一次装配)。
	//
	// WithSyncBumper:落地恢复摘要(docs/design/landing-recovery-sync-digest.md §3)。guild 的所有 bump 点(含资产终结的
	// OnAssetFinalized)都经 logic 的 syncBumper 发出,**不接这一项,guild 四个域的 bump 全不生效**(静默退化为 Noop)。
	// svcCtx.PlayerSyncBumper 由 NewServiceContext 无条件建好(玩家域的专用小池客户端 newPlayerSyncRedis,没建玩家域集群时回落到核心库),
	// NewGuildSyncBumper 自己判 nil。
	// 配额不能挤占正常仓储池；go-redis 必须启用 context 截止及短套接字/取连接预算。
	// 与 svcCtx.ControlRedis 同一份控制集群配置,单独一个小池(clusterredis:每节点 PoolSize = MaxActiveConns,不重发、
	// 认 ctx 截止时间);拨号 / 读写 / 取连接都按配额预算封顶。
	quotaRedisConf := config.AppConfig.EffectiveControlRedis()
	quotaRedisConf.PoolSizePerNode = logic.ApplicationQuotaRedisPoolSize
	quotaBudgetMs := int(logic.ApplicationQuotaBudget / time.Millisecond)
	quotaRedisConf.DialTimeoutMs, quotaRedisConf.ReadTimeoutMs = quotaBudgetMs, quotaBudgetMs
	quotaRedisConf.WriteTimeoutMs, quotaRedisConf.PoolTimeoutMs = quotaBudgetMs, quotaBudgetMs
	quotaRedisConf.DisableContextTimeout = false
	quotaRedis, err := clusterredis.New(quotaRedisConf, clusterredis.ControlClusterKeys)
	if err != nil {
		logx.Must(fmt.Errorf("application quota Redis: %w", err))
	}
	defer func() {
		if !ownerReady || shutdownComplete {
			quotaRedis.Close()
		}
	}()
	applicationQuota, err := logic.NewApplicationQuota(quotaRedis, config.AppConfig.ApplicationQuotaPerMinute)
	if err != nil {
		logx.Must(err)
	}
	// 内容安全:帮会名与公告送检(logic/content_check.go)。没配目标(又不是本机的 Optional)、或客户端建不起来,起服即失败;
	// 没配目标且不要求时得到一个一律放行的客户端并打一行警告(只允许本机)。拨号是 NonBlock,内容安全晚起不挡 guild 启动。
	contentGuard, err := contentguard.New("guild", config.AppConfig.ContentGuard)
	if err != nil {
		logx.Must(fmt.Errorf("content guard client: %w", err))
	}
	warRepo, err := data.NewWarRepo(repo)
	if err != nil {
		logx.Must(fmt.Errorf("guild war repo: %w", err))
	}
	var warMatch logic.WarBattleStarter
	if trialResultActive && matchConfigured {
		warMatch, err = logic.NewSignedWarStarter(svcCtx.MatchInternal, matchSecret)
		if err != nil {
			logx.Must(errors.New("guild war battle start signing dependency not ready"))
		}
	}
	warDeps := logic.WarDeps{
		Repo:         warRepo,
		Loop:         economy.Loop,
		OpIDs:        assetOpIDs,
		BountyIDs:    guildIDs,
		Match:        warMatch,
		PlayerRedis:  svcCtx.PlayerRedis,
		ControlRedis: svcCtx.ControlRedis,
		Now:          time.Now,
		SyncBudget:   economySyncBudget,
		Lease:        economy.Lease,
		MatchBudget:  time.Duration(config.AppConfig.MatchRpc.Timeout) * time.Millisecond,
	}
	// 守旗阵登记向玩家所在的 scene 抓拍本人养成,复用资产通道的 scene 定位件(同一份 etcd 节点镜像)。
	// 资产通道关着时没有定位件,Garrison 留成 nil 接口,登记回 kGuildWarServiceBusy;攻旗照常能打(读已登记的快照或打灵脉守卫)。
	if assetPipe != nil {
		warDeps.Garrison = svc.GarrisonSnapshots{Locator: assetPipe.SceneLocator()}
	}
	guildLogic := logic.NewGuildLogic(repo, guildIDs, onlineResolver, homeZones,
		logic.WithApplicationQuota(applicationQuota),
		logic.WithNotifier(logic.NewGuildNotifier(svcCtx.KafkaWriter, svcCtx.GateCommandBuilder, svcCtx.PlayerRedis, relay)),
		logic.WithApplyPushGate(repo.TryMarkApplyPush),
		logic.WithPlayerNames(playerNames),
		logic.WithContentGuard(contentGuard),
		logic.WithEconomy(economy),
		logic.WithActivities(activities),
		logic.WithWar(warDeps),
		logic.WithSyncBumper(logic.NewGuildSyncBumper(svcCtx.PlayerSyncBumper, relay)))

	// 终结推送回调。必须在重投循环与 gRPC server 启动**之前**赋值:此后只读,不需要同步。
	// 晚于它们赋值 = 启动初期被循环终结的行不推送,且与读它的 worker 构成数据竞争。
	assetStore.OnFinalized = guildLogic.OnAssetFinalized

	// data_service 过户、删角之前先冻结本库副本并核挂起全集;删角之后清本库这名玩家的个人数据。
	// 清理要在提交之后推送、bump 摘要(帮主让位、成员离帮),所以接在 guildLogic 之后装配。
	roleFence, err := rolefence.NewParticipantServer(svcCtx.DB, data.RoleFencePending, guildLogic.RoleFencePurge, os.Getenv(rolefence.CoordinatorSecretEnv))
	if err != nil {
		logx.Must(fmt.Errorf("guild role fence participant: %w", err))
	}

	// Start gRPC server
	serverRegistered := make(chan struct{})
	s := zrpc.MustNewServer(config.AppConfig.RpcServerConf, func(grpcServer *grpc.Server) {
		defer close(serverRegistered)
		pb.RegisterGuildServiceServer(grpcServer, server.NewGuildServer(guildLogic))
		// 帮会内部服务(B5d-2a,docs/design/guild-phase2/07-rollback-fail-closed.md §7.4.4):data_service 回档前检查用的只读 RPC。
		// GuildInternal 不标客户端协议,不在生成的客户端方法集合里,客户端来源由入口准入一律 PermissionDenied。
		// assetStore 在上面无条件建好(logx.Must 兜底),与通道开关无关:回档检查读的是历史终态行,通道关着也要答得出来。
		// 保留期是"可证明窗口"的下界,用 svc.RollbackProofRetention 取:配了值时与清理用的换算相同;
		// AssetOp 整段缺失(通道关闭的合法形态,字段是 0)时回落到默认值 —— 原样传 0 会让这个 RPC 恒回 Unavailable,
		// data_service 的所有回档被拒且放行无效,上一行说的"通道关着也要答得出来"就不成立了。
		pb.RegisterGuildInternalServer(grpcServer, server.NewGuildInternalServer(assetStore,
			svc.RollbackProofRetention(config.AppConfig.AssetOp), time.Now))
		rfpb.RegisterRoleFenceParticipantServer(grpcServer, roleFence)
		if config.AppConfig.Mode == service.DevMode || config.AppConfig.Mode == service.TestMode {
			reflection.Register(grpcServer)
		}
	})
	// 必须在 MustNewServer 之后:go-zero 指标的全局开关由它内部的 SetUp → StartAgent 打开,之前写的样本会被丢弃
	// (理由与告警口径见 server.PrimeGuildInternalMetrics)。
	s.AddOptions(grpckeepalive.ServerOption(0, 0))
	server.PrimeGuildInternalMetrics()
	svc.PrimeMergedZoneMetrics()
	// 连接池指标 mmorpg_sql_pool_*{sql_client="guild",pool="primary"}:只有帮会库这一个池,抓取时现取 DBStats。
	// 走 client_golang 默认注册表,由 go-zero 的 prometheus agent 一并暴露;不放进 NewServiceContext(单测会多次构造)。
	sqlpoolstats.Register("guild", []string{sqlpoolstats.PrimaryPool}, sqlpoolstats.Single(sqlpoolstats.PrimaryPool, svcCtx.DB))
	gateIdentity, authErr := callerauth.GateInterceptor(os.Getenv)
	if authErr != nil {
		panic(authErr)
	}
	onlineEntry, entryErr := roleidentity.EntryInterceptor(clientrpc.Callable, guildAnonymousReads...)
	if entryErr != nil {
		panic(entryErr)
	}
	// 原角色归属预检(docs/design/gate-online-identity.md §9.3):与 match、trade 共用拦截器 roleidentity.OwnershipInterceptor
	// 和判据 rolefence.Guard.VerifyOwner(只判归属,冻结不拦)。读接口靠它核归属;写仍在提交点持锁复核,冻结的角色写不进去。
	ownership, ownershipErr := roleidentity.OwnershipInterceptor(repo.CheckOriginalRole, guildOwnerRejected)
	if ownershipErr != nil {
		panic(ownershipErr)
	}
	s.AddUnaryInterceptors(serverbase.RootAdmission(root), gateIdentity)
	s.AddUnaryInterceptors(buildUnaryInterceptors(ks, config.AppConfig.RequestBudget(), onlineEntry, ownership)...)
	defer s.Stop()

	// 资产通道后台 goroutine(guild.scene_node_watch / guild.asset_op_reconcile / guild.asset_op_cleanup,
	// 以及落地恢复的 guild.asset_op_maintenance(选主后的日对账 + 自动放弃)与 assetopwake 的唤醒订阅)。
	//
	// ⚠️ 它们的 stop 必须写在 `defer s.Stop()` 之后:defer 后进先出,进程退出时它们**最先**执行,
	// 从而早于 ksCancel、etcdCli.Close、n.Close 与 svcCtx.Stop(关 MySQL / Redis)。
	// 此时 s.Start 已经返回(gRPC 在途请求已排空),不会再有同步投递用到 Loop。
	// 反过来的后果:循环落库那一步用 WithoutCancel + 700ms,取消拦不住,DB 先关就写不回终局,
	// 行留在 PENDING、下一轮再投一次;watcher 撞上已 Close 的 etcd 客户端同理。
	// 两个 stop 都会**等** goroutine 真正退出才返回;写在 s.Stop 之前执行还让它们的停机日志不被 logx.Close 吞掉。
	if assetPipe != nil {
		// canary 副本只起 scene 节点镜像(globalBackground=false,见 AssetPipeline.Start)。
		assetPipe.Start(context.Background(), etcdCli, globalBackground)
		defer assetPipe.Stop()
	}
	// 终态清理是全局作用域的后台,canary 副本不起(发布轨道设计 §2.5)。
	// 资产通道开着时按玩家分片,与重投循环共用一份成员表(缺口清单第 25 条第二批);通道关着时没有成员表,清全部行。
	if config.AppConfig.AssetOp.CleanupEnabled && globalBackground {
		cleanupConf := svc.CleanupConfFrom(config.AppConfig.AssetOp)
		cleanupConf.Owns = assetPipe.CleanupOwner()
		stopCleanup := startAssetOpCleanup(assetStore, cleanupConf, root)
		if err := svcCtx.BindSourceStop(func(ctx context.Context) error {
			done := make(chan struct{})
			go func() { stopCleanup(); close(done) }()
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}); err != nil {
			panic(err)
		}
		defer stopCleanup()
	}

	// 同道历练的后台(B6b,06-activities.md §6.28 / §6.32 / §6.33):待入队物品循环、巡检器、对局结果消费者。
	//
	// 位置约束有三条,都与上面的资产通道同理:
	//   1. 在 MustNewServer 之后启动:它们一跑就写指标(guild_trial_*),go-zero 指标开关打开之前写的样本会被丢弃;
	//   2. 在 assetStore.OnFinalized 赋值与 assetPipe.Start 之后启动:结算提交后会同步投递物品指令(Loop.ProcessOne),
	//      指令终结时要读那个回调;
	//   3. 它们的 stop 写在 assetPipe.Stop 的 defer **之后**(后进先出 → 先于它执行):结算的同步投递用的就是那条 Loop,
	//      使用者要先停;又都早于 svcCtx.Stop(关 MySQL / Redis)。每个 stop 都会等 goroutine 真正退出才返回 ——
	//      正在进行的结算事务随 ctx 取消回滚,那条消息的位点没有提交,重启后重放,由幂等闸门兜住。
	//
	// 后台两个循环在 stable 副本上**无条件跑**(不看历练此刻开没开,理由见上面的活动依赖装配)。它们没有外部开关,
	// 起不来只可能是装配错误,所以拒启。canary 副本不起(发布轨道设计 §2.5):合服榜折叠、大厅过期、开局恢复、
	// 待入队物品转指令和巡检结算都作用于全部玩家,由 stable 承担;canary 会话开的局同样由它们推进。
	stopTrialBackground := func() {}
	if globalBackground {
		var err error
		stopTrialBackground, err = guildLogic.StartTrialBackground(logic.TrialBackgroundConf{
			RelayAdmission: relay,
			OwedInterval:   config.AppConfig.Activity.OwedLoopInterval(),
			SweepInterval:  config.AppConfig.Activity.TrialSweepInterval(),
			ResultOverdue:  config.AppConfig.Activity.TrialResultOverdue(),
			Abandon:        config.AppConfig.Activity.TrialAbandon(),
			// 巡检租约的持有者标识:节点 uuid 每个进程实例唯一,排障时看 guild:trial:sweep:lease 的值就知道是谁在扫。
			Owner: n.Info.NodeUuid,
		})
		if err != nil {
			logx.Must(fmt.Errorf("guild trial background loops: %w", err))
		}
		defer stopTrialBackground()
	} else {
		logx.Infof("[guild] release_track=%s: trial background loops and result consumer disabled (canary serves client RPCs only)", releaseTrack)
	}

	// 结果消费者只看"结果消费是否打开"(TrialResultActive),**不看 MatchRpc 配没配**:运维删掉 MatchRpc 来关历练时,
	// 关之前已经开打的对局仍要结算。全局模式已在注册前严格核验topic；
	// 仅显式本地旧MySQL模式保留首次连接失败后后台每30s恢复的兼容行为。
	// 消费组 guild-trial 是全局作用域,canary 副本不加入(发布轨道设计 §2.5)。
	stopTrialResults := func() {}
	if trialResultActive && globalBackground {
		var err error
		stopTrialResults, err = startTrialResultConsumerWithOwner(config.AppConfig, guildLogic, relay, svcCtx.BindConsumerOwner)
		if err != nil {
			logx.Must(fmt.Errorf("guild trial result consumer: %w", err))
		}
		defer stopTrialResults()
	}

	if err := svcCtx.BindRelayOwners(repo, func(closeCtx context.Context) error {
		done := make(chan struct{})
		go func() { stopTrialBackground(); stopTrialResults(); close(done) }()
		select {
		case <-done:
		case <-closeCtx.Done():
			return closeCtx.Err()
		}
		return assetPipe.StopAndReport(closeCtx)
	}); err != nil {
		panic(err)
	}

	logx.Infof("Starting Guild RPC server at %s...", config.AppConfig.ListenOn)
	controlCtx, cancelControl := context.WithCancel(context.Background())
	controlDone := make(chan struct{})
	go func() {
		defer close(controlDone)
		if err := serverbase.DriveDrainRuntime(controlCtx, runtime, *maintenanceControlDir, root, relay, svcCtx.BindDrainRuntime, svcCtx.CloseSource, svcCtx.StopAndReport, func(prepareCtx context.Context) (*serverbase.PreparedPublication, error) {
			select {
			case <-serverRegistered:
			case <-prepareCtx.Done():
				return nil, prepareCtx.Err()
			}
			probeHost, probePort, err := splitHostPort(config.AppConfig.ListenOn)
			if err != nil {
				return nil, err
			}
			if probeHost == "" || probeHost == "0.0.0.0" || probeHost == "::" {
				probeHost = "127.0.0.1"
			}
			address := net.JoinHostPort(probeHost, strconv.FormatUint(uint64(probePort), 10))
			ticker := time.NewTicker(50 * time.Millisecond)
			defer ticker.Stop()
			for {
				connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(prepareCtx, "tcp", address)
				if err == nil {
					if err = connection.Close(); err != nil {
						return nil, err
					}
					break
				}
				select {
				case <-prepareCtx.Done():
					return nil, prepareCtx.Err()
				case <-ticker.C:
				}
			}
			if root.Pending() != 0 {
				return nil, drainproof.ErrHold
			}
			// canary 副本不加入结果消费组(上面 globalBackground 一段),没有 ConsumerOwner 可等,按无消费者发布。
			if trialResultActive && globalBackground {
				owner := svcCtx.ConsumerOwner
				if owner == nil {
					return nil, drainproof.ErrHold
				}
				bound := svcCtx.DrainRuntime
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
			return &serverbase.PreparedPublication{NoConsumers: true}, nil
		}); err != nil && controlCtx.Err() == nil {
			logx.Errorf("guild drain HOLD: %v", err)
		}
	}()
	defer func() {
		root.CloseAdmission()
		cancelControl()
		<-controlDone
		closeCtx, cancelClose := context.WithTimeout(context.Background(), time.Minute)
		defer cancelClose()
		if err := svcCtx.StopAndReport(closeCtx); err != nil {
			logx.Errorf("guild exit keeps resources; drain HOLD: %v", err)
			return
		}
		shutdownComplete = true
	}()
	ownerReady = true
	// 「STARTED SUCCESSFULLY」是 tools/scripts/go_services.ps1 判定就绪的关键字，不要改。
	fmt.Println("\n=============================================================")
	fmt.Println("  GUILD SERVICE STARTED SUCCESSFULLY")
	fmt.Println("=============================================================")
	s.Start()
}

// startAssetOpCleanup 起终态资产指令 / 过期计数行的清理 goroutine(guild.asset_op_cleanup,§5.22),
// 返回的 stop 取消它并**等它退出**:清理语句跑在 MySQL 上,必须在 svcCtx.Stop 关库之前停下。
// 与资产通道开关独立:通道关着时历史终态行照样要清。
func startAssetOpCleanup(store *data.GuildAssetStore, c data.CleanupConf, admissions ...*drainproof.Session) (stop func()) {
	var root *drainproof.Session
	if len(admissions) == 1 {
		root = admissions[0]
	}
	if len(admissions) > 1 {
		panic("cleanup SOURCE bound more than once")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	safego.Go("guild.asset_op_cleanup", func() {
		// close 放在 defer 里:safego 兜住 panic 时它照样执行,stop 不会永远等下去。
		defer close(done)
		if root == nil {
			store.RunCleanup(ctx, c)
			return
		}
		if c.Interval <= 0 {
			root.Hold()
			return
		}
		// 活性(data.CleanupLive;缺口清单第 25 条第五批,docs/design/assetop-redelivery-sharding-20261110.md §14.8):起来时写一次;
		// 每一轮正常返回(成败都算)就写这一刻,panic 的一轮不写、循环接着跑;ctx 结束、有意停止时删掉序列。
		data.CleanupLive.Mark(time.Now())
		timer := time.NewTimer(time.Duration(rand.Int64N(int64(c.Interval))))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				data.CleanupLive.Stop()
				return
			case <-timer.C:
			}
			// 定时器与取消同时就绪时 select 可能选到定时器:已经要停了就不再开新的一轮。
			if ctx.Err() != nil {
				data.CleanupLive.Stop()
				return
			}
			data.CleanupLive.Round(data.CleanupPoint, func() {
				finish, err := root.Enter()
				if err != nil {
					return
				}
				defer finish()
				defer func() {
					if recovered := recover(); recovered != nil {
						root.Hold()
						panic(recovered)
					}
				}()
				work, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
				defer cancel()
				if err := store.CleanupOnce(work, time.Now(), c); err != nil {
					// 闸门冻结是确定没写,下一轮接着清,不算结局未知。
					if !authoritysql.IsWriterFrozen(err) {
						root.Hold()
					}
					logx.Errorf("guild cleanup failed: %v", err)
				}
			})
			timer.Reset(c.Interval)
		}
	})
	logx.Infof("[guild] Asset cleanup started: goroutine guild.asset_op_cleanup interval=%v terminal_retention=%v counter_retention=%v sharded_by_player=%t",
		c.Interval, c.TerminalRetention, c.CounterRetention, c.Owns != nil)
	return func() {
		cancel()
		<-done
	}
}

// trialResultsPoint 是历练结果消费 goroutine 的 safego 点位名(safego_panic_total 的 label,必须是常量)。
const trialResultsPoint = "guild.kafka.trial_results"

// startTrialResultConsumer 起历练对局结果的消费 goroutine(guild.kafka.trial_results;06-activities.md §6.28):
// Kafka topic match-results、消费组 guild-trial,只把帮会同道历练的结果交给 SettleTrialResult。
// 返回的 stop 取消它并**等它退出**(契约同 startAssetOpCleanup):结算跑在 MySQL / Redis 上,必须在关库之前停下。
//
// 返回 error 只可能是参数非法(config.Validate 与 TrialResultActive 已经挡过一遍,走到这里是装配错误)。
// **Kafka 连不上不在此列**:消费者自己在后台每 30s 重试确保 topic,真正连上时才打
// "[GuildTrial] Trial result consumer started topic=… group=…"那一行(部署验收看的就是它)。
//
// 接线只有两处:
//   - 结算入口:消费者只关心"提交位点还是退避重调",所以丢掉 SettleTrialResult 的去向、只留 error。
//     幂等闸门、毒消息标记都在 SettleTrialResult 里,这里不重复;
//   - 两个计数出口:指标在 logic 包注册,消费者(internal/kafka)不 import logic,经回调计数。
func startTrialResultConsumer(c config.Config, guildLogic *logic.GuildLogic, admissions ...*drainproof.Session) (stop func(), err error) {
	if len(admissions) > 1 {
		return nil, drainproof.ErrHold
	}
	var relay *drainproof.Session
	if len(admissions) == 1 {
		relay = admissions[0]
	}
	return startTrialResultConsumerWithOwner(c, guildLogic, relay, nil)
}

func startTrialResultConsumerWithOwner(c config.Config, guildLogic *logic.GuildLogic, relay *drainproof.Session, bind func(*kafkautil.BoundConsumerGroup) error) (stop func(), err error) {
	consumerConfig := trialConsumerConfigFrom(c)
	consumerConfig.RelayAdmission = relay
	resultConf := c.Activity.TrialResult
	consumer, err := guildkafka.NewTrialResultConsumer(consumerConfig, func(ctx context.Context, ev *kafkapb.BattleResultEvent) error {
		// 太旧的结果不再入账:它的去重行可能已经按保留期清掉了,分不清是不是重复的一份(data/settled_retention.go)。
		if data.ResultPastReplayWindow(ev.GetFinishedAtMs(), uint64(time.Now().UnixMilli())) {
			logx.Errorf("[GuildTrial] result of battle %d dropped: it finished at %d ms, more than %v ago, and its settlement record may already be purged",
				ev.GetBattleId(), ev.GetFinishedAtMs(), data.ResultReplayWindow)
			return nil
		}
		if ev.GetMatchMode() == uint32(matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL) {
			return guildLogic.RecordJianghuDuelResult(ctx, ev)
		}
		if ev.GetActivityContext().GetKind() == battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_GUILD_WAR {
			return guildLogic.SettleGuildWarResult(ctx, ev)
		}
		_, err := guildLogic.SettleTrialResult(ctx, ev)
		return err
	}, guildkafka.TrialResultCounters{
		DecodeError:  logic.CountTrialResultDecodeError,
		HandlerRetry: logic.CountTrialResultHandlerRetry,
		// 消费组 guild-trial 的 lag 探针(告警 deploy/k8s/guild-trial-result-consumer-alerts.yaml);生产路径才起。
		LagObserver: logic.TrialResultLagObserver(),
	})
	if err != nil {
		return nil, err
	}
	if bind != nil {
		if err = bind(consumer.Owner()); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	safego.Go(trialResultsPoint, func() {
		// close 放在 defer 里:safego 兜住 panic 时它照样执行,stop 不会永远等下去。
		defer close(done)
		consumer.Run(ctx)
	})
	logx.Infof("[guild] Trial result consumption scheduled: goroutine %s topic=%s group=%s partitions=%d (a separate startup log follows Kafka connection)",
		trialResultsPoint, resultConf.Topic, resultConf.GroupID, resultConf.Partitions)
	return func() {
		cancel()
		<-done
	}, nil
}

func trialConsumerConfigFrom(c config.Config) guildkafka.TrialResultConsumerConfig {
	return guildkafka.TrialResultConsumerConfig{
		Brokers: c.Kafka.Brokers, Topic: c.Activity.TrialResult.Topic,
		GroupID: c.Activity.TrialResult.GroupID, Partitions: c.Activity.TrialResult.Partitions,
		RequireDurability: c.TrialResultRequiresDurability(),
	}
}

func ensureTrialResultTopic(c config.Config, ensure func([]string, []kafkautil.TopicSpec) error) error {
	if !c.TrialResultRequiresDurability() || !c.TrialResultActive() {
		return nil
	}
	cfg := trialConsumerConfigFrom(c)
	// 结果 topic 与本组死信 topic(guild-trial-dlq)同一套耐久契约,注册前一起核。
	return ensure(cfg.Brokers, cfg.TopicSpecs())
}

// logTrialClosedReason 在同道历练因为**配置**而关闭时打一行原因(开着时什么都不打)。
// 历练的三个开关分散在三段配置里(MatchRpc、Activity.TrialResult.Enabled、Kafka.Brokers),任何一个没配,
// 玩家看到的都只是一句"活动未开放";这一行让运维不必对着 yaml 猜是哪一个。
// 灯会 / 团圆不受这三个开关影响。配表层面的关闭(GuildActivity.enabled、档期)不归这里管。
func logTrialClosedReason(c config.Config, matchConfigured bool) {
	resultActive := c.TrialResultActive()
	switch {
	case c.Activity.TrialResult.Enabled && !resultActive:
		// 06 §6.22:Enabled 而没有 Brokers 不拒启(本地不起 Kafka 是正常形态),但必须出声。
		// go-zero logx 没有 WARN 级,沿用本文件"降级形态打一条 ERROR"的写法。
		logx.Error("Guild: Activity.TrialResult.Enabled=true but Kafka.Brokers empty; trial result consumption disabled, guild trial closed " +
			"(battles cannot start without settlement); existing in-flight battles rely on the inspector recovering result records")
	case !resultActive && matchConfigured:
		logx.Error("Guild: MatchRpc configured but Activity.TrialResult.Enabled not explicitly enabled; trial result consumption disabled, guild trial closed " +
			"(battles cannot start without settlement); set Enabled: true under Activity.TrialResult to enable trials")
	case !resultActive:
		logx.Info("[guild] Guild trial closed: MatchRpc not configured and Activity.TrialResult.Enabled not enabled")
	case !matchConfigured:
		logx.Info("[guild] Guild trial closed: MatchRpc not configured (result consumption continues; battles started before closure will still settle)")
	}
}

// guildOwnerRejected 判 GuildRepo.CheckOriginalRole 的错误是不是确定查到角色已不归原会话身份:已换主、已删或目录里没有(入口回 PermissionDenied);
// 为假就是目录读不到或库故障,这一次判不了(入口回 Aborted,客户端重试)。
func guildOwnerRejected(err error) bool {
	return errors.Is(err, data.ErrWriteConflict) || errors.Is(err, rolefence.ErrRoleNotFound)
}

// buildUnaryInterceptors 组装本服务的一元拦截器链。
//
// 返回的切片顺序**就是执行顺序**:go-zero 把它们原样交给
// grpc.ChainUnaryInterceptor,第一个是最外层。
//
// 抽成函数而不是直接在 main 里连着调 AddUnaryInterceptors,是为了让链本身可测 ——
// main() 没法在单测里跑起来,而"哪次重构顺手把 killswitch 那行删了"是最容易发生、
// 又最难被发现的回归:开关删掉之后一切照常工作,只有真出事那天才发现止血阀是假的。
// 见 guild_test.go。
//
// onlineEntry 是在线域共用的入口准入(roleidentity.EntryInterceptor),由装配层传入,不得为 nil;
// identity 是追加在最内层的原角色归属预检(roleidentity.OwnershipInterceptor,判定用 GuildRepo.CheckOriginalRole)。
func buildUnaryInterceptors(ks *killswitch.Switch, budget time.Duration, onlineEntry grpc.UnaryServerInterceptor, identity ...grpc.UnaryServerInterceptor) []grpc.UnaryServerInterceptor {
	chain := []grpc.UnaryServerInterceptor{
		// ① 流量统计放最外层:被热关停短路掉的请求也必须被统计到。
		//    否则"关停生效后这个方法的 QPS 归零"会被误读成客户端不再调用了。
		grpcstats.New(grpcstats.Options{}).UnaryServerInterceptor(),

		// ② 热关停紧跟其后,尽早短路:命中之后 in-band 定性、handler、
		//    以及 handler 里的 Redis / MySQL / 发号器访问统统不做 —— 止血阀的全部意义
		//    就是"别为一个已经关停的方法做任何无谓的工作"。
		//    它放在 serverbase 之前也意味着被关停的调用不进 rpc_duration_seconds:
		//    那条指标衡量的是业务链路,而关停请求根本没走业务链路,
		//    它们的账记在 killswitch_blocked_total{method} 上。
		ks.UnaryServerInterceptor(),

		// ③ 入口准入(docs/design/gate-online-identity.md §9.2):客户端方法必须带 gate 签名的完整原身份,
		//    不带会话只放行登记的只读例外(GetPlayerGuild);内部方法(UpdateGuildScore、GuildInternal、
		//    RoleFenceParticipant)带会话一律 PermissionDenied。放在热关停之后:被关停的方法不必做准入;
		//    放在 serverbase 之前:被拒绝的调用没进业务链路,不该计入 rpc_duration_seconds(grpcstats 仍统计到它们)。
		onlineEntry,

		// ④ in-band 故障拦截器:本服务的 handler 一律 `return resp, nil`,把失败塞进
		//    响应体的 TipInfoMessage —— gRPC status 恒 OK,go-zero 自带的指标拦截器会把
		//    每一次「发号器被 fence」都记成一次成功请求。这层把响应体里的码读出来定性,
		//    故障打日志 + 计数,业务拒绝只计数。它不改响应内容、不吞错,对客户端无感。
		//    段归属、已分配范围、哪个码算故障(发号器被 fence)全部由 Tip.xlsx 生成的
		//    全局段表 + 故障表统一判定;TipClassifier 只是本服务固定下来的定性接缝。
		serverbase.UnaryInterceptor(serverbase.Options{
			TipClassifier: constants.TipClassifier(),
		}),

		// ⑤ 整请求业务预算(Timeout − 500ms):让归属区查询、发号、Redis / MySQL 这些 I/O
		//    在 zrpc 服务端超时之前失败,客户端拿到的是 in-band tip 而不是 DeadlineExceeded。
		//    放最内层:前四层都是本地判断,不该占业务预算。
		requestBudgetInterceptor(budget),
	}
	return append(chain, identity...)
}

// requestBudgetInterceptor 给 handler 的 ctx 套上整请求业务预算(与 go/trade 的 RequestBudget 同义)。
func requestBudgetInterceptor(budget time.Duration) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		return handler(ctx, req)
	}
}

// schemaRunner 是 schemamigrate.Up / schemamigrate.Plan 的函数形状;抽出来让启动期建表策略可单测。
type schemaRunner func(ctx context.Context, db *sql.DB, opts schemamigrate.Options) (schemamigrate.Report, error)

// schemaOptions 是启动路径与 -migrate 共用的迁移选项:库名断言用代码常量(Validate 已保证配置与之相等),
// 表清单只来自 data.Tables();锁等待 / 语句超时取 schemamigrate 默认值。
func schemaOptions() schemamigrate.Options {
	return schemamigrate.Options{
		Database:       data.DatabaseName,
		Tables:         data.Tables(),
		HashPartitions: data.HashPartitions(),
		Logf:           logx.Infof,
	}
}

// ensureSchema 是常驻启动的查表策略(port-decisions D-14 第 4 条),只读、不发 DDL:
//   - 常驻入口拒绝 AutoMigrate=true；表结构必须先由独立迁移命令准备。
//   - 不写或 false:只跑只读 Plan;有待执行语句或需人工项 → 返回错误,并带上补救命令。
//
// 核对时(与 -migrate 的 runMigration 一样)额外把"缺普通索引"从 schemamigrate 的 Warning 升级成阻断:它不会自动补建,
// 放过去等于带着缺索引的表对外服务(设计 §6.4)。
//
// 参数里只有 plan、没有 Up:常驻路径发不出 DDL 由签名保证。整体时限由调用方的 ctx 给(main 用 startupSchemaCheckTimeout)。
func ensureSchema(ctx context.Context, db *sql.DB, c config.Config, plan schemaRunner) error {
	opts := schemaOptions()
	if c.AutoMigrateRequested() {
		return errors.New("resident service must not run automatic DDL, disable AutoMigrate and run -migrate explicitly")
	}

	// 只读 Plan 不取迁移锁(schemamigrate.Plan 的约定),所以没有锁忙要重试;锁忙只会出现在 -migrate 的 Up,退出码 3 交给 Job 的 backoff。
	report, err := plan(ctx, db, opts)
	logReport("schemamigrate.Plan", report)
	if err != nil {
		return fmt.Errorf("[guild] Schema.AutoMigrate=false, startup schema check failed (database %s), refusing to start; once the database is reachable, run %s: %w",
			data.DatabaseName, migrateRemedyCommand, err)
	}
	if !report.Clean() {
		return fmt.Errorf("[guild] Schema.AutoMigrate=false and database %s does not match proto/guild/guild_db.proto"+
			" (%d pending statements, %d manual items), refusing to start; run %s first",
			data.DatabaseName, len(report.Statements), len(report.Manual), migrateRemedyCommand)
	}
	return missingIndexError(report)
}

// missingIndexWarnings 挑出缺普通索引的告警原文。判断按 schemamigrate 报告项的结构化类别
// (Report.MissingIndexes),不匹配告警文案:文案只给人看,改措辞不能改变拒启行为。
func missingIndexWarnings(r schemamigrate.Report) []string {
	return schemamigrate.Messages(r.MissingIndexes())
}

func missingIndexError(r schemamigrate.Report) error {
	missing := missingIndexWarnings(r)
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("[guild] database %s is missing %d proto-declared non-unique indexes, refusing to start"+
		" (schemamigrate does not create them automatically; during development drop and recreate the database per docs/design/guild-phase2/01-storage.md §6.4): %s",
		data.DatabaseName, len(missing), strings.Join(missing, "; "))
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

// runMigration 是 -migrate 的实现:只连 MySQL(配了 DbPlacement 时先读一次 etcd 里的映射),不起 gRPC、不连 data_service。
// 输出走 stdout / stderr,退出码按 schemamigrate.ExitCode(D-14),部署脚本与 K8s Job 直接读。
// 只打印库名,不打印 DSN(含口令)。
func runMigration(c config.Config) int {
	fmt.Printf("guild schema migration: database=%s\n", data.DatabaseName)
	pingCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	db, err := svc.OpenSchemaMySQL(pingCtx, c.MySQL)
	cancel()
	if err != nil {
		code := schemamigrate.ExitCode(schemamigrate.Report{}, err)
		fmt.Fprintf(os.Stderr, "schema migration FAILED (exit %d): %v\n", code, err)
		return code
	}
	defer func() { _ = db.Close() }()

	report, err := migrateUp(context.Background(), db, schemaOptions())
	printReport(os.Stdout, report)
	code := schemamigrate.ExitCode(report, err)
	if code == 0 {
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
		fmt.Printf("schema migration OK: %s synced from proto/guild/guild_db.proto (%d statement(s) executed)\n",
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

func logReport(stage string, r schemamigrate.Report) {
	for _, line := range reportLines(r) {
		logx.Infof("[guild] %s%s", stage, line)
	}
}

// isUnspecifiedHost:""、0.0.0.0、:: 这类"监听所有网卡"的 host,不能原样写进 NodeInfo。
func isUnspecifiedHost(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// advertisedHost 决定写进 NodeInfo 的 IP(与 go/trade、go/chat 的 advertisedHost 同一口径):
// POD_IP 优先(K8s 清单经 downward API 注入)→ ListenOn 的具体 host → 本机第一个非 loopback IP → 127.0.0.1。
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

func splitHostPort(address string) (string, uint32, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return "", 0, err
	}
	portInt, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, err
	}
	return host, uint32(portInt), nil
}

// POD_IP来自编排器的显式注入；通配监听地址不能作为场景和路由服的拨号目标。
func nodeAdvertiseHost(listenHost string) (string, error) {
	if value, present := os.LookupEnv("POD_IP"); present {
		ip := net.ParseIP(strings.TrimSpace(value))
		if ip == nil || ip.IsUnspecified() {
			return "", errors.New("POD_IP must be a dialable non-wildcard IP address")
		}
		return ip.String(), nil
	}
	if listenHost == "" {
		return "", errors.New("a wildcard listen address requires POD_IP to be injected explicitly as the guild registration address")
	}
	if ip := net.ParseIP(listenHost); ip != nil && ip.IsUnspecified() {
		return "", errors.New("a wildcard listen address requires POD_IP to be injected explicitly as the guild registration address")
	}
	return listenHost, nil
}
