param(
    [Parameter(Mandatory = $true)]
    [ValidateSet("help", "pbgen-build", "pbgen-run", "proto-gen-build", "proto-gen-run", "persist-schema-seal", "persist-schema-verify", "tree", "naming-audit", "naming-apply", "third-party-lock-check", "third-party-zlib-build", "third-party-protobuf-build", "third-party-boringssl-build", "no-raw-pointer-setup", "iwyu-run", "k8s-infra-up", "k8s-infra-down", "k8s-infra-status", "k8s-redis-split-status", "k8s-redis-wipe", "k8s-zone-up", "k8s-zone-down", "k8s-zone-status", "k8s-all-up", "k8s-all-down", "k8s-all-status", "k8s-build-all", "k8s-exposure-preflight", "k8s-stage-runtime", "k8s-image-preflight", "k8s-build-image", "k8s-push-image", "k8s-release-zone", "k8s-release-all", "k8s-route-tool", "go-svc-start", "go-svc-start-exe", "go-svc-stop", "go-svc-status", "go-svc-list", "go-svc-build", "go-svc-migrate", "sql-boot-catalog-local", "go-svc-build-images", "go-svc-push-images", "java-svc-build-image", "java-svc-push-image", "cpp-node-start", "cpp-node-stop", "cpp-node-status", "cpp-node-list", "dev-start", "dev-start-exe", "dev-start-zones", "dev-stop", "dev-status", "dev-robot-zones", "merge-zone", "merge-zone-audit", "merge-zone-unmerge", "db-move", "kafka-offset-reset", "redis-wipe-local", "tables-reload-local", "table-bundle", "git-stats", "ai-plan", "ai-verify")]
    [string]$Command,

    [string]$ConfigPath = "",
    # AI 任务验证只编排已登记脚本；目录与具体命令由任务和检查目录管理。
    [string]$TaskPath = "",
    [string]$PipelineOutput = "",
    [string]$RepoConfigPath = "",
    [string[]]$CheckIds = @(),

    [int]$StatsYear = (Get-Date).Year,
    [int]$StatsMonth = (Get-Date).Month,
    [string]$StatsAuthor = "",

    [switch]$EnablePprof,
    [switch]$UseBinary,
    [switch]$UseGoRun,

    [ValidateSet("snake", "kebab")]
    [string]$Style = "snake",

    [int]$MaxChanges = 0,
    [int]$Jobs = 0,
    # 第三方固定版本检查与隔离构建；留空时沿用对应脚本默认值。
    [switch]$ApplyPatches,
    [string]$BuildRoot = "",
    [string]$ZlibInstallRoot = "",
    [ValidateSet("Debug", "Release")]
    [string]$Configuration = "Debug",
    [ValidateSet("x64", "x86")]
    [string]$Architecture = "x64",
    [string]$PreferredMsvcVersion = "14.51",

    [string]$ZoneName = "yesterday",
    [int]$ZoneId = 101,
    [string]$NamespacePrefix = "mmorpg-zone",
    [string]$InfraNamespace = "mmorpg-infra",
    [string]$ZonesConfigPath = "",
    # 留空 = 由 k8s_deploy.ps1 / k8s_image.ps1 用 git 短 sha 组出不可变 tag。
    # 以前这里默认 "…:latest",导致 build 出来的和部署引用的可能是两个不同产物,
    # 而 rollout undo 又退不回去(见 tools/scripts/lib/release_common.ps1 注释)。
    [string]$NodeImage = "",
    [ValidateSet("custom", "managed-cloud", "bare-metal")]
    [string]$OpsProfile = "custom",
    # 发布档位,透传给 k8s_image.ps1 / k8s_deploy.ps1。
    [ValidateSet("dev", "staging", "prod")]
    [string]$ReleaseProfile = "dev",
    [switch]$AllowDirty,
    [string]$ImageRepository = "ghcr.io/luyuancpp/mmorpg-node",
    [string]$ImageTag = "",
    [string]$RuntimeRoot = "deploy/k8s/runtime/linux",
    [string]$DockerfilePath = "deploy/k8s/Dockerfile.runtime",
    [string]$BinarySourceRoot = "",
    [string]$ZoneInfoSource = "bin/zoneinfo",
    [string]$TableSource = "generated/tables",
    [int]$CentreReplicas = 1,
    [int]$GateReplicas = 2,
    # Scene 角色拆分,-1 = 未指定(走 legacy 单池)。见 k8s_deploy.ps1 Resolve-SceneDeploymentPlan。
    [int]$SceneReplicas = 4,
    [int]$SceneWorldReplicas = -1,
    [int]$SceneInstanceReplicas = -1,
    # Scene Node 编排方式:deployment(默认) | agones。见 docs/design/agones-scene-node-high-density.md。
    [ValidateSet("deployment", "agones")]
    [string]$SceneOrchestrator = "deployment",
    # Agones 高密度 / FleetAutoscaler 开关。
    # 这些以前只存在于 k8s_deploy.ps1,dev_tools.ps1 没透传 —— 而 dev_tools.ps1
    # 才是文档里的入口,等于这些功能从文档路径**完全不可达**。
    [switch]$AgonesHighDensity,
    [int]$AgonesRoomCapacity = 0,
    [switch]$AgonesAutoscale,
    [int]$AgonesBufferRooms = 5,
    [int]$AgonesMinReplicas = 1,
    [int]$AgonesMaxReplicas = 0,
    # C++ 日志 sidecar(k8s-infra-up / k8s-zone-up / k8s-all-up / k8s-image-*),透传给 k8s_deploy.ps1。
    # infra-up 也算一条:battle 是全局池,它那份 sidecar 由 infra-up 路径创建(Apply-BattlePool),
    # 漏写会让人以为 infra-up 上关不掉。
    # 两个字符串一律默认留空 = 不覆盖 k8s_deploy.ps1 的默认值:sidecar 镜像钉死版本
    # (v1.19.2 有读取位置回归)只允许存在于 k8s_deploy.ps1 一处,抄第二份迟早漂移,
    # 到时候"文档说钉在 v1.10.0、实际部署的是别的版本"很难查。
    [switch]$NoCppLogSidecar,
    [string]$CppLogSidecarImage = "",
    [string]$LokiPushUrl = "",
    # 默认留空 = 不覆盖下游默认值(k8s_deploy.ps1 默认 NodePort;-OpsProfile managed-cloud / bare-metal 时
    # k8s_deploy.ps1 的 Apply-OpsProfileDefaults 还会强制改写),非空才透传。写法同 -GateRouterMode:默认值只留在
    # k8s_deploy.ps1 一处,k8s_image.ps1 同口径。以前这里写死 "NodePort" 并无条件透传,是第二份默认值。
    # k8s-exposure-preflight 的三个用例自带 CaseGateServiceType,不读本参数。
    [ValidateSet("", "ClusterIP", "NodePort", "LoadBalancer")]
    [string]$GateServiceType = "",
    [int]$GateServicePort = 18000,
    # gate 客户端 RPC 路由模式(k8s-zone-up / k8s-all-up / k8s-release-* 等),透传给 k8s_deploy.ps1 / k8s_image.ps1。
    # 默认留空 = 不覆盖下游默认值(k8s_deploy.ps1 默认 "1",turn-based §22 D75):默认值只允许存在于
    # k8s_deploy.ps1 一处,与 CppLogSidecarImage 同一理由。非空才透传,用于从本入口回退到 "0"
    # (回退后果与前置见 k8s_deploy.ps1 -GateRouterMode 参数注释)。
    [ValidateSet("", "0", "1")]
    [string]$GateRouterMode = "",
    # B0-4 运维豁免开关(NODE_OPEN_FILE_LIMIT_MODE),透传给 k8s_deploy.ps1 -NodeOpenFileLimitMode(k8s-infra-up / k8s-zone-up /
    # k8s-all-up)与 k8s_image.ps1(k8s-release-*)。
    # 取值语义、覆盖范围(zone-up 的 gate / scene,infra-up 的 battle)与 warn 的代价见 k8s_deploy.ps1 同名参数注释。
    # 写法同 -GateRouterMode:默认留空 = 不透传,由 k8s_deploy.ps1 接管(那边留空 = 不写 env、进程按 enforce),默认值只留在那一处。
    # 与下游同一 ValidateSet,同样区分大小写(C++ 只认小写):大写或拼错在本入口就拒,不拖到 k8s_image.ps1 推完镜像
    # 之后才由下游拒。⚠ 不粘滞:以 warn 运行的环境经本入口重新部署却不传,会落回 enforce,硬限仍不够就再次拒启。
    [ValidateSet("", "enforce", "warn", IgnoreCase = $false)]
    [string]$NodeOpenFileLimitMode = "",
    # 集群外客户端入口,透传给 k8s_deploy.ps1(k8s-infra-up / k8s-zone-up / k8s-all-up)或 k8s_image.ps1(k8s-release-*),
    # 语义见 k8s_deploy.ps1 同名参数与 docs/design/k8s-client-entry.md(集群外入口 D80 / D88 / D89 / D91)。
    # 写法同 -GateRouterMode:一律默认留空 = 不覆盖下游默认值(ClientEntryMode=podip、RequireClientEndpoint=auto、
    # BattleOrchestrator=deployment、GateNodePortBase=30000、GateExternalTrafficPolicy=Local、GatewayIngressClassName=nginx
    # 都只留在 k8s_deploy.ps1 一处),非空才透传;枚举型保留 ValidateSet,拼错在本入口就拒,不等到下游。
    # 生效范围:battle 是全局池,只在 infra-up 路径部署,所以 -BattleOrchestrator 只对 k8s-infra-up / k8s-all-up /
    # k8s-release-all(均不带 -SkipInfra)生效。gateway Ingress 由 zone-up 随 gateway 生成(k8s-zone-up、k8s-all-up 的各 zone,
    # 需部署 Java 服务),k8s-infra-up 上给 -Gateway* 只会得到下游的"被忽略"警告。-Gateway*、-LoginDevPasswordAuth 与 -LoginPasswordAuth
    # 落在 Go / Java 服务上,而 k8s_image.ps1 不部署 Go / Java 服务,所以 k8s-image-* / k8s-release-* 显式给了会被
    # Invoke-K8sImage 拒绝;-RequireClientEndpoint 例外地照常透传(见它的参数注释)。
    # 模式不粘滞:k8s_deploy.ps1 每次按本次参数重新生成 gate / battle 工作负载,不从集群读回旧值。以 external 运行的
    # infra / zone,之后每次经本入口重新部署都必须再传同一组参数;漏传时 k8s_deploy.ps1 按集群现状在任何写操作之前拒绝
    # (确要切换形态或改地址,加 -AllowDisruptiveSwitch)。
    [ValidateSet("", "podip", "external")]
    [string]$ClientEntryMode = "",
    [string]$ClientPublicHost = "",
    [string]$GateClientHostTemplate = "",
    # -1 = 未指定(不透传,由 k8s_deploy.ps1 默认值 / zones.json 每个 zone 的 gateNodePortBase 决定);其余值原样透传,由下游校验。
    [int]$GateNodePortBase = -1,
    [ValidateSet("", "Local", "Cluster")]
    [string]$GateExternalTrafficPolicy = "",
    [ValidateSet("", "deployment", "agones")]
    [string]$BattleOrchestrator = "",
    [string]$GatewayIngressHost = "",
    [string]$GatewayIngressClassName = "",
    [string]$GatewayIngressTlsSecret = "",
    # 逗号分隔的 CIDR,原样透传。
    [string]$GatewayTrustedProxies = "",
    # 支付服务的渠道配置文件(只含顶层 Payment 段,不放密钥值),原样透传给 k8s_deploy.ps1 的同名参数。只对部署全局 Go 服务的
    # k8s-infra-up / k8s-all-up 有效;k8s-zone-up 带上它由 k8s_deploy.ps1 在写操作之前拒绝。留空不透传 = 用缺省段。
    [string]$PaymentConfigPath = "",
    # 小游戏客户端(微信 / 抖音)的 WebSocket 边缘,透传给 k8s_deploy.ps1 同名参数(语义见那边的参数注释与
    # docs/design/minigame-websocket-gate.md W8)。字符串留空、数值取「未指定」时不透传,用 k8s_deploy.ps1 自己的默认值。
    # 不粘滞:以 -WsEdgeHost 运行的环境每次 zone-up / infra-up / 发布都要再传同一组参数。
    [string]$WsEdgeHost = "",
    [string]$WsEdgeTlsSecret = "",
    # 逗号分隔的 IPv4 CIDR,原样透传。
    [string]$WsEdgePodCidrs = "",
    # 0 = 未指定。
    [int]$WsEdgeReplicas = 0,
    [ValidateSet("", "LoadBalancer", "NodePort")]
    [string]$WsEdgeServiceType = "",
    # -1 = 未指定。
    [int]$WsEdgeNodePort = -1,
    [string]$WsEdgeImage = "",
    # 边缘的按来源限速(每个来源 /24 每秒新建的连接数)。0 = 未指定,即不限。
    [int]$WsEdgeSourceRatePerSecond = 0,
    # 集群内 login 的开发口令认证(DevPasswordAuth),只允许 -ReleaseProfile dev,由 k8s_deploy.ps1 校验;
    # switch 只在被指定时透传,共享密钥走环境变量 / Secret,不经参数。不粘滞:dev zone 依赖开发口令登录时重新部署要照传,
    # 漏传则生成的 login 没有任何认证配置。
    [switch]$LoginDevPasswordAuth,
    # 集群内 login 的口令登录(PasswordAuth),各档位都可用,与 -LoginDevPasswordAuth 互斥,由 k8s_deploy.ps1 校验。switch 只在被指定时透传;
    # 口令库连接串在运维预置的 Secret 里(SQL boot 目录 login 条目的 passwordAuthSecret),不经参数、不经部署机环境变量。不粘滞:开着口令登录的 zone 重新部署要照传,
    # 漏传时 k8s_deploy.ps1 按集群现状在任何写操作之前拒绝(要关就加 -ConfirmLoginAuthProviderChange)。
    [switch]$LoginPasswordAuth,
    # login / scene_manager ConfigMap 的 RequireClientEndpoint(auto | true | false),透传给 k8s_deploy.ps1(k8s-zone-up /
    # k8s-all-up)与 k8s_image.ps1(k8s-release-*);取值口径与上线窗口(逐个 zone 切 external 时
    # 已切 zone 传 false)见 k8s_deploy.ps1 同名参数注释。留空不透传 = 下游默认 auto(跟随 -ClientEntryMode)。
    # k8s-release-* 不部署 login / scene_manager,经那条路只参与 k8s_deploy.ps1 的组合预检、不改写 ConfigMap,由 k8s_image.ps1 告警说明。
    [ValidateSet("", "auto", "true", "false")]
    [string]$RequireClientEndpoint = "",
    # 确认本次就是要切换入口形态(-ClientEntryMode / -BattleOrchestrator 换值)或改 gate / battle 的客户端地址来源(会踢人、
    # 在打的战斗作废),透传给 k8s_deploy.ps1 / k8s_image.ps1 同名参数;switch 只在被指定时透传,
    # 只在维护窗口里显式加。
    [switch]$AllowDisruptiveSwitch,
    # 确认本次 infra-up 可以重启共享 Redis(redis-0,全服登录中断并重放 AOF),透传给 k8s_deploy.ps1 / k8s_image.ps1 同名参数,
    # 语义见 k8s_deploy.ps1 参数注释(P0-E 重启闸);switch 只在被指定时透传,只在维护窗口里显式加。
    # 只对会 apply infra 的入口有意义:k8s-infra-up、k8s-all-up、k8s-release-all(均不带 -SkipInfra)。
    [switch]$ConfirmRedisCoreRestart,
    # k8s-redis-wipe 的显式确认(压测前清空部署拓扑里的每个 Redis 实例,AGENTS.md §6.2),透传给 k8s_deploy.ps1 -Command redis-wipe;
    # 那边还要求 -InfraNamespace 匹配 ^mmorpg-stress-。switch 只在被指定时透传。
    [switch]$ConfirmWipeAllRedis,
    # 玩家域 Redis Cluster(docs/design/redis-player-store-cluster.md),透传给 k8s_deploy.ps1 / k8s_image.ps1 同名参数,语义见 k8s_deploy.ps1 参数注释。
    # 主节点数与副本数 0 = 不透传;容量非空才透传,只对会 apply infra 的入口有意义。不粘滞:staging / prod 的 zone-up、all-up、infra-up 每次都要给主节点数。
    [ValidateRange(0, 512)]
    [int]$PlayerRedisMasters = 0,
    [ValidateRange(0, 2)]
    [int]$PlayerRedisReplicasPerMaster = 0,
    [string]$PlayerRedisMaxMemory = "",
    [string]$PlayerRedisStorage = "",
    # Loki 的形态与对象存储(docs/design/no-single-node-horizontal-scaling-20261001.md §10),透传给 k8s_deploy.ps1 / k8s_image.ps1 同名参数,
    # 语义与校验都在 k8s_deploy.ps1(Assert-LokiDeployPreflight)。只对会 apply infra 的入口有意义:k8s-infra-up、k8s-all-up、k8s-release-all。
    # staging / prod 缺省是 3 副本:必须给 -LokiS3Endpoint 与 -LokiS3Bucket;访问密钥走环境变量 MMORPG_LOKI_S3_ACCESS_KEY_ID /
    # MMORPG_LOKI_S3_SECRET_ACCESS_KEY,不经参数。副本数 0 = 不透传(按档位取),字符串非空才透传,switch 只在被指定时透传。
    [int]$LokiReplicas = 0,
    [string]$LokiS3Endpoint = "",
    [string]$LokiS3Bucket = "",
    [string]$LokiS3Region = "",
    [switch]$LokiS3ForcePathStyle,
    [switch]$LokiS3Insecure,
    [switch]$LokiS3DevFixture,
    [switch]$ConfirmLokiTopologyChange,
    [switch]$SkipInfra,
    [switch]$SkipGoSvc,
    [string]$GoSvcRegistry = "ghcr.io/luyuancpp",
    # 同 NodeImage:留空 = git 短 sha。
    [string]$GoSvcTag = "",
    [switch]$SkipJavaSvc,
    [string]$JavaSvcRegistry = "ghcr.io/luyuancpp",
    [string]$JavaSvcTag = "",
    # iwyu-run
    [string[]]$NodePath = @("cpp/nodes/scene"),
    [ValidateSet("auto", "iwyu", "clang-tidy")]
    [string]$IwyuTool = "auto",
    [switch]$FixIncludes,
    [switch]$ChangedOnly,
    [string]$DiffBase = "",
    [switch]$Clean,
    [switch]$SkipToolCheck,
    [switch]$DryRun,
    [switch]$WaitReady,
    [int]$WaitTimeoutSeconds = 180,
    [string]$KubeContext = "",
    [string]$KubeConfig = "",
    # go-svc-* commands
    [string[]]$GoServices = @(),
    # Per-service instance counts for local multi-open of Go services. Accepts:
    #   * hashtable (in-session use): -GoCounts @{ login = 2; scene_manager = 2 }
    #   * string list (pwsh -File):   -GoCounts login=2,scene_manager=2
    # Cap = 32 per service.
    [object]$GoCounts = @{},
    [int]$GoPortStride = 1,
    # Disable tier-staged Go service startup (parallel launch like before).
    [switch]$NoTier,
    # Per-tier readiness budget (seconds). Soft TCP LISTEN probe per instance.
    [int]$TierReadySeconds = 10,
    # 仅本地 Go 启动：db 派生回环 MySQL 配置，不改生产源配置或 dual 围栏。
    [switch]$LocalMySQL,
    # cpp-node-* / dev-* commands
    [string[]]$CppNodes = @(),
    [int]$GateCount = 1,
    [int]$SceneCount = 1,
    # 回合制战斗节点实例数。battle 是全局池(不分 zone),
    # dev-start-zones 只在第一个 zone 起 $BattleCount 份,其余 zone 传 0。
    [int]$BattleCount = 1,
    # Address the C++ nodes advertise into etcd (forwarded to cpp_nodes.ps1 as
    # -NodeIp -> NODE_IP). Empty = that script's default, which detects this
    # machine's physical-NIC IPv4 and needs no configuration. Also accepts an
    # explicit address, 'loopback', or 'engine'.
    [string]$NodeIp = "",
    [switch]$UseVSGenerator,

    # no-raw-pointer-setup：可复用已有完整 LLVM 开发库，或只下载不编译。
    [string]$LlvmRoot = "",
    [switch]$DownloadOnly,

    # Local multi-zone stress launch (dev-start-zones / sql-boot-catalog-local).
    # Accepts comma-separated ints or int array, e.g. -Zones "1,2" or -Zones 1,2.
    # Typed as [string[]] so `pwsh -File ... -Zones "1,2,3"` splits commas instead of parsing "1,2,3" as 123.
    [string[]]$Zones = @(),
    # Single-zone override forwarded to underlying scripts when callers want
    # to launch one specific zone (e.g. dev_tools.ps1 ... -Command go-svc-start -Zone 2).
    [int]$Zone = 0,
    # Port offset between zones (forwarded to go_services.ps1).
    [int]$ZonePortShift = 1000,
    # go-svc-start*:显式给本区端口偏移(转给 go_services.ps1 -ZonePortOffset),-1 = 没给,仍用 (Zone-1)*ZonePortShift。
    [int]$ZonePortOffset = -1,
    # sql-boot-catalog-local:每个区的端口偏移,如 990017=0,990018=1000;启动时每区传同一个 -ZonePortOffset。
    [string[]]$ZonePortOffsets = @(),
    # R双区的Mall/Gateway各两副本，与Go计划一次生成；公开计划不含凭据。
    [string]$JavaInstancePlanPath = '',
    [string]$JavaInstancePlanSha256 = '',
    [string]$PhysicalAuthorityFile = '',
    [string]$PhysicalAuthoritySha256 = '',
    [string]$LockQualificationFile = '',
    [string]$LockQualificationSha256 = '',
    # ── merge-zone / merge-zone-audit / merge-zone-unmerge ──
    # 合服只写一条映射,不动任何数据,不碰 Redis(tools/merge_zone,不停服 SOP 见 docs/ops/merge-zone-runbook.md)。
    # 目录第 0 片的 DSN 是末尾的 -MergeZoneRouteDbDsn,-DryRun 与其它命令共用。
    [int]$MergeSourceZone = 0,
    [int]$MergeTargetZone = 0,

    # ── kafka-offset-reset ────────────────────────────────────────
    # See tools/scripts/kafka_offset_reset.ps1 for full docs.
    [string]$KafkaBootstrapServer = "kafka:9092",
    [string]$KafkaGroup = "",
    [string]$KafkaTopic = "",
    [string]$KafkaToDatetime = "",      # ISO 8601 UTC, e.g. "2026-05-15T03:17:00Z"
    [switch]$KafkaToEarliest,
    [switch]$KafkaToLatest,
    [switch]$KafkaDeleteAndRecreate,
    [int]$KafkaPartitions = 0,
    # 0 = 没给(不透传)。-KafkaDeleteAndRecreate 时 kafka_offset_reset.ps1 要求显式给出、且等于现有 topic 的副本数;
    # 以前缺省 1 且只在 ≠ 1 时透传,单 broker 档显式给 1 也传不下去。
    [int]$KafkaReplicationFactor = 0,
    [string]$KafkaBin = "",
    [switch]$KafkaApply,

    # 集群内 login 的第三方登录(微信 / QQ),透传给 k8s_deploy.ps1 同名参数(k8s-zone-up / k8s-all-up),
    # 语义、形状校验与微信密钥(环境变量 MMORPG_LOGIN_WECHAT_APP_SECRET,不经参数)都只在 k8s_deploy.ps1 一处。字符串非空才透传,
    # switch 只在被指定时透传:默认值只留在下游。不粘滞,而且漏传有闸:线上已开的第三方登录会被本次参数关掉或改掉时,
    # k8s_deploy.ps1 在任何写操作之前拒绝,报错给出照传现状的参数串;
    # 确要关闭或改动加 -ConfirmLoginAuthProviderChange。k8s_image.ps1 不部署 login,k8s-image-* / k8s-release-* 显式给了即拒绝。
    # 追加在参数块末尾:字符串参数按声明顺序占位置,插在中间会挪动后面参数的位置绑定。
    [string]$LoginWeChatAppId = "",
    [string]$LoginWeChatEndpoint = "",
    [switch]$LoginWeChatAllowOpenId,
    [string]$LoginQQAppId = "",
    [string]$LoginQQEndpoint = "",
    [switch]$LoginQQAllowOpenId,
    [switch]$ConfirmLoginAuthProviderChange,
    # ── merge-zone 系列的目录第 0 片 ──
    # 转给 tools/merge_zone 的 -route-db-dsn。**没有缺省值**:目录第 0 片(K=1 时是全局库 dev testdb / K8s mmorpg_global,否则 <全局库>_00)的 zone_merged_into 是映射的唯一真源,
    # 三个命令都读它,缺了在调用工具之前点名拒绝。含口令,建议从环境变量取,例如 -MergeZoneRouteDbDsn $env:MERGE_ZONE_ROUTE_DB_DSN,
    # 不进 shell 历史。追加在参数块末尾,理由同上(字符串参数按声明顺序占位置)。
    [string]$MergeZoneRouteDbDsn = "",
    # ── k8s-route-tool ──
    # 转给 tools/scripts/k8s_route_tool.ps1:-RouteToolArgs 原样转给它的同名参数(子命令与参数,第一项是子命令;含 '-' 开头的项
    # 请用 -Command 形式传数组);-RouteToolReportDir / -RouteToolTimeoutSeconds / -RouteToolImage 去掉 RouteTool 前缀转给
    # -ReportDir / -TimeoutSeconds / -Image,留空 / 0 不转发(默认值只在 k8s_route_tool.ps1 一处)。zone 与集群取本脚本的
    # -ZoneName / -NamespacePrefix / -KubeContext / -KubeConfig,-DryRun 同名转发。退出码原样透传(route-tool 容器的 0 / 2)。
    [string[]]$RouteToolArgs = @(),
    [string]$RouteToolReportDir = "",
    [int]$RouteToolTimeoutSeconds = 0,
    [string]$RouteToolImage = "",
    # ── db-move ──
    # 不停服搬逻辑库(tools/dbmove,手册 docs/ops/db-move-runbook.md)。子命令和参数原样转给工具,第一项是子命令;含 '-' 开头的项请用 pwsh 的 -Command 形式传数组。
    # 连接串不走这里:工具只从 DBMOVE_*_DSN 环境变量读。
    [string[]]$DbMoveArgs = @(),
    # ── 逻辑库(docs/design/horizontal-scale-logical-db.md)──
    # 转给 k8s_deploy.ps1 同名参数(k8s-infra-up / k8s-zone-up / k8s-all-up),默认值与档位规则只在 k8s_deploy.ps1 一处;
    # 0 / -1 / 留空 = 没给,不转发。追加在参数块末尾,理由同上。
    [int]$DirectoryLogicalShards = 0,
    [int]$Region = -1,
    # 发号器地域码,只在换码之后给(发号器手册 §4.4、§4.5);-1 = 没给,不转发,k8s_deploy.ps1 取 -Region。
    [int]$IdIssuerRegion = -1,
    # 每地域的存档库数 K(docs/design/player-data-tidb-scaling-plan.md §7.2)。0 = 没给,不转发。
    [int]$PlayerStoreShards = 0,
    [string]$SqlClusters = "",
    [string]$SqlDefaultCluster = "",
    # 全新集群先跑迁移 Job(k8s_deploy.ps1 同名参数,docs/ops/k8s-open-server-runbook.md §5);写者 Pod 回收 CronJob 的镜像。留空不转发,默认值只在 k8s_deploy.ps1。
    [switch]$SqlSchemaOnly,
    [string]$SqlWriterReaperImage = "",
    # 全局号源登记处(k8s_deploy.ps1 同名参数,docs/ops/id-issuer-runbook.md §1)。留空 / 不给不转发,档位规则只在 k8s_deploy.ps1。
    [string]$IdRegistryEtcd = "",
    [switch]$HostIdRegistry,
    # 集群内 login 的小游戏登录(微信小游戏 / 抖音小游戏),透传给 k8s_deploy.ps1 同名参数(k8s-zone-up / k8s-all-up)。口径同上面微信 / QQ 那六个:
    # 语义、形状校验与两把 AppSecret(环境变量 MMORPG_LOGIN_WECHAT_MINIGAME_APP_SECRET / MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET,不经参数)
    # 都只在 k8s_deploy.ps1 一处;字符串非空才透传,switch 只在被指定时透传;不粘滞,漏传由 k8s_deploy.ps1 的防误关闸在写操作之前拦下,
    # 确要关闭或改动加 -ConfirmLoginAuthProviderChange。k8s-image-* / k8s-release-* 显式给了即拒绝。
    # 追加在末尾:本脚本没有显式 Position,改变声明顺序会改变位置参数绑定。
    [string]$LoginWeChatMiniGameAppId = "",
    [string]$LoginWeChatMiniGameEndpoint = "",
    [switch]$LoginWeChatMiniGameAllowOpenId,
    [string]$LoginDouyinMiniGameAppId = "",
    [string]$LoginDouyinMiniGameEndpoint = "",
    [switch]$LoginDouyinMiniGameAllowOpenId,
    # 控制 Redis Cluster redis-control(缺口第 34 条第 6a 批),透传给 k8s_deploy.ps1 / k8s_image.ps1 同名参数,口径同上面 -PlayerRedis* 四个:
    # 主节点数与副本数 0 = 不透传,容量非空才透传;档位规则与变更闸只在 k8s_deploy.ps1(Assert-RedisClusterPreflight)。
    # 追加在末尾:本脚本没有显式 Position,改变声明顺序会改变位置参数绑定。
    [ValidateRange(0, 512)]
    [int]$ControlRedisMasters = 0,
    [ValidateRange(0, 2)]
    [int]$ControlRedisReplicasPerMaster = 0,
    [string]$ControlRedisMaxMemory = "",
    [string]$ControlRedisStorage = "",
    # 集群内 login 的海外渠道登录(Sign in with Apple / Google 登录),透传给 k8s_deploy.ps1 同名参数(k8s-zone-up / k8s-all-up)。
    # 口径同上面小游戏那六个,只是没有密钥、没有 AllowOpenId;非空才透传,k8s-image-* / k8s-release-* 显式给了即拒绝。
    # 追加在末尾:本脚本没有显式 Position,改变声明顺序会改变位置参数绑定。
    [string]$LoginAppleClientId = "",
    [string]$LoginAppleEndpoint = "",
    [string]$LoginGoogleClientId = "",
    [string]$LoginGoogleEndpoint = "",
    # 注销账号时撤销 Apple 令牌的 Team ID / Key ID,透传给 k8s_deploy.ps1 同名参数,口径同上面四个;私钥 PEM 读环境变量
    # MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY,不经参数,规则只在 k8s_deploy.ps1。追加在末尾,理由同上。
    [string]$LoginAppleTeamId = "",
    [string]$LoginAppleKeyId = "",
    # 集群内 login 的实名与未成年人防沉迷,透传给 k8s_deploy.ps1 同名参数(k8s-zone-up / k8s-all-up),口径同上面几组:国家系统的 secretKey
    # 读环境变量 MMORPG_LOGIN_NPPA_SECRET_KEY,不经参数;形状规则与防误关只在 k8s_deploy.ps1;非空才透传,k8s-image-* / k8s-release-* 显式给了即拒绝。
    # 追加在末尾,理由同上。
    [string]$LoginNppaAppId = "",
    [string]$LoginNppaBizId = "",
    [string]$LoginAntiAddictionExtraPlayDays = "",
    [string]$LoginNppaCheckUrl = "",
    [string]$LoginNppaQueryUrl = "",
    [string]$LoginNppaLoginoutUrl = "",
    # 把 domain-service-secrets 里托管的内部密钥改成全集群统一值并重启读它们的 Pod,透传给 k8s_deploy.ps1 同名开关(k8s-zone-up /
    # k8s-all-up / k8s-infra-up),只在被指定时透传;k8s-image-* / k8s-release-* 给了即拒绝。追加在末尾,理由同上。
    [switch]$ResyncDomainServiceSecrets,
    # 客户端面连接准入的覆盖变量(逗号分隔的「名字=值」,如 GATE_ACCEPT_RATE_PER_SECOND=2000),透传给 k8s_deploy.ps1
    # -ConnectionAdmissionEnv(k8s-infra-up / k8s-zone-up / k8s-all-up)与 k8s_image.ps1(k8s-release-*)。名单、取值与覆盖范围见
    # k8s_deploy.ps1 同名参数注释,校验在下游(k8s_image.ps1 在构建镜像之前就校验)。留空 = 不透传。不粘滞,同 -NodeOpenFileLimitMode。
    # 追加在末尾,理由同上。
    [string[]]$ConnectionAdmissionEnv = @(),
    # ── 配置表热更(docs/design/config-table-hot-reload.md §6.4、§7)──
    # tables-reload-local 的本地表包根目录(留空依次取 $env:MMORPG_TABLE_BUNDLE_ROOT 与 run/table_bundles);
    # table-bundle 子命令透传参数;以及 k8s_deploy.ps1 的六个 table-sync sidecar 参数(追加在末尾,不改变位置参数顺序)。
    [string]$TableBundleRoot = "",
    [string[]]$TableBundleArgs = @(),
    [string]$TableSyncImage = "",
    [string]$TableSyncS3Endpoint = "",
    [string]$TableSyncS3Bucket = "",
    [string]$TableSyncS3Region = "",
    [string]$TableSyncS3SecretName = "",
    [switch]$TableSyncDevFixture,
    # 集群内 login 的官方通行证登录(自托管 Casdoor OIDC,auth_type 是 passport),透传给 k8s_deploy.ps1 同名参数(k8s-zone-up / k8s-all-up)。
    # 口径同上面 Apple / Google 那几个:语义、形状校验与管理凭据(环境变量 MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET,不经参数)都只在
    # k8s_deploy.ps1 一处;非空才透传;不粘滞,漏传由 k8s_deploy.ps1 的防误关闸在写操作之前拦下,确要关闭或改动加 -ConfirmLoginAuthProviderChange。
    # k8s-image-* / k8s-release-* 显式给了即拒绝。追加在末尾:本脚本没有显式 Position,改变声明顺序会改变位置参数绑定。
    [string]$LoginPassportIssuer = "",
    [string]$LoginPassportClientId = "",
    [string]$LoginPassportEndpoint = "",
    [string]$LoginPassportAdminClientId = "",
    # 集群内 content-guard(内容安全,全局服务)的外部平台审核(微信 msgSecCheck / 抖音 antidirt),透传给 k8s_deploy.ps1 同名参数
    # (k8s-infra-up / k8s-all-up;k8s-zone-up 给了由 k8s_deploy.ps1 告警「不生效」)。语义、形状校验与两把 AppSecret(环境变量
    # MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET / MMORPG_CONTENT_GUARD_DOUYIN_APP_SECRET,不经参数)都只在 k8s_deploy.ps1 一处;非空才透传。
    # 不粘滞:漏传由 k8s_deploy.ps1 的防误关闸在写操作之前拦下,确要关闭或改动加 -ConfirmContentGuardPlatformChange(只在被指定时透传)。
    # k8s-image-* / k8s-release-* 显式给了即拒绝。追加在末尾,理由同上。
    [string]$ContentGuardWeChatAppId = "",
    [string]$ContentGuardDouyinAppId = "",
    [switch]$ConfirmContentGuardPlatformChange,
    # ── merge-zone 系列的 etcd ──
    # 转给 tools/merge_zone 的 -etcd-hosts(逗号分隔的 host:port,data_service 节点注册那一套 etcd;本机调试栈 127.0.0.1:2379,
    # K8s 先 port-forward infra namespace 的 etcd)。真合服、真撤销必须给:提交之后把映射发布进 etcd 副本
    # (docs/design/merged-zone-etcd-copy.md);审计给了就比对副本;-DryRun 不转发。没有缺省值:指错 etcd 时发布会落到别处,
    # 读不到第 0 片的 data_service 副本就看不到这次合服。追加在参数块末尾,理由同上。
    [string]$MergeZoneEtcdHosts = "",
    # ── 本机多区混合拓扑（start_game.ps1 默认 3 区）──
    # -SharedDataService 转给 go_services.ps1（多区 zone-scoped 服务共享全局 data_service）；
    # -ZoneScopedServices / -IncludeLocalGateway 转给 sql-boot-catalog-local（区分全局/按区规划并签发单副本本机 gateway 授权）。
    # 追加在参数块末尾，不改变既有位置参数顺序。
    [switch]$SharedDataService,
    [string[]]$ZoneScopedServices = @(),
    [switch]$IncludeLocalGateway
)

