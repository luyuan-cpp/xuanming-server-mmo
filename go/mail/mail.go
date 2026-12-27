package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"shared/drainproof"
	"shared/grpcclient"
	"shared/serverbase"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	kafkago "github.com/segmentio/kafka-go"
	"github.com/zeromicro/go-zero/core/conf"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/zrpc"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"mail/internal/data"
	"mail/internal/maintenance"
	"mail/internal/metrics"
	"mail/internal/notify"
	"mail/internal/server"
	assetpb "proto/common/asset"
	base "proto/common/base"
	guildpb "proto/guild"
	mailpb "proto/mail"
	rfpb "proto/role_fence"
	"schemamigrate"
	"shared/assetop"
	"shared/authoritysql"
	"shared/buildinfo"
	"shared/clockcheck"
	"shared/dbplacement"
	"shared/domainhost"
	"shared/etcdwatch"
	tables "shared/generated/table"
	"shared/kafkacmd"
	"shared/noderegistry"
	"shared/playerredis"
	"shared/releasetrack"
	"shared/rolefence"
	"shared/scenenode"
	"shared/serviceauth"
	"shared/sqlpoolstats"
	"shared/tablebundle"
	"shared/workshard"
)

// roleFenceCaller 是邮件读角色护栏权威状态时的调用方身份,密钥在 rolefence.SecretEnv(roleFenceCaller)。
const roleFenceCaller = "mail"

// assetOpCaller 是资产 RPC 白名单里的名字(SYSTEM_CREDIT 流只认它),也是 assetop_* 指标的 service 常量 label。
const assetOpCaller = "mail"

// assetOpWorkKind 是附件重投按片分工的归属键前缀:片号 = player_id % 64(缺口清单第 25 条,
// docs/design/assetop-redelivery-sharding-20261110.md)。与别的服务的类别键都不同名,写死成常量,不进配置。
const assetOpWorkKind = "mail-assetop"

// startupSchemaCheckTimeout 是常驻启动只读查表的整体上限(schemamigrate.Plan 与 role_fence 表核对各用一个这么长的窗口),
// 与 match 启动查表同值,各常驻服务统一(取值依据见 docs/design/xuanming-port-decisions-20260910.md D-14 第 4 条)。-migrate 的 Up 不限时。
const startupSchemaCheckTimeout = 30 * time.Second

// assetShardMembersPrefix 是附件重投成员表圈住的 etcd 前缀:本 zone 注册的 mail 实例(MailNodeService.rpc/zone/<z>/),
// 与 domainhost 注册时的路径同形。只圈本 zone 的理由见设计 §2.3:成员表只能圈住连同一个库、且都在跑重投循环的副本。
func assetShardMembersPrefix(zoneID uint32) string {
	return noderegistry.RpcZonePrefix(base.ENodeType_name[int32(base.ENodeType_MailNodeService)]+".rpc", zoneID)
}

type config struct {
	domainhost.Config
	Mail                   data.Limits        `json:"Mail"`
	Sweep                  maintenance.Config `json:"Sweep"`
	SharedRedisAddr        string             `json:"SharedRedisAddr"`
	SharedRedisPasswordEnv string             `json:"SharedRedisPasswordEnv,optional"`
	// PlayerRedis:玩家域 Redis(docs/design/redis-player-store-cluster.md §5.8):提醒读会话,资产定位读位置。
	// 没写 Addrs 时指向 SharedRedisAddr 那一个实例(playerRedisConfig),开发环境不用改。
	PlayerRedis    playerredis.Config `json:",optional"`
	AssetSecretEnv string             `json:"AssetSecretEnv"`
	KafkaBrokers   []string           `json:"KafkaBrokers"`
	// GuildRpc:读玩家所在的帮,给帮会文本邮件判可见。帮会表归 guild 服务,邮件库不跨库读。
	GuildRpc zrpc.RpcClientConf `json:"GuildRpc"`
	// ApprovalRequiredCallers:发件必须带后台双人复核批准记录的调用方(docs/design/admin-identity-and-dual-control.md §3 甲级、§5.5)。
	// 不写 = 只有 admin;admin 恒在其中,写了别的只是追加。rank / guild / battle / match 是系统发件方,不经后台,不在表里。
	ApprovalRequiredCallers []string `json:",optional"`
	// AdminAllowUnapproved:为 true 时接受表内调用方不带批准记录的发件(go/mail/cmd/mailadmin 的写命令就不带),只给本机开发。
	// 缺省 false。打开时启动打一行 ERROR,每一次不带记录的发件都打 ERROR 并计入 mail_admin_unapproved_command_total;
	// 带了批准记录就必须合格,与它无关。etc/mail.yaml 整份进 K8s ConfigMap(k8s_deploy.ps1),不能在那里提交成 true。
	AdminAllowUnapproved bool `json:",optional"`
}

