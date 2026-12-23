// Command assetopfix 是帮会资产指令(mmorpg_guild.guild_asset_op)卡死行的人工终结工具
// (docs/design/guild-phase2/05-economy.md §5.23;90-consistency.md D4:v1 只做 CLI,不开 RPC)。
//
// 为什么需要它:scene 对某个 seq 回 UNKNOWN(窗口已过 / 信封非法)时,重投循环走 Alert、按
// MaxBackoffMs 反复重排、永不终结;同一玩家同一条流累计 16 行未决后,新的捐献 / 兑换全被
// kGuildAssetPending 挡住。
//
// 证据只认已提交账本:判 applied / aborted 之前,工具先经 data_service.GetPlayerAssetOpLedger 读这名玩家已提交的
// 资产账本(player_store,写权行和账本出自同一次读),账本说不清的一律不终结。scene 流水只是线索:2026-11-11 起它与存档在
// 同一个事务里写进发件箱(docs/design/player-audit-outbox.md),有流水最多说明已提交;但转发会积压,scene 一侧也会丢个别记录
// (同文 §5.6)—— 没流水证明不了没应用。
//   - applied:账本记这个 seq 已应用(全额),收据与这一行的请求逐字节一致;
//   - aborted:账本记已拒绝(含中止占位)且收据一致;或者写权行已释放、账本没见过这个 seq,且这一行「安静」——
//     现在没人持租约、距最后一次可能的发送超过安全间隔。「安静」是拿本机的钟判的,本工具不核钟(可能在集群外跑),
//     所以按这一条终结之前,先在本机单调时钟上等满观察窗口(assetop.ManualObserveWindow)再读一次行与账本,
//     见证三列(租约、发送时刻、attempts)都没变、账本仍判从未应用才终结。终结的 CAS 带着读证据时的整份见证,
//     读完之后有人领过这一行就落空(GuildAssetStore.ResolveManuallyIfQuiet),所以不会和一次刚开始的投递抢结局。
//     那条 SQL 目前只比租约与发送时刻,attempts 条件待补(asset_store.go,2026-11-26),观察窗口里的复核已经在 Go 里比了它;
//   - -force 只跳过「反复 UNKNOWN」这一条行级前置,证据一条也不跳过。
//   - 判据与结论规则在 assetop.JudgeManual / ManualVerdict.Allows(go/shared/assetop/manual_evidence.go),与 trade 的
//     assetopfix 同一份。本工具只把行转成 assetop.ManualRow;请求还原不出(载荷缺失或解不开)就核不了收据,按证据不足处理。
//
// 边界:
//   - 连 MySQL(DSN 经 data.WithLockWaitTimeout,与服务进程同一套锁等待上限)、缓存 Redis(终结会改帮会资金 /
//     成员帮贡,必须失效缓存),以及 data_service(经 DataServiceRpc 只读已提交账本;没配就拒绝执行)。
//     不 LoadTables、不连 Kafka,不推送(GuildAssetStore.OnFinalized 保持 nil);etcd 只用于 data_service 的服务发现,
//     配了 DbPlacement 时另读一次映射。
//   - 人工终结**不置 durable**(那不是 scene 的确认),也不改 last_outcome / last_reason:终态行上留着最后一次投递时 scene
//     实际回的值,事后核对用;谁终结的看 resolved_by。只开放 applied / aborted 两种结局(裁决 E);
//     对侧账与自动终结共用 GuildAssetStore 里的同一个函数。
//   - 走包级 assetop.ResolveManually,不造 Loop(那需要假 Applier 和假循环参数,造出来就会被人拿去真跑)。
//
// 退出码:0 成功;1 执行出错(含读不到已提交账本、观察窗口的等待被打断);2 参数不合法、前置条件或证据不满足(含缺 -txlog-checked);
// 3 行已不在 PENDING,或读证据之后有人领过这一行(含观察窗口里被领过、证据变了),本次未做任何改动。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	_ "github.com/go-sql-driver/mysql"
	"github.com/zeromicro/go-zero/core/conf"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/zrpc"

	"guild/internal/config"
	"guild/internal/data"
	assetpb "proto/common/asset"
	databasepb "proto/common/database"
	dspb "proto/data_service"
	pb "proto/guild"
	"shared/assetop"
	"shared/authoritysql"
	"shared/clusterredis"
	"shared/dbplacement"
	"shared/drainproof"
	"shared/dsclient"
)

const (
	exitOK         = 0
	exitError      = 1
	exitRejected   = 2
	exitNotPending = 3
)