$ErrorActionPreference = "Stop"
if ($Zones.Count -gt 0) {
    $Zones = @($Zones | ForEach-Object { ([string]$_) -split '[,;]' } | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne '' } | ForEach-Object {
        $parsedZone = 0
        if (-not [int]::TryParse($_, [Globalization.NumberStyles]::Integer, [Globalization.CultureInfo]::InvariantCulture, [ref]$parsedZone)) {
            throw "Invalid -Zones entry '$_'."
        }
        [string]$parsedZone
    })
}
if ($LocalMySQL -and $Command -notin @('go-svc-start', 'go-svc-start-exe', 'go-svc-migrate', 'dev-start', 'dev-start-exe', 'dev-start-zones')) {
    throw '-LocalMySQL 只用于本地 Go 启动命令，不用于 K8s 或发布。'
}

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot = Resolve-Path (Join-Path $ScriptDir "..\..")
$ProtoGenDir = Join-Path $RepoRoot "tools\proto_generator\protogen"
$ProtoGenEnablePprofEnvVar = "PROTOGEN_ENABLE_PPROF"
$LegacyProtoGenEnablePprofEnvVar = "PBGEN_ENABLE_PPROF"

. (Join-Path $ScriptDir "lib\release_common.ps1")

# ─────────────────────────────────────────────────────────────────
# 镜像版本戳:留空的镜像参数一律回落到 git 短 sha,不再默认 latest
# ─────────────────────────────────────────────────────────────────
#
# 这样 `k8s-build-all` 打出来的 tag 和 `k8s-zone-up` 引用的 tag 在同一份
# 工作树状态下必然相同;版本之间必然不同,rollout undo 才真的换 digest。
$script:ReleaseStamp = Get-GitReleaseStamp -RepoRoot $RepoRoot