// playerRedisConfig 返回生效的玩家域配置。没写 PlayerRedis.Addrs 时指向 SharedRedisAddr 那一个实例,池与超时沿用这条路径原来的口径。
func (c config) playerRedisConfig() playerredis.Config {
	return c.PlayerRedis.OrDefault(playerredis.Config{
		Addrs:           []string{c.SharedRedisAddr},
		Password:        os.Getenv(c.SharedRedisPasswordEnv),
		PoolSizePerNode: 8,
		DialTimeoutMs:   1000,
		ReadTimeoutMs:   300,
		WriteTimeoutMs:  300,
		PoolTimeoutMs:   300,
	})
}

var errManualSchema = errors.New("mail schema needs manual action")

var maintenancePlan = flag.String("maintenance-drain-plan", "", "path to the formal typed maintenance drain runtime manifest")
var maintenanceDir = flag.String("maintenance-drain-dir", "", "private directory holding the drain originals")
var maintenanceSHA = flag.String("maintenance-drain-sha256", "", "SHA256 of the runtime manifest file")
var maintenanceControlDir = flag.String("maintenance-drain-control-dir", os.Getenv("MMORPG_MAINTENANCE_CONTROL_DIR"), "private directory where this boot receives drain requests")

func main() {
	file := flag.String("f", "etc/mail.yaml", "the config file")
	migrate := flag.Bool("migrate", false, "run schemamigrate.Up on mmorpg_mail and exit (0 ok / 1 error / 3 lock busy / 4 manual)")
	version := flag.Bool("version", false, "print version and exit")
	validateTablesDir := flag.String("validate-tables", "", "only validate the config table directory (manifest + parsing), then exit")
	flag.Parse()
	fmt.Println(buildinfo.StartupLine("mail"))
	if *version {
		return
	}
	tablebundle.MaybeRunValidateTablesCLI("mail", *validateTablesDir, false, nil)
	clockcheck.MustPass("mail")
	var c config
	conf.MustLoad(*file, &c)
	if err := run(c, *migrate); err != nil {
		fmt.Fprintln(os.Stderr, "[mail]", err)
		os.Exit(exitCode(err))
	}
}

// exitCode 把 run 的错误映射成进程退出码(D-14,迁移 Job 的 podFailurePolicy 按它判):
// 需人工 4,迁移锁忙 3(可重试),其余失败 1。
func exitCode(err error) int {
	if errors.Is(err, errManualSchema) {
		return schemamigrate.ExitManual
	}
	return schemamigrate.ExitCode(schemamigrate.Report{}, err)
}