const (
	// resolveMinAge:只终结创建早于 30 分钟前的行(§5.23 第 1 条)。更新的行循环还在正常重试,
	// 人工插手只会和它抢同一行。
	resolveMinAge = 30 * time.Minute

	// resolveMinAttempts:只处理"反复 UNKNOWN"的行(§5.23 第 1 条)。一两次 UNKNOWN 可能是
	// 瞬时的信封 / 纪元问题;其它原因(玩家离线、背包满、战斗中)循环自己会收口,不该由人判结局。
	// -force 只跳过这一条。
	//
	// **口径(落地恢复,docs/design/landing-recovery-sync-digest.md §6.2)**:传输失败 / 超时(没拿到 scene 任何答复)
	// 现在按 RETRY、原因码 0 落库(go/shared/assetop/reconcile.go 的 rescheduleTransportFailure),last_outcome = 0
	// 只剩"scene 回了 UNKNOWN / 坏流号 / 投过之后成了毒行"这类要人看的行。
	// **残余盲区**:升级前由旧版写下的行,传输失败仍记 0,直到下一次投递把它改写 —— 只有这类旧行的 last_outcome = 0
	// 才可能是传输失败(scene 可能已经应用过、只是回包丢了,恢复后循环会自己终结,恰恰不该由人判)。列上分不出新旧,
	// 所以 printChecklist 第 0 步仍要求先确认 scene 可达、且 Loki 里循环仍在报 UNKNOWN 告警。
	// 本工具的判定行为不随之改变:仍只认 last_outcome = 0 且 attempts >= 10。
	resolveMinAttempts = 10

	// ledgerReadTimeout 是读一次已提交账本(data_service.GetPlayerAssetOpLedger)的上限。
	ledgerReadTimeout = 2 * time.Second

	listDefaultMinAgeMin = 60
	listDefaultLimit     = 50
	listMaxLimit         = 500

	// opTimeout 是一次 list / resolve 的总预算,resolve 另加观察窗口(withStore);Store 内部每条 SQL 另有自己的子预算
	// (读 1000ms、人工终结事务 2000ms),这里只防止整条命令挂住。
	opTimeout   = 15 * time.Second
	pingTimeout = 5 * time.Second

	// logServiceName 让审计日志与服务进程的日志在检索时分得开。
	logServiceName = "guild-assetopfix"
)

const usageText = `usage: assetopfix -f etc/guild.yaml list [-min-age-min 60] [-limit 50]
       assetopfix -f etc/guild.yaml resolve -op <op_id> -as applied|aborted -operator <name> -reason <basis> \
           -confirm <op_id> -txlog-checked [-force]

assetopfix finalizes stuck guild asset op (guild_asset_op) rows by hand (05-economy.md §5.23).

The only evidence is the player's committed asset ledger (player_store, read through data_service.GetPlayerAssetOpLedger), not the
transaction log: a log record is written to the audit outbox in the same transaction as the save, so it at most shows that the op was
committed; its absence does not prove that the op was never applied (the relay can lag, and scene can drop individual records).
  -as applied: the ledger records this seq as applied (in full) and the receipt matches this row's request;
  -as aborted: the ledger records it as rejected and the receipt matches; or the owner row is released, the ledger has never seen this
               seq, nobody holds the lease now and the last possible send was more than 30 minutes ago (if someone claims the row
               before finalizing, this run is void).
               Before finalizing on the latter ground, the tool waits one observation window on the local clock (twice
               AssetOp.LeaseMs, at least 1 minute) and reads the row and the ledger again; if the row was claimed or rescheduled
               meanwhile it does not finalize (exit code 3), just rerun.
  Rows the ledger cannot settle (slid out of the window, epoch mismatch, player still on a scene, partial grant) are never finalized.

resolve preconditions (any one unmet refuses and changes nothing):
  the row exists and is PENDING; it was created more than 30 minutes ago;
  last_outcome = UNKNOWN(0) and attempts >= 10 (-force skips only this one; evidence is still checked);
  the committed ledger supports the chosen outcome;
  -confirm equals -op (second confirmation);
  -txlog-checked is given (without it the tool prints the checklist and exits).

Note: transport failures and timeouts are stored as RETRY, so last_outcome = 0 means scene returned UNKNOWN (or bad stream / poison
row). Only rows written by the old version before the upgrade may still carry 0 for a transport failure (scene may have applied it
and only the reply was lost). yes in list only means the preconditions and evidence are met; before acting, still confirm per step 0
of the checklist that scene is reachable and the loop still raises the UNKNOWN alert.

Exit codes: 0 success; 1 execution error (including failing to read the committed ledger); 2 arguments, preconditions or evidence not
met; 3 the row is no longer PENDING or someone claimed it after the evidence was read, nothing changed.
`

// opStore 是工具用到的 GuildAssetStore 能力。抽成接口只为单测注入替身。
type opStore interface {
	GetOp(ctx context.Context, opID uint64) (data.AssetOpRow, bool, error)
	ListStuck(ctx context.Context, createdBeforeMs uint64, limit int) ([]data.AssetOpRow, error)
	ResolveManuallyIfQuiet(ctx context.Context, r assetop.ManualResolution, witness assetop.QuietWitness, nowMs uint64) (bool, error)
}