function Resolve-DevImageTag {
    param([Parameter(Mandatory = $true)][string]$Purpose)

    if (-not $script:ReleaseStamp.Ok) {
        throw "无法生成不可变镜像 tag($Purpose):$($script:ReleaseStamp.Reason)。请显式传入 tag。"
    }
    if ($script:ReleaseStamp.Dirty -and $ReleaseProfile -ne 'dev' -and -not $AllowDirty) {
        throw "工作树是脏的,ReleaseProfile=$ReleaseProfile 下拒绝自动生成 tag($Purpose)。提交/清理工作树,或显式加 -AllowDirty / -ImageTag。"
    }
    return $script:ReleaseStamp.Tag
}

if ([string]::IsNullOrWhiteSpace($ImageTag)) { $ImageTag = Resolve-DevImageTag -Purpose "ImageTag" }
if ([string]::IsNullOrWhiteSpace($GoSvcTag)) { $GoSvcTag = Resolve-DevImageTag -Purpose "GoSvcTag" }
if ([string]::IsNullOrWhiteSpace($JavaSvcTag)) { $JavaSvcTag = Resolve-DevImageTag -Purpose "JavaSvcTag" }
if ([string]::IsNullOrWhiteSpace($NodeImage)) { $NodeImage = "{0}:{1}" -f $ImageRepository, $ImageTag }

function Invoke-ProtoGenBuild {
    Push-Location $ProtoGenDir
    try {
        $legacyProtoGenExePath = Join-Path $ProtoGenDir "pbgen.exe"
        $primaryProtoGenExePath = Join-Path $ProtoGenDir "proto-gen.exe"
        $staleCmdExePath = Join-Path $ProtoGenDir "cmd.exe"

        # 构建开始时刻:构建成功后用它给 exe 打写入时间戳(理由见下文),必须在 go build 启动之前取。
        $buildStartUtc = [DateTime]::UtcNow
        go build -v -o $legacyProtoGenExePath ./cmd
        # go build 是外部命令,失败不会触发 $ErrorActionPreference = "Stop"。不在这里拦,下一行就会把上一次的
        # 旧 pbgen.exe 当新产物复制过去、脚本以 0 退出,dev.bat 接着用旧生成器改写代码。
        # 2026-09-20 就这样吞掉了 scene_node_service.cpp 的手写守护段。构建失败必须让整条 proto 流程停下。
        if ($LASTEXITCODE -ne 0) { throw "proto generator build failed (go build exit $LASTEXITCODE); stale pbgen.exe / proto-gen.exe left untouched, do not run proto-gen-run" }
        Copy-Item -Path $legacyProtoGenExePath -Destination $primaryProtoGenExePath -Force
        # go build 发现产物已是最新时可以不重写文件,刷新写入时间也只是它的尽力而为(忽略错误)。
        # proto-gen-run 按写入时间判定 exe 是否落后于源码(Get-ProtoGenBinaryStaleReason),所以构建成功后在这里显式打戳,
        # 保证「构建成功 ⇒ 构建开始前已落盘的源码不判旧」:否则源码只被 touch(如切分支)时,构建了也会被 -UseBinary 一直拒绝。
        # 戳用构建开始时刻而不是构建结束时刻:go build 在各包编译时才读源码,同一工作区的其他会话在构建期间保存的源码
        # 可能没进这次产物;它们的写入时间晚于构建开始,proto-gen-run 会判旧(fail-closed),不会被更晚的戳盖住。
        # 受文件系统时间戳精度限制,紧贴构建开始那一刻的保存仍可能判为不旧。
        foreach ($builtExePath in @($legacyProtoGenExePath, $primaryProtoGenExePath)) {
            [System.IO.File]::SetLastWriteTimeUtc($builtExePath, $buildStartUtc)
        }

        if (Test-Path $staleCmdExePath) {
            Remove-Item $staleCmdExePath -Force -ErrorAction SilentlyContinue
        }
    }
    finally {
        Pop-Location
    }
}

# 预编译生成器 exe 是否落后于生成器源码:落后时返回一句英文原因(哪个 exe 比哪个源码文件旧),否则返回 $null。
# 背景:批 7 起 proto/message_id.txt 有 `N=reserved:<KeyName>` 墓碑行。不认识墓碑的旧 exe 会把墓碑号当空号回收、
# 写回时丢掉墓碑行,悄悄毁掉「号码不复用」;同一工作区又有多个会话随时可能 regen,所以跑 exe 前必须先判新旧。
# 只比现存源码文件的写入时间(LastWriteTimeUtc),不比内容,两个方向都有误差:
#   - 多判:切分支等只 touch 源码的操作会误判为旧,代价只是改走 go run 或提示重建;
#   - 漏判:删除源码文件、改名(NTFS 改名保留写入时间)、保留原写入时间的复制或解压,都不会留下比 exe 新的文件,判不出来。
#     这类改动通常伴随其他源码修改;单独发生时需要手动跑 proto-gen-build。
# 源码范围 = $ProtoGenDir 下会进入二进制的输入:
#   - *.go,排除 *_test.go(测试文件不进二进制);
#   - *.tmpl:grpc_service_handler.*.tmpl、service_metadata.h.tmpl 经 go:embed 编进二进制;其余模板在运行期按相对路径读取,
#     一并计入只会多判,不会因此漏判;
#   - 根目录 go.mod / go.sum(依赖版本变化)。
# 排除的顶层目录(生成器运行期写入或读取、不进二进制;不排除的话每次 regen 后都可能误判为旧):
#   - cpp/:cmd/root.go 的 makeProjectDir 在运行期按相对工作目录创建 generated_dir="cpp/generated/";
#   - etc/:运行期读取的 yaml 配置;
#   - bin/:.gitignore 里的本地构建输出目录。
function Get-ProtoGenBinaryStaleReason {
    param([Parameter(Mandatory = $true)][string]$BinaryPath)

    $excludedTopLevelDirs = @('cpp', 'etc', 'bin')
    $topLevelFiles = @(Get-ChildItem -LiteralPath $ProtoGenDir -File -Force)
    $nestedFiles = @(Get-ChildItem -LiteralPath $ProtoGenDir -Directory -Force |
        Where-Object { $excludedTopLevelDirs -notcontains $_.Name } |
        ForEach-Object { Get-ChildItem -LiteralPath $_.FullName -Recurse -File -Force })
    $sources = @(($topLevelFiles + $nestedFiles) | Where-Object {
            ($_.Name -like '*.go' -and $_.Name -notlike '*_test.go') -or $_.Name -like '*.tmpl'
        }) + @($topLevelFiles | Where-Object { $_.Name -in @('go.mod', 'go.sum') })

    $binaryWriteTimeUtc = (Get-Item -LiteralPath $BinaryPath -Force).LastWriteTimeUtc
    $newestSource = $sources | Sort-Object -Property LastWriteTimeUtc -Descending | Select-Object -First 1
    if ($null -eq $newestSource -or $newestSource.LastWriteTimeUtc -le $binaryWriteTimeUtc) {
        return $null
    }
    return "{0} ({1:o}) is older than generator source {2} ({3:o})" -f (Split-Path -Leaf $BinaryPath), $binaryWriteTimeUtc, $newestSource.FullName, $newestSource.LastWriteTimeUtc
}

# GeneratorArgs:原样追加给生成器的参数(exe 与 go run ./cmd 两条路径同一份)。缺省为空,proto-gen-run 的调用不变;
# persist-schema-seal 用它传 --persist-schema-seal,复用同一套 exe 选择、判旧与配置路径。
function Invoke-ProtoGenRun {
    param([string[]]$GeneratorArgs = @())
    Push-Location $ProtoGenDir
    $previousConfigPath = [Environment]::GetEnvironmentVariable("PROTO_GEN_CONFIG_PATH", "Process")
    $previousEnablePprof = [Environment]::GetEnvironmentVariable($ProtoGenEnablePprofEnvVar, "Process")
    $previousLegacyEnablePprof = [Environment]::GetEnvironmentVariable($LegacyProtoGenEnablePprofEnvVar, "Process")
    try {
        if ($UseBinary -and $UseGoRun) {
            throw "UseBinary and UseGoRun cannot be enabled at the same time."
        }

        if ([string]::IsNullOrWhiteSpace($ConfigPath)) {
            [Environment]::SetEnvironmentVariable("PROTO_GEN_CONFIG_PATH", (Join-Path $ProtoGenDir "etc\proto_gen.yaml"), "Process")
        }
        else {
            $resolvedConfigPath = $ConfigPath
            if (-not [System.IO.Path]::IsPathRooted($resolvedConfigPath)) {
                $resolvedConfigPath = Join-Path $RepoRoot $resolvedConfigPath
            }

            $resolvedConfigPath = (Resolve-Path $resolvedConfigPath).Path
            [Environment]::SetEnvironmentVariable("PROTO_GEN_CONFIG_PATH", $resolvedConfigPath, "Process")
        }

        if ($EnablePprof) {
            [Environment]::SetEnvironmentVariable($ProtoGenEnablePprofEnvVar, "1", "Process")
        }
        else {
            [Environment]::SetEnvironmentVariable($ProtoGenEnablePprofEnvVar, $null, "Process")
            [Environment]::SetEnvironmentVariable($LegacyProtoGenEnablePprofEnvVar, $null, "Process")
        }

        $primaryProtoGenExePath = Join-Path $ProtoGenDir "proto-gen.exe"
        $legacyProtoGenExePath = Join-Path $ProtoGenDir "pbgen.exe"

        if ($UseGoRun) {
            go run ./cmd @GeneratorArgs
            if ($LASTEXITCODE -ne 0) { throw "协议生成器执行失败（退出码 $LASTEXITCODE）；生成未完成，停止后续构建。" }
            return
        }

        # 预编译 exe:优先 proto-gen.exe,其次兼容名 pbgen.exe;两者都没有时为 $null。
        $selectedProtoGenExePath = $null
        if (Test-Path $primaryProtoGenExePath) {
            $selectedProtoGenExePath = $primaryProtoGenExePath
        }
        elseif (Test-Path $legacyProtoGenExePath) {
            $selectedProtoGenExePath = $legacyProtoGenExePath
        }
        # 选中的 exe 落后于生成器源码时不能直接跑:旧 exe 会抹掉 message_id.txt 墓碑等新格式(见 Get-ProtoGenBinaryStaleReason)。
        $binaryStaleReason = $null
        if ($null -ne $selectedProtoGenExePath) {
            $binaryStaleReason = Get-ProtoGenBinaryStaleReason -BinaryPath $selectedProtoGenExePath
        }

        if ($UseBinary) {
            if ($null -eq $selectedProtoGenExePath) {
                throw "proto-gen binary not found. Expected $primaryProtoGenExePath or $legacyProtoGenExePath. Please run proto-gen-build first."
            }
            # 调用者显式要求跑 exe:不偷偷换成 go run,直接拒绝,让调用者先重建或显式改用 -UseGoRun。
            if ($null -ne $binaryStaleReason) {
                throw "Stale proto-gen binary refused; run proto-gen-build first or pass -UseGoRun. $binaryStaleReason."
            }
            & $selectedProtoGenExePath @GeneratorArgs
            if ($LASTEXITCODE -ne 0) { throw "协议生成器执行失败（退出码 $LASTEXITCODE）；生成未完成，停止后续构建。" }
            return
        }

        # Default strategy: prefer prebuilt proto-gen binary for faster startup, fall back to the legacy name, then go run.
        # 选中的 exe 落后于源码时告警并改走 go run(按当前源码生成),不跑旧 exe。
        if ($null -ne $binaryStaleReason) {
            Write-Warning "$binaryStaleReason; running 'go run ./cmd' instead. Run proto-gen-build to refresh the binary."
            go run ./cmd @GeneratorArgs
        }
        elseif ($null -ne $selectedProtoGenExePath) {
            & $selectedProtoGenExePath @GeneratorArgs
        }
        else {
            go run ./cmd @GeneratorArgs
        }
        # 外部命令非零退出不会自动抛异常；必须在 finally 清理之前把失败传给调用者。
        if ($LASTEXITCODE -ne 0) { throw "协议生成器执行失败（退出码 $LASTEXITCODE）；生成未完成，停止后续构建。" }
    }
    finally {
        if ($null -ne $previousConfigPath) {
            [Environment]::SetEnvironmentVariable("PROTO_GEN_CONFIG_PATH", $previousConfigPath, "Process")
        }
        else {
            [Environment]::SetEnvironmentVariable("PROTO_GEN_CONFIG_PATH", $null, "Process")
        }

        if ($null -ne $previousEnablePprof) {
            [Environment]::SetEnvironmentVariable($ProtoGenEnablePprofEnvVar, $previousEnablePprof, "Process")
        }
        else {
            [Environment]::SetEnvironmentVariable($ProtoGenEnablePprofEnvVar, $null, "Process")
        }

        if ($null -ne $previousLegacyEnablePprof) {
            [Environment]::SetEnvironmentVariable($LegacyProtoGenEnablePprofEnvVar, $previousLegacyEnablePprof, "Process")
        }
        else {
            [Environment]::SetEnvironmentVariable($LegacyProtoGenEnablePprofEnvVar, $null, "Process")
        }

        Pop-Location
    }
}

# 生成器不会把**新域**的 C++ 产物登记进工程文件(CMakeLists.txt / *.vcxproj / *.vcxproj.filters),也不会同步 robot/vendor。
# 新域第一次生成时漏了这两步,C++ 要到全量 msbuild 链接期才报 LNK2019,robot(-mod=vendor)直接编不过 ——
# 而做统一重生成的人未必读过那个域的设计文档。所以挂在 proto-gen-run 成功之后自动跑,不靠人记。
# 每个钩子都幂等:已登记 / 已同步时零改动;该域本次没有 C++ 产物(比如用的配置不含它)时整条跳过。
# 新增一个这样的域 = 在 $ProtoGenPostHooks 里加一项(脚本照 tools/scripts/mail_postgen.py 的子命令约定)。
$ProtoGenPostHooks = @(
    @{ Domain = "mail"; Script = "tools\scripts\mail_postgen.py"; Marker = "cpp\generated\proto\mail"; Commands = @("register-cpp", "vendor-robot") }
    # 排行榜 rank(docs/design/leaderboard-system.md §5.3):新域,同一个问题;rank_postgen.py 复用 mail_postgen.py 的登记机制。
    @{ Domain = "rank"; Script = "tools\scripts\rank_postgen.py"; Marker = "cpp\generated\proto\rank"; Commands = @("register-cpp", "vendor-robot") }
)

# 钩子用的 Python 3:与 dev.bat :export 同一顺序(PYTHON_EXE → py -3 → python)。每个候选都实跑一次,
# 能跑通且是 3.x 才算 —— WindowsApps 下的应用商店占位程序会以 9009 失败,不会被选中。返回解释器的绝对路径,找不到返回 $null。
function Resolve-ProtoGenHookPython {
    $candidates = @()
    if (-not [string]::IsNullOrWhiteSpace($env:PYTHON_EXE)) { $candidates += @{ Exe = $env:PYTHON_EXE.Trim('"'); Args = @() } }
    $candidates += @{ Exe = "py"; Args = @("-3") }
    $candidates += @{ Exe = "python"; Args = @() }
    foreach ($candidate in $candidates) {
        if ($null -eq (Get-Command $candidate.Exe -ErrorAction SilentlyContinue)) { continue }
        $probe = & $candidate.Exe @($candidate.Args) -c "import sys; sys.exit(1) if sys.version_info.major != 3 else print(sys.executable)" 2>$null
        if ($LASTEXITCODE -eq 0 -and $probe) {
            return ([string]($probe | Select-Object -Last 1)).Trim()
        }
    }
    return $null
}