// schemaGate 把迁移(-migrate)或只读核对(常驻启动)的报告判成能不能继续:
//   - 有需人工项 → errManualSchema;
//   - 常驻启动且还有待执行语句 → 要求先跑 -migrate;
//   - 缺普通索引 → errManualSchema。schemamigrate 只把它记成 Warning、不进 ExitCode,也不会自动补建;
//     邮箱的查询依赖这些索引,所以升级成需人工(设计 M-16,与 friend / guild 同一口径:拒启,-migrate 以 4 退出)。
//     判断按报告项的结构化类别,不匹配告警文案。
//
// 其余告警只记日志。
func schemaGate(report schemamigrate.Report, migrate bool) error {
	if len(report.Manual) > 0 {
		return fmt.Errorf("%w: %s", errManualSchema, strings.Join(report.Manual, ";"))
	}
	if !migrate && !report.Clean() {
		return errors.New("mail schema is not deployed; run mail -migrate first")
	}
	for _, warning := range report.Warnings {
		logx.Info(warning)
	}
	if missing := report.MissingIndexes(); len(missing) > 0 {
		return fmt.Errorf("%w: mail indexes are missing: %s", errManualSchema, strings.Join(schemamigrate.Messages(missing), ";"))
	}
	return nil
}

func run(c config, migrate bool) (runErr error) {
	c.Mail = c.Mail.Defaults()
	c.Sweep = c.Sweep.Defaults()
	if err := c.Mail.Validate(); err != nil {
		return err
	}
	if err := c.Sweep.Validate(); err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return err
	}
	// 发布轨道(docs/design/release-track-gray-canary.md §2.5):canary 副本只处理客户端请求,
	// 不跑 SYSTEM_CREDIT 重投与清理这两条全局作用域的后台。取值非法就拒启。
	releaseTrack, err := releasetrack.FromEnv()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	defer logx.Close()
	if !migrate && c.AutoMigrate {
		return errors.New("the resident service refuses automatic DDL; run mail -migrate explicitly")
	}
	var permission authoritysql.Permission
	var sqlWriter authoritysql.WriterConfig
	var runtime *drainproof.Runtime
	var root, relay *drainproof.Session
	relayIngress := drainproof.New()
	var poolOptions []authoritysql.OpenOption
	if migrate {
		permission, err = authoritysql.LoadSchemaPermission(os.Getenv)
		if err == nil {
			// 搬库期间(state=MOVING)拒绝 DDL;库搬走之后连当前集群。
			poolOptions, err = dbplacement.ForMigration(ctx, c.DbPlacement, data.DatabaseName)
		}
	} else {
		runtime, root, relay, err = serverbase.LoadPublicationRuntime(*maintenancePlan, *maintenanceDir, *maintenanceSHA)
		if err != nil {
			return err
		}
		var placement *dbplacement.Watcher
		if placement, err = dbplacement.Start(ctx, c.DbPlacement); err != nil {
			return err
		}
		poolOptions = placement.OpenOptions()
		sqlWriter, err = authoritysql.LoadWriterConfig(os.Getenv)
		permission = authoritysql.Writer(sqlWriter)
	}
	if err != nil {
		return err
	}
	resourcesTransferred := false
	db, err := authoritysql.Open(ctx, os.Getenv(c.DSNEnv), data.DatabaseName, authoritysql.Backend(c.Backend), c.MaxOpenConns, permission, poolOptions...)
	if err != nil {
		return err
	}
	defer func() {
		if !resourcesTransferred {
			runErr = errors.Join(runErr, db.Close())
		}
	}()
	// 热表在 TiDB 上按玩家哈希分区(data/table_placement.go):建表带分区子句,已有的表布局不符就是需人工(退出码 4)。
	options := schemamigrate.Options{Database: data.DatabaseName, Tables: data.Tables(), HashPartitions: data.HashPartitions(), Logf: logx.Infof}
	var report schemamigrate.Report
	if migrate {
		// 闸门和角色护栏副本跟着逻辑库走:本库自带一份。业务表有需人工项时停在那一步(UpThen),退出码 4 不被后面的步骤报错盖成 1。
		report, err = schemamigrate.UpThen(ctx, db, options, func() error {
			if err := data.KeepPartitionsApart(ctx, db); err != nil {
				return err
			}
			if err := authoritysql.EnsureCatalogSchema(ctx, db, data.DatabaseName); err != nil {
				return err
			}
			return rolefence.EnsureSchema(ctx, db)
		})
	} else {
		// 常驻只读查表整体限时并接退出信号:Plan 只读,中途取消没有副作用;库或网络卡住时报错退出交给编排重启。
		schemaCtx, schemaCancel := context.WithTimeout(ctx, startupSchemaCheckTimeout)
		report, err = schemamigrate.Plan(schemaCtx, db, options)
		schemaCancel()
	}
	if err != nil {
		return err
	}
	if err = schemaGate(report, migrate); err != nil {
		return err
	}
	if migrate {
		return nil
	}
	fenceCtx, fenceCancel := context.WithTimeout(ctx, startupSchemaCheckTimeout)
	err = rolefence.VerifySchema(fenceCtx, db)
	fenceCancel()
	if err != nil {
		return fmt.Errorf("role_fence table is unavailable, run mail -migrate first: %w", err)
	}
	participant, err := rolefence.NewParticipantServer(db, data.RolePending, data.RolePurge, os.Getenv(rolefence.CoordinatorSecretEnv))
	if err != nil {
		return fmt.Errorf("create role fence participant: %w", err)
	}
	// guild 经 K8s Service 直连:对端整机掉电时,keepalive 让连接在一次调用后 10 秒内断开重连(shared/grpcclient)。
	guildRPC, err := grpcclient.NewClient(c.GuildRpc)
	if err != nil {
		return fmt.Errorf("create guild client: %w", err)
	}
	defer func() {
		if !resourcesTransferred {
			runErr = errors.Join(runErr, guildRPC.Conn().Close())
		}
	}()
	secrets, err := c.Secrets()
	if err != nil {
		return err
	}
	auth, err := serviceauth.New(secrets)
	if err != nil {
		return err
	}
	signer, err := assetop.NewSigner(assetOpCaller, os.Getenv(c.AssetSecretEnv))
	if err != nil {
		return err
	}
	if c.SharedRedisAddr == "" {
		return errors.New("mail SharedRedisAddr is not configured")
	}
	if err := c.PlayerRedis.ValidateSection(); err != nil {
		return fmt.Errorf("invalid PlayerRedis config: %w", err)
	}
	tableMgr, err := tablebundle.LoadAtStartup(tablebundle.Options{
		ServiceName:   "mail",
		ImageTableDir: c.TableDir,
		UseBinary:     false,
	})
	if err != nil {
		return err
	}
	tableMgr.Start()
	defer tableMgr.Stop()
	ids, err := domainhost.OpenIDs(ctx, c.DataServiceRpc, "mail", "mail_asset_op")
	if err != nil {
		return err
	}
	defer func() {
		if !resourcesTransferred {
			ids.Close()
		}
	}()
	repo := data.New(db, ids.IDs["mail"].Next, ids.IDs["mail_asset_op"].Next, func(id uint32) bool { _, ok := tables.ItemTableManagerInstance.FindById(id); return ok }, data.GuildRPCDirectory{Client: guildpb.NewGuildServiceClient(guildRPC.Conn())})
	roleStates, err := rolefence.NewDirectoryReader(ids.Data, roleFenceCaller, os.Getenv(rolefence.SecretEnv(roleFenceCaller)))
	if err != nil {
		return fmt.Errorf("role fence caller secret %s is unavailable: %w", rolefence.SecretEnv(roleFenceCaller), err)
	}
	repo.ConfigureRoleFence(rolefence.NewGuard(db, roleStates))
	if err := repo.ConfigureLimits(c.Mail); err != nil {
		return err
	}
	// 上面的 Plan 已经核过分区布局与声明一致;MySQL 档不分区,后台扫描不能带 PARTITION 子句。
	backend, err := authoritysql.ParseBackend(c.Backend)
	if err != nil {
		return err
	}
	repo.ConfigureHashPartitions(backend == authoritysql.BackendTiDB)
	metrics.Register()
	// 连接池指标 mmorpg_sql_pool_*{sql_client="mail",pool="primary"}:只有邮件库这一个池,抓取时现取 DBStats。
	sqlpoolstats.Register("mail", []string{sqlpoolstats.PrimaryPool}, sqlpoolstats.Single(sqlpoolstats.PrimaryPool, db))
	playerRedis, err := playerredis.New(c.playerRedisConfig())
	if err != nil {
		return fmt.Errorf("invalid PlayerRedis config: %w", err)
	}
	defer func() {
		if !resourcesTransferred {
			runErr = errors.Join(runErr, playerRedis.Close())
		}
	}()
	check, cancelCheck := context.WithTimeout(ctx, time.Second)
	err = playerRedis.Ping(check).Err()
	cancelCheck()
	if err != nil {
		return errors.New("mail player location Redis is unreachable")
	}
	if len(c.KafkaBrokers) == 0 {
		return errors.New("mail notification KafkaBrokers is not configured")
	}
	writer := &kafkago.Writer{Addr: kafkago.TCP(c.KafkaBrokers...), Balancer: &kafkacmd.CommandPartitionBalancer{Fallback: &kafkago.Hash{}}, RequiredAcks: kafkago.RequireOne, Async: false, BatchTimeout: 5 * time.Millisecond, WriteTimeout: 400 * time.Millisecond, MaxAttempts: 1}
	writer.Completion = func(_ []kafkago.Message, err error) {
		if err != nil {
			relay.Hold()
		}
	}
	defer func() {
		if !resourcesTransferred {
			runErr = errors.Join(runErr, writer.Close())
		}
	}()
	// 在线域原账号只认 gate 签名原件(domainhost 装配的验签拦截器),不读 login Redis,所以这里不装配登录态连接。
	handler := server.New(repo, auth, &notify.Notifier{Redis: playerRedis, Publisher: &relayPublisher{gate: relay, writer: writer}})
	handler.ConfigureDualControl(c.ApprovalRequiredCallers, c.AdminAllowUnapproved)
	etcd, err := clientv3.New(etcdwatch.WithFailover(clientv3.Config{Endpoints: c.Etcd.Hosts, DialTimeout: 3 * time.Second}))
	if err != nil {
		return err
	}
	defer func() {
		if !resourcesTransferred {
			runErr = errors.Join(runErr, etcd.Close())
		}
	}()
	conns := scenenode.NewConnCache()
	defer func() {
		if !resourcesTransferred {
			conns.Close()
		}
	}()
	watcher := scenenode.NewWatcher("mail_scene", scenenode.SceneNodeRpcPrefix, nil, func(entry scenenode.NodeEntry) { conns.Remove(entry.Endpoint) })
	locator := &scenenode.Locator{Reader: scenenode.GoRedisReader{Client: playerRedis}, Watcher: watcher, Conns: conns}
	loopConfig := assetop.DefaultLoopConfig()
	loopConfig.Streams = []assetpb.AssetOpStream{assetpb.AssetOpStream_ASSET_OP_STREAM_SYSTEM_CREDIT}
	// 附件不自动放弃:东西是玩家的,晚到也要到。不设离线停放档:玩家在线时自己点的领取,投递时人多半还在。
	loopConfig.AbandonAfter = 0
	loopConfig.OfflineAfterAttempts = 0
	// assetop_* 指标(service="mail"):有了它才有 assetop_owned_shards、assetop_pending_oldest_age_seconds 与日对账按类读数的序列,
	// asset-channel-alerts.yaml 才看得见 mail。run 每个进程只调一次,promauto 不会重复注册。
	assetMetrics := assetop.NewMetrics(prometheus.DefaultRegisterer, assetOpCaller)
	loop, err := assetop.NewLoop(loopConfig, data.StoreAdapter{Repo: repo}, &assetop.Caller{Resolver: locator, Signer: signer, Metrics: assetMetrics}, assetMetrics, nil)
	if err != nil {
		return err
	}
	loop.Relay = relay
	loop.Ledger = &assetop.DataServiceLedger{Client: ids.Data, Timeout: 300 * time.Millisecond}
	if err := loop.CheckWiring(); err != nil {
		return err
	}
	// 附件重投的到期扫描按玩家分片,分给本 zone 注册的 stable mail 副本(缺口清单第 25 条,设计 §2.3、§10)。
	// 核对过圈法:K8s 上 mail 是全局服务(k8s_deploy.ps1 的 $GoSvcCatalogue 里 Global),infra namespace 一个 Deployment,
	// 全部副本同一份 ConfigMap(同一个 ZoneId)、同一个 mmorpg_mail;本机每个 zone 起一份、连同一个库但前缀不同,
	// 各自做全部片,只是重复。stable 副本都跑重投循环(没有开关),canary 不跑也不进成员表。
	// 本副本的身份在 etcd 注册之后由 ServeWithReady 的回调补上;之前成员表若已有别的副本,本副本一片都不做。
	membersPrefix := assetShardMembersPrefix(c.ZoneId)
	members := workshard.NewMembership(membersPrefix)
	if err := loop.BindWorkOwner(assetOpWorkKind, members.Owns); err != nil {
		return fmt.Errorf("mail: shard asset redelivery: %w", err)
	}
	workerCtx, cancelWorkers := context.WithCancel(ctx)
	sweepCtx, cancelSweep := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	membersDone := make(chan struct{})
	loopDone := make(chan struct{})
	auditDone := make(chan struct{})
	sweepDone := make(chan struct{})
	go func() { defer close(watchDone); watcher.Run(workerCtx, etcd) }()
	if releaseTrack.RunsGlobalBackgroundWork() {
		// 成员表先于重投循环起:第一拍读到之前成员表为空,本副本做全部片(保活优先)。
		go func() { defer close(membersDone); members.Run(workerCtx, etcd) }()
		go func() { defer close(loopDone); loop.Run(workerCtx) }()
		// 维护循环在这里只有只读的日对账(附件不自动放弃),所以不选主:stable 副本各数一遍,告警按 max 取。
		go func() { defer close(auditDone); loop.RunMaintenance(workerCtx) }()
		// 过期清理复用同一份成员表,按 mail_id 分片、另一个类别键(缺口清单第 25 条第四批,设计 §14.2):
		// 系统 / 帮会 / 活动邮件的 owner_player_id 都是 0,按收件人分会全挤进一片。正确性仍靠每封点锁后按原条件复核再删。
		go func() { defer close(sweepDone); maintenance.Run(sweepCtx, repo, c.Sweep, members.Owns, root) }()
		logx.Infof("[mail] Asset redelivery due scan sharded by player_id: kind=%s members_prefix=%s; expiry sweep sharded by mail_id: kind=%s",
			assetOpWorkKind, membersPrefix, data.SweepWorkKind)
	} else {
		// canary 副本:不起重投、成员表与清理,canary 领到的附件由 stable 的重投循环投出。完成通道直接关掉,
		// closeSource / closeRelay 等它们时立即返回,否则停机要等满超时再 HOLD。
		close(membersDone)
		close(loopDone)
		close(auditDone)
		close(sweepDone)
		logx.Infof("[mail] release_track=%s: redelivery loop and sweep disabled (canary serves client RPCs only)", releaseTrack)
	}
	resourcesTransferred = true
	var sourceMu, relayMu sync.Mutex
	sourceClosed, relayClosed := false, false
	var relayErr error
	closeSource := func(closeCtx context.Context) error {
		sourceMu.Lock()
		defer sourceMu.Unlock()
		if sourceClosed {
			return nil
		}
		root.CloseAdmission()
		cancelSweep()
		select {
		case <-sweepDone:
		case <-closeCtx.Done():
			root.Hold()
			return errors.Join(drainproof.ErrHold, closeCtx.Err())
		}
		if err := root.Wait(closeCtx); err != nil {
			return err
		}
		sourceClosed = true
		return nil
	}
	closeRelay := func(closeCtx context.Context) error {
		relayMu.Lock()
		defer relayMu.Unlock()
		if relayClosed {
			return relayErr
		}
		if err := closeSource(closeCtx); err != nil {
			return err
		}
		relayIngress.CloseAdmission()
		if err := relayIngress.Wait(closeCtx); err != nil {
			return err
		}
		cancelWorkers()
		for _, done := range []<-chan struct{}{watchDone, membersDone, loopDone, auditDone} {
			select {
			case <-done:
			case <-closeCtx.Done():
				relay.Hold()
				return errors.Join(drainproof.ErrHold, closeCtx.Err())
			}
		}
		// 持久邮件/资产待办留给 P9；这里证明所有本机后继及号段预取已经结束。
		for _, tag := range []string{"mail", "mail_asset_op"} {
			digest, err := ids.IDs[tag].DrainAndReport(closeCtx)
			if err != nil {
				relay.Hold()
				return err
			}
			if err = relay.MergeSettled(digest); err != nil {
				return err
			}
		}
		if err := writer.Close(); err != nil {
			relay.Hold()
			return err
		}
		if err := relay.WaitIdle(closeCtx); err != nil {
			return err
		}
		relay.CloseAdmission()
		if err := relay.Wait(closeCtx); err != nil {
			return err
		}
		sqlWriter.Seal()
		conns.Close()
		relayErr = errors.Join(ids.RPC.Conn().Close(), guildRPC.Conn().Close(), playerRedis.Close(), etcd.Close(), db.Close())
		relayClosed = true
		if relayErr != nil {
			relay.Hold()
		}
		return relayErr
	}
	listening := make(chan struct{})
	controlCtx, cancelControl := context.WithCancel(ctx)
	controlDone := make(chan struct{})
	go func() {
		defer close(controlDone)
		bind := func(r *drainproof.Runtime) error { return r.BindBoot(sqlWriter.InstanceID(), sqlWriter.WriterKey()) }
		prepared := func(prepareCtx context.Context) (*serverbase.PreparedPublication, error) {
			select {
			case <-listening:
			case <-prepareCtx.Done():
				return nil, prepareCtx.Err()
			}
			if root.Pending() != 0 {
				return nil, drainproof.ErrHold
			}
			return &serverbase.PreparedPublication{NoConsumers: true}, nil
		}
		if err := serverbase.DriveDrainRuntime(controlCtx, runtime, *maintenanceControlDir, root, relay, bind, closeSource, closeRelay, prepared); err != nil && controlCtx.Err() == nil {
			logx.Errorf("mail drain HOLD: %v", err)
		}
	}()
	defer func() {
		root.CloseAdmission()
		cancelControl()
		<-controlDone
		closeCtx, release := context.WithTimeout(context.Background(), time.Minute)
		defer release()
		runErr = errors.Join(runErr, closeRelay(closeCtx))
	}()
	return domainhost.ServeWithReady(ctx, c.Config, base.ENodeType_MailNodeService, func(s *grpc.Server) {
		mailpb.RegisterClientPlayerMailServer(s, handler)
		mailpb.RegisterMailAdminServer(s, handler)
		// 角色护栏的参与者接口:只有协调者(data_service)调,自带 ServiceCallAuth 鉴权;带会话的调用被 domainhost.Guard 挡住。
		rfpb.RegisterRoleFenceParticipantServer(s, participant)
	}, func(nodeUUID string) {
		// 注册成功之后才知道本副本在成员表里的身份;此前成员表若已有别的副本,本副本的重投循环一片都不做。
		members.SetSelf(nodeUUID)
		close(listening)
	}, root, relay, relayIngress)
}

// relayPublisher 覆盖通知实际发送；调用方即使只记录错误，未知发布仍留在同 boot 的 RELAY。
type relayPublisher struct {
	gate   *drainproof.Session
	writer *kafkago.Writer
}

func (p *relayPublisher) WriteMessages(ctx context.Context, messages ...kafkago.Message) (resultErr error) {
	finish, err := p.gate.Enter()
	if err != nil {
		return err
	}
	defer finish()
	defer func() {
		if recovered := recover(); recovered != nil {
			p.gate.Hold()
			panic(recovered)
		}
		if resultErr != nil {
			p.gate.Hold()
		}
	}()
	return p.writer.WriteMessages(ctx, messages...)
}
