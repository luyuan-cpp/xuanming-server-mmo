package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"shared/drainproof"
	"shared/serverbase"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zeromicro/go-zero/core/conf"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/zrpc"
	"google.golang.org/grpc"
	base "proto/common/base"
	mailpb "proto/mail"
	rankpb "proto/rank"
	"rank/internal/data"
	"rank/internal/metrics"
	"rank/internal/reward"
	"rank/internal/server"
	"schemamigrate"
	"shared/authoritysql"
	"shared/buildinfo"
	"shared/clockcheck"
	"shared/dbplacement"
	"shared/domainhost"
	tables "shared/generated/table"
	"shared/grpckeepalive"
	"shared/releasetrack"
	"shared/serviceauth"
	"shared/sqlpoolstats"
	"shared/tablebundle"
)

type config struct {
	domainhost.Config
	MailRpc       zrpc.RpcClientConf `json:"MailRpc"`
	MailSecretEnv string             `json:"MailSecretEnv"`

	// MailMaxPersonalMailTtlDays 必须与 mail 的 Mail.MaxPersonalMailTtlDays 同值:rank 读不到邮件配置,只能显式写一份
	// (两份源配置由 config_test.go 核对)。封榜写出的奖励邮件过期时刻 = 封榜 + min(30 天, 本值)。
	MailMaxPersonalMailTtlDays uint32 `json:"MailMaxPersonalMailTtlDays"`

	// AdminAllowUnapproved:为 true 时接受调用方 admin 不带双人复核批准记录的 RemoveRankEntry / DeleteRankGeneration
	// (docs/design/admin-identity-and-dual-control.md §5.7)。只给本机开发:缺省 false,admin 的删除必须带后台签发的批准记录,
	// 且 request_id 就是批准号;match 等其它调用方不受影响。打开时启动打一行 ERROR,之后每一条不带记录的删除都打 ERROR
	// 并计入 rank_admin_unapproved_command_total(告警 RankAdminCommandUnapproved)。
	AdminAllowUnapproved bool `json:",optional"`
}

// Validate 在加载配置(conf.MustLoad)与 run 入口各核一次;奖励邮件有效期越出邮件允许的范围就拒启,
// 不让封榜写出邮件必拒的过期时刻。
func (c config) Validate() error {
	if err := c.Config.Validate(); err != nil {
		return err
	}
	_, err := data.RewardMailWindow(c.MailMaxPersonalMailTtlDays)
	return err
}

var errManualSchema = errors.New("rank schema needs manual action")

// startupSchemaCheckTimeout 是常驻启动只读查表(schemamigrate.Plan)的整体上限,与 match 启动查表同值,
// 各常驻服务统一(取值依据见 docs/design/xuanming-port-decisions-20260910.md D-14 第 4 条)。-migrate 的 Up 不限时。
const startupSchemaCheckTimeout = 30 * time.Second

var maintenancePlan = flag.String("maintenance-drain-plan", "", "path to the formal typed maintenance drain runtime manifest")
var maintenanceDir = flag.String("maintenance-drain-dir", "", "private directory holding the drain originals")
var maintenanceSHA = flag.String("maintenance-drain-sha256", "", "SHA256 of the runtime manifest file")
var maintenanceControlDir = flag.String("maintenance-drain-control-dir", os.Getenv("MMORPG_MAINTENANCE_CONTROL_DIR"), "private directory where this boot receives drain requests")