function Invoke-ProtoGenPostHooks {
    foreach ($hook in $ProtoGenPostHooks) {
        $marker = Join-Path $RepoRoot $hook.Marker
        if (-not (Test-Path -LiteralPath $marker)) { continue }
        $script = Join-Path $RepoRoot $hook.Script
        if (-not (Test-Path -LiteralPath $script)) {
            throw "$($hook.Domain) 的生成后钩子脚本不存在:$script(生成物已产出,但登记 / vendor 同步无法完成)"
        }
        $python = Resolve-ProtoGenHookPython
        if ($null -eq $python) {
            throw "找不到可用的 Python 3(PYTHON_EXE / py -3 / python 都不行):$($hook.Domain) 的生成物已产出,必须运行 $script $($hook.Commands -join ' / ') 完成工程登记与 robot vendor 同步"
        }
        foreach ($subcommand in $hook.Commands) {
            Write-Host "[proto-gen post-hook] $($hook.Domain): $subcommand"
            & $python $script $subcommand
            if ($LASTEXITCODE -ne 0) {
                throw "$($hook.Domain) 的生成后钩子 $subcommand 失败(退出码 $LASTEXITCODE);生成物已产出但登记 / 同步未完成,修好后单独重跑:python $script $subcommand"
            }
        }
    }
}

function Invoke-Tree {
    $TreeScript = Join-Path $ScriptDir "tree.ps1"
    if (-not (Test-Path $TreeScript)) {
        throw "tree.ps1 not found: $TreeScript"
    }

    & $TreeScript
}

function Invoke-NamingAudit {
    $scriptPath = Join-Path $ScriptDir "normalize_names.ps1"
    if (-not (Test-Path $scriptPath)) {
        throw "normalize_names.ps1 not found: $scriptPath"
    }

    & $scriptPath -Mode audit -Style $Style -MaxChanges $MaxChanges
}

function Invoke-NamingApply {
    $scriptPath = Join-Path $ScriptDir "normalize_names.ps1"
    if (-not (Test-Path $scriptPath)) {
        throw "normalize_names.ps1 not found: $scriptPath"
    }

    & $scriptPath -Mode apply -Style $Style -MaxChanges $MaxChanges -Confirm:$false
}

function Invoke-ThirdPartyLockCheck {
    # 仅在本函数内关闭原生命令自动抛错，确保检查器非零退出码原样返回。
    $PSNativeCommandUseErrorActionPreference = $false
    $scriptPath = Join-Path $ScriptDir "third_party\verify_release_lock.py"
    if (-not (Test-Path -LiteralPath $scriptPath -PathType Leaf)) {
        throw "第三方固定版本检查脚本不存在: $scriptPath"
    }
    $python = Resolve-ProtoGenHookPython
    if ($null -eq $python) {
        throw '找不到可用的 Python 3（PYTHON_EXE / py -3 / python）；未执行固定版本检查。'
    }
    $checkerArgs = @($scriptPath)
    if ($ApplyPatches) { $checkerArgs += '--apply-patches' }
    & $python @checkerArgs
    # 直接保留校验器退出码，不让包装入口将失败伪装成成功。
    exit $LASTEXITCODE
}

function Invoke-ThirdPartyZlibBuild {
    $scriptPath = Join-Path $ScriptDir "third_party\build_zlib.ps1"
    if (-not (Test-Path -LiteralPath $scriptPath -PathType Leaf)) {
        throw "第三方 zlib 构建脚本不存在: $scriptPath"
    }
    $bound = $script:PSBoundParameters
    $buildArgs = @{}
    if (-not [string]::IsNullOrWhiteSpace($BuildRoot)) {
        $buildArgs.BuildRoot = $BuildRoot
    }
    if ($bound.ContainsKey('Jobs')) {
        $buildArgs.Jobs = $Jobs
    }
    & $scriptPath @buildArgs
    exit $LASTEXITCODE
}

function Invoke-ThirdPartySdkBuild {
    param([ValidateSet('protobuf', 'boringssl')][string]$Sdk)
    $scriptPath = Join-Path $ScriptDir "third_party/build_$Sdk.ps1"
    if (-not (Test-Path -LiteralPath $scriptPath -PathType Leaf)) {
        throw "第三方 SDK 构建脚本不存在: $scriptPath"
    }
    $bound = $script:PSBoundParameters
    $buildArgs = @{
        Configuration = $Configuration
        Architecture = $Architecture
        PreferredMsvcVersion = $PreferredMsvcVersion
        Clean = $Clean
        SkipToolCheck = $SkipToolCheck
        UseVSGenerator = $UseVSGenerator
    }
    if ($bound.ContainsKey('Jobs')) { $buildArgs.Jobs = $Jobs }
    if ($BuildRoot) { $buildArgs.BuildRoot = $BuildRoot }
    if ($Sdk -eq 'protobuf' -and $ZlibInstallRoot) { $buildArgs.ZlibInstallRoot = $ZlibInstallRoot }
    & $scriptPath @buildArgs
    exit $LASTEXITCODE
}

function Invoke-IwyuRun {
    $scriptPath = Join-Path $ScriptDir "iwyu_run.ps1"
    if (-not (Test-Path $scriptPath)) {
        throw "iwyu_run.ps1 not found: $scriptPath"
    }

    $args = @{
        NodePath = $NodePath
        Tool     = $IwyuTool
    }
    if ($FixIncludes) { $args.Fix = $true }
    if ($ChangedOnly) { $args.ChangedOnly = $true }
    if (-not [string]::IsNullOrWhiteSpace($DiffBase)) { $args.DiffBase = $DiffBase }

    & $scriptPath @args
}

function Invoke-K8sDeploy {
    param(
        [Parameter(Mandatory = $true)]
        [string]$K8sCommand
    )

    $scriptPath = Join-Path $ScriptDir "k8s_deploy.ps1"
    if (-not (Test-Path $scriptPath)) {
        throw "k8s_deploy.ps1 not found: $scriptPath"
    }

    $args = @{
        Command = $K8sCommand
        ZoneName = $ZoneName
        ZoneId = $ZoneId
        NamespacePrefix = $NamespacePrefix
        InfraNamespace = $InfraNamespace
        NodeImage = $NodeImage
        ReleaseProfile = $ReleaseProfile
        OpsProfile = $OpsProfile
        CentreReplicas = $CentreReplicas
        GateReplicas = $GateReplicas
        SceneReplicas = $SceneReplicas
        SceneWorldReplicas = $SceneWorldReplicas
        SceneInstanceReplicas = $SceneInstanceReplicas
        SceneOrchestrator = $SceneOrchestrator
        AgonesRoomCapacity = $AgonesRoomCapacity
        AgonesBufferRooms = $AgonesBufferRooms
        AgonesMinReplicas = $AgonesMinReplicas
        AgonesMaxReplicas = $AgonesMaxReplicas
        GateServicePort = $GateServicePort
        WaitTimeoutSeconds = $WaitTimeoutSeconds
    }

    if (-not [string]::IsNullOrWhiteSpace($ZonesConfigPath)) {
        $args.ZonesConfigPath = $ZonesConfigPath
    }

    # 留空不传,由 k8s_deploy.ps1 的默认值(NodePort)接管;OpsProfile 为 managed-cloud / bare-metal 时下游还会强制改写。
    if (-not [string]::IsNullOrWhiteSpace($GateServiceType)) {
        $args.GateServiceType = $GateServiceType
    }

    if (-not [string]::IsNullOrWhiteSpace($KubeContext)) {
        $args.KubeContext = $KubeContext
    }

    if (-not [string]::IsNullOrWhiteSpace($KubeConfig)) {
        $args.KubeConfig = $KubeConfig
    }

    if ($SkipInfra) {
        $args.SkipInfra = $true
    }

    if ($SkipGoSvc) {
        $args.SkipGoSvc = $true
    }

    if (-not [string]::IsNullOrWhiteSpace($GoSvcRegistry)) {
        $args.GoSvcRegistry = $GoSvcRegistry
        $args.GoSvcTag = $GoSvcTag
    }

    if ($SkipJavaSvc) {
        $args.SkipJavaSvc = $true
    }

    if (-not [string]::IsNullOrWhiteSpace($JavaSvcRegistry)) {
        $args.JavaSvcRegistry = $JavaSvcRegistry
        $args.JavaSvcTag = $JavaSvcTag
    }

    # switch 只在被指定时传下去。无条件传 $false 会让 k8s_deploy.ps1 里
    # "开了高密度却没给容量就报错" 那些判定失去意义。
    if ($AgonesHighDensity) {
        $args.AgonesHighDensity = $true
    }

    if ($AgonesAutoscale) {
        $args.AgonesAutoscale = $true
    }

    # 同上:switch 只在被指定时传,字符串非空才传。透传空的 CppLogSidecarImage
    # 会让生成的清单出现空 image:,Pod 直接建不起来。
    if ($NoCppLogSidecar) {
        $args.NoCppLogSidecar = $true
    }
    if (-not [string]::IsNullOrWhiteSpace($CppLogSidecarImage)) {
        $args.CppLogSidecarImage = $CppLogSidecarImage
    }
    if (-not [string]::IsNullOrWhiteSpace($LokiPushUrl)) {
        $args.LokiPushUrl = $LokiPushUrl
    }
    # 同上:留空不传,由 k8s_deploy.ps1 的默认值("1")接管;只有显式给了才覆盖。
    if (-not [string]::IsNullOrWhiteSpace($GateRouterMode)) {
        $args.GateRouterMode = $GateRouterMode
    }
    # 同上:留空不传,k8s_deploy.ps1 留空即不写 NODE_OPEN_FILE_LIMIT_MODE(进程按 enforce)。
    if (-not [string]::IsNullOrWhiteSpace($NodeOpenFileLimitMode)) {
        $args.NodeOpenFileLimitMode = $NodeOpenFileLimitMode
    }
    # 连接准入覆盖变量同一口径:留空不传,k8s_deploy.ps1 留空即一个都不写(进程按推导缺省)。
    if ($ConnectionAdmissionEnv) {
        $args.ConnectionAdmissionEnv = $ConnectionAdmissionEnv
    }
    # 集群外入口参数同一口径:字符串非空才传,GateNodePortBase 非 -1 才传,switch 只在被指定时传。
    # 不抽成共用函数:契约测试按 AST 单独取出本函数执行,依赖外部函数会让它找不到命令。
    if (-not [string]::IsNullOrWhiteSpace($ClientEntryMode)) { $args.ClientEntryMode = $ClientEntryMode }
    if (-not [string]::IsNullOrWhiteSpace($ClientPublicHost)) { $args.ClientPublicHost = $ClientPublicHost }
    if (-not [string]::IsNullOrWhiteSpace($GateClientHostTemplate)) { $args.GateClientHostTemplate = $GateClientHostTemplate }
    if ($GateNodePortBase -ne -1) { $args.GateNodePortBase = $GateNodePortBase }
    if (-not [string]::IsNullOrWhiteSpace($GateExternalTrafficPolicy)) { $args.GateExternalTrafficPolicy = $GateExternalTrafficPolicy }
    if (-not [string]::IsNullOrWhiteSpace($BattleOrchestrator)) { $args.BattleOrchestrator = $BattleOrchestrator }
    # 小游戏 WebSocket 边缘(-WsEdge*):字符串非空、数值给了才传。不粘滞:漏传由 k8s_deploy.ps1 按集群现状在写操作之前拒绝。
    if (-not [string]::IsNullOrWhiteSpace($WsEdgeHost)) { $args.WsEdgeHost = $WsEdgeHost }
    if (-not [string]::IsNullOrWhiteSpace($WsEdgeTlsSecret)) { $args.WsEdgeTlsSecret = $WsEdgeTlsSecret }
    if (-not [string]::IsNullOrWhiteSpace($WsEdgePodCidrs)) { $args.WsEdgePodCidrs = $WsEdgePodCidrs }
    if ($WsEdgeReplicas -gt 0) { $args.WsEdgeReplicas = $WsEdgeReplicas }
    if (-not [string]::IsNullOrWhiteSpace($WsEdgeServiceType)) { $args.WsEdgeServiceType = $WsEdgeServiceType }
    if ($WsEdgeNodePort -ne -1) { $args.WsEdgeNodePort = $WsEdgeNodePort }
    if (-not [string]::IsNullOrWhiteSpace($WsEdgeImage)) { $args.WsEdgeImage = $WsEdgeImage }
    if ($WsEdgeSourceRatePerSecond -gt 0) { $args.WsEdgeSourceRatePerSecond = $WsEdgeSourceRatePerSecond }
    if (-not [string]::IsNullOrWhiteSpace($GatewayIngressHost)) { $args.GatewayIngressHost = $GatewayIngressHost }
    if (-not [string]::IsNullOrWhiteSpace($GatewayIngressClassName)) { $args.GatewayIngressClassName = $GatewayIngressClassName }
    if (-not [string]::IsNullOrWhiteSpace($GatewayIngressTlsSecret)) { $args.GatewayIngressTlsSecret = $GatewayIngressTlsSecret }
    if (-not [string]::IsNullOrWhiteSpace($GatewayTrustedProxies)) { $args.GatewayTrustedProxies = $GatewayTrustedProxies }
    if (-not [string]::IsNullOrWhiteSpace($PaymentConfigPath)) { $args.PaymentConfigPath = $PaymentConfigPath }
    if ($LoginDevPasswordAuth) { $args.LoginDevPasswordAuth = $true }
    if ($LoginPasswordAuth) { $args.LoginPasswordAuth = $true }
    # login 第三方登录(微信 / QQ)同一口径:字符串非空才传,switch 只在被指定时传。漏传的防误关闸在 k8s_deploy.ps1
    # (Assert-LoginAuthProviderClusterState,非 DryRun、任何写操作之前),本函数只透传,不复制规则。
    if (-not [string]::IsNullOrWhiteSpace($LoginWeChatAppId)) { $args.LoginWeChatAppId = $LoginWeChatAppId }
    if (-not [string]::IsNullOrWhiteSpace($LoginWeChatEndpoint)) { $args.LoginWeChatEndpoint = $LoginWeChatEndpoint }
    if ($LoginWeChatAllowOpenId) { $args.LoginWeChatAllowOpenId = $true }
    if (-not [string]::IsNullOrWhiteSpace($LoginQQAppId)) { $args.LoginQQAppId = $LoginQQAppId }
    if (-not [string]::IsNullOrWhiteSpace($LoginQQEndpoint)) { $args.LoginQQEndpoint = $LoginQQEndpoint }
    if ($LoginQQAllowOpenId) { $args.LoginQQAllowOpenId = $true }
    # 小游戏两段(微信小游戏 / 抖音小游戏)同一口径。
    if (-not [string]::IsNullOrWhiteSpace($LoginWeChatMiniGameAppId)) { $args.LoginWeChatMiniGameAppId = $LoginWeChatMiniGameAppId }
    if (-not [string]::IsNullOrWhiteSpace($LoginWeChatMiniGameEndpoint)) { $args.LoginWeChatMiniGameEndpoint = $LoginWeChatMiniGameEndpoint }
    if ($LoginWeChatMiniGameAllowOpenId) { $args.LoginWeChatMiniGameAllowOpenId = $true }
    if (-not [string]::IsNullOrWhiteSpace($LoginDouyinMiniGameAppId)) { $args.LoginDouyinMiniGameAppId = $LoginDouyinMiniGameAppId }
    if (-not [string]::IsNullOrWhiteSpace($LoginDouyinMiniGameEndpoint)) { $args.LoginDouyinMiniGameEndpoint = $LoginDouyinMiniGameEndpoint }
    if ($LoginDouyinMiniGameAllowOpenId) { $args.LoginDouyinMiniGameAllowOpenId = $true }
    # Apple / Google 两段同一口径(没有 AllowOpenId)。
    if (-not [string]::IsNullOrWhiteSpace($LoginAppleClientId)) { $args.LoginAppleClientId = $LoginAppleClientId }
    if (-not [string]::IsNullOrWhiteSpace($LoginAppleEndpoint)) { $args.LoginAppleEndpoint = $LoginAppleEndpoint }
    if (-not [string]::IsNullOrWhiteSpace($LoginGoogleClientId)) { $args.LoginGoogleClientId = $LoginGoogleClientId }
    if (-not [string]::IsNullOrWhiteSpace($LoginGoogleEndpoint)) { $args.LoginGoogleEndpoint = $LoginGoogleEndpoint }
    if (-not [string]::IsNullOrWhiteSpace($LoginAppleTeamId)) { $args.LoginAppleTeamId = $LoginAppleTeamId }
    if (-not [string]::IsNullOrWhiteSpace($LoginAppleKeyId)) { $args.LoginAppleKeyId = $LoginAppleKeyId }
    # 官方通行证的四个参数同一口径。
    if (-not [string]::IsNullOrWhiteSpace($LoginPassportIssuer)) { $args.LoginPassportIssuer = $LoginPassportIssuer }
    if (-not [string]::IsNullOrWhiteSpace($LoginPassportClientId)) { $args.LoginPassportClientId = $LoginPassportClientId }
    if (-not [string]::IsNullOrWhiteSpace($LoginPassportEndpoint)) { $args.LoginPassportEndpoint = $LoginPassportEndpoint }
    if (-not [string]::IsNullOrWhiteSpace($LoginPassportAdminClientId)) { $args.LoginPassportAdminClientId = $LoginPassportAdminClientId }
    # content-guard 外部平台审核的两个参数同一口径:非空才传。它们只对部署全局 Go 服务的命令生效,别的命令给了由 k8s_deploy.ps1 告警。
    if (-not [string]::IsNullOrWhiteSpace($ContentGuardWeChatAppId)) { $args.ContentGuardWeChatAppId = $ContentGuardWeChatAppId }
    if (-not [string]::IsNullOrWhiteSpace($ContentGuardDouyinAppId)) { $args.ContentGuardDouyinAppId = $ContentGuardDouyinAppId }
    if ($ConfirmContentGuardPlatformChange) { $args.ConfirmContentGuardPlatformChange = $true }
    # 实名与防沉迷的六个参数同一口径。
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaAppId)) { $args.LoginNppaAppId = $LoginNppaAppId }
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaBizId)) { $args.LoginNppaBizId = $LoginNppaBizId }
    if (-not [string]::IsNullOrWhiteSpace($LoginAntiAddictionExtraPlayDays)) { $args.LoginAntiAddictionExtraPlayDays = $LoginAntiAddictionExtraPlayDays }
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaCheckUrl)) { $args.LoginNppaCheckUrl = $LoginNppaCheckUrl }
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaQueryUrl)) { $args.LoginNppaQueryUrl = $LoginNppaQueryUrl }
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaLoginoutUrl)) { $args.LoginNppaLoginoutUrl = $LoginNppaLoginoutUrl }
    # 托管内部密钥的修复开关,同一口径:只在被指定时传。
    if ($ResyncDomainServiceSecrets) { $args.ResyncDomainServiceSecrets = $true }
    # 配置表热更分发 sidecar(table-sync)参数:非空/指定时透传给 k8s_deploy.ps1。
    if (-not [string]::IsNullOrWhiteSpace($TableSyncImage)) { $args.TableSyncImage = $TableSyncImage }
    if (-not [string]::IsNullOrWhiteSpace($TableSyncS3Endpoint)) { $args.TableSyncS3Endpoint = $TableSyncS3Endpoint }
    if (-not [string]::IsNullOrWhiteSpace($TableSyncS3Bucket)) { $args.TableSyncS3Bucket = $TableSyncS3Bucket }
    if (-not [string]::IsNullOrWhiteSpace($TableSyncS3Region)) { $args.TableSyncS3Region = $TableSyncS3Region }
    if (-not [string]::IsNullOrWhiteSpace($TableSyncS3SecretName)) { $args.TableSyncS3SecretName = $TableSyncS3SecretName }
    if ($TableSyncDevFixture) { $args.TableSyncDevFixture = $true }
    if ($ConfirmLoginAuthProviderChange) { $args.ConfirmLoginAuthProviderChange = $true }
    if (-not [string]::IsNullOrWhiteSpace($RequireClientEndpoint)) { $args.RequireClientEndpoint = $RequireClientEndpoint }
    if ($AllowDisruptiveSwitch) { $args.AllowDisruptiveSwitch = $true }
    # 共享 Redis 重启闸的确认(P0-E),同一口径:switch 只在被指定时传。
    if ($ConfirmRedisCoreRestart) { $args.ConfirmRedisCoreRestart = $true }
    # 共享 Redis 的形态:非 0 才传(0 = k8s_deploy.ps1 按档位取)。
    # k8s-redis-wipe 的确认,同一口径。准入(namespace 规则 + 确认)只在 k8s_deploy.ps1 的 Invoke-RedisWipe 判。
    if ($ConfirmWipeAllRedis) { $args.ConfirmWipeAllRedis = $true }
    # 玩家域与控制两套 Redis Cluster:非 0 / 非空才传。档位规则与变更闸只在 k8s_deploy.ps1(Assert-RedisClusterPreflight)。
    if ($PlayerRedisMasters -gt 0) { $args.PlayerRedisMasters = $PlayerRedisMasters }
    if ($PlayerRedisReplicasPerMaster -gt 0) { $args.PlayerRedisReplicasPerMaster = $PlayerRedisReplicasPerMaster }
    if (-not [string]::IsNullOrWhiteSpace($PlayerRedisMaxMemory)) { $args.PlayerRedisMaxMemory = $PlayerRedisMaxMemory }
    if (-not [string]::IsNullOrWhiteSpace($PlayerRedisStorage)) { $args.PlayerRedisStorage = $PlayerRedisStorage }
    if ($ControlRedisMasters -gt 0) { $args.ControlRedisMasters = $ControlRedisMasters }
    if ($ControlRedisReplicasPerMaster -gt 0) { $args.ControlRedisReplicasPerMaster = $ControlRedisReplicasPerMaster }
    if (-not [string]::IsNullOrWhiteSpace($ControlRedisMaxMemory)) { $args.ControlRedisMaxMemory = $ControlRedisMaxMemory }
    if (-not [string]::IsNullOrWhiteSpace($ControlRedisStorage)) { $args.ControlRedisStorage = $ControlRedisStorage }
    # Loki 的形态与对象存储:非 0 / 非空 / 被指定才传。档位规则、拓扑变更闸与 S3 参数校验只在 k8s_deploy.ps1(Assert-LokiDeployPreflight)。
    if ($LokiReplicas -gt 0) { $args.LokiReplicas = $LokiReplicas }
    if (-not [string]::IsNullOrWhiteSpace($LokiS3Endpoint)) { $args.LokiS3Endpoint = $LokiS3Endpoint }
    if (-not [string]::IsNullOrWhiteSpace($LokiS3Bucket)) { $args.LokiS3Bucket = $LokiS3Bucket }
    if (-not [string]::IsNullOrWhiteSpace($LokiS3Region)) { $args.LokiS3Region = $LokiS3Region }
    if ($LokiS3ForcePathStyle) { $args.LokiS3ForcePathStyle = $true }
    if ($LokiS3Insecure) { $args.LokiS3Insecure = $true }
    if ($LokiS3DevFixture) { $args.LokiS3DevFixture = $true }
    if ($ConfirmLokiTopologyChange) { $args.ConfirmLokiTopologyChange = $true }
    # 逻辑库:给了才传。档位规则只在 k8s_deploy.ps1(Assert-LogicalDbPreflight)。
    if ($DirectoryLogicalShards -gt 0) { $args.DirectoryLogicalShards = $DirectoryLogicalShards }
    if ($Region -ge 0) { $args.Region = $Region }
    if ($IdIssuerRegion -ge 0) { $args.IdIssuerRegion = $IdIssuerRegion }
    if ($PlayerStoreShards -gt 0) { $args.PlayerStoreShards = $PlayerStoreShards }
    if (-not [string]::IsNullOrWhiteSpace($SqlClusters)) { $args.SqlClusters = $SqlClusters }
    if (-not [string]::IsNullOrWhiteSpace($SqlDefaultCluster)) { $args.SqlDefaultCluster = $SqlDefaultCluster }
    if ($SqlSchemaOnly) { $args.SqlSchemaOnly = $true }
    if (-not [string]::IsNullOrWhiteSpace($SqlWriterReaperImage)) { $args.SqlWriterReaperImage = $SqlWriterReaperImage }
    # 全局号源登记处:给了才传。档位规则只在 k8s_deploy.ps1(Resolve-IdRegistryEtcd)。
    if (-not [string]::IsNullOrWhiteSpace($IdRegistryEtcd)) { $args.IdRegistryEtcd = $IdRegistryEtcd }
    if ($HostIdRegistry) { $args.HostIdRegistry = $true }

    if ($DryRun) {
        $args.DryRun = $true
    }

    if ($WaitReady) {
        $args.WaitReady = $true
    }

    & $scriptPath @args
}