// toolDeps 是 list / resolve 的依赖:库、已提交账本、判「从未应用」要的安静间隔与观察窗口、时钟,以及观察窗口的等待。
// 时钟显式传入(withStore 给 time.Now):行够不够老、安静不安静、人工终结写下的时刻都按它算,单测用固定时钟。
// 等待同样显式传入(withStore 给 assetop.WaitManualObserveWindow,本机单调时钟),单测注入不真等的替身。
type toolDeps struct {
	store         opStore
	ledger        assetop.StoreLedgerReader
	quietGap      time.Duration
	observeWindow time.Duration
	now           func() time.Time
	sleep         func(ctx context.Context, d time.Duration) error
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run 是可测的入口:不调 os.Exit,返回退出码。
func run(args []string, stdout, stderr io.Writer) int {
	global := flag.NewFlagSet("assetopfix", flag.ContinueOnError)
	global.SetOutput(stderr)
	global.Usage = func() { fmt.Fprint(stderr, usageText) }
	configFile := global.String("f", "etc/guild.yaml", "guild service config file (the same one the service process uses)")
	drainPlan := global.String("maintenance-drain-plan", "", "path to this boot's formal maintenance drain runtime manifest")
	drainDir := global.String("maintenance-drain-dir", "", "this boot's fixed private drain directory")
	drainSHA := global.String("maintenance-drain-sha256", "", "fixed SHA256 of the runtime manifest file")
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitRejected
	}
	rest := global.Args()
	if len(rest) == 0 {
		global.Usage()
		return exitRejected
	}

	// 子命令参数先于连库解析:参数写错不该先去碰数据库。
	switch rest[0] {
	case "list":
		opts, ok := parseList(rest[1:], stderr)
		if !ok {
			return exitRejected
		}
		return withStore(*configFile, true, *drainPlan, *drainDir, *drainSHA, stderr, func(ctx context.Context, deps toolDeps) int {
			return runList(ctx, deps, opts, stdout, stderr)
		})
	case "resolve":
		opts, ok := parseResolve(rest[1:], stderr)
		if !ok {
			return exitRejected
		}
		return withStore(*configFile, false, *drainPlan, *drainDir, *drainSHA, stderr, func(ctx context.Context, deps toolDeps) int {
			return runResolve(ctx, deps, opts, stdout, stderr)
		})
	default:
		fmt.Fprintf(stderr, "Unknown subcommand %q\n\n", rest[0])
		global.Usage()
		return exitRejected
	}
}

// withStore 加载配置、按配置初始化日志、连 data_service、MySQL 与缓存 Redis,把依赖交给 fn,返回 fn 的退出码。
func withStore(configPath string, readOnly bool, plan, directory, digest string, stderr io.Writer, fn func(ctx context.Context, deps toolDeps) int) (result int) {
	var c config.Config
	// conf.Load 会跑 config.Validate(与服务进程同一套校验);其错误文案不含 DSN 原文。
	if err := conf.Load(configPath, &c); err != nil {
		fmt.Fprintf(stderr, "Failed to load configuration %s: %v\n", configPath, err)
		return exitError
	}
	// 共享 Redis 口令与服务进程同一来源(SharedRedisPasswordEnv):在 guild Pod 里跑时,ConfigMap 里只有变量名,口令在容器环境变量里。
	if err := c.ResolveSharedRedisPassword(os.LookupEnv); err != nil {
		fmt.Fprintf(stderr, "Failed to resolve the shared Redis password: %v\n", err)
		return exitError
	}
	// 按服务 yaml 的 Log 段初始化:部署环境若把日志落文件供采集,审计行也跟着进同一条管道。
	logConf := c.Log
	logConf.ServiceName = logServiceName
	if err := logx.SetUp(logConf); err != nil {
		fmt.Fprintf(stderr, "Failed to initialize logging: %v\n", err)
		return exitError
	}
	defer func() { _ = logx.Close() }()

	// 证据来源先接上:读不到已提交账本就没有任何结论可下,不必再去碰库。
	ledger, closeLedger, err := openLedger(c.DataServiceRpc)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	defer closeLedger()

	lease := time.Duration(c.AssetOp.LeaseMs) * time.Millisecond
	observeWindow := assetop.ManualObserveWindow(lease)
	budget := opTimeout
	if !readOnly {
		budget += observeWindow // resolve 按「从未应用」终结之前要先等满观察窗口(observeQuiet)
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	permission := authoritysql.Reader()
	var writer authoritysql.WriterConfig
	if !readOnly {
		var err error
		writer, err = authoritysql.LoadWriterConfig(os.Getenv)
		if err != nil {
			fmt.Fprintln(stderr, "NORMAL tool startup identity invalid:", err)
			return exitError
		}
		permission = authoritysql.Writer(writer)
		defer writer.Seal()
	}
	var runtime *drainproof.Runtime
	source, relay := drainproof.New(), drainproof.New()
	if plan != "" || directory != "" || digest != "" {
		if readOnly {
			fmt.Fprintln(stderr, "read-only list does not take part in the writer drain publication")
			return exitRejected
		}
		var err error
		runtime, err = drainproof.LoadRuntime(plan, directory, digest)
		if err != nil || runtime.Request.RunPhase >= databasepb.SqlWriterDrainRun_SQL_FROZEN || runtime.Seed("SOURCE") == nil || runtime.Seed("RELAY") == nil {
			fmt.Fprintln(stderr, "bounded NORMAL tool is missing same-boot SOURCE/RELAY originals")
			return exitError
		}
		if err = runtime.BindBoot(writer.InstanceID(), writer.WriterKey()); err != nil {
			fmt.Fprintln(stderr, err)
			return exitError
		}
	}
	accepted, err := source.Enter()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	source.CloseAdmission()
	store, closeDeps, err := openStore(ctx, c, permission, relay)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return exitError
	}
	completed := false
	defer func() {
		if !completed || result == exitError {
			source.Hold()
		}
		accepted()
		// 命令返回后仍等真实缓存重试结束，不能拿即将退出进程代替闭合报告。
		closeCtx, cancelClose := context.WithTimeout(context.Background(), opTimeout)
		defer cancelClose()
		if err := closeDeps(closeCtx); err != nil {
			source.Hold()
			fmt.Fprintln(stderr, "tool resource closure failed; keeping HOLD:", err)
			result = exitError
			return
		}
		if runtime != nil {
			if err := runtime.Write("SOURCE", source); err != nil {
				fmt.Fprintln(stderr, err)
				result = exitError
				return
			}
			if err := runtime.Write("RELAY", relay); err != nil {
				fmt.Fprintln(stderr, err)
				result = exitError
			}
		}
	}()
	// 判「从未应用」的安静间隔:assetop.ManualQuietFloor(30 分钟)与本服务重投租约取较大者,口径同 trade 工具。
	quietGap := assetop.ManualQuietGap(lease)
	result = fn(ctx, toolDeps{store: store, ledger: ledger, quietGap: quietGap, observeWindow: observeWindow, now: time.Now,
		sleep: assetop.WaitManualObserveWindow})
	completed = true
	return result
}