func main() {
	file := flag.String("f", "etc/rank.yaml", "the config file")
	migrate := flag.Bool("migrate", false, "run schemamigrate.Up on mmorpg_rank and exit (0 ok / 1 error / 3 lock busy / 4 manual)")
	version := flag.Bool("version", false, "print version and exit")
	validateTablesDir := flag.String("validate-tables", "", "only validate the config table directory (manifest + parsing), then exit")
	flag.Parse()
	fmt.Println(buildinfo.StartupLine("rank"))
	if *version {
		return
	}
	tablebundle.MaybeRunValidateTablesCLI("rank", *validateTablesDir, false, nil)
	clockcheck.MustPass("rank")
	var c config
	conf.MustLoad(*file, &c)
	if err := run(c, *migrate); err != nil {
		fmt.Fprintln(os.Stderr, "[rank]", err)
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
//     排行榜的查询依赖这些索引,所以升级成需人工(与 mail / friend / guild 同一口径:拒启,-migrate 以 4 退出)。
//     判断按报告项的结构化类别,不匹配告警文案。
//
// 其余告警只记日志。
func schemaGate(report schemamigrate.Report, migrate bool) error {
	if len(report.Manual) > 0 {
		return fmt.Errorf("%w: %s", errManualSchema, strings.Join(report.Manual, ";"))
	}
	if !migrate && !report.Clean() {
		return errors.New("rank schema is not deployed; run rank -migrate first")
	}
	for _, warning := range report.Warnings {
		logx.Info(warning)
	}
	if missing := report.MissingIndexes(); len(missing) > 0 {
		return fmt.Errorf("%w: rank indexes are missing: %s", errManualSchema, strings.Join(schemamigrate.Messages(missing), ";"))
	}
	return nil
}

func run(c config, migrate bool) (runErr error) {
	if err := c.Validate(); err != nil {
		return err
	}
	// 发布轨道(docs/design/release-track-gray-canary.md §2.5):canary 副本只处理客户端请求,不跑奖励投递这条全局后台。
	// 取值非法就拒启。错误另起名字:本函数后面有 var err error。
	releaseTrack, trackErr := releasetrack.FromEnv()
	if trackErr != nil {
		return trackErr
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	defer logx.Close()
	if !migrate && c.AutoMigrate {
		return errors.New("the resident service refuses automatic DDL; run rank -migrate explicitly")
	}
	var permission authoritysql.Permission
	var sqlWriter authoritysql.WriterConfig
	var runtime *drainproof.Runtime
	var root, relay *drainproof.Session
	relayIngress := drainproof.New()
	var poolOptions []authoritysql.OpenOption
	var err error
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
	options := schemamigrate.Options{Database: data.DatabaseName, Tables: data.Tables(), Logf: logx.Infof}
	var report schemamigrate.Report
	if migrate {
		// 闸门跟着逻辑库走:本库自带一份。业务表有需人工项时停在那一步(UpThen),退出码 4 不被后面的步骤报错盖成 1。
		report, err = schemamigrate.UpThen(ctx, db, options, func() error {
			return authoritysql.EnsureCatalogSchema(ctx, db, data.DatabaseName)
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
	metrics.Register()
	// 连接池指标 mmorpg_sql_pool_*{sql_client="rank",pool="primary"}:只有排行库这一个池,抓取时现取 DBStats。
	sqlpoolstats.Register("rank", []string{sqlpoolstats.PrimaryPool}, sqlpoolstats.Single(sqlpoolstats.PrimaryPool, db))
	secrets, err := c.Secrets()
	if err != nil {
		return err
	}
	auth, err := serviceauth.New(secrets)
	if err != nil {
		return err
	}
	mailSecret := os.Getenv(c.MailSecretEnv)
	if len(strings.TrimSpace(mailSecret)) < 32 {
		return errors.New("rank mail secret is not injected")
	}
	tableMgr, err := tablebundle.LoadAtStartup(tablebundle.Options{
		ServiceName:   "rank",
		ImageTableDir: c.TableDir,
		UseBinary:     false,
	})
	if err != nil {
		return err
	}
	tableMgr.Start()
	defer tableMgr.Stop()
	ids, err := domainhost.OpenIDs(ctx, c.DataServiceRpc, "rank_board", "rank_settlement", "rank_reward")
	if err != nil {
		return err
	}
	defer func() {
		if !resourcesTransferred {
			ids.Close()
		}
	}()
	repo := data.New(db, ids.IDs["rank_board"].Next, ids.IDs["rank_settlement"].Next, ids.IDs["rank_reward"].Next, func(id uint32) bool { _, ok := tables.ItemTableManagerInstance.FindById(id); return ok })
	rewardWindow, err := data.RewardMailWindow(c.MailMaxPersonalMailTtlDays)
	if err != nil {
		return err
	}
	if err = repo.ConfigureRewardMailWindow(rewardWindow); err != nil {
		return err
	}
	handler := server.New(repo, auth, ids.Data, c.AdminAllowUnapproved)
	// K8s 上 MailRpc 是 mail 的 Service 地址,整条连接落在一个 Pod 上:keepalive 让对端整机消失后的半开连接
	// 在一次调用后 20 秒内断开重连(shared/grpckeepalive)。
	mailRPC, err := zrpc.NewClient(c.MailRpc, zrpc.WithDialOption(grpckeepalive.DialOption()))
	if err != nil {
		return err
	}
	defer func() {
		if !resourcesTransferred {
			runErr = errors.Join(runErr, mailRPC.Conn().Close())
		}
	}()
	worker := &reward.Worker{Relay: relay, Repo: repo, Mail: mailpb.NewMailAdminClient(mailRPC.Conn()), Secret: mailSecret}
	workerCtx, cancelWorker := context.WithCancel(ctx)
	finished := make(chan struct{})
	if releaseTrack.RunsGlobalBackgroundWork() {
		go func() { defer close(finished); worker.Run(workerCtx) }()
	} else {
		// canary 副本不投奖励,到期奖励由 stable 副本领租约投出。完成通道直接关掉,停机时 closeRelay 等它立即返回。
		close(finished)
		logx.Infof("[rank] release_track=%s: reward worker disabled (canary serves client RPCs only)", releaseTrack)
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
		cancelWorker()
		select {
		case <-finished:
		case <-closeCtx.Done():
			relay.Hold()
			return errors.Join(drainproof.ErrHold, closeCtx.Err())
		}
		// 三个 Client 也包含异步预取；本机无未来调用后，等待实际 Allocate 原件再合入 RELAY。
		for _, tag := range []string{"rank_board", "rank_settlement", "rank_reward"} {
			digest, err := ids.IDs[tag].DrainAndReport(closeCtx)
			if err != nil {
				relay.Hold()
				return err
			}
			if err = relay.MergeSettled(digest); err != nil {
				return err
			}
		}
		if err := relay.WaitIdle(closeCtx); err != nil {
			return err
		}
		relay.CloseAdmission()
		if err := relay.Wait(closeCtx); err != nil {
			return err
		}
		sqlWriter.Seal()
		relayErr = errors.Join(ids.RPC.Conn().Close(), mailRPC.Conn().Close(), db.Close())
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
			logx.Errorf("rank drain HOLD: %v", err)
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
	return domainhost.ServeWithReady(ctx, c.Config, base.ENodeType_RankNodeService, func(s *grpc.Server) {
		rankpb.RegisterClientPlayerRankServer(s, handler)
		rankpb.RegisterRankAdminServer(s, handler)
	}, func(string) { close(listening) }, root, relay, relayIngress)
}