function Invoke-K8sBuildAll {
    Write-Host "=== Building C++ node image ===" -ForegroundColor Cyan
    $cppDockerfile = Join-Path $RepoRoot "deploy\k8s\Dockerfile.cpp"
    if ($DryRun) {
        Write-Host "[dry-run] docker build -f $cppDockerfile -t $NodeImage $RepoRoot"
    } else {
        & docker build -f $cppDockerfile -t $NodeImage $RepoRoot
        if ($LASTEXITCODE -ne 0) { throw "C++ node image build failed" }
    }

    Write-Host "`n=== Building Go service images ===" -ForegroundColor Cyan
    & (Join-Path $ScriptDir "go_svc_image.ps1") -Command build-all -Registry $GoSvcRegistry -Tag $GoSvcTag -DryRun:$DryRun

    Write-Host "`n=== Building Java service image ===" -ForegroundColor Cyan
    & (Join-Path $ScriptDir "java_svc_image.ps1") -Command build -Registry $JavaSvcRegistry -Tag $JavaSvcTag -DryRun:$DryRun

    Write-Host "`nAll images built successfully." -ForegroundColor Green
}

function Invoke-K8sExposurePreflight {
    $scriptPath = Join-Path $ScriptDir "k8s_deploy.ps1"
    if (-not (Test-Path $scriptPath)) {
        throw "k8s_deploy.ps1 not found: $scriptPath"
    }

    function Invoke-PreflightCase {
        param(
            [Parameter(Mandatory = $true)][string]$Title,
            [Parameter(Mandatory = $true)][string]$CaseZoneName,
            [Parameter(Mandatory = $true)][int]$CaseZoneId,
            [Parameter(Mandatory = $true)][string]$CaseOpsProfile,
            [Parameter(Mandatory = $true)][string]$ExpectedServiceType,
            [bool]$ExpectWarning = $false,
            [string]$CaseGateServiceType = ""
        )

        $caseArgs = @{
            Command = "zone-up"
            ZoneName = $CaseZoneName
            ZoneId = $CaseZoneId
            NamespacePrefix = $NamespacePrefix
            InfraNamespace = $InfraNamespace
            NodeImage = $NodeImage
            OpsProfile = $CaseOpsProfile
            CentreReplicas = $CentreReplicas
            GateReplicas = $GateReplicas
            SceneReplicas = $SceneReplicas
            GateServicePort = $GateServicePort
            WaitTimeoutSeconds = $WaitTimeoutSeconds
            DryRun = $true
        }

        if (-not [string]::IsNullOrWhiteSpace($CaseGateServiceType)) {
            $caseArgs.GateServiceType = $CaseGateServiceType
        }
        if (-not [string]::IsNullOrWhiteSpace($KubeContext)) {
            $caseArgs.KubeContext = $KubeContext
        }
        if (-not [string]::IsNullOrWhiteSpace($KubeConfig)) {
            $caseArgs.KubeConfig = $KubeConfig
        }

        Write-Host "--- $Title ---" -ForegroundColor Cyan
        $output = & $scriptPath @caseArgs 2>&1
        $text = ($output | Out-String)
        $output | ForEach-Object { Write-Host $_ }

        $expectedMarker = "Ops profile resolved: profile=$CaseOpsProfile gate_service_type=$ExpectedServiceType"
        if ($text -notmatch [regex]::Escape($expectedMarker)) {
            throw "Preflight case '$Title' failed: expected marker not found -> $expectedMarker"
        }

        $warningMarker = "Using OpsProfile=custom with GateServiceType=LoadBalancer"
        if ($ExpectWarning) {
            if ($text -notmatch [regex]::Escape($warningMarker)) {
                throw "Preflight case '$Title' failed: expected warning not found."
            }
        }
        else {
            if ($text -match [regex]::Escape($warningMarker)) {
                throw "Preflight case '$Title' failed: unexpected warning found."
            }
        }

        Write-Host "PASS: $Title" -ForegroundColor Green
    }

    Invoke-PreflightCase -Title "CASE1 custom default" -CaseZoneName "preflight-a" -CaseZoneId 201 -CaseOpsProfile "custom" -ExpectedServiceType "NodePort"
    Invoke-PreflightCase -Title "CASE2 managed-cloud" -CaseZoneName "preflight-b" -CaseZoneId 202 -CaseOpsProfile "managed-cloud" -ExpectedServiceType "LoadBalancer"
    Invoke-PreflightCase -Title "CASE3 custom + LoadBalancer" -CaseZoneName "preflight-c" -CaseZoneId 203 -CaseOpsProfile "custom" -ExpectedServiceType "LoadBalancer" -CaseGateServiceType "LoadBalancer" -ExpectWarning $true

    Write-Host "k8s exposure preflight passed." -ForegroundColor Green
}