// openLedger 建 data_service 客户端读已提交账本(与服务进程的 Loop.Ledger 同一个适配器)。
// 没配 DataServiceRpc 就拒绝执行:没有账本就没有证据,流水不能顶替。
func openLedger(rpc zrpc.RpcClientConf) (*assetop.DataServiceLedger, func(), error) {
	if len(rpc.Endpoints) == 0 && rpc.Target == "" && rpc.Etcd.Key == "" {
		return nil, nil, errors.New("DataServiceRpc is not configured: the committed asset ledger cannot be read, refusing to run (transaction_log is not evidence)")
	}
	client, err := zrpc.NewClient(dsclient.Conf(rpc))
	if err != nil {
		return nil, nil, fmt.Errorf("connect data_service for the committed asset ledger: %w", err)
	}
	ledger := &assetop.DataServiceLedger{Client: dspb.NewDataServiceClient(client.Conn()), Timeout: ledgerReadTimeout}
	return ledger, func() { _ = client.Conn().Close() }, nil
}

// openStore 只建 MySQL + 缓存 Redis → GuildRepo → GuildAssetStore。
//
// Redis 连不上就拒绝执行(list 也一样,只为少一条分支):终结会改帮会资金与成员帮贡,
// 缓存失效失败时服务会继续按旧缓存显示,直到 Cache.DefaultTTL 过期。
// 后台缓存重试由同boot角色持有，真实返回后才关闭连接池。
func openStore(ctx context.Context, c config.Config, permission authoritysql.Permission, relay *drainproof.Session) (*data.GuildAssetStore, func(context.Context) error, error) {
	dsn, err := data.WithLockWaitTimeout(c.MySQL.DataSource)
	if err != nil {
		return nil, nil, err // 该错误本身不含 DSN 原文(DSN 带口令)
	}
	placementOptions, err := dbplacement.ForOneShot(ctx, c.MySQL.DbPlacement, data.DatabaseName)
	if err != nil {
		return nil, nil, err
	}
	db, err := authoritysql.Open(ctx, dsn, data.DatabaseName, authoritysql.Backend(c.MySQL.Backend), 2, permission, placementOptions...)
	if err != nil {
		return nil, nil, errors.New("open MySQL failed (the DSN contains the password, so the original error is not printed)")
	}
	pingCtx, cancelPing := context.WithTimeout(ctx, pingTimeout)
	defer cancelPing()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("connect MySQL (database %s) failed: %w", data.DatabaseName, err)
	}

	// 与服务进程同一个控制集群句柄(ControlRedis 段、同一套键策略):缓存失效脚本的两把键同 tag,集群下照样执行。
	redisConf := c.EffectiveControlRedis()
	rdb, err := clusterredis.New(redisConf, clusterredis.ControlClusterKeys)
	if err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("invalid ControlRedis config, refusing to run: %w", err)
	}
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		_ = rdb.Close()
		_ = db.Close()
		return nil, nil, fmt.Errorf("connect cache Redis (%s) failed, refusing to run (guild / member caches could not be invalidated after finalizing): %w",
			redisConf.Describe(), err)
	}

	repo := data.NewGuildRepo(rdb, db, c.Cache.DefaultTTL)
	if err := repo.BindPublication(relay); err != nil {
		_ = rdb.Close()
		_ = db.Close()
		return nil, nil, err
	}
	store, err := data.NewGuildAssetStore(repo)
	if err != nil {
		_ = rdb.Close()
		_ = db.Close()
		return nil, nil, fmt.Errorf("build GuildAssetStore failed: %w", err)
	}
	return store, func(closeCtx context.Context) error {
		frontier, publicationErr := repo.ClosePublication(closeCtx)
		if err := relay.WaitIdle(closeCtx); err != nil {
			return errors.Join(publicationErr, err)
		}
		if publicationErr != nil {
			relay.Hold()
		} else if err := relay.MergeSettled(frontier); err != nil {
			publicationErr = err
			relay.Hold()
		}
		redisErr, sqlErr := rdb.Close(), db.Close()
		if redisErr != nil || sqlErr != nil {
			relay.Hold()
		}
		relay.CloseAdmission()
		return errors.Join(publicationErr, redisErr, sqlErr, relay.Wait(closeCtx))
	}, nil
}

// ── 证据 ────────────────────────────────────────────────────────

// judge 拿这名玩家已提交的账本判这一行(判据在 assetop.JudgeManual,与 trade 的 assetopfix 同一份)。
// 还原不出请求(载荷缺失或解不开)就核不了收据;这一行本身已经损坏,投出去过什么也说不清,按证据不足处理,留给逐件核对。
func judge(snapshot assetop.StoreLedger, r data.AssetOpRow, nowMs uint64, quietGap time.Duration) (assetop.ManualVerdict, string) {
	op, err := r.AssetOp()
	if err != nil {
		return assetop.ManualVerdictNone, fmt.Sprintf("cannot rebuild the request to check its receipt: %v", err)
	}
	return assetop.JudgeManual(snapshot, manualRowOf(r, op), nowMs, quietGap)
}

