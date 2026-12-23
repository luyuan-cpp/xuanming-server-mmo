<#
.SYNOPSIS
    Unified Go micro-service launcher for local Windows development.

.DESCRIPTION
    Starts one, several, or all implemented go-zero services in the go/ directory.
    Each service runs as a separate background process; a stop command terminates them.

.PARAMETER Command
    start   – build & launch selected services (default: all)
    stop    – gracefully stop running services launched by this script
              (Ctrl+C to each instance's console, force-kill the process tree on timeout)
    status  – show which services are currently running
    list    – print the available service catalogue
    build   – compile native binaries for selected services -> bin\go_services\
    migrate – 本机 MySQL 档(-LocalMySQL)为 match / guild 建表后退出,须先于常驻进程
    plan-instances – 不起进程,把各实例的派生配置与实际端口写到 -InstancePlanOutput(本机写者启动目录生成器用)

.PARAMETER Services
    Comma-separated service names to start (e.g. "login,db").
    Defaults to all implemented services.

.PARAMETER ForceStop
    stop 时跳过 Ctrl+C,直接用 taskkill /T /F 强杀进程树(旧行为,对服务而言等同崩溃)。
    默认不加:先向每个实例的控制台投递 Ctrl+C 让服务走自己的优雅停机,超时再强杀进程树。

.PARAMETER StopTimeoutSeconds
    stop 时 Ctrl+C 之后等待实例自行退出的秒数。>0 时覆盖所有服务;
    默认 0 = 按服务取值(目录键 StopTimeoutSeconds,db 为 35,未写的服务为 25)。

.PARAMETER LocalMySQL
    本机 MySQL 兼容档。为 db 与 match 派生运行配置并把档位改成 mysql；只接受回环 SQL 地址。
    不改源配置或其他服务，默认关闭。

.EXAMPLE
    # Start every implemented Go service
    pwsh -File tools/scripts/go_services.ps1 -Command start

    # Start only login and db
    pwsh -File tools/scripts/go_services.ps1 -Command start -Services login,db

    # Check what's running
    pwsh -File tools/scripts/go_services.ps1 -Command status

    # Stop all services launched by this script
    pwsh -File tools/scripts/go_services.ps1 -Command stop

    # 只停 db,Ctrl+C 后最多等 60 秒;或者跳过优雅停直接强杀
    pwsh -File tools/scripts/go_services.ps1 -Command stop -Services db -StopTimeoutSeconds 60
    pwsh -File tools/scripts/go_services.ps1 -Command stop -Services db -ForceStop
#>
param(
    [Parameter(Mandatory = $true)]
    [ValidateSet("start", "start-exe", "stop", "stop-and-report", "signal-only", "status", "list", "build", "migrate", "plan-instances")]
    [string]$Command,

    [string[]]$Services = @(),

    # Per-service instance counts for local multi-open. Accepts either:
    #   * hashtable (in-session use):   -Counts @{ login = 2; scene_manager = 2 }
    #   * string list (pwsh -File):     -Counts login=2,scene_manager=2
    # Service name keys must match the catalogue. Count <= 1 means single instance
    # (uses the original etc/<svc>.yaml). Count > 1 generates derived yaml files
    # under run/etc/go_services/<svc>_<i>.yaml with ListenOn port = base + (i-1).
    # 'db' can run several instances too: it only serves PlayerStore gRPC, and write ownership is fenced per player in SQL (player_store owner_epoch).
    [object]$Counts = @{},

    # Base port offset between instances. The N-th instance (1-based) listens on
    # base + (i-1) * PortStride. Default 1 keeps ports densely packed.
    [int]$PortStride = 1,

    # Disable tier-staged startup (parallel launch like before). Pass when you
    # know dependencies are already satisfied or you want maximum parallelism.
    [switch]$NoTier,

    # Per-tier readiness budget (seconds) when staged startup is enabled. Soft
    # gate: probe TCP LISTEN on each instance port; warn-and-continue on timeout.
    [int]$TierReadySeconds = 10,

    [switch]$LocalMySQL,

    # Local multi-zone launch. When > 0:
    #   * Instance keys are prefixed with 'z<Zone>_' so a second zone can coexist
    #     in the same PID file (e.g. z1_login_1, z2_login_1).
    #   * A derived yaml is materialized at run/etc/go_services/z<Zone>_<svc>[_<i>].yaml
    #     with `ZoneId: N` rewritten and `ListenOn` port shifted by (Zone-1)*ZonePortShift
    #     to avoid TCP port collisions.
    #   * `db` is launched once per zone by default since each
    #     zone owns its own MySQL DB; pass -Counts db=N to run several per zone
    #     (scene discovers them under PlayerStoreNodeService.rpc; any of them can serve any player of the zone).
    # Zone=0 (default) keeps legacy single-zone behaviour.
    [int]$Zone = 0,

    # Port offset between zones (Zone N port = base + (Zone-1) * ZonePortShift).
    # Default 1000 keeps zones cleanly separated even with PortStride=1.
    [int]$ZonePortShift = 1000,

    # 显式给本区的端口偏移,替代 (Zone-1)*ZonePortShift;-1 = 没给,仍用原公式。区号本身不变。
    # 语义区号(如 990017)代入原公式会越界,又没有现成的固定配置 producer 时用它;生成目录和启动必须传同一个值。
    [int]$ZonePortOffset = -1,

    # stop:跳过 Ctrl+C 直接强杀进程树(旧行为)。见 Invoke-Stop 头注释。
    [switch]$ForceStop,

    # stop:Ctrl+C 后等待优雅退出的秒数,>0 时覆盖所有服务;0 = 按目录键 StopTimeoutSeconds(缺省 25)。
    [int]$StopTimeoutSeconds = 0,
    [string]$MaintenancePlanPath = "",
    [string]$StopReportPath = "",
    [int]$SignalProcessId = 0,
    [string]$MaintenanceDrainPlan = "",
    [string]$MaintenanceDrainDir = "",
    [string]$MaintenanceDrainSha256 = "",
    # plan-instances 的输出文件(绝对路径),见 Invoke-PlanInstances。
    [string]$InstancePlanOutput = "",

    # 多区混合拓扑下(如 start_game.ps1 默认 3 区):保留 DataServiceRpc.Etcd.Key=dataservice.rpc 不加 .z<Zone> 后缀,
    # 让各区独立部署的 db / scene_manager / login 共享唯一的全局 data_service 实例,其余 zone-scoped 键仍按 .z<Zone> 隔离。
    [switch]$SharedDataService
)

$ErrorActionPreference = "Stop"
if ($LocalMySQL -and $Command -notin @('start', 'start-exe', 'migrate', 'plan-instances')) {
    throw '-LocalMySQL 只用于本地 start/start-exe/migrate/plan-instances，不用于构建或部署。'
}
if ($ZonePortOffset -lt -1) { throw '-ZonePortOffset must be 0 or greater; omit it to use (Zone-1)*ZonePortShift.' }
if ($ZonePortOffset -ge 0 -and $Zone -le 0) { throw '-ZonePortOffset requires -Zone.' }

$ScriptDir  = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot   = Resolve-Path (Join-Path $ScriptDir "..\..")
$GoRoot     = Join-Path $RepoRoot "go"
# Runtime artifacts (logs, pid files) live under run/, kept separate from
# build outputs in bin/. See docs/ops/log-management.md.
$RunDir     = Join-Path $RepoRoot "run"
$PidFile    = Join-Path $RunDir   "pids\go_services.pid.json"
$LogDir     = Join-Path $RunDir   "logs\go_services"
# Legacy fallback (older pid files written under bin/ before the run/ split).
$LegacyPidFile = Join-Path $RepoRoot "bin\go_services.pid.json"
# Built Go binaries still ship under bin/go_services\ alongside the C++ exes
# because that directory is the runtime working dir for local launches.
$GoBinDir   = Join-Path $RepoRoot "bin\go_services"

# 资产通道(docs/design/guild-phase2/04-asset-channel.md §4.32)的本机开发密钥来源。
# guild 用 MMORPG_ASSET_OP_SECRET_GUILD 签名、scene 用同名变量验签,值必须一致,否则每一次资产 RPC
# 都回 27008(AssetAuthFailed)。密钥值不写进仓库,见该文件的说明;用法见 Start-ServiceInstance。
. (Join-Path $ScriptDir "lib\assetop_dev_secret.ps1")
. (Join-Path $ScriptDir "lib\account_directory_dev_secret.ps1")
# 全球匹配链路(探测 / 终局 / 投榜 / 入箱 / 活动取消)的本机开发密钥,按服务只给各自那几把;用法见 Start-ServiceInstance。
. (Join-Path $ScriptDir "lib\match_dev_secret.ps1")
. (Join-Path $ScriptDir "lib\release_common.ps1")
. (Join-Path $ScriptDir "lib\tcp_listeners.ps1")
# 邮件 MailAdmin admin 生产者签名密钥(docs/design/mail-system.md §2.3)的本机开发值来源:只注入给 mail,用法见 Start-ServiceInstance。
# 令牌值不写进仓库,见该文件的说明(run/secrets/mail-admin-producer-dev.env;robot / mailadmin CLI 在自己的 shell 里按同一文件取值)。
. (Join-Path $ScriptDir "lib\mail_admin_dev_token.ps1")
# 邮件、排行榜其余生产者签名密钥的本机开发值,按服务只给各自那几把。
. (Join-Path $ScriptDir "lib\producer_dev_secret.ps1")
# 角色护栏(docs/design/horizontal-scale-logical-db.md §3.3)的本机开发密钥,按服务只给各自那几把;用法见 Start-ServiceInstance。
. (Join-Path $ScriptDir "lib\role_fence_dev_secret.ps1")
. (Join-Path $ScriptDir "lib\gate_identity_environment.ps1")
. (Join-Path $ScriptDir "lib\previous_run_log_archive.ps1")
# 本次启动前,同一实例上一轮的日志挪到这里;真有文件要挪时才建目录。目录名的来历见 Get-PreviousRunLogArchiveStamp。
$LogArchiveDir = Join-Path $LogDir ("archive\" + (Get-PreviousRunLogArchiveStamp))

# ── Service catalogue ────────────────────────────────────────────────
# Order matters: infrastructure-layer services first, then domain services.
# Each entry:
#   Dir         relative path under go/
#   Entry       main .go file (used by `go run` and `go build`)
#   Port        base ListenOn port (instance #i listens on Port + (i-1)*PortStride)
#   Desc        human-readable description
#   ConfigFlag  command-line flag the entry uses to override the config path (every Go service uses -f)
#   ConfigFile  default config file path relative to the service Dir
#   AllowMultiInstance  $false to forbid -Counts > 1 (no service needs it today; db became multi-instance safe in 2026-10)
#   Tier        startup ordering bucket. Lower tiers are launched and (softly)
#               wait for TCP LISTEN before the next tier. ONLY used by the local
#               dev launcher to avoid first-boot dial races. Runtime services do
#               not see this; they still discover endpoints via etcd (so rolling
#               upgrades / hot updates / canary releases are unaffected).
#               Tier 0 = infra-adjacent (db, data_service)
#               Tier 1 = scene_manager (depended by player_locator), client_rpc_router (gate 的唯一 gRPC 目标),
#                        chat (TiDB权威、会话身份只认 gate 签名原件、etcd发现),以及 trade / friend / player_inbox / mail / rank 等全局服务
#                        (依赖 Tier 0 的 data_service 号段 / 归属区查询时都是 NonBlock 拨号)
#               Tier 2 = player_locator (depended by login)
#               Tier 3 = login (top of the dial chain)
#   StopTimeoutSeconds  可选。stop 时 Ctrl+C 之后等该服务自行退出的秒数,超时强杀进程树;不写取 25
#               (盖住 chat / trade / friend / guild lifecycle 的 24s 硬截止)。-StopTimeoutSeconds >0 时整体覆盖。
#               db 取 35:存盘 RPC 的服务端预算是 12s(etc/db.yaml MethodTimeouts),在途的 SavePlayer / LoadAndClaim
#               要能跑完,比其它服务留得宽;K8s 侧对应 45s 宽限减 5s preStop。
#               超时被强杀不丢已提交的数据:提交点在 SQL 事务,没回包的存盘结局未知,由 scene 按序号重发(同序号幂等)。
$ServiceCatalogue = [ordered]@{
    mail = @{ Dir = "mail"; Entry = "mail.go"; Port = 50900; Desc = "Mail (global authoritative mailbox + attachment delivery)"; ConfigFlag = "-f"; ConfigFile = "etc/mail.yaml"; AllowMultiInstance = $true; Tier = 1 }
    rank = @{ Dir = "rank"; Entry = "rank.go"; Port = 51100; Desc = "Rank (global generations, freeze and rewards)"; ConfigFlag = "-f"; ConfigFile = "etc/rank.yaml"; AllowMultiInstance = $true; Tier = 1 }
    # 按包构建/运行:payment.go 依赖同目录 channels.go。本机要先设 COMMERCE_PAYMENT_SECRET(与商城同值)和 PAYMENT_DEVPAY_SECRET(docs/design/payment-recharge.md 22.9)。
    payment = @{ Dir = "payment"; Entry = "."; Port = 51200; Desc = "Payment (real-money channels, callbacks, mall sync)"; ConfigFlag = "-f"; ConfigFile = "etc/payment.yaml"; AllowMultiInstance = $true; Tier = 1 }
    # 按包构建/运行:db.go 依赖同目录 player_store_wiring.go,单文件 go build 找不到 newPlayerStoreServer。
    db              = @{ Dir = "db";              Entry = ".";                        Port = 6000;  Desc = "DB (PlayerStore gRPC + TiDB)";      ConfigFlag = "-f";            ConfigFile = "etc/db.yaml";                    AllowMultiInstance = $true;  Tier = 0; StopTimeoutSeconds = 35 }
    data_service    = @{ Dir = "data_service";    Entry = "data_service.go";          Port = 9000;  Desc = "Data Service (global directory + id issuer)"; ConfigFlag = "-f";            ConfigFile = "etc/data_service.yaml";          AllowMultiInstance = $true;  Tier = 0 }
    # Base ports for the zRPC services were originally 50000/50200 but Windows
    # reserves dynamic-port ranges that frequently land on 50000-50171 and a
    # few apps (Manager.exe in dev environments) reuse 50200. Zone 1 (= base
    # + 0 shift) would otherwise fail with "An attempt was made to access a
    # socket in a way forbidden by its access permissions" or silent bind
    # failures. 53000/53200 sit safely above all observed Windows excluded
    # ranges (49728-49927, 50000-50171, 51573-51872) and below 60300 used by
    # scene_manager, so zones 1-4 each get a clean 1000-port slot.
    player_locator  = @{ Dir = "player_locator";  Entry = "player_locator.go";        Port = 53200; Desc = "Player Locator (Redis cache)";    ConfigFlag = "-f";            ConfigFile = "etc/player_locator.yaml";        AllowMultiInstance = $true;  Tier = 2 }
    login           = @{ Dir = "login";           Entry = "login.go";                 Port = 53000; Desc = "Login (gRPC + etcd)";            ConfigFlag = "-f";            ConfigFile = "etc/login.yaml";                 AllowMultiInstance = $true;  Tier = 3 }
    scene_manager   = @{ Dir = "scene_manager";   Entry = "scene_manager_service.go"; Port = 60300; Desc = "Scene Manager (Kafka + Redis)";    ConfigFlag = "-f";            ConfigFile = "etc/scene_manager_service.yaml"; AllowMultiInstance = $true;  Tier = 1 }
    # 回合制战斗匹配/切磋编排(docs/design/turn-based-battle-server.md §5.4)。
    # 50500 位于已观测的 Windows 保留区间(50000-50171)与 51573-51872 之间,安全;与 etc yaml ListenOn 保持一致。
    # Match首次启动/协议增表须先用独立迁移账号显式运行(本机 MySQL 档:-Command migrate -Services match,guild -LocalMySQL,start_game.ps1 已接线)：
    # MATCH_MIGRATION_USER / MATCH_MIGRATION_PASSWORD仅注入该前台子命令，执行完清掉环境变量；
    # bin/go_services/match.exe -f <同库配置> -migrate
    # 常驻start/start-exe只核只读Plan，不自动DDL；运行账号不需要CREATE/ALTER权限。
    # 按包构建/运行,包含同目录 original_role_interceptor.go 等入口依赖。
    match           = @{ Dir = "match";           Entry = ".";                        Port = 50500; Desc = "Match (turn-battle matchmaking)";  ConfigFlag = "-f";            ConfigFile = "etc/match_service.yaml";         AllowMultiInstance = $true;  Tier = 3 }
    # 客户端 RPC 路由服(docs/design/client-rpc-router.md D29-D34):gate 在 GATE_CLIENT_RPC_ROUTER=1 模式下
    # 唯一的 gRPC 目标,无状态、全局池不分 zone、可多开。Tier 1:gate 一起来就要连到它,与 scene_manager
    # 同批先起;它自身不依赖别的 Go 服务(只按 etcd 发现转发)。
    # 端口 50600 与 match 的 50500 同一安全区间(已观测的 Windows 保留区 50000-50171 与 51573-51872 之间),
    # 与 go/client_rpc_router/etc/client_rpc_router.yaml 的 ListenOn 保持一致。
    client_rpc_router = @{ Dir = "client_rpc_router"; Entry = "client_rpc_router_service.go"; Port = 50600; Desc = "Client RPC Router (the only gRPC target of gate)"; ConfigFlag = "-f"; ConfigFile = "etc/client_rpc_router.yaml"; AllowMultiInstance = $true; Tier = 1 }
    # 全局聊天：多副本共用TiDB原件和原会话P锁，会话身份只认 gate 签名原件、不连 login 的 Redis，多实例只在路由服与
    # NodeInfo 视角等价;本地双 zone 仍按既有规则每 zone 起一份(-Zone 位移端口与 ZoneId),不另开特例。
    # **前提:gate 必须以路由服模式启动(GATE_CLIENT_RPC_ROUTER=1)**。chat 只承诺经 gate → client_rpc_router
    # 到达;直连模式下 gate 白名单(cpp/nodes/gate/main.cpp)里没有 Chat,任何 zone 的玩家都到不了它 ——
    # 进程照样起得来、端口照样 LISTEN,所以「服务在跑」不等于「玩家可达」(start_game.ps1 -GateRouterMode 默认开)。
    # Tier 1:它只连 etcd 注册与聊天 SQL,data_service 目录 RPC 是 NonBlock 拨号,不连 Redis,没理由排在 login 之后;与路由服同批起,玩家登录后即可用。
    # 端口 50700 与 match 50500 / 路由服 50600 同一安全区间(已观测的 Windows 保留区 50000-50171 与 51573-51872 之间)。
    # 注意 -Zone 2 位移后是 51700,恰好落在已观测的 51573-51872 里:由 Resolve-BindablePort 自动上挪并走派生 yaml,
    # 路由服经 etcd NodeInfo 发现实际端口,不受影响(ZonePortShift 刻意不为它改)。
    # 必须与 go/chat/etc/chat.yaml 的 ListenOn、k8s_deploy.ps1 $GoSvcCatalogue 的 Port、manifests/go-svc/chat.yaml 保持一致。
    chat              = @{ Dir = "chat"; Entry = "chat.go"; Port = 50700; Desc = "Chat (global chat, reachable via router)"; ConfigFlag = "-f"; ConfigFile = "etc/chat.yaml"; AllowMultiInstance = $true; Tier = 1 }
    # 公会 guild:全局一份(port-decisions D-2),帮会按 zone_id **数据维度**隔离而不是按部署隔离 ——
    # 客户端请求属于哪个区由 guild 查 data_service 的玩家归属映射决定(docs/design/guild-zone-client-access.md)。
    # 与 chat 一样**只承诺路由服模式可达**(GATE_CLIENT_RPC_ROUTER=1):直连模式下 gate 白名单里没有 Guild,
    # 进程在跑、端口在听,玩家照样到不了它。
    # Tier 1:只依赖基础设施(MySQL / Redis / etcd)与 data_service(Tier 0;号段 + 归属 zone,NonBlock 拨号),不拨 login 等服务。
    # 多开安全:建帮 / 入会 / 公告都是 MySQL 事务,启动时的榜单重建有 Redis 维护锁(guild_rank:maintenance_lock)。
    # 端口 50300 与 go/guild/etc/guild.yaml 的 ListenOn 一致;-Zone 2 位移后 51300,不在已观测的保留区间内。
    guild             = @{ Dir = "guild"; Entry = "guild.go"; Port = 50300; Desc = "Guild (isolated per zone, reachable via router)"; ConfigFlag = "-f"; ConfigFile = "etc/guild.yaml"; AllowMultiInstance = $true; Tier = 1 }
    # 聚宝斋 trade(docs/design/jubaozhai-market.md):全局一份(TradeNodeService),商品按 market_zone **数据维度**
    # 隔离,与 chat / guild 一样**只承诺路由服模式可达**(GATE_CLIENT_RPC_ROUTER=1)。
    # Tier 1:依赖 MySQL 独占库 mmorpg_trade(库由 deploy/mysql-init/00_init_zone_dbs.sql 预建,表由 trade 启动期
    # schemamigrate 或 `trade -f etc/trade.yaml -migrate` 建,port-decisions D-14)与 data_service(Tier 0;
    # listing_id 号段 biz_tag=trade_listing + BatchGetPlayerHomeZone,NonBlock 拨号),不拨 login 等服务。
    # 多开安全:P1 只有只读浏览 + 收藏(INSERT IGNORE / DELETE 幂等)+ 内部种子,无进程内共享状态。
    # 端口 50800 / metrics 9230 与 go/trade/etc/trade.yaml 一致;-Zone 2 位移后 51800 / 10230,51800 可能落入历史观测的
    # 保留区 51573-51872,由 Resolve-BindablePort 自动上挪(同 chat)。trade.yaml 形状满足本脚本 -Zone 改写:
    # 顶层单行 ListenOn / MetricsListenAddr、顶层 ZoneId 写在所有嵌套段之前、DataServiceRpc.Etcd.Key: dataservice.rpc 会被加 .z<N>。
    trade             = @{ Dir = "trade"; Entry = "trade.go"; Port = 50800; Desc = "Trade (marketplace, isolated per market_zone, reachable via router)"; ConfigFlag = "-f"; ConfigFile = "etc/trade.yaml"; AllowMultiInstance = $true; Tier = 1 }
    # 好友 friend(docs/design/friend-port-20260918.md):全局一份(FriendNodeService),好友关系天然跨 zone,
    # 业务代码禁止读 ZoneId 做分支;与 chat / guild / trade 一样**只承诺路由服模式可达**(GATE_CLIENT_RPC_ROUTER=1)。
    # 本目录**没有 Global 这个字段**(chat / guild / trade 同样不写,port-decisions D-2):"全服一份"是 K8s 侧的
    # 部署形态,由 k8s_deploy.ps1 $GoSvcCatalogue 的 Global = $true 表达(只在 infra namespace 部署一份、zone-up 跳过);
    # 本地双 zone 仍按既有规则每 zone 起一份进程。所以 friend 在那边标 Global、在这里不标,两处不矛盾。
    # Tier 1:只依赖基础设施(MySQL 独占库 mmorpg_friend + 共享 Redis + etcd + Kafka),不拨任何 Go 服务
    # (不领号段、不连 data_service —— 好友关系的主键就是两个 player_id)。
    # 多开安全:写路径全是 MySQL 事务,后台 sweep 是幂等的批量 DELETE,不引入 leader。
    # 端口 50400 / metrics 9180 与 go/friend/etc/friend.yaml 的 ListenOn / MetricsListenAddr、k8s_deploy.ps1 的
    # $GoSvcCatalogue 与 ConfigMap、manifests/go-svc/friend.yaml 五处逐字一致(契约 §7);-Zone 2 位移后 51400 / 10180,
    # 均不在已观测的 Windows 保留区间内。friend.yaml 形状满足本脚本 -Zone 改写:顶层单行 ListenOn / MetricsListenAddr、
    # 顶层 ZoneId 写在所有嵌套段之前;它自己的 Etcd.Key 是空串(D-13),不会被 .z<N> 后缀规则碰到。
    friend            = @{ Dir = "friend"; Entry = "friend.go"; Port = 50400; Desc = "Friend (global friends, reachable via router)"; ConfigFlag = "-f"; ConfigFile = "etc/friend.yaml"; AllowMultiInstance = $true;  Tier = 1 }
    # 玩家持久收件箱 player_inbox(docs/design/player-inbox-service.md,D3 独立进程):全服一份(PlayerInboxNodeService),
    # 按全局唯一的 player_id 存;调用方是 C++ scene(按 etcd 前缀 PlayerInboxNodeService.rpc 直连 FetchItems / AckItems)
    # 与运维(PlayerInboxAdmin,x-admin-token),**不经路由服**,与 gate 的路由模式无关。
    # 与 friend 一样本目录不写 Global:K8s 侧由 k8s_deploy.ps1 $GoSvcCatalogue 的 Global = $true 表达,本地双 zone 仍每 zone 起一份。
    # Tier 1:依赖 MySQL 独占库 mmorpg_player_inbox(库由 deploy/mysql-init/00_init_zone_dbs.sql 预建,表由启动期
    # schemamigrate 或 `player_inbox -f etc/player_inbox.yaml -migrate` 建,D-14)、共享 Redis(owner_epoch 上界 / location)、
    # etcd、Kafka(在线提醒 scene-cmd)与 data_service(Tier 0;GetPlayerHomeZone / GetPlayerInboxLedger,NonBlock 拨号)。
    # 弱依赖:scene 不等它(不进 DependencyGate,IB-7),起晚了只是收件箱晚生效。
    # 多开安全:每个事务只碰一个 (player, domain) 的流行锁;清理 / 补发 / gauge / 对账四个后台循环只在领导者上跑。
    # 端口 50950 / metrics 9270(D14)与 go/player_inbox/etc/player_inbox.yaml 的 ListenOn / MetricsListenAddr、k8s_deploy.ps1 的
    # $GoSvcCatalogue 与 ConfigMap、manifests/go-svc/player-inbox.yaml 逐字一致;-Zone 2 位移后 51950 / 10270,均不在已观测的
    # Windows 保留区间内。player_inbox.yaml 形状须满足本脚本 -Zone 改写:顶层单行 ListenOn / MetricsListenAddr、顶层 ZoneId
    # 写在所有嵌套段之前;自己的 Etcd.Key 是空串(D-13),DataServiceRpc.Etcd.Key: dataservice.rpc 会被加 .z<N>(照 trade)。
    player_inbox      = @{ Dir = "player_inbox"; Entry = "player_inbox.go"; Port = 50950; Desc = "Player Inbox (persistent player inbox, direct from scene)"; ConfigFlag = "-f"; ConfigFile = "etc/player_inbox.yaml"; AllowMultiInstance = $true; Tier = 1 }
    # 内容安全 content_guard(docs/design/rename-and-content-safety.md §6):全服一份(ContentGuardNodeService)、无状态、可多开。
    # 调用方是收玩家文字的服务:login / guild / chat(按 go-zero 的 Etcd.Key contentguard.rpc 发现)与 C++ scene
    # (按 etcd 前缀 ContentGuardNodeService.rpc 直连);**不经路由服**,客户端到不了它。
    # Tier 1:只连 etcd(读词库、注册、热关停),不连数据库 / Redis / Kafka,也不拨任何 Go 服务。
    # 词库在 etcd(缺省前缀 /mmorpg/content_guard/lexicon/),用 go/content_guard/cmd/lexicon 发布;本机不发布也能起,
    # 这时只有内置的几个防冒充词生效(etc 里 RequireLexicon: false)。
    # 端口 50250 / metrics 9290 与 go/content_guard/etc/content_guard.yaml 的 ListenOn / MetricsListenAddr 一致;
    # -Zone 2 位移后 51250 / 10290,均不在已观测的 Windows 保留区间内。
    content_guard     = @{ Dir = "content_guard"; Entry = "content_guard.go"; Port = 50250; Desc = "Content Guard (text moderation for names and chat)"; ConfigFlag = "-f"; ConfigFile = "etc/content_guard.yaml"; AllowMultiInstance = $true; Tier = 1 }
    # mail/rank 已按上面的现役条目登记：SQL/TiDB DSN、分用途生产者签名及全局语义；不恢复M1运行时。
}

# 本机写者启动目录(lib/sql_boot_catalog_local.ps1)要用的工具,不是常驻服务,不进上面的目录;不带 -Services 的 build 一并编出。
# 口径见 tools/scripts/README.md 的 start_game.ps1 一节。
$BuildToolCatalogue = [ordered]@{
    writer_authority     = @{ Dir = "data_service"; Entry = "cmd/writer_authority" }
    db_migrate           = @{ Dir = "db";           Entry = "cmd/migrate" }
    private_control_file = @{ Dir = "shared";       Entry = "cmd/private_control_file" }
    # 内容安全的词库发布工具(go/content_guard/cmd/lexicon):对着 etcd 发布 / 查看 / 回滚词库。本机启动不依赖它,
    # 放这里只是让整批构建顺手编出 bin\go_services\content_guard_lexicon.exe。
    content_guard_lexicon = @{ Dir = "content_guard"; Entry = "cmd/lexicon" }
}

# Derived per-instance config files live here so the source tree stays clean.
$DerivedEtcDir = Join-Path $RunDir "etc\go_services"

# Normalize $Counts (which may arrive as a hashtable, string, or string[]) to a
# plain hashtable<string,int>. pwsh -File serializes hashtable args to a string,
# so we accept the string form 'name=N,name=N' as a fallback.
. (Join-Path $PSScriptRoot "maintenance_drain.ps1")

function ConvertTo-CountsHashtable {
    param($Raw)
    $result = @{}
    if ($null -eq $Raw) { return $result }
    if ($Raw -is [hashtable]) {
        foreach ($k in $Raw.Keys) { $result[[string]$k] = [int]$Raw[$k] }
        return $result
    }
    $parts = @()
    if ($Raw -is [string]) {
        $parts = $Raw -split '[,;]' | Where-Object { $_ -ne '' }
    } elseif ($Raw -is [System.Collections.IEnumerable]) {
        foreach ($item in $Raw) {
            if ($item -is [string]) { $parts += ($item -split '[,;]' | Where-Object { $_ -ne '' }) }
        }
    } else {
        throw "Unsupported -Counts value type: $($Raw.GetType().FullName)"
    }
    foreach ($p in $parts) {
        $kv = $p -split '=', 2
        if ($kv.Count -ne 2) { throw "Invalid -Counts entry '$p'. Expected 'name=N'." }
        $result[$kv[0].Trim()] = [int]$kv[1].Trim()
    }
    return $result
}

$Counts = ConvertTo-CountsHashtable -Raw $Counts

# ── Helpers ──────────────────────────────────────────────────────────
function Resolve-ServiceList {
    param([string[]]$Requested)
    if ($Requested.Count -eq 0) {
        return @($ServiceCatalogue.Keys)
    }
    # Allow `-Services "a,b,c"` (single comma-joined string) in addition to
    # `-Services a,b,c` so pwsh -File invocations from .bat work the same way.
    $expanded = @()
    foreach ($s in $Requested) {
        $expanded += ($s -split '[,;]') | Where-Object { $_ -ne '' }
    }
    foreach ($s in $expanded) {
        if (-not $ServiceCatalogue.Contains($s)) {
            throw "Unknown service '$s'. Run with -Command list to see available services."
        }
    }
    return $expanded
}

# Returns the requested instance count for a service. Defaults to 1.
# Validates AllowMultiInstance and rejects negative / huge counts.
function Get-ServiceInstanceCount {
    param([string]$Name)
    if (-not $Counts.ContainsKey($Name)) { return 1 }
    $n = [int]$Counts[$Name]
    if ($n -lt 1) { return 1 }
    if ($n -gt 32) { throw "Refusing to launch $n instances of '$Name' (cap=32)." }
    if ($n -gt 1 -and -not $ServiceCatalogue[$Name].AllowMultiInstance) {
        throw "Service '$Name' does not support multi-instance (AllowMultiInstance=false). Counts entry: $Name=$n."
    }
    return $n
}

# Zone prefix used in instance keys / derived config filenames. Empty when
# Zone <= 0 to preserve legacy single-zone behaviour.
function Get-ZonePrefix {
    if ($Zone -le 0) { return "" }
    return "z${Zone}_"
}

# Builds the InstanceKey used everywhere (PID file, log file, derived yaml).
# Single instance preserves the legacy bare service name for backward compatibility,
# unless multi-zone is active (then keys are always zone-prefixed so multiple
# zones can coexist in the shared PID file).
function Get-InstanceKey {
    param([string]$Name, [int]$Index, [int]$Total)
    $zp = Get-ZonePrefix
    if ($Total -le 1) {
        if ($zp -eq "") { return $Name }
        return "${zp}${Name}"
    }
    return "${zp}${Name}_${Index}"
}

# For instance #1 of a single-instance launch with Zone=0, return the original
# etc path so behavior is unchanged. Otherwise materialize a derived yaml in
# run/etc/go_services with ListenOn (and ZoneId, when -Zone is set) rewritten.
# Windows(Hyper-V / WinNAT)每次开机会随机保留若干 TCP 端口区间(`netsh int ipv4 show excludedportrange protocol=tcp`),
# 固定端口落进去时 bind 报 "An attempt was made to access a socket in a way forbidden by its access permissions",
# go-zero 服务直接 panic(2026-08-22 player_locator 51200、2026-09-05 scene_manager 60300 都是这个坑)。
# 起服务前探一次:落在保留区间就往上挪到第一个不在任何区间里的端口,并强制走派生 yaml 写入;
# 对等方经 etcd 发现实际端口,不受影响。原始端口被占用仍报错;只有从保留区间挪出的候选
# 才继续避让本批计划和已有监听,避免 chat / trade 从同一保留区间挪到同一个出口。
$script:ExcludedPortRanges = $null
function Get-ExcludedPortRanges {
    if ($null -ne $script:ExcludedPortRanges) { return ,$script:ExcludedPortRanges }
    $ranges = @()
    try {
        $out = netsh interface ipv4 show excludedportrange protocol=tcp 2>$null
        foreach ($line in $out) {
            if ($line -match '^\s*(\d+)\s+(\d+)\s*\*?\s*$') { $ranges += ,@([int]$Matches[1], [int]$Matches[2]) }
        }
    } catch { }
    $script:ExcludedPortRanges = $ranges
    return ,$ranges
}
function Test-PortExcluded([int]$Port) {
    foreach ($r in (Get-ExcludedPortRanges)) { if ($Port -ge $r[0] -and $Port -le $r[1]) { return $true } }
    return $false
}
function Test-PortLocalInfraReserved([int]$Port) {
    # deploy/docker-compose.yml 的 redis-cluster-0..5 固定监听本机 7000..7005。
    # 多区位移落入该区间且当前被监听(如 z2_db: 6000+1000=7000)时顺延至首个空闲端口(7006),对等方经 etcd 发现实际端口。
    return ($Port -ge 7000 -and $Port -le 7005)
}
function Get-TcpListenerProcessIds([int]$Port, [object[]]$Listeners = $null) {
    # 通过统一监听快照查询（lib/tcp_listeners.ps1，fail-closed）：查询失败直接抛错，不能误判端口空闲。
    $snapshot = if ($null -ne $Listeners) { $Listeners } else { @(Get-LocalTcpListeners) }
    return @($snapshot |
        Where-Object LocalPort -eq $Port | Select-Object -ExpandProperty OwningProcess -Unique)
}

# 区的端口偏移只有这一个算法,监听端口、metrics 端口和 RoleFence 都用它。没显式给 -ZonePortOffset 时是原公式。
function Get-ZonePortOffset {
    if ($Zone -le 0) { return 0 }
    if ($null -ne $ZonePortOffset -and [int]$ZonePortOffset -ge 0) { return [int]$ZonePortOffset }
    return ($Zone - 1) * $ZonePortShift
}

function Get-InstancePort([hashtable]$Info, [int]$Index) {
    return [int]$Info.Port + (Get-ZonePortOffset) + ($Index - 1) * $PortStride
}

function ConvertTo-ShiftedPrometheusConfig {
    param([Parameter(Mandatory)][string]$Content, [int]$PortOffset, [string]$Label = 'metrics', [hashtable]$ReservedPorts = @{})
    $headers = [regex]::Matches($Content, '(?m)^Prometheus:[ \t]*(?:#.*)?\r?$')
    if ($headers.Count -eq 0) { return $Content }
    if ($headers.Count -ne 1) { throw 'Prometheus配置段重复，拒绝猜测监控端口。' }
    $start = $headers[0].Index + $headers[0].Length
    $next = [regex]::Match($Content.Substring($start), '(?m)^[^\s#]')
    $length = if ($next.Success) { $next.Index } else { $Content.Length - $start }
    $block = $Content.Substring($start, $length)
    $pattern = [regex]::new('(?m)^(?<lead>  Port:[ \t]*)(?<port>\d+)(?<tail>[ \t]*(?:#.*)?\r?)$')
    $ports = $pattern.Matches($block)
    if ($ports.Count -ne 1) { throw 'Prometheus缺少唯一的直接子项数字Port。' }
    $basePort = [long]$ports[0].Groups['port'].Value
    if ($basePort -eq 0) { return $Content } # 0表示未启用，不能被区偏移意外开启。
    $port = $basePort + [long]$PortOffset
    if ($basePort -gt 65535 -or $port -lt 1 -or $port -gt 65535) { throw 'Prometheus派生端口越界。' }
    $port = Resolve-BindablePort -Port $port -Label $Label -ReservedPorts $ReservedPorts -Relocatable
    $adjusted = $pattern.Replace($block, { param($m) "$($m.Groups['lead'].Value)$port$($m.Groups['tail'].Value)" }, 1)
    return $Content.Substring(0, $start) + $adjusted + $Content.Substring($start + $length)
}

# -Relocatable 给监控端口用:没有别的服务来连它,占用时也往后挪,不拦起服。2026-12-18 第二区 login 的 10101(9101+1000)
# 落在保留区间里,那时监控端口不走这里,进程照常起来,只在日志里打一行 bind 失败,那个实例整轮没有指标。
function Resolve-BindablePort {
    param([int]$Port, [string]$Label, [hashtable]$ReservedPorts = @{}, [switch]$Relocatable)
    if ($Port -lt 1 -or $Port -gt 65535) { throw "[port] $Label : 无效端口 $Port" }
    $relocate = $Relocatable -or (Test-PortExcluded $Port)
    $listeners = $null
    for ($p = $Port; $p -le [Math]::Min(65535, $Port + 2000); $p++) {
        if (Test-PortExcluded $p) { continue }
        $planned = $ReservedPorts.ContainsKey($p) -and $ReservedPorts[$p] -ne $Label
        if ($null -eq $listeners) { $listeners = @(Get-LocalTcpListeners) }
        $owners = @(Get-TcpListenerProcessIds $p $listeners)
        if ($planned -or $owners.Count -gt 0) {
            if ($relocate -or (-not $planned -and (Test-PortLocalInfraReserved $p))) {
                $relocate = $true
                continue
            }
            throw "[port] $Label : 原始端口 $Port 已占用 (计划=$($ReservedPorts[$p]), PID=$($owners -join ',')); 请核对实例或配置,不会终止占用进程。"
        }
        $ReservedPorts[$p] = $Label
        if ($p -ne $Port -and $Relocatable) {
            Write-Warning "[port] $Label : $Port is reserved by Windows or already in use; serving /metrics on $p instead (scrapers pointed at $Port will not find this instance)"
        } elseif ($p -ne $Port) {
            Write-Warning "[port] $Label : $Port is reserved (Windows excluded range or local Redis Cluster 7000-7005); using $p (derived yaml; peers discover via etcd and are unaffected)"
        }
        return $p
    }
    throw "[port] $Label : $Port 起 2000 个端口内没有可用候选。"
}

# 本机 MySQL 档只改回环端点的档位，远端数据库不由它改。
function Assert-LoopbackSqlEndpoint([string]$Endpoint) {
    $endpointMatch = [regex]::Match($Endpoint,
        '^(?<host>localhost|127\.[0-9]+\.[0-9]+\.[0-9]+|\[::1\]):(?<port>[0-9]+)$',
        [System.Text.RegularExpressions.RegexOptions]::IgnoreCase)
    $port = 0
    $localAddress = $null
    $hostName = $endpointMatch.Groups['host'].Value.Trim('[', ']')
    $loopback = $hostName -ieq 'localhost' -or
        ([Net.IPAddress]::TryParse($hostName, [ref]$localAddress) -and [Net.IPAddress]::IsLoopback($localAddress))
    if (-not $endpointMatch.Success -or -not $loopback -or
        -not [int]::TryParse($endpointMatch.Groups['port'].Value, [ref]$port) -or $port -lt 1 -or $port -gt 65535) {
        throw 'LocalMySQL 只允许显式的回环 SQL 单端点，远端数据库的档位不由它改。'
    }
}

# 只接受仓库配置的明确层级/单值；不解释 YAML 别名或表达式，也不回显包含凭据的原文。
# 按字符位置只替换布尔值，保证其他配置字节原样保留。
function ConvertTo-LocalMySQLDbConfig([string]$Content) {
    $lines = [regex]::Matches($Content, '(?m)^[^\r\n]*(?:\r?\n|$)')
    $serverHeaders = @(for ($i = 0; $i -lt $lines.Count; $i++) {
        if ($lines[$i].Value.TrimEnd("`r", "`n") -match '^ServerConfig:[ \t]*(?:#.*)?$') { $i }
    })
    if ($serverHeaders.Count -ne 1) { throw 'LocalMySQL 要求唯一的 ServerConfig 配置段。' }
    $serverStart = $serverHeaders[0]
    $serverEnd = $lines.Count
    for ($i = $serverStart + 1; $i -lt $lines.Count; $i++) {
        if ($lines[$i].Value -match '^[^\s#]') { $serverEnd = $i; break }
    }
    $databaseHeaders = @(for ($i = $serverStart + 1; $i -lt $serverEnd; $i++) {
        if ($lines[$i].Value.TrimEnd("`r", "`n") -match '^  Database:[ \t]*(?:#.*)?$') { $i }
    })
    if ($databaseHeaders.Count -ne 1) { throw 'LocalMySQL 要求唯一的 ServerConfig.Database 配置段。' }
    $databaseStart = $databaseHeaders[0]
    $databaseEnd = $serverEnd
    for ($i = $databaseStart + 1; $i -lt $serverEnd; $i++) {
        if ($lines[$i].Value -match '^ {0,3}[^\s#]') { $databaseEnd = $i; break }
    }
    $hosts = @()
    $requirements = @()
    for ($i = $databaseStart + 1; $i -lt $databaseEnd; $i++) {
        $line = $lines[$i].Value.TrimEnd("`r", "`n")
        if ($line -match '^    Hosts:') { $hosts += $i }
        if ($line -match '^    Backend:') { $requirements += $i }
    }
    if ($hosts.Count -ne 1 -or $requirements.Count -ne 1) {
        throw 'LocalMySQL 要求 Database.Hosts 与 Backend 各有一个显式标量。'
    }
    $hostMatch = [regex]::Match($lines[$hosts[0]].Value.TrimEnd("`r", "`n"),
        '^    Hosts:[ \t]*(?:"(?<endpoint>[^"\r\n]+)"|''(?<endpoint>[^''\r\n]+)''|(?<endpoint>[^#\s"'']+))[ \t]*(?:#.*)?$')
    Assert-LoopbackSqlEndpoint $hostMatch.Groups['endpoint'].Value
    $requirementLine = $lines[$requirements[0]]
    $requirementMatch = [regex]::Match($requirementLine.Value.TrimEnd("`r", "`n"),
        '^    Backend:[ \t]*(?<value>tidb|mysql)[ \t]*(?:#.*)?$')
    if (-not $requirementMatch.Success) { throw 'LocalMySQL 的 Backend 必须是明确的 tidb/mysql。' }
    $value = $requirementMatch.Groups['value']
    $offset = $requirementLine.Index + $value.Index
    return $Content.Remove($offset, $value.Length).Insert($offset, 'mysql')
}

# chat 的本机启动只核 SQL 权威的形状(DSN 环境变量名、档位、有界连接池);会话身份只认 gate 签名的原件,不读 login 的 Redis。
function Get-LocalChatAuthoritySettings {
    param([string]$ConfigPath, [switch]$RequireDsn)
    $values = @{}
    foreach ($key in @('DSNEnv', 'Backend', 'MaxOpenConns')) {
        $value = Get-YamlScalar -Path $ConfigPath -KeyPath $key
        if (-not $value.Found) { throw "Chat启动缺少显式权威配置字段 $key" }
        $values[$key] = $value.Value
    }
    if ($values.DSNEnv -cne 'CHAT_AUTHORITY_DSN' -or $values.Backend -cnotin @('tidb', 'mysql')) {
        throw 'Chat必须使用SQL权威；禁止旧Redis历史/幂等权威回退。'
    }
    if ($values.MaxOpenConns -notmatch '^\d+$' -or [int]$values.MaxOpenConns -lt 2 -or [int]$values.MaxOpenConns -gt 128) {
        throw 'Chat SQL连接池必须显式有界(MaxOpenConns 2–128)。'
    }
    if ($RequireDsn) {
        $dsn = [Environment]::GetEnvironmentVariable($values.DSNEnv, 'Process')
        if ([string]::IsNullOrWhiteSpace($dsn) -or $dsn.Contains("`r") -or $dsn.Contains("`n")) {
            throw 'Chat缺少合法CHAT_AUTHORITY_DSN环境值；请先以迁移账号显式-migrate，再提供无DDL权限的运行账号DSN。值不会写入配置或日志。'
        }
    }
}

# match 的本机 MySQL 档:SQL 入口取 go/db 的原件。源配置写的是 TiDB 入口,不改。
function Get-LocalMatchAuthoritySettings {
    $sqlHost = Get-YamlScalar -Path (Join-Path $GoRoot 'db/etc/db.yaml') -KeyPath 'ServerConfig.Database.Hosts'
    if (-not $sqlHost.Found) { throw '本机Match必须能读取go/db的SQL入口，缺失时不猜测。' }
    $endpoint = [string][Environment]::GetEnvironmentVariable('MMORPG_GLOBAL_AUTHORITY_TIDB_HOST', 'Process')
    if ([string]::IsNullOrWhiteSpace($endpoint)) { $endpoint = $sqlHost.Value }
    Assert-LoopbackSqlEndpoint $endpoint
    return @{ SqlHost = $endpoint }
}

# 只替换顶层配置段内两格缩进的标量,其余字节原样保留;段或字段不唯一就拒绝,不猜。
function Set-TopLevelBlockScalars {
    param([string]$Content, [string]$Block, [Collections.IDictionary]$Values)
    $blocks = [regex]::Matches($Content, "(?m)^${Block}:[ \t]*\r?\n(?:[ \t]+[^\r\n]*\r?\n|[ \t]*\r?\n)*")
    if ($blocks.Count -ne 1) { throw "LocalMySQL 要求唯一的 $Block 配置段。" }
    $text = $blocks[0].Value
    foreach ($key in $Values.Keys) {
        $field = [regex]::new("(?m)^  ${key}:[^\r\n]*")
        if ($field.Matches($text).Count -ne 1) { throw "LocalMySQL 要求 $Block.$key 有一个显式标量。" }
        $text = $field.Replace($text, { param($m) "  ${key}: $($Values[$key])" }, 1)
    }
    return $Content.Substring(0, $blocks[0].Index) + $text + $Content.Substring($blocks[0].Index + $blocks[0].Length)
}

function ConvertTo-LocalMySQLMatchConfig {
    param([string]$Content, [hashtable]$Settings)
    return Set-TopLevelBlockScalars -Content $Content -Block 'GlobalMatch' -Values ([ordered]@{ Backend = 'mysql'; Host = $Settings.SqlHost })
}

# guild 的本机建表配置:档位改 mysql,连接串只走环境变量,DDL 账号的口令不落盘。
function ConvertTo-LocalMySQLGuildMigrationConfig {
    param([string]$Content)
    $blocks = [regex]::Matches($Content, '(?m)^MySQL:[ \t]*\r?\n(?:[ \t]+[^\r\n]*\r?\n|[ \t]*\r?\n)*')
    if ($blocks.Count -ne 1) { throw 'LocalMySQL 要求唯一的 MySQL 配置段。' }
    $field = [regex]::new('(?m)^  DataSource:[^\r\n]*')
    if ($field.Matches($blocks[0].Value).Count -ne 1) { throw 'LocalMySQL 要求 MySQL.DataSource 有一个显式标量。' }
    $text = $field.Replace($blocks[0].Value, '  DataSourceEnv: MMORPG_GUILD_SQL_DSN', 1)
    $Content = $Content.Substring(0, $blocks[0].Index) + $text + $Content.Substring($blocks[0].Index + $blocks[0].Length)
    return Set-TopLevelBlockScalars -Content $Content -Block 'MySQL' -Values ([ordered]@{ Backend = 'mysql' })
}

# 本机建表账号取 go/db 的 root(与 compose 的 MYSQL_ROOT_PASSWORD 同值),值只进子进程环境,不回显、不写文件。
# 容器外经端口映射连进来,CURRENT_USER() 是 root@%;调用方显式设置了主体就用调用方的。
function Get-LocalSchemaMigrationAccount {
    $path = Join-Path $GoRoot 'db/etc/db.yaml'
    $user = Get-YamlScalar -Path $path -KeyPath 'ServerConfig.Database.User'
    $password = Get-YamlScalar -Path $path -KeyPath 'ServerConfig.Database.Passwd'
    if (-not $user.Found -or [string]::IsNullOrWhiteSpace($user.Value) -or -not $password.Found -or [string]::IsNullOrEmpty($password.Value)) {
        throw '本机建表需要go/db的SQL账号，缺失时不猜测。'
    }
    $principal = [string][Environment]::GetEnvironmentVariable('MMORPG_SQL_SCHEMA_PRINCIPAL', 'Process')
    if ([string]::IsNullOrWhiteSpace($principal)) { $principal = "$($user.Value)@%" }
    return @{ User = $user.Value; Password = $password.Value; Principal = $principal }
}

# 进程调用单独成函数:测试用桩替换,不起真实迁移。
function Invoke-ServiceMigrationProcess {
    param([string]$Name, [hashtable]$Info, [string]$ConfigPath)
    $svcDir = Join-Path $GoRoot $Info.Dir
    $exePath = Resolve-GoExecutablePath -ServiceName $Name -ServiceDir $svcDir
    Push-Location -LiteralPath $svcDir
    try {
        # 子进程标准输出只给人看(迁移语句,不含 DSN),不能混进返回值。
        if ($exePath) { & $exePath $Info.ConfigFlag $ConfigPath '-migrate' | Out-Host }
        else { & go run (Join-Path $svcDir $Info.Entry) $Info.ConfigFlag $ConfigPath '-migrate' | Out-Host }
        return $LASTEXITCODE
    } finally { Pop-Location }
}

# 本机 MySQL 档的显式建表入口。只建表就退出,不需要写者启动授权,不连 etcd / Redis / Kafka。
# 只管 match 与 guild,其余服务的表由写者启动目录生成器建(lib/sql_boot_catalog_local.ps1)。
# DDL 账号只注入这个前台子进程,结束就还原;常驻进程照旧拿不到(见 Start-ServiceInstance)。
function Invoke-LocalSchemaMigrate {
    if (-not $LocalMySQL) { throw '-Command migrate 只支持 -LocalMySQL；TiDB 用独立迁移账号显式运行各服务的 -migrate。' }
    $names = @(if ($Services.Count -eq 0) { 'match'; 'guild' } else { Resolve-ServiceList -Requested $Services })
    foreach ($name in $names) {
        if ($name -cnotin @('match', 'guild')) { throw "-Command migrate 只管 match 与 guild，不接受 $name。" }
    }
    $account = Get-LocalSchemaMigrationAccount
    $guildMigrationConfig = Join-Path $DerivedEtcDir 'guild_migrate.yaml'
    $saved = @{}
    foreach ($key in @('MMORPG_SQL_SCHEMA_PRINCIPAL', 'MATCH_MIGRATION_USER', 'MATCH_MIGRATION_PASSWORD', 'MMORPG_GUILD_SQL_DSN')) { $saved[$key] = [Environment]::GetEnvironmentVariable($key, 'Process') }
    try {
        [Environment]::SetEnvironmentVariable('MMORPG_SQL_SCHEMA_PRINCIPAL', $account.Principal, 'Process')
        foreach ($name in $names) {
            $info = $ServiceCatalogue[$name]
            if ($name -ceq 'match') {
                $config = (Resolve-InstanceConfig -Name match -Info $info -Index 1 -Total 1).Path
                [Environment]::SetEnvironmentVariable('MATCH_MIGRATION_USER', $account.User, 'Process')
                [Environment]::SetEnvironmentVariable('MATCH_MIGRATION_PASSWORD', $account.Password, 'Process')
            } else {
                $source = Join-Path (Join-Path $GoRoot $info.Dir) $info.ConfigFile
                $dsn = [regex]::Match([string](Get-YamlScalar -Path $source -KeyPath 'MySQL.DataSource').Value, '^[^@]*@tcp\((?<endpoint>[^)]+)\)(?<rest>/.*)$')
                if (-not $dsn.Success) { throw 'guild 的 MySQL.DataSource 不是显式 tcp 连接串，拒绝派生建表配置。' }
                Assert-LoopbackSqlEndpoint $dsn.Groups['endpoint'].Value
                if (-not (Test-Path -LiteralPath $DerivedEtcDir)) { New-Item -ItemType Directory -Path $DerivedEtcDir -Force | Out-Null }
                Set-Content -LiteralPath $guildMigrationConfig -Value (ConvertTo-LocalMySQLGuildMigrationConfig (Get-Content -LiteralPath $source -Raw)) -NoNewline -Encoding utf8
                [Environment]::SetEnvironmentVariable('MMORPG_GUILD_SQL_DSN', "$($account.User):$($account.Password)@tcp($($dsn.Groups['endpoint'].Value))$($dsn.Groups['rest'].Value)", 'Process')
                $config = $guildMigrationConfig
            }
            Write-Host "[migrate] $name" -ForegroundColor Cyan
            $code = Invoke-ServiceMigrationProcess -Name $name -Info $info -ConfigPath $config
            if ($code -ne 0) { throw "$name 建表失败(退出码 $code)。" }
        }
    } finally {
        foreach ($key in $saved.Keys) { [Environment]::SetEnvironmentVariable($key, $saved[$key], 'Process') }
        if (Test-Path -LiteralPath $guildMigrationConfig) { Remove-Item -LiteralPath $guildMigrationConfig -Force }
    }
}

# data_service 的 RoleFence.Participants 按 zone 位移端口,其余字节原样保留。没有这一段就没什么可移;段重复就拒绝,不猜。
function ConvertTo-ZoneShiftedRoleFenceConfig {
    param([string]$Content, [int]$ZoneShift)
    $blocks = [regex]::Matches($Content, '(?m)^RoleFence:[ \t]*\r?\n(?:[ \t]+[^\r\n]*\r?\n|[ \t]*\r?\n)*')
    if ($blocks.Count -eq 0) { return $Content }
    if ($blocks.Count -gt 1) { throw 'data_service 配置的 RoleFence 段重复，拒绝派生。' }
    $endpoint = [regex]::new('(?m)^(?<lead>[ \t]+Endpoints:[ \t]*\[[^:\]\r\n]+:)(?<port>[0-9]+)(?<tail>\])')
    $text = $endpoint.Replace($blocks[0].Value, { param($m) "$($m.Groups['lead'].Value)$([int]$m.Groups['port'].Value + $ZoneShift)$($m.Groups['tail'].Value)" })
    return $Content.Substring(0, $blocks[0].Index) + $text + $Content.Substring($blocks[0].Index + $blocks[0].Length)
}

# 最终计划阶段用:把 RoleFence 的直连地址改成同区计划里各参与者的实际端口。
# ConvertTo-ZoneShiftedRoleFenceConfig 只做算术位移,跟不上 Resolve-BindablePort 的避让(第二区 trade 的 51800 可能被挪走,协调者还连旧端口)。
# 参与者名单取配置自己的 Participants,这里不存第二份。用 Etcd 的参与者保持原样。
# 计划里没有这个参与者、它有多个副本、或一个参与者写了多个直连地址都拒绝:直连地址没法唯一寻址,不猜。只改端口数字,其余字节原样保留。
function ConvertTo-PlannedRoleFenceConfig {
    param([Parameter(Mandatory = $true)][string]$Content, [Parameter(Mandatory = $true)][hashtable]$PortsByService)
    $blocks = [regex]::Matches($Content, '(?m)^RoleFence:[ \t]*\r?\n(?:[ \t]+[^\r\n]*\r?\n|[ \t]*\r?\n)*')
    if ($blocks.Count -eq 0) { return $Content }
    if ($blocks.Count -gt 1) { throw 'RoleFence is duplicated in the data_service config; refusing to derive.' }
    $entries = [regex]::Matches($blocks[0].Value, '(?m)^[ \t]+-[ \t]+Name:[ \t]*(?<name>[A-Za-z0-9_-]+)[ \t]*\r?\n(?<body>(?:(?![ \t]*-[ \t])[ \t]+[^\r\n]*\r?\n|[ \t]*\r?\n)*)')
    $text = $blocks[0].Value
    $seen = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
    # 从后往前改,前面条目的下标不动。
    for ($i = $entries.Count - 1; $i -ge 0; $i--) {
        $name = $entries[$i].Groups['name'].Value
        if (-not $seen.Add($name)) { throw "RoleFence participant $name is duplicated; refusing to guess." }
        $body = $entries[$i].Groups['body']
        $declared = [regex]::Matches($body.Value, '(?m)^[ \t]+Endpoints:')
        if ($declared.Count -eq 0) {
            if ($body.Value -notmatch '(?m)^[ \t]+Etcd:') { throw "RoleFence participant $name has neither Endpoints nor Etcd." }
            continue
        }
        $endpoint = [regex]::Match($body.Value, '(?m)^[ \t]+Endpoints:[ \t]*\[[ \t]*[^:,\]\s]+:(?<port>[0-9]+)[ \t]*\][ \t]*\r?$')
        if ($declared.Count -ne 1 -or -not $endpoint.Success) { throw "RoleFence participant $name must declare exactly one direct endpoint; use Etcd to address several." }
        if (-not $PortsByService.ContainsKey($name)) { throw "RoleFence participant $name is not in this zone's instance plan; include it in -Services." }
        $ports = @($PortsByService[$name])
        if ($ports.Count -ne 1) { throw "RoleFence participant $name has $($ports.Count) instances and a direct endpoint cannot address them uniquely; use Etcd or run one instance." }
        $port = $endpoint.Groups['port']
        $offset = $body.Index + $port.Index
        $text = $text.Remove($offset, $port.Length).Insert($offset, [string]$ports[0])
    }
    return $Content.Substring(0, $blocks[0].Index) + $text + $Content.Substring($blocks[0].Index + $blocks[0].Length)
}

# 全部实例的实际端口都定了才能绑。运行中的参与者用它的记录端口(计划里已核过身份);运行中的 data_service 配置已固定,不改。
function Update-PlannedRoleFenceConfigs {
    param([object[]]$Instances = @())
    $portsByService = @{}
    foreach ($instance in $Instances) {
        if (-not $portsByService.ContainsKey($instance.Service)) { $portsByService[$instance.Service] = @() }
        $portsByService[$instance.Service] += [int]$instance.Port
    }
    foreach ($instance in @($Instances | Where-Object { $_.Service -ceq 'data_service' -and -not $_.Running })) {
        $content = Get-Content -LiteralPath $instance.ConfigPath -Raw
        $bound = ConvertTo-PlannedRoleFenceConfig -Content $content -PortsByService $portsByService
        if ($bound -cne $content) { Set-Content -LiteralPath $instance.ConfigPath -Value $bound -Encoding UTF8 -NoNewline }
    }
}

function Resolve-InstanceConfig {
    param(
        [string]$Name,
        [hashtable]$Info,
        [int]$Index,
        [int]$Total,
        [hashtable]$ReservedPorts = @{}
    )
    $svcDir    = Join-Path $GoRoot $Info.Dir
    $baseYaml  = Join-Path $svcDir $Info.ConfigFile
    $useLocalMySQL = $LocalMySQL -and $Name -in @('db', 'match')
    $zoneShift = Get-ZonePortOffset
    $instanceKey = Get-InstanceKey -Name $Name -Index $Index -Total $Total
    $port      = Get-InstancePort -Info $Info -Index $Index
    $port      = Resolve-BindablePort $port $instanceKey $ReservedPorts
	$globalTiDBOverride = [string][Environment]::GetEnvironmentVariable('MMORPG_GLOBAL_AUTHORITY_TIDB_HOST','Process')
	$rewriteGlobalTiDB = $Name -in @('data_service','db','match') -and -not [string]::IsNullOrWhiteSpace($globalTiDBOverride)
    # chat 的 SQL 权威形状在派生 / 计划阶段就核,坏配置在起任何进程之前拒绝;启动时 Start-ServiceInstance 再带 -RequireDsn 核 DSN。
    if ($Name -eq 'chat') { Get-LocalChatAuthoritySettings -ConfigPath $baseYaml }

    # Legacy fast path: single-zone, single-instance -> original yaml as-is.
    if (-not $useLocalMySQL -and -not $rewriteGlobalTiDB -and $Total -le 1 -and $Zone -le 0 -and $port -eq [int]$Info.Port) {
        return [pscustomobject]@{
            Path     = $Info.ConfigFile  # relative path; resolved by working dir
            FullPath = $baseYaml
            Port     = [int]$Info.Port
            Derived  = $false
        }
    }

    if (-not (Test-Path $baseYaml)) {
        throw "Base config not found for '$Name' instance #$Index : $baseYaml"
    }
    $content = Get-Content -LiteralPath $baseYaml -Raw
    if (-not (Test-Path $DerivedEtcDir)) {
        New-Item -ItemType Directory -Path $DerivedEtcDir -Force | Out-Null
    }

    $zp = Get-ZonePrefix
    $derivedName = if ($Total -le 1) { "${zp}${Name}.yaml" } else { "${zp}${Name}_${Index}.yaml" }
    $derivedPath = Join-Path $DerivedEtcDir $derivedName

    # Rewrite top-level ListenOn line. Keep the original host (e.g. 0.0.0.0 vs 127.0.0.1).
    # Use an instance Regex so the count-limited overload is available.
	if ($rewriteGlobalTiDB) {
		if ($globalTiDBOverride -notmatch '\A(?:[A-Za-z0-9][A-Za-z0-9.-]*|\[[0-9A-Fa-f:]+\]):([0-9]{1,5})\z' -or [int]$Matches[1] -lt 1 -or [int]$Matches[1] -gt 65535) { throw 'MMORPG_GLOBAL_AUTHORITY_TIDB_HOST必须是有效host:port，不接受凭据或配置注入。' }
		$pattern = switch ($Name) { 'data_service' { '(?m)^(SnapshotMySQL:\r?\n)(?:[ \t]+[^\r\n]*\r?\n)*' } 'match' { '(?m)^GlobalMatch:\r?\n(?:[ \t]+[^\r\n]*\r?\n|[ \t]*\r?\n)*' } default { '(?m)^  Database:\r?\n(?:[ ]{4}[^\r\n]*\r?\n|[ \t]*\r?\n)*' } }
		$blocks = [regex]::Matches($content,$pattern)
		if ($blocks.Count -ne 1) { throw '正规全球SQL配置块不唯一，拒绝生成本机派生配置。' }
		$block = $blocks[0].Value
		$hostPattern = if ($Name -eq 'db') { '(?m)^    Hosts:.*$' } else { '(?m)^  Host:.*$' }
		if ([regex]::Matches($block,$hostPattern).Count -ne 1) { throw '正规全球SQL地址字段不唯一。' }
		$newLine = if ($Name -eq 'db') { '    Hosts: "'+$globalTiDBOverride+'"' } else { '  Host: "'+$globalTiDBOverride+'"' }
		$updated = [regex]::Replace($block,$hostPattern,$newLine)
		$content = $content.Substring(0,$blocks[0].Index)+$updated+$content.Substring($blocks[0].Index+$blocks[0].Length)
	}
    if ($useLocalMySQL) {
        $content = if ($Name -eq 'match') { ConvertTo-LocalMySQLMatchConfig -Content $content -Settings (Get-LocalMatchAuthoritySettings) } else { ConvertTo-LocalMySQLDbConfig $content }
    }
    $regex   = [regex]::new('(?m)^(ListenOn:[ \t]*)([^:\s]+):(\d+)([ \t]*\r?)$')
    if (-not $regex.IsMatch($content)) {
        Write-Warning "Did not find a top-level 'ListenOn:' line in $baseYaml; instance #$Index may collide on port $($Info.Port)."
    }
    $content = $regex.Replace(
        $content,
        { param($m) "$($m.Groups[1].Value)$($m.Groups[2].Value):$port$($m.Groups[4].Value)" },
        1
    )

    # Rewrite top-level MetricsListenAddr (e.g. `MetricsListenAddr: ":9170"`) with the
    # SAME offset rule as ListenOn: base + (Zone-1)*ZonePortShift + (Index-1)*PortStride.
    # Without this every instance of scene_manager / db / match binds the same fixed
    # Prometheus port and the second instance (or second zone) dies on bind. Keeping
    # the rule identical to ListenOn means one mental model: zone 2 match #1 listens
    # on 51500 and exposes metrics on 10170. Services without the key are untouched.
    $metricsRegex = [regex]::new('(?m)^(?<lead>MetricsListenAddr:\s*"?)(?<host>[^:"\s]*):(?<port>\d+)(?<tail>"?\s*(#.*)?)$')
    if ($metricsRegex.IsMatch($content)) {
        $content = $metricsRegex.Replace(
            $content,
            { param($m)
                $metricsPort = Resolve-BindablePort -Port ([int]$m.Groups['port'].Value + $zoneShift + ($Index - 1) * $PortStride) -Label "$instanceKey metrics" -ReservedPorts $ReservedPorts -Relocatable
                "$($m.Groups['lead'].Value)$($m.Groups['host'].Value):$metricsPort$($m.Groups['tail'].Value)"
            },
            1
        )
    }

    # go-zero使用嵌套Prometheus.Port；和顶层监控地址使用同一个区/副本偏移。
    $content = ConvertTo-ShiftedPrometheusConfig -Content $content -PortOffset ($zoneShift + ($Index - 1) * $PortStride) -Label "$instanceKey metrics" -ReservedPorts $ReservedPorts

    # Rewrite first ZoneId entry (handles both top-level 'ZoneId: N' and the
    # nested 'Node:\n  ZoneId: N' shape used by login/guild/player_locator).
    if ($Zone -gt 0) {
        # 参与者是直连地址,没有 .rpc 键可以加后缀:端口和 ListenOn 一样按 zone 位移,协调者才连得到本 zone 的参与者。
        if ($Name -eq 'data_service' -and $zoneShift -ne 0) { $content = ConvertTo-ZoneShiftedRoleFenceConfig -Content $content -ZoneShift $zoneShift }
        $zoneRegex = [regex]::new('(?m)^(?<lead>\s*)ZoneId:\s*\d+\s*$')
        if ($zoneRegex.IsMatch($content)) {
            $content = $zoneRegex.Replace(
                $content,
                { param($m) "$($m.Groups['lead'].Value)ZoneId: $Zone" },
                1
            )
        } else {
            Write-Warning "No 'ZoneId:' found in $baseYaml; '$Name' will not honour -Zone $Zone."
        }

        # Suffix every etcd RPC discovery key with .z<Zone> so each zone's
        # zrpc clients/servers form their own isolated load-balancer set.
        # Matches both the server's own Etcd.Key (e.g. 'Key: scenemanagerservice.rpc')
        # and every RpcClient.Etcd.Key (e.g. 'SceneManagerRpc.Etcd.Key', 'DataServiceRpc.Etcd.Key').
        # Deliberately scoped to identifiers ending in '.rpc' to avoid touching
        # Redis cache prefixes (e.g. scene_manager.yaml has 'Redis.Key: scenemanagerservice').
        $keyRegex = [regex]::new('(?m)^(?<lead>\s*Key:\s*)(?<id>[\w.-]+\.rpc)\s*$')
        $content = $keyRegex.Replace(
            $content,
            { param($m)
                $id = $m.Groups['id'].Value
                if ($SharedDataService -and $id -ceq 'dataservice.rpc') {
                    return "$($m.Groups['lead'].Value)$id"
                }
                "$($m.Groups['lead'].Value)$id.z$Zone"
            }
        )

        # Suffix Kafka consumer group IDs so two zones do not race for the
        # same partitions when they happen to subscribe to overlapping topics
        # (defence in depth; today no service yaml has a quoted GroupID, guild's trial group is deliberately unquoted).
        $groupRegex = [regex]::new('(?m)^(?<lead>\s*GroupID:\s*")(?<id>[^"\r\n]+)(?<tail>"\s*(#.*)?)$')
        $content = $groupRegex.Replace(
            $content,
            { param($m) "$($m.Groups['lead'].Value)$($m.Groups['id'].Value)_z$Zone$($m.Groups['tail'].Value)" }
        )
    }

    Set-Content -Path $derivedPath -Value $content -Encoding UTF8 -NoNewline

    return [pscustomobject]@{
        Path     = $derivedPath
        FullPath = $derivedPath
        Port     = $port
        Derived  = $true
    }
}

# Normalize a PID-file entry to a hashtable { Pid; Port; Service }.
# Accepts legacy int values (pre multi-instance) for backward compatibility.
function Read-InstanceEntry {
    param($RawValue, [string]$FallbackService, [int]$FallbackPort)
    if ($null -eq $RawValue) { return $null }
    if ($RawValue -is [int] -or $RawValue -is [long]) {
        return @{ Pid = [int]$RawValue; Port = $FallbackPort; Service = $FallbackService }
    }
    $procId = if ($RawValue.PSObject.Properties.Name -contains 'Pid') { [int]$RawValue.Pid } else { 0 }
    $port   = if ($RawValue.PSObject.Properties.Name -contains 'Port') { [int]$RawValue.Port } else { $FallbackPort }
    $svc    = if ($RawValue.PSObject.Properties.Name -contains 'Service') { [string]$RawValue.Service } else { $FallbackService }
    # 写者服务的 -f 是每 boot 私有配置,路径每次启动都变,只有启动时记下才核得了身份。
    $configPath = if ($RawValue.PSObject.Properties.Name -contains 'ConfigPath') { [string]$RawValue.ConfigPath } else { '' }
    return @{ Pid = $procId; Port = $port; Service = $svc; ConfigPath = $configPath }
}

# 分层就绪只认目标进程的监听;go run 的监听者是它启动的子进程。
# Soft TCP LISTEN probe used between tiers. We deliberately do NOT
# fail the launch on timeout: this is just a "give earlier tiers a head start"
# heuristic to avoid first-boot dial races. Runtime services keep using etcd
# discovery + gRPC reconnect, so rolling upgrades / canary releases are unaffected.
function Wait-TcpListenReady {
    param(
        [int]$Port,
        [int]$TimeoutSeconds = 10,
        [Parameter(Mandatory = $true)][int]$ProcessId,
        [switch]$AllowChildProcess
    )
    if ($Port -le 0 -or $ProcessId -le 0) { return $false }
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    do {
        $proc = Get-Process -Id $ProcessId -ErrorAction SilentlyContinue
        if (-not $proc -or $proc.HasExited) { return $false }
        $processIds = @($ProcessId)
        if ($AllowChildProcess) {
            for ($i = 0; $i -lt $processIds.Count; $i++) {
                $children = @(Get-CimInstance Win32_Process -Filter "ParentProcessId = $($processIds[$i])" -ErrorAction Stop)
                foreach ($child in $children) {
                    if ($processIds -notcontains [int]$child.ProcessId) { $processIds += [int]$child.ProcessId }
                }
            }
        }
        foreach ($owner in (Get-TcpListenerProcessIds $Port)) {
            if ($processIds -contains $owner) { return $true }
        }
        if ((Get-Date) -ge $deadline) { break }
        Start-Sleep -Milliseconds 200
    } while ((Get-Date) -lt $deadline)
    return $false
}

function Read-PidFile {
    if (Test-Path $PidFile) {
        $raw = Get-Content $PidFile -Raw | ConvertFrom-Json
        if ($null -eq $raw) { return [pscustomobject]@{} }
        return $raw
    }
    # One-time migration: pick up legacy pid file if present, then rewrite
    # under the new run/ location on next Write-PidFile.
    if (Test-Path $LegacyPidFile) {
        $raw = Get-Content $LegacyPidFile -Raw | ConvertFrom-Json
        if ($null -eq $raw) { return [pscustomobject]@{} }
        return $raw
    }
    return [pscustomobject]@{}
}

function Write-PidFile {
    param($Map)
    $dir = Split-Path -Parent $PidFile
    if (-not (Test-Path $dir)) { New-Item -ItemType Directory -Path $dir -Force | Out-Null }
    $Map | ConvertTo-Json | Set-Content $PidFile -Encoding UTF8
}

# ── Helpers (startup monitoring) ──────────────────────────────────────
function Wait-ForStartupBanner {
    param(
        [string]$LogFile,
        [string]$ServiceName,
        [int]$TimeoutSeconds = 30
    )
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        try {
            if (Test-Path $LogFile) {
                $content = Get-Content $LogFile -Raw -ErrorAction SilentlyContinue
                if ($content -and ($content -match "STARTED SUCCESSFULLY")) {
                    $lines = $content -split "`n"
                    $inBanner = $false
                    foreach ($line in $lines) {
                        $trimmed = $line.Trim()
                        if ($trimmed -match '^={5,}') {
                            if ($inBanner) {
                                Write-Host "        $trimmed" -ForegroundColor Green
                                break
                            }
                            $inBanner = $true
                        }
                        if ($inBanner -and $trimmed.Length -gt 0) {
                            Write-Host "        $trimmed" -ForegroundColor Green
                        }
                    }
                    return
                }
            }
        } catch {
            # File might be locked briefly; retry on next iteration
        }
        Start-Sleep -Milliseconds 500
    }
    Write-Host "        [timeout] $ServiceName did not report startup within ${TimeoutSeconds}s - check logs" -ForegroundColor Yellow
}

# ── Commands ─────────────────────────────────────────────────────────
function Resolve-GoExecutablePath {
    param(
        [Parameter(Mandatory = $true)]
        [string]$ServiceName,
        [Parameter(Mandatory = $true)]
        [string]$ServiceDir
    )

    $preferred = Join-Path $GoBinDir "$ServiceName.exe"
    if (Test-Path $preferred) {
        return $preferred
    }

    $fallback = Join-Path $ServiceDir "$ServiceName.exe"
    if (Test-Path $fallback) {
        return $fallback
    }

    return $null
}

function Test-InstanceProcessIdentity {
    param([string]$Name, [hashtable]$Info, [string]$InstanceKey, [int]$Total, $Process, [string]$RecordedConfigPath = '')
    $svcDir = Join-Path $GoRoot $Info.Dir
    $executablePaths = @((Join-Path $GoBinDir "$Name.exe"), (Join-Path $svcDir "$Name.exe"))
    $commandLine = ([string]$Process.CommandLine).Replace('/', '\')
    if ($executablePaths -notcontains [string]$Process.ExecutablePath) {
        $goCommand = Get-Command go -ErrorAction SilentlyContinue
        if (-not $goCommand -or $Process.ExecutablePath -ne $goCommand.Source) { return $false }
        # go.exe 是全机共用的;只有绝对源码路径能证明它属于本仓库。旧的相对路径命令无法核实,
        # 保守拒绝复用,避免另一个仓库同名 chat.go 被当成本实例。
        $entryPattern = [regex]::Escape((Join-Path $svcDir $Info.Entry).Replace('/', '\'))
        if ($commandLine -notmatch "(?:^|\s)`"?run`"?\s+`"?$entryPattern`"?(?=\s|$)") { return $false }
    }
    # 兼容旧 PID 文件;身份必须同时匹配仓库内二进制和本实例配置,不能只凭 PID 存活。
    $configPaths = @((Join-Path $DerivedEtcDir "$InstanceKey.yaml"))
    if ($InstanceKey -eq $Name) {
        $configPaths += $Info.ConfigFile, (Join-Path $svcDir $Info.ConfigFile)
    }
    if (-not [string]::IsNullOrWhiteSpace($RecordedConfigPath)) { $configPaths += $RecordedConfigPath }
    $flagPattern = [regex]::Escape($Info.ConfigFlag)
    foreach ($path in $configPaths) {
        $pathPattern = [regex]::Escape($path.Replace('/', '\'))
        # 启动参数逐个加引号(ConvertTo-ServiceProcessArgument),真实命令行是 "-f" "<path>",开关本身也带引号。
        if ($commandLine -match "(?:^|\s)`"?$flagPattern`"?\s+(?:`"$pathPattern`"|$pathPattern)(?=\s|$)") { return $true }
    }
    return $false
}

# stop、status 用:PID 记录对应的进程就是这个实例才返回 $true(可执行文件与配置都对得上,判据同 start 复用时的 Test-InstanceProcessIdentity)。
# 重启之后 PID 可能已经发给了别的程序:对不上的不发 Ctrl+C(会送到那个控制台上的全部进程)、不杀进程树、不报 RUNNING。
# 服务不在目录里、进程查不到也返回 $false;进程查询本身失败就抛错(同 start),不当成「不是本实例」把记录丢掉。
function Test-TrackedInstanceIdentity {
    param([string]$Name, [hashtable]$Info, [string]$InstanceKey, [hashtable]$Entry)
    if ($null -eq $Info -or $Entry.Pid -le 0) { return $false }
    $process = Get-CimInstance Win32_Process -Filter "ProcessId = $($Entry.Pid)" -ErrorAction Stop
    if (-not $process) { return $false }
    return Test-InstanceProcessIdentity -Name $Name -Info $Info -InstanceKey $InstanceKey -Process $process -RecordedConfigPath $Entry.ConfigPath
}

function Get-TrackedRunningInstance {
    param([string]$Name, [hashtable]$Info, [string]$InstanceKey, $RawValue, [int]$FallbackPort)
    $existing = Read-InstanceEntry -RawValue $RawValue -FallbackService $Name -FallbackPort $FallbackPort
    if (-not $existing -or $existing.Pid -le 0) { return $null }
    $existingProcess = Get-CimInstance Win32_Process -Filter "ProcessId = $($existing.Pid)" -ErrorAction Stop
    if (-not $existingProcess) { return $null }
    if ($existing.Service -ne $Name -or -not (Test-InstanceProcessIdentity -Name $Name -Info $Info -InstanceKey $InstanceKey -Process $existingProcess -RecordedConfigPath $existing.ConfigPath)) {
        throw "[pid] $InstanceKey : PID $($existing.Pid) 的可执行文件或配置不匹配,请核对 PID 记录;不会复用或终止该进程。"
    }
    return $existing
}

function Reserve-RunningInstancePorts {
    param([pscustomobject]$Pids, [hashtable]$ReservedPorts)
    $runningOwners = @{}
    foreach ($property in $Pids.PSObject.Properties) {
        $instanceKey = $property.Name
        $name = if ($ServiceCatalogue.Contains($instanceKey)) { $instanceKey }
                elseif ($instanceKey -match '^(?:z\d+_)?(?<svc>.+?)(?:_\d+)?$' -and $ServiceCatalogue.Contains($Matches.svc)) { $Matches.svc }
                else { continue }
        $info = $ServiceCatalogue[$name]
        $existing = Get-TrackedRunningInstance -Name $name -Info $info -InstanceKey $instanceKey -RawValue $property.Value -FallbackPort $info.Port
        if (-not $existing -or $existing.Port -le 0) { continue }
        if ($runningOwners.ContainsKey($existing.Port)) {
            throw "[port] $instanceKey 与 $($runningOwners[$existing.Port]) 的运行记录占用同一端口 $($existing.Port),请核对实例。"
        }
        $runningOwners[$existing.Port] = $instanceKey
        # 活实例可能仍在初始化,尚未 LISTEN。必须在任何新分配之前预留它的实际端口,
        # 并覆盖同端口的原始计划占位;后续新实例会避让或明确报错,不会抢占该端口。
        $ReservedPorts[$existing.Port] = $instanceKey
    }
}

function ConvertTo-ServiceProcessArgument {
    param([AllowEmptyString()][Parameter(Mandatory)][string]$Value)
    if($Value.Contains([char]0) -or $Value.Contains("`r") -or $Value.Contains("`n")){throw '启动参数不能包含NUL或换行'}
    # Start-Process会把数组重新拼成命令行，完整私有路径必须保留为一个argv。
    $escaped=[regex]::Replace($Value,'(\\*)"','${1}${1}\"')
    $escaped=[regex]::Replace($escaped,'(\\+)$','${1}${1}')
    return '"'+$escaped+'"'
}

function Start-ServiceInstance {
    param(
        [string]$Name,
        [hashtable]$Info,
        [int]$Index,
        [int]$Total,
        [pscustomobject]$Pids,
        [switch]$UseExe,
        [hashtable]$ReservedPorts = @{}
    )

    $svcDir = Join-Path $GoRoot $Info.Dir
    $instanceKey = Get-InstanceKey -Name $Name -Index $Index -Total $Total

    # 必须先确认能否复用再派生配置,否则重复 start 会改写仍在运行实例的 yaml。
    if ($Pids.PSObject.Properties.Name -contains $instanceKey) {
        $existing = Get-TrackedRunningInstance -Name $Name -Info $Info -InstanceKey $instanceKey -RawValue $Pids.$instanceKey -FallbackPort (Get-InstancePort -Info $Info -Index $Index)
        if ($existing) {
            $ReservedPorts[$existing.Port] = $instanceKey
            Write-Host "[skip]  $instanceKey (PID $($existing.Pid) already running on :$($existing.Port))" -ForegroundColor Yellow
            return $null
        }
    }
    $cfg = Resolve-InstanceConfig -Name $Name -Info $Info -Index $Index -Total $Total -ReservedPorts $ReservedPorts
    $writerEnvironment=$null
    $bootMaintenanceArgs=@()
    if ($Name -in @('db','data_service','login','chat','friend','guild','mail','rank','payment','match','trade','player_inbox')) {
        $selectedConfig=''
        $writerEnvironment=Get-SqlWriterBootEnvironment -InstanceKey $instanceKey -RepoRoot $RepoRoot -ServiceName $Name -SelectedRuntimeConfigFile ([ref]$selectedConfig) -PreparedRuntimeArguments ([ref]$bootMaintenanceArgs) -PrepareOnlySupported:($Name -in @('db','data_service','login','chat','friend','guild','mail','rank','payment','match','trade','player_inbox'))
        $listen=(Get-YamlScalar -Path $selectedConfig -KeyPath 'ListenOn').Value
        if($listen -cnotmatch '^(?:\[[0-9A-Fa-f:]+\]|[A-Za-z0-9_.-]+):(?<port>[1-9][0-9]{0,4})$' -or [int]$Matches.port -ne $cfg.Port){throw '每boot完整配置的ListenOn与本次实例固定端口不符，不能写回或挪用别人的配置'}
        if($Zone -gt 0 -and (Get-InstanceConfigZoneId -ConfigPath $selectedConfig) -ne $Zone){throw '每boot完整配置ZoneId与本次实例不符'}
        $cfg.Path=$selectedConfig;$cfg.FullPath=$selectedConfig;$cfg.Derived=$false
    }else{Assert-PublicationStartAllowed -RepoRoot $RepoRoot}
    $logOut  = Join-Path $LogDir "$instanceKey.stdout.log"
    $logErr  = Join-Path $LogDir "$instanceKey.stderr.log"

    $configFlag = $Info.ConfigFlag
    $configArg  = $cfg.Path
    $maintenanceArgs=$bootMaintenanceArgs
    if($MaintenanceDrainPlan -or $MaintenanceDrainDir -or $MaintenanceDrainSha256){
        if($Name -notin @('db','login')){throw '该服务没有正式runtime drain入口，不能把未知flag当维护闭合'}
        if(-not [IO.Path]::IsPathRooted($MaintenanceDrainPlan) -or -not [IO.Path]::IsPathRooted($MaintenanceDrainDir) -or $MaintenanceDrainSha256 -cnotmatch '^[a-f0-9]{64}$' -or (Get-MaintenanceSha256 -Path $MaintenanceDrainPlan) -cne $MaintenanceDrainSha256){throw 'runtime drain Receipt/私有目录/rawSHA必须显式完整绑定'}
        if(-not [IO.Directory]::Exists($MaintenanceDrainDir) -or (Get-Item -LiteralPath $MaintenanceDrainDir).Attributes -band [IO.FileAttributes]::ReparsePoint){throw 'runtime drain目录缺失或为重解析点'}
        $explicit=@('-maintenance-drain-plan',[IO.Path]::GetFullPath($MaintenanceDrainPlan),'-maintenance-drain-dir',[IO.Path]::GetFullPath($MaintenanceDrainDir),'-maintenance-drain-sha256',$MaintenanceDrainSha256)
        if($bootMaintenanceArgs.Count -ne 0 -and ($bootMaintenanceArgs -join "`n") -cne ($explicit -join "`n")){throw '显式维护参数不能替换同新boot已固定prepare-only原件'}
        $maintenanceArgs=$explicit
    }


    # 资产通道签名密钥(规格 §4.32,90 清单 G-04 指派 B5b)。guild 的 etc/guild.yaml 打开了 AssetOp,
    # 启动时读不到 ≥32 字节的 MMORPG_ASSET_OP_SECRET_GUILD 即拒启;值取自 run/secrets/assetop-dev.env
    # (由 lib 首次随机生成,与 scene 同一把),**只在没设时兜底**、不回显值、finally 里还原。
    # **只对 guild 注入,且只给 guild 这一把**:lib 会把两把都补进环境,trade 那把在启动 guild 前摘掉,
    # 按最小权限给(AGENTS §11.3,同 cpp_nodes.ps1 只给 scene 注入)。trade 的注入不在本批范围。
    # 仅限本机 dev:预发 / 生产的密钥由部署侧注入(k8s_deploy.ps1 Resolve-InjectedSecret -MinLength 32)。
    $injectAssetOpSecret = ($Name -in @('guild', 'mail', 'data_service'))
    $prevAssetOpSecrets = $null
    $previousAccountDirectorySecrets = $null
    # MailAdmin admin 生产者签名密钥(docs/design/mail-system.md §2.3):**只对 mail 注入、只给这一把**;值取自 run/secrets/mail-admin-producer-dev.env
    # (lib 首次随机生成,与本机 robot mail-smoke / cmd/mailadmin 读同一份),只在没设时兜底、不回显值、finally 里还原。
    # 仅限本机 dev:预发 / 生产由 k8s_deploy.ps1 经 Secret domain-service-secrets 的 mail-producer-admin 注入,部署链从不调用这里。
    # lib 函数只在 mail 分支里调用:go_services_ports.tests.ps1 按 AST 只加载本文件的函数(不执行顶层 dot-source)再起 chat / trade,
    # 无条件调用会让那些用例报「命令未找到」。
    $injectMailAdminToken = ($Name -eq 'mail')
    $prevMailAdminToken = $null
    # 全球匹配链路的本机开发密钥:match 拿全部,rank / player_inbox / guild 只拿自己验签或签名的那一把(battle 见 cpp_nodes.ps1)。
    # 值取自 run/secrets/match-dev.env(lib 首次随机生成),只在没设时兜底、不回显、finally 里还原;部署链从不调用这里。
    # lib 函数同样只在分支里调用,理由同上一段。
    $matchDevSecretService = if ($Name -in @('match','rank','player_inbox','guild')) { $Name.Replace('_','-') } else { '' }
    $prevMatchDevSecrets = $null
    # mail、rank、match 的生产者签名密钥(match 只拿群仙问道赛领奖邮件那一把),同样只在分支里调用、finally 里还原;部署链从不调用这里。
    $producerDevSecretService = if ($Name -in @('mail','rank','match')) { $Name } else { '' }
    $prevProducerDevSecrets = $null
    # 角色护栏的密钥:data_service 拿全部,参与者拿自己和协调者那把,chat、go/db 只拿自己那把。同样只在分支里调用、finally 里还原;部署链从不调用这里。
    $roleFenceDevSecretService = if ($Name -in @('data_service','guild','trade','mail','match','player_inbox','friend','chat','db')) { $Name.Replace('_','-') } else { '' }
    $prevRoleFenceDevSecrets = $null
    $previousGateIdentityEnvironment = $null
    $savedWriterEnvironment = $null
    $savedChatDsn = [Environment]::GetEnvironmentVariable('CHAT_AUTHORITY_DSN', 'Process')
	$savedMatchMigrationUser = [Environment]::GetEnvironmentVariable('MATCH_MIGRATION_USER', 'Process')
	$savedMatchMigrationPassword = [Environment]::GetEnvironmentVariable('MATCH_MIGRATION_PASSWORD', 'Process')
	$savedDatabaseAllowlist = [Environment]::GetEnvironmentVariable('DB_ALLOWED_DATABASES','Process')
    # match 的 GM 客户端指令第二道锁读 MATCH_RUN_MODE(go/match/internal/svc/run_mode.go):单独起 match 也只在没设时兜底成 dev,
    # 与 cpp_nodes.ps1 对 GATE_RUN_MODE / SCENE_RUN_MODE 同一条纪律,finally 里还原;部署链从不调用这里,生产恒为 prod。
    $savedMatchRunMode = [Environment]::GetEnvironmentVariable('MATCH_RUN_MODE', 'Process')
    try {
        if ($Name -eq 'match' -and [string]::IsNullOrWhiteSpace($savedMatchRunMode)) { $env:MATCH_RUN_MODE = 'dev' }
        if ($Name -in @('login','chat','friend','guild','trade','match','mail','rank','payment')) {
            $previousGateIdentityEnvironment = Enter-LocalGateIdentityEnvironment -RepoRoot $RepoRoot
        }
        if($null -ne $writerEnvironment){$savedWriterEnvironment=Enter-SqlWriterBootEnvironment -Environment $writerEnvironment}
        if ($Name -eq 'chat') { $null = Get-LocalChatAuthoritySettings -ConfigPath $cfg.FullPath -RequireDsn }
		# 显式迁移CLI的凭据不能被任意常驻服务顺带继承。
		[Environment]::SetEnvironmentVariable('MATCH_MIGRATION_USER', $null, 'Process')
		[Environment]::SetEnvironmentVariable('MATCH_MIGRATION_PASSWORD', $null, 'Process')
		if ($Name -in @('data_service','db') -and [string]::IsNullOrWhiteSpace($savedDatabaseAllowlist)) {
			$declaredDatabases = [Environment]::GetEnvironmentVariable('MMORPG_DB_ALLOWED_DATABASES','Process')
			if ([string]::IsNullOrWhiteSpace($declaredDatabases)) { throw '全球DS/DB必须显式提供同一DB_ALLOWED_DATABASES（或MMORPG_DB_ALLOWED_DATABASES），不得从当前Zone推导玩家库白名单。' }
			[Environment]::SetEnvironmentVariable('DB_ALLOWED_DATABASES',$declaredDatabases,'Process')
		}
        # go/db 常驻进程禁止启动期 DDL(InitDB 见到 DB_AUTO_MIGRATE_SCHEMA=1 直接拒启)。本机的表由写者启动目录生成器先用 go/db cmd/migrate 建好。
        # 聊天SQL账号仅交给chat；其它本机服务不得顺带继承此能力。
        if ($Name -ne 'chat') { [Environment]::SetEnvironmentVariable('CHAT_AUTHORITY_DSN', $null, 'Process') }
        $accountDirectoryService = $Name.Replace('_','-')
        if ($accountDirectoryService -in @('data-service','login','trade','match','scene-manager','db','player-inbox','payment','content-guard')) {
            $previousAccountDirectorySecrets = Backup-AccountDirectoryDevSecrets -Service $accountDirectoryService
            Initialize-AccountDirectoryDevSecrets -RepoRoot $RepoRoot -Service $accountDirectoryService
        }
        if ($injectAssetOpSecret) {
            # Backup 必须在 try 之内:Initialize 抛错时环境变量可能已被改了一半,放在外面就进不了 finally。
            $prevAssetOpSecrets = Backup-AssetOpDevSecrets
            Initialize-AssetOpDevSecrets -RepoRoot $RepoRoot | Out-Null
            Remove-Item Env:MMORPG_ASSET_OP_SECRET_TRADE -ErrorAction SilentlyContinue
            if ($Name -ne 'guild') { Remove-Item Env:MMORPG_ASSET_OP_SECRET_GUILD -ErrorAction SilentlyContinue }
            if ($Name -ne 'mail') { Remove-Item Env:MMORPG_ASSET_OP_SECRET_MAIL -ErrorAction SilentlyContinue }
            if ($Name -ne 'data_service') { Remove-Item Env:MMORPG_ASSET_OP_SECRET_DATA_SERVICE -ErrorAction SilentlyContinue }
        }
        if ($injectMailAdminToken) {
            $prevMailAdminToken = Backup-MailAdminDevToken
            Initialize-MailAdminDevToken -RepoRoot $RepoRoot | Out-Null
        }
        if ($matchDevSecretService) {
            $prevMatchDevSecrets = Backup-MatchDevSecrets -Service $matchDevSecretService
            Initialize-MatchDevSecrets -RepoRoot $RepoRoot -Service $matchDevSecretService
        }
        if ($producerDevSecretService) {
            $prevProducerDevSecrets = Backup-ProducerDevSecrets -Service $producerDevSecretService
            Initialize-ProducerDevSecrets -RepoRoot $RepoRoot -Service $producerDevSecretService
        }
        if ($roleFenceDevSecretService) {
            $prevRoleFenceDevSecrets = Backup-RoleFenceDevSecrets -Service $roleFenceDevSecretService
            Initialize-RoleFenceDevSecrets -RepoRoot $RepoRoot -Service $roleFenceDevSecretService
        }

        # 下面两处 Start-Process 必须保持每个实例一个独立(隐藏)控制台:-WindowStyle Hidden,且不得加 -NoNewWindow。
        # 优雅停(Invoke-Stop)是往目标的控制台投递 Ctrl+C,而 Ctrl+C 会送到附着在同一控制台上的全部进程;
        # 共用控制台时停一个服务会把同控制台的其它服务、甚至本脚本所在的终端一起打断。
        # tools/scripts/tests/go_services_stop.tests.ps1 有契约用例钉住这一点。
        if ($UseExe) {
            $exePath = Resolve-GoExecutablePath -ServiceName $Name -ServiceDir $svcDir
            if (-not $exePath) {
                Write-Warning "Skipping '$instanceKey': executable not found. Run -Command build first or place $Name.exe in bin\go_services\ or $svcDir."
                return $null
            }

            Write-Host "[start-exe] $instanceKey  :$($cfg.Port)  ($($Info.Desc))" -ForegroundColor Cyan

            # 重定向会截断同名文件:紧挨着 Start-Process 先把上一轮的挪走(契约见 tests/previous_run_log_archive.tests.ps1)。
            Move-PreviousRunLog -LogFile $logOut, $logErr -ArchiveDir $LogArchiveDir
            $proc = Start-Process -FilePath $exePath `
                -ArgumentList (@(@($configFlag, $configArg)+$maintenanceArgs | ForEach-Object {ConvertTo-ServiceProcessArgument -Value $_})) `
                -WorkingDirectory $svcDir `
                -RedirectStandardOutput $logOut `
                -RedirectStandardError  $logErr `
                -PassThru `
                -WindowStyle Hidden
        }
        else {
            Write-Host "[start] $instanceKey  :$($cfg.Port)  ($($Info.Desc))" -ForegroundColor Cyan

            # 重定向会截断同名文件:紧挨着 Start-Process 先把上一轮的挪走(契约见 tests/previous_run_log_archive.tests.ps1)。
            Move-PreviousRunLog -LogFile $logOut, $logErr -ArchiveDir $LogArchiveDir
            $proc = Start-Process -FilePath "go" `
                -ArgumentList (@(@("run", (Join-Path $svcDir $Info.Entry), $configFlag, $configArg)+$maintenanceArgs | ForEach-Object {ConvertTo-ServiceProcessArgument -Value $_})) `
                -WorkingDirectory $svcDir `
                -RedirectStandardOutput $logOut `
                -RedirectStandardError  $logErr `
                -PassThru `
                -WindowStyle Hidden
        }
    } finally {
        if ($null -ne $previousGateIdentityEnvironment) { Restore-LocalGateIdentityEnvironment $previousGateIdentityEnvironment }
        Restore-SqlWriterBootEnvironment -Saved $savedWriterEnvironment
		[Environment]::SetEnvironmentVariable('MATCH_MIGRATION_USER', $savedMatchMigrationUser, 'Process')
		[Environment]::SetEnvironmentVariable('MATCH_MIGRATION_PASSWORD', $savedMatchMigrationPassword, 'Process')
		[Environment]::SetEnvironmentVariable('DB_ALLOWED_DATABASES',$savedDatabaseAllowlist,'Process')
        [Environment]::SetEnvironmentVariable('CHAT_AUTHORITY_DSN', $savedChatDsn, 'Process')
        [Environment]::SetEnvironmentVariable('MATCH_RUN_MODE', $savedMatchRunMode, 'Process')
        # 没注入过就没什么可还原的($prevAssetOpSecrets 仍是 $null);还原同时把摘掉的 trade 那把放回去。
        if ($injectAssetOpSecret) { Restore-AssetOpDevSecrets $prevAssetOpSecrets }
        Restore-AccountDirectoryDevSecrets $previousAccountDirectorySecrets
        if ($injectMailAdminToken) { Restore-MailAdminDevToken $prevMailAdminToken }
        if ($matchDevSecretService) { Restore-MatchDevSecrets $prevMatchDevSecrets }
        if ($producerDevSecretService) { Restore-ProducerDevSecrets $prevProducerDevSecrets }
        if ($roleFenceDevSecretService) { Restore-RoleFenceDevSecrets $prevRoleFenceDevSecrets }
    }

    # Windows 刚返回进程句柄时模块路径可能尚不可读，沿用启动时解析的可执行文件。
    $startedExecutable = $proc.Path
    if ([string]::IsNullOrWhiteSpace($startedExecutable)) {
        $startedExecutable = if ($UseExe) { $exePath } else { (Get-Command go -CommandType Application -ErrorAction Stop).Source }
    }
    $entry = [pscustomobject]@{
        Pid     = $proc.Id
        Port    = $cfg.Port
        Service = $Name
        StartTimeUtcTicks = $proc.StartTime.ToUniversalTime().Ticks
        ExecutablePath = $startedExecutable
        ExecutableSha256 = Get-MaintenanceSha256 -Path $startedExecutable
        AllowChildProcess = -not $UseExe
        ConfigPath = $cfg.Path
    }
    $Pids | Add-Member -NotePropertyName $instanceKey -NotePropertyValue $entry -Force
    if ($cfg.Derived) {
        Write-Host "        PID $($proc.Id)  cfg -> $($cfg.FullPath)" -ForegroundColor DarkGray
    }
    Write-Host "        logs -> run\logs\go_services\$instanceKey.*.log" -ForegroundColor DarkGray

    return [pscustomobject]@{
        InstanceKey = $instanceKey
        LogFile     = $logOut
        Port        = $cfg.Port
        ProcessId   = $proc.Id
        AllowChildProcess = -not $UseExe
        Tier        = if ($Info.ContainsKey('Tier')) { [int]$Info.Tier } else { 99 }
    }
}

# Build a flat plan of (name, index, total, info, tier) entries. Validation
# (multi-instance allow, missing dirs) happens here so we can still group
# by tier afterwards without re-scanning.
function New-InstancePlan {
    param([string[]]$Names, [hashtable]$ReservedPorts)
    $plan = @()
    foreach ($name in $Names) {
        $info = $ServiceCatalogue[$name]
        $svcDir = Join-Path $GoRoot $info.Dir
        if (-not (Test-Path $svcDir)) {
            Write-Warning "Skipping '$name': directory $svcDir does not exist."
            continue
        }
        $count = Get-ServiceInstanceCount -Name $name
        $tier  = if ($info.ContainsKey('Tier')) { [int]$info.Tier } else { 99 }
        for ($i = 1; $i -le $count; $i++) {
            $instanceKey = Get-InstanceKey -Name $name -Index $i -Total $count
            $requestedPort = Get-InstancePort -Info $info -Index $i
            if ($ReservedPorts.ContainsKey($requestedPort)) {
                throw "[port] $instanceKey 与 $($ReservedPorts[$requestedPort]) 计划使用同一原始端口 $requestedPort,请核对配置。"
            }
            # 提前预留后续实例的原始端口,前面的保留区间避让不能抢占它。
            $ReservedPorts[$requestedPort] = $instanceKey
            $plan += [pscustomobject]@{
                Name = $name; Info = $info; Index = $i; Total = $count; Tier = $tier
            }
        }
    }
    return $plan
}

# 写者启动目录生成器(lib/sql_boot_catalog_local.ps1)用:不起进程,按 start 的同一规则预留端口、派生配置,
# 把每个实例的配置路径和实际端口写成 JSON,生成器据此产出 ListenOn 对得上的每 boot 配置。
# 已在运行的实例标 Running:start 会跳过它们,不需要新授权。
function Invoke-PlanInstances {
    if ([string]::IsNullOrWhiteSpace($InstancePlanOutput) -or -not [IO.Path]::IsPathRooted($InstancePlanOutput)) {
        throw 'plan-instances 必须用 -InstancePlanOutput 指定绝对输出路径。'
    }
    $names = Resolve-ServiceList -Requested $Services
    $pids = Read-PidFile
    $reservedPorts = @{}
    $plan = @(New-InstancePlan -Names $names -ReservedPorts $reservedPorts)
    Reserve-RunningInstancePorts -Pids $pids -ReservedPorts $reservedPorts
    $instances = @()
    foreach ($p in $plan) {
        $instanceKey = Get-InstanceKey -Name $p.Name -Index $p.Index -Total $p.Total
        $existing = $null
        if ($pids.PSObject.Properties.Name -contains $instanceKey) {
            $existing = Get-TrackedRunningInstance -Name $p.Name -Info $p.Info -InstanceKey $instanceKey -RawValue $pids.$instanceKey -FallbackPort (Get-InstancePort -Info $p.Info -Index $p.Index)
        }
        if ($existing) {
            $reservedPorts[$existing.Port] = $instanceKey
            $instances += [pscustomobject]@{ InstanceKey = $instanceKey; Service = $p.Name; Running = $true; Port = $existing.Port; ConfigPath = '' }
            continue
        }
        $cfg = Resolve-InstanceConfig -Name $p.Name -Info $p.Info -Index $p.Index -Total $p.Total -ReservedPorts $reservedPorts
        # 和启动同一个读法、同一个判据:配置写不进目标区号就在计划阶段拒绝。
        if ($Zone -gt 0 -and (Get-InstanceConfigZoneId -ConfigPath $cfg.FullPath) -ne $Zone) { throw "[plan] $instanceKey : the derived config does not carry zone $Zone." }
        $instances += [pscustomobject]@{ InstanceKey = $instanceKey; Service = $p.Name; Running = $false; Port = $cfg.Port; ConfigPath = $cfg.FullPath }
    }
    # 单区(Zone=0)的计划常常只点名部分服务,这里不绑,行为不变。
    if ($Zone -gt 0) { Update-PlannedRoleFenceConfigs -Instances $instances }
    # 空列表和单元素都要保持 JSON 数组形状。
    [IO.File]::WriteAllText($InstancePlanOutput, (ConvertTo-Json -InputObject ([object[]]$instances) -Depth 4), [Text.UTF8Encoding]::new($false))
}

function Reserve-SqlBootCatalogPorts {
    param([hashtable]$ReservedPorts)
    $catalogPath = [Environment]::GetEnvironmentVariable('MMORPG_SQL_BOOT_CATALOG', 'Process')
    if ([string]::IsNullOrWhiteSpace($catalogPath) -or -not (Test-Path -LiteralPath $catalogPath -PathType Leaf)) { return }
    $catalog = Read-MaintenanceJson -Path $catalogPath
    foreach ($key in $catalog.Keys) {
        $entry = $catalog[$key]
        if ($null -eq $entry -or -not $entry.Contains('runtimeConfigFile')) { continue }
        $cfgFile = [string]$entry['runtimeConfigFile']
        if ([string]::IsNullOrWhiteSpace($cfgFile) -or -not (Test-Path -LiteralPath $cfgFile -PathType Leaf)) { continue }
        $listen = [string](Get-YamlScalar -Path $cfgFile -KeyPath 'ListenOn').Value
        if ($listen -cmatch '^(?:\[[0-9A-Fa-f:]+\]|[A-Za-z0-9_.-]+):(?<port>[1-9][0-9]{0,4})$') {
            $port = [int]$Matches.port
            if (-not $ReservedPorts.ContainsKey($port)) {
                $ReservedPorts[$port] = [string]$key
            }
        }
    }
}

function Invoke-Start {
    param(
        [switch]$UseExe
    )

    $names = Resolve-ServiceList -Requested $Services
    $pids  = Read-PidFile
    $launchedServices = @()
    $reservedPorts = @{}

    if (-not (Test-Path $LogDir)) { New-Item -ItemType Directory -Path $LogDir -Force | Out-Null }

    $plan = @(New-InstancePlan -Names $names -ReservedPorts $reservedPorts)

    if ($plan.Count -eq 0) {
        Write-Host "No services to launch." -ForegroundColor Yellow
        return
    }
    # 包括未请求的已运行实例与本轮 SQL boot catalog 已规划端口，分批启动不能抢走其他实例端口。
    Reserve-RunningInstancePorts -Pids $pids -ReservedPorts $reservedPorts
    Reserve-SqlBootCatalogPorts -ReservedPorts $reservedPorts

    if ($NoTier) {
        # Legacy parallel path: launch every instance back-to-back, then wait
        # for startup banners at the end. Useful when caller knows there is no
        # cross-service dial dependency to honor.
        foreach ($p in $plan) {
            $launched = Start-ServiceInstance -Name $p.Name -Info $p.Info -Index $p.Index -Total $p.Total -Pids $pids -UseExe:$UseExe -ReservedPorts $reservedPorts
            if ($launched) {
                $launchedServices += $launched
                # 起一个记一个:后面的实例抛错时,已经起来的进程照样在 PID 文件里,stop 停得到,下次 start 也认得出。
                Write-PidFile $pids
            }
        }
        Write-PidFile $pids
        if ($launchedServices.Count -gt 0) {
            Write-Host "`nWaiting for startup confirmation..." -ForegroundColor DarkGray
            foreach ($svc in $launchedServices) {
                Wait-ForStartupBanner -LogFile $svc.LogFile -ServiceName $svc.InstanceKey
            }
        }
        Write-Host "`nAll requested services launched. Use -Command status to check health." -ForegroundColor Green
        return
    }

    # Tier-staged path. Group plan entries by tier ascending. Within a tier we
    # launch all instances in parallel, then issue a TCP LISTEN probe for each
    # before moving on. The probe is a soft gate: timeout warns and continues
    # so a stuck service never blocks the whole batch.
    $tiers = $plan | Group-Object -Property Tier | Sort-Object { [int]$_.Name }
    foreach ($tierGroup in $tiers) {
        $tierName = $tierGroup.Name
        $entries  = $tierGroup.Group
        Write-Host "`n--- Tier $tierName ($($entries.Count) instance(s)) ---" -ForegroundColor Cyan

        $launchedThisTier = @()
        foreach ($p in $entries) {
            $launched = Start-ServiceInstance -Name $p.Name -Info $p.Info -Index $p.Index -Total $p.Total -Pids $pids -UseExe:$UseExe -ReservedPorts $reservedPorts
            if ($launched) {
                $launchedServices += $launched
                $launchedThisTier += $launched
                # 起一个记一个:同一层后面的实例抛错时,已经起来的进程照样在 PID 文件里,stop 停得到,下次 start 也认得出。
                Write-PidFile $pids
            }
        }

        # Persist PIDs after each tier so a Ctrl+C between tiers does not lose state.
        Write-PidFile $pids

        if ($launchedThisTier.Count -gt 0) {
            Write-Host "  waiting up to ${TierReadySeconds}s for tier $tierName to LISTEN..." -ForegroundColor DarkGray
            foreach ($svc in $launchedThisTier) {
                $ok = Wait-TcpListenReady -Port $svc.Port -TimeoutSeconds $TierReadySeconds -ProcessId $svc.ProcessId -AllowChildProcess:$svc.AllowChildProcess
                if ($ok) {
                    Write-Host "  [ready]   $($svc.InstanceKey) :$($svc.Port)" -ForegroundColor Green
                } else {
                    Write-Host "  [warn]    $($svc.InstanceKey) :$($svc.Port) not LISTEN within ${TierReadySeconds}s; continuing anyway" -ForegroundColor Yellow
                }
            }
        }
    }

    if ($launchedServices.Count -gt 0) {
        Write-Host "`nWaiting for startup banners..." -ForegroundColor DarkGray
        foreach ($svc in $launchedServices) {
            Wait-ForStartupBanner -LogFile $svc.LogFile -ServiceName $svc.InstanceKey
        }
    }

    Write-Host "`nAll requested services launched. Use -Command status to check health." -ForegroundColor Green
}

# ── Helpers (graceful stop) ──────────────────────────────────────────
# 下面几个函数只读参数与本脚本的 param(-StopTimeoutSeconds),不依赖其它脚本级变量;
# 测试经 AST 只加载函数,并把 Send-ConsoleCtrlC / Wait-ProcessExit / Stop-ProcessTree / Get-StopClockSeconds 换成桩。

# 某个实例 Ctrl+C 之后等多久:-StopTimeoutSeconds >0 优先,其次目录键 StopTimeoutSeconds,默认 25。
# $Info 为 $null(PID 记录里的服务已不在目录中)时取默认值。
function Get-GracefulStopSeconds {
    param([hashtable]$Info)
    if ($StopTimeoutSeconds -gt 0) { return [int]$StopTimeoutSeconds }
    if ($null -ne $Info -and $Info.ContainsKey('StopTimeoutSeconds') -and [int]$Info.StopTimeoutSeconds -gt 0) {
        return [int]$Info.StopTimeoutSeconds
    }
    return 25
}

# 辅助进程执行的脚本文本:脱离自己的控制台 → 附着到目标进程的控制台 → 让自己忽略 Ctrl+C →
# 向该控制台的全部进程(进程组 0)投递 CTRL_C_EVENT。PID 以 [int] 形式嵌入文本,没有注入面。
# 退出码:0 = 已投递;2 = AttachConsole 失败(目标已退出 / 没有控制台 / 权限不足);
#        3 = GenerateConsoleCtrlEvent 失败;其它非 0(如 Add-Type 编译失败)同样视为没投递出去。
function Get-ConsoleCtrlCHelperScript {
    param([Parameter(Mandatory = $true)][int]$ProcessId)
    return @"
`$ErrorActionPreference = 'Stop'
Add-Type -Namespace MmorpgConsole -Name Native -MemberDefinition @'
[DllImport("kernel32.dll", SetLastError = true)] public static extern bool FreeConsole();
[DllImport("kernel32.dll", SetLastError = true)] public static extern bool AttachConsole(uint dwProcessId);
[DllImport("kernel32.dll", SetLastError = true)] public static extern bool SetConsoleCtrlHandler(IntPtr handlerRoutine, bool add);
[DllImport("kernel32.dll", SetLastError = true)] public static extern bool GenerateConsoleCtrlEvent(uint dwCtrlEvent, uint dwProcessGroupId);
'@
[void][MmorpgConsole.Native]::FreeConsole()
if (-not [MmorpgConsole.Native]::AttachConsole($ProcessId)) { exit 2 }
[void][MmorpgConsole.Native]::SetConsoleCtrlHandler([IntPtr]::Zero, `$true)
if (-not [MmorpgConsole.Native]::GenerateConsoleCtrlEvent(0, 0)) { exit 3 }
exit 0
"@
}

# 用当前宿主 exe(pwsh / powershell)起一个隐藏的短命辅助进程投递 Ctrl+C,返回是否投递成功。
# 不能在本进程里做:AttachConsole 要先 FreeConsole,会把本脚本从用户的终端上摘下来。
# 辅助进程正常 1~2 秒结束(主要是 Add-Type 编译);给 20 秒上限,超时杀掉辅助进程并按「没投递出去」处理,
# 调用方随即强杀目标,不会让 stop 无限挂住。
function Send-ConsoleCtrlC {
    param([Parameter(Mandatory = $true)][int]$ProcessId)
    $hostPath = (Get-Process -Id $PID).Path
    if ([string]::IsNullOrWhiteSpace($hostPath)) {
        Write-Warning "cannot resolve the current PowerShell executable; console interrupt for PID $ProcessId not sent"
        return $false
    }
    $helperScript = Get-ConsoleCtrlCHelperScript -ProcessId $ProcessId
    $encoded = [Convert]::ToBase64String([System.Text.Encoding]::Unicode.GetBytes($helperScript))
    try {
        $helper = Start-Process -FilePath $hostPath `
            -ArgumentList @('-NoProfile', '-NonInteractive', '-EncodedCommand', $encoded) `
            -WindowStyle Hidden `
            -PassThru
        # 先取一次句柄:进程退出后 Process 对象才能读到 ExitCode(Start-Process -PassThru 的已知坑)。
        $null = $helper.Handle
        if (-not $helper.WaitForExit(20000)) {
            Stop-Process -Id $helper.Id -Force -ErrorAction SilentlyContinue
            Write-Warning "console interrupt helper for PID $ProcessId did not finish within 20s"
            return $false
        }
        return ($helper.ExitCode -eq 0)
    } catch {
        Write-Warning "console interrupt helper for PID $ProcessId failed: $($_.Exception.Message)"
        return $false
    }
}

# 等进程退出,返回是否已退出。进程查不到(已退出)直接返回 $true。
function Wait-ProcessExit {
    param([Parameter(Mandatory = $true)][int]$ProcessId, [double]$TimeoutSeconds = 0)
    $proc = Get-Process -Id $ProcessId -ErrorAction SilentlyContinue
    if (-not $proc) { return $true }
    $timeoutMs = [int][Math]::Min([double][int]::MaxValue, [Math]::Max(0.0, $TimeoutSeconds * 1000.0))
    return [bool]$proc.WaitForExit($timeoutMs)
}

# 强杀整棵进程树。go run 模式下记录的 PID 是 go.exe,真正的服务是它的子进程,只杀 go.exe 不一定连带杀掉子进程。
# taskkill 失败(进程已不在 / 权限)时退回只杀该 PID,保持旧行为的下限。
function Stop-ProcessTree {
    param([Parameter(Mandatory = $true)][int]$ProcessId)
    $killed = $false
    try {
        $null = & taskkill.exe /PID $ProcessId /T /F 2>&1
        $killed = ($LASTEXITCODE -eq 0)
    } catch {
        $killed = $false
    }
    if (-not $killed) {
        Stop-Process -Id $ProcessId -Force -ErrorAction SilentlyContinue
    }
}

# 单调时钟(秒),只用于算等待剩余时间;测试里替换成桩。
function Get-StopClockSeconds {
    return [double][System.Diagnostics.Stopwatch]::GetTimestamp() / [double][System.Diagnostics.Stopwatch]::Frequency
}

# 停止本脚本启动的实例。默认优雅停,分三段:
#   1. 对全部存活目标投递 Ctrl+C(-ForceStop 时直接强杀);投递不出去的立刻强杀进程树。
#   2. 按各自的截止时间逐个等退出(Ctrl+C 是一起发的,所以等待是并行计时的);超时强杀进程树。
#   3. 已退出或查不到的实例照旧输出 [gone]。
# 为什么是 Ctrl+C:go-zero 的 proc 包在 Windows 上是空实现,服务端也没有停机端点;Go 运行时把 CTRL_C_EVENT
# 当作 os.Interrupt(= syscall.SIGINT)交给服务自己的 signal.Notify(如 go/db/db.go),这是唯一能走到
# 服务自身收尾逻辑的办法。旧行为 Stop-Process -Force 对服务而言等同崩溃。
# go run 模式下 go.exe 收到中断后不退出,等子进程(真正的服务)退出后才退出,所以等 go.exe 就是等服务。
# 依赖每个实例有独立控制台,见 Start-ServiceInstance 里 Start-Process 处的注释。
function Invoke-Stop {
    $pids = Read-PidFile
    if (@($pids.PSObject.Properties).Count -eq 0) {
        Write-Host "No tracked services to stop." -ForegroundColor Yellow
        return
    }

    # Build the target instance key list. -Services filters by base service name
    # and expands to every running instance of that service (e.g. login_1, login_2).
    if ($Services.Count -gt 0) {
        $targetServices = Resolve-ServiceList -Requested $Services
        $instanceKeys = @()
        foreach ($prop in $pids.PSObject.Properties) {
            $info = if ($ServiceCatalogue.Contains($prop.Name)) { $ServiceCatalogue[$prop.Name] } else { $null }
            $port = if ($info) { $info.Port } else { 0 }
            $entry = Read-InstanceEntry -RawValue $prop.Value -FallbackService $prop.Name -FallbackPort $port
            if ($entry -and ($targetServices -contains $entry.Service)) {
                $instanceKeys += $prop.Name
            }
        }
    } else {
        $instanceKeys = @($pids.PSObject.Properties.Name)
    }

    # 第一段:先对全部目标投递 Ctrl+C,再统一等待 —— 逐个「发、等」会让总时长变成各服务等待之和。
    $pending = @()
    foreach ($key in $instanceKeys) {
        if ($pids.PSObject.Properties.Name -notcontains $key) { continue }
        $entry = Read-InstanceEntry -RawValue $pids.$key -FallbackService $key -FallbackPort 0
        $procId = $entry.Pid
        # PID 记录里的 Service 优先;旧格式记录(只有 PID)从实例键里剥掉 z<N>_ 前缀与 _<i> 后缀。核身份和定等待时限都用它。
        $svcName = [string]$entry.Service
        if (-not $ServiceCatalogue.Contains($svcName) -and $key -match '^(?:z\d+_)?(?<svc>.+?)(?:_\d+)?$' -and $ServiceCatalogue.Contains($Matches.svc)) {
            $svcName = $Matches.svc
        }
        $svcInfo = if ($ServiceCatalogue.Contains($svcName)) { $ServiceCatalogue[$svcName] } else { $null }
        $proc = $null
        try { $proc = Get-Process -Id $procId -ErrorAction Stop } catch { $proc = $null }
        if (-not $proc) {
            Write-Host "[gone]  $key (PID $procId not found)" -ForegroundColor DarkGray
        } elseif ($proc.HasExited) {
            Write-Host "[gone]  $key (PID $procId already exited)" -ForegroundColor DarkGray
        } elseif (-not (Test-TrackedInstanceIdentity -Name $svcName -Info $svcInfo -InstanceKey $key -Entry $entry)) {
            Write-Host "[gone]  $key (PID $procId is not this instance any more, likely reused after a restart; left untouched)" -ForegroundColor DarkGray
        } elseif ($ForceStop) {
            Stop-ProcessTree -ProcessId $procId
            Write-Host "[kill]  $key (PID $procId): -ForceStop; force-killed process tree" -ForegroundColor Magenta
        } elseif (-not (Send-ConsoleCtrlC -ProcessId $procId)) {
            Stop-ProcessTree -ProcessId $procId
            Write-Host "[kill]  $key (PID $procId): console interrupt not deliverable; force-killed process tree" -ForegroundColor Red
        } else {
            # 等待时限按服务取。
            $graceSeconds = Get-GracefulStopSeconds -Info $svcInfo
            $sentAt = Get-StopClockSeconds
            $pending += [pscustomobject]@{
                Key = $key; Pid = $procId; GraceSeconds = $graceSeconds; SentAt = $sentAt; Deadline = $sentAt + $graceSeconds
            }
        }
        # 只改内存里的记录;PID 文件在最后统一写回。中途被打断时文件不变,下次 stop 仍能找到这些实例。
        $pids.PSObject.Properties.Remove($key)
    }

    # 第二段:按各自截止时间的剩余量逐个等待,超时强杀进程树。
    foreach ($p in $pending) {
        $remaining = [Math]::Max(0.0, $p.Deadline - (Get-StopClockSeconds))
        if (Wait-ProcessExit -ProcessId $p.Pid -TimeoutSeconds $remaining) {
            $elapsed = [Math]::Max(0.0, (Get-StopClockSeconds) - $p.SentAt)
            $elapsedText = ([Math]::Round($elapsed, 1)).ToString([System.Globalization.CultureInfo]::InvariantCulture)
            Write-Host "[stop]  $($p.Key) (PID $($p.Pid), exited in ${elapsedText}s)" -ForegroundColor Magenta
        } else {
            Stop-ProcessTree -ProcessId $p.Pid
            Write-Host "[kill]  $($p.Key) (PID $($p.Pid)): no exit within $($p.GraceSeconds)s after Ctrl+C; force-killed process tree" -ForegroundColor Red
        }
    }

    Write-PidFile $pids
}

function Invoke-Status {
    $pids = Read-PidFile
    if (@($pids.PSObject.Properties).Count -eq 0) {
        Write-Host "No tracked services." -ForegroundColor Yellow
        return
    }
    Write-Host ("{0,-22} {1,-8} {2,-8} {3}" -f "INSTANCE", "PID", "PORT", "STATUS") -ForegroundColor White
    Write-Host ("{0,-22} {1,-8} {2,-8} {3}" -f "--------", "---", "----", "------")
    foreach ($prop in $pids.PSObject.Properties) {
        $key = $prop.Name
        # Derive base service name for catalogue lookup. Strips optional zone
        # prefix (z<N>_) and optional instance suffix (_<i>):
        #   login        -> login
        #   login_2      -> login
        #   z1_login     -> login
        #   z2_login_3   -> login
        $baseName = if ($ServiceCatalogue.Contains($key)) { $key }
                    elseif ($key -match '^(?:z\d+_)?(?<svc>.+?)(?:_\d+)?$' -and $ServiceCatalogue.Contains($Matches.svc)) { $Matches.svc }
                    else { $key }
        $basePort = if ($ServiceCatalogue.Contains($baseName)) { $ServiceCatalogue[$baseName].Port } else { 0 }
        $entry    = Read-InstanceEntry -RawValue $prop.Value -FallbackService $baseName -FallbackPort $basePort
        $procId   = $entry.Pid
        $port     = if ($entry.Port -gt 0) { $entry.Port } else { $basePort }
        $status = "UNKNOWN"
        try {
            $proc = Get-Process -Id $procId -ErrorAction Stop
            $status = if ($proc.HasExited) { "EXITED" } else { "RUNNING" }
        } catch {
            $status = "GONE"
        }
        # 活着但已不是这个实例(重启后 PID 被别的程序重用),同样算不在了。
        $baseInfo = if ($ServiceCatalogue.Contains($baseName)) { $ServiceCatalogue[$baseName] } else { $null }
        if ($status -eq "RUNNING" -and -not (Test-TrackedInstanceIdentity -Name $baseName -Info $baseInfo -InstanceKey $key -Entry $entry)) { $status = "GONE" }
        $color = switch ($status) { "RUNNING" { "Green" } "EXITED" { "Red" } default { "DarkGray" } }
        Write-Host ("{0,-22} {1,-8} {2,-8} {3}" -f $key, $procId, $port, $status) -ForegroundColor $color
    }
}

function Invoke-List {
    Write-Host "`nAvailable Go services:`n" -ForegroundColor Cyan
    Write-Host ("{0,-18} {1,-8} {2}" -f "NAME", "PORT", "DESCRIPTION") -ForegroundColor White
    Write-Host ("{0,-18} {1,-8} {2}" -f "----", "----", "-----------")
    foreach ($kv in $ServiceCatalogue.GetEnumerator()) {
        Write-Host ("{0,-18} {1,-8} {2}" -f $kv.Key, $kv.Value.Port, $kv.Value.Desc)
    }
    Write-Host ""
}

# 本地 exe 注入与 deploy/k8s/Dockerfile.go-svc 同一组 go/shared/buildinfo 变量,服务启动首行
# `service starting ... version= commit=` 才能自报版本。-X 目标不存在时链接器静默忽略、构建照样成功,
# 所以 buildinfo 的变量名 / 包路径改动时这里与 Dockerfile.go-svc 必须同步,否则版本号悄悄变回 dev / unknown。
function Get-GoBuildInfoLdflags {
    # release_common.ps1 只定义函数与常量表,dot-source 无副作用;放在函数内,只有 build 命令才加载。
    . (Join-Path $ScriptDir "lib/release_common.ps1")

    $stamp = Get-GitReleaseStamp -RepoRoot $RepoRoot

    # 版本号只来自发布流程(MMORPG_RELEASE_VERSION),本地随手构建一律 dev,不从 git tag 猜。
    # 与 go_svc_image.ps1 同口径 fail-closed:挂发布版本号的产物必须能从一个干净 commit 还原,
    # 否则 exe 自报 v1.2.3、里面却是未提交的代码。环境变量多半是发布会话残留的,本地调试先清掉它。
    $version = "dev"
    if (-not [string]::IsNullOrWhiteSpace($env:MMORPG_RELEASE_VERSION)) {
        $releaseVersion = $env:MMORPG_RELEASE_VERSION
        $versionCheck = Test-ReleaseVersion -Version $releaseVersion
        if (-not $versionCheck.Ok) { throw "环境变量 MMORPG_RELEASE_VERSION 不合法:$($versionCheck.Reason)" }
        if (-not $stamp.Ok) {
            throw "发布版本 $releaseVersion 需要可追溯的 git commit:$($stamp.Reason)。本地调试构建请先 Remove-Item Env:MMORPG_RELEASE_VERSION。"
        }
        if ($stamp.Dirty) {
            throw "发布版本 $releaseVersion 不接受脏工作树(git status 非空):脏树产物无法从 commit $($stamp.Commit) 还原。请先提交或清理工作树;本地调试构建请先 Remove-Item Env:MMORPG_RELEASE_VERSION。"
        }
        $version = $releaseVersion
    }

    # 脏树带 -dirty:本地 exe 常从未提交的代码编出来,commit 不标脏会让人误以为跑的就是那个 commit。
    # 取不到 git 戳时注入 unknown:本脚本按文件构建(go build ./<entry>.go),Go 不给这种构建嵌 vcs.*,
    # buildinfo 没有可回落的来源,启动行如实显示 commit=unknown(见 go/shared/buildinfo 包注释)。
    $commit = "unknown"
    $buildTime = "unknown"
    if ($stamp.Ok) {
        $commit = if ($stamp.Dirty) { "$($stamp.Commit)-dirty" } else { $stamp.Commit }
        # BuildTime 取 HEAD 的提交时间(UTC),不取墙钟:-X 的值参与 go 的链接缓存键,墙钟每秒都变,
        # 会让没改代码的服务也全部重新链接、重写 exe —— 空构建多耗链接时间,服务正在跑、exe 被占用时必然 [FAIL]。
        # 口径同 SOURCE_DATE_EPOCH 惯例,也与 buildinfo 回落时拿 vcs.time(同为提交时间)当 BuildTime 一致。
        # 代价:脏树 exe 的 build_time 是 HEAD 提交时间而非实际编译时间,要看编译时间请看 exe 文件修改时间。
        $commitEpoch = (& git -C $RepoRoot show -s --format=%ct HEAD 2>$null)
        $epochSeconds = 0L
        if ($LASTEXITCODE -eq 0 -and [long]::TryParse(("$commitEpoch").Trim(), [ref]$epochSeconds)) {
            # InvariantCulture:自定义格式里的 ':' 是"时间分隔符"占位,部分区域性(如 fi-FI)会换成 '.'。
            $buildTime = [DateTimeOffset]::FromUnixTimeSeconds($epochSeconds).UtcDateTime.ToString(
                "yyyy-MM-ddTHH:mm:ssZ", [System.Globalization.CultureInfo]::InvariantCulture)
        }
    }

    return "-X shared/buildinfo.Version=$version -X shared/buildinfo.Commit=$commit -X shared/buildinfo.BuildTime=$buildTime"
}

function Invoke-Build {
    $names = Resolve-ServiceList -Requested $Services
    $outDir = Join-Path $RepoRoot "bin\go_services"
    if (-not (Test-Path $outDir)) { New-Item -ItemType Directory -Path $outDir -Force | Out-Null }

    # 同一批构建共用一份版本戳(git 只查一次,整批 ldflags 相同)。
    $ldflags = Get-GoBuildInfoLdflags
    Write-Host "[stamp] $ldflags" -ForegroundColor DarkGray

    $failed = @()
    # 只有整批构建才带工具:按服务名点名构建时不多编,保持 -Services 的语义。
    $toolNames = @(if ($Services.Count -eq 0) { $BuildToolCatalogue.Keys })
    foreach ($name in @($names) + $toolNames) {
        $info   = if ($ServiceCatalogue.Contains($name)) { $ServiceCatalogue[$name] } else { $BuildToolCatalogue[$name] }
        $svcDir = Join-Path $GoRoot $info.Dir

        if (-not (Test-Path $svcDir)) {
            Write-Warning "Skipping '$name': directory $svcDir does not exist."
            $failed += $name
            continue
        }

        $outExe = Join-Path $outDir "$name.exe"
        Write-Host "[build] $name -> bin\go_services\$name.exe" -ForegroundColor Cyan

        Push-Location $svcDir
        try {
            # -trimpath:exe 里不留本机绝对路径(与镜像构建同口径,panic 栈按模块路径显示)。
            go build -trimpath -ldflags $ldflags -o $outExe "./$($info.Entry)"
            if ($LASTEXITCODE -ne 0) {
                Write-Host "[FAIL]  $name" -ForegroundColor Red
                $failed += $name
            } else {
                Write-Host "[ok]    $name" -ForegroundColor Green
            }
        } finally {
            Pop-Location
        }
    }

    if ($failed.Count -gt 0) {
        throw "Build failed for: $($failed -join ', ')"
    }

    Write-Host "`nAll requested services built -> bin\go_services\" -ForegroundColor Green
}

function Invoke-StopAndReport {
    if ($ForceStop) { throw '严格StopAndReport禁止ForceStop；不能将强杀签为排空' }
    if ([string]::IsNullOrWhiteSpace($MaintenancePlanPath) -or [string]::IsNullOrWhiteSpace($StopReportPath)) { throw '严格停止必须有固定维护计划和永久收集输出' }
    Invoke-LocalStopAndCollect -PlanFile $MaintenancePlanPath -ReportFile $StopReportPath -Family go -RepoRoot $RepoRoot -Tracked (Read-PidFile) -Signal { param($processId) Send-ConsoleCtrlC -ProcessId $processId }
}

# ── Dispatch ─────────────────────────────────────────────────────────
switch ($Command) {
    "start"      { Invoke-Start }
    "start-exe"  { Invoke-Start -UseExe }
    "stop"   { Invoke-Stop }
    "stop-and-report" { Invoke-StopAndReport }
    "signal-only" { if($SignalProcessId -lt 1){throw "信号PID非法"};if(-not (Send-ConsoleCtrlC -ProcessId $SignalProcessId)){throw "优雅停止信号未投递"} }
    "status" { Invoke-Status }
    "list"   { Invoke-List }
    "build"  {
        # 本机构建默认限成两路:全核构建在负责人这台机器上触发过多次宿主机重启,写坏了 Go 构建缓存与 gate.pdb,被打断的构建还留下
        # 没跟上头文件的旧 .obj(2026-12-10 事故 §4 第 1 条与 A1)。调用方自己设了 GOMAXPROCS 或 GOFLAGS 里的 -p 就不动。
        # 构建完还原:同一个进程接着起的 Go 服务会继承环境变量,不能把运行期也限成两个线程。
        $savedGoMaxProcs = $env:GOMAXPROCS
        $savedGoFlags = $env:GOFLAGS
        if ([string]::IsNullOrWhiteSpace($env:GOMAXPROCS) -and "$env:GOFLAGS" -notmatch '(^|\s)-p[=\s]') {
            $env:GOMAXPROCS = '2'
            $env:GOFLAGS = "$env:GOFLAGS -p=2".Trim()
            Write-Host '[build] limited to 2 parallel jobs (GOMAXPROCS=2, GOFLAGS=-p=2); set GOMAXPROCS yourself to lift it' -ForegroundColor DarkGray
        }
        try { Invoke-Build } finally { $env:GOMAXPROCS = $savedGoMaxProcs; $env:GOFLAGS = $savedGoFlags }
    }
    "migrate" { Invoke-LocalSchemaMigrate }
    "plan-instances" { Invoke-PlanInstances }
}