function Invoke-K8sImage {
    param(
        [Parameter(Mandatory = $true)]
        [string]$ImageCommand
    )

    # k8s_image.ps1 只发布 C++ 节点镜像:它不传 -GoSvcRegistry / -JavaSvcRegistry(k8s_deploy.ps1 因此跳过 Go / Java 服务),
    # 也不声明 Agones 高密度 / FleetAutoscaler 参数。下面这些参数经本入口必然不生效,显式给了就在任何副作用之前拒绝,
    # 不静默吞掉(AGENTS §11.3);要用它们请走 k8s-infra-up / k8s-zone-up / k8s-all-up。
    # AgonesRoomCapacity / AgonesBufferRooms / AgonesMinReplicas / AgonesMaxReplicas 只在两个开关打开时才被 k8s_deploy.ps1
    # 读取,拦住开关即可。存量缺陷(31e4d1d4c 起):这四个值曾被无条件 splat 给 k8s_image.ps1,而它从未声明过它们
    # (advanced script 遇到未知具名参数直接报错),k8s-image-preflight / k8s-build-image / k8s-push-image /
    # k8s-release-zone / k8s-release-all 因此全部在参数绑定阶段失败;现已从下面的哈希表里去掉。
    # -RequireClientEndpoint 不在此列:k8s_image.ps1 声明并透传它(只参与 k8s_deploy.ps1 的组合预检、不改写 login /
    # scene_manager 的 ConfigMap,给了由 k8s_image.ps1 告警说明),见下方透传处。
    $notForwarded = @()
    if ($AgonesHighDensity) { $notForwarded += '-AgonesHighDensity' }
    if ($AgonesAutoscale) { $notForwarded += '-AgonesAutoscale' }
    if ($LoginDevPasswordAuth) { $notForwarded += '-LoginDevPasswordAuth' }
    if ($LoginPasswordAuth) { $notForwarded += '-LoginPasswordAuth' }
    if (-not [string]::IsNullOrWhiteSpace($GatewayIngressHost)) { $notForwarded += '-GatewayIngressHost' }
    if (-not [string]::IsNullOrWhiteSpace($GatewayIngressClassName)) { $notForwarded += '-GatewayIngressClassName' }
    if (-not [string]::IsNullOrWhiteSpace($GatewayIngressTlsSecret)) { $notForwarded += '-GatewayIngressTlsSecret' }
    if (-not [string]::IsNullOrWhiteSpace($GatewayTrustedProxies)) { $notForwarded += '-GatewayTrustedProxies' }
    if (-not [string]::IsNullOrWhiteSpace($PaymentConfigPath)) { $notForwarded += '-PaymentConfigPath' }
    # login 第三方登录(微信 / QQ)与它的确认开关同 -LoginDevPasswordAuth:只落在 login 上,k8s_image.ps1 不部署 login、也不声明它们。
    # 经这条路发布反过来也关不掉线上的第三方登录(不重写 login ConfigMap、不碰 Secret login-oauth),不需要防误关。
    if (-not [string]::IsNullOrWhiteSpace($LoginWeChatAppId)) { $notForwarded += '-LoginWeChatAppId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginWeChatEndpoint)) { $notForwarded += '-LoginWeChatEndpoint' }
    if ($LoginWeChatAllowOpenId) { $notForwarded += '-LoginWeChatAllowOpenId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginQQAppId)) { $notForwarded += '-LoginQQAppId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginQQEndpoint)) { $notForwarded += '-LoginQQEndpoint' }
    if ($LoginQQAllowOpenId) { $notForwarded += '-LoginQQAllowOpenId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginWeChatMiniGameAppId)) { $notForwarded += '-LoginWeChatMiniGameAppId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginWeChatMiniGameEndpoint)) { $notForwarded += '-LoginWeChatMiniGameEndpoint' }
    if ($LoginWeChatMiniGameAllowOpenId) { $notForwarded += '-LoginWeChatMiniGameAllowOpenId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginDouyinMiniGameAppId)) { $notForwarded += '-LoginDouyinMiniGameAppId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginDouyinMiniGameEndpoint)) { $notForwarded += '-LoginDouyinMiniGameEndpoint' }
    if ($LoginDouyinMiniGameAllowOpenId) { $notForwarded += '-LoginDouyinMiniGameAllowOpenId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginAppleClientId)) { $notForwarded += '-LoginAppleClientId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginAppleEndpoint)) { $notForwarded += '-LoginAppleEndpoint' }
    if (-not [string]::IsNullOrWhiteSpace($LoginGoogleClientId)) { $notForwarded += '-LoginGoogleClientId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginGoogleEndpoint)) { $notForwarded += '-LoginGoogleEndpoint' }
    if (-not [string]::IsNullOrWhiteSpace($LoginAppleTeamId)) { $notForwarded += '-LoginAppleTeamId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginAppleKeyId)) { $notForwarded += '-LoginAppleKeyId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginPassportIssuer)) { $notForwarded += '-LoginPassportIssuer' }
    if (-not [string]::IsNullOrWhiteSpace($LoginPassportClientId)) { $notForwarded += '-LoginPassportClientId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginPassportEndpoint)) { $notForwarded += '-LoginPassportEndpoint' }
    if (-not [string]::IsNullOrWhiteSpace($LoginPassportAdminClientId)) { $notForwarded += '-LoginPassportAdminClientId' }
    if (-not [string]::IsNullOrWhiteSpace($ContentGuardWeChatAppId)) { $notForwarded += '-ContentGuardWeChatAppId' }
    if (-not [string]::IsNullOrWhiteSpace($ContentGuardDouyinAppId)) { $notForwarded += '-ContentGuardDouyinAppId' }
    if ($ConfirmContentGuardPlatformChange) { $notForwarded += '-ConfirmContentGuardPlatformChange' }
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaAppId)) { $notForwarded += '-LoginNppaAppId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaBizId)) { $notForwarded += '-LoginNppaBizId' }
    if (-not [string]::IsNullOrWhiteSpace($LoginAntiAddictionExtraPlayDays)) { $notForwarded += '-LoginAntiAddictionExtraPlayDays' }
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaCheckUrl)) { $notForwarded += '-LoginNppaCheckUrl' }
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaQueryUrl)) { $notForwarded += '-LoginNppaQueryUrl' }
    if (-not [string]::IsNullOrWhiteSpace($LoginNppaLoginoutUrl)) { $notForwarded += '-LoginNppaLoginoutUrl' }
    if ($ResyncDomainServiceSecrets) { $notForwarded += '-ResyncDomainServiceSecrets' }
    if (-not [string]::IsNullOrWhiteSpace($TableSyncImage)) { $notForwarded += '-TableSyncImage' }
    if (-not [string]::IsNullOrWhiteSpace($TableSyncS3Endpoint)) { $notForwarded += '-TableSyncS3Endpoint' }
    if (-not [string]::IsNullOrWhiteSpace($TableSyncS3Bucket)) { $notForwarded += '-TableSyncS3Bucket' }
    if (-not [string]::IsNullOrWhiteSpace($TableSyncS3Region)) { $notForwarded += '-TableSyncS3Region' }
    if (-not [string]::IsNullOrWhiteSpace($TableSyncS3SecretName)) { $notForwarded += '-TableSyncS3SecretName' }
    if ($TableSyncDevFixture) { $notForwarded += '-TableSyncDevFixture' }
    if ($ConfirmLoginAuthProviderChange) { $notForwarded += '-ConfirmLoginAuthProviderChange' }
    if ($notForwarded.Count -gt 0) {
        throw "k8s-image-* / k8s-release-* 不支持 $($notForwarded -join ', '):k8s_image.ps1 不部署 Go / Java 服务,也不支持 Agones 高密度 / FleetAutoscaler。请改用 k8s-infra-up / k8s-zone-up / k8s-all-up(直接调 k8s_deploy.ps1)。"
    }

    $scriptPath = Join-Path $ScriptDir "k8s_image.ps1"
    if (-not (Test-Path $scriptPath)) {
        throw "k8s_image.ps1 not found: $scriptPath"
    }

    $args = @{
        Command = $ImageCommand
        RuntimeRoot = $RuntimeRoot
        DockerfilePath = $DockerfilePath
        ImageRepository = $ImageRepository
        ImageTag = $ImageTag
        ReleaseProfile = $ReleaseProfile
        ZoneName = $ZoneName
        ZoneId = $ZoneId
        NamespacePrefix = $NamespacePrefix
        InfraNamespace = $InfraNamespace
        OpsProfile = $OpsProfile
        CentreReplicas = $CentreReplicas
        GateReplicas = $GateReplicas
        SceneReplicas = $SceneReplicas
        SceneWorldReplicas = $SceneWorldReplicas
        SceneInstanceReplicas = $SceneInstanceReplicas
        SceneOrchestrator = $SceneOrchestrator
        GateServicePort = $GateServicePort
        WaitTimeoutSeconds = $WaitTimeoutSeconds
    }

    if (-not [string]::IsNullOrWhiteSpace($ZonesConfigPath)) {
        $args.ZonesConfigPath = $ZonesConfigPath
    }
    # 留空不传,k8s_image.ps1 同样留空不传,最终由 k8s_deploy.ps1 的默认值接管(见参数注释)。
    if (-not [string]::IsNullOrWhiteSpace($GateServiceType)) {
        $args.GateServiceType = $GateServiceType
    }
    if (-not [string]::IsNullOrWhiteSpace($KubeContext)) {
        $args.KubeContext = $KubeContext
    }
    if (-not [string]::IsNullOrWhiteSpace($KubeConfig)) {
        $args.KubeConfig = $KubeConfig
    }
    if ($SkipInfra) {
        $args.SkipInfra = $true
    }
    # k8s_image.ps1 最终也会调 k8s_deploy.ps1,同一套口径透传(见 Invoke-K8sDeploy 处注释)。
    if ($NoCppLogSidecar) {
        $args.NoCppLogSidecar = $true
    }
    if (-not [string]::IsNullOrWhiteSpace($CppLogSidecarImage)) {
        $args.CppLogSidecarImage = $CppLogSidecarImage
    }
    if (-not [string]::IsNullOrWhiteSpace($LokiPushUrl)) {
        $args.LokiPushUrl = $LokiPushUrl
    }
    if (-not [string]::IsNullOrWhiteSpace($GateRouterMode)) {
        $args.GateRouterMode = $GateRouterMode
    }
    # B0-4 豁免开关同一口径:留空不传,k8s_image.ps1 同样留空不传,最终由 k8s_deploy.ps1 接管。
    if (-not [string]::IsNullOrWhiteSpace($NodeOpenFileLimitMode)) {
        $args.NodeOpenFileLimitMode = $NodeOpenFileLimitMode
    }
    # 连接准入覆盖变量同一口径:留空不传。
    if ($ConnectionAdmissionEnv) {
        $args.ConnectionAdmissionEnv = $ConnectionAdmissionEnv
    }
    # 集群外入口参数,口径同 Invoke-K8sDeploy(k8s_image.ps1 原样转给 k8s_deploy.ps1)。
    # -Gateway* / -LoginDevPasswordAuth / -LoginPasswordAuth / 第三方登录的 -Login* 与 -ConfirmLoginAuthProviderChange 不在此列,已在函数开头拒绝
    # (k8s_image.ps1 也不声明它们)。
    if (-not [string]::IsNullOrWhiteSpace($ClientEntryMode)) { $args.ClientEntryMode = $ClientEntryMode }
    if (-not [string]::IsNullOrWhiteSpace($ClientPublicHost)) { $args.ClientPublicHost = $ClientPublicHost }
    if (-not [string]::IsNullOrWhiteSpace($GateClientHostTemplate)) { $args.GateClientHostTemplate = $GateClientHostTemplate }
    if ($GateNodePortBase -ne -1) { $args.GateNodePortBase = $GateNodePortBase }
    if (-not [string]::IsNullOrWhiteSpace($GateExternalTrafficPolicy)) { $args.GateExternalTrafficPolicy = $GateExternalTrafficPolicy }
    if (-not [string]::IsNullOrWhiteSpace($BattleOrchestrator)) { $args.BattleOrchestrator = $BattleOrchestrator }
    # 小游戏 WebSocket 边缘(-WsEdge*):字符串非空、数值给了才传。不粘滞:漏传由 k8s_deploy.ps1 按集群现状在写操作之前拒绝。
    if (-not [string]::IsNullOrWhiteSpace($WsEdgeHost)) { $args.WsEdgeHost = $WsEdgeHost }
    if (-not [string]::IsNullOrWhiteSpace($WsEdgeTlsSecret)) { $args.WsEdgeTlsSecret = $WsEdgeTlsSecret }
    if (-not [string]::IsNullOrWhiteSpace($WsEdgePodCidrs)) { $args.WsEdgePodCidrs = $WsEdgePodCidrs }
    if ($WsEdgeReplicas -gt 0) { $args.WsEdgeReplicas = $WsEdgeReplicas }
    if (-not [string]::IsNullOrWhiteSpace($WsEdgeServiceType)) { $args.WsEdgeServiceType = $WsEdgeServiceType }
    if ($WsEdgeNodePort -ne -1) { $args.WsEdgeNodePort = $WsEdgeNodePort }
    if (-not [string]::IsNullOrWhiteSpace($WsEdgeImage)) { $args.WsEdgeImage = $WsEdgeImage }
    if ($WsEdgeSourceRatePerSecond -gt 0) { $args.WsEdgeSourceRatePerSecond = $WsEdgeSourceRatePerSecond }
    # release-zone / release-all 同样重新生成 gate(release-all 还有 battle),切换形态的确认闸同一口径透传。
    if ($AllowDisruptiveSwitch) { $args.AllowDisruptiveSwitch = $true }
    # release-all(不带 -SkipInfra)会 infra-up,共享 Redis 重启闸的确认同一口径透传。
    if ($ConfirmRedisCoreRestart) { $args.ConfirmRedisCoreRestart = $true }
    # 共享 Redis 的形态同一口径:非 0 才传。
    # 玩家域 Redis Cluster 同一口径:scene 的 player_redis 由它决定,staging / prod 发版必须给主节点数。控制集群同样必须给。
    if ($PlayerRedisMasters -gt 0) { $args.PlayerRedisMasters = $PlayerRedisMasters }
    if ($PlayerRedisReplicasPerMaster -gt 0) { $args.PlayerRedisReplicasPerMaster = $PlayerRedisReplicasPerMaster }
    if (-not [string]::IsNullOrWhiteSpace($PlayerRedisMaxMemory)) { $args.PlayerRedisMaxMemory = $PlayerRedisMaxMemory }
    if (-not [string]::IsNullOrWhiteSpace($PlayerRedisStorage)) { $args.PlayerRedisStorage = $PlayerRedisStorage }
    if ($ControlRedisMasters -gt 0) { $args.ControlRedisMasters = $ControlRedisMasters }
    if ($ControlRedisReplicasPerMaster -gt 0) { $args.ControlRedisReplicasPerMaster = $ControlRedisReplicasPerMaster }
    if (-not [string]::IsNullOrWhiteSpace($ControlRedisMaxMemory)) { $args.ControlRedisMaxMemory = $ControlRedisMaxMemory }
    if (-not [string]::IsNullOrWhiteSpace($ControlRedisStorage)) { $args.ControlRedisStorage = $ControlRedisStorage }
    # Loki 的形态与对象存储同一口径:release-all(不带 -SkipInfra)会 apply Loki,staging / prod 的 3 副本形态必须给 S3 参数。
    if ($LokiReplicas -gt 0) { $args.LokiReplicas = $LokiReplicas }
    if (-not [string]::IsNullOrWhiteSpace($LokiS3Endpoint)) { $args.LokiS3Endpoint = $LokiS3Endpoint }
    if (-not [string]::IsNullOrWhiteSpace($LokiS3Bucket)) { $args.LokiS3Bucket = $LokiS3Bucket }
    if (-not [string]::IsNullOrWhiteSpace($LokiS3Region)) { $args.LokiS3Region = $LokiS3Region }
    if ($LokiS3ForcePathStyle) { $args.LokiS3ForcePathStyle = $true }
    if ($LokiS3Insecure) { $args.LokiS3Insecure = $true }
    if ($LokiS3DevFixture) { $args.LokiS3DevFixture = $true }
    if ($ConfirmLokiTopologyChange) { $args.ConfirmLokiTopologyChange = $true }
    # 留空不透传;k8s_image.ps1 不部署 login / scene_manager,给了由它告警"只参与预检、不改写 ConfigMap"。
    if (-not [string]::IsNullOrWhiteSpace($RequireClientEndpoint)) { $args.RequireClientEndpoint = $RequireClientEndpoint }
    if ($WaitReady) {
        $args.WaitReady = $true
    }
    if ($DryRun) {
        $args.DryRun = $true
    }

    & $scriptPath @args
}

function Invoke-K8sStageRuntime {
    $scriptPath = Join-Path $ScriptDir "k8s_stage_runtime.ps1"
    if (-not (Test-Path $scriptPath)) {
        throw "k8s_stage_runtime.ps1 not found: $scriptPath"
    }

    if ([string]::IsNullOrWhiteSpace($BinarySourceRoot)) {
        throw "-BinarySourceRoot is required for k8s-stage-runtime"
    }

    & $scriptPath `
        -BinarySourceRoot $BinarySourceRoot `
        -RuntimeRoot $RuntimeRoot `
        -ZoneInfoSource $ZoneInfoSource `
        -TableSource $TableSource
}

function Invoke-GitStats {
    $scriptPath = Join-Path $ScriptDir "git_stats.ps1"
    if (-not (Test-Path $scriptPath)) {
        throw "git_stats.ps1 not found: $scriptPath"
    }

    $statsArgs = @{
        Year  = $StatsYear
        Month = $StatsMonth
    }
    if (-not [string]::IsNullOrWhiteSpace($StatsAuthor)) {
        $statsArgs.Author = $StatsAuthor
    }

    & $scriptPath @statsArgs
}

# Get-MergeRouteDbArgs 组装目录第 0 片的 flag:三个命令都要读它,-route-db-dsn 缺了工具必然拒绝,这里先点名。
# DSN 含口令:只进参数数组,不 Write-Host。返回数组,调用方用 @(...) 接。
function Get-MergeRouteDbArgs {
    param([Parameter(Mandatory = $true)][string]$MergeCommand)
    if ($MergeZoneRouteDbDsn -eq "") {
        throw ("$MergeCommand requires -MergeZoneRouteDbDsn <DSN of directory shard 0, which holds zone_merged_into " +
               "(K=1: dev testdb, K8s mmorpg_global; otherwise <global DB>_00)>; there is no default. Pass it from an environment variable, e.g. -MergeZoneRouteDbDsn `$env:MERGE_ZONE_ROUTE_DB_DSN")
    }
    return @("-route-db-dsn", $MergeZoneRouteDbDsn)
}

# Get-MergeZoneCommandArgs 返回某个 merge-zone 系列命令传给工具的完整参数。
# 与执行分开,是为了让契约测试(tests/dev_tools_merge_zone_contract.tests.ps1)不起 go、不连任何库就能钉住「哪个命令转发哪些 flag」:
# 多转一个工具已删的 flag,整条命令会被 flag 包拒绝(契约测试逐个核对 main.go 的声明)。
# 这里只做「缺了必然失败」的那几条校验,给出点名参数的报错;其余判定(映射冲突、成环)都在工具里,不在 ps1 复制第二份。
function Get-MergeZoneCommandArgs {
    param([Parameter(Mandatory = $true)][string]$MergeCommand)
    switch ($MergeCommand) {
        { $_ -in @("merge-zone", "merge-zone-unmerge") } {
            if ($MergeSourceZone -le 0 -or $MergeTargetZone -le 0) {
                throw "$MergeCommand requires -MergeSourceZone <id> and -MergeTargetZone <id>"
            }
            $mode = if ($MergeCommand -eq "merge-zone") { "merge" } else { "unmerge" }
            $a = @("-mode", $mode, "-source-zone", $MergeSourceZone, "-target-zone", $MergeTargetZone)
            $a += @(Get-MergeRouteDbArgs -MergeCommand $MergeCommand)
            if ($DryRun) { return $a + "-dry-run" }
            # 真写提交之后要发布 etcd 副本,缺了工具会在写任何东西之前拒绝;这里先点名参数。
            if ($MergeZoneEtcdHosts -eq "") {
                throw ("$MergeCommand requires -MergeZoneEtcdHosts <host:port of the etcd that data_service registers in " +
                       "(dev: 127.0.0.1:2379; K8s: port-forward etcd in the infra namespace)>: after committing, the tool publishes the mapping to the etcd copy")
            }
            return $a + @("-etcd-hosts", $MergeZoneEtcdHosts)
        }
        "merge-zone-audit" {
            $a = @("-mode", "audit") + @(Get-MergeRouteDbArgs -MergeCommand $MergeCommand)
            if ($MergeZoneEtcdHosts -ne "") { $a += @("-etcd-hosts", $MergeZoneEtcdHosts) }
            return $a
        }
        default { throw "Get-MergeZoneCommandArgs: unknown merge command '$MergeCommand'" }
    }
}

# New-MergeZoneExePath 给一次运行的 merge_zone 编译产物一个独占的临时路径:两个合服命令并发时
# 不会互相覆盖 / 删掉对方正在跑的二进制。单独成函数也是契约测试的替身接缝(换成假工具,不必真编译)。
function New-MergeZoneExePath {
    $name = "merge_zone_{0}" -f [guid]::NewGuid().ToString('N')
    if ($IsWindows) { $name += ".exe" }
    return Join-Path ([IO.Path]::GetTempPath()) $name
}

# Invoke-MergeZoneGo 在 tools/merge_zone 里编译并执行一个 merge-zone 系列命令,**以工具自己的退出码结束当前脚本(不返回)**。
# tools/merge_zone 是独立 go module,必须在那个目录里编译。
#
# 退出码为什么要这样透传(工具:0 完成 / 1 拒绝,没有写 / 2 没做成或结局未知):
#   1) 不能用 `go run`:它把子进程的任何非零退出码都压成 1,拒绝和结局未知从此分不开。所以先 build 再直接执行产物。
#   2) 必须显式 `exit`:`pwsh -File dev_tools.ps1 ...` 在脚本正常结束时进程退出码恒为 0,写失败了调用方拿到的也是「成功」。
#   3) 编译失败时工具一行都没跑,退出码按 2 给出。
# 不经管道接工具输出:管道会让 pwsh 按控制台代码页重解码 Go 写出的 UTF-8。
function Invoke-MergeZoneGo {
    param([Parameter(Mandatory = $true)][string]$MergeCommand)
    $repoRoot = (Resolve-Path (Join-Path $ScriptDir "..\..")).Path
    # 参数错误往上抛(pwsh -File 下为 1 = 拒绝、什么都没做),不编译、不运行工具。
    $toolArgs = @(Get-MergeZoneCommandArgs -MergeCommand $MergeCommand)
    # 工具非零退出是结论,不是脚本异常;防 profile 里打开了这个开关把它变成 throw(恒为 1)。
    $PSNativeCommandUseErrorActionPreference = $false
    $exe = New-MergeZoneExePath
    $code = 2
    Push-Location (Join-Path $repoRoot "tools\merge_zone")
    try {
        & go build -o $exe .
        if ($LASTEXITCODE -eq 0) {
            & $exe @toolArgs
            $code = $LASTEXITCODE
        }
        else {
            [Console]::Error.WriteLine("ERROR: merge_zone build failed (go build exit $LASTEXITCODE); the tool was NOT run, nothing was checked or written")
        }
    }
    finally {
        Pop-Location
        Remove-Item -LiteralPath $exe -Force -ErrorAction SilentlyContinue
    }
    exit $code
}

# New-DbMoveExePath 给一次运行的 dbmove 编译产物一个独占的临时路径,理由同 New-MergeZoneExePath;也是契约测试的替身接缝。
function New-DbMoveExePath {
    $name = "dbmove_{0}" -f [guid]::NewGuid().ToString('N')
    if ($IsWindows) { $name += ".exe" }
    return Join-Path ([IO.Path]::GetTempPath()) $name
}

# Invoke-DbMoveGo 在 tools/dbmove 里编译,回到仓库根执行,**以工具自己的退出码结束当前脚本(不返回)**:
# 0 完成 / 1 拒绝或核对不一致 / 2 没做成 / 3 结局未知。不用 go run、显式 exit 的理由同 Invoke-MergeZoneGo。
# 编译失败时工具一行都没跑,按 2。回到仓库根是为了工具默认的 -log-dir run/dbmove 落在已忽略的目录。
function Invoke-DbMoveGo {
    if (@($DbMoveArgs).Count -eq 0) {
        [Console]::Error.WriteLine("ERROR: db-move requires -DbMoveArgs @('<subcommand>', ...), e.g. -DbMoveArgs @('plan', '-db', 'mmorpg_guild', '-target-cluster', 'b') (use the -Command form of pwsh for arrays). See docs/ops/db-move-runbook.md")
        exit 1
    }
    $repoRoot = (Resolve-Path (Join-Path $ScriptDir "..\..")).Path
    $PSNativeCommandUseErrorActionPreference = $false
    $exe = New-DbMoveExePath
    $code = 2
    try {
        Push-Location (Join-Path $repoRoot "tools\dbmove")
        try {
            & go build -o $exe .
            $buildExit = $LASTEXITCODE
        }
        finally {
            Pop-Location
        }
        if ($buildExit -eq 0) {
            Push-Location $repoRoot
            try {
                & $exe @DbMoveArgs
                $code = $LASTEXITCODE
            }
            finally {
                Pop-Location
            }
        }
        else {
            [Console]::Error.WriteLine("ERROR: dbmove build failed (go build exit $buildExit); the tool was NOT run, nothing was checked or written")
        }
    }
    finally {
        Remove-Item -LiteralPath $exe -Force -ErrorAction SilentlyContinue
    }
    exit $code
}