// manualRowOf 是判定与终结 CAS 用到的行上事实:请求按 Claim 下发的原样重建(AssetOp),另外四列取行上的值。
// 只取见证(Witness / Matches)时 op 传零值:见证不看请求。
func manualRowOf(r data.AssetOpRow, op assetop.Op) assetop.ManualRow {
	return assetop.ManualRow{Op: op, LastReason: r.LastReason, LeaseUntilMs: r.LeaseUntilMs, LastSendMs: r.LastSendMs, Attempts: r.Attempts}
}

// quietResolver 把 assetop.ResolveManually 接到安静 CAS 上:终结只在读证据之后没人领过这一行时成立。
type quietResolver struct {
	store   opStore
	witness assetop.QuietWitness
}

func (q quietResolver) ResolveManually(ctx context.Context, r assetop.ManualResolution, nowMs uint64) (bool, error) {
	return q.store.ResolveManuallyIfQuiet(ctx, r, q.witness, nowMs)
}

// ── list ────────────────────────────────────────────────────────

type listOptions struct {
	minAgeMin int
	limit     int
}

func parseList(args []string, stderr io.Writer) (listOptions, bool) {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	minAge := fs.Int("min-age-min", listDefaultMinAgeMin, "only list PENDING rows created more than this many minutes ago")
	limit := fs.Int("limit", listDefaultLimit, fmt.Sprintf("maximum rows to list (1..%d)", listMaxLimit))
	if err := fs.Parse(args); err != nil {
		return listOptions{}, false
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "list does not accept positional arguments: %v\n", fs.Args())
		return listOptions{}, false
	}
	if *minAge < 0 {
		fmt.Fprintf(stderr, "-min-age-min must not be negative (got %d)\n", *minAge)
		return listOptions{}, false
	}
	if *limit < 1 || *limit > listMaxLimit {
		fmt.Fprintf(stderr, "-limit must be within [1, %d] (got %d)\n", listMaxLimit, *limit)
		return listOptions{}, false
	}
	return listOptions{minAgeMin: *minAge, limit: *limit}, true
}

func runList(ctx context.Context, deps toolDeps, o listOptions, stdout, stderr io.Writer) int {
	now := deps.now()
	nowMs := uint64(now.UnixMilli())
	createdBeforeMs := uint64(now.Add(-time.Duration(o.minAgeMin) * time.Minute).UnixMilli())
	rows, err := deps.store.ListStuck(ctx, createdBeforeMs, o.limit)
	if err != nil {
		fmt.Fprintf(stderr, "Failed to list unresolved rows: %v\n", err)
		return exitError
	}
	if len(rows) == 0 {
		fmt.Fprintf(stdout, "No PENDING rows created more than %d minutes ago\n", o.minAgeMin)
		return exitOK
	}

	// 每名玩家读一次已提交账本。读不到的行 evidence 记 error、不可终结,命令以 1 退出,别把残缺的表当完整结论。
	ledgers := make(map[uint64]assetop.StoreLedger)
	readFailed := false
	// 表头与取值只用 ASCII:tabwriter 按字符数对齐,中文双宽字符会把列挤歪。
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "op_id\tplayer_id\tguild_id\tstream\tepoch\tseq\tkind\tattempts\tlast_outcome\tlast_reason\tage_min\tevidence\tallowed\tresolvable")
	for _, r := range rows {
		evidence, allowed, resolvable := "error", "none", "no"
		snapshot, ok := ledgers[r.PlayerID]
		if !ok {
			snapshot, err = deps.ledger.ReadStoreLedger(ctx, r.PlayerID)
			if err == nil {
				ledgers[r.PlayerID] = snapshot
				ok = true
			} else {
				readFailed = true
				fmt.Fprintf(stderr, "Failed to read the committed asset ledger of player_id=%d (op_id=%d): %v\n", r.PlayerID, r.OpID, err)
			}
		}
		if ok {
			v, _ := judge(snapshot, r, nowMs, deps.quietGap)
			evidence, allowed, resolvable = v.String(), v.AllowedAs(), resolvableLabel(r, v, nowMs)
		}
		fmt.Fprintf(tw, "%d\t%d\t%d\t%d\t%d\t%d\t%s\t%d\t%d\t%d\t%d\t%s\t%s\t%s\n",
			r.OpID, r.PlayerID, r.GuildID, r.Stream, r.StreamEpoch, r.Seq, r.Kind,
			r.Attempts, r.LastOutcome, r.LastReason, ageMinutes(r.CreatedMs, nowMs), evidence, allowed, resolvable)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(stderr, "Output failed: %v\n", err)
		return exitError
	}
	fmt.Fprintf(stdout, "\n%d rows total. evidence comes from the committed asset ledger in player_store (data_service.GetPlayerAssetOpLedger); "+
		"transaction_log is only a lead. allowed = the only -as the evidence supports. resolvable: yes = row preconditions and evidence both met; "+
		"force = only missing the repeated UNKNOWN condition, add -force when manual intervention is required (evidence is still required); "+
		"no = cannot finalize manually with this tool.\n", len(rows))
	// 传输失败按 RETRY 落库;只有升级前旧版写下的行,last_outcome=0 才可能是传输失败,列上分不出新旧(见 resolveMinAttempts 注释)。
	fmt.Fprintln(stdout, "Note: transport failures / timeouts are stored as RETRY, so last_outcome=0 means scene returned UNKNOWN (or bad stream / poison row); "+
		"only rows last written before the upgrade may still carry 0 for a transport failure (scene may have applied the command but response was lost; loop will finalize after scene recovers). "+
		"yes does not mean manual finalization is appropriate: first confirm the scene node is reachable and Loki still reports \"Scene returned UNKNOWN; not finalizing ... op_id=<id>\".")
	if readFailed {
		fmt.Fprintln(stderr, "Some committed ledgers could not be read; their rows are marked evidence=error and are not resolvable.")
		return exitError
	}
	return exitOK
}

// resolvableLabel 合并行级前置与证据:证据不支持任何结局时一律 no。
func resolvableLabel(r data.AssetOpRow, v assetop.ManualVerdict, nowMs uint64) string {
	switch {
	case v.AllowedAs() == "none":
		return "no"
	case checkResolvable(r, nowMs, false) == nil:
		return "yes"
	case checkResolvable(r, nowMs, true) == nil:
		return "force"
	default:
		return "no"
	}
}

// ── resolve ─────────────────────────────────────────────────────

type resolveOptions struct {
	opID         uint64
	as           string
	final        assetop.Status
	operator     string
	reason       string
	txlogChecked bool
	force        bool
}

func parseResolve(args []string, stderr io.Writer) (resolveOptions, bool) {
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	opID := fs.Uint64("op", 0, "op_id to finalize")
	as := fs.String("as", "", "outcome judged by hand: applied (the committed ledger proves it applied) or aborted (the committed ledger proves it was rejected or never applied)")
	operator := fs.String("operator", "", "operator name (written to resolved_by, at most 64 characters)")
	reason := fs.String("reason", "", "basis of the judgment (written to resolve_reason, at most 191 characters), e.g. the ticket number and the ledger evidence conclusion")
	confirm := fs.Uint64("confirm", 0, "second confirmation: must equal -op")
	txlogChecked := fs.Bool("txlog-checked", false, "the checklist has been worked through (the conclusion rests on the committed ledger the tool reads; the transaction log is only a lead)")
	force := fs.Bool("force", false, "skip the \"last_outcome=UNKNOWN and attempts>=10\" precondition (the other preconditions and the evidence are still checked)")
	if err := fs.Parse(args); err != nil {
		return resolveOptions{}, false
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "resolve does not accept positional arguments: %v\n", fs.Args())
		return resolveOptions{}, false
	}

	o := resolveOptions{
		opID:         *opID,
		as:           *as,
		operator:     *operator,
		reason:       *reason,
		txlogChecked: *txlogChecked,
		force:        *force,
	}
	if o.opID == 0 {
		fmt.Fprintln(stderr, "Missing -op")
		return resolveOptions{}, false
	}
	final, ok := finalStatusOf(o.as)
	if !ok {
		fmt.Fprintf(stderr, "-as must be applied or aborted (got %q)\n", o.as)
		return resolveOptions{}, false
	}
	o.final = final
	if strings.TrimSpace(o.operator) == "" {
		fmt.Fprintln(stderr, "Missing -operator: manual finalization must record the operator")
		return resolveOptions{}, false
	}
	// 操作人按 %s 进审计行:带换行 / 控制字符就能伪造出第二条 [AssetOpManual],所以直接拒绝。
	// 长度上限(64 / 191)由 assetop.ResolveManually 统一校验,这里不再抄一份。
	if hasControl(o.operator) {
		fmt.Fprintln(stderr, "-operator must not contain newlines or control characters")
		return resolveOptions{}, false
	}
	if strings.TrimSpace(o.reason) == "" {
		fmt.Fprintln(stderr, "Missing -reason: manual finalization must state its evidence")
		return resolveOptions{}, false
	}
	if *confirm != o.opID {
		fmt.Fprintf(stderr, "Confirmation failed: -confirm(%d) must equal -op(%d)\n", *confirm, o.opID)
		return resolveOptions{}, false
	}
	return o, true
}

// finalStatusOf 只开放两种人工结局(裁决 E):REJECTED 是 scene 的判定、APPLIED_PARTIAL 需要逐件核对,
// 都不是"读账本得出有 / 没有"能给出的结论。
func finalStatusOf(as string) (assetop.Status, bool) {
	switch as {
	case "applied":
		return assetop.StatusApplied, true
	case "aborted":
		return assetop.StatusAborted, true
	default:
		return 0, false
	}
}