# Get-K8sRouteToolArgs 组装 tools/scripts/k8s_route_tool.ps1 的 hashtable 参数。
# 必须 hashtable splatting:数组 splatting 按位置绑定。参数名与 k8s_route_tool.ps1 的 param 块
# 逐字相同(契约测试按 AST 钉住);留空 / 0 / 未指定的不放,默认值只在 k8s_route_tool.ps1 一处。子命令与参数的形状
# (第一项是已知子命令、不许带 -f / -route-tool 等)由 k8s_route_tool.ps1 的入口校验判,这里不复制规则。
function Get-K8sRouteToolArgs {
    $rtArgs = @{
        ZoneName        = $ZoneName
        RouteToolArgs   = @($RouteToolArgs)
        NamespacePrefix = $NamespacePrefix
    }
    if ($RouteToolReportDir -ne "")                    { $rtArgs.ReportDir = $RouteToolReportDir }
    if ($RouteToolTimeoutSeconds -gt 0)                { $rtArgs.TimeoutSeconds = $RouteToolTimeoutSeconds }
    if ($RouteToolImage -ne "")                        { $rtArgs.Image = $RouteToolImage }
    if ($DryRun)                                       { $rtArgs.DryRun = $true }
    if (-not [string]::IsNullOrWhiteSpace($KubeContext)) { $rtArgs.KubeContext = $KubeContext }
    if (-not [string]::IsNullOrWhiteSpace($KubeConfig))  { $rtArgs.KubeConfig = $KubeConfig }
    return $rtArgs
}

# Invoke-K8sRouteTool 调 k8s_route_tool.ps1 并**以它的退出码结束当前脚本**:route-tool 容器的 0 完成 / 2 失败,
# 必须原样到达调用方(`pwsh -File dev_tools.ps1 ...` 在脚本正常结束时进程退出码恒为 0,见 Invoke-MergeZoneGo)。
# 本入口自己的失败(没给子命令、k8s_route_tool.ps1 参数绑定失败、未捕获的异常)一律 2,与 k8s_route_tool.ps1「本脚本自己失败一律 2」
# 同口径:异常往上冒时 pwsh -File 的退出码是 1,route-tool 没有这个码(review B3-7 / OPS-5)。
function Invoke-K8sRouteTool {
    try {
        if (@($RouteToolArgs).Count -eq 0) {
            throw "k8s-route-tool requires -RouteToolArgs <subcommand and its arguments>, e.g. -RouteToolArgs @('tidb-prepare', '-zones=1,2') (use the -Command form of pwsh for arrays)"
        }
        $rtArgs = Get-K8sRouteToolArgs
        $global:LASTEXITCODE = 0
        & (Join-Path $ScriptDir "k8s_route_tool.ps1") @rtArgs
    }
    catch {
        [Console]::Error.WriteLine("ERROR: k8s-route-tool: $($_.Exception.Message) (exit 2)")
        exit 2
    }
    exit $LASTEXITCODE
}

function Invoke-Help {
    @"
dev_tools.ps1 command help

Primary proto generator commands:
    -Command proto-gen-build
    -Command proto-gen-run
    -Command persist-schema-seal
        Seal proto/persist_schema_gen.txt at its current max generation before a release (appends sealed=...;
        commit the result). Later generator runs fail if a sealed generation gains or loses a field row.
        Same binary selection and -UseBinary / -UseGoRun / -ConfigPath as proto-gen-run; no post hooks.
    -Command persist-schema-verify
        Read-only check that every seal in the ledger still holds and the max generation is sealed (release preflight).

Compatibility aliases (legacy):
    -Command pbgen-build
    -Command pbgen-run

Useful proto-gen flags:
    -EnablePprof   Enable pprof wait mode (PROTOGEN_ENABLE_PPROF=1)
    -UseBinary     Force running proto-gen binary (proto-gen.exe, fallback: pbgen.exe);
                   refuses to run when the binary is older than the generator sources (run proto-gen-build first)
    -UseGoRun      Force running go run ./cmd

Go micro-service commands (local dev):
    -Command go-svc-start [-GoServices login,db,...] [-GoCounts @{login=2;scene_manager=2}] [-GoPortStride N] [-LocalMySQL]
    -Command go-svc-start-exe [-GoServices login,db,...] [-GoCounts @{login=2}] [-GoPortStride N] [-LocalMySQL]
    -Command go-svc-stop  [-GoServices login,...]
    -Command go-svc-status
    -Command go-svc-list
    -Command go-svc-migrate -LocalMySQL [-GoServices match,guild]
        Create the match / guild tables in the local MySQL profile, then exit. Each service checks the other's
        tables at startup, so run this before starting them.
    -Command sql-boot-catalog-local [-GoServices db,data_service,...] [-Zones 990017,990018 [-GoCounts ...] [-GoPortStride N] [-ZonePortShift N] [-ZonePortOffsets 990017=0,990018=1000]]
        Build the local writer boot catalog (loopback database only): schemas, per-instance SQL accounts and
        single-use grants under run/secrets/sql-boot-local. start_game.ps1 runs it on every start. See tools/scripts/README.md.
        -Zones plans every zone in one run and publishes one catalog. All zones share the player stores derived from go/login Placement;
        DB_ALLOWED_DATABASES or MMORPG_DB_ALLOWED_DATABASES is optional and, when set, must list exactly those stores.

Go micro-service build commands (local binary):
    -Command go-svc-build [-GoServices login,db,...]
        Build native binaries for selected (or all) Go services -> bin\go_services\

Go micro-service Docker image commands:
    -Command go-svc-build-images [-GoSvcRegistry <registry> -GoSvcTag <tag>]
    -Command go-svc-push-images  [-GoSvcRegistry <registry> -GoSvcTag <tag>]

Java service Docker image commands:
    -Command java-svc-build-image [-JavaSvcRegistry <registry> -JavaSvcTag <tag>]
    -Command java-svc-push-image  [-JavaSvcRegistry <registry> -JavaSvcTag <tag>]

C++ node commands (local dev):
    -Command cpp-node-start [-CppNodes gate,scene,battle] [-GateCount N] [-SceneCount N] [-BattleCount N] [-NodeIp <ip>|loopback|engine]
    -Command cpp-node-stop  [-CppNodes gate,...]
    -Command cpp-node-status
    -Command cpp-node-list

Unified dev commands (C++ nodes + Go services):
    -Command dev-start  [-GateCount N] [-SceneCount N] [-BattleCount N] [-GoCounts @{login=2}]
    -Command dev-start-exe  [-GateCount N] [-SceneCount N] [-BattleCount N] [-GoCounts @{login=2}]
    -Command dev-stop
    -Command dev-status

Other common commands:
    -Command git-stats [-StatsYear <year> -StatsMonth <month> -StatsAuthor <author>]
    -Command ai-plan -TaskPath <task.json> [-RepoConfigPath <local.json>]
    -Command ai-verify -TaskPath <task.json> [-PipelineOutput <new-directory>] [-CheckIds <id1,id2>]
    -Command tree
    -Command naming-audit
    -Command naming-apply
    -Command third-party-lock-check [-ApplyPatches]
        Check third_party/releases.lock.json without changing anything; -ApplyPatches restores the registered patches.
    -Command third-party-zlib-build [-BuildRoot <new-directory>] [-Jobs 1]
        Build the Debug/MDd zlib in isolation; it is installed only after the upstream ctest passes.
    -Command third-party-protobuf-build [-Configuration Debug|Release] [-Architecture x64|x86] [-BuildRoot <directory>] [-ZlibInstallRoot <zlib-install-directory>]
    -Command third-party-boringssl-build [-Configuration Debug|Release] [-Architecture x64|x86] [-BuildRoot <directory>]
    -Command no-raw-pointer-setup [-LlvmRoot <path>] [-DownloadOnly] [-DryRun]
        Download the LLVM/Clang development libraries and build the raw pointer member checker serially.
    -Command iwyu-run
    -Command k8s-build-all
        Build all Docker images (C++ node + Go services + Java auth) before deployment.
    -Command k8s-infra-up | k8s-infra-down | k8s-infra-status
        Manage shared infrastructure (etcd/redis/kafka/mysql) in the mmorpg-infra namespace.
    -Command k8s-redis-split-status | k8s-redis-wipe -ConfirmWipeAllRedis
        Redis operations: split-status prints the readiness and CLUSTER INFO of the player and control Redis Clusters
        (exit 1 when one is deployed but not healthy; an absent cluster is not a failure); wipe flushes every Redis
        instance of a stress environment, every primary of both clusters included, and checks DBSIZE=0
        (-InfraNamespace must match ^mmorpg-stress-). See docs/ops/redis-player-cluster-runbook.md.
    -Command redis-wipe-local -ConfirmWipeAllRedis
        Flush the local compose Redis and every primary of the local player cluster (deploy/compose.redis-cluster.yml)
        when it is running, then check DBSIZE=0 on each. The cleanup step of AGENTS.md section 6.2 on this machine.
    -Command k8s-zone-up | k8s-zone-down | k8s-zone-status
    -Command k8s-all-up | k8s-all-down | k8s-all-status
        Global Go services other than client-rpc-router start after the first zone's data-service
        (their startup reads tables it creates, or data_service itself). k8s-all-up does this in
        order; on a fresh cluster run k8s-infra-up, k8s-zone-up, then k8s-infra-up again.
    -Command k8s-exposure-preflight
    -Command k8s-stage-runtime
    -Command k8s-image-preflight | k8s-build-image | k8s-push-image | k8s-release-zone | k8s-release-all
    -Command k8s-route-tool -ZoneName <zone> -RouteToolArgs @('<subcommand>', ...) [-RouteToolTimeoutSeconds <s>]
            [-RouteToolImage <image>] [-RouteToolReportDir <dir>] [-DryRun] [-KubeContext <ctx>]
        Run data_service's route-tool tidb-prepare as a one-off K8s Job via tools/scripts/k8s_route_tool.ps1,
        connecting as data-service's schema identity (needs MMORPG_SQL_K8S_BOOT_CATALOG); exits with the
        container's code (0 done / 2 failed). freeze / unfreeze run on the operator machine, not as a Job.

Zone merge commands, online, no downtime — full SOP: docs/ops/merge-zone-runbook.md
    A merge writes one row to zone_merged_into and moves no data; every real merge or unmerge also
    appends one row to the append-only zone_merge_history in the same transaction (listed by
    merge-zone-audit). Every merge-zone* command
    REQUIRES -MergeZoneRouteDbDsn <directory shard 0 DSN> (pass it from an env var; no default) and
    exits with merge_zone's own code: 0 done (including idempotent), 1 refused and nothing
    written, 2 not done or outcome unknown (re-running is safe). If merge_zone fails to build,
    nothing runs and the exit code is 2. A real merge or unmerge also needs
    MMORPG_SQL_OPERATOR_PRINCIPAL; set MMORPG_SQL_BACKEND=mysql on the mysql tier.
    A real merge or unmerge also REQUIRES -MergeZoneEtcdHosts <host:port of the etcd data_service
    registers in>: after committing it publishes the mapping to the etcd copy
    /mmorpg/merged_zone_copy/<directory shard 0 DB name>; exit code 2 then means the mapping IS
    committed but not yet published (data_service publishes it within one refresh period; re-run
    the same command to confirm). merge-zone-audit compares the copy when it is given.
    -Command merge-zone -MergeSourceZone <s> -MergeTargetZone <d> [-DryRun]
        Record <s> -> <d>. Refuses a merged-away target, a source merged elsewhere, and any
        mapping that would cycle or exceed the hop limit. -DryRun validates and prints only.
    -Command merge-zone-unmerge -MergeSourceZone <s> -MergeTargetZone <d> [-DryRun]
        Delete <s> -> <d>. A missing row is success. Any hop can be undone in any order.
    -Command merge-zone-audit
        Read-only: list every mapping and the final zone of each merged zone.

Moving a logical database to another physical cluster, online — full SOP: docs/ops/db-move-runbook.md
    -Command db-move -DbMoveArgs @('<plan|prepare|verify|cutover|rollback|audit|cleanup>', '-db', '<name>', ...)
        Runs tools/dbmove. DSNs come from the DBMOVE_*_DSN environment variables, never from arguments.
        Exits with the tool's own code: 0 done (including idempotent), 1 refused or inconsistent and
        nothing changed, 2 not done and re-running is safe, 3 outcome unknown (the source may still be
        frozen: re-run cutover or rollback). If dbmove fails to build, nothing runs and the exit code is 2.

Proto-gen naming docs:
    tools/docs/proto_gen_naming_audit.md
    tools/docs/proto_gen_naming_migration.md
"@ | Write-Output
}

function Invoke-AiTaskVerification {
    param([string]$Mode)
    if ([string]::IsNullOrWhiteSpace($TaskPath)) { throw 'AI verification requires -TaskPath.' }
    $runnerPath = Join-Path $PSScriptRoot 'ai_pipeline/runner.py'
    $arguments = @('-X', 'utf8', '-B', $runnerPath, $Mode, '--task', $TaskPath)
    if ($PipelineOutput) { $arguments += @('--output', $PipelineOutput) }
    if ($RepoConfigPath) { $arguments += @('--repos', $RepoConfigPath) }
    if ($CheckIds.Count -gt 0) { $arguments += '--checks'; $arguments += $CheckIds }
    & python @arguments
    exit $LASTEXITCODE
}