func runResolve(ctx context.Context, deps toolDeps, o resolveOptions, stdout, stderr io.Writer) int {
	row, found, err := deps.store.GetOp(ctx, o.opID)
	if err != nil {
		fmt.Fprintf(stderr, "Failed to read op_id=%d: %v\n", o.opID, err)
		return exitError
	}
	if !found {
		fmt.Fprintf(stderr, "op_id=%d does not exist\n", o.opID)
		return exitRejected
	}
	nowMs := uint64(deps.now().UnixMilli())
	if err := checkResolvable(row, nowMs, o.force); err != nil {
		fmt.Fprintf(stderr, "Refusing to finalize op_id=%d: %v\n", o.opID, err)
		return exitRejected
	}

	// 证据:读这名玩家已提交的账本。读的是行之后的状态,中间的变化由观察窗口的复核(只「从未应用」)与终结的 CAS 兜住。
	snapshot, err := deps.ledger.ReadStoreLedger(ctx, row.PlayerID)
	if err != nil {
		fmt.Fprintf(stderr, "Failed to read the committed asset ledger of player_id=%d (data_service.GetPlayerAssetOpLedger); no changes made: %v\n", row.PlayerID, err)
		return exitError
	}
	v, detail := judge(snapshot, row, nowMs, deps.quietGap)
	if !v.Allows(o.final) {
		fmt.Fprintf(stderr, "Refusing to finalize op_id=%d as %s: %s\n", o.opID, o.as, assetop.DescribeManualEvidence(v, detail))
		return exitRejected
	}
	if !o.txlogChecked {
		printChecklist(stderr, row, v, detail)
		return exitRejected
	}

	// 前置检查、读证据与下面的 CAS 之间,循环可能已经领过或终结了这一行:安静 CAS(WHERE status=PENDING 且
	// lease_until_ms / last_send_ms 仍是读行时的值)会落空、返回 false,不会重复入账,也不会和一次刚开始的投递抢结局。
	// 见证带着 attempts;SQL 补上 attempts 条件之前,只有观察窗口的复核比它(asset_store.go 2026-11-26 待补)。
	witness := manualRowOf(row, assetop.Op{}).Witness()
	// 「从未应用」的安静是拿本机的钟判的,先等满观察窗口再复核;applied / rejected 有账本里的收据作证,不用等。
	refusal := ""
	if v == assetop.ManualVerdictNeverApplied {
		// 复核通过时换成第二次读到的见证:跨窗口允许 attempts 变(只领没发的重排),条件写紧跟着这次读(assetop.LeaseAndSendUnchanged)。
		witness, refusal, err = observeQuiet(ctx, deps, row, witness, stderr)
	}
	finalized := false
	if err == nil && refusal == "" {
		finalized, err = assetop.ResolveManually(ctx, quietResolver{store: deps.store, witness: witness}, assetop.ManualResolution{
			OpID:     o.opID,
			Final:    o.final,
			Operator: o.operator,
			Reason:   o.reason,
		}, nil, deps.now)
	}

	// 审计行无论成败都打(ERROR 级确保进日志检索),并原样打到 stdout 供贴进运维工单。
	// 末尾带证据与 force:凭什么判的、跳过了哪条前置,事后追责必须看得到。
	audit := fmt.Sprintf("[AssetOpManual] operator=%s op_id=%d player_id=%d stream=%d seq=%d kind=%d as=%s reason=%q evidence=%s evidence_source=player_store finalized=%v force=%v",
		o.operator, row.OpID, row.PlayerID, row.Stream, row.Seq, row.Kind, o.as, o.reason, v, finalized, o.force)
	logx.Error(audit)
	fmt.Fprintln(stdout, audit)

	if err != nil {
		logx.Errorf("[AssetOpManual] op_id=%d manual finalization failed: %v", o.opID, err)
		fmt.Fprintf(stderr, "Manual finalization failed op_id=%d: %v\n", o.opID, err)
		return exitError
	}
	if refusal != "" {
		logx.Errorf("[AssetOpManual] op_id=%d not finalized after the observation window: %s", o.opID, refusal)
		fmt.Fprintf(stdout, "op_id=%d not finalized: %s; no changes made (rerun to re-check the evidence; do not adjust the ledger manually)\n", o.opID, refusal)
		return exitNotPending
	}
	if !finalized {
		fmt.Fprintf(stdout, "op_id=%d is no longer PENDING, or it was claimed after the evidence was read; no changes made "+
			"(rerun to re-check the evidence; do not adjust the ledger manually)\n", o.opID)
		return exitNotPending
	}
	fmt.Fprintf(stdout, "op_id=%d manually finalized as %s. Attach the [AssetOpManual] audit line above to the operations ticket.\n", o.opID, o.as)
	return exitOK
}

// observeQuiet 是按「从未应用」终结之前的观察窗口(为什么要等、为什么等这么久就够,见 assetop.ManualObserveWindow):
// 在本机单调时钟上等满窗口,再读一次行与已提交账本。行仍是 PENDING、见证对得上、账本重判仍是 never_applied,回 ("", nil);
// 否则回不终结的原因。err 是等待被打断或重读失败,同样什么都没改。
func observeQuiet(ctx context.Context, deps toolDeps, row data.AssetOpRow, witness assetop.QuietWitness, stderr io.Writer) (assetop.QuietWitness, string, error) {
	fmt.Fprintf(stderr, "Evidence is never_applied, judged against this machine's clock; waiting %v on the local monotonic clock, then re-reading "+
		"the row and the committed ledger (a delivery in flight when the evidence was read settles within its lease, whatever the clocks say)\n", deps.observeWindow)
	if err := deps.sleep(ctx, deps.observeWindow); err != nil {
		return witness, "", fmt.Errorf("observation window interrupted, no changes made: %w", err)
	}
	// 先读行、后读账本:读账本时还在途的投递,它的领取在读行时就已改了租约。
	again, found, err := deps.store.GetOp(ctx, row.OpID)
	if err != nil {
		return witness, "", fmt.Errorf("re-read the row after the observation window, no changes made: %w", err)
	}
	againRow := manualRowOf(again, assetop.Op{})
	if !found || again.Status != pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING || !witness.LeaseAndSendUnchanged(againRow) {
		return witness, "the row was claimed, sent or finalized during the observation window", nil
	}
	snapshot, err := deps.ledger.ReadStoreLedger(ctx, again.PlayerID)
	if err != nil {
		return witness, "", fmt.Errorf("re-read the committed asset ledger of player_id=%d after the observation window, no changes made: %w", again.PlayerID, err)
	}
	if v, detail := judge(snapshot, again, uint64(deps.now().UnixMilli()), deps.quietGap); v != assetop.ManualVerdictNeverApplied {
		return witness, "the evidence is no longer never_applied after the observation window: " + assetop.DescribeManualEvidence(v, detail), nil
	}
	return againRow.Witness(), "", nil
}

// checkResolvable 是 resolve 的行级前置条件(§5.23 第 1 条)。force 只跳过"反复 UNKNOWN"这一条;证据另由 judge 判。
func checkResolvable(r data.AssetOpRow, nowMs uint64, force bool) error {
	if r.Status != pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING {
		return fmt.Errorf("status=%s, not PENDING: a finalized row can no longer be resolved manually", r.Status)
	}
	if r.CreatedMs+uint64(resolveMinAge/time.Millisecond) > nowMs {
		return fmt.Errorf("created %d minutes ago, younger than %v: the loop is still retrying this new row normally and manual intervention would only race with it",
			ageMinutes(r.CreatedMs, nowMs), resolveMinAge)
	}
	if force {
		return nil
	}
	unknown := uint32(assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN)
	if r.LastOutcome != unknown || r.Attempts < resolveMinAttempts {
		return fmt.Errorf("last_outcome=%d attempts=%d: only rows that keep ending UNKNOWN (last_outcome=%d and attempts >= %d) are handled; "+
			"the loop settles other causes (player offline, bag full, in combat) on its own, add -force when manual intervention is really needed (evidence is still checked)",
			r.LastOutcome, r.Attempts, unknown, resolveMinAttempts)
	}
	return nil
}

// printChecklist 打印核对清单。证据已由工具读出(只读已提交账本),这里给人的是确认步骤,不是让人凭流水下结论。
func printChecklist(w io.Writer, r data.AssetOpRow, v assetop.ManualVerdict, detail string) {
	fmt.Fprintln(w, "-txlog-checked missing; no changes made. Complete these checks first:")
	fmt.Fprintf(w, "  Row: op_id=%d player_id=%d guild_id=%d stream=%d(%s) epoch=%d seq=%d kind=%s attempts=%d last_outcome=%d last_reason=%d\n",
		r.OpID, r.PlayerID, r.GuildID, r.Stream, r.Stream, r.StreamEpoch, r.Seq, r.Kind, r.Attempts, r.LastOutcome, r.LastReason)
	fmt.Fprintf(w, "  Evidence: %s\n", assetop.DescribeManualEvidence(v, detail))
	// 第 0 步必须排在最前:传输失败已按 RETRY 落库,但升级前旧版写下的行 last_outcome=0 仍可能是传输失败 / 超时,
	// 列上分不出新旧(见 resolveMinAttempts 注释)。
	fmt.Fprintf(w, "  0. Confirm scene actually returned UNKNOWN: the player's scene node is reachable and recent loop logs in Loki still report "+
		"\"[AssetOp] Scene returned UNKNOWN; not finalizing op_id=%d\". Transport failures / timeouts are stored as RETRY, but a row last written "+
		"before the upgrade may still carry last_outcome=0 for one -- scene may have applied such rows but response was lost; "+
		"the loop will finalize after scene recovery, do not finalize manually\n", r.OpID)
	fmt.Fprintf(w, "  1. Check guild [AssetOp] logs in Loki: op_id=%d / corr=%d (included in every delivery, reschedule, and warning)\n", r.OpID, r.OpID)
	fmt.Fprintf(w, "  2. transaction_log rows with correlation_id=%d are only leads, not evidence: scene emits them when it changes memory, before the save "+
		"commits, and drops them when the Kafka send fails. A row does not prove the change was committed (crash before save, deterministic save "+
		"rejection); a missing row does not prove it was not applied. The conclusion comes from the committed ledger above.\n", r.OpID)
	fmt.Fprintf(w, "  3. Conclusion supported by the evidence: -as %s\n", v.AllowedAs())
	switch r.Kind {
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_DONATE:
		fmt.Fprintf(w, "  This row is a donation: applied = guild funds +%d, donor contribution +%d (only orphan count if guild dissolved); aborted = refund today's donation count\n",
			r.FundsDelta, r.ContributionDelta)
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_SHOP:
		fmt.Fprintf(w, "  This row is a shop exchange: applied = contribution unchanged (deducted on order); aborted = refund contribution %d and purchase-limit count\n",
			r.ContributionDelta)
	default:
		fmt.Fprintf(w, "  This row kind=%s: state only, no counterpart ledger update\n", r.Kind)
	}
	fmt.Fprintln(w, "After checking, rerun the same command with -txlog-checked. If the row is claimed again before the finalization commits, it is not finalized (exit 3); rerun to re-read the evidence.")
}

func ageMinutes(createdMs, nowMs uint64) uint64 {
	if nowMs <= createdMs {
		return 0
	}
	return (nowMs - createdMs) / uint64(time.Minute/time.Millisecond)
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}