switch ($Command) {
    'ai-plan' { Invoke-AiTaskVerification -Mode 'plan' }
    'ai-verify' { Invoke-AiTaskVerification -Mode 'run' }
    "help" { Invoke-Help }
    "pbgen-build" { Invoke-ProtoGenBuild }
    "pbgen-run" { Invoke-ProtoGenRun; Invoke-ProtoGenPostHooks }
    "proto-gen-build" { Invoke-ProtoGenBuild }
    "proto-gen-run" { Invoke-ProtoGenRun; Invoke-ProtoGenPostHooks }
    "persist-schema-seal" { Invoke-ProtoGenRun -GeneratorArgs @('--persist-schema-seal') }
    "persist-schema-verify" { Invoke-ProtoGenRun -GeneratorArgs @('--persist-schema-verify') }
    "tree" { Invoke-Tree }
    "naming-audit" { Invoke-NamingAudit }
    "naming-apply" { Invoke-NamingApply }
    "third-party-lock-check" { Invoke-ThirdPartyLockCheck }
    "third-party-zlib-build" { Invoke-ThirdPartyZlibBuild }
    "third-party-protobuf-build" { Invoke-ThirdPartySdkBuild -Sdk protobuf }
    "third-party-boringssl-build" { Invoke-ThirdPartySdkBuild -Sdk boringssl }
    "no-raw-pointer-setup" {
        & (Join-Path $ScriptDir "third_party/setup_no_raw_pointer_check.ps1") -LlvmRoot $LlvmRoot -DownloadOnly:$DownloadOnly -DryRun:$DryRun
    }
    "iwyu-run"              { Invoke-IwyuRun }
    "k8s-infra-up" { Invoke-K8sDeploy -K8sCommand "infra-up" }
    "k8s-infra-down" { Invoke-K8sDeploy -K8sCommand "infra-down" }
    "k8s-infra-status" { Invoke-K8sDeploy -K8sCommand "infra-status" }
    # 共享 Redis 按用途拆实例(G4a 第 1a 批)的两个运维命令。k8s_deploy.ps1 以 exit 1 报「不一致 / 没清干净」,不 throw,
    # 所以这里把退出码原样带出来(先清零再判,同 kafka-offset-reset 的处理),否则调用方拿到的永远是 0。
    "k8s-redis-split-status" { $global:LASTEXITCODE = 0; Invoke-K8sDeploy -K8sCommand "redis-split-status"; exit $LASTEXITCODE }
    "k8s-redis-wipe" { $global:LASTEXITCODE = 0; Invoke-K8sDeploy -K8sCommand "redis-wipe"; exit $LASTEXITCODE }
    "redis-wipe-local" {
        if (-not $ConfirmWipeAllRedis) { throw "redis-wipe-local flushes the local Redis and the local player cluster; pass -ConfirmWipeAllRedis (AGENTS.md section 6.2)." }
        . (Join-Path $PSScriptRoot 'lib/redis_local_flush.ps1')
        Invoke-LocalRedisFlushAll -WriteLine { param($line) Write-Host $line }
        exit 0
    }
    "k8s-zone-up" { Invoke-K8sDeploy -K8sCommand "zone-up" }
    "k8s-zone-down" { Invoke-K8sDeploy -K8sCommand "zone-down" }
    "k8s-zone-status" { Invoke-K8sDeploy -K8sCommand "zone-status" }
    "k8s-all-up" { Invoke-K8sDeploy -K8sCommand "all-up" }
    "k8s-all-down" { Invoke-K8sDeploy -K8sCommand "all-down" }
    "k8s-all-status" { Invoke-K8sDeploy -K8sCommand "all-status" }
    "k8s-build-all" { Invoke-K8sBuildAll }
    "k8s-exposure-preflight" { Invoke-K8sExposurePreflight }
    "k8s-stage-runtime" { Invoke-K8sStageRuntime }
    "k8s-image-preflight" { Invoke-K8sImage -ImageCommand "preflight" }
    "k8s-build-image" { Invoke-K8sImage -ImageCommand "build-image" }
    "k8s-push-image" { Invoke-K8sImage -ImageCommand "push-image" }
    "k8s-release-zone" { Invoke-K8sImage -ImageCommand "release-zone" }
    "k8s-release-all" { Invoke-K8sImage -ImageCommand "release-all" }
    "k8s-route-tool" { Invoke-K8sRouteTool }
    "go-svc-start"  { & (Join-Path $ScriptDir "go_services.ps1") -Command start  -Services $GoServices -Counts $GoCounts -PortStride $GoPortStride -NoTier:$NoTier -TierReadySeconds $TierReadySeconds -Zone $Zone -ZonePortShift $ZonePortShift -ZonePortOffset $ZonePortOffset -LocalMySQL:$LocalMySQL -SharedDataService:$SharedDataService }
    "go-svc-start-exe"  { & (Join-Path $ScriptDir "go_services.ps1") -Command start-exe  -Services $GoServices -Counts $GoCounts -PortStride $GoPortStride -NoTier:$NoTier -TierReadySeconds $TierReadySeconds -Zone $Zone -ZonePortShift $ZonePortShift -ZonePortOffset $ZonePortOffset -LocalMySQL:$LocalMySQL -SharedDataService:$SharedDataService }
    "go-svc-stop"   { & (Join-Path $ScriptDir "go_services.ps1") -Command stop   -Services $GoServices }
    "go-svc-status" { & (Join-Path $ScriptDir "go_services.ps1") -Command status }
    "go-svc-list"   { & (Join-Path $ScriptDir "go_services.ps1") -Command list   }
    "go-svc-build"        { & (Join-Path $ScriptDir "go_services.ps1") -Command build  -Services $GoServices }
    "go-svc-migrate"      { & (Join-Path $ScriptDir "go_services.ps1") -Command migrate -Services $GoServices -LocalMySQL:$LocalMySQL }
    "sql-boot-catalog-local" { & (Join-Path $ScriptDir "lib\sql_boot_catalog_local.ps1") -Services $GoServices -Zones $Zones -Counts $GoCounts -PortStride $GoPortStride -ZonePortShift $ZonePortShift -ZonePortOffsets $ZonePortOffsets -JavaInstancePlanPath $JavaInstancePlanPath -JavaInstancePlanSha256 $JavaInstancePlanSha256 -PhysicalAuthorityFile $PhysicalAuthorityFile -PhysicalAuthoritySha256 $PhysicalAuthoritySha256 -LockQualificationFile $LockQualificationFile -LockQualificationSha256 $LockQualificationSha256 -ZoneScopedServices $ZoneScopedServices -IncludeLocalGateway:$IncludeLocalGateway }
    "go-svc-build-images" { & (Join-Path $ScriptDir "go_svc_image.ps1") -Command build-all -Registry $GoSvcRegistry -Tag $GoSvcTag -DryRun:$DryRun }
    "go-svc-push-images"  { & (Join-Path $ScriptDir "go_svc_image.ps1") -Command push-all  -Registry $GoSvcRegistry -Tag $GoSvcTag -DryRun:$DryRun }
    "java-svc-build-image" { & (Join-Path $ScriptDir "java_svc_image.ps1") -Command build -Registry $JavaSvcRegistry -Tag $JavaSvcTag -DryRun:$DryRun }
    "java-svc-push-image"  { & (Join-Path $ScriptDir "java_svc_image.ps1") -Command push  -Registry $JavaSvcRegistry -Tag $JavaSvcTag -DryRun:$DryRun }
    "cpp-node-start"  { & (Join-Path $ScriptDir "cpp_nodes.ps1") -Command start  -Nodes $CppNodes -GateCount $GateCount -SceneCount $SceneCount -BattleCount $BattleCount -Zone $Zone -NodeIp $NodeIp }
    "cpp-node-stop"   { & (Join-Path $ScriptDir "cpp_nodes.ps1") -Command stop   -Nodes $CppNodes }
    "cpp-node-status" { & (Join-Path $ScriptDir "cpp_nodes.ps1") -Command status }
    "cpp-node-list"   { & (Join-Path $ScriptDir "cpp_nodes.ps1") -Command list   }
    "dev-start" {
        Write-Host "=== Starting Go services ===" -ForegroundColor Cyan
        & (Join-Path $ScriptDir "go_services.ps1") -Command start -Services $GoServices -Counts $GoCounts -PortStride $GoPortStride -NoTier:$NoTier -TierReadySeconds $TierReadySeconds -LocalMySQL:$LocalMySQL
        Write-Host "`n=== Starting C++ nodes ==="  -ForegroundColor Cyan
        & (Join-Path $ScriptDir "cpp_nodes.ps1") -Command start -Nodes $CppNodes -GateCount $GateCount -SceneCount $SceneCount -BattleCount $BattleCount -NodeIp $NodeIp
    }
    "dev-start-exe" {
        Write-Host "=== Starting Go services (exe) ===" -ForegroundColor Cyan
        & (Join-Path $ScriptDir "go_services.ps1") -Command start-exe -Services $GoServices -Counts $GoCounts -PortStride $GoPortStride -NoTier:$NoTier -TierReadySeconds $TierReadySeconds -LocalMySQL:$LocalMySQL
        Write-Host "`n=== Starting C++ nodes ==="  -ForegroundColor Cyan
        & (Join-Path $ScriptDir "cpp_nodes.ps1") -Command start -Nodes $CppNodes -GateCount $GateCount -SceneCount $SceneCount -BattleCount $BattleCount -NodeIp $NodeIp
    }
    "dev-start-zones" {
        # Multi-zone local stress launch. Each zone gets its own go services
        # (zone-prefixed instance keys + derived yaml with ZoneId/port rewritten)
        # and its own gate/scene processes (ZONE_ID env var override).
        # Shared infra (etcd/Redis/Kafka/MySQL) is reused; all zones share the region's player stores
        # (player_store_<id>_db from go/login Placement, created by sql-boot-catalog-local; zone databases are retired).
        $zoneList = if ($Zones.Count -gt 0) { $Zones } else { @(1, 2) }
        Write-Host "=== Multi-zone launch: zones [$($zoneList -join ',')] ===" -ForegroundColor Cyan
        # 各区分几次调用两个启动脚本:共用一个启动标识,上一轮的日志就挪进同一个归档目录(lib/previous_run_log_archive.ps1)。
        # 已经继承到标识就沿用;结束时还原,免得留在交互式会话里被之后的单独启动沿用。
        $inheritedLogArchiveStamp = $env:MMORPG_LOG_ARCHIVE_STAMP
        if ([string]::IsNullOrWhiteSpace($inheritedLogArchiveStamp)) { $env:MMORPG_LOG_ARCHIVE_STAMP = Get-Date -Format 'yyyyMMdd-HHmmss-fff' }
        try {
            foreach ($z in $zoneList) {
                Write-Host "`n>>> Zone ${z}: starting Go services (exe) ..." -ForegroundColor Cyan
                & (Join-Path $ScriptDir "go_services.ps1") -Command start-exe -Services $GoServices -Counts $GoCounts -PortStride $GoPortStride -NoTier:$NoTier -TierReadySeconds $TierReadySeconds -Zone $z -ZonePortShift $ZonePortShift -LocalMySQL:$LocalMySQL
                Write-Host "`n>>> Zone ${z}: starting C++ nodes ..." -ForegroundColor Cyan
                # battle 是全局池(非 zone-scoped;gate 不连 battle,match 按 etcd 发现它,客户端按分配下发的地址直连,turn-based §22 D66),
                # 只在第一个 zone 起 $BattleCount 份,其余 zone 传 0 避免重复起。
                $zoneBattleCount = if ($z -eq $zoneList[0]) { $BattleCount } else { 0 }
                & (Join-Path $ScriptDir "cpp_nodes.ps1") -Command start -Nodes $CppNodes -GateCount $GateCount -SceneCount $SceneCount -BattleCount $zoneBattleCount -Zone $z -NodeIp $NodeIp
            }
        } finally {
            $env:MMORPG_LOG_ARCHIVE_STAMP = $inheritedLogArchiveStamp
        }
        Write-Host "`nAll zones launched. Use 'dev status' to inspect." -ForegroundColor Green
    }
    "dev-stop" {
        # 先停 C++ 节点、再停 Go 服务:scene 停机时逐个玩家退出存盘,存盘直接提交给 go/db;Go 服务先停的话,
        # 这最后一次存盘提交不出去(docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md §7.9)。
        # tools/scripts/tests/cpp_nodes_graceful_stop.tests.ps1 钉住这个顺序。
        Write-Host "=== Stopping C++ nodes ===" -ForegroundColor Cyan
        & (Join-Path $ScriptDir "cpp_nodes.ps1") -Command stop -Nodes $CppNodes
        Write-Host "`n=== Stopping Go services ===" -ForegroundColor Cyan
        & (Join-Path $ScriptDir "go_services.ps1") -Command stop -Services $GoServices
    }
    "dev-status" {
        Write-Host "=== C++ nodes ==="  -ForegroundColor Cyan
        & (Join-Path $ScriptDir "cpp_nodes.ps1") -Command status
        Write-Host "`n=== Go services ===" -ForegroundColor Cyan
        & (Join-Path $ScriptDir "go_services.ps1") -Command status
    }
    "merge-zone" {
        Invoke-MergeZoneGo -MergeCommand "merge-zone"
    }
    "merge-zone-unmerge" {
        Invoke-MergeZoneGo -MergeCommand "merge-zone-unmerge"
    }
    "merge-zone-audit" {
        Invoke-MergeZoneGo -MergeCommand "merge-zone-audit"
    }
    "db-move" {
        Invoke-DbMoveGo
    }
    "kafka-offset-reset" {
        # Wraps kafka_offset_reset.ps1:仍在用 Kafka 的消费组的通用位点重置工具。
        # 必须 hashtable splatting:数组 splatting 按位置绑定,"-Topic" 后面的 topic 名会撞上 [int]$Partitions 直接类型转换失败。
        # 字符串非空才放,switch 只在被指定时放,数值只在偏离缺省时放。
        $kArgs = @{
            BootstrapServer = $KafkaBootstrapServer
            Topic           = $KafkaTopic
        }
        if ($KafkaGroup -ne "")               { $kArgs.Group = $KafkaGroup }
        if ($KafkaToDatetime -ne "")          { $kArgs.ToDatetime = $KafkaToDatetime }
        if ($KafkaToEarliest)                 { $kArgs.ToEarliest = $true }
        if ($KafkaToLatest)                   { $kArgs.ToLatest = $true }
        if ($KafkaDeleteAndRecreate)          { $kArgs.DeleteAndRecreateTopic = $true }
        if ($KafkaPartitions -gt 0)           { $kArgs.Partitions = $KafkaPartitions }
        if ($KafkaReplicationFactor -gt 0)    { $kArgs.ReplicationFactor = $KafkaReplicationFactor }
        if ($KafkaBin -ne "")                 { $kArgs.KafkaBin = $KafkaBin }
        if ($KafkaApply)                      { $kArgs.Apply = $true }
        # 被调脚本三种模式的成功路径都以 exit 0 结束、失败一律 throw;以 exit 结束时只设 $LASTEXITCODE、不抛,先清零再判,失败不得当成成功。
        $global:LASTEXITCODE = 0
        & (Join-Path $ScriptDir "kafka_offset_reset.ps1") @kArgs
        if ($LASTEXITCODE -ne 0) { throw "kafka_offset_reset.ps1 failed (exit code $LASTEXITCODE)" }
    }
    "dev-robot-zones" {
        # Per-zone parallel robot launch. Builds robot once, then for each
        # requested zone derives a yaml at run/etc/robot/robot.z<N>.yaml with
        # zone_id rewritten and account_fmt prefixed by 'z<N>_' to avoid
        # account-name collisions across zones. Each robot is launched in its
        # own console window so stress output stays separable.
        $zoneList = if ($Zones.Count -gt 0) { $Zones } else { @(1, 2) }
        $robotDir = Join-Path $RepoRoot "robot"
        $robotExe = Join-Path $robotDir "robot.exe"
        $baseYaml = Join-Path $robotDir "etc\robot.yaml"
        if (-not (Test-Path $baseYaml)) { throw "Base robot yaml not found: $baseYaml" }

        Write-Host "=== Building robot ===" -ForegroundColor Cyan
        Push-Location $robotDir
        try {
            go build -o robot.exe .
            if ($LASTEXITCODE -ne 0) { throw "robot build failed" }
        } finally { Pop-Location }

        $derivedDir = Join-Path $RepoRoot "run\etc\robot"
        if (-not (Test-Path $derivedDir)) { New-Item -ItemType Directory -Path $derivedDir -Force | Out-Null }

        $baseContent = Get-Content $baseYaml -Raw
        $zoneRegex    = [regex]::new('(?m)^(?<lead>zone_id:\s*)\d+\s*(?<tail>(#.*)?)$')
        $accountRegex = [regex]::new('(?m)^(?<lead>account_fmt:\s*")(?<fmt>[^"\r\n]+)(?<tail>".*)$')

        foreach ($z in $zoneList) {
            $content = $baseContent
            if ($zoneRegex.IsMatch($content)) {
                $content = $zoneRegex.Replace(
                    $content,
                    { param($m) "$($m.Groups['lead'].Value)$z $($m.Groups['tail'].Value)".TrimEnd() },
                    1
                )
            } else {
                Write-Warning "No 'zone_id:' line found in $baseYaml; zone $z derived yaml may not target the right zone."
            }
            if ($accountRegex.IsMatch($content)) {
                $content = $accountRegex.Replace(
                    $content,
                    { param($m) "$($m.Groups['lead'].Value)z${z}_$($m.Groups['fmt'].Value)$($m.Groups['tail'].Value)" },
                    1
                )
            }
            $derivedYaml = Join-Path $derivedDir "robot.z${z}.yaml"
            Set-Content -Path $derivedYaml -Value $content -Encoding UTF8 -NoNewline
            Write-Host "[zone $z] cfg -> $derivedYaml" -ForegroundColor DarkGray

            # Launch in a new console window so each zone's stress output is
            # visible side-by-side. -WindowStyle Normal so it actually pops up.
            $title = "robot-z$z"
            Start-Process -FilePath "cmd.exe" `
                -ArgumentList @("/k", "title $title && `"$robotExe`" -c `"$derivedYaml`"") `
                -WorkingDirectory $robotDir `
                -WindowStyle Normal | Out-Null
            Write-Host "[zone $z] robot launched (window title: $title)" -ForegroundColor Green
        }
    }
    "tables-reload-local" {
        # 本机改表即时热更(设计 §7):把刚导出的 generated/tables 拷成 bundles/<content_digest>/ 并原子改写 POINTER.json,
        # 无需 etcd 或对象存储,本机开启了 MMORPG_TABLE_BUNDLE_ROOT 的 C++/Go 节点将在 2 秒内切换。
        $srcDir = if ([System.IO.Path]::IsPathRooted($TableSource)) { $TableSource } else { Join-Path $RepoRoot $TableSource }
        $manifestPath = Join-Path $srcDir "manifest.json"
        if (-not (Test-Path $manifestPath)) {
            throw "tables-reload-local: manifest.json not found at $manifestPath (export tables first)."
        }
        $manifest = Get-Content -LiteralPath $manifestPath -Raw -Encoding UTF8 | ConvertFrom-Json
        if ([int]$manifest.schema_version -lt 2 -or [string]::IsNullOrWhiteSpace($manifest.schema_digest) -or [string]::IsNullOrWhiteSpace($manifest.content_digest)) {
            throw "tables-reload-local: manifest.json must be schema_version >= 2 with schema_digest and content_digest."
        }
        $bundleRoot = if (-not [string]::IsNullOrWhiteSpace($TableBundleRoot)) {
            $TableBundleRoot
        } elseif (-not [string]::IsNullOrWhiteSpace($env:MMORPG_TABLE_BUNDLE_ROOT)) {
            $env:MMORPG_TABLE_BUNDLE_ROOT
        } else {
            Join-Path $RepoRoot "run\table_bundles"
        }
        $bundlesDir = Join-Path $bundleRoot "bundles"
        New-Item -ItemType Directory -Path $bundlesDir -Force | Out-Null
        $targetDir = Join-Path $bundlesDir $manifest.content_digest
        if (-not (Test-Path $targetDir)) {
            $stageDir = Join-Path $bundlesDir (".stage-$PID-" + [guid]::NewGuid().ToString('N').Substring(0, 8))
            New-Item -ItemType Directory -Path $stageDir -Force | Out-Null
            try {
                Copy-Item -Path (Join-Path $srcDir "*") -Destination $stageDir -Recurse -Force
                Move-Item -Path $stageDir -Destination $targetDir -Force
            } catch {
                if (Test-Path $stageDir) { Remove-Item -LiteralPath $stageDir -Recurse -Force -ErrorAction SilentlyContinue }
                throw
            }
        }
        $nowMs = [DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds()
        $pointerPath = Join-Path $bundleRoot "POINTER.json"
        $lines = [ordered]@{}
        if (Test-Path $pointerPath) {
            try {
                $existingDoc = Get-Content -LiteralPath $pointerPath -Raw -Encoding UTF8 | ConvertFrom-Json
                if ($null -ne $existingDoc.lines) {
                    foreach ($prop in $existingDoc.lines.PSObject.Properties) { $lines[$prop.Name] = $prop.Value }
                }
            } catch {
                Write-Warning "Existing POINTER.json could not be parsed; replacing with fresh document."
            }
        }
        $lines[[string]$manifest.schema_digest] = [ordered]@{
            next = [ordered]@{
                content_digest = [string]$manifest.content_digest
                version        = [uint64]$manifest.version
                immediate      = $true
            }
            updated_at_ms = $nowMs
            updated_by    = "local-dev"
            reason        = "tables-reload-local"
        }
        $doc = [ordered]@{
            track = "stable"
            lines = $lines
        }
        $json = ConvertTo-Json -InputObject $doc -Depth 8
        $tmpPointer = Join-Path $bundleRoot (".POINTER.json.tmp.$PID")
        [System.IO.File]::WriteAllText($tmpPointer, $json, [System.Text.UTF8Encoding]::new($false))
        Move-Item -LiteralPath $tmpPointer -Destination $pointerPath -Force
        Write-Host "[tables-reload-local] published schema_digest=$($manifest.schema_digest) content_digest=$($manifest.content_digest.Substring(0, 12)) version=$($manifest.version) root=$bundleRoot" -ForegroundColor Green
    }
    "table-bundle" {
        $toolDir = Join-Path $RepoRoot "go\table_sync"
        if (-not (Test-Path $toolDir)) { throw "go/table_sync directory not found: $toolDir" }
        Push-Location $toolDir
        try {
            $global:LASTEXITCODE = 0
            & go run ./cmd/table-bundle @TableBundleArgs
            if ($LASTEXITCODE -ne 0) { throw "table-bundle exited with code $LASTEXITCODE" }
        } finally { Pop-Location }
    }
    "git-stats" { Invoke-GitStats }
    default { throw "Unsupported command: $Command" }
}
