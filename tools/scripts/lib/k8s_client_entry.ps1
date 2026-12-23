#requires -Version 7
<#
.SYNOPSIS
	集群外客户端入口(D76–D93)的部署生成器库:gate StatefulSet + 每序号 Service、battle Fleet /
	hostPort Deployment、gateway Ingress、preflight 与 Fleet 就绪等待。

.DESCRIPTION
	由 tools/scripts/k8s_deploy.ps1 dot-source(接入由对齐包完成),契约测试
	tools/scripts/tests/k8s_client_entry_contract.tests.ps1 直接 dot-source 本文件。
	设计与模式矩阵见 docs/design/k8s-client-entry.md(ingress_final D80 / D81 / D86–D91)。

	约定:
	  1. **不读任何脚本级变量**。k8s_deploy.ps1 的 $NodeImage / 日志 sidecar
	     等一律经参数传入(公共容器参数先用 New-ClientEntryPodCommon 打包),本文件可以单独 dot-source 测试。
	  2. 生成函数是纯函数:只拼 YAML 字符串,不调 kubectl、不写文件、不打日志;返回值一律是 LF 换行(本文件按
	     .gitattributes 以 CRLF 检出,here-string 会带 CR,返回前经 ConvertTo-ClientEntryLf 统一)。YAML 一律用**空格**缩进
	     (不依赖 Invoke-KubectlWithInputFile 的制表符换算),列位置与 New-NodeDeploymentYaml(换算后)
	     和 New-SceneFleetYaml 一致:apps/v1 的 pod spec 键在第 6 列、列表项第 8 列;Fleet 的在第 10 / 12 列。
	  3. **kubectl 调用约定**:凡是碰集群的函数都把 -KubeContext / -KubeConfig 声明为**必填**
	     ([Parameter(Mandatory)][AllowEmptyString()]):每个调用点都必须显式写出这两个参数(可以是空串,语义同
	     k8s_deploy.ps1 的 Build-KubectlBaseArgs:非空才追加 --context / --kubeconfig),漏传一处就不会悄悄
	     落到本机默认 current-context(属于别的项目,2b §5 要求 fail-closed 指定集群)。支持 -DryRun。
	     测试可以定义同名 function kubectl 覆盖可执行文件(PowerShell 解析顺序:函数优先)。
	  4. D92:新生成器只用 CLIENT_ENDPOINT_* / HOST_IP / POD_NAME,绝不复用 D92 列出的两个集群内身份 env。
	     C++ 的 TryResolveNodePortFromEnv 以 RPC_PORT 优先,新模板只写 RPC_PORT,行为与旧模板一致。
	  5. 跨语言 / 跨脚本字符串契约集中在 Get-ClientEntryContract(含 CLIENT_ENDPOINT_* env 名与 SOURCE 取值、gate 生成器
	     内部 env 名),本文件与 k8s_deploy.ps1 只引用、不另写字面量;改名必须与 C++ 常量同改。
	  6. **不设 StrictMode**:dot-source 时顶层 Set-StrictMode 会改掉调用方作用域的严格模式(同 artifacts_lib.ps1)。
	     本库代码不依赖宽松语义:kubectl JSON 里可能缺席的字段、调用方传入的 zone 记录一律经 Get-ClientEntryMember 读取。
	  7. **K8s 枚举取值区分大小写**:PowerShell 的 ValidateSet / -in / -eq 都不分大小写、也不改写取值,
	     写进 YAML 的枚举(Service type、externalTrafficPolicy、imagePullPolicy)先经
	     ConvertTo-ClientEntryCanonicalName 规范成标准写法。
	  8. **模式参数不粘滞**:-ClientEntryMode / -BattleOrchestrator 漏传就落回默认值 podip / deployment。
	     删除"另一种形态"时,凡是会踢人的条目(KicksPlayers)在集群里确实存在、调用方又没给
	     -AllowDisruptiveSwitch,Remove-ClientEntryObsoleteResources 一律 throw、一个都不删(AGENTS §11.3 fail-closed)。

	导出函数(参数均为显式传参;[] 内为可选参数与默认值):

	  契约与工具
	    Get-ClientEntryContract                     → 跨语言常量表(ordered hashtable)
	    ConvertTo-ClientEntryCanonicalName -Value -Allowed                                → 标准大小写写法 | $null
	    Get-ClientEntryKubectlBaseArgs  -KubeContext -KubeConfig                          → string[]
	    Invoke-ClientEntryKubectl       -KubectlArgs -KubeContext -KubeConfig [-AllowFailure] [-CaptureOutput]
	                                    → CaptureOutput 时返回 { ExitCode; Stdout; Stderr }
	    ConvertTo-ClientEntryPodAnnotationBlock -Annotations -KeyIndent                    → Pod 模板 annotations 段 | 空串
	                                    (k8s_deploy.ps1 的 New-NodeDeploymentYaml / New-SceneFleetYaml 也用它)

	  规则与计划(纯函数)
	    Resolve-GateClientEndpointPlan  -ServiceType NodePort|LoadBalancer -Replicas -ServicePort
	                                    [-NodePortBase 0] [-ClientHostTemplate ''] [-ClientPublicHost ''] [-ZoneName '']
	    Get-GateClientEndpointShellPrefix                                                 → POSIX sh 片段
	    Test-GateEntryServiceWanted     -ClientEntryMode -GateReplicas                    → bool(D90)
	    Get-ClientEntryRequireClientEndpoint -ClientEntryMode                             → 'true' | 'false'
	    Resolve-ClientEntryConnectionAdmissionEnv [-Entries @()]                          → { Gate; Battle }(两张 [ordered] 表)
	                                    (k8s_deploy.ps1 -ConnectionAdmissionEnv 的「名字=值」;名单见契约 *ConnectionAdmissionEnvNames)
	    Resolve-BattleFleetHealth       -InitialDelaySeconds -PeriodSeconds -FailureThreshold
	                                    → { InitialDelaySeconds; PeriodSeconds; FailureThreshold; Raised;
	                                        RequestedInitialDelaySeconds; StartupWorstSeconds }
	    ConvertFrom-LoginAuthProvidersYaml -LoginYaml                                     → { Present; Providers; Errors }
	    Get-LoginAuthProviderDrift      -Live -OAuthSecretPresent [-WeChatAppId ''] [-WeChatEndpoint '']
	                                    [-WeChatAllowOpenId $false] [-QQAppId ''] [-QQEndpoint ''] [-QQAllowOpenId $false]
	                                    [-WeChatMiniGameAppId ''] [-WeChatMiniGameEndpoint ''] [-WeChatMiniGameAllowOpenId $false]
	                                    [-DouyinMiniGameAppId ''] [-DouyinMiniGameEndpoint ''] [-DouyinMiniGameAllowOpenId $false]
	                                    [-AppleClientId ''] [-AppleEndpoint ''] [-GoogleClientId ''] [-GoogleEndpoint '']
	                                    [-AppleTeamId ''] [-AppleKeyId '']
	                                    [-PassportIssuer ''] [-PassportClientId ''] [-PassportEndpoint ''] [-PassportAdminClientId '']
	                                    → { Drifts = string[]; KeepArgs }(login 第三方登录防误关闸,见第 9 节)
	    ConvertFrom-LoginPasswordAuthYaml -LoginYaml                                      → { Present; Enabled; Errors }
	    Get-LoginPasswordAuthDrift      -Live -Enabled                                    → { Drifts = string[]; KeepArgs }
	                                    (login 口令登录防误关闸,见第 10 节)
	    ConvertFrom-LoginAntiAddictionYaml -LoginYaml                                     → { Present; Enabled; AppId; BizId; Errors }
	    Get-LoginAntiAddictionDrift     -Live [-AppId ''] [-BizId '']                     → { Drifts = string[]; KeepArgs }
	                                    (login 实名与防沉迷防误关闸,见第 11 节)

	  生成器(纯函数,返回 YAML 字符串)
	    New-ClientEntryPodCommon        -Image -ImagePullPolicy -LogVolumeSizeLimit
	                                    [-LogPrunerCommand ''] [-GrpcServerMaxPollers 0(已退役,取值被忽略)]
	                                    [-SidecarContainerYaml ''] [-SidecarVolumeYaml ''] [-SidecarConfigHash '']
	                                    [-PodAnnotations $null] [-OpenFileLimitMode ''(B0-4 豁免开关,留空不写)]
	                                    [-ConnectionAdmissionEnv $null(连接准入覆盖变量,按角色的一组,留空不写)]
	                                    [-ResourceRequests $null(主容器 resources.requests,@{ Cpu; Memory },留空不写)]
	                                    [-SecretEnv @()(经 Secret 注入的附加 env,每项 @{ Name; SecretName; SecretKey })]
	    New-GateStatefulSetYaml         -PodCommon -Plan -RpcPort -StartCommand -ConfigMapName -GateRouterMode -InternalAuthPublicKeys
	                                    [-TerminationGracePeriodSeconds 30]
	    New-GateOrdinalServicesYaml     -Plan [-ExternalTrafficPolicy Local]              → gate-<i> 用 --- 连接
	    New-GateHeadlessServiceYaml     -ServicePort
	    New-GatePdbYaml
	    New-BattleFleetYaml             -PodCommon -Replicas -RpcPort -StartCommand -ConfigMapName
	                                    -ClientEntryMode -Health -BuildLabel [-ClientPublicHost '']
	                                    [-TerminationGracePeriodSeconds 30]
	    New-BattleHostPortDeploymentYaml -PodCommon -Replicas -RpcPort -StartCommand -ConfigMapName
	                                    [-ClientPublicHost ''] [-TerminationGracePeriodSeconds 30]
	    New-GatewayIngressYaml          -IngressHost [-ZoneName ''] [-IngressClassName nginx] [-TlsSecret '']
	                                    [-ServiceName gateway] [-ServicePort 8081]         → 只路由 /api(Prefix)
	    New-GatewayRateLimitYaml        -TrustedProxies [-Indent '  '] [-Settings $null]  → 挂在 gate: 下的片段
	    New-LoginDevPasswordAuthYaml                                                      → login.yaml 顶层片段

	  preflight
	    Test-ClientEntryPreflight       -ClientEntryMode -GateServiceType [-Zones @()] [-GateClientHostTemplate '']
	                                    [-ClientPublicHost ''] [-GateExternalTrafficPolicy Local]
	                                    [-DeploysBattle $false] [-BattleOrchestrator deployment]
	                                    [-AgonesFleetCrdPresent $null] [-DeploysGateway $false]
	                                    [-GatewayIngressHost ''] [-GatewayIngressTlsSecret '']
	                                    [-GatewayTrustedProxies ''] [-LoginDevPasswordAuth $false]
	                                    [-ReleaseProfile dev]
	                                    → { Errors = string[]; Warnings = string[] }
	                                    -Zones 每项:{ Name; GateReplicas; GateNodePortBase; GateNodePortBaseExplicit }
	    Assert-ClientEntryPreflightResult -Result                                        → Write-Warning + throw
	    Test-AgonesFleetCrdPresent      -KubeContext -KubeConfig                          → bool
	                                    (get --raw /apis/agones.dev/v1:NotFound = 未装;其余 kubectl 失败 throw)

	  集群操作(-KubeContext / -KubeConfig 必填,可为空串;均支持 -DryRun)
	    Wait-ForFleetReady              -Namespace -FleetName -ExpectedReplicas -KubeContext -KubeConfig
	                                    [-TimeoutSeconds 300] [-PollIntervalSeconds 5]
	                                    → 判据见 Measure-FleetRolloutReadiness(只认当前模板的 GameServerSet)
	    Wait-ForGateStatefulSetReady    -Namespace -ExpectedReplicas -KubeContext -KubeConfig [-StatefulSetName gate]
	                                    [-TimeoutSeconds 300] [-PollIntervalSeconds 5]    → 替代 Wait-ForStatefulSetReady
	                                    (后者走 rollout status,对 OnDelete 的 StatefulSet 直接报错)
	    Get-GateObsoleteResources       -ClientEntryMode -GateReplicas                    → 待删资源清单(纯函数)
	    Get-BattleObsoleteResources     -BattleOrchestrator                               → 待删资源清单(纯函数)
	    Find-ClientEntryObsoleteResources -Namespace -Resources -KubeContext -KubeConfig [-AgonesFleetCrdPresent $null]
	                                    [-KicksPlayersOnly]                               → 只探测不删:{ Present; Refusals }
	    Remove-ClientEntryObsoleteResources -Namespace -Resources -KubeContext -KubeConfig [-AllowDisruptiveSwitch]
	                                    → 会踢人的条目存在且未确认时 throw(一个都不删)
	    Remove-StaleGateOrdinalServices -Namespace -Replicas -KubeContext -KubeConfig
	    Get-LoginAuthProviderLiveState  -Namespace -KubeContext -KubeConfig               → { ConfigMapPresent; Live; OAuthSecretPresent }
	                                    (只读,不支持 -DryRun:调用方在 DryRun 下不调用;kubectl 失败 throw)
	    Get-LoginPasswordAuthLiveState  -Namespace -KubeContext -KubeConfig               → { ConfigMapPresent; Live }
	                                    (同上:只读、不支持 -DryRun、kubectl 失败 throw;读同一份 login ConfigMap 的 PasswordAuth 段)
	    Get-LoginAntiAddictionLiveState -Namespace -KubeContext -KubeConfig               → { ConfigMapPresent; Live }
	                                    (同上;读同一份 login ConfigMap 的 AntiAddiction 段)

	  内部辅助(接入方不要直接依赖,签名可能调整):ConvertFrom-ClientEntryYamlScalar、ConvertTo-ClientEntryLf、ConvertTo-ClientEntryYamlString、Add-ClientEntryIndent、
	    Get-ClientEntryMember、Test-ClientEntryHostName、ConvertTo-ClientEntryCidrList、Get-ClientEntryInvalidCidrs、Test-ClientEntryConnectionAdmissionValue、Get-ClientEntryResourcesYaml、
	    Get-ClientEntryEnvYaml、Get-ClientEntryNodeBaseEnv、Get-ClientEntryStartScript、Get-ClientEntryVolumeMountYaml、
	    Get-ClientEntryPodVolumeYaml、Get-ClientEntrySidecarBlocks、Get-ClientEntryPodAnnotationBlock、Measure-FleetRolloutReadiness(纯函数,契约测试可直测)、
	    ConvertTo-ClientEntryUtcTime、Get-ClientEntryStringMapText、New-ClientEntryObsoleteItem、
	    Get-ClientEntryObsoleteTarget、Wait-ForClientEntryCondition。

	  调用顺序(接入参考):Apply-OpsProfileDefaults 之后、任何集群写操作之前跑 preflight(GateServiceType
	  可能已被 OpsProfile 改写);先删另一种形态(Remove-ClientEntryObsoleteResources,k8s_deploy.ps1 暴露同名
	  -AllowDisruptiveSwitch 透传),再按 RBAC → ConfigMap → headless → StatefulSet / Fleet → 每序号 Service → PDB
	  的顺序 apply。
	  契约测试检查 D92 时要按整词匹配两个身份 env 名:GATE_NODE_PORT_BASE 是合法的生成器内部 env,会被子串匹配误伤。

	gateway Ingress 的归属(2c §2 决定):Ingress 与 gateway Deployment 同处 —— 由 zone-up(Apply-Zone 里的
	Apply-JavaSvcManifests,zone namespace)生成;只在本次确实部署 Java 服务时生成。infra-up 不部署 gateway,
	在 infra-up 上传 -GatewayIngressHost 只会得到"被忽略"警告。Ingress 只路由玩家面 /api,
	/admin 与 /actuator 永不出集群(见 New-GatewayIngressYaml)。
#>

# ─────────────────────────────────────────────────────────────────
# 0. 跨语言契约与小工具
# ─────────────────────────────────────────────────────────────────

<#
.SYNOPSIS
	跨语言 / 跨脚本的字符串契约。改任何一项都必须同改右侧注释里的对端。
#>
function Get-ClientEntryContract {
	return [ordered]@{
		# battle main.cpp kAgonesDrainLabelKey;运维手动 `kubectl label gs` 用同一个键(D83)。
		DrainLabelKey              = 'mmorpg.io/drain'
		# agones_client_endpoint_source.h agones::kClientPortName(D81)。
		AgonesClientPortName       = 'client'
		# 每序号 Service 的标签(ingress_final §3「标签与注解」)。
		GateOrdinalLabelKey        = 'mmorpg.io/gate-ordinal'
		GateHeadlessServiceName    = 'gate-headless'
		GatePdbName                = 'gate'
		# podip 单副本入口(D90);k8s_deploy.ps1 Apply-Zone 里的 $gateServiceName。
		GateEntryServiceName       = 'gate-entry'
		# k8s_deploy.ps1 New-AgonesSdkRbacYaml 建的 ServiceAccount。
		AgonesSdkServiceAccount    = 'agones-sdk'
		AgonesApiGroup             = 'agones.dev'
		AgonesApiVersion           = 'v1'
		# 发现文档 /apis/agones.dev/v1 里 Fleet 的资源名(复数、不带组)。
		AgonesFleetPlural          = 'fleets'
		AgonesFleetResource        = 'fleets.agones.dev'
		AgonesGameServerSetResource = 'gameserversets.agones.dev'
		# Agones 写在 GameServerSet / GameServer 上的所属 Fleet 标签(agonesv1.FleetNameLabel)。
		AgonesFleetNameLabelKey    = 'agones.dev/fleet'
		ExternalDnsHostnameKey     = 'external-dns.alpha.kubernetes.io/hostname'
		# gateway 玩家面接口全在 /api 下(java/gateway_node controller 的 @RequestMapping("/api"));
		# /admin/**(管理面)与 /actuator/**(探针)只在集群内访问,Ingress 不路由(D91)。
		GatewayIngressPathPrefix   = '/api'
		# K8s 默认 service-node-port-range 与推荐的静态子段(D88)。
		NodePortMin                = 30000
		NodePortMax                = 32767
		RecommendedNodePortMax     = 30085
		# node_allocator.cpp kGrpcPortOffset:非 gate 节点 gRPC 端口 = TCP 端口 + 30000。
		GrpcPortOffset             = 30000
		# go/login/etc/login.yaml DevPasswordAuth 段(2b §7)。
		LoginDevPasswordSecretEnv  = 'LOGIN_DEV_PASSWORD_SHARED_SECRET'
		LoginDevPasswordPrefixes   = @('robot_', 'dev_')
		# login 第三方登录防误关闸(Get-LoginAuthProviderLiveState)读线上现状用的三个名字:login 的 ConfigMap 与其中的配置键
		# (k8s_deploy.ps1 $script:GoSvcInfo.login 的 ConfigMap / ConfigFile)、微信 AppSecret 的 Secret(k8s_deploy.ps1
		# $script:LoginOAuthSecretName)。与 k8s_deploy.ps1 那两处的逐字相等由
		# k8s_login_auth_provider_guard.tests.ps1 钉住。
		LoginConfigMapName         = 'go-svc-login-config'
		LoginConfigMapKey          = 'login.yaml'
		LoginOAuthSecretName       = 'login-oauth'
		# C++ client_endpoint.h kEnvSource / kEnvHost / kEnvPort / kEnvRequired(D79)。
		ClientEndpointSourceEnv    = 'CLIENT_ENDPOINT_SOURCE'
		ClientEndpointHostEnv      = 'CLIENT_ENDPOINT_HOST'
		ClientEndpointPortEnv      = 'CLIENT_ENDPOINT_PORT'
		ClientEndpointRequiredEnv  = 'CLIENT_ENDPOINT_REQUIRED'
		# CLIENT_ENDPOINT_SOURCE 的取值:C++ client_endpoint.cpp 的来源名表(kNone / kStatic / kAgones)。
		# k8s_deploy.ps1 Get-BattleEntryDrift 读集群现状时按同一组取值判 external(agones / static)与 podip(none / 缺省)。
		ClientEndpointSourceAgones = 'agones'
		ClientEndpointSourceStatic = 'static'
		ClientEndpointSourceNone   = 'none'
		# 小游戏客户端(微信 / 抖音)的 WebSocket 入口(docs/design/minigame-websocket-gate.md W7、W8)。
		# C++ client_endpoint.h kEnvWsBaseUrl:gate / battle 据它自报 NodeInfo.client_ws_url = <基地址>/<PodIP>/<端口>。
		ClientWsBaseUrlEnv         = 'CLIENT_WS_BASE_URL'
		# 边缘 nginx 的对象名与路径前缀:基地址 = wss://<边缘域名><WsEdgePathPrefix>,边缘按 <前缀>/<PodIP>/<端口> 转发。
		WsEdgeName                 = 'ws-edge'
		WsEdgeConfigMapName        = 'ws-edge-config'
		WsEdgeNetworkPolicyName    = 'ws-edge-egress'
		WsEdgePathPrefix           = '/ws'
		WsEdgeConfigHashAnnotation = 'mmorpg.io/ws-edge-config-hash'
		# 边缘按来源限速(New-WsEdgeYaml -SourceRatePerSecond)的桶深 = 速率 × 这个秒数。取 gate / battle 的握手期限
		# (cpp client_liveness.h 的 handshakeTimeout),与 gate 的按来源限速同一口径(GATE_SOURCE_BURST 不设时取速率 × 握手期限)。
		WsEdgeSourceBurstSeconds   = 10
		# battle hostPort 形态没给 -ClientPublicHost 时 CLIENT_ENDPOINT_HOST 的值:交给 kubelet 做依赖展开的 $(HOST_IP)。
		# Get-BattleEntryDrift 把它当作"没有主机覆盖"。
		BattleHostPortDefaultClientHost = '$(HOST_IP)'
		# gate 生成器内部 env(C++ 不读,只给启动 shell 前缀算地址)。Get-GateClientEndpointShellPrefix 的 shell 片段
		# 按字面量引用这些名字,渲染时逐个自检(改名漏改片段即 throw);k8s_deploy.ps1 Get-GateAddressDrift 读集群里
		# StatefulSet 模板的这几项比对地址来源。
		GateClientHostTemplateEnv  = 'GATE_CLIENT_HOST_TEMPLATE'
		GateClientPublicHostEnv    = 'CLIENT_PUBLIC_HOST'
		GateClientPortModeEnv      = 'GATE_CLIENT_PORT_MODE'
		GateNodePortBaseEnv        = 'GATE_NODE_PORT_BASE'
		GateClientPortEnv          = 'GATE_CLIENT_PORT'
		# GATE_CLIENT_PORT_MODE 的取值(Resolve-GateClientEndpointPlan 的 PortMode):nodeport = 基址 + 序号;service = Service 端口。
		GateClientPortModeNodePort = 'nodeport'
		GateClientPortModeService  = 'service'
		# B0-4 运维豁免开关:C++ open_file_limit.h kModeEnv 与 ParseMode 认的取值(只认小写;其余值进程按 enforce 处理)。
		# k8s_deploy.ps1 -NodeOpenFileLimitMode 经 PodCommon.OpenFileLimitMode 写进本库三个 C++ 生成器(Get-ClientEntryNodeBaseEnv),
		# 该脚本自己的两个模板(New-CppOpenFileLimitModeEnvLines)也取这里的 env 名。
		NodeOpenFileLimitModeEnv   = 'NODE_OPEN_FILE_LIMIT_MODE'
		NodeOpenFileLimitModes     = @('enforce', 'warn')
		# 客户端面连接准入的覆盖变量(gate 大厅连接与 battle 直连;docs/ops/gate-kernel-tuning-runbook.md §3.2、§3.3)。
		# k8s_deploy.ps1 -ConnectionAdmissionEnv 只收这两组名字(Resolve-ClientEntryConnectionAdmissionEnv):GATE_* 只写 gate,BATTLE_* 只写 battle,
		# 本库三个生成器经 PodCommon.ConnectionAdmissionEnv 写,该脚本自己的 New-NodeDeploymentYaml 按同一份结果写。名字与 C++ 一致
		# (gate connection_admission.h、battle battle_connection_admission.h 的 k*Env,契约测试逐个核对);数组顺序就是渲染顺序。
		GateConnectionAdmissionEnvNames   = @('GATE_ACCEPT_RATE_PER_SECOND', 'GATE_ACCEPT_BURST', 'GATE_PREAUTH_BUDGET',
			'GATE_PREAUTH_EARLY_DROP_START', 'GATE_PREAUTH_EVICTABLE_AGE_MS', 'GATE_SOURCE_RATE_PER_SECOND', 'GATE_SOURCE_BURST')
		BattleConnectionAdmissionEnvNames = @('BATTLE_ACCEPT_RATE_PER_SECOND', 'BATTLE_ACCEPT_BURST', 'BATTLE_PREAUTH_BUDGET',
			'BATTLE_PREAUTH_EARLY_DROP_START', 'BATTLE_PREAUTH_EVICTABLE_AGE_MS', 'BATTLE_SOURCE_RATE_PER_SECOND', 'BATTLE_SOURCE_BURST')
		# C++ 节点 Prometheus 出口(cpp/libs/engine/core/metrics/metrics_http_exporter.h kMetricsPortEnv):设了才开 GET /metrics。
		# k8s_deploy.ps1 -CppMetricsPort 经 PodCommon.MetricsPort 写进本库三个 C++ 生成器(env + 容器端口 metrics),
		# 该脚本自己的两个模板(New-CppMetricsEnvLines / New-CppMetricsPortLines)也取这里的名字。
		CppMetricsPortEnv          = 'MMORPG_METRICS_PORT'
		CppMetricsPortName         = 'metrics'
		# 发布轨道(docs/design/release-track-gray-canary.md §2.1;C++ release_track.h kEnvVar、Go shared/releasetrack.EnvVar)。
		# k8s_deploy.ps1 -ReleaseTrack 经 PodCommon.ReleaseTrack 写进本库三个 C++ 生成器(Get-ClientEntryNodeBaseEnv),
		# 该脚本自己的两个模板(New-CppReleaseTrackEnvLines)与 Go 服务也取这里的名字。只认小写;stable 不写(不设 = stable)。
		ReleaseTrackEnv            = 'MMORPG_RELEASE_TRACK'
		ReleaseTracks              = @('stable', 'canary')
		# 金丝雀 Pod 的标签(发布轨道设计 §5.3):和上面的 env 同一判据,只有 canary 才写,stable 不写(模板逐字不变,不触发滚动)。
		# 用来 kubectl -l 筛金丝雀 Pod,以及 Prometheus 把它映射成目标标签(没有这个标签 = stable,见 docs/ops/release-track-canary-runbook.md)。
		ReleaseTrackPodLabel       = 'mmorpg.io/release-track'
		# 部署构建标识(C++ node_planned_drain.h kBuildLabelEnvVar,写进 NodeInfo.build;值与 Pod 标签 mmorpg.io/build 相同)。
		# k8s_deploy.ps1 经 PodCommon.BuildLabel 写进本库的 C++ 生成器(Get-ClientEntryNodeBaseEnv),该脚本自己的两个模板
		# (Get-CppBuildLabelEnvLines)写同一个名字。选落点的一方据此避开「有节点在排空的构建」(新版本优先)。
		BuildLabelEnv              = 'MMORPG_BUILD_LABEL'
		# Pod 所属的工作负载修订(C++ node_planned_drain.h kPodRevisionEnvVar),经 downward API 取 Pod 标签,拼进 NodeInfo.build。
		PodRevisionEnv             = 'MMORPG_POD_REVISION'
		# gate 出站调用的会话身份签名私钥(cpp/libs/engine/core/security/caller_auth.h kSigningKeyEnv,32 字节 Ed25519 种子的十六进制)
		# 与验证方公钥列表(kPublicKeysEnv)。gate main.cpp 在私钥缺失、格式不对或与公钥列表不配对时拒绝启动,所以两种入口形态都必须带:
		# 本库 New-GateStatefulSetYaml(external)与 k8s_deploy.ps1 New-NodeDeploymentYaml 的 gate 分支(podip)都按这些名字写,
		# 私钥走 secretKeyRef(Apply-Zone 按同名先于 gate 建 Secret),公钥不是密钥,明文写进 env。
		# login 等验签方只拿公钥(k8s_deploy.ps1 Apply-OneGoSvc),不引用这个 Secret(docs/design/gate-online-identity.md §10.1)。
		InternalAuthSecretEnv      = 'MMORPG_INTERNAL_AUTH_SIGNING_KEY'
		InternalAuthSecretName     = 'gate-identity-auth'
		InternalAuthSecretKey      = 'signing-key'
		InternalAuthPublicKeysEnv  = 'MMORPG_INTERNAL_AUTH_PUBLIC_KEYS'
	}
}

# 生成器返回前统一换成 LF。本文件受 .gitattributes 的 *.ps1 eol=crlf 约束,here-string 的换行随文件是 CRLF,
# 又与 -join "`n" 拼的片段混在一起;调用方(k8s_deploy.ps1、契约测试的 (?m)^...$ 锚定)一律按 LF 处理。
function ConvertTo-ClientEntryLf {
	param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$Text)
	return ($Text -replace "`r`n", "`n")
}

# YAML 双引号标量。env 值、label 值一律加引号:纯数字不加引号会被解析成数字,API server 直接拒。
function ConvertTo-ClientEntryYamlString {
	param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$Value)
	return '"' + $Value.Replace('\', '\\').Replace('"', '\"') + '"'
}

<#
.SYNOPSIS
	把大小写不敏感的枚举取值规范成 Allowed 里的标准写法;不在 Allowed 内返回 $null。

.DESCRIPTION
	PowerShell 的 ValidateSet / -in / -eq 都不分大小写,也不会改写取值:-GateServiceType nodeport 能过参数校验,
	原样写进 YAML 就是 `type: nodeport`,API server 按大小写校验枚举,直接拒收。凡是要写进 YAML 的枚举
	(Service type、externalTrafficPolicy、imagePullPolicy)都先经这里。k8s_deploy.ps1 参数绑定后也可以用它
	一次规范化,之后再传给本库与自己的模板。
#>
function ConvertTo-ClientEntryCanonicalName {
	param(
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$Value,
		[Parameter(Mandatory = $true)][string[]]$Allowed
	)
	foreach ($candidate in $Allowed) {
		if ([string]::Equals($candidate, $Value, [System.StringComparison]::OrdinalIgnoreCase)) { return $candidate }
	}
	return $null
}

<#
.SYNOPSIS
	严格模式安全地按路径取成员:IDictionary 按键取,其余按 PSObject 属性取;任一级缺失返回 $null。

.DESCRIPTION
	kubectl JSON 里取值为 0 的字段(StatefulSet status.readyReplicas 带 omitempty)、刚建出来还没有 status 的对象、
	调用方用 hashtable 或 pscustomobject 传入的 zone 记录,都可能缺某个成员;调用方开了 StrictMode 时直接点号访问
	会抛异常。缺席不是错误的地方一律经这里读。注意 PowerShell 会展开返回的数组:取列表时用 @() 包一层。
#>
function Get-ClientEntryMember {
	param(
		[AllowNull()]$Object,
		[Parameter(Mandatory = $true)][string[]]$Path
	)
	$current = $Object
	foreach ($name in $Path) {
		if ($null -eq $current) { return $null }
		if ($current -is [System.Collections.IDictionary]) {
			$current = if ($current.Contains($name)) { $current[$name] } else { $null }
			continue
		}
		$property = $current.PSObject.Properties[$name]
		$current = if ($null -eq $property) { $null } else { $property.Value }
	}
	return $current
}

# 重新缩进多行文本:先去掉所有非空行共同的前导空格,再给每个非空行加 Indent;空行保持为空,避免尾随空白。
# 调用方渲染 sidecar 片段时用什么缩进都行(New-CppLogSidecarContainerYaml 的 -ItemIndent 是必填、不收空串)。
function Add-ClientEntryIndent {
	param(
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$Text,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$Indent
	)
	$rawLines = @($Text -split "`r?`n")
	$common = $null
	foreach ($line in $rawLines) {
		if ([string]::IsNullOrWhiteSpace($line)) { continue }
		$lead = $line.Length - $line.TrimStart(' ').Length
		if ($null -eq $common -or $lead -lt $common) { $common = $lead }
	}
	if ($null -eq $common) { $common = 0 }
	$lines = foreach ($line in $rawLines) {
		if ([string]::IsNullOrWhiteSpace($line)) { '' } else { "$Indent$($line.Substring($common))" }
	}
	return (@($lines) -join "`n")
}

# 裸主机名:IPv4 字面量或 DNS 名,不带 scheme / 端口 / 路径 / 空白。
# 与 C++ client_endpoint::ParseSettings 对 CLIENT_ENDPOINT_HOST 的要求同口径(那边不合法即 LOG_FATAL)。
function Test-ClientEntryHostName {
	param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$Value)
	if ($Value.Length -gt 253) { return $false }
	return ($Value -cmatch '^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$')
}

# 逗号分隔的 CIDR 串 → 去空白、去空项后的列表。校验与渲染共用这一份拆分规则。
function ConvertTo-ClientEntryCidrList {
	param([AllowEmptyString()][string]$CommaSeparated = '')
	$items = @($CommaSeparated -split ',' | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne '' })
	return ,$items
}

# 返回不合法的 CIDR 项。gateway 的 ClientIpResolver 遇到非法项只打 ERROR 日志并**静默跳过**,
# 漏掉的网段会让整个 Ingress 的流量共用一个限流桶,所以在部署前就拒(fail-closed)。
# 口径同 Java Cidr.parse:IPv4 点分四段或 IPv6,可选 /前缀位数(v4 0..32,v6 0..128);不带前缀 = 单个地址。
function Get-ClientEntryInvalidCidrs {
	param([AllowEmptyString()][string]$CommaSeparated = '')
	$invalid = @()
	foreach ($spec in (ConvertTo-ClientEntryCidrList -CommaSeparated $CommaSeparated)) {
		$addrPart = $spec
		$bitsText = $null
		$slash = $spec.IndexOf('/')
		if ($slash -ge 0) {
			$addrPart = $spec.Substring(0, $slash)
			$bitsText = $spec.Substring($slash + 1)
		}
		$isV4 = $addrPart -match '^\d{1,3}(\.\d{1,3}){3}$'
		$isV6 = $addrPart.Contains(':')
		$ip = $null
		if (-not ($isV4 -or $isV6) -or -not [System.Net.IPAddress]::TryParse($addrPart, [ref]$ip)) {
			$invalid += $spec
			continue
		}
		if ($null -ne $bitsText) {
			$maxBits = if ($isV6) { 128 } else { 32 }
			$bits = 0
			if (-not [int]::TryParse($bitsText, [ref]$bits) -or $bits -lt 0 -or $bits -gt $maxBits) {
				$invalid += $spec
			}
		}
	}
	return ,$invalid
}

# ─────────────────────────────────────────────────────────────────
# 1. kubectl 调用约定(-KubeContext / -KubeConfig)
# ─────────────────────────────────────────────────────────────────

<#
.SYNOPSIS
	与 k8s_deploy.ps1 Build-KubectlBaseArgs 同语义,但显式传参:非空才追加 --context / --kubeconfig。
	两个参数必填(可为空串):空串 = 调用方明确选择"用 kubectl 默认值",而不是漏传(约定 3)。
#>
function Get-ClientEntryKubectlBaseArgs {
	param(
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig
	)
	$base = @()
	if (-not [string]::IsNullOrWhiteSpace($KubeContext)) { $base += @('--context', $KubeContext) }
	if (-not [string]::IsNullOrWhiteSpace($KubeConfig)) { $base += @('--kubeconfig', $KubeConfig) }
	return ,$base
}

<#
.SYNOPSIS
	本库唯一的 kubectl 出口。不处理 DryRun:要不要真的执行由调用方(各集群操作函数)决定。

.DESCRIPTION
	-CaptureOutput:stdout / stderr 分开收集并返回 { ExitCode; Stdout; Stderr },给需要解析输出的调用方
	(Fleet 就绪、CRD 探测、资源存在性)。否则输出直接进主机,不污染调用方的返回值。
	非 0 退出默认 throw;-AllowFailure 时由调用方看 ExitCode / $LASTEXITCODE。
	测试用同名 function kubectl 模拟时,须自行设置 $global:LASTEXITCODE。
#>
function Invoke-ClientEntryKubectl {
	param(
		[Parameter(Mandatory = $true)][string[]]$KubectlArgs,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig,
		[switch]$AllowFailure,
		[switch]$CaptureOutput
	)

	$baseArgs = Get-ClientEntryKubectlBaseArgs -KubeContext $KubeContext -KubeConfig $KubeConfig
	$allArgs = @()
	$allArgs += $baseArgs
	$allArgs += $KubectlArgs
	# 函数内局部覆盖:调用方(k8s_deploy.ps1)是 Stop,kubectl 往 stderr 打的提示不能被当成终止错误,
	# 成败只看退出码。
	$ErrorActionPreference = 'Continue'

	if (-not $CaptureOutput) {
		& kubectl @allArgs | Out-Host
		$exitCode = $LASTEXITCODE
		if (-not $AllowFailure -and $exitCode -ne 0) {
			throw "kubectl failed (exit $exitCode): kubectl $($allArgs -join ' ')"
		}
		return
	}

	$stdout = [System.Collections.Generic.List[string]]::new()
	$stderr = [System.Collections.Generic.List[string]]::new()
	foreach ($line in (& kubectl @allArgs 2>&1)) {
		if ($line -is [System.Management.Automation.ErrorRecord]) { $stderr.Add($line.ToString()) }
		else { $stdout.Add([string]$line) }
	}
	$exitCode = $LASTEXITCODE
	if (-not $AllowFailure -and $exitCode -ne 0) {
		throw "kubectl failed (exit $exitCode): kubectl $($allArgs -join ' ')`n$($stderr -join "`n")"
	}
	return [pscustomobject]@{ ExitCode = $exitCode; Stdout = ($stdout -join "`n"); Stderr = ($stderr -join "`n") }
}

# ─────────────────────────────────────────────────────────────────
# 2. 规则与计划(纯函数)
# ─────────────────────────────────────────────────────────────────

<#
.SYNOPSIS
	一个 zone 的 gate 客户端地址计划(D88)。StatefulSet 的生成器内部 env 与每序号 Service 都从它取值,
	保证"gate 自报的端口"与"Service 暴露的端口"只有一份真相。

.DESCRIPTION
	主机优先级:模板(生成期渲染 {zone},shell 里渲染 {ordinal})> -ClientPublicHost > 运行期 HOST_IP。
	端口:NodePort = NodePortBase + 序号;LoadBalancer = ServicePort(18000)。
	Ordinals[i].ClientHost 为空串 = 运行期取 HOST_IP(status.hostIP),生成期无从得知。
	范围 / 重叠 / 模板合法性由 Test-ClientEntryPreflight 负责,这里只做会让结果失真的最小校验。
	返回的 ServiceType 一律是标准写法 NodePort / LoadBalancer(ValidateSet 不分大小写,nodeport 也能进来,
	原样写进 `type:` 会被 API server 拒收,约定 7)。
#>
function Resolve-GateClientEndpointPlan {
	param(
		[Parameter(Mandatory = $true)][ValidateSet('NodePort', 'LoadBalancer')][string]$ServiceType,
		[Parameter(Mandatory = $true)][ValidateRange(0, 65535)][int]$Replicas,
		[Parameter(Mandatory = $true)][ValidateRange(1, 65535)][int]$ServicePort,
		[int]$NodePortBase = 0,
		[AllowEmptyString()][string]$ClientHostTemplate = '',
		[AllowEmptyString()][string]$ClientPublicHost = '',
		[AllowEmptyString()][string]$ZoneName = ''
	)

	# 另起变量:给带 ValidateSet 的参数变量重新赋值会再跑一遍校验,语义不直观。
	$canonicalType = ConvertTo-ClientEntryCanonicalName -Value $ServiceType -Allowed @('NodePort', 'LoadBalancer')
	if ($ClientHostTemplate.Contains('{zone}') -and [string]::IsNullOrWhiteSpace($ZoneName)) {
		throw "-GateClientHostTemplate 含 {zone},但没有给 -ZoneName,无法渲染。"
	}
	if ($canonicalType -ceq 'NodePort' -and $NodePortBase -le 0) {
		throw "NodePort 形态必须给 -NodePortBase(每个 zone 显式配置,D88)。"
	}
	$hostTemplate = $ClientHostTemplate.Replace('{zone}', $ZoneName)
	$contract = Get-ClientEntryContract
	$isNodePort = ($canonicalType -ceq 'NodePort')
	$portMode = if ($isNodePort) { $contract.GateClientPortModeNodePort } else { $contract.GateClientPortModeService }

	$ordinals = @()
	for ($i = 0; $i -lt $Replicas; $i++) {
		$clientHost = if ($hostTemplate) { $hostTemplate.Replace('{ordinal}', [string]$i) } else { $ClientPublicHost }
		$ordinals += [pscustomobject]@{
			Ordinal             = $i
			# StatefulSet 名固定为 gate,Pod 名即 gate-<序号>;每序号 Service 与 Pod 同名(ingress_final §3)。
			PodName             = "gate-$i"
			ServiceName         = "gate-$i"
			NodePort            = if ($isNodePort) { $NodePortBase + $i } else { 0 }
			ClientHost          = $clientHost
			ClientPort          = if ($isNodePort) { $NodePortBase + $i } else { $ServicePort }
			# LoadBalancer 的地址要等云厂商分配,只能靠 DNS 模板 + external-dns 把名字指过去(ingress_final §3)。
			ExternalDnsHostname = if ($canonicalType -ceq 'LoadBalancer' -and $hostTemplate) { $clientHost } else { '' }
		}
	}

	return [pscustomobject]@{
		ServiceType  = $canonicalType
		PortMode     = $portMode
		NodePortBase = if ($isNodePort) { $NodePortBase } else { 0 }
		ServicePort  = $ServicePort
		# service 模式下 gate 自报的端口;nodeport 模式下为 0(由 shell 按序号算)。
		ClientPort   = if ($isNodePort) { 0 } else { $ServicePort }
		HostTemplate = $hostTemplate
		PublicHost   = $ClientPublicHost
		Ordinals     = $ordinals
	}
}

<#
.SYNOPSIS
	gate StatefulSet 启动 shell 的前缀片段(D88):由 POD_NAME 的序号算出 CLIENT_ENDPOINT_HOST / PORT 并 export。

.DESCRIPTION
	POSIX sh,dash 下也能跑。任何一步算不出来都 exit 64,Pod 进 CrashLoop 而不是带着错地址发布到 etcd
	(C++ 侧 static 来源缺 HOST / PORT 同样 LOG_FATAL,两道闸)。
	HOST / PORT **总会被 export**:kubectl set env 注入空的 CLIENT_ENDPOINT_HOST 会被这里覆盖,
	所以负向验证不能照 ingress_final §5.2 原 6f 的写法(见 2b §11)。
	kubelet 会先对 args 做 $(VAR) 展开:片段里不得出现 `$$`,`$(` 之后到第一个 `)` 之间也不得恰好是某个
	容器 env 名 —— 现有的 $(printf ...) 与 $((...)) 都不命中,kubelet 原样保留。
	sed 里的模板只含 [A-Za-z0-9.-] 与 {ordinal}(preflight 保证),不会破坏 s/// 表达式。
	片段里的 env 名与端口模式取值按字面量写(可读),定义在 Get-ClientEntryContract;返回前逐个自检片段确实引用了
	契约里的名字,改名漏改片段就 throw(渲染期、任何集群写操作之前),不会带着读不到的变量发布到集群。
	返回 LF 换行:片段进容器 shell,行尾的 CR 会被 sh 当成命令的一部分。
#>
function Get-GateClientEndpointShellPrefix {
	$contract = Get-ClientEntryContract
	# 单引号 here-string:$ 与反引号全部按字面量。不要改成双引号。
	$text = @'
ORD="${POD_NAME##*-}"; case "$ORD" in ''|*[!0-9]*) echo "gate: bad ordinal from POD_NAME=$POD_NAME" >&2; exit 64;; esac
if [ -n "$GATE_CLIENT_HOST_TEMPLATE" ]; then CLIENT_ENDPOINT_HOST=$(printf '%s' "$GATE_CLIENT_HOST_TEMPLATE" | sed "s/{ordinal}/$ORD/g")
elif [ -n "$CLIENT_PUBLIC_HOST" ]; then CLIENT_ENDPOINT_HOST="$CLIENT_PUBLIC_HOST"; else CLIENT_ENDPOINT_HOST="$HOST_IP"; fi
if [ "$GATE_CLIENT_PORT_MODE" = nodeport ]; then case "$GATE_NODE_PORT_BASE" in ''|*[!0-9]*) echo "gate: bad GATE_NODE_PORT_BASE=$GATE_NODE_PORT_BASE" >&2; exit 64;; esac; fi
if [ "$GATE_CLIENT_PORT_MODE" = nodeport ]; then CLIENT_ENDPOINT_PORT=$((GATE_NODE_PORT_BASE + ORD)); else CLIENT_ENDPOINT_PORT="$GATE_CLIENT_PORT"; fi
export CLIENT_ENDPOINT_HOST CLIENT_ENDPOINT_PORT
echo "gate: client endpoint $CLIENT_ENDPOINT_HOST:$CLIENT_ENDPOINT_PORT (ordinal $ORD)" >&2
'@
	# 带引号的 "$NAME" 精确到整名:裸 $GATE_CLIENT_PORT 会被 $GATE_CLIENT_PORT_MODE 的子串误判为已引用。
	$quotedVars = @($contract.GateClientHostTemplateEnv, $contract.GateClientPublicHostEnv, $contract.GateClientPortModeEnv,
		$contract.GateNodePortBaseEnv, $contract.GateClientPortEnv) | ForEach-Object { '"$' + $_ + '"' }
	$referenced = @($quotedVars) + @(
		('export ' + $contract.ClientEndpointHostEnv + ' ' + $contract.ClientEndpointPortEnv),
		('" = ' + $contract.GateClientPortModeNodePort + ' ]')
	)
	foreach ($needle in $referenced) {
		if (-not $text.Contains($needle)) {
			throw "Get-GateClientEndpointShellPrefix: shell 片段没有引用契约里的 '$needle'(Get-ClientEntryContract 改名后须同改片段)。"
		}
	}
	return (ConvertTo-ClientEntryLf -Text $text)
}

<#
.SYNOPSIS
	D90:单一 gate-entry Service 只在 podip 且 gate 副本数恰为 1 时生成。
	副本数 ≥2 时 Service 随机分流,约一半票据会被 token_gate_node_mismatch 拒绝;external 模式由每序号 Service 取代。
#>
function Test-GateEntryServiceWanted {
	param(
		[Parameter(Mandatory = $true)][ValidateSet('podip', 'external')][string]$ClientEntryMode,
		[Parameter(Mandatory = $true)][int]$GateReplicas
	)
	return ($ClientEntryMode -eq 'podip' -and $GateReplicas -eq 1)
}

<#
.SYNOPSIS
	login / scene_manager ConfigMap 的 RequireClientEndpoint 取值(ingress_final §3):external → true,podip → false。
	注意上线顺序(ingress_final §6 第 3 批):确认所有 gate 都已自报 clientEndpoint 之后再切 external 的 true。
#>
function Get-ClientEntryRequireClientEndpoint {
	param([Parameter(Mandatory = $true)][ValidateSet('podip', 'external')][string]$ClientEntryMode)
	if ($ClientEntryMode -eq 'external') { return 'true' }
	return 'false'
}

<#
.SYNOPSIS
	battle Fleet 的 Agones health 参数:复用 scene 的 -AgonesHealth* 三个参数,但把 initialDelaySeconds
	抬到能覆盖 battle 启动最坏耗时的下限(2c 补充第 1 条)。

.DESCRIPTION
	预算推导(从容器启动到进程发出第一次 /health):
	  a. 构造期 InitClientEndpoint:Agones Fetch 总预算 60s
	     (agones_client_endpoint_source.h ClientEndpointSourceOptions.totalBudget,单调时钟截止)。
	  b. 读表 + etcd 注册 + 端口 CAS 退避:K8s 上未实测,留 20s 余量。Agones Pod restartPolicy Never,
	     重建即换 PodIP,不会撞同 IP 旧注册的租约。
	  c. SetAfterStart 才启动 lifecycle worker,先跑完 RunInitialReady 才发 /health:
	     30 次、退避 200ms 翻倍封顶 2s,合计约 53s(sidecar 立即拒连的口径;sidecar 可连却不响应时它自己
	     也收不到 /health,判 Unhealthy 替换正是期望行为)。
	  d. 第一次 /health 再等一个 healthInterval(LifecycleOptions.healthInterval 2s)。
	  合计 T = 60 + 20 + 53 + 2 = 135s。
	Agones sidecar 从自身启动起计时:healthLastUpdated = 启动 + initialDelaySeconds,每 periodSeconds 检查一次,
	超时即失败计数 +1,满 failureThreshold 判 Unhealthy。最早判定时刻约为
	initialDelaySeconds + periodSeconds × failureThreshold,因此要求
	    initialDelaySeconds ≥ T − periodSeconds × failureThreshold。
	scene 默认 30 / 10 / 3 只覆盖到 60s,不够;按推导 battle 取 max(传入值, 135 − 10×3 = 105)。
	sidecar 早于业务容器启动,业务镜像**首次拉取**的耗时也会吃掉这段预算,不在推导内:生产须预拉镜像
	(与 scene Fleet 同一前提)。
	periodSeconds 必须大于 C++ healthInterval(2s),否则正常心跳也会被判失败 —— 不满足直接 throw。
#>
function Resolve-BattleFleetHealth {
	param(
		[Parameter(Mandatory = $true)][ValidateRange(0, 3600)][int]$InitialDelaySeconds,
		[Parameter(Mandatory = $true)][int]$PeriodSeconds,
		[Parameter(Mandatory = $true)][int]$FailureThreshold
	)

	$fetchBudgetSeconds = 60
	$initAllowanceSeconds = 20
	$readyRetrySeconds = 53
	$healthIntervalSeconds = 2
	$startupWorstSeconds = $fetchBudgetSeconds + $initAllowanceSeconds + $readyRetrySeconds + $healthIntervalSeconds

	if ($PeriodSeconds -le $healthIntervalSeconds) {
		throw "battle Fleet health periodSeconds=$PeriodSeconds 必须大于 C++ LifecycleOptions.healthInterval(${healthIntervalSeconds}s),否则正常心跳也会被判失败。"
	}
	if ($FailureThreshold -lt 1) {
		throw "battle Fleet health failureThreshold=$FailureThreshold 必须 ≥1。"
	}

	$required = [Math]::Max(0, $startupWorstSeconds - $PeriodSeconds * $FailureThreshold)
	$effective = [Math]::Max($InitialDelaySeconds, $required)
	return [pscustomobject]@{
		InitialDelaySeconds          = $effective
		PeriodSeconds                = $PeriodSeconds
		FailureThreshold             = $FailureThreshold
		# true = 传入值不够,已抬到推导下限;调用方应打一行说明(不静默改写运维给的值)。
		Raised                       = ($effective -ne $InitialDelaySeconds)
		RequestedInitialDelaySeconds = $InitialDelaySeconds
		StartupWorstSeconds          = $startupWorstSeconds
	}
}

# ─────────────────────────────────────────────────────────────────
# 3. Pod 公共部分(容器镜像、卷、日志 sidecar)
# ─────────────────────────────────────────────────────────────────

<#
.SYNOPSIS
	打包 C++ 节点 Pod 的公共参数,避免每个生成器各接十个参数、各读一遍 k8s_deploy.ps1 的脚本变量。

.DESCRIPTION
	k8s_deploy.ps1 接入示例(sidecar 片段用任意缩进渲染,本库去掉公共前导空格后按各模板的列位置重新缩进;
	-ItemIndent 是必填且不收空串,传两个空格即可):
	    $podCommon = New-ClientEntryPodCommon -Image $NodeImage -ImagePullPolicy $ImagePullPolicy `
	        -LogVolumeSizeLimit $CppLogVolumeSizeLimit `
	        -LogPrunerCommand $CppLogPrunerCommand `
	        -SidecarContainerYaml (New-CppLogSidecarContainerYaml -ItemIndent '  ' -CurrentZoneName <zone|global> -AsNativeSidecar) `
	        -SidecarVolumeYaml (New-CppLogSidecarVolumeYaml -ItemIndent '  ') `
	        -SidecarConfigHash (Get-CppLogSidecarConfigHash)
	关闭 sidecar(-NoCppLogSidecar)时三个 Sidecar* 参数都留空。三者必须同时给或同时不给。
	业务日志卷名固定 node-logs:与 New-NodeDeploymentYaml 以及 sidecar 片段里的 $script:CppLogVolumeName 同名。
	-PodAnnotations 是其余的 Pod 模板注解(k8s_deploy.ps1 经它传工作负载密钥指纹与 Prometheus 抓取注解,见该脚本 New-CppNodePodCommon),
	与 sidecar 配置指纹写进同一个 annotations: 段(Get-ClientEntryPodAnnotationBlock)。
	-SecretEnv 是经 Secret 注入的附加 env(k8s_deploy.ps1 经它传 gate / battle 的工作负载密钥,如 MMORPG_GATE_TOKEN_SECRET,见该脚本
	Get-CppNodeWorkloadSecretEnvEntries),三个生成器都经 Get-ClientEntryNodeBaseEnv 接在公共 env 之后、一律 optional: false。
	这三个模板都不是 scene,不连 Redis(缺口第 34 条第 3 批),没有 Redis 口令与指纹。
#>
function New-ClientEntryPodCommon {
	param(
		[Parameter(Mandatory = $true)][string]$Image,
		[Parameter(Mandatory = $true)][ValidateSet('Always', 'IfNotPresent', 'Never')][string]$ImagePullPolicy,
		[Parameter(Mandatory = $true)][string]$LogVolumeSizeLimit,
		# 形如 "(while true; ...; done &) && ",拼在 mkdir 与启动命令之间;不得含双引号。
		[AllowEmptyString()][string]$LogPrunerCommand = '',
		# 已退役(docs/design/grpc-muduo-transport.md §15.11):第 4 批起 C++ gRPC 服务端没有 poller 线程,
		# 进程不再读 GRPC_SERVER_MAX_POLLERS。参数只为兼容旧调用方保留,取值被忽略,任何生成器都不再注入该 env;
		# 提示由 k8s_deploy.ps1 在参数入口打(本库的生成函数不打日志,约定 2),它固定传 0。
		[ValidateRange(0, 1024)][int]$GrpcServerMaxPollers = 0,
		[AllowEmptyString()][string]$SidecarContainerYaml = '',
		[AllowEmptyString()][string]$SidecarVolumeYaml = '',
		[AllowEmptyString()][string]$SidecarConfigHash = '',
		# 附加的 Pod 模板注解(键 = 注解名,值 = 注解值),按迭代顺序写在 sidecar 配置指纹之后;要稳定顺序就传 [ordered]。
		# 留空或空表 = 不加,生成物与不传时逐字相同。键名与 sidecar 注解重名、值为空或含控制字符,在渲染时 throw。
		[AllowNull()][System.Collections.IDictionary]$PodAnnotations = $null,
		# B0-4 运维豁免开关 NODE_OPEN_FILE_LIMIT_MODE 的取值(k8s_deploy.ps1 -NodeOpenFileLimitMode)。留空 = 不写这个 env
		# (C++ 缺省 enforce),生成物与不传时逐字相同;非空只收小写 enforce / warn,在渲染时(Get-ClientEntryNodeBaseEnv)校验。
		[AllowEmptyString()][string]$OpenFileLimitMode = '',
		# C++ Prometheus 出口端口(k8s_deploy.ps1 -CppMetricsPort)。0 = 不开:不写 env、不声明容器端口,生成物与不传时逐字相同。
		# 抓取注解(prometheus.io/*)由调用方放进 -PodAnnotations,本库不另写。
		[ValidateRange(0, 65535)][int]$MetricsPort = 0,
		# 发布轨道(k8s_deploy.ps1 -ReleaseTrack)。留空或 stable = 不写 env(C++ 不设即 stable),生成物与不传时逐字相同;
		# canary 写 MMORPG_RELEASE_TRACK=canary。只收小写,在渲染时(Get-ClientEntryNodeBaseEnv)校验。
		[AllowEmptyString()][string]$ReleaseTrack = '',
		# 部署构建标识(k8s_deploy.ps1 Get-CppBuildLabelValue,与 Pod 标签 mmorpg.io/build 同值)。留空 = 不写 MMORPG_BUILD_LABEL
		# (C++ 的 NodeInfo.build 为空 = 没上报,不参与构建偏好),生成物与不传时逐字相同。
		[AllowEmptyString()][string]$BuildLabel = '',
		# 小游戏 WebSocket 入口的基地址(k8s_deploy.ps1 -WsEdgeHost 推出的 wss://<域名>/ws)。留空 = 不写 CLIENT_WS_BASE_URL
		# (节点不自报 client_ws_url,不接小游戏),生成物与不传时逐字相同。形状在渲染时(Get-ClientEntryNodeBaseEnv)校验。
		[AllowEmptyString()][string]$ClientWsBaseUrl = '',
		# 连接准入覆盖变量(k8s_deploy.ps1 -ConnectionAdmissionEnv 里归这个角色的一组:gate 的 GATE_*、battle 的 BATTLE_*),键 = 变量名、
		# 值 = 十进制字符串,按给出的顺序写。留空或空表 = 不写,生成物与不传时逐字相同。名字与值在渲染时(Get-ClientEntryNodeBaseEnv)校验。
		[AllowNull()][System.Collections.IDictionary]$ConnectionAdmissionEnv = $null,
		# C++ 主容器的 resources.requests(gate 准入设计 P1-5;k8s_deploy.ps1 Get-CppNodeResourceRequests 按角色与档位给),@{ Cpu; Memory }。
		# 留空 = 不写 resources,生成物与不传时逐字相同;形状在渲染时(Get-ClientEntryResourcesYaml)校验。本库只写 requests,不写 limits。
		[AllowNull()][System.Collections.IDictionary]$ResourceRequests = $null,
		# 经 Secret 注入的附加 env,每项 @{ Name; SecretName; SecretKey },按给出的顺序接在公共 env 之后,渲染成 secretKeyRef(optional: false)。
		# 留空 = 不加,生成物与不传时逐字相同。名字不是大写环境变量名、三项有空、或名字重复,在这里 throw。
		[AllowNull()][AllowEmptyCollection()][object[]]$SecretEnv = @(),
		# 附加的原生 sidecar / 卷 / 主容器挂点与环境变量(例如配置表热更 table-sync sidecar):默认全部留空,不改变既有生成物。
		[AllowEmptyString()][string]$ExtraInitContainerYaml = '',
		[AllowEmptyString()][string]$ExtraVolumeYaml = '',
		[AllowEmptyString()][string]$ExtraMainVolumeMountYaml = '',
		[AllowNull()][AllowEmptyCollection()][object[]]$ExtraMainEnv = @()
	)

	$given = @($SidecarContainerYaml, $SidecarVolumeYaml, $SidecarConfigHash | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
	if ($given.Count -ne 0 -and $given.Count -ne 3) {
		throw "New-ClientEntryPodCommon: -SidecarContainerYaml / -SidecarVolumeYaml / -SidecarConfigHash 必须同时给或同时留空。"
	}
	# 拷一份(同 PodAnnotations),并在打包时校验:手拼的 PodCommon 没有这个成员 = 不加,渲染端不再重复校验。
	$secretEnvCopy = @()
	$secretEnvNames = @{}
	foreach ($entry in @($SecretEnv | Where-Object { $null -ne $_ })) {
		$name = [string](Get-ClientEntryMember -Object $entry -Path @('Name'))
		$secretName = [string](Get-ClientEntryMember -Object $entry -Path @('SecretName'))
		$secretKey = [string](Get-ClientEntryMember -Object $entry -Path @('SecretKey'))
		if ($name -cnotmatch '^[A-Z_][A-Z0-9_]*$') {
			throw "New-ClientEntryPodCommon: -SecretEnv 的名字必须是大写环境变量名(字母、数字、下划线),实际 '$name'。"
		}
		if ([string]::IsNullOrWhiteSpace($secretName) -or [string]::IsNullOrWhiteSpace($secretKey)) {
			throw "New-ClientEntryPodCommon: -SecretEnv 的 $name 必须同时给 SecretName 与 SecretKey。"
		}
		if ($secretEnvNames.ContainsKey($name)) {
			throw "New-ClientEntryPodCommon: -SecretEnv 里 $name 出现了不止一次。"
		}
		$secretEnvNames[$name] = $true
		$secretEnvCopy += @{ Name = $name; SecretName = $secretName; SecretKey = $secretKey }
	}
	if ($LogPrunerCommand.Contains('"')) {
		throw "New-ClientEntryPodCommon: -LogPrunerCommand 不得含双引号(它要进 YAML 流式标量)。"
	}
	# 拷一份:调用方之后再改自己的字典,不影响已经打包好的 PodCommon。
	$podAnnotationsCopy = [ordered]@{}
	if ($null -ne $PodAnnotations) {
		foreach ($key in $PodAnnotations.Keys) { $podAnnotationsCopy[[string]$key] = [string]$PodAnnotations[$key] }
	}
	$connectionAdmissionCopy = [ordered]@{}
	if ($null -ne $ConnectionAdmissionEnv) {
		foreach ($key in $ConnectionAdmissionEnv.Keys) { $connectionAdmissionCopy[[string]$key] = [string]$ConnectionAdmissionEnv[$key] }
	}
	$resourceRequestsCopy = $null
	if ($null -ne $ResourceRequests) {
		$resourceRequestsCopy = [ordered]@{ Cpu = [string]$ResourceRequests['Cpu']; Memory = [string]$ResourceRequests['Memory'] }
	}

	return [pscustomobject]@{
		Image                = $Image
		# 规范大小写(约定 7):imagePullPolicy 是区分大小写的 K8s 枚举。
		ImagePullPolicy      = ConvertTo-ClientEntryCanonicalName -Value $ImagePullPolicy -Allowed @('Always', 'IfNotPresent', 'Never')
		LogVolumeSizeLimit   = $LogVolumeSizeLimit
		LogPrunerCommand     = $LogPrunerCommand
		SidecarEnabled       = ($given.Count -eq 3)
		SidecarContainerYaml = $SidecarContainerYaml
		SidecarVolumeYaml    = $SidecarVolumeYaml
		SidecarConfigHash    = $SidecarConfigHash
		PodAnnotations       = $podAnnotationsCopy
		OpenFileLimitMode    = $OpenFileLimitMode
		MetricsPort          = $MetricsPort
		ReleaseTrack         = $ReleaseTrack
		BuildLabel           = $BuildLabel
		ClientWsBaseUrl      = $ClientWsBaseUrl
		ConnectionAdmissionEnv   = $connectionAdmissionCopy
		ResourceRequests         = $resourceRequestsCopy
		SecretEnv                = $secretEnvCopy
		ExtraInitContainerYaml   = $ExtraInitContainerYaml
		ExtraVolumeYaml          = $ExtraVolumeYaml
		ExtraMainVolumeMountYaml = $ExtraMainVolumeMountYaml
		ExtraMainEnv             = @($ExtraMainEnv | Where-Object { $null -ne $_ })
	}
}

# env 列表。每项 @{ Name; Value }、@{ Name; FieldPath }(downward API)或 @{ Name; SecretName; SecretKey }(必需密钥)。值一律加引号。
# 顺序有意义:K8s 的 $(VAR) 依赖展开只认排在前面的 env(battle hostPort 的 CLIENT_ENDPOINT_HOST 依赖 HOST_IP)。
function Get-ClientEntryEnvYaml {
	param(
		[Parameter(Mandatory = $true)][object[]]$Entries,
		[Parameter(Mandatory = $true)][string]$ItemIndent
	)
	$keyIndent = $ItemIndent + '  '
	$lines = @()
	foreach ($entry in $Entries) {
		$lines += "$ItemIndent- name: $($entry.Name)"
		if (-not [string]::IsNullOrEmpty($entry.FieldPath)) {
			$lines += "${keyIndent}valueFrom:"
			$lines += "${keyIndent}  fieldRef:"
			$lines += "${keyIndent}    fieldPath: $($entry.FieldPath)"
		}
		elseif (-not [string]::IsNullOrEmpty($entry.SecretName)) {
			if ([string]::IsNullOrEmpty($entry.SecretKey)) {
				throw "Get-ClientEntryEnvYaml: env $($entry.Name) 给了 SecretName=$($entry.SecretName) 却没给 SecretKey。"
			}
			# 显式 optional: false:Secret 缺失时 Pod 停在 CreateContainerConfigError,不会带着空值启动。
			$lines += "${keyIndent}valueFrom:"
			$lines += "${keyIndent}  secretKeyRef:"
			$lines += "${keyIndent}    name: $($entry.SecretName)"
			$lines += "${keyIndent}    key: $($entry.SecretKey)"
			$lines += "${keyIndent}    optional: false"
		}
		else {
			$lines += "${keyIndent}value: $(ConvertTo-ClientEntryYamlString -Value ([string]$entry.Value))"
		}
	}
	return ($lines -join "`n")
}

# 连接准入覆盖变量的值:规范十进制正整数(无符号、无前导零、无空白,至多 9 位)。范围与相互关系(早拒起点不大于预算、预算不大于
# 连接上限等)只由 C++ 启动时校验,那边写错拒启;这里只拦一眼能看出的错,不复制第二份规则。
function Test-ClientEntryConnectionAdmissionValue {
	param([AllowEmptyString()][AllowNull()][string]$Value)
	return ($Value -cmatch '^[1-9][0-9]{0,8}$')
}

<#
.SYNOPSIS
	把 k8s_deploy.ps1 -ConnectionAdmissionEnv 的「名字=值」解析成两组:Gate(GATE_*)与 Battle(BATTLE_*),各是按契约名单顺序排好的 [ordered] 表。

.DESCRIPTION
	一个元素可以是一项,也可以是逗号分隔的多项:经 pwsh -File 进来的包装入口把整串当成一个元素。名字只收契约
	GateConnectionAdmissionEnvNames / BattleConnectionAdmissionEnvNames,区分大小写(C++ 按原名 getenv);值见 Test-ClientEntryConnectionAdmissionValue。
	格式不对、名字不认识、同一个名字给两次都 throw(英文说明,进部署输出)。输出按名单顺序,与命令行里的先后无关:
	同一组值换个写法,渲染出的 Pod 模板逐字相同,不会无故滚动。
#>
function Resolve-ClientEntryConnectionAdmissionEnv {
	param([AllowNull()][AllowEmptyCollection()][string[]]$Entries = @())

	$contract = Get-ClientEntryContract
	$allowed = $contract.GateConnectionAdmissionEnvNames + $contract.BattleConnectionAdmissionEnvNames
	$given = @{}
	foreach ($item in @($Entries | Where-Object { $null -ne $_ } | ForEach-Object { $_ -split '[,\s]+' } | Where-Object { $_ -ne '' })) {
		$match = [regex]::Match($item, '^(?<name>[^=]+)=(?<value>.*)$')
		if (-not $match.Success) {
			throw "-ConnectionAdmissionEnv: '$item' is not NAME=VALUE (comma-separated, e.g. GATE_ACCEPT_RATE_PER_SECOND=2000,GATE_ACCEPT_BURST=20000)."
		}
		$name = $match.Groups['name'].Value
		$value = $match.Groups['value'].Value
		if ($name -cnotin $allowed) {
			throw "-ConnectionAdmissionEnv: unknown variable '$name'; allowed (case-sensitive): $($allowed -join ', ')."
		}
		if (-not (Test-ClientEntryConnectionAdmissionValue -Value $value)) {
			throw "-ConnectionAdmissionEnv: $name must be a positive decimal integer without sign or leading zeros, got '$value'; leave it out to keep the derived default."
		}
		if ($given.ContainsKey($name)) {
			throw "-ConnectionAdmissionEnv: $name is given more than once."
		}
		$given[$name] = $value
	}
	$gate = [ordered]@{}
	foreach ($name in $contract.GateConnectionAdmissionEnvNames) { if ($given.ContainsKey($name)) { $gate[$name] = $given[$name] } }
	$battle = [ordered]@{}
	foreach ($name in $contract.BattleConnectionAdmissionEnvNames) { if ($given.ContainsKey($name)) { $battle[$name] = $given[$name] } }
	return [pscustomobject]@{ Gate = $gate; Battle = $battle }
}

# C++ 节点共有的 env:集群内身份(POD_IP + RPC_PORT);末尾接 PodCommon.SecretEnv(zone Redis 口令等)。
# SNOWFLAKE_CACHE_DIR 已删(2026-11-12):C++ 的 snowflake 槽位客户端早已随永久 guid 改走号段删掉,没有读者。
# GRPC_SERVER_MAX_POLLERS 已退役(grpc-muduo-transport.md §15.11),不再注入。
# 与 New-NodeDeploymentYaml 同口径,只是不写 D92 禁用的第二个端口变量(RPC_PORT 优先,行为不变)。
function Get-ClientEntryNodeBaseEnv {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][int]$RpcPort,
		# Pod 上记着工作负载修订的标签名:StatefulSet 是 controller-revision-hash,Deployment 是 pod-template-hash,
		# Agones Fleet 的 Pod 没有,留空。只在 PodCommon 带构建标识时生效,见下面写 PodRevisionEnv 的地方。
		[AllowEmptyString()][string]$RevisionLabelKey = ''
	)
	$entries = @(
		@{ Name = 'POD_IP'; FieldPath = 'status.podIP' },
		@{ Name = 'RPC_PORT'; Value = [string]$RpcPort }
	)
	# B0-4 运维豁免开关:只有显式给值才写(缺省不写 = C++ 按 enforce),与 k8s_deploy.ps1 的 New-NodeDeploymentYaml / New-SceneFleetYaml 同口径。
	# 经 Get-ClientEntryMember 读:调用方自己拼的 PodCommon 可能没有这个成员(缺席 = 不写)。校验放在这里而不是 New-ClientEntryPodCommon:
	# 这是值写进 YAML 的唯一入口,手拼的 PodCommon 也绕不过去。区分大小写(-cnotin):C++ 只认小写,大写会被进程静默当成 enforce。
	$contract = Get-ClientEntryContract
	$openFileLimitMode = [string](Get-ClientEntryMember -Object $PodCommon -Path @('OpenFileLimitMode'))
	if (-not [string]::IsNullOrEmpty($openFileLimitMode)) {
		if ($openFileLimitMode -cnotin $contract.NodeOpenFileLimitModes) {
			throw "Get-ClientEntryNodeBaseEnv: PodCommon.OpenFileLimitMode 只收小写 $($contract.NodeOpenFileLimitModes -join ' / ')(留空 = 不写 $($contract.NodeOpenFileLimitModeEnv)),实际 '$openFileLimitMode'。"
		}
		$entries += @{ Name = $contract.NodeOpenFileLimitModeEnv; Value = $openFileLimitMode }
	}
	# Prometheus 出口:同样经 Get-ClientEntryMember 读,手拼的 PodCommon 缺这个成员 = 不写。
	$metricsPort = Get-ClientEntryMetricsPort -PodCommon $PodCommon
	if ($metricsPort -gt 0) {
		$entries += @{ Name = $contract.CppMetricsPortEnv; Value = [string]$metricsPort }
	}
	# 发布轨道:同样经 Get-ClientEntryMember 读,缺成员、空串或 stable = 不写(C++ 不设即 stable)。区分大小写(-cnotin):
	# C++ 只认小写,大写会让进程拒启。
	$releaseTrack = [string](Get-ClientEntryMember -Object $PodCommon -Path @('ReleaseTrack'))
	if (-not [string]::IsNullOrEmpty($releaseTrack)) {
		if ($releaseTrack -cnotin $contract.ReleaseTracks) {
			throw "Get-ClientEntryNodeBaseEnv: PodCommon.ReleaseTrack only accepts lowercase $($contract.ReleaseTracks -join ' / ') (empty = do not write $($contract.ReleaseTrackEnv)), got '$releaseTrack'."
		}
		if ($releaseTrack -ceq 'canary') {
			$entries += @{ Name = $contract.ReleaseTrackEnv; Value = $releaseTrack }
		}
	}
	# 部署构建标识:同样经 Get-ClientEntryMember 读,缺成员或空串 = 不写(C++ 的 NodeInfo.build 为空 = 没上报)。
	# 工作负载修订跟着构建标识一起写(经 downward API 取 Pod 标签),C++ 把两者拼成 NodeInfo.build:同一个镜像只改配置或
	# rollout restart 时构建标识不变、修订会变,已经换好的那一代 Pod 才分得出来。没有构建标识时不写,生成物与不传时逐字相同。
	$buildLabel = [string](Get-ClientEntryMember -Object $PodCommon -Path @('BuildLabel'))
	if (-not [string]::IsNullOrWhiteSpace($buildLabel)) {
		$entries += @{ Name = $contract.BuildLabelEnv; Value = $buildLabel }
		if (-not [string]::IsNullOrEmpty($RevisionLabelKey)) {
			$entries += @{ Name = $contract.PodRevisionEnv; FieldPath = "metadata.labels['$RevisionLabelKey']" }
		}
	}
	# 小游戏 WebSocket 入口的基地址:同样经 Get-ClientEntryMember 读,缺成员或空串 = 不写(节点不自报 client_ws_url)。
	# 形状与 C++ client_endpoint::ParseWsBaseUrl 同口径(那边不合法即拒绝启动):wss:// 或 ws:// 开头,其后只有主机、端口、路径用到的字符。
	$clientWsBaseUrl = [string](Get-ClientEntryMember -Object $PodCommon -Path @('ClientWsBaseUrl'))
	if (-not [string]::IsNullOrEmpty($clientWsBaseUrl)) {
		if ($clientWsBaseUrl -cnotmatch '^wss?://[A-Za-z0-9][A-Za-z0-9._:/-]*$') {
			throw "Get-ClientEntryNodeBaseEnv: PodCommon.ClientWsBaseUrl must look like wss://host[:port][/path] without query, fragment or whitespace (empty = do not write $($contract.ClientWsBaseUrlEnv)), got '$clientWsBaseUrl'."
		}
		$entries += @{ Name = $contract.ClientWsBaseUrlEnv; Value = $clientWsBaseUrl }
	}
	# 连接准入覆盖变量(PodCommon.ConnectionAdmissionEnv,k8s_deploy.ps1 按角色给):缺成员或空表 = 不写。校验放在这里而不是打包处,
	# 理由同上:这是值写进 YAML 的唯一入口。名字只收契约的两组名单,值的形状与 Resolve-ClientEntryConnectionAdmissionEnv 同一判据。
	$connectionAdmission = Get-ClientEntryMember -Object $PodCommon -Path @('ConnectionAdmissionEnv')
	if ($null -ne $connectionAdmission) {
		$admissionNames = $contract.GateConnectionAdmissionEnvNames + $contract.BattleConnectionAdmissionEnvNames
		foreach ($name in @($connectionAdmission.Keys)) {
			$value = [string]$connectionAdmission[$name]
			if ([string]$name -cnotin $admissionNames -or -not (Test-ClientEntryConnectionAdmissionValue -Value $value)) {
				throw "Get-ClientEntryNodeBaseEnv: PodCommon.ConnectionAdmissionEnv only accepts the contract's connection admission variables with positive decimal values, got '$name=$value'."
			}
			$entries += @{ Name = [string]$name; Value = $value }
		}
	}
	# 经 Secret 注入的附加 env(PodCommon.SecretEnv,New-ClientEntryPodCommon 打包时已校验):缺成员或空列表 = 不写。
	foreach ($secretEntry in @(Get-ClientEntryMember -Object $PodCommon -Path @('SecretEnv'))) {
		if ($null -eq $secretEntry) { continue }
		$entries += @{ Name = [string]$secretEntry.Name; SecretName = [string]$secretEntry.SecretName; SecretKey = [string]$secretEntry.SecretKey }
	}
	foreach ($extraEntry in @(Get-ClientEntryMember -Object $PodCommon -Path @('ExtraMainEnv'))) {
		if ($null -eq $extraEntry) { continue }
		$entries += $extraEntry
	}
	return ,$entries
}

# 金丝雀 Pod 的轨道标签行(契约 ReleaseTrackPodLabel),接在调用方 Pod 模板 labels 段最后一行之后(带前导换行)。
# 与 Get-ClientEntryNodeBaseEnv 写 MMORPG_RELEASE_TRACK 同一判据:只有 canary 才写,缺成员、空串或 stable 返回空串(生成物逐字不变)。
# 取值校验在 Get-ClientEntryNodeBaseEnv,同一个 PodCommon 两处都会走到。用在 gate 的 StatefulSet(金丝雀 zone)与 battle 的 Agones Fleet
# (infra-up -CanaryBattleReplicas 的金丝雀 battle 池);hostPort 形态的 battle 不支持金丝雀池,不用。
function Get-ClientEntryReleaseTrackPodLabelLine {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][string]$ItemIndent
	)
	$releaseTrack = [string](Get-ClientEntryMember -Object $PodCommon -Path @('ReleaseTrack'))
	if ($releaseTrack -cne 'canary') {
		return ''
	}
	return "`n${ItemIndent}$((Get-ClientEntryContract).ReleaseTrackPodLabel): canary"
}

# PodCommon.MetricsPort;缺成员或非正数按 0(不开)。
function Get-ClientEntryMetricsPort {
	param([Parameter(Mandatory = $true)]$PodCommon)
	$raw = Get-ClientEntryMember -Object $PodCommon -Path @('MetricsPort')
	if ($null -eq $raw) {
		return 0
	}
	$port = [int]$raw
	if ($port -lt 0 -or $port -gt 65535) {
		throw "Get-ClientEntryMetricsPort: PodCommon.MetricsPort 必须在 0..65535,实际 $port。"
	}
	return $port
}

# C++ 主容器的 resources 段(PodCommon.ResourceRequests),接在调用方 imagePullPolicy 那一行之后(带前导换行)。缺成员或为空时返回空串,
# 生成物与引入前逐字相同。只写 requests、不写 limits,取值与理由在 k8s_deploy.ps1 Get-CppNodeResourceRequests;
# 那个脚本自己的两个模板也用本函数渲染(传 @{ ResourceRequests = ... } 当 PodCommon),格式与校验只有这一份。-KeyIndent = 容器键所在缩进。
function Get-ClientEntryResourcesYaml {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][string]$KeyIndent
	)
	$requests = Get-ClientEntryMember -Object $PodCommon -Path @('ResourceRequests')
	if ($null -eq $requests) {
		return ''
	}
	$cpu = [string](Get-ClientEntryMember -Object $requests -Path @('Cpu'))
	$memory = [string](Get-ClientEntryMember -Object $requests -Path @('Memory'))
	# K8s quantity 的一个子集:cpu 写整核或毫核,memory 写 Mi / Gi。写错要到 apply 才报错,不如渲染时就拒。
	if ($cpu -cnotmatch '^[1-9][0-9]*m?$' -or $memory -cnotmatch '^[1-9][0-9]*(Mi|Gi)$') {
		throw "Get-ClientEntryResourcesYaml: PodCommon.ResourceRequests needs Cpu like 1 or 500m and Memory like 512Mi or 1Gi, got cpu='$cpu' memory='$memory'."
	}
	return "`n${KeyIndent}resources:`n${KeyIndent}  requests:`n${KeyIndent}    cpu: $cpu`n${KeyIndent}    memory: $memory"
}

# 客户端面 C++ 节点(gate、battle)的 Pod 级 safe sysctl(准入设计 P1-5「safe sysctl」),接在调用方 terminationGracePeriodSeconds
# 那一行之后(带前导换行)。只作用于本 Pod 的网络命名空间(含 sidecar),不动节点。取值与推导见 docs/design/gate-connection-admission-control.md P1-5:
#   - tcp_keepalive_time / intvl / probes = 120 / 10 / 6:空闲连接 120 秒起探、每 10 秒一探、6 次不回就断,真死的对端约 3 分钟回收
#     (内核缺省 7200 / 75 / 9 要 2 小时 11 分)。muduo 每条 TcpConnection 都开 SO_KEEPALIVE;客户端连接应用层已有握手期限与心跳,
#     这一道兜的是应用层不跟踪的连接(节点间长连接、sidecar 的出站连接)。
#   - tcp_rmem / tcp_wmem 只把上限压到 512KB(内核缺省 6MB / 4MB),最小值与初始值照内核缺省:对端不读或本端 loop 卡住时,
#     单连接内核缓冲最多 512KB(cgroup v2 下算进 Pod 内存);512KB 窗口在 200ms 往返下单连接仍有 1MB/s 以上,远超游戏流量。
# 这五项进 Kubernetes safe sysctl 的版本:keepalive 1.29、收发缓冲 1.32,节点内核 ≥ 4.15;本仓钉的 Agones 1.58 只支持 1.33~1.35。
# 不给 scene:scene 没有客户端连接。-KeyIndent = Pod spec 键所在缩进;模板用制表符缩进的调用方照传制表符,换算成空格由调用方统一做。
function Get-ClientFacingPodSysctlsYaml {
	param([Parameter(Mandatory = $true)][string]$KeyIndent)
	$sysctls = [ordered]@{
		'net.ipv4.tcp_keepalive_time'   = '120'
		'net.ipv4.tcp_keepalive_intvl'  = '10'
		'net.ipv4.tcp_keepalive_probes' = '6'
		'net.ipv4.tcp_rmem'             = '4096 131072 524288'
		'net.ipv4.tcp_wmem'             = '4096 16384 524288'
	}
	$lines = @("${KeyIndent}securityContext:", "${KeyIndent}  sysctls:")
	foreach ($name in $sysctls.Keys) {
		$lines += "${KeyIndent}    - name: $name"
		$lines += "${KeyIndent}      value: `"$($sysctls[$name])`""
	}
	return "`n" + ($lines -join "`n")
}

# C++ /metrics 出口的容器端口项,接在调用方 ports 列表最后一项之后(带前导换行)。端口为 0 时返回空串,生成物与引入前逐字相同。
# -ItemIndent = 列表项「- containerPort:」所在缩进。
function Get-ClientEntryMetricsPortYaml {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][string]$ItemIndent
	)
	$port = Get-ClientEntryMetricsPort -PodCommon $PodCommon
	if ($port -le 0) {
		return ''
	}
	return "`n$ItemIndent- containerPort: $port`n$ItemIndent  name: $((Get-ClientEntryContract).CppMetricsPortName)"
}

# 启动脚本主体:建日志目录 → 日志清理循环 → 启动命令(与 New-NodeDeploymentYaml 的 args 同形)。
function Get-ClientEntryStartScript {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][string]$StartCommand
	)
	return "mkdir -p /app/bin/logs/cpp_nodes && $($PodCommon.LogPrunerCommand)$StartCommand"
}

function Get-ClientEntryVolumeMountYaml {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][string]$ItemIndent
	)
	$k = $ItemIndent + '  '
	$text = (@(
		"$ItemIndent- name: node-config", "${k}mountPath: /app/bin/etc", "${k}readOnly: true",
		"$ItemIndent- name: node-logs", "${k}mountPath: /app/bin/logs"
	) -join "`n")
	$extraMount = [string](Get-ClientEntryMember -Object $PodCommon -Path @('ExtraMainVolumeMountYaml'))
	if (-not [string]::IsNullOrWhiteSpace($extraMount)) {
		$text += "`n" + (Add-ClientEntryIndent -Text $extraMount -Indent $ItemIndent)
	}
	return $text
}

function Get-ClientEntryPodVolumeYaml {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][string]$ConfigMapName,
		[Parameter(Mandatory = $true)][string]$ItemIndent
	)
	$k = $ItemIndent + '  '
	$text = (@(
		"$ItemIndent- name: node-config", "${k}configMap:", "${k}  name: $ConfigMapName",
		"$ItemIndent- name: node-logs", "${k}emptyDir: { sizeLimit: $($PodCommon.LogVolumeSizeLimit) }"
	) -join "`n")
	if ($PodCommon.SidecarEnabled) {
		$text += "`n" + (Add-ClientEntryIndent -Text $PodCommon.SidecarVolumeYaml -Indent $ItemIndent)
	}
	$extraVol = [string](Get-ClientEntryMember -Object $PodCommon -Path @('ExtraVolumeYaml'))
	if (-not [string]::IsNullOrWhiteSpace($extraVol)) {
		$text += "`n" + (Add-ClientEntryIndent -Text $extraVol -Indent $ItemIndent)
	}
	return $text
}

# 日志 sidecar 的 initContainers 片段。KeyIndent = Pod 模板里 metadata / spec 子键所在的列
# (apps/v1 为 6 个空格,Fleet 为 10 个空格)。sidecar 放 initContainers + restartPolicy: Always(原生 sidecar),
# 理由见 k8s_deploy.ps1 New-CppLogSidecarContainerYaml。它的配置指纹注解不在这里:同一个 Pod 模板只能有一个
# annotations: 段,与其它 Pod 模板注解一起由 Get-ClientEntryPodAnnotationBlock 写出。
function Get-ClientEntrySidecarBlocks {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][string]$KeyIndent
	)
	$initItems = @()
	if ($PodCommon.SidecarEnabled) {
		$initItems += (Add-ClientEntryIndent -Text $PodCommon.SidecarContainerYaml -Indent ($KeyIndent + '  '))
	}
	$extraInit = [string](Get-ClientEntryMember -Object $PodCommon -Path @('ExtraInitContainerYaml'))
	if (-not [string]::IsNullOrWhiteSpace($extraInit)) {
		$initItems += (Add-ClientEntryIndent -Text $extraInit -Indent ($KeyIndent + '  '))
	}
	if ($initItems.Count -eq 0) {
		return [pscustomobject]@{ InitBlock = '' }
	}
	return [pscustomobject]@{
		InitBlock = "`n${KeyIndent}initContainers:`n" + ($initItems -join "`n")
	}
}

<#
.SYNOPSIS
	Pod 模板 metadata 下的 annotations 段(含前导换行),按 -Annotations 的迭代顺序逐条写出;一条都没有时返回空串,
	模板与不带注解时逐字相同。本库三个生成器与 k8s_deploy.ps1 的 New-NodeDeploymentYaml / New-SceneFleetYaml 共用。

.DESCRIPTION
	KeyIndent = Pod 模板里 metadata / spec 子键所在的列(apps/v1 为 6 个空格,Fleet 为 10 个空格)。
	同一个 Pod 模板只能有一个 annotations: 段(重复键的 YAML 各解析器行为不一),多条注解必须经这里一次写出。
	值一律经 ConvertTo-ClientEntryYamlString 加双引号:12 位十六进制可能全是数字或形如 1e5,不加引号会被解析成数字,API server 拒收。
	校验口径同 k8s_deploy.ps1 的 Add-PodTemplateAnnotation:键必须是「小写 DNS 前缀/名字」形状;值非空、不含控制字符
	(换行会把 YAML 写坏;制表符会被 k8s_deploy.ps1 的 Invoke-KubectlWithInputFile 换成 4 个空格,值被静默改掉)。
#>
function ConvertTo-ClientEntryPodAnnotationBlock {
	param(
		[AllowNull()][System.Collections.IDictionary]$Annotations = $null,
		[Parameter(Mandatory = $true)][string]$KeyIndent
	)
	if ($null -eq $Annotations -or $Annotations.Count -eq 0) { return '' }
	$lines = @("${KeyIndent}annotations:")
	foreach ($key in $Annotations.Keys) {
		$name = [string]$key
		$value = [string]$Annotations[$key]
		if ($name -cnotmatch '^[a-z0-9]([a-z0-9.-]*[a-z0-9])?/[a-z0-9]([a-z0-9._-]*[a-z0-9])?$') {
			throw "ConvertTo-ClientEntryPodAnnotationBlock: 注解键 '$name' 不是「小写 DNS 前缀/名字」形状,拒绝渲染。"
		}
		if ([string]::IsNullOrEmpty($value)) {
			throw "ConvertTo-ClientEntryPodAnnotationBlock: 注解 $name 的值为空,拒绝渲染。"
		}
		if ($value -match '\p{Cc}') {
			throw "ConvertTo-ClientEntryPodAnnotationBlock: 注解 $name 的值含换行、制表符或其它控制字符,拒绝渲染。"
		}
		$lines += "${KeyIndent}  ${name}: $(ConvertTo-ClientEntryYamlString -Value $value)"
	}
	return "`n" + ($lines -join "`n")
}

# 本库三个 C++ 节点生成器的 annotations 段:日志 sidecar 配置指纹(开 sidecar 时)在前,PodCommon.PodAnnotations 按序在后;
# 两者都没有时返回空串。sidecar 指纹让「只改 Alloy 配置」也能触发滚动(理由见 k8s_deploy.ps1 Get-CppLogSidecarConfigHash)。
function Get-ClientEntryPodAnnotationBlock {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][string]$KeyIndent
	)
	$sidecarHashKey = 'mmorpg.io/cpp-log-sidecar-config-hash'
	$annotations = [ordered]@{}
	if ($PodCommon.SidecarEnabled) {
		$annotations[$sidecarHashKey] = $PodCommon.SidecarConfigHash
	}
	# 经 Get-ClientEntryMember 读:调用方自己拼的 PodCommon 可能没有这个成员(缺席 = 空表)。
	$extra = Get-ClientEntryMember -Object $PodCommon -Path @('PodAnnotations')
	if ($null -ne $extra) {
		foreach ($key in $extra.Keys) {
			if ($annotations.Contains($key)) {
				throw "Get-ClientEntryPodAnnotationBlock: PodAnnotations 里的 $key 与日志 sidecar 配置指纹注解重名,拒绝渲染。"
			}
			$annotations[$key] = $extra[$key]
		}
	}
	return ConvertTo-ClientEntryPodAnnotationBlock -Annotations $annotations -KeyIndent $KeyIndent
}

# ─────────────────────────────────────────────────────────────────
# 4. gate(external):StatefulSet + 每序号 Service + headless + PDB(D87 / D88 / D89)
# ─────────────────────────────────────────────────────────────────

<#
.SYNOPSIS
	gate StatefulSet(external 模式)。容器定义沿用 New-NodeDeploymentYaml 的 gate 分支:
	POD_IP、RPC_PORT、GATE_CLIENT_RPC_ROUTER、卷、日志 sidecar、tcpSocket 就绪探针。

.DESCRIPTION
	与 Deployment 版的差别:
	  - podManagementPolicy: Parallel —— 序号只用来算地址,不需要按序启动。
	  - updateStrategy: OnDelete —— gate 有长连接,滚动一律走 k8s_gate_drain.ps1(标 draining → 等 drained → 删 Pod);
	    apply 新模板不会自动重建任何 Pod。
	  - 追加 POD_NAME / HOST_IP / CLIENT_ENDPOINT_SOURCE=static / CLIENT_ENDPOINT_REQUIRED=1 与生成器内部 env
	    (GATE_CLIENT_HOST_TEMPLATE / CLIENT_PUBLIC_HOST / GATE_CLIENT_PORT_MODE / GATE_NODE_PORT_BASE | GATE_CLIENT_PORT,
	    C++ 不读),启动 shell 前缀由它们算出 CLIENT_ENDPOINT_HOST / PORT。
	  - args 改用块标量:地址片段含双引号,塞进流式标量要层层转义。
	两种形态共有的会话身份签名私钥(契约 InternalAuthSecretEnv,secretKeyRef 到 InternalAuthSecretName)与验证方公钥列表
	(契约 InternalAuthPublicKeysEnv,明文)同样写在这里:私钥缺失或与公钥列表不配对,gate 拒绝启动。
	Secret 由 k8s_deploy.ps1 Apply-Zone 先于本清单建好。
	副本数取自 Plan.Ordinals 的个数,与每序号 Service 同源。
#>
function New-GateStatefulSetYaml {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		# Resolve-GateClientEndpointPlan 的返回值。
		[Parameter(Mandatory = $true)]$Plan,
		[Parameter(Mandatory = $true)][ValidateRange(1, 65535)][int]$RpcPort,
		[Parameter(Mandatory = $true)][string]$StartCommand,
		[Parameter(Mandatory = $true)][string]$ConfigMapName,
		# 原样写进 GATE_CLIENT_RPC_ROUTER(k8s_deploy.ps1 -GateRouterMode,D75 默认 "1")。
		[Parameter(Mandatory = $true)][ValidateSet('0', '1')][string]$GateRouterMode,
		# 验证方公钥列表(k8s_deploy.ps1 Initialize-InjectedSecrets 解析出的 MMORPG_INTERNAL_AUTH_PUBLIC_KEYS)。
		# gate 启动时核对自己的私钥配对的公钥在列表里,所以 gate 也要带这一份。
		[Parameter(Mandatory = $true)][string]$InternalAuthPublicKeys,
		[ValidateRange(0, 3600)][int]$TerminationGracePeriodSeconds = 30
	)

	$contract = Get-ClientEntryContract
	$replicas = @($Plan.Ordinals).Count

	# StatefulSet 的 Pod 带 controller-revision-hash:逐台换 gate 时,已重建的 Pod 与还没换的 Pod 修订不同(哪怕镜像没变)。
	$envEntries = Get-ClientEntryNodeBaseEnv -PodCommon $PodCommon -RpcPort $RpcPort -RevisionLabelKey 'controller-revision-hash'
	$envEntries += @(
		@{ Name = 'GATE_CLIENT_RPC_ROUTER'; Value = $GateRouterMode },
		@{ Name = $contract.InternalAuthSecretEnv; SecretName = $contract.InternalAuthSecretName; SecretKey = $contract.InternalAuthSecretKey },
		@{ Name = $contract.InternalAuthPublicKeysEnv; Value = $InternalAuthPublicKeys },
		@{ Name = 'POD_NAME'; FieldPath = 'metadata.name' },
		@{ Name = 'HOST_IP'; FieldPath = 'status.hostIP' },
		@{ Name = $contract.ClientEndpointSourceEnv; Value = $contract.ClientEndpointSourceStatic },
		@{ Name = $contract.ClientEndpointRequiredEnv; Value = '1' },
		@{ Name = $contract.GateClientHostTemplateEnv; Value = $Plan.HostTemplate },
		@{ Name = $contract.GateClientPublicHostEnv; Value = $Plan.PublicHost },
		@{ Name = $contract.GateClientPortModeEnv; Value = $Plan.PortMode }
	)
	if ($Plan.PortMode -eq $contract.GateClientPortModeNodePort) {
		$envEntries += @{ Name = $contract.GateNodePortBaseEnv; Value = [string]$Plan.NodePortBase }
	}
	else {
		$envEntries += @{ Name = $contract.GateClientPortEnv; Value = [string]$Plan.ClientPort }
	}

	$startScript = (Get-GateClientEndpointShellPrefix).TrimEnd() + "`n" + (Get-ClientEntryStartScript -PodCommon $PodCommon -StartCommand $StartCommand)
	$argsBlock = Add-ClientEntryIndent -Text $startScript -Indent '              '
	$envBlock = Get-ClientEntryEnvYaml -Entries $envEntries -ItemIndent '            '
	$mountBlock = Get-ClientEntryVolumeMountYaml -PodCommon $PodCommon -ItemIndent '            '
	$volumeBlock = Get-ClientEntryPodVolumeYaml -PodCommon $PodCommon -ConfigMapName $ConfigMapName -ItemIndent '        '
	$sidecar = Get-ClientEntrySidecarBlocks -PodCommon $PodCommon -KeyIndent '      '
	# OnDelete:注解(含 zone Redis 口令指纹)变了也不会自动重建 Pod,按 k8s_gate_drain.ps1 逐个排空删 Pod 才换上新模板。
	$annotationBlock = Get-ClientEntryPodAnnotationBlock -PodCommon $PodCommon -KeyIndent '      '
	$releaseTrackLabelLine = Get-ClientEntryReleaseTrackPodLabelLine -PodCommon $PodCommon -ItemIndent '        '

	# 就绪探针同 Deployment 版(推导见 New-NodeDeploymentYaml):gate 只有 RpcPort 一个监听口,不加 startup / liveness。
	return ConvertTo-ClientEntryLf -Text @"
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: gate
spec:
  serviceName: $($contract.GateHeadlessServiceName)
  replicas: $replicas
  podManagementPolicy: Parallel
  updateStrategy:
    type: OnDelete
  selector:
    matchLabels:
      app: gate
  template:
    metadata:$annotationBlock
      labels:
        app: gate$releaseTrackLabelLine
    spec:
      terminationGracePeriodSeconds: $TerminationGracePeriodSeconds$(Get-ClientFacingPodSysctlsYaml -KeyIndent '      ')$($sidecar.InitBlock)
      containers:
        - name: gate
          image: $($PodCommon.Image)
          imagePullPolicy: $($PodCommon.ImagePullPolicy)$(Get-ClientEntryResourcesYaml -PodCommon $PodCommon -KeyIndent '          ')
          workingDir: /app/bin
          command: ["/bin/sh", "-lc"]
          args:
            - |
$argsBlock
          env:
$envBlock
          volumeMounts:
$mountBlock
          ports:
            - containerPort: $RpcPort
              name: rpc$(Get-ClientEntryMetricsPortYaml -PodCommon $PodCommon -ItemIndent '            ')
          readinessProbe:
            tcpSocket:
              port: $RpcPort
            periodSeconds: 5
            failureThreshold: 3
      volumes:
$volumeBlock
"@
}

<#
.SYNOPSIS
	每序号 Service gate-<i>,多份用 "---" 连接;副本数为 0 时返回空串(调用方跳过 apply)。

.DESCRIPTION
	selector 带 statefulset.kubernetes.io/pod-name,只命中同序号的 Pod,所以 gate 自报的 nodePort
	一定落到自己身上 —— 这是票据不被 token_gate_node_mismatch 拒绝的前提(D90 的反面)。
	externalTrafficPolicy 默认 Local(D89):保留客户端源 IP;Cluster 会 SNAT,preflight 打警告。
	NodePort 形态写死 nodePort = base + 序号;LoadBalancer 不写 nodePort(由集群分配,客户端不用它),
	配了模板时加 external-dns 注解。
	gRPC(18000 + 30000)在 gate 上本来就没有监听,这里也绝不暴露。
#>
function New-GateOrdinalServicesYaml {
	param(
		[Parameter(Mandatory = $true)]$Plan,
		[ValidateSet('Local', 'Cluster')][string]$ExternalTrafficPolicy = 'Local'
	)

	$contract = Get-ClientEntryContract
	# 规范大小写(约定 7):Service.spec.type 与 externalTrafficPolicy 都是区分大小写的 K8s 枚举。
	$serviceType = ConvertTo-ClientEntryCanonicalName -Value ([string]$Plan.ServiceType) -Allowed @('NodePort', 'LoadBalancer')
	if ($null -eq $serviceType) {
		throw "New-GateOrdinalServicesYaml: Plan.ServiceType '$($Plan.ServiceType)' 不是 NodePort / LoadBalancer(请用 Resolve-GateClientEndpointPlan 生成 Plan)。"
	}
	$trafficPolicy = ConvertTo-ClientEntryCanonicalName -Value $ExternalTrafficPolicy -Allowed @('Local', 'Cluster')
	$docs = @()
	foreach ($ordinal in @($Plan.Ordinals)) {
		$annotationBlock = ''
		if (-not [string]::IsNullOrEmpty($ordinal.ExternalDnsHostname)) {
			$annotationBlock = "`n  annotations:`n    $($contract.ExternalDnsHostnameKey): $(ConvertTo-ClientEntryYamlString -Value $ordinal.ExternalDnsHostname)"
		}
		$nodePortLine = ''
		if ($Plan.PortMode -eq $contract.GateClientPortModeNodePort) {
			$nodePortLine = "`n      nodePort: $($ordinal.NodePort)"
		}
		$docs += @"
apiVersion: v1
kind: Service
metadata:
  name: $($ordinal.ServiceName)
  labels:
    app: gate
    $($contract.GateOrdinalLabelKey): "$($ordinal.Ordinal)"$annotationBlock
spec:
  type: $serviceType
  externalTrafficPolicy: $trafficPolicy
  selector:
    app: gate
    statefulset.kubernetes.io/pod-name: $($ordinal.PodName)
  ports:
    - name: tcp-gate
      protocol: TCP
      port: $($Plan.ServicePort)
      targetPort: rpc$nodePortLine
"@
	}
	return (ConvertTo-ClientEntryLf -Text ($docs -join "`n---`n"))
}

<#
.SYNOPSIS
	StatefulSet 要求的 governing Service(spec.serviceName)。只给 Pod 提供稳定 DNS,客户端与 login 都不用它。
#>
function New-GateHeadlessServiceYaml {
	param([Parameter(Mandatory = $true)][ValidateRange(1, 65535)][int]$ServicePort)

	$contract = Get-ClientEntryContract
	return ConvertTo-ClientEntryLf -Text @"
apiVersion: v1
kind: Service
metadata:
  name: $($contract.GateHeadlessServiceName)
  labels:
    app: gate
spec:
  clusterIP: None
  selector:
    app: gate
  ports:
    - name: tcp-gate
      protocol: TCP
      port: $ServicePort
      targetPort: rpc
"@
}

<#
.SYNOPSIS
	gate PDB,maxUnavailable: 0(D87)。

.DESCRIPTION
	代价(ingress_final §7):它会挡住 kubectl drain 与 cluster-autoscaler 对 gate 所在节点的驱逐 ——
	这是有意的:驱逐 = 整台 gate 踢人。维护节点前先用 k8s_gate_drain.ps1 排空并删 Pod。
	切回 podip(Deployment)时必须删掉它(Get-GateObsoleteResources),否则它会挡住 Deployment 版 gate 的驱逐。
#>
function New-GatePdbYaml {
	$contract = Get-ClientEntryContract
	return ConvertTo-ClientEntryLf -Text @"
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: $($contract.GatePdbName)
  labels:
    app: gate
spec:
  maxUnavailable: 0
  selector:
    matchLabels:
      app: gate
"@
}

# ─────────────────────────────────────────────────────────────────
# 5. battle:Agones Fleet(D81–D84)与 hostPort Deployment(D86)
# ─────────────────────────────────────────────────────────────────

<#
.SYNOPSIS
	battle 的 agones.dev/v1 Fleet(infra namespace,-BattleOrchestrator agones)。

.DESCRIPTION
	- spec.ports 只列 name: client、portPolicy: Dynamic、containerPort = RpcPort(20000)。Agones 会把这个端口
	  注入容器,所以容器自己的 ports **只写 gRPC(RpcPort + 30000)** —— 重复声明 20000 会触发端口重复校验;
	  gRPC 永不进 hostPort / nodePort / Agones ports,也不开 hostNetwork(D81)。
	- allocationOverflow 打排空标签(D83):滚动或缩容时旧的 Allocated 实例被打上 mmorpg.io/drain=true,
	  进程读到后拒绝新房间、打完现有房间回 Ready,由 Fleet 回收。
	- eviction.safe: Never:在打的房间不被驱逐(代价:挡 kubectl drain,按手册先打排空标签)。
	- health 取 Resolve-BattleFleetHealth 的结果(预算推导见该函数)。
	- 不加任何 K8s 探针:Agones 给 GameServer Pod 写死 restartPolicy: Never,会杀容器的探针等于销毁整个
	  GameServer;就绪交给 SDK 的 Ready / Health(同 New-SceneFleetYaml)。
	- env:AGONES_ENABLED=1;CLIENT_ENDPOINT_SOURCE = agones(external)| none(podip)。
	  external 时 CLIENT_ENDPOINT_REQUIRED=1,给了 -ClientPublicHost 才写 CLIENT_ENDPOINT_HOST(覆盖
	  Agones status.address,kind 填 127.0.0.1);**永不写 CLIENT_ENDPOINT_PORT**(agones 来源下设置即致命)。
	  podip 时 HOST / PORT / REQUIRED 一个都不写(SOURCE=none 时带了会打常态 WARN,2b §3)。
	- Pod 显式 serviceAccountName: agones-sdk(RBAC 由 New-AgonesSdkRbacYaml 在同一 namespace 先建)。
#>
function New-BattleFleetYaml {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][ValidateRange(0, 65535)][int]$Replicas,
		# C++ 非 gate TCP 合法区间 20000..35535,gRPC = TCP + 30000 不越界。
		[Parameter(Mandatory = $true)][ValidateRange(20000, 35535)][int]$RpcPort,
		[Parameter(Mandatory = $true)][string]$StartCommand,
		[Parameter(Mandatory = $true)][string]$ConfigMapName,
		[Parameter(Mandatory = $true)][ValidateSet('podip', 'external')][string]$ClientEntryMode,
		# Resolve-BattleFleetHealth 的返回值。
		[Parameter(Mandatory = $true)]$Health,
		# k8s_deploy.ps1 Get-ImageBuildLabel -Image $NodeImage 的结果。
		[Parameter(Mandatory = $true)][string]$BuildLabel,
		[AllowEmptyString()][string]$ClientPublicHost = '',
		[ValidateRange(0, 3600)][int]$TerminationGracePeriodSeconds = 30
	)

	$contract = Get-ClientEntryContract
	$grpcPort = $RpcPort + $contract.GrpcPortOffset
	$buildValue = ConvertTo-ClientEntryYamlString -Value $BuildLabel

	$envEntries = Get-ClientEntryNodeBaseEnv -PodCommon $PodCommon -RpcPort $RpcPort
	$envEntries += @{ Name = 'AGONES_ENABLED'; Value = '1' }
	if ($ClientEntryMode -eq 'external') {
		$envEntries += @{ Name = $contract.ClientEndpointSourceEnv; Value = $contract.ClientEndpointSourceAgones }
		if (-not [string]::IsNullOrWhiteSpace($ClientPublicHost)) {
			$envEntries += @{ Name = $contract.ClientEndpointHostEnv; Value = $ClientPublicHost }
		}
		$envEntries += @{ Name = $contract.ClientEndpointRequiredEnv; Value = '1' }
	}
	else {
		$envEntries += @{ Name = $contract.ClientEndpointSourceEnv; Value = $contract.ClientEndpointSourceNone }
	}

	$argsValue = ConvertTo-ClientEntryYamlString -Value (Get-ClientEntryStartScript -PodCommon $PodCommon -StartCommand $StartCommand)
	$envBlock = Get-ClientEntryEnvYaml -Entries $envEntries -ItemIndent '                '
	$mountBlock = Get-ClientEntryVolumeMountYaml -PodCommon $PodCommon -ItemIndent '                '
	$volumeBlock = Get-ClientEntryPodVolumeYaml -PodCommon $PodCommon -ConfigMapName $ConfigMapName -ItemIndent '            '
	$sidecar = Get-ClientEntrySidecarBlocks -PodCommon $PodCommon -KeyIndent '          '
	$annotationBlock = Get-ClientEntryPodAnnotationBlock -PodCommon $PodCommon -KeyIndent '          '
	# 金丝雀 battle 池(PodCommon.ReleaseTrack = canary)的轨道标签:GameServer 模板与它的 Pod 模板两层,Fleet 自己的 labels 不加;stable 是空串。
	$gameServerTrackLabel = Get-ClientEntryReleaseTrackPodLabelLine -PodCommon $PodCommon -ItemIndent '        '
	$podTrackLabel = Get-ClientEntryReleaseTrackPodLabelLine -PodCommon $PodCommon -ItemIndent '            '

	# container: battle 始终显式写出:原生 sidecar 在 initContainers 里,但将来再加普通容器时不写这行 Fleet 会被拒。
	return ConvertTo-ClientEntryLf -Text @"
apiVersion: agones.dev/v1
kind: Fleet
metadata:
  name: battle
  labels:
    app: battle
    mmorpg.io/role: battle
    mmorpg.io/build: $buildValue
spec:
  replicas: $Replicas
  scheduling: Packed
  strategy:
    type: RollingUpdate
  allocationOverflow:
    labels:
      $($contract.DrainLabelKey): "true"
  template:
    metadata:
      labels:
        app: battle
        mmorpg.io/role: battle
        mmorpg.io/build: $buildValue$gameServerTrackLabel
    spec:
      container: battle
      ports:
        - name: $($contract.AgonesClientPortName)
          portPolicy: Dynamic
          containerPort: $RpcPort
          protocol: TCP
      health:
        disabled: false
        initialDelaySeconds: $($Health.InitialDelaySeconds)
        periodSeconds: $($Health.PeriodSeconds)
        failureThreshold: $($Health.FailureThreshold)
      eviction:
        safe: Never
      template:
        metadata:$annotationBlock
          labels:
            app: battle
            mmorpg.io/role: battle
            mmorpg.io/build: $buildValue$podTrackLabel
        spec:
          serviceAccountName: $($contract.AgonesSdkServiceAccount)
          terminationGracePeriodSeconds: $TerminationGracePeriodSeconds$(Get-ClientFacingPodSysctlsYaml -KeyIndent '          ')$($sidecar.InitBlock)
          containers:
            - name: battle
              image: $($PodCommon.Image)
              imagePullPolicy: $($PodCommon.ImagePullPolicy)$(Get-ClientEntryResourcesYaml -PodCommon $PodCommon -KeyIndent '              ')
              workingDir: /app/bin
              command: ["/bin/sh", "-lc"]
              args: [$argsValue]
              env:
$envBlock
              volumeMounts:
$mountBlock
              ports:
                - containerPort: $grpcPort
                  name: grpc$(Get-ClientEntryMetricsPortYaml -PodCommon $PodCommon -ItemIndent '                ')
          volumes:
$volumeBlock
"@
}

<#
.SYNOPSIS
	battle 的 Deployment + hostPort 形态(external + -BattleOrchestrator deployment),**只用于验证与回退**(D86)。

.DESCRIPTION
	- 只有客户端口 rpc(RpcPort = 20000)带 hostPort = RpcPort;gRPC(RpcPort + 30000)只写 containerPort,
	  永不进 hostPort。
	- 同一节点只能跑 1 个副本(hostPort 独占),且没有忙碌保护:滚动时在打的局直接作废。所以
	  strategy 取 maxSurge 0 / maxUnavailable 1 —— 新 Pod 不可能与旧 Pod 抢同一节点的 hostPort 而卡 Pending。
	  preflight 对 external + deployment 打警告。
	- CLIENT_ENDPOINT_SOURCE=static,端口 = hostPort;主机取 -ClientPublicHost,留空则取 $(HOST_IP)
	  (kubelet 依赖展开,HOST_IP 必须排在它之前)。REQUIRED=1:拿不到地址就拒签票,不回落 PodIP。
	- 探针沿用 New-NodeDeploymentYaml 的 battle 分支(startup 探客户端口 2s × 150,readiness 探 gRPC 口)。
	  gRPC 服务端(muduo_grpc)对不发 preface 的探针连接静默处理;停机排空期间监听已关,readiness 失败属预期
	  (grpc-muduo-transport.md §15.5.1 / §15.10)。
#>
function New-BattleHostPortDeploymentYaml {
	param(
		[Parameter(Mandatory = $true)]$PodCommon,
		[Parameter(Mandatory = $true)][ValidateRange(0, 65535)][int]$Replicas,
		[Parameter(Mandatory = $true)][ValidateRange(20000, 35535)][int]$RpcPort,
		[Parameter(Mandatory = $true)][string]$StartCommand,
		[Parameter(Mandatory = $true)][string]$ConfigMapName,
		[AllowEmptyString()][string]$ClientPublicHost = '',
		[ValidateRange(0, 3600)][int]$TerminationGracePeriodSeconds = 30
	)

	$contract = Get-ClientEntryContract
	$grpcPort = $RpcPort + $contract.GrpcPortOffset
	# 缺省值 $(HOST_IP) 是交给 kubelet 的依赖展开,不是 PowerShell 子表达式(契约里用单引号定义)。
	$clientHost = if ([string]::IsNullOrWhiteSpace($ClientPublicHost)) { $contract.BattleHostPortDefaultClientHost } else { $ClientPublicHost }

	# Deployment 的 Pod 带 pod-template-hash(与 k8s_deploy.ps1 New-NodeDeploymentYaml 同一个标签)。
	$envEntries = Get-ClientEntryNodeBaseEnv -PodCommon $PodCommon -RpcPort $RpcPort -RevisionLabelKey 'pod-template-hash'
	$envEntries += @(
		@{ Name = 'HOST_IP'; FieldPath = 'status.hostIP' },
		@{ Name = $contract.ClientEndpointSourceEnv; Value = $contract.ClientEndpointSourceStatic },
		@{ Name = $contract.ClientEndpointHostEnv; Value = $clientHost },
		@{ Name = $contract.ClientEndpointPortEnv; Value = [string]$RpcPort },
		@{ Name = $contract.ClientEndpointRequiredEnv; Value = '1' }
	)

	$argsValue = ConvertTo-ClientEntryYamlString -Value (Get-ClientEntryStartScript -PodCommon $PodCommon -StartCommand $StartCommand)
	$envBlock = Get-ClientEntryEnvYaml -Entries $envEntries -ItemIndent '            '
	$mountBlock = Get-ClientEntryVolumeMountYaml -PodCommon $PodCommon -ItemIndent '            '
	$volumeBlock = Get-ClientEntryPodVolumeYaml -PodCommon $PodCommon -ConfigMapName $ConfigMapName -ItemIndent '        '
	$sidecar = Get-ClientEntrySidecarBlocks -PodCommon $PodCommon -KeyIndent '      '
	$annotationBlock = Get-ClientEntryPodAnnotationBlock -PodCommon $PodCommon -KeyIndent '      '

	return ConvertTo-ClientEntryLf -Text @"
apiVersion: apps/v1
kind: Deployment
metadata:
  name: battle
spec:
  replicas: $Replicas
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxSurge: 0
      maxUnavailable: 1
  selector:
    matchLabels:
      app: battle
  template:
    metadata:$annotationBlock
      labels:
        app: battle
    spec:
      terminationGracePeriodSeconds: $TerminationGracePeriodSeconds$(Get-ClientFacingPodSysctlsYaml -KeyIndent '      ')$($sidecar.InitBlock)
      containers:
        - name: battle
          image: $($PodCommon.Image)
          imagePullPolicy: $($PodCommon.ImagePullPolicy)$(Get-ClientEntryResourcesYaml -PodCommon $PodCommon -KeyIndent '          ')
          workingDir: /app/bin
          command: ["/bin/sh", "-lc"]
          args: [$argsValue]
          env:
$envBlock
          volumeMounts:
$mountBlock
          ports:
            - containerPort: $RpcPort
              hostPort: $RpcPort
              name: rpc
            - containerPort: $grpcPort
              name: grpc$(Get-ClientEntryMetricsPortYaml -PodCommon $PodCommon -ItemIndent '            ')
          startupProbe:
            tcpSocket:
              port: $RpcPort
            periodSeconds: 2
            failureThreshold: 150
          readinessProbe:
            tcpSocket:
              port: $grpcPort
            periodSeconds: 5
      volumes:
$volumeBlock
"@
}

# ─────────────────────────────────────────────────────────────────
# 6. gateway HTTP 入口(D91)与 login 开发认证片段(2b §7)
# ─────────────────────────────────────────────────────────────────

<#
.SYNOPSIS
	gateway 的 networking.k8s.io/v1 Ingress,名 gateway,后端 gateway:8081。

.DESCRIPTION
	归属:与 gateway Deployment 同处,由 zone-up 在 zone namespace 里 apply(Ingress 只能引用同 namespace 的
	Service)。-IngressHost 可含 {zone},生成期渲染:多个 zone 各自部署 gateway 时,同一个 host 的 Ingress
	会被 ingress-nginx 准入拒绝(preflight 对此打警告)。
	启用 Ingress 必须同时给 gateway 配 gate.rate-limit.trusted-proxies(New-GatewayRateLimitYaml),
	否则所有玩家共用 Ingress controller 的那一个限流桶 —— preflight 对此报错。

	**只路由 /api(pathType Prefix)**:gateway:8081 上同时挂着 /admin/zones、/admin/whitelist、
	/admin/announcements 管理面和 /actuator 探针;把 "/" 整个放出集群等于把管理面交给公网,
	而管理面的唯一防线是一个 X-Admin-Key,AdminApiKeyFilter 又只按原始 URI 前缀判断。玩家面接口全在 /api 下
	(D91 验收的 /api/server-list、robot 的 /api/assign-gate),Prefix 按路径段匹配,/apix 之类不会命中。
	/admin 与 /actuator 只在集群内经 Service 访问。k8s_deploy.ps1 经 Secret 注入 admin.api-key(dev 档允许占位并告警,
	其它档缺密钥拒绝部署)与 Java 属主的 Filter 路径规范化都是纵深防御项,不能替代这里的收窄。
#>
function New-GatewayIngressYaml {
	param(
		[Parameter(Mandatory = $true)][string]$IngressHost,
		[AllowEmptyString()][string]$ZoneName = '',
		[AllowEmptyString()][string]$IngressClassName = 'nginx',
		[AllowEmptyString()][string]$TlsSecret = '',
		[string]$ServiceName = 'gateway',
		[ValidateRange(1, 65535)][int]$ServicePort = 8081
	)

	if ($IngressHost.Contains('{zone}') -and [string]::IsNullOrWhiteSpace($ZoneName)) {
		throw "-GatewayIngressHost 含 {zone},但没有给 -ZoneName,无法渲染。"
	}
	$contract = Get-ClientEntryContract
	$renderedHost = $IngressHost.Replace('{zone}', $ZoneName)
	$classLine = if ([string]::IsNullOrWhiteSpace($IngressClassName)) { '' } else { "`n  ingressClassName: $IngressClassName" }
	$tlsBlock = ''
	if (-not [string]::IsNullOrWhiteSpace($TlsSecret)) {
		$tlsBlock = "`n  tls:`n    - hosts:`n        - $renderedHost`n      secretName: $TlsSecret"
	}

	return ConvertTo-ClientEntryLf -Text @"
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: gateway
  labels:
    app: gateway
spec:$classLine$tlsBlock
  rules:
    - host: $renderedHost
      http:
        paths:
          - path: $($contract.GatewayIngressPathPrefix)
            pathType: Prefix
            backend:
              service:
                name: $ServiceName
                port:
                  number: $ServicePort
"@
}

<#
.SYNOPSIS
	小游戏客户端(微信 / 抖音)的 WebSocket 边缘 ws-edge:ConfigMap(nginx.conf)、Deployment、Service 与 egress NetworkPolicy,
	四份用 "---" 连接(docs/design/minigame-websocket-gate.md W2、W8)。

.DESCRIPTION
	小游戏平台只许连事先登记的 wss 域名,所以它们不直连 gate / battle:都连这个固定域名,nginx 终止 TLS 后按路径
	<WsEdgePathPrefix>/<PodIP>/<端口> 把连接一对一转到那个 Pod(gate / battle 自报的 client_ws_url 就是这个形状)。
	原生客户端不经过它。
	nginx 不是开放代理:路径里的地址必须落在 -PodCidrs 里、端口必须是 -TargetPorts 之一,其余回 403 / 404。
	scene 的节点口与 battle 同号,只靠网段加端口分不开,所以再加一条只选中 ws-edge 自己的 egress NetworkPolicy:
	只许连 app 为 -TargetApps 的 Pod 的这几个端口。网络插件不执行 NetworkPolicy 时只剩 nginx 这一层。
	证书不经本库:-TlsSecretName 是同一个 namespace 里预置的 kubernetes.io/tls Secret(tls.crt 要带完整证书链)。
	nginx.conf 的指纹写进 Pod 模板注解,配置变了 Deployment 才滚动。滚动会断开经过旧 Pod 的连接(玩家走断线重连),
	所以逐个替换(maxUnavailable 0),副本数建议至少 2。
	-ServiceType 同 gate 的口径:托管云用 LoadBalancer,自建集群用 NodePort 接在外部四层负载均衡后面(-NodePort 0 = 由集群分配)。
	纯函数,不打日志;参数形状不对即 throw。
#>
function New-WsEdgeYaml {
	param(
		[Parameter(Mandatory = $true)][string]$EdgeHost,
		[Parameter(Mandatory = $true)][string]$TlsSecretName,
		# 允许转发到的 Pod 网段(IPv4 CIDR,带前缀位数)。
		[Parameter(Mandatory = $true)][string[]]$PodCidrs,
		# gate / battle 的客户端口(容器端口)。
		[Parameter(Mandatory = $true)][int[]]$TargetPorts,
		# 这些端口所属 Pod 的 app 标签。
		[Parameter(Mandatory = $true)][string[]]$TargetApps,
		[Parameter(Mandatory = $true)][string]$Image,
		[ValidateRange(1, 64)][int]$Replicas = 2,
		[ValidateSet('LoadBalancer', 'NodePort')][string]$ServiceType = 'LoadBalancer',
		[ValidateRange(0, 32767)][int]$NodePort = 0,
		# 按来源限速:单个来源前缀(IPv4 /24)每秒新建的连接数;0 = 不限(缺省)。
		[ValidateRange(0, 100000)][int]$SourceRatePerSecond = 0
	)

	$contract = Get-ClientEntryContract
	$parsedIp = $null
	if (-not (Test-ClientEntryHostName -Value $EdgeHost) -or [System.Net.IPAddress]::TryParse($EdgeHost, [ref]$parsedIp)) {
		throw "New-WsEdgeYaml: -EdgeHost 必须是 DNS 名(小游戏平台不许连 IP),不能带 scheme / 端口 / 路径,实际 '$EdgeHost'。"
	}
	if ($TlsSecretName -cnotmatch '^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$') {
		throw "New-WsEdgeYaml: -TlsSecretName 必须是合法的 Secret 名,实际 '$TlsSecretName'。"
	}
	$cidrs = @($PodCidrs | Where-Object { -not [string]::IsNullOrWhiteSpace($_) } | ForEach-Object { $_.Trim() })
	$badCidrs = @($cidrs | Where-Object { $_ -cnotmatch '^\d{1,3}(\.\d{1,3}){3}/\d{1,2}$' })
	$invalidCidrs = Get-ClientEntryInvalidCidrs -CommaSeparated ($cidrs -join ',')
	if ($invalidCidrs.Count -gt 0) { $badCidrs += $invalidCidrs }
	if ($cidrs.Count -eq 0 -or $badCidrs.Count -gt 0) {
		throw "New-WsEdgeYaml: -PodCidrs 至少给一个带前缀位数的 IPv4 CIDR(如 10.244.0.0/16),不合法的项:'$(@($badCidrs | Select-Object -Unique) -join "', '")'。"
	}
	$ports = @($TargetPorts | Sort-Object -Unique)
	if ($ports.Count -eq 0 -or @($ports | Where-Object { $_ -lt 1 -or $_ -gt 65535 }).Count -gt 0) {
		throw "New-WsEdgeYaml: -TargetPorts 必须是 1..65535 的端口,实际 '$($TargetPorts -join ', ')'。"
	}
	$apps = @($TargetApps | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
	if ($apps.Count -eq 0 -or @($apps | Where-Object { $_ -cnotmatch '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$' }).Count -gt 0) {
		throw "New-WsEdgeYaml: -TargetApps 必须是 app 标签值(小写字母、数字、'-'),实际 '$($TargetApps -join ', ')'。"
	}
	$serviceType = ConvertTo-ClientEntryCanonicalName -Value $ServiceType -Allowed @('LoadBalancer', 'NodePort')
	if ($NodePort -ne 0 -and ($serviceType -cne 'NodePort' -or $NodePort -lt $contract.NodePortMin)) {
		throw "New-WsEdgeYaml: -NodePort 只在 -ServiceType NodePort 下有效,且必须在 $($contract.NodePortMin)..$($contract.NodePortMax) 内,实际 $NodePort。"
	}

	# nginx.conf。模板用单引号 here-string:里面的 $ 都是 nginx 变量,不让 PowerShell 展开。
	# geo 以路径里捕获的地址为键:不在 Pod 网段内的一律 0。proxy_pass 的目标是 IP 字面量,不需要 resolver;
	# 带变量的 proxy_pass 每条客户端连接各开一条上游连接,不复用,gate / battle 的连接数口径不变。
	# nginx 收全请求头才连上游,慢速发头的连接停在这里(client_header_timeout),到不了 gate / battle。
	# 读写超时大于 gate / battle 自己的空闲超时:谁该断由它们说了算。
	$geoLines = ($cidrs | ForEach-Object { "        $_ 1;" }) -join "`n"
	$nginxConf = (@'
worker_processes auto;
worker_rlimit_nofile 131072;

events {
    worker_connections 65536;
}

http {
    access_log off;
    server_tokens off;

    geo $ws_target_ip $ws_target_allowed {
        default 0;
__GEO_LINES__
    }

__SOURCE_LIMIT_HTTP__
    server {
        listen 443 ssl;
        server_name __EDGE_HOST__;
        ssl_certificate /etc/nginx/tls/tls.crt;
        ssl_certificate_key /etc/nginx/tls/tls.key;
        ssl_protocols TLSv1.2 TLSv1.3;
        client_header_timeout 10s;

        location ~ ^__PATH_PREFIX__/(?<ws_target_ip>\d+\.\d+\.\d+\.\d+)/(?<ws_target_port>__PORTS__)$ {
            if ($ws_target_allowed = 0) {
                return 403;
            }
__SOURCE_LIMIT_LOCATION__
            proxy_pass http://$ws_target_ip:$ws_target_port;
            proxy_http_version 1.1;
            proxy_set_header Upgrade $http_upgrade;
            proxy_set_header Connection "upgrade";
            proxy_set_header Host $host;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
            proxy_connect_timeout 5s;
            proxy_read_timeout 120s;
            proxy_send_timeout 120s;
            proxy_buffering off;
        }

        location / {
            return 404;
        }
    }
}
'@).Replace('__GEO_LINES__', $geoLines).Replace('__EDGE_HOST__', $EdgeHost).Replace('__PATH_PREFIX__', $contract.WsEdgePathPrefix).Replace('__PORTS__', ($ports -join '|'))
	$nginxConf = ConvertTo-ClientEntryLf -Text $nginxConf

	# 按来源限速(缺省不开)。经边缘进来的连接,gate / battle 看到的来源是边缘 Pod 的内网地址,它们自己的按来源限速只管公网源地址
	# (core accept_admission.h),所以这部分连接要限只能在边缘限:只有边缘看得到玩家的真实地址(Service 是 externalTrafficPolicy: Local)。
	# 口径照 gate 的按来源限速:IPv4 按 /24 聚合(CGNAT、校园网出口后面是成片的真玩家),限新建速率、不限总量,桶深 = 速率 × 握手期限。
	# 不同的一点:nginx 不知道后端是否承压,开了就一直生效,所以缺省关闭,被打的时候再开。限速排在目标校验(403)之后,目标不合法的请求不消耗名额。
	# 关闭时两处占位行整行去掉,生成的配置与没有这个参数时逐字相同(不触发 ws-edge 滚动)。
	$sourceLimitHttp = ''
	$sourceLimitLocation = ''
	if ($SourceRatePerSecond -gt 0) {
		$sourceLimitHttp = (@(
			'    map $remote_addr $ws_source_prefix {'
			'        ~^(?<ws_source_24>\d+\.\d+\.\d+)\.\d+$ $ws_source_24;'
			'        default $remote_addr;'
			'    }'
			"    limit_req_zone `$ws_source_prefix zone=ws_source:32m rate=${SourceRatePerSecond}r/s;"
			'    limit_req_status 429;'
			''
		) -join "`n") + "`n"
		$sourceLimitLocation = "            limit_req zone=ws_source burst=$($SourceRatePerSecond * $contract.WsEdgeSourceBurstSeconds) nodelay;`n"
	}
	$nginxConf = $nginxConf.Replace("__SOURCE_LIMIT_HTTP__`n", $sourceLimitHttp).Replace("__SOURCE_LIMIT_LOCATION__`n", $sourceLimitLocation)

	$sha256 = [System.Security.Cryptography.SHA256]::Create()
	try {
		$configHash = ([System.BitConverter]::ToString($sha256.ComputeHash([System.Text.Encoding]::UTF8.GetBytes($nginxConf))) -replace '-', '').ToLowerInvariant()
	}
	finally {
		$sha256.Dispose()
	}

	$name = $contract.WsEdgeName
	$confBlock = Add-ClientEntryIndent -Text $nginxConf.TrimEnd("`n") -Indent '    '
	$nodePortLine = if ($NodePort -ne 0) { "`n      nodePort: $NodePort" } else { '' }
	$policyPortLines = ($ports | ForEach-Object { "        - protocol: TCP`n          port: $_" }) -join "`n"

	return ConvertTo-ClientEntryLf -Text @"
apiVersion: v1
kind: ConfigMap
metadata:
  name: $($contract.WsEdgeConfigMapName)
  labels:
    app: $name
data:
  nginx.conf: |
$confBlock
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $name
  labels:
    app: $name
spec:
  replicas: $Replicas
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxSurge: 1
      maxUnavailable: 0
  selector:
    matchLabels:
      app: $name
  template:
    metadata:
      labels:
        app: $name
      annotations:
        $($contract.WsEdgeConfigHashAnnotation): $(ConvertTo-ClientEntryYamlString -Value $configHash)
    spec:
      containers:
        - name: nginx
          image: $Image
          ports:
            - containerPort: 443
              name: wss
          readinessProbe:
            tcpSocket:
              port: 443
            periodSeconds: 5
            failureThreshold: 3
          volumeMounts:
            - name: config
              mountPath: /etc/nginx/nginx.conf
              subPath: nginx.conf
              readOnly: true
            - name: tls
              mountPath: /etc/nginx/tls
              readOnly: true
      volumes:
        - name: config
          configMap:
            name: $($contract.WsEdgeConfigMapName)
        - name: tls
          secret:
            secretName: $TlsSecretName
---
apiVersion: v1
kind: Service
metadata:
  name: $name
  labels:
    app: $name
spec:
  type: $serviceType
  externalTrafficPolicy: Local
  selector:
    app: $name
  ports:
    - name: wss
      port: 443
      targetPort: 443$nodePortLine
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: $($contract.WsEdgeNetworkPolicyName)
  labels:
    app: $name
spec:
  podSelector:
    matchLabels:
      app: $name
  policyTypes:
    - Egress
  egress:
    - to:
        - namespaceSelector: {}
          podSelector:
            matchExpressions:
              - key: app
                operator: In
                values: [$($apps -join ', ')]
      ports:
$policyPortLines
"@
}

<#
.SYNOPSIS
	gateway application.yaml 里 gate: 键**下面**的 rate-limit 片段(Spring 属性 gate.rate-limit.trusted-proxies,
	以及可选的削峰阈值 gate.rate-limit.<键>,G4b)。

.DESCRIPTION
	java-svc-gateway-config 的承载形式是 application.yaml(k8s_deploy.ps1 New-JavaSvcConfigMapYaml),
	所以只写这一处,不再另设 GATE_RATELIMIT_TRUSTEDPROXIES env(ingress_final §3 二选一)。
	现有 gateway 配置已经有一个 gate: 键(token-secret),本片段必须接在它下面,不能再起一个 gate:
	(重复键在 YAML 里是非法 / 后者覆盖前者)。-Indent 是 gate: 子键的缩进。
	列表为空时不写 trusted-proxies:Java 侧未配置 = 只信 socket 对端地址(fail-closed)。
	-Settings(G4b)是削峰阈值:按字典的迭代顺序写在 trusted-proxies 之前,两者共用同一个 rate-limit: 键。
	键必须是 kebab-case 的 Spring 属性名,值只收 bool / 整数,不合格即 throw。本函数只保证形状;键名是否与 jar 内
	application.yaml 的 gate.rate-limit.* 同名,由调用方(k8s_deploy.ps1 Get-GatewayRateLimitSettings)与契约测试核对。
	阈值与 trusted-proxies 都没有时返回空串;不传 -Settings 时输出与加这个参数之前逐字相同。
#>
function New-GatewayRateLimitYaml {
	param(
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$TrustedProxies,
		[string]$Indent = '  ',
		# 削峰阈值(G4b):键 = gate.rate-limit 下的 Spring 属性名(kebab-case),值只收 bool / 整数;$null 或空 = 不写。
		# 与 trusted-proxies 共用同一个 rate-limit: 键(另起一个就是重复键,见上)。
		[AllowNull()][System.Collections.IDictionary]$Settings = $null
	)

	$settingLines = @()
	if ($null -ne $Settings) {
		foreach ($key in $Settings.Keys) {
			if ([string]$key -cnotmatch '^[a-z][a-z0-9-]*$') {
				throw "内部错误:gate.rate-limit 的设置键 '$key' 不是 kebab-case 属性名。"
			}
			$settingValue = $Settings[$key]
			# $null 单列一支:落到最后一支的 GetType() 会先抛「对空值调用方法」,报错就不再点名是哪个键。
			$rendered = ''
			if ($null -eq $settingValue) {
				throw "内部错误:gate.rate-limit.$key 的值为空。"
			}
			elseif ($settingValue -is [bool]) {
				$rendered = if ($settingValue) { 'true' } else { 'false' }
			}
			elseif ($settingValue -is [int] -or $settingValue -is [long]) {
				$rendered = ([long]$settingValue).ToString([System.Globalization.CultureInfo]::InvariantCulture)
			}
			else {
				throw "内部错误:gate.rate-limit.$key 的值只收 bool / 整数(实际类型 $($settingValue.GetType().Name))。"
			}
			$settingLines += "${Indent}  ${key}: $rendered"
		}
	}

	$cidrs = ConvertTo-ClientEntryCidrList -CommaSeparated $TrustedProxies
	if ($cidrs.Count -gt 0) {
		$invalid = Get-ClientEntryInvalidCidrs -CommaSeparated $TrustedProxies
		if ($invalid.Count -gt 0) {
			throw "-GatewayTrustedProxies 含非法 CIDR:$($invalid -join ', ')"
		}
	}
	if ($settingLines.Count -eq 0 -and $cidrs.Count -eq 0) { return '' }

	$lines = @("${Indent}rate-limit:") + $settingLines
	if ($cidrs.Count -gt 0) {
		$lines += "${Indent}  trusted-proxies:"
		foreach ($cidr in $cidrs) {
			$lines += "${Indent}    - $(ConvertTo-ClientEntryYamlString -Value $cidr)"
		}
	}
	return (ConvertTo-ClientEntryLf -Text ($lines -join "`n"))
}

<#
.SYNOPSIS
	login.yaml 顶层的 DevPasswordAuth 段(-LoginDevPasswordAuth,只允许 -ReleaseProfile dev)。

.DESCRIPTION
	键名核对自 go/login/internal/config/config.go DevPasswordAuthConf 与 go/login/etc/login.yaml。
	生效还有两个前提,由接入方负责,缺一个 login 就启动 panic(fail-closed):
	  1. 同一份配置的 go-zero Mode 必须是 dev 或 test(auth_init.go validateDevelopmentPasswordMode);
	  2. login 容器 env 里有 LOGIN_DEV_PASSWORD_SHARED_SECRET(经 Secret 注入;共享密钥绝不进 ConfigMap)。
	与 PasswordAuth 互斥(auth_init.go),接入方不得同时写 PasswordAuth.Enabled: true。
#>
function New-LoginDevPasswordAuthYaml {
	$contract = Get-ClientEntryContract
	$lines = @(
		'DevPasswordAuth:',
		'  Enabled: true',
		"  SharedSecretEnv: $(ConvertTo-ClientEntryYamlString -Value $contract.LoginDevPasswordSecretEnv)",
		'  AllowedAccountPrefixes:'
	)
	foreach ($prefix in $contract.LoginDevPasswordPrefixes) {
		$lines += "    - $(ConvertTo-ClientEntryYamlString -Value $prefix)"
	}
	return (ConvertTo-ClientEntryLf -Text ($lines -join "`n"))
}

# ─────────────────────────────────────────────────────────────────
# 7. preflight(错误与警告文本被契约测试断言,改措辞要同步改测试)
# ─────────────────────────────────────────────────────────────────

<#
.SYNOPSIS
	集群外入口的部署前校验。纯函数:集群状态(Agones CRD 是否存在)由调用方探测后传入。

.DESCRIPTION
	只收集、不抛:返回 { Errors; Warnings },由 Assert-ClientEntryPreflightResult 统一输出与拒绝,
	一次把所有问题报全。必须在任何集群写操作之前调用(与 Assert-GrpcClientDeadlineBudget 同一位置)。
	-Zones:本次要部署的 zone(infra-up 传空数组 = 跳过 gate 校验)。每项 { Name; GateReplicas;
	  GateNodePortBase; GateNodePortBaseExplicit }。单 zone 路径(zone-up)把 -GateNodePortBase 当作显式值;
	  all-up 按 zones 配置里是否写了 gateNodePortBase 判定。注意:分多次 zone-up 部署的 zone 之间的
	  nodePort 重叠这里看不到,只能靠集群拒绝重复的 nodePort(apply 失败)。
	-DeploysBattle:本次会生成 battle(infra-up 且 BattleReplicas > 0)。
	-AgonesFleetCrdPresent:Test-AgonesFleetCrdPresent 的结果;$null = 未探测(DryRun 跳过,ingress_final WP9)。
	-DeploysGateway:本次会部署 gateway(zone-up 且未 -SkipJavaSvc、给了 -JavaSvcRegistry)。
#>
function Test-ClientEntryPreflight {
	param(
		[Parameter(Mandatory = $true)][ValidateSet('podip', 'external')][string]$ClientEntryMode,
		[Parameter(Mandatory = $true)][string]$GateServiceType,
		[AllowEmptyCollection()][object[]]$Zones = @(),
		[AllowEmptyString()][string]$GateClientHostTemplate = '',
		[AllowEmptyString()][string]$ClientPublicHost = '',
		[ValidateSet('Local', 'Cluster')][string]$GateExternalTrafficPolicy = 'Local',
		[bool]$DeploysBattle = $false,
		[ValidateSet('deployment', 'agones')][string]$BattleOrchestrator = 'deployment',
		[AllowNull()][object]$AgonesFleetCrdPresent = $null,
		[bool]$DeploysGateway = $false,
		[AllowEmptyString()][string]$GatewayIngressHost = '',
		[AllowEmptyString()][string]$GatewayIngressTlsSecret = '',
		[AllowEmptyString()][string]$GatewayTrustedProxies = '',
		[bool]$LoginDevPasswordAuth = $false,
		[ValidateSet('dev', 'staging', 'prod')][string]$ReleaseProfile = 'dev',
		# 小游戏 WebSocket 边缘(docs/design/minigame-websocket-gate.md W8):域名留空 = 不启用,另两项被忽略。
		[AllowEmptyString()][string]$WsEdgeHost = '',
		[AllowEmptyString()][string]$WsEdgeTlsSecret = '',
		[AllowEmptyString()][string]$WsEdgePodCidrs = ''
	)

	$contract = Get-ClientEntryContract
	$errors = [System.Collections.Generic.List[string]]::new()
	$warnings = [System.Collections.Generic.List[string]]::new()
	$external = ($ClientEntryMode -eq 'external')
	$zoneList = @($Zones | Where-Object { $null -ne $_ })

	# ── 地址参数的形状:两种模式都校验(podip 下不生效,但拼错了也该在切 external 之前发现)。
	if (-not [string]::IsNullOrEmpty($ClientPublicHost) -and -not (Test-ClientEntryHostName -Value $ClientPublicHost)) {
		$errors.Add("-ClientPublicHost 只能是裸主机名或 IPv4 字面量,不能带 scheme / 端口 / 路径(当前 '$ClientPublicHost')。")
	}
	if (-not [string]::IsNullOrEmpty($GateClientHostTemplate)) {
		$sample = $GateClientHostTemplate.Replace('{zone}', 'z').Replace('{ordinal}', '0')
		if ($sample.Contains('{') -or $sample.Contains('}') -or -not (Test-ClientEntryHostName -Value $sample)) {
			$errors.Add("-GateClientHostTemplate 只能含字母、数字、'.'、'-' 与 {zone} / {ordinal} 占位,不能带 scheme / 端口 / 路径(当前 '$GateClientHostTemplate')。")
		}
	}
	if (-not $external -and (-not [string]::IsNullOrEmpty($ClientPublicHost) -or -not [string]::IsNullOrEmpty($GateClientHostTemplate))) {
		$warnings.Add("-ClientEntryMode podip ignores -ClientPublicHost / -GateClientHostTemplate (clients receive PodIP directly); use -ClientEntryMode external for external access.")
	}

	# zone 记录可以是 hashtable 或 pscustomobject;经 Get-ClientEntryMember 读,缺成员按 $null(约定 6)。
	$zoneRecords = @(foreach ($zone in $zoneList) {
		[pscustomobject]@{
			Name     = [string](Get-ClientEntryMember -Object $zone -Path 'Name')
			Replicas = [int](Get-ClientEntryMember -Object $zone -Path 'GateReplicas')
			Base     = [int](Get-ClientEntryMember -Object $zone -Path 'GateNodePortBase')
			Explicit = [bool](Get-ClientEntryMember -Object $zone -Path 'GateNodePortBaseExplicit')
		}
	})

	# ── GateServiceType 的大小写(约定 7):只要本次部署 zone 就校验,两种模式都会把它写进 Service 的 type:
	#    (external 的每序号 Service、podip 单副本的 gate-entry)。ValidateSet / -notin 都不分大小写,
	#    nodeport 能一路放行到 apply 才被 API server 拒收 —— 那时另一种形态的 gate 可能已经删了。
	$canonicalServiceType = ConvertTo-ClientEntryCanonicalName -Value $GateServiceType -Allowed @('ClusterIP', 'NodePort', 'LoadBalancer')
	if ($zoneRecords.Count -gt 0 -and $null -ne $canonicalServiceType -and $canonicalServiceType -cne $GateServiceType) {
		$errors.Add("-GateServiceType 必须按 K8s 的大小写写成 $canonicalServiceType(当前 '$GateServiceType'):PowerShell 参数校验不分大小写,API server 分,原样写进 Service 的 type 会被拒收。")
	}

	# ── gate(external,只在本次部署 zone 时校验)。以下比较一律用规范化后的取值、区分大小写。
	if ($external -and $zoneRecords.Count -gt 0) {
		if ($canonicalServiceType -cnotin @('NodePort', 'LoadBalancer')) {
			$errors.Add("-ClientEntryMode external 要求 -GateServiceType 为 NodePort 或 LoadBalancer(当前 $GateServiceType)。")
		}
		elseif ($canonicalServiceType -ceq 'LoadBalancer' -and [string]::IsNullOrEmpty($GateClientHostTemplate)) {
			$errors.Add("-GateServiceType LoadBalancer 需要 -GateClientHostTemplate:LB 地址由云厂商在 Service 建好后才分配,gate 启动时拿不到,只能由 DNS 模板给出(D88)。")
		}

		if (-not [string]::IsNullOrEmpty($GateClientHostTemplate) -and -not $GateClientHostTemplate.Contains('{ordinal}')) {
			foreach ($zone in $zoneRecords) {
				if ($zone.Replicas -gt 1) {
					$errors.Add("zone $($zone.Name):gate 副本数 $($zone.Replicas) > 1,-GateClientHostTemplate 必须含 {ordinal},否则所有 gate 自报同一个地址。")
				}
			}
		}

		if ($canonicalServiceType -ceq 'NodePort') {
			if ($zoneRecords.Count -gt 1) {
				$missing = @($zoneRecords | Where-Object { -not $_.Explicit } | ForEach-Object { $_.Name })
				if ($missing.Count -gt 0) {
					$errors.Add("多 zone 部署且 -ClientEntryMode external + NodePort 时,每个 zone 必须在 zones 配置里显式写 gateNodePortBase(缺:$($missing -join ', '))。")
				}
			}

			$ranges = @()
			foreach ($zone in $zoneRecords) {
				$replicas = $zone.Replicas
				if ($replicas -le 0) { continue }
				$low = $zone.Base
				$high = $low + $replicas - 1
				$ranges += [pscustomobject]@{ Name = $zone.Name; Low = $low; High = $high }
				if ($low -lt $contract.NodePortMin -or $high -gt $contract.NodePortMax) {
					$errors.Add("zone $($zone.Name):gate nodePort 段 [$low-$high] 越界:gateNodePortBase 必须 ≥$($contract.NodePortMin) 且 gateNodePortBase + 副本数 - 1 ≤$($contract.NodePortMax)。")
				}
				elseif ($high -gt $contract.RecommendedNodePortMax) {
					$warnings.Add("zone $($zone.Name): gate nodePort range [$low-$high] exceeds recommended static subrange $($contract.NodePortMin)-$($contract.RecommendedNodePortMax) and may conflict with dynamically allocated nodePorts (D88).")
				}
			}
			for ($i = 0; $i -lt $ranges.Count; $i++) {
				for ($j = $i + 1; $j -lt $ranges.Count; $j++) {
					$a = $ranges[$i]
					$b = $ranges[$j]
					if ($a.Low -le $b.High -and $b.Low -le $a.High) {
						$errors.Add("zone $($a.Name) 与 zone $($b.Name) 的 gate nodePort 段重叠:[$($a.Low)-$($a.High)] 与 [$($b.Low)-$($b.High)]。")
					}
				}
			}
		}

		if ($GateExternalTrafficPolicy -eq 'Cluster') {
			$warnings.Add("-GateExternalTrafficPolicy Cluster SNATs incoming connections: gate sees node IPs rather than real player IPs; G9 source-IP rate limiting is unavailable (D89).")
		}
	}

	# ── battle(只在本次部署 battle 池时校验)。
	if ($DeploysBattle) {
		if ($external -and $BattleOrchestrator -eq 'deployment') {
			$warnings.Add("-ClientEntryMode external with -BattleOrchestrator deployment: battle runs with hostPort, limited to one replica per node without busy-instance protection; rolling updates invalidate active battles. For validation and rollback only; use -BattleOrchestrator agones in production (D86).")
		}
		if ($BattleOrchestrator -eq 'agones' -and $AgonesFleetCrdPresent -eq $false) {
			$errors.Add("-BattleOrchestrator agones 需要集群已安装 Agones:找不到 CRD $($contract.AgonesFleetResource)。")
		}
	}

	# ── gateway Ingress(D91)。
	$trustedProxyList = ConvertTo-ClientEntryCidrList -CommaSeparated $GatewayTrustedProxies
	$invalidCidrs = Get-ClientEntryInvalidCidrs -CommaSeparated $GatewayTrustedProxies
	if ($invalidCidrs.Count -gt 0) {
		$errors.Add("-GatewayTrustedProxies 含非法 CIDR:$($invalidCidrs -join ', ')(gateway 会静默跳过非法项,漏掉的网段让全体玩家共用一个限流桶)。")
	}
	if (-not [string]::IsNullOrWhiteSpace($GatewayIngressHost)) {
		if ($trustedProxyList.Count -eq 0) {
			$errors.Add("配置了 -GatewayIngressHost 却没有 -GatewayTrustedProxies:gateway 会把 Ingress controller 的地址当成所有玩家的来源 IP,全体玩家共用一个限流桶(D91)。")
		}
		$sampleHost = $GatewayIngressHost.Replace('{zone}', 'z')
		$parsedIp = $null
		if ($sampleHost.Contains('{') -or -not (Test-ClientEntryHostName -Value $sampleHost) -or [System.Net.IPAddress]::TryParse($sampleHost, [ref]$parsedIp)) {
			$errors.Add("-GatewayIngressHost 必须是 DNS 名(可含 {zone}),不能是 IP、不能带 scheme / 端口 / 路径(当前 '$GatewayIngressHost')。")
		}
		if (-not $DeploysGateway) {
			$warnings.Add("-GatewayIngressHost supplied but gateway is not deployed this run (Ingress is generated only with zone-up Java services, requiring -JavaSvcRegistry without -SkipJavaSvc); no Ingress will be generated.")
		}
		elseif ($zoneList.Count -gt 1 -and -not $GatewayIngressHost.Contains('{zone}')) {
			$warnings.Add("Multiple zones will generate gateway Ingresses with the same host; ingress-nginx admission will reject later ones. Use {zone} in -GatewayIngressHost to distinguish them.")
		}
	}
	elseif ($external -and $DeploysGateway) {
		$warnings.Add("-ClientEntryMode external without -GatewayIngressHost: gateway HTTP endpoints (/api/assign-gate, etc.) have no external entry point (D91).")
	}
	if (-not [string]::IsNullOrWhiteSpace($GatewayIngressTlsSecret) -and [string]::IsNullOrWhiteSpace($GatewayIngressHost)) {
		$warnings.Add("-GatewayIngressTlsSecret supplied without -GatewayIngressHost; no Ingress will be generated and TLS settings are ignored.")
	}

	# ── 小游戏 WebSocket 边缘(W8)。域名一给,gate / battle 就自报经它转发的地址并下发给小游戏客户端,
	#    所以这里把「边缘建不起来或转不过去」的组合全部拦在部署之前。
	if (-not [string]::IsNullOrWhiteSpace($WsEdgeHost)) {
		$parsedEdgeIp = $null
		if (-not (Test-ClientEntryHostName -Value $WsEdgeHost) -or [System.Net.IPAddress]::TryParse($WsEdgeHost, [ref]$parsedEdgeIp)) {
			$errors.Add("-WsEdgeHost 必须是 DNS 名,不能是 IP、不能带 scheme / 端口 / 路径(当前 '$WsEdgeHost'):小游戏平台只许连登记过的 wss 域名。")
		}
		if (-not $external) {
			$errors.Add("-WsEdgeHost 要求 -ClientEntryMode external:podip 形态的 gate / battle 不带 $($contract.ClientWsBaseUrlEnv),不会自报 WebSocket 地址,小游戏客户端拿不到入口。")
		}
		if ([string]::IsNullOrWhiteSpace($WsEdgeTlsSecret)) {
			$errors.Add("配置了 -WsEdgeHost 却没有 -WsEdgeTlsSecret:边缘要用它终止 wss(infra namespace 里预置的 TLS Secret,tls.crt 带完整证书链)。")
		}
		$edgeCidrs = ConvertTo-ClientEntryCidrList -CommaSeparated $WsEdgePodCidrs
		$badEdgeCidrs = @($edgeCidrs | Where-Object { $_ -cnotmatch '^\d{1,3}(\.\d{1,3}){3}/\d{1,2}$' })
		$invalidEdgeCidrs = Get-ClientEntryInvalidCidrs -CommaSeparated $WsEdgePodCidrs
		if ($invalidEdgeCidrs.Count -gt 0) { $badEdgeCidrs += $invalidEdgeCidrs }
		if ($edgeCidrs.Count -eq 0) {
			$errors.Add("配置了 -WsEdgeHost 却没有 -WsEdgePodCidrs:边缘只把连接转到这些 Pod 网段里的 gate / battle,不给就没有可转的目标(填集群的 Pod CIDR,如 10.244.0.0/16)。")
		}
		elseif ($badEdgeCidrs.Count -gt 0) {
			$errors.Add("-WsEdgePodCidrs 含不合法的项:$(@($badEdgeCidrs | Select-Object -Unique) -join ', ')(只收带前缀位数的 IPv4 CIDR)。")
		}
	}
	elseif (-not [string]::IsNullOrWhiteSpace($WsEdgeTlsSecret) -or -not [string]::IsNullOrWhiteSpace($WsEdgePodCidrs)) {
		$warnings.Add("-WsEdgeTlsSecret / -WsEdgePodCidrs supplied without -WsEdgeHost; the WebSocket edge is not deployed and these settings are ignored.")
	}

	# ── login 开发口令认证(2b §7;与 release_preflight.ps1 的 debug.login.devpassword 同一门禁)。
	if ($LoginDevPasswordAuth -and $ReleaseProfile -ne 'dev') {
		$errors.Add("-LoginDevPasswordAuth 只允许 -ReleaseProfile dev(当前 $ReleaseProfile):DevPasswordAuth 绕过账号库口令体系。")
	}

	return [pscustomobject]@{
		Errors   = [string[]]$errors.ToArray()
		Warnings = [string[]]$warnings.ToArray()
	}
}

<#
.SYNOPSIS
	输出 preflight 结果:警告逐条 Write-Warning,有错误就一次性 throw(全部列出)。
#>
function Assert-ClientEntryPreflightResult {
	param([Parameter(Mandatory = $true)]$Result)

	foreach ($warning in @($Result.Warnings)) {
		Write-Warning "[client-entry] $warning"
	}
	$errorList = @($Result.Errors)
	if ($errorList.Count -gt 0) {
		throw ("集群外入口预检失败($($errorList.Count) 项):`n  - " + ($errorList -join "`n  - "))
	}
}

<#
.SYNOPSIS
	探测集群是否注册了 Agones Fleet 资源(fleets.agones.dev)。

.DESCRIPTION
	只读 agones.dev 这一个组的发现文档:`kubectl get --raw /apis/agones.dev/v1`。
	  - 成功:资源列表里有 fleets 即 $true,没有即 $false;
	  - 服务端回 NotFound(组 / 版本未注册)= 没装,$false;
	  - 其余失败(集群不可达、凭据错、Forbidden、返回体不是 JSON)一律 throw:查不到不等于"没装",
	    既不能当 false 也不能当 true 放行(fail-closed)。
	不用 `kubectl api-resources`:它会拉**全部**组的发现,集群里任何一个无关的聚合 APIService 不可用
	(常见的是 metrics-server)就以非 0 退出,在没装 Agones 的默认路径上把 infra-up 整个阻断。agones.dev 是
	CRD,由 apiserver 进程内提供,只读它自己的组就不受别的组影响。
	也不用 `get crd`:要集群级 CRD 读权限,按 namespace 授权的部署账号会被拒;/apis/* 的发现接口
	由内置 system:discovery 授给所有已认证用户。DryRun 由调用方跳过,不调本函数。
#>
function Test-AgonesFleetCrdPresent {
	param(
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig
	)

	$contract = Get-ClientEntryContract
	$discoveryPath = "/apis/$($contract.AgonesApiGroup)/$($contract.AgonesApiVersion)"
	$result = Invoke-ClientEntryKubectl -KubectlArgs @('get', '--raw', $discoveryPath) `
		-KubeContext $KubeContext -KubeConfig $KubeConfig -CaptureOutput -AllowFailure
	if ($result.ExitCode -ne 0) {
		# kubectl 把服务端 404 打成 "Error from server (NotFound): the server could not find the requested resource"。
		# 区分大小写只认这个 reason,Forbidden / 连接失败等都不命中。
		if ($result.Stderr -cmatch '\(NotFound\)') {
			return $false
		}
		throw "无法确认集群是否安装了 Agones(kubectl get --raw $discoveryPath 失败,exit $($result.ExitCode)):$($result.Stderr)"
	}

	$document = $null
	try { $document = $result.Stdout | ConvertFrom-Json -ErrorAction Stop }
	catch { throw "无法确认集群是否安装了 Agones:$discoveryPath 的返回不是 JSON($($_.Exception.Message))。" }
	if ($null -eq $document) {
		throw "无法确认集群是否安装了 Agones:$discoveryPath 返回为空。"
	}
	$resourceNames = @(@(Get-ClientEntryMember -Object $document -Path 'resources') |
		ForEach-Object { [string](Get-ClientEntryMember -Object $_ -Path 'name') })
	return ($resourceNames -ccontains $contract.AgonesFleetPlural)
}

# ─────────────────────────────────────────────────────────────────
# 8. 集群操作:Fleet 就绪等待、模式切换清理(-KubeContext / -KubeConfig 必填;均支持 -DryRun)
# ─────────────────────────────────────────────────────────────────

<#
.SYNOPSIS
	内部辅助:有界轮询,直到 Probe 判定完成。

.DESCRIPTION
	Probe:param($ProbeArgs) → { Done = <bool>; State = <string> }。Probe 自己调 kubectl(带 -AllowFailure),
	瞬时失败返回 Done=$false 并把原因写进 State,不中断轮询;Probe 抛异常属于逻辑错误,直接向上抛。
	输入经 ProbeArgs 显式传入,不用 GetNewClosure:闭包绑定到动态模块,看不到 dot-source 进脚本作用域的本库函数。
	截止时间用单调时钟(Stopwatch,AGENTS §11.3),睡眠截到剩余预算。
	超时后逐条执行 DiagnosticArgs(每项一组 kubectl 参数)打出现场,再 throw。
#>
function Wait-ForClientEntryCondition {
	param(
		[Parameter(Mandatory = $true)][string]$Namespace,
		[Parameter(Mandatory = $true)][string]$Kind,
		[Parameter(Mandatory = $true)][string]$Name,
		[Parameter(Mandatory = $true)][scriptblock]$Probe,
		[Parameter(Mandatory = $true)][hashtable]$ProbeArgs,
		[Parameter(Mandatory = $true)][object[]]$DiagnosticArgs,
		[Parameter(Mandatory = $true)][int]$TimeoutSeconds,
		[Parameter(Mandatory = $true)][int]$PollIntervalSeconds,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig
	)

	$stopwatch = [System.Diagnostics.Stopwatch]::StartNew()
	$budget = [TimeSpan]::FromSeconds($TimeoutSeconds)
	$lastState = 'not polled'
	while ($true) {
		$verdict = & $Probe $ProbeArgs
		$lastState = [string](Get-ClientEntryMember -Object $verdict -Path 'State')
		if ([bool](Get-ClientEntryMember -Object $verdict -Path 'Done')) {
			Write-Host "$Kind ready: namespace=$Namespace name=$Name $lastState"
			return
		}

		$remaining = $budget - $stopwatch.Elapsed
		if ($remaining -le [TimeSpan]::Zero) { break }
		Start-Sleep -Milliseconds ([int][Math]::Min($PollIntervalSeconds * 1000, $remaining.TotalMilliseconds))
	}

	Write-Host "$Kind not ready: namespace=$Namespace name=$Name ($lastState)"
	foreach ($diagnostic in $DiagnosticArgs) {
		Invoke-ClientEntryKubectl -KubectlArgs $diagnostic -KubeContext $KubeContext -KubeConfig $KubeConfig -AllowFailure
	}
	throw "$Kind not ready after ${TimeoutSeconds}s: namespace=$Namespace name=$Name ($lastState)"
}

# 内部辅助:kubectl JSON 里的 creationTimestamp(ConvertFrom-Json 可能已转成 DateTime,也可能仍是 RFC3339 串)→ UTC;
# 读不出返回 $null。
function ConvertTo-ClientEntryUtcTime {
	param([AllowNull()]$Value)
	if ($null -eq $Value) { return $null }
	if ($Value -is [datetime]) { return $Value.ToUniversalTime() }
	$parsed = [datetime]::MinValue
	$styles = [System.Globalization.DateTimeStyles]::AssumeUniversal -bor [System.Globalization.DateTimeStyles]::AdjustToUniversal
	if ([datetime]::TryParse([string]$Value, [System.Globalization.CultureInfo]::InvariantCulture, $styles, [ref]$parsed)) {
		return $parsed
	}
	return $null
}

# 内部辅助:string→string 映射(labels / annotations)的规范化文本,供相等比较;缺席 = 空映射。
function Get-ClientEntryStringMapText {
	param([AllowNull()]$Map)
	if ($null -eq $Map) { return '' }
	$pairs = if ($Map -is [System.Collections.IDictionary]) {
		foreach ($key in $Map.Keys) { "$key=$($Map[$key])" }
	}
	else {
		foreach ($property in $Map.PSObject.Properties) { "$($property.Name)=$($property.Value)" }
	}
	return ((@($pairs) | Sort-Object -CaseSensitive) -join "`n")
}

<#
.SYNOPSIS
	Fleet 滚动就绪判据(纯函数,契约测试可直接喂 JSON 对象):只认当前模板的 GameServerSet 上的实例,
	外加旧 GameServerSet 上仍在打的 Allocated 实例。返回 { Done; State }。

.DESCRIPTION
	Fleet.status 的 ready / allocated 是**全部** GameServerSet 的合计:换镜像或改模板触发滚动时,旧 GameServerSet
	的 Ready 实例、以及被 allocationOverflow 打上排空标签的 Allocated 实例都会让合计立刻达标,
	-WaitReady 会在新版本一个都没就绪时返回成功。所以逐个 GameServerSet 判定,全部满足才 Done:
	  1. 当前 = creationTimestamp 最新的那个(Agones 每换一次模板建一个新的);最新的时间戳并列时无法判定,继续等。
	  2. 它的模板 labels / annotations 与 Fleet 当前模板一致。apply 之后 Fleet 控制器还没建出新 GameServerSet 时,
	     "最新"的仍是旧模板那个,不能拿它交差。本库 Fleet 模板带 mmorpg.io/build(随镜像变)与 sidecar 配置哈希,
	     换镜像 / 改日志配置都会反映在这里。**残留**:只改了 env 等 spec 字段的那次 apply,控制器建出新
	     GameServerSet 之前的那一瞬(通常亚秒级)这条挡不住。
	  3. 当前 GameServerSet 自己扩容到位:readyReplicas + allocatedReplicas ≥ spec.replicas。
	  4. 当前 GameServerSet 的 ready + allocated,加上旧 GameServerSet 上仍在打的 allocated(排空中,打完即回收),
	     ≥ ExpectedReplicas。旧 GameServerSet 的 Ready 实例一律不计。
	allocated 计入的理由:战斗进行中的实例是 Allocated,在线环境重跑 -WaitReady 只看 Ready 会把"正在打"误判成
	没就绪、超时报失败。没有 GameServerSet、时间戳读不出等无法判定的情况一律 Done=$false,由调用方等到超时。
#>
function Measure-FleetRolloutReadiness {
	param(
		[Parameter(Mandatory = $true)]$Fleet,
		[Parameter(Mandatory = $true)][AllowEmptyCollection()][object[]]$GameServerSets,
		[Parameter(Mandatory = $true)][int]$ExpectedReplicas
	)

	$sets = @($GameServerSets | Where-Object { $null -ne $_ })
	if ($sets.Count -eq 0) {
		return [pscustomobject]@{ Done = $false; State = "no GameServerSet yet expected=$ExpectedReplicas" }
	}
	$dated = @()
	foreach ($set in $sets) {
		$setName = [string](Get-ClientEntryMember -Object $set -Path 'metadata', 'name')
		$created = ConvertTo-ClientEntryUtcTime -Value (Get-ClientEntryMember -Object $set -Path 'metadata', 'creationTimestamp')
		if ($null -eq $created) {
			return [pscustomobject]@{ Done = $false; State = "GameServerSet '$setName' has no readable creationTimestamp" }
		}
		$dated += [pscustomobject]@{ Set = $set; Name = $setName; Created = $created }
	}
	$ordered = @($dated | Sort-Object -Property Created -Descending)
	$current = $ordered[0]
	if ($ordered.Count -gt 1 -and $ordered[1].Created -eq $current.Created) {
		return [pscustomobject]@{ Done = $false; State = "ambiguous current GameServerSet: '$($current.Name)' and '$($ordered[1].Name)' share creationTimestamp" }
	}

	$templatePath = @('spec', 'template', 'metadata')
	$fleetLabels = Get-ClientEntryStringMapText -Map (Get-ClientEntryMember -Object $Fleet -Path ($templatePath + 'labels'))
	$fleetAnnotations = Get-ClientEntryStringMapText -Map (Get-ClientEntryMember -Object $Fleet -Path ($templatePath + 'annotations'))
	$setLabels = Get-ClientEntryStringMapText -Map (Get-ClientEntryMember -Object $current.Set -Path ($templatePath + 'labels'))
	$setAnnotations = Get-ClientEntryStringMapText -Map (Get-ClientEntryMember -Object $current.Set -Path ($templatePath + 'annotations'))
	if ($fleetLabels -cne $setLabels -or $fleetAnnotations -cne $setAnnotations) {
		return [pscustomobject]@{ Done = $false; State = "newest GameServerSet '$($current.Name)' does not carry the current Fleet template yet" }
	}

	$ready = [int](Get-ClientEntryMember -Object $current.Set -Path 'status', 'readyReplicas')
	$allocated = [int](Get-ClientEntryMember -Object $current.Set -Path 'status', 'allocatedReplicas')
	$target = [int](Get-ClientEntryMember -Object $current.Set -Path 'spec', 'replicas')
	$oldAllocated = 0
	foreach ($old in @($ordered | Select-Object -Skip 1)) {
		$oldAllocated += [int](Get-ClientEntryMember -Object $old.Set -Path 'status', 'allocatedReplicas')
	}
	$done = (($ready + $allocated) -ge $target) -and (($ready + $allocated + $oldAllocated) -ge $ExpectedReplicas)
	return [pscustomobject]@{
		Done  = $done
		State = "current=$($current.Name) ready=$ready allocated=$allocated target=$target old_sets=$($ordered.Count - 1) old_allocated=$oldAllocated expected=$ExpectedReplicas"
	}
}

<#
.SYNOPSIS
	有界轮询 Fleet 与它的 GameServerSet,直到 Measure-FleetRolloutReadiness 判定就绪,截止 TimeoutSeconds(默认 300s)。

.DESCRIPTION
	`kubectl rollout status` 对 Fleet 无效(不是 apps/v1),所以自己轮询。判据见 Measure-FleetRolloutReadiness:
	不看 Fleet.status 的合计(滚动时旧 GameServerSet 的实例会让它提前达标)。
#>
function Wait-ForFleetReady {
	param(
		[Parameter(Mandatory = $true)][string]$Namespace,
		[Parameter(Mandatory = $true)][string]$FleetName,
		[Parameter(Mandatory = $true)][ValidateRange(0, 65535)][int]$ExpectedReplicas,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig,
		[ValidateRange(1, 3600)][int]$TimeoutSeconds = 300,
		[ValidateRange(1, 60)][int]$PollIntervalSeconds = 5,
		[switch]$DryRun
	)

	if ($DryRun) {
		Write-Host "[dry-run] wait fleet/$FleetName -n ${Namespace}: poll current-template GameServerSet ready + allocated (+ draining allocated) >= $ExpectedReplicas, timeout ${TimeoutSeconds}s"
		return
	}
	if ($ExpectedReplicas -eq 0) {
		Write-Host "Fleet $FleetName expects 0 replicas, nothing to wait for (namespace=$Namespace)."
		return
	}

	$contract = Get-ClientEntryContract
	$probeArgs = @{
		Namespace        = $Namespace
		FleetName        = $FleetName
		ExpectedReplicas = $ExpectedReplicas
		KubeContext      = $KubeContext
		KubeConfig       = $KubeConfig
		SetResource      = $contract.AgonesGameServerSetResource
		FleetLabel       = "$($contract.AgonesFleetNameLabelKey)=$FleetName"
	}
	$probe = {
		param($p)
		$fleetResult = Invoke-ClientEntryKubectl -KubectlArgs @('get', 'fleet', $p.FleetName, '-n', $p.Namespace, '-o', 'json') `
			-KubeContext $p.KubeContext -KubeConfig $p.KubeConfig -CaptureOutput -AllowFailure
		if ($fleetResult.ExitCode -ne 0) {
			return [pscustomobject]@{ Done = $false; State = "kubectl get fleet failed (exit $($fleetResult.ExitCode)): $($fleetResult.Stderr)" }
		}
		$setsResult = Invoke-ClientEntryKubectl -KubectlArgs @('get', $p.SetResource, '-n', $p.Namespace, '-l', $p.FleetLabel, '-o', 'json') `
			-KubeContext $p.KubeContext -KubeConfig $p.KubeConfig -CaptureOutput -AllowFailure
		if ($setsResult.ExitCode -ne 0) {
			return [pscustomobject]@{ Done = $false; State = "kubectl get $($p.SetResource) failed (exit $($setsResult.ExitCode)): $($setsResult.Stderr)" }
		}
		$fleet = $null
		$setList = $null
		try {
			$fleet = $fleetResult.Stdout | ConvertFrom-Json -ErrorAction Stop
			$setList = $setsResult.Stdout | ConvertFrom-Json -ErrorAction Stop
		}
		catch {
			return [pscustomobject]@{ Done = $false; State = "unparsable fleet / GameServerSet json: $($_.Exception.Message)" }
		}
		if ($null -eq $fleet) {
			return [pscustomobject]@{ Done = $false; State = 'kubectl get fleet returned empty output' }
		}
		$sets =@(@(Get-ClientEntryMember -Object $setList -Path 'items') | Where-Object { $null -ne $_ })
		return (Measure-FleetRolloutReadiness -Fleet $fleet -GameServerSets $sets -ExpectedReplicas $p.ExpectedReplicas)
	}
	$diagnostics = @(
		@('get', 'fleet', $FleetName, '-n', $Namespace, '-o', 'wide'),
		@('get', $contract.AgonesGameServerSetResource, '-n', $Namespace, '-l', $probeArgs.FleetLabel, '-o', 'wide'),
		@('get', 'gameservers', '-n', $Namespace, '-l', $probeArgs.FleetLabel, '-o', 'wide'),
		@('describe', 'fleet', $FleetName, '-n', $Namespace)
	)
	Wait-ForClientEntryCondition -Namespace $Namespace -Kind 'fleet' -Name $FleetName `
		-Probe $probe -ProbeArgs $probeArgs -DiagnosticArgs $diagnostics -TimeoutSeconds $TimeoutSeconds -PollIntervalSeconds $PollIntervalSeconds `
		-KubeContext $KubeContext -KubeConfig $KubeConfig
}

<#
.SYNOPSIS
	有界轮询 gate StatefulSet 的 .status.readyReplicas ≥ ExpectedReplicas。

.DESCRIPTION
	**不能用 k8s_deploy.ps1 的 Wait-ForStatefulSetReady**:它走 `kubectl rollout status statefulset/...`,
	而 kubectl 对 updateStrategy: OnDelete 的 StatefulSet 直接报错
	("rollout status is only available for RollingUpdate strategy type"),-WaitReady 会立刻失败。
	OnDelete 下 apply 新模板不会重建现有 Pod,这里等到的是"现存 Pod 已就绪";新模板何时生效由
	k8s_gate_drain.ps1 逐个排空删 Pod 决定。就绪 = tcpSocket 探针通 = 已发布进 etcd(见 New-NodeDeploymentYaml)。
#>
function Wait-ForGateStatefulSetReady {
	param(
		[Parameter(Mandatory = $true)][string]$Namespace,
		[Parameter(Mandatory = $true)][ValidateRange(0, 65535)][int]$ExpectedReplicas,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig,
		[string]$StatefulSetName = 'gate',
		[ValidateRange(1, 3600)][int]$TimeoutSeconds = 300,
		[ValidateRange(1, 60)][int]$PollIntervalSeconds = 5,
		[switch]$DryRun
	)

	if ($DryRun) {
		Write-Host "[dry-run] wait statefulset/$StatefulSetName -n ${Namespace}: poll .status.readyReplicas >= $ExpectedReplicas, timeout ${TimeoutSeconds}s"
		return
	}
	if ($ExpectedReplicas -eq 0) {
		Write-Host "StatefulSet $StatefulSetName expects 0 replicas, nothing to wait for (namespace=$Namespace)."
		return
	}

	$probeArgs = @{
		Namespace        = $Namespace
		Name             = $StatefulSetName
		ExpectedReplicas = $ExpectedReplicas
		KubeContext      = $KubeContext
		KubeConfig       = $KubeConfig
	}
	$probe = {
		param($p)
		$result = Invoke-ClientEntryKubectl -KubectlArgs @('get', 'statefulset', $p.Name, '-n', $p.Namespace, '-o', 'json') `
			-KubeContext $p.KubeContext -KubeConfig $p.KubeConfig -CaptureOutput -AllowFailure
		if ($result.ExitCode -ne 0) {
			return [pscustomobject]@{ Done = $false; State = "kubectl get statefulset failed (exit $($result.ExitCode)): $($result.Stderr)" }
		}
		$sts = $null
		try { $sts = $result.Stdout | ConvertFrom-Json -ErrorAction Stop }
		catch { return [pscustomobject]@{ Done = $false; State = "unparsable statefulset json: $($_.Exception.Message)" } }
		# status.readyReplicas 带 omitempty:0 个就绪时字段缺席,按 0 计(约定 6)。
		$ready = [int](Get-ClientEntryMember -Object $sts -Path 'status', 'readyReplicas')
		return [pscustomobject]@{ Done = ($ready -ge $p.ExpectedReplicas); State = "ready=$ready expected=$($p.ExpectedReplicas)" }
	}
	$diagnostics = @(
		@('get', 'pods', '-n', $Namespace, '-l', "app=$StatefulSetName", '-o', 'wide'),
		@('describe', 'statefulset', $StatefulSetName, '-n', $Namespace)
	)
	Wait-ForClientEntryCondition -Namespace $Namespace -Kind 'statefulset' -Name $StatefulSetName `
		-Probe $probe -ProbeArgs $probeArgs -DiagnosticArgs $diagnostics -TimeoutSeconds $TimeoutSeconds -PollIntervalSeconds $PollIntervalSeconds `
		-KubeContext $KubeContext -KubeConfig $KubeConfig
}

# 待删资源条目。Kind 用 kubectl 认的资源名;Selector 非空时按标签删(Name 忽略);
# ApiGroup 非空 = 该资源依赖 CRD,集群没装时直接跳过;KicksPlayers = 删它会断开在线玩家 / 作废在打的局。
# KicksPlayers 的条目必须给 CurrentShape(集群现状的叫法,如 "statefulset gate")与 KeepHint(保持现状要显式传的
# 参数,如 "-ClientEntryMode external"):Remove-ClientEntryObsoleteResources 拒绝删除时原样写进报错文本。
function New-ClientEntryObsoleteItem {
	param(
		[Parameter(Mandatory = $true)][string]$Kind,
		[AllowEmptyString()][string]$Name = '',
		[AllowEmptyString()][string]$Selector = '',
		[AllowEmptyString()][string]$ApiGroup = '',
		[Parameter(Mandatory = $true)][string]$Reason,
		[bool]$KicksPlayers = $false,
		[AllowEmptyString()][string]$CurrentShape = '',
		[AllowEmptyString()][string]$KeepHint = ''
	)
	if ($KicksPlayers -and ([string]::IsNullOrWhiteSpace($CurrentShape) -or [string]::IsNullOrWhiteSpace($KeepHint))) {
		throw "New-ClientEntryObsoleteItem: KicksPlayers 的条目必须给 -CurrentShape 与 -KeepHint($Kind $Name)。"
	}
	return [pscustomobject]@{
		Kind = $Kind; Name = $Name; Selector = $Selector; ApiGroup = $ApiGroup; Reason = $Reason
		KicksPlayers = $KicksPlayers; CurrentShape = $CurrentShape; KeepHint = $KeepHint
	}
}

# 内部辅助:条目 → kubectl 目标参数(按名或按标签)。
function Get-ClientEntryObsoleteTarget {
	param([Parameter(Mandatory = $true)]$Resource)
	if ([string]::IsNullOrEmpty($Resource.Selector)) { return ,@($Resource.Kind, $Resource.Name) }
	return ,@($Resource.Kind, '-l', $Resource.Selector)
}

<#
.SYNOPSIS
	切换 -ClientEntryMode 时 gate 侧要删除的"另一种形态"(zone namespace)。纯函数,只给清单。

.DESCRIPTION
	kind 不同、名字相同的工作负载 apply 不会互相回收(etcd / kafka 迁 StatefulSet 时同一个坑):
	gate Deployment 与 gate StatefulSet 同时在线 = 两套 gate 同时注册、同时收玩家。
	切换本身就是整台踢人(ingress_final §6 第 2 批的维护窗口):KicksPlayers 的条目只有调用方显式给了
	-AllowDisruptiveSwitch 才会被 Remove-ClientEntryObsoleteResources 删除。
#>
function Get-GateObsoleteResources {
	param(
		[Parameter(Mandatory = $true)][ValidateSet('podip', 'external')][string]$ClientEntryMode,
		[Parameter(Mandatory = $true)][ValidateRange(0, 65535)][int]$GateReplicas
	)

	$contract = Get-ClientEntryContract
	$items = @()
	if ($ClientEntryMode -eq 'external') {
		$items += New-ClientEntryObsoleteItem -Kind 'deployment' -Name 'gate' -KicksPlayers $true `
			-CurrentShape 'deployment gate' -KeepHint '-ClientEntryMode podip' `
			-Reason 'gate switches from a Deployment to a StatefulSet (-ClientEntryMode external): every player on the old Deployment is disconnected and has to log in again.'
		$items += New-ClientEntryObsoleteItem -Kind 'service' -Name $contract.GateEntryServiceName `
			-Reason 'In external mode, per-ordinal Services replace the single gate-entry (D90); removing leftovers.'
		return ,$items
	}

	$items += New-ClientEntryObsoleteItem -Kind 'statefulset' -Name 'gate' -KicksPlayers $true `
		-CurrentShape 'statefulset gate' -KeepHint '-ClientEntryMode external' `
		-Reason 'gate switches back from a StatefulSet to a Deployment (-ClientEntryMode podip): every player on the StatefulSet is disconnected and has to log in again.'
	$items += New-ClientEntryObsoleteItem -Kind 'service' -Selector $contract.GateOrdinalLabelKey `
		-Reason 'podip mode has no per-ordinal Services; removing leftovers to release nodePorts.'
	$items += New-ClientEntryObsoleteItem -Kind 'service' -Name $contract.GateHeadlessServiceName `
		-Reason 'podip mode has no gate StatefulSet; removing its headless Service.'
	$items += New-ClientEntryObsoleteItem -Kind 'poddisruptionbudget' -Name $contract.GatePdbName `
		-Reason 'gate PDB with maxUnavailable: 0 blocks Deployment gate eviction and node maintenance; removing in podip mode.'
	if (-not (Test-GateEntryServiceWanted -ClientEntryMode $ClientEntryMode -GateReplicas $GateReplicas)) {
		$items += New-ClientEntryObsoleteItem -Kind 'service' -Name $contract.GateEntryServiceName `
			-Reason "gate replica count is $GateReplicas (not 1): a single gate-entry routes about half the tickets to a different gate, rejected as token_gate_node_mismatch (D90); removing leftovers."
	}
	return ,$items
}

<#
.SYNOPSIS
	切换 -BattleOrchestrator 时 battle 侧要删除的另一种形态(infra namespace)。纯函数。
	-BattleReplicas 0 = "不装配、不删除已部署的池",调用方此时不应调用本函数。
#>
function Get-BattleObsoleteResources {
	param([Parameter(Mandatory = $true)][ValidateSet('deployment', 'agones')][string]$BattleOrchestrator)

	# 金丝雀 battle 池(k8s_deploy.ps1 -CanaryBattleReplicas,发布轨道设计 §2.6)与稳定版同形态、同 kind,名字是 battle-canary。
	# 切换形态时一起删掉另一种 kind 的那一份,否则它会留在集群里继续注册成 canary battle 节点,本次又按新形态另起一份。
	$contract = Get-ClientEntryContract
	if ($BattleOrchestrator -eq 'agones') {
		return ,@(
			(New-ClientEntryObsoleteItem -Kind 'deployment' -Name 'battle' -KicksPlayers $true `
				-CurrentShape 'deployment battle' -KeepHint '-BattleOrchestrator deployment' `
				-Reason 'battle switches from a Deployment to an Agones Fleet: every battle in progress on the old Deployment is voided (announce it first, see ingress_final section 6, batch 2).'),
			(New-ClientEntryObsoleteItem -Kind 'deployment' -Name 'battle-canary' -KicksPlayers $true `
				-CurrentShape 'deployment battle-canary' -KeepHint '-BattleOrchestrator deployment' `
				-Reason 'the canary battle pool switches from a Deployment to an Agones Fleet together with battle: every canary battle in progress on the old Deployment is voided.')
		)
	}
	return ,@(
		(New-ClientEntryObsoleteItem -Kind $contract.AgonesFleetResource -Name 'battle' -ApiGroup $contract.AgonesApiGroup -KicksPlayers $true `
			-CurrentShape 'fleet battle' -KeepHint '-BattleOrchestrator agones' `
			-Reason 'battle switches back from an Agones Fleet to a Deployment: every battle in progress on the Fleet is voided.'),
		(New-ClientEntryObsoleteItem -Kind $contract.AgonesFleetResource -Name 'battle-canary' -ApiGroup $contract.AgonesApiGroup -KicksPlayers $true `
			-CurrentShape 'fleet battle-canary' -KeepHint '-BattleOrchestrator agones' `
			-Reason 'the canary battle pool switches back from an Agones Fleet to a Deployment together with battle: every canary battle in progress on the Fleet is voided.')
	)
}

<#
.SYNOPSIS
	只探测、不删除:Get-GateObsoleteResources / Get-BattleObsoleteResources 清单里哪些条目在集群里确实存在,
	以及其中会踢人(KicksPlayers)的条目的拒绝文本。

.DESCRIPTION
	返回 { Present = @({ Resource; Names }); Refusals = string[] }(都可能为空)。Refusals 与 -AllowDisruptiveSwitch 无关,
	由调用方决定拒绝还是放行 —— 这是"会踢人"判据与拒绝文本的唯一一份:Remove-ClientEntryObsoleteResources 用它做删除前的闸,
	k8s_deploy.ps1 的集群现状预检(Assert-ClientEntryClusterState)在任何写操作之前用它把 battle 与各 zone 一次判完。
	判据:agones.dev 条目先看 CRD 是否注册(-AgonesFleetCrdPresent 为 $null 时遇到才探测一次;没装就不可能有残留,跳过),
	再逐条 `get --ignore-not-found -o name`。任何 kubectl 失败都 throw(查不到不等于不存在,fail-closed)。
	-KicksPlayersOnly:只探测会踢人的条目(预检只要拒绝文本,不为残留清理多打 get)。
#>
function Find-ClientEntryObsoleteResources {
	param(
		[Parameter(Mandatory = $true)][string]$Namespace,
		[Parameter(Mandatory = $true)][AllowEmptyCollection()][object[]]$Resources,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig,
		# Test-AgonesFleetCrdPresent 的结果;$null = 未探测。
		[AllowNull()][object]$AgonesFleetCrdPresent = $null,
		[switch]$KicksPlayersOnly
	)

	$contract = Get-ClientEntryContract
	$agonesPresent = $AgonesFleetCrdPresent
	$present = @()
	foreach ($resource in @($Resources | Where-Object { $null -ne $_ })) {
		if ($KicksPlayersOnly -and -not $resource.KicksPlayers) { continue }
		if ($resource.ApiGroup -eq $contract.AgonesApiGroup) {
			if ($null -eq $agonesPresent) {
				$agonesPresent = Test-AgonesFleetCrdPresent -KubeContext $KubeContext -KubeConfig $KubeConfig
			}
			if (-not $agonesPresent) { continue }
		}
		$target = Get-ClientEntryObsoleteTarget -Resource $resource
		$found = Invoke-ClientEntryKubectl -KubectlArgs (@('get') + $target + @('-n', $Namespace, '--ignore-not-found', '-o', 'name')) `
			-KubeContext $KubeContext -KubeConfig $KubeConfig -CaptureOutput
		$names = @($found.Stdout -split "`r?`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne '' })
		if ($names.Count -eq 0) { continue }
		$present += [pscustomobject]@{ Resource = $resource; Names = $names }
	}

	$refusals = @(foreach ($entry in @($present | Where-Object { $_.Resource.KicksPlayers })) {
		"当前集群是 $($entry.Resource.CurrentShape)($($entry.Names -join ', '),namespace=$Namespace),本次参数会删除它:$($entry.Resource.Reason)" +
			" 要保持现状请显式传 $($entry.Resource.KeepHint);确认要切换请加 -AllowDisruptiveSwitch。"
	})
	return [pscustomobject]@{
		Present  = $present
		Refusals = [string[]]$refusals
	}
}

<#
.SYNOPSIS
	按 Get-GateObsoleteResources / Get-BattleObsoleteResources 的清单删除确实存在的资源,删前逐条 Write-Warning。

.DESCRIPTION
	两趟:先逐条 `get --ignore-not-found -o name` 探测,再统一删除,只对真的删到东西的条目告警(常态重复部署不刷屏)。
	**会踢人的闸(AGENTS §11.3 fail-closed)**:-ClientEntryMode / -BattleOrchestrator 不粘滞,漏传就落回默认值
	podip / deployment。在 external 或 agones 的环境里重跑时漏传一个参数,清单就会指向正在服务的 gate StatefulSet
	或 battle Fleet —— 整个 zone 踢下线、在打的局作废,podip 下集群外还根本连不上。所以第一趟探测后,只要有
	KicksPlayers 的条目在集群里确实存在、而调用方没给 -AllowDisruptiveSwitch,就 throw 并一个都不删
	(不留"删了 gate-entry、没删 gate"的半切换状态)。报错逐条写明"当前集群是 <CurrentShape>"与保持现状要
	显式传的参数(KeepHint),契约测试断言这段文本。确认要切换的维护窗口里,调用方显式加 -AllowDisruptiveSwitch。
	ApiGroup 为 agones.dev 的条目:集群没装 Agones 就不可能有残留,直接跳过(否则 kubectl 报
	"the server doesn't have a resource type")。任何 kubectl 失败都 throw(fail-closed):
	旧工作负载删不掉就继续部署,会得到两套 gate / battle 同时在线。
	DryRun 只打印将执行的删除命令,不探测集群;会踢人的条目额外注明"真实执行需要 -AllowDisruptiveSwitch"。
#>
function Remove-ClientEntryObsoleteResources {
	param(
		[Parameter(Mandatory = $true)][string]$Namespace,
		[Parameter(Mandatory = $true)][AllowEmptyCollection()][object[]]$Resources,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig,
		# 确认本次就是要切换形态、接受踢人 / 作废在打的局。k8s_deploy.ps1 暴露同名参数原样透传,不得默认打开。
		[switch]$AllowDisruptiveSwitch,
		[switch]$DryRun
	)

	if ($DryRun) {
		foreach ($resource in $Resources) {
			$target = Get-ClientEntryObsoleteTarget -Resource $resource
			$guard = if ($resource.KicksPlayers -and -not $AllowDisruptiveSwitch) { '   [if present in cluster: missing -AllowDisruptiveSwitch; real execution will refuse and abort]' } else { '' }
			Write-Host "[dry-run] kubectl delete $($target -join ' ') -n $Namespace --ignore-not-found   # $($resource.Reason)$guard"
		}
		return
	}

	# 第一趟:只探测,不删(判据与拒绝文本见 Find-ClientEntryObsoleteResources)。
	$probe = Find-ClientEntryObsoleteResources -Namespace $Namespace -Resources $Resources -KubeContext $KubeContext -KubeConfig $KubeConfig

	# 闸:会踢人的条目确实存在且未确认 → 全部列出后拒绝,一个都不删。
	if ($probe.Refusals.Count -gt 0 -and -not $AllowDisruptiveSwitch) {
		throw ("拒绝删除正在服务的工作负载(模式参数不粘滞,漏传会落回默认值 podip / deployment),未删除任何资源:`n  - " + ($probe.Refusals -join "`n  - "))
	}

	# 第二趟:删。
	foreach ($entry in @($probe.Present)) {
		Write-Warning "[client-entry] $($entry.Resource.Reason) deleted: $($entry.Names -join ', ') (namespace=$Namespace)"
		Invoke-ClientEntryKubectl -KubectlArgs (@('delete') + $entry.Names + @('-n', $Namespace, '--ignore-not-found')) `
			-KubeContext $KubeContext -KubeConfig $KubeConfig
	}
}

<#
.SYNOPSIS
	external 模式下 gate 缩容后,删除序号 ≥ Replicas 的每序号 Service。

.DESCRIPTION
	StatefulSet 缩容会删掉高序号 Pod,但 apply 不会回收不再生成的 Service:它继续占着自己的 nodePort,
	之后别的 zone 用到这个端口时 apply 会被集群拒绝。只删标签值能解析成整数且 ≥ Replicas 的,
	认不出的标签值只告警不删。DryRun 只打印意图。
#>
function Remove-StaleGateOrdinalServices {
	param(
		[Parameter(Mandatory = $true)][string]$Namespace,
		[Parameter(Mandatory = $true)][ValidateRange(0, 65535)][int]$Replicas,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig,
		[switch]$DryRun
	)

	$contract = Get-ClientEntryContract
	$labelKey = $contract.GateOrdinalLabelKey
	if ($DryRun) {
		Write-Host "[dry-run] kubectl delete service -l $labelKey -n $Namespace   # Delete only per-ordinal Services with ordinal >= $Replicas"
		return
	}

	$result = Invoke-ClientEntryKubectl -KubectlArgs @('get', 'service', '-n', $Namespace, '-l', $labelKey, '-o', 'json') `
		-KubeContext $KubeContext -KubeConfig $KubeConfig -CaptureOutput
	$list = $result.Stdout | ConvertFrom-Json
	$stale = @()
	foreach ($item in @(@(Get-ClientEntryMember -Object $list -Path 'items') | Where-Object { $null -ne $_ })) {
		$serviceName = [string](Get-ClientEntryMember -Object $item -Path 'metadata', 'name')
		$rawOrdinal = [string](Get-ClientEntryMember -Object $item -Path 'metadata', 'labels', $labelKey)
		$ordinal = 0
		if (-not [int]::TryParse($rawOrdinal, [ref]$ordinal)) {
			Write-Warning "[client-entry] service/$serviceName has non-integer $labelKey label '$rawOrdinal'; skipping deletion. Manual review required."
			continue
		}
		if ($ordinal -ge $Replicas) {
			$stale += "service/$serviceName"
		}
	}
	if ($stale.Count -eq 0) { return }

	Write-Warning "[client-entry] gate replicas=$Replicas; deleting excess per-ordinal Services: $($stale -join ', ') (namespace=$Namespace)"
	Invoke-ClientEntryKubectl -KubectlArgs (@('delete') + $stale + @('-n', $Namespace, '--ignore-not-found')) `
		-KubeContext $KubeContext -KubeConfig $KubeConfig
}

# ─────────────────────────────────────────────────────────────────
# 9. login 第三方登录(微信 / QQ)的防误关闸:线上现状 vs 本次参数
# ─────────────────────────────────────────────────────────────────
#
# k8s_deploy.ps1 的 -LoginWeChatAppId / -LoginWeChatEndpoint / -LoginWeChatAllowOpenId / -LoginQQAppId / -LoginQQEndpoint /
# -LoginQQAllowOpenId 不粘滞:漏传就按「没开」渲染 login ConfigMap,上次开着的 provider 随新 Pod 关闭,微信的 Secret login-oauth
# 被删掉;漏传 Endpoint 把沙箱改连生产地址,漏传 AllowOpenId 把 RequireUnionId 翻回 true。apply 不报错,玩家却登不上。
# 小游戏两段(-LoginWeChatMiniGame* / -LoginDouyinMiniGame* 各三个参数,AuthProviders.WeChatMiniGame / DouyinMiniGame,2026-11-12)同理。
# Apple / Google 两段(-LoginApple* / -LoginGoogle* 各两个参数,AuthProviders.Apple / Google,2026-11-13)也一样,只是标识键是 ClientId,
# 没有 RequireUnionId。Apple 段另有注销时撤销令牌的 TeamId / KeyId(-LoginAppleTeamId / -LoginAppleKeyId,2026-11-19):漏传就关掉撤销、
# 删掉它的私钥 Secret,同样要拦。
# 官方通行证一段(-LoginPassport* 四个参数,AuthProviders.Passport,2026-11-26)同理:标识键是 ClientId,另有签发方 Issuer 与管理应用
# AdminClientId 两项;漏传就关掉通行证登录、删掉它的管理凭据 Secret,换了任何一项也要拦。
# 本节的判据由 k8s_deploy.ps1 Assert-LoginAuthProviderClusterState 在写操作之前调用。

# 内部辅助:login.yaml 里一个块映射值的标量 → 字符串;认不出返回 $null。只认生成器会写的形状:双引号(内部不含 \ 与 ")、
# 单引号(内部不含 ')、裸标量(不以引号 / # 开头),都可带「空白 + #」的行尾注释;冒号后什么都没有 = 空串(YAML null)。
# 带转义的引号串宁可判不出,也不猜它的值(调用方按 fail-closed 处理)。
function ConvertFrom-ClientEntryYamlScalar {
	param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$Raw)

	$text = $Raw.Trim()
	if ($text -eq '' -or $text -cmatch '^#') { return '' }
	if ($text -cmatch '^"(?<v>[^"\\]*)"(?:[ \t]+#.*)?\z') { return $Matches['v'] }
	if ($text -cmatch "^'(?<v>[^']*)'(?:[ \t]+#.*)?\z") { return $Matches['v'] }
	if ($text -cmatch '^(?<v>[^"''#][^\t]*?)(?:[ \t]+#.*)?\z') { return $Matches['v'].Trim() }
	return $null
}

<#
.SYNOPSIS
	从 login.yaml 文本里读出顶层 AuthProviders 段(形状同 k8s_deploy.ps1 New-LoginAuthProvidersYaml),供防误关闸比对。纯函数。

.DESCRIPTION
	只认生成器写出的块映射:顶格 `AuthProviders:`,两格缩进的 provider 名,四格缩进的 `键: 值`;空行与整行注释跳过,
	遇到下一个顶格键结束。login 读配置时键名不区分大小写(go-zero conf 先把键转小写),所以顶格键按不区分大小写、可带引号找:
	`authProviders:`、`"AuthProviders":` 之类在 login 里照样生效,写法又不是生成器的,一律记进 Errors(判不出),不当成没开。
	返回 { Present; Providers; Errors }:
	  - Present:有没有顶格 AuthProviders 键(任何大小写 / 引号写法)。
	  - Providers:ordered,provider 名按原样保存、按不区分大小写比较(与 go-zero 一致;只差大小写的两个名字算重复)
	    → { AppId; ClientId; Endpoint; RequireUnionId; HasRequireUnionId; TeamId; KeyId; Issuer; AdminClientId; OtherKeys }。
	    AppId 与 ClientId 是两种标识键(App / 小游戏写 AppId,Apple / Google / 官方通行证写 ClientId),哪种该出现由比对方按 provider 判定;
	    同一个 provider 两个都写记进 Errors。RequireUnionId 缺省 $true(与 login 的缺省一致),HasRequireUnionId 说明它写没写;
	    TeamId / KeyId 是 Apple 注销时撤销令牌的两项,Issuer / AdminClientId 是官方通行证的签发方与管理应用,照样按 provider 记下,
	    哪段该有由比对方判定;
	    AppSecretEnv、PrivateKeyEnv、AdminClientSecretEnv 是生成器常量,读到也不参与比对;其余键名进 OtherKeys(手工改过 ConfigMap 才会有,本次部署会丢掉它们)。
	  - Errors:认不出的形状(同一行带值 / flow 写法、制表符缩进、重复的 AuthProviders / provider / 键、不在 provider 下的键、
	    值认不出、RequireUnionId 不是裸 true / false)。非空时调用方必须当作「判不出」(fail-closed),不能当作没开第三方登录。
	Errors 只写行号与键名,不回显值。
#>
function ConvertFrom-LoginAuthProvidersYaml {
	param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$LoginYaml)

	$providers = [ordered]@{}
	$errors = [System.Collections.Generic.List[string]]::new()
	$lines = @((ConvertTo-ClientEntryLf -Text $LoginYaml) -split "`n")
	$headerIndexes = @(for ($i = 0; $i -lt $lines.Count; $i++) { if ($lines[$i] -match '^["'']?AuthProviders["'']?[ \t]*:') { $i } })
	if ($headerIndexes.Count -eq 0) {
		return [pscustomobject]@{ Present = $false; Providers = $providers; Errors = [string[]]@() }
	}
	if ($headerIndexes.Count -gt 1) {
		$errors.Add("top-level AuthProviders appears $($headerIndexes.Count) times")
	}
	foreach ($headerIndex in $headerIndexes) {
		if ($lines[$headerIndex] -cnotmatch '^AuthProviders[ \t]*:') {
			$errors.Add("line $($headerIndex + 1): the top-level key AuthProviders is not spelled the way the generator writes it (login reads keys case-insensitively, so it still takes effect)")
		}
	}
	if ($lines[$headerIndexes[0]] -notmatch '^["'']?AuthProviders["'']?[ \t]*:[ \t]*(#.*)?\z') {
		$errors.Add("line $($headerIndexes[0] + 1): AuthProviders is not a block mapping (it has a value or a flow mapping on the same line)")
	}

	$current = $null
	$currentName = ''
	$seenKeys = $null
	for ($i = $headerIndexes[0] + 1; $i -lt $lines.Count; $i++) {
		$line = $lines[$i].TrimEnd("`r")
		$lineNo = $i + 1
		if ($line -cmatch '^[ \t]*(#.*)?\z') { continue }
		if ($line -cmatch '^[^ \t]') { break }
		if ($line -cmatch '^ *\t') {
			$errors.Add("line ${lineNo}: tab indentation")
			continue
		}
		if ($line -cmatch '^  (?<name>[A-Za-z0-9_]+)[ \t]*:[ \t]*(#.*)?\z') {
			$currentName = $Matches['name']
			if ($providers.Contains($currentName)) {
				$errors.Add("line ${lineNo}: AuthProviders.$currentName appears more than once")
				$current = $null
				continue
			}
			$current = [pscustomobject]@{ AppId = ''; ClientId = ''; Endpoint = ''; RequireUnionId = $true; HasRequireUnionId = $false; TeamId = ''; KeyId = ''; Issuer = ''; AdminClientId = ''; OtherKeys = [System.Collections.Generic.List[string]]::new() }
			$providers[$currentName] = $current
			$seenKeys = [System.Collections.Generic.HashSet[string]]::new([System.StringComparer]::Ordinal)
			continue
		}
		if ($line -cmatch '^    (?<key>[A-Za-z0-9_]+)[ \t]*:(?<raw>.*)\z') {
			$key = $Matches['key']
			$raw = $Matches['raw']
			if ($null -eq $current) {
				$errors.Add("line ${lineNo}: key $key is not under any recognised provider")
				continue
			}
			if (-not $seenKeys.Add($key)) {
				$errors.Add("line ${lineNo}: AuthProviders.$currentName.$key appears more than once")
				continue
			}
			$value = ConvertFrom-ClientEntryYamlScalar -Raw $raw
			if ($null -eq $value) {
				$errors.Add("line ${lineNo}: the value of AuthProviders.$currentName.$key cannot be read (a quoted string with escapes, a multi-line value or flow style)")
				continue
			}
			switch -CaseSensitive ($key) {
				'AppId' {
					$current.AppId = $value
					if ($seenKeys.Contains('ClientId')) { $errors.Add("line ${lineNo}: AuthProviders.$currentName has both AppId and ClientId") }
				}
				'ClientId' {
					$current.ClientId = $value
					if ($seenKeys.Contains('AppId')) { $errors.Add("line ${lineNo}: AuthProviders.$currentName has both AppId and ClientId") }
				}
				'Endpoint' { $current.Endpoint = $value }
				'TeamId' { $current.TeamId = $value }
				'KeyId' { $current.KeyId = $value }
				'Issuer' { $current.Issuer = $value }
				'AdminClientId' { $current.AdminClientId = $value }
				'AppSecretEnv' { }
				'PrivateKeyEnv' { }
				'AdminClientSecretEnv' { }
				'RequireUnionId' {
					$current.HasRequireUnionId = $true
					# 只认裸 true / false(YAML 1.2 core 的三种大小写写法);带引号就是字符串,login 解析 bool 时拒启,这里判不出。
					if ($raw.Trim() -cmatch '^(?<b>true|True|TRUE|false|False|FALSE)(?:[ \t]+#.*)?\z') {
						$current.RequireUnionId = ($Matches['b'] -ieq 'true')
					}
					else {
						$errors.Add("line ${lineNo}: AuthProviders.$currentName.RequireUnionId is not a bare true / false")
					}
				}
				default { $current.OtherKeys.Add($key) }
			}
			continue
		}
		$errors.Add("line ${lineNo}: unrecognised shape inside AuthProviders (only two-space indented provider names and four-space indented keys are understood)")
	}
	return [pscustomobject]@{ Present = $true; Providers = $providers; Errors = [string[]]$errors.ToArray() }
}

<#
.SYNOPSIS
	login 第三方登录配置「线上现状 vs 本次将渲染的」差异。纯函数,返回 { Drifts = string[]; KeepArgs = string }。

.DESCRIPTION
	-Live 是 ConvertFrom-LoginAuthProvidersYaml 的结果,-OAuthSecretPresent 是 Secret login-oauth 在不在;其余参数是本次的
	-Login* 取值(微信、QQ、微信小游戏、抖音小游戏各三个,Apple、Google 各两个,Apple 另有撤销令牌的两个,官方通行证四个;形状已由 k8s_deploy.ps1
	Get-LoginAuthProviderParamErrors 校验过,这里不再校验)。每个 provider 有自己的标识键:App / 小游戏是 AppId,Apple / Google / 官方通行证是 ClientId
	(下文的「标识」)。判据:
	  - 线上没有、本次新开的 provider:不算差异(开启是显式的)。
	  - 线上有、本次没给标识:关闭(WeChat 还会删掉 Secret login-oauth,小游戏两段各删自己的 AppSecret Secret,开着撤销的 Apple 删它的私钥 Secret)。
	  - 两边都有:标识 / Endpoint / RequireUnionId(Apple / Google 没有这一项)任一不同;线上有生成器不写的键(OtherKeys,
	    写错了种类的标识键,Apple / Google 段里的 RequireUnionId,Apple 之外的段里的 TeamId / KeyId),本次会丢。
	  - Apple 注销时撤销令牌的 TeamId / KeyId:线上有、本次两个都没给 = 关闭撤销(还会删掉它的私钥 Secret);本次给了而任一与线上不同 = 换了。
	    线上没有、本次新开不算差异。
	  - 官方通行证(Passport)的 Issuer / AdminClientId:线上写了而本次的值不同 = 换了;线上没写的一项本次补上不算差异。整段漏传按上面
	    「关闭」那一条报(还会删掉它的管理凭据 Secret)。Passport 之外的段里出现这两个键,算生成器不写的键。
	  - 线上有生成器不生成的 provider(WeChat / QQ / WeChatMiniGame / DouyinMiniGame / Apple / Google / Passport 之外的):本次会丢。
	  - Secret 在、ConfigMap 里却没有 AuthProviders.WeChat、本次也不开微信:会删掉 Secret。像是上次部署中途失败的残留,
	    也算一项差异,让人核对后再决定。
	  - Live.Errors 非空:判不出,整体算一项差异(fail-closed),其余比对照常做。
	小游戏两段的 AppSecret Secret 不探测残留(-OAuthSecretPresent 只管微信 App 那一个):线上与本次都没有这个渠道时,删掉一个没人引用的 Secret 不影响登录。
	KeepArgs:按线上现状「要保持就照传」的参数串(只含生成器生成的四个 provider;线上一个都没有时为空串)。值只在落进安全字符集时回显
	(AppId 为 [A-Za-z0-9_.-];Endpoint 为 http(s)://主机[:端口][/路径],与 k8s_deploy.ps1 参数门禁同一形状;Apple 段的 TeamId / KeyId
	为 10 位 [A-Z0-9],照传串里是 -LoginAppleTeamId / -LoginAppleKeyId;Passport 段的 Issuer 与参数门禁对它的形状相同、AdminClientId 同 AppId 的
	字符集,照传串里是 -LoginPassportIssuer / -LoginPassportAdminClientId),否则写 <see ConfigMap>,
	不把手改进去的任意文本打进日志,也不让人照抄形状不对的值。只比字符集与形状:端口范围(1–65535)与「非 dev 档不收 http://」
	这两项不在这里复查,照抄后由下一次部署的参数门禁(Get-LoginAuthProviderParamErrors)在写操作之前报出。
	文本里不会有密钥:本函数拿不到 Secret 的值。「确认要改」的开关名由调用方拼在结尾。
#>
function Get-LoginAuthProviderDrift {
	param(
		[Parameter(Mandatory = $true)]$Live,
		[Parameter(Mandatory = $true)][bool]$OAuthSecretPresent,
		[AllowEmptyString()][string]$WeChatAppId = '',
		[AllowEmptyString()][string]$WeChatEndpoint = '',
		[bool]$WeChatAllowOpenId = $false,
		[AllowEmptyString()][string]$QQAppId = '',
		[AllowEmptyString()][string]$QQEndpoint = '',
		[bool]$QQAllowOpenId = $false,
		[AllowEmptyString()][string]$WeChatMiniGameAppId = '',
		[AllowEmptyString()][string]$WeChatMiniGameEndpoint = '',
		[bool]$WeChatMiniGameAllowOpenId = $false,
		[AllowEmptyString()][string]$DouyinMiniGameAppId = '',
		[AllowEmptyString()][string]$DouyinMiniGameEndpoint = '',
		[bool]$DouyinMiniGameAllowOpenId = $false,
		[AllowEmptyString()][string]$AppleClientId = '',
		[AllowEmptyString()][string]$AppleEndpoint = '',
		[AllowEmptyString()][string]$GoogleClientId = '',
		[AllowEmptyString()][string]$GoogleEndpoint = '',
		[AllowEmptyString()][string]$AppleTeamId = '',
		[AllowEmptyString()][string]$AppleKeyId = '',
		[AllowEmptyString()][string]$PassportIssuer = '',
		[AllowEmptyString()][string]$PassportClientId = '',
		[AllowEmptyString()][string]$PassportEndpoint = '',
		[AllowEmptyString()][string]$PassportAdminClientId = ''
	)

	$contract = Get-ClientEntryContract
	$secretName = $contract.LoginOAuthSecretName
	$drifts = [System.Collections.Generic.List[string]]::new()
	$keepArgs = [System.Collections.Generic.List[string]]::new()
	# Providers 是解析结果里的 [ordered] 表,也可能是经 JSON 往返后的 pscustomobject:
	# 取值一律经 Get-ClientEntryMember(两者都不区分大小写),名字表按两种形状分别列。
	$liveProviders = Get-ClientEntryMember -Object $Live -Path 'Providers'
	$liveProviderNames = @()
	if ($liveProviders -is [System.Collections.IDictionary]) { $liveProviderNames = @($liveProviders.Keys) }
	elseif ($null -ne $liveProviders) { $liveProviderNames = @($liveProviders.PSObject.Properties | ForEach-Object { $_.Name }) }
	$liveErrors = @(@(Get-ClientEntryMember -Object $Live -Path 'Errors') | Where-Object { -not [string]::IsNullOrEmpty($_) })
	if (@($liveErrors).Count -gt 0) {
		$drifts.Add("the AuthProviders section of the live login ConfigMap cannot be read ($(@($liveErrors) -join '; ')), so it is unknown whether this deployment turns third-party login off or changes it")
	}

	# CloseTail:关掉这个 provider 时部署还会顺带做的事,拼在「turned off as new Pods come up」后面。小游戏两段的 AppSecret 各有一个单键 Secret
	# (k8s_deploy.ps1 的工作负载密钥目录),关掉时一并删;这里不写它们的 Secret 名,不和那张表多出一处要逐字相等的约定。
	# IdKey / OtherIdKey:这个 provider 的标识键与另一种(写错了种类)。AllowParam 为空 = 没有 RequireUnionId 这一项(Apple / Google / Passport)。
	$wanted = @(
		[pscustomobject]@{ Name = 'WeChat'; IdKey = 'AppId'; OtherIdKey = 'ClientId'; Param = '-LoginWeChatAppId'; EndpointParam = '-LoginWeChatEndpoint'; AllowParam = '-LoginWeChatAllowOpenId'; AppId = $WeChatAppId; Endpoint = $WeChatEndpoint; AllowOpenId = $WeChatAllowOpenId; CloseTail = ", and Secret $secretName is deleted" }
		[pscustomobject]@{ Name = 'QQ'; IdKey = 'AppId'; OtherIdKey = 'ClientId'; Param = '-LoginQQAppId'; EndpointParam = '-LoginQQEndpoint'; AllowParam = '-LoginQQAllowOpenId'; AppId = $QQAppId; Endpoint = $QQEndpoint; AllowOpenId = $QQAllowOpenId; CloseTail = '' }
		[pscustomobject]@{ Name = 'WeChatMiniGame'; IdKey = 'AppId'; OtherIdKey = 'ClientId'; Param = '-LoginWeChatMiniGameAppId'; EndpointParam = '-LoginWeChatMiniGameEndpoint'; AllowParam = '-LoginWeChatMiniGameAllowOpenId'; AppId = $WeChatMiniGameAppId; Endpoint = $WeChatMiniGameEndpoint; AllowOpenId = $WeChatMiniGameAllowOpenId; CloseTail = ', and its AppSecret Secret is deleted' }
		[pscustomobject]@{ Name = 'DouyinMiniGame'; IdKey = 'AppId'; OtherIdKey = 'ClientId'; Param = '-LoginDouyinMiniGameAppId'; EndpointParam = '-LoginDouyinMiniGameEndpoint'; AllowParam = '-LoginDouyinMiniGameAllowOpenId'; AppId = $DouyinMiniGameAppId; Endpoint = $DouyinMiniGameEndpoint; AllowOpenId = $DouyinMiniGameAllowOpenId; CloseTail = ', and its AppSecret Secret is deleted' }
		[pscustomobject]@{ Name = 'Apple'; IdKey = 'ClientId'; OtherIdKey = 'AppId'; Param = '-LoginAppleClientId'; EndpointParam = '-LoginAppleEndpoint'; AllowParam = ''; AppId = $AppleClientId; Endpoint = $AppleEndpoint; AllowOpenId = $false; CloseTail = '' }
		[pscustomobject]@{ Name = 'Google'; IdKey = 'ClientId'; OtherIdKey = 'AppId'; Param = '-LoginGoogleClientId'; EndpointParam = '-LoginGoogleEndpoint'; AllowParam = ''; AppId = $GoogleClientId; Endpoint = $GoogleEndpoint; AllowOpenId = $false; CloseTail = '' }
		[pscustomobject]@{ Name = 'Passport'; IdKey = 'ClientId'; OtherIdKey = 'AppId'; Param = '-LoginPassportClientId'; EndpointParam = '-LoginPassportEndpoint'; AllowParam = ''; AppId = $PassportClientId; Endpoint = $PassportEndpoint; AllowOpenId = $false; CloseTail = ', and its admin credential Secret is deleted' }
	)
	foreach ($w in $wanted) {
		$live = Get-ClientEntryMember -Object $liveProviders -Path $w.Name
		if ($null -eq $live) { continue }

		$liveAppId = [string](Get-ClientEntryMember -Object $live -Path $w.IdKey)
		$liveWrongId = [string](Get-ClientEntryMember -Object $live -Path $w.OtherIdKey)
		$liveEndpoint = [string](Get-ClientEntryMember -Object $live -Path 'Endpoint')
		# 缺这个成员按 login 的缺省 true 算([bool]$null 是 $false,不能直接转)。
		$liveRequireUnionIdRaw = Get-ClientEntryMember -Object $live -Path 'RequireUnionId'
		$liveRequireUnionId = if ($null -eq $liveRequireUnionIdRaw) { $true } else { [bool]$liveRequireUnionIdRaw }
		$liveOtherKeys = @(@(Get-ClientEntryMember -Object $live -Path 'OtherKeys') | Where-Object { -not [string]::IsNullOrEmpty($_) })
		# 生成器不会写的键:写错了种类的标识键;没有 unionid 策略的渠道写了 RequireUnionId(经 JSON 往返的旧对象没有 HasRequireUnionId 成员,
		# 那时按值判断:只有 false 能看出来写过)。
		if ($liveWrongId -ne '') { $liveOtherKeys += $w.OtherIdKey }
		if ($w.AllowParam -eq '') {
			$hasRequireUnionId = [bool](Get-ClientEntryMember -Object $live -Path 'HasRequireUnionId')
			if ($hasRequireUnionId -or -not $liveRequireUnionId) { $liveOtherKeys += 'RequireUnionId' }
		}
		# Apple 注销时撤销令牌的两项:只有 Apple 段该有,别的段写了就是生成器不写的键。经 JSON 往返的旧对象没有这两个成员,按没写算。
		$liveRevoke = [ordered]@{
			TeamId = [string](Get-ClientEntryMember -Object $live -Path 'TeamId')
			KeyId  = [string](Get-ClientEntryMember -Object $live -Path 'KeyId')
		}
		$isApple = $w.Name -ceq 'Apple'
		$liveHasRevoke = $isApple -and ($liveRevoke.TeamId -ne '' -or $liveRevoke.KeyId -ne '')
		if (-not $isApple) {
			foreach ($key in @($liveRevoke.Keys)) { if ($liveRevoke[$key] -ne '') { $liveOtherKeys += $key } }
		}
		# 官方通行证的两项(签发方 Issuer、管理应用 AdminClientId):只有 Passport 段该有,别的段写了就是生成器不写的键。
		# 经 JSON 往返的旧对象没有这两个成员,按没写算。
		$livePassport = [ordered]@{
			Issuer        = [string](Get-ClientEntryMember -Object $live -Path 'Issuer')
			AdminClientId = [string](Get-ClientEntryMember -Object $live -Path 'AdminClientId')
		}
		$isPassport = $w.Name -ceq 'Passport'
		if (-not $isPassport) {
			foreach ($key in @($livePassport.Keys)) { if ($livePassport[$key] -ne '') { $liveOtherKeys += $key } }
		}

		$shownAppId = if ($liveAppId -cmatch '^[A-Za-z0-9_.-]+\z') { $liveAppId } else { '<see ConfigMap>' }
		$keepArgs.Add("$($w.Param) $shownAppId")
		if ($liveEndpoint -ne '') {
			# 白名单与 k8s_deploy.ps1 Get-LoginAuthProviderParamErrors 的 Endpoint 形状同一口径(只用于决定回显与否):照传串要能原样
			# 粘贴;形状之外的(含 shell 元字符、用户信息、查询串)一律不回显。端口范围与档位对 http:// 的限制不在这里复查(见函数说明)。
			$shownEndpoint = if ($liveEndpoint -cmatch '^https?://[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?(?::[0-9]{1,5})?(?:/[A-Za-z0-9._~%/-]*)?\z') { $liveEndpoint } else { '<see ConfigMap>' }
			$keepArgs.Add("$($w.EndpointParam) $shownEndpoint")
		}
		if ($w.AllowParam -ne '' -and -not $liveRequireUnionId) { $keepArgs.Add($w.AllowParam) }
		if ($liveHasRevoke) {
			foreach ($key in @($liveRevoke.Keys)) {
				if ($liveRevoke[$key] -eq '') { continue }
				$shownRevoke = if ($liveRevoke[$key] -cmatch '^[A-Z0-9]{10}\z') { $liveRevoke[$key] } else { '<see ConfigMap>' }
				$keepArgs.Add("-LoginApple$key $shownRevoke")
			}
		}
		if ($isPassport) {
			foreach ($key in @($livePassport.Keys)) {
				if ($livePassport[$key] -eq '') { continue }
				# 白名单与 k8s_deploy.ps1 Get-LoginAuthProviderParamErrors 对这两项的形状同一口径(只用于决定回显与否):Issuer 的路径逐段非空、
				# 不带末尾的 /,AdminClientId 同 AppId 的字符集。
				$shape = if ($key -ceq 'Issuer') { '^https?://[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?(?::[0-9]{1,5})?(?:/[A-Za-z0-9._~%-]+)*\z' } else { '^[A-Za-z0-9_.-]+\z' }
				$shownPassport = if ($livePassport[$key] -cmatch $shape) { $livePassport[$key] } else { '<see ConfigMap>' }
				$keepArgs.Add("-LoginPassport$key $shownPassport")
			}
		}

		if ([string]::IsNullOrEmpty($w.AppId)) {
			$closeTail = if ($liveHasRevoke) { ', and its private key Secret is deleted' } else { $w.CloseTail }
			$drifts.Add("AuthProviders.$($w.Name) is on in the live login ConfigMap and $($w.Param) was not given: $($w.Name) login is turned off as new Pods come up$closeTail")
			continue
		}
		if ($liveAppId -cne $w.AppId) {
			$what = if ($w.IdKey -ceq 'ClientId') { 'changed the client ID: every client that still requests tokens with the old ID is rejected on an aud mismatch' } else { 'changed the app ID' }
			$drifts.Add("AuthProviders.$($w.Name).$($w.IdKey) differs from the live one ($($w.Param) $what)")
		}
		if ($liveEndpoint -cne $w.Endpoint) {
			$change = if ($w.Endpoint -eq '') { 'the live one is a custom Endpoint (sandbox) and ' + $w.EndpointParam + ' was not given, so login switches to the production address' }
			elseif ($liveEndpoint -eq '') { 'the live one is the production address and ' + $w.EndpointParam + ' switches login to a custom Endpoint' }
			else { $w.EndpointParam + ' differs from the live custom Endpoint' }
			$drifts.Add("AuthProviders.$($w.Name).Endpoint: $change")
		}
		$wantRequireUnionId = -not $w.AllowOpenId
		if ($w.AllowParam -ne '' -and $liveRequireUnionId -ne $wantRequireUnionId) {
			$change = if ($wantRequireUnionId) { "the live value is false (accounts are created by openid) and $($w.AllowParam) was not given, so it goes back to true and players without a unionid can no longer log in" }
			else { "the live value is true and $($w.AllowParam) changes it to false (once unionid becomes available, one player splits into two accounts)" }
			$drifts.Add("AuthProviders.$($w.Name).RequireUnionId: $change")
		}
		if ($liveHasRevoke) {
			$wantRevoke = @{ TeamId = $AppleTeamId; KeyId = $AppleKeyId }
			if ([string]::IsNullOrEmpty($AppleTeamId) -and [string]::IsNullOrEmpty($AppleKeyId)) {
				$drifts.Add("AuthProviders.Apple revokes tokens on account deletion in the live login ConfigMap and -LoginAppleTeamId / -LoginAppleKeyId were not given: deleting an Apple account no longer revokes its token (the player is only told to revoke it by hand), and its private key Secret is deleted")
			}
			else {
				foreach ($key in @($liveRevoke.Keys)) {
					if ($liveRevoke[$key] -cne [string]$wantRevoke[$key]) {
						$drifts.Add("AuthProviders.Apple.$key differs from the live one (-LoginApple$key changed: if the Team ID, the Key ID and the private key do not belong together, every Apple token revocation on account deletion fails)")
					}
				}
			}
		}
		if ($isPassport) {
			# 线上写了而本次不同 = 换了;线上没写的一项(手改过的段)本次补上不算差异。走到这里本次给了标识,参数门禁已保证另两项也给了。
			$wantPassport = @{ Issuer = $PassportIssuer; AdminClientId = $PassportAdminClientId }
			foreach ($key in @($livePassport.Keys)) {
				if ($livePassport[$key] -eq '' -or $livePassport[$key] -ceq [string]$wantPassport[$key]) { continue }
				$what = if ($key -ceq 'Issuer') { 'changed the issuer: every token signed by the old issuer is rejected on an iss mismatch' } else { 'changed the admin application: if it does not match the injected ClientSecret, deleting an account cannot remove the user from the passport' }
				$drifts.Add("AuthProviders.Passport.$key differs from the live one (-LoginPassport$key $what)")
			}
		}
		if (@($liveOtherKeys).Count -gt 0) {
			$drifts.Add("AuthProviders.$($w.Name) in the live login ConfigMap has keys the generator does not write ($(@($liveOtherKeys) -join ', ')); this deployment drops them")
		}
	}

	# 名字比较不区分大小写,与上面经 Get-ClientEntryMember 按名字取值的口径一致。
	$generatedNames = @($wanted | ForEach-Object { $_.Name })
	foreach ($name in $liveProviderNames) {
		if ($name -in $generatedNames) { continue }
		$drifts.Add("the live login ConfigMap has AuthProviders.$name, which the generator does not produce; this deployment drops it")
	}

	if ($OAuthSecretPresent -and [string]::IsNullOrEmpty($WeChatAppId) -and $null -eq (Get-ClientEntryMember -Object $liveProviders -Path 'WeChat')) {
		$drifts.Add("the namespace has Secret $secretName (WeChat AppSecret) but the login ConfigMap has no AuthProviders.WeChat (probably left over from a deployment that failed halfway); -LoginWeChatAppId was not given, so it is deleted")
	}

	return [pscustomobject]@{ Drifts = [string[]]$drifts.ToArray(); KeepArgs = ($keepArgs -join ' ') }
}

<#
.SYNOPSIS
	读一个 zone namespace 里 login 第三方登录配置的线上现状。只读,返回 { ConfigMapPresent; Live; OAuthSecretPresent }。

.DESCRIPTION
	名字一律取自 Get-ClientEntryContract(LoginConfigMapName / LoginConfigMapKey / LoginOAuthSecretName)。
	ConfigMap 不存在 = 线上没有 login 配置(首次部署,或 namespace 已删):Live.Present 为 $false。ConfigMap 在却没有配置键、
	或返回不是 JSON:记进 Live.Errors(判不出,调用方 fail-closed)。Secret 只用 `-o name` 探测存在性,本进程不读它的值。
	任何 kubectl 失败都 throw(集群不可达、Forbidden):查不到不等于没开。不支持 DryRun,调用方在 DryRun 下不调用。
#>
function Get-LoginAuthProviderLiveState {
	param(
		[Parameter(Mandatory = $true)][string]$Namespace,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig
	)

	$contract = Get-ClientEntryContract
	$configMap = Invoke-ClientEntryKubectl -KubectlArgs @('get', 'configmap', $contract.LoginConfigMapName, '-n', $Namespace, '--ignore-not-found', '-o', 'json') `
		-KubeContext $KubeContext -KubeConfig $KubeConfig -CaptureOutput
	$secret = Invoke-ClientEntryKubectl -KubectlArgs @('get', 'secret', $contract.LoginOAuthSecretName, '-n', $Namespace, '--ignore-not-found', '-o', 'name') `
		-KubeContext $KubeContext -KubeConfig $KubeConfig -CaptureOutput
	$secretPresent = -not [string]::IsNullOrWhiteSpace($secret.Stdout)

	if ([string]::IsNullOrWhiteSpace($configMap.Stdout)) {
		return [pscustomobject]@{ ConfigMapPresent = $false; Live = (ConvertFrom-LoginAuthProvidersYaml -LoginYaml ''); OAuthSecretPresent = $secretPresent }
	}
	$unreadable = {
		param([string]$Reason)
		[pscustomobject]@{ Present = $true; Providers = [ordered]@{}; Errors = [string[]]@($Reason) }
	}
	$document = $null
	try { $document = $configMap.Stdout | ConvertFrom-Json -ErrorAction Stop }
	catch {
		return [pscustomobject]@{ ConfigMapPresent = $true; Live = (& $unreadable "configmap/$($contract.LoginConfigMapName) did not come back as JSON"); OAuthSecretPresent = $secretPresent }
	}
	$loginYaml = Get-ClientEntryMember -Object $document -Path 'data', $contract.LoginConfigMapKey
	if ($null -eq $loginYaml) {
		return [pscustomobject]@{ ConfigMapPresent = $true; Live = (& $unreadable "configmap/$($contract.LoginConfigMapName) has no data.$($contract.LoginConfigMapKey)"); OAuthSecretPresent = $secretPresent }
	}
	return [pscustomobject]@{ ConfigMapPresent = $true; Live = (ConvertFrom-LoginAuthProvidersYaml -LoginYaml ([string]$loginYaml)); OAuthSecretPresent = $secretPresent }
}

# ─────────────────────────────────────────────────────────────────
# 10. login 口令登录(PasswordAuth)的防误关闸:线上现状 vs 本次开关
# ─────────────────────────────────────────────────────────────────
#
# k8s_deploy.ps1 的 -LoginPasswordAuth 不粘滞:漏传就按「没开」渲染 login 的配置模板,新 Pod 不再注入口令库连接串。login 读的是
# 运维预置的 runtimeConfigSecret,那里的 PasswordAuth 还开着,于是滚到的 Pod 因为变量缺失拒绝启动,之后任何 login Pod 重建都起不来。
# 本节的判据由 k8s_deploy.ps1 Assert-LoginPasswordAuthClusterState 在写操作之前调用。与第 9 节分开写:两边读的是同一份 ConfigMap 里互不相干的两段,判据各自独立。

<#
.SYNOPSIS
	从 login.yaml 文本里读出顶层 PasswordAuth 段开没开(形状同 k8s_deploy.ps1 New-LoginPasswordAuthYaml),供防误关闸比对。纯函数。

.DESCRIPTION
	只认生成器写出的块映射:顶格 `PasswordAuth:`,两格缩进的 `键: 值`;空行与整行注释跳过,遇到下一个顶格键结束。
	login 读配置时键名不区分大小写,所以顶格键按不区分大小写、可带引号找:`passwordAuth:`、`"PasswordAuth":` 在 login 里照样生效,
	写法又不是生成器的,一律记进 Errors(判不出),不当成没开。顶格的 DevPasswordAuth 是另一个键,不算。
	返回 { Present; Enabled; Errors }:
	  - Present:有没有顶格 PasswordAuth 键(任何大小写 / 引号写法)。
	  - Enabled:段里的 Enabled 是不是 true。没有这一行按 login 的缺省 false。
	  - Errors:认不出的形状(顶格键写法不是生成器的、出现多次、同一行带值、制表符缩进、Enabled 重复或不是裸 true / false、
	    段里有不是两格缩进 `键: 值` 的行)。非空时调用方必须当作「判不出」(fail-closed),不能当作没开口令登录。
	Errors 只写行号与键名,不回显值。
#>
function ConvertFrom-LoginPasswordAuthYaml {
	param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$LoginYaml)

	$errors = [System.Collections.Generic.List[string]]::new()
	$lines = @((ConvertTo-ClientEntryLf -Text $LoginYaml) -split "`n")
	$headerIndexes = @(for ($i = 0; $i -lt $lines.Count; $i++) { if ($lines[$i] -match '^["'']?PasswordAuth["'']?[ \t]*:') { $i } })
	if ($headerIndexes.Count -eq 0) {
		return [pscustomobject]@{ Present = $false; Enabled = $false; Errors = [string[]]@() }
	}
	if ($headerIndexes.Count -gt 1) {
		$errors.Add("top-level PasswordAuth appears $($headerIndexes.Count) times")
	}
	foreach ($headerIndex in $headerIndexes) {
		if ($lines[$headerIndex] -cnotmatch '^PasswordAuth[ \t]*:') {
			$errors.Add("line $($headerIndex + 1): the top-level key PasswordAuth is not spelled the way the generator writes it (login reads keys case-insensitively, so it still takes effect)")
		}
	}
	if ($lines[$headerIndexes[0]] -notmatch '^["'']?PasswordAuth["'']?[ \t]*:[ \t]*(#.*)?\z') {
		$errors.Add("line $($headerIndexes[0] + 1): PasswordAuth is not a block mapping (it has a value on the same line)")
	}

	$enabled = $false
	$enabledSeen = $false
	for ($i = $headerIndexes[0] + 1; $i -lt $lines.Count; $i++) {
		$line = $lines[$i].TrimEnd("`r")
		$lineNo = $i + 1
		if ($line -cmatch '^[ \t]*(#.*)?\z') { continue }
		if ($line -cmatch '^[^ \t]') { break }
		if ($line -cmatch '^ *\t') {
			$errors.Add("line ${lineNo}: tab indentation")
			continue
		}
		$key = ''
		$raw = ''
		if ($line -cmatch '^  (?<key>[A-Za-z0-9_]+)[ \t]*:(?<raw>.*)\z') {
			$key = $Matches['key']
			$raw = $Matches['raw']
		}
		else {
			$errors.Add("line ${lineNo}: unrecognised shape inside PasswordAuth (only two-space indented 'Key: value' lines are understood)")
			continue
		}
		# login 读键名不区分大小写:enabled / ENABLED 同样生效,按同一个键处理。
		if ($key -ine 'Enabled') { continue }
		if ($enabledSeen) {
			$errors.Add("line ${lineNo}: PasswordAuth.Enabled appears more than once")
			continue
		}
		$enabledSeen = $true
		# 只认裸 true / false;带引号是字符串,login 解析 bool 时拒绝启动,这里判不出。
		if ($raw.Trim() -cmatch '^(?<b>true|True|TRUE|false|False|FALSE)(?:[ \t]+#.*)?\z') {
			$enabled = ($Matches['b'] -ieq 'true')
		}
		else {
			$errors.Add("line ${lineNo}: PasswordAuth.Enabled is not a bare true / false")
		}
	}
	return [pscustomobject]@{ Present = $true; Enabled = $enabled; Errors = [string[]]$errors.ToArray() }
}

<#
.SYNOPSIS
	login 口令登录「线上现状 vs 本次开关」的差异。纯函数,返回 { Drifts = string[]; KeepArgs = string }。

.DESCRIPTION
	-Live 是 ConvertFrom-LoginPasswordAuthYaml 的结果,-Enabled 是本次给没给 -LoginPasswordAuth。判据:
	  - 线上没开、本次新开:不算差异(开启是显式的)。
	  - 线上开着、本次没给:关闭。新 Pod 不再有连接串、Secret 被删,而运行配置里口令登录还开着。
	  - 线上开着、本次也给:不算差异。段里的各项上限每次按 go/login/etc/login.yaml 重写,连接串变了由 Pod 模板指纹滚动,都是显式的改动。
	  - Live.Errors 非空:判不出。本次没给开关时算一项差异(fail-closed);本次给了开关则不拦:模板会被整段重写成生成器的形状。
	KeepArgs:线上开着或判不出时是 '-LoginPasswordAuth',否则空串。「确认要关」的开关名由调用方拼在结尾。
	文本里没有密钥:本函数拿不到连接串。
#>
function Get-LoginPasswordAuthDrift {
	param(
		[Parameter(Mandatory = $true)]$Live,
		[Parameter(Mandatory = $true)][bool]$Enabled
	)

	$drifts = [System.Collections.Generic.List[string]]::new()
	$liveErrors = @(@(Get-ClientEntryMember -Object $Live -Path 'Errors') | Where-Object { -not [string]::IsNullOrEmpty($_) })
	$liveEnabled = [bool](Get-ClientEntryMember -Object $Live -Path 'Enabled')
	if ($Enabled) {
		return [pscustomobject]@{ Drifts = [string[]]@(); KeepArgs = '' }
	}
	if (@($liveErrors).Count -gt 0) {
		$drifts.Add("the PasswordAuth section of the live login ConfigMap cannot be read ($(@($liveErrors) -join '; ')), so it is unknown whether this deployment turns password login off")
	}
	if ($liveEnabled) {
		$drifts.Add('password login is on in the live login ConfigMap and -LoginPasswordAuth was not given: new login Pods are rendered without the connection string while the runtime config Secret still enables PasswordAuth, so every Pod the rollout replaces refuses to start')
	}
	$keepArgs = if ($drifts.Count -gt 0) { '-LoginPasswordAuth' } else { '' }
	return [pscustomobject]@{ Drifts = [string[]]$drifts.ToArray(); KeepArgs = $keepArgs }
}

<#
.SYNOPSIS
	读一个 zone namespace 里 login 配置模板的 PasswordAuth 段现状。只读,返回 { ConfigMapPresent; Live }。

.DESCRIPTION
	名字取自 Get-ClientEntryContract(LoginConfigMapName / LoginConfigMapKey),与第 9 节读的是同一份 ConfigMap。
	ConfigMap 不存在 = 线上没有 login 配置(首次部署,或 namespace 已删):Live.Present 为 $false。ConfigMap 在却没有配置键、
	或返回不是 JSON:记进 Live.Errors(判不出,调用方 fail-closed)。
	任何 kubectl 失败都 throw(集群不可达、Forbidden):查不到不等于没开。不支持 DryRun,调用方在 DryRun 下不调用。
	这里看的是部署脚本上次渲染的模板,不是 login 实际读的 runtimeConfigSecret:本进程不读那份 Secret 的值。
#>
function Get-LoginPasswordAuthLiveState {
	param(
		[Parameter(Mandatory = $true)][string]$Namespace,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig
	)

	$contract = Get-ClientEntryContract
	$configMap = Invoke-ClientEntryKubectl -KubectlArgs @('get', 'configmap', $contract.LoginConfigMapName, '-n', $Namespace, '--ignore-not-found', '-o', 'json') `
		-KubeContext $KubeContext -KubeConfig $KubeConfig -CaptureOutput
	if ([string]::IsNullOrWhiteSpace($configMap.Stdout)) {
		return [pscustomobject]@{ ConfigMapPresent = $false; Live = (ConvertFrom-LoginPasswordAuthYaml -LoginYaml '') }
	}
	$unreadable = {
		param([string]$Reason)
		[pscustomobject]@{ Present = $true; Enabled = $false; Errors = [string[]]@($Reason) }
	}
	$document = $null
	try { $document = $configMap.Stdout | ConvertFrom-Json -ErrorAction Stop }
	catch {
		return [pscustomobject]@{ ConfigMapPresent = $true; Live = (& $unreadable "configmap/$($contract.LoginConfigMapName) did not come back as JSON") }
	}
	$loginYaml = Get-ClientEntryMember -Object $document -Path 'data', $contract.LoginConfigMapKey
	if ($null -eq $loginYaml) {
		return [pscustomobject]@{ ConfigMapPresent = $true; Live = (& $unreadable "configmap/$($contract.LoginConfigMapName) has no data.$($contract.LoginConfigMapKey)") }
	}
	return [pscustomobject]@{ ConfigMapPresent = $true; Live = (ConvertFrom-LoginPasswordAuthYaml -LoginYaml ([string]$loginYaml)) }
}

# ─────────────────────────────────────────────────────────────────
# 11. login 实名与防沉迷(AntiAddiction)的防误关闸:线上现状 vs 本次参数
# ─────────────────────────────────────────────────────────────────
#
# k8s_deploy.ps1 的 -LoginNppaAppId / -LoginNppaBizId 不粘滞:漏传就按「没开」渲染 login 的配置模板,新 Pod 不再注入国家系统的 secretKey
# (Secret login-nppa 也被删)。login 读的是运维预置的 runtimeConfigSecret,那里的 AntiAddiction 还开着,于是滚到的 Pod 因为变量缺失拒绝启动;
# 换了 AppId / BizId,注入的 secretKey 与运行配置里的应用对不上。本节的判据由 k8s_deploy.ps1 Assert-LoginAntiAddictionClusterState 在写操作之前调用;
# 与第 9、10 节各自独立:读的是同一份 ConfigMap 里互不相干的段。

<#
.SYNOPSIS
	从 login.yaml 文本里读出顶层 AntiAddiction 段的开关与国家系统的应用标识(形状同 k8s_deploy.ps1 New-LoginAntiAddictionYaml),供防误关闸比对。纯函数。

.DESCRIPTION
	只认生成器写出的块映射:顶格 `AntiAddiction:`,两格缩进的 `键: 值`,其中 `Nppa:` 下是四格缩进的 `键: 值`;空行与整行注释跳过,遇到下一个顶格键结束。
	login 读键名不区分大小写,所以顶格键按不区分大小写、可带引号找,写法不是生成器的记进 Errors(判不出),不当成没开。
	返回 { Present; Enabled; AppId; BizId; Errors }:
	  - Enabled:段里的 Enabled 是不是 true,没有这一行按 login 的缺省 false;
	  - AppId / BizId:Nppa 下的双引号标量(生成器的字符集 [A-Za-z0-9_.-]),没有这一行是空串;
	  - Errors:认不出的形状(顶格键写法不是生成器的、出现多次、同一行带值、制表符缩进、Enabled 不是裸 true / false、AppId / BizId 不是
	    生成器写法的双引号标量、这三个键重复、四格缩进的行不在 Nppa 下、别的缩进)。非空时调用方必须当作「判不出」(fail-closed)。
	Errors 只写行号与键名,不回显值。
#>
function ConvertFrom-LoginAntiAddictionYaml {
	param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$LoginYaml)

	$errors = [System.Collections.Generic.List[string]]::new()
	$lines = @((ConvertTo-ClientEntryLf -Text $LoginYaml) -split "`n")
	$headerIndexes = @(for ($i = 0; $i -lt $lines.Count; $i++) { if ($lines[$i] -match '^["'']?AntiAddiction["'']?[ \t]*:') { $i } })
	if ($headerIndexes.Count -eq 0) {
		return [pscustomobject]@{ Present = $false; Enabled = $false; AppId = ''; BizId = ''; Errors = [string[]]@() }
	}
	if ($headerIndexes.Count -gt 1) {
		$errors.Add("top-level AntiAddiction appears $($headerIndexes.Count) times")
	}
	foreach ($headerIndex in $headerIndexes) {
		if ($lines[$headerIndex] -cnotmatch '^AntiAddiction[ \t]*:') {
			$errors.Add("line $($headerIndex + 1): the top-level key AntiAddiction is not spelled the way the generator writes it (login reads keys case-insensitively, so it still takes effect)")
		}
	}
	if ($lines[$headerIndexes[0]] -notmatch '^["'']?AntiAddiction["'']?[ \t]*:[ \t]*(#.*)?\z') {
		$errors.Add("line $($headerIndexes[0] + 1): AntiAddiction is not a block mapping (it has a value on the same line)")
	}

	$values = @{}
	$inNppa = $false
	for ($i = $headerIndexes[0] + 1; $i -lt $lines.Count; $i++) {
		$line = $lines[$i].TrimEnd("`r")
		$lineNo = $i + 1
		if ($line -cmatch '^[ \t]*(#.*)?\z') { continue }
		if ($line -cmatch '^[^ \t]') { break }
		if ($line -cmatch '^ *\t') {
			$errors.Add("line ${lineNo}: tab indentation")
			continue
		}
		# login 读键名不区分大小写:enabled / appid 同样生效,按同一个键处理。
		if ($line -cmatch '^  (?<key>[A-Za-z0-9_]+)[ \t]*:(?<raw>.*)\z') {
			$key = $Matches['key']
			$raw = $Matches['raw']
			$inNppa = ($key -ieq 'Nppa')
			if ($inNppa) {
				if ($raw -notmatch '^[ \t]*(#.*)?\z') { $errors.Add("line ${lineNo}: AntiAddiction.Nppa is not a block mapping") }
				continue
			}
			if ($key -ine 'Enabled') { continue }
			$name = 'Enabled'
		}
		elseif ($inNppa -and $line -cmatch '^    (?<key>[A-Za-z0-9_]+)[ \t]*:(?<raw>.*)\z') {
			$key = $Matches['key']
			$raw = $Matches['raw']
			if ($key -ine 'AppId' -and $key -ine 'BizId') { continue }
			$name = if ($key -ieq 'AppId') { 'AppId' } else { 'BizId' }
		}
		else {
			$errors.Add("line ${lineNo}: unrecognised shape inside AntiAddiction (only two-space indented 'Key: value' lines, and four-space ones under Nppa, are understood)")
			continue
		}
		if ($values.ContainsKey($name)) {
			$errors.Add("line ${lineNo}: AntiAddiction $name appears more than once")
			continue
		}
		$value = $raw.Trim()
		if ($name -ceq 'Enabled') {
			# 只认裸 true / false;带引号是字符串,login 解析 bool 时拒绝启动,这里判不出。
			if ($value -cmatch '^(?<b>true|True|TRUE|false|False|FALSE)(?:[ \t]+#.*)?\z') { $values[$name] = ($Matches['b'] -ieq 'true') }
			else { $errors.Add("line ${lineNo}: AntiAddiction.Enabled is not a bare true / false") }
		}
		elseif ($value -cmatch '^"(?<v>[A-Za-z0-9_.-]*)"(?:[ \t]+#.*)?\z') { $values[$name] = $Matches['v'] }
		else { $errors.Add("line ${lineNo}: AntiAddiction.Nppa.$name is not a double-quoted [A-Za-z0-9_.-] scalar") }
	}
	return [pscustomobject]@{
		Present = $true
		Enabled = [bool]$values['Enabled']
		AppId   = [string]$values['AppId']
		BizId   = [string]$values['BizId']
		Errors  = [string[]]$errors.ToArray()
	}
}

<#
.SYNOPSIS
	login 实名与防沉迷「线上现状 vs 本次参数」的差异。纯函数,返回 { Drifts = string[]; KeepArgs = string }。

.DESCRIPTION
	-Live 是 ConvertFrom-LoginAntiAddictionYaml 的结果,-AppId / -BizId 是本次的 -LoginNppaAppId / -LoginNppaBizId。判据:
	  - Live.Errors 非空:判不出,算一项差异(fail-closed;确认开关放行之后模板按生成器的形状整段重写)。
	  - 线上没开:不算差异(开启是显式的)。
	  - 线上开着、本次没给 AppId:关闭。新 Pod 不再有 secretKey、Secret login-nppa 被删,而运行配置里防沉迷还开着。
	  - 线上开着、本次 AppId 或 BizId 与线上不同(按字节比):换了国家系统的应用。可玩日与三个地址不比:按年补可玩日是常规改动,
	    地址只在接口测试阶段换,两者都不会让 Pod 起不来。
	KeepArgs:有差异且线上读得懂时是 '-LoginNppaAppId <线上值> -LoginNppaBizId <线上值>'(值不是 [A-Za-z0-9_.-] 时写 <see ConfigMap>),否则空串。
	「确认要改」的开关名由调用方拼在结尾。文本里没有密钥:本函数拿不到 secretKey。
#>
function Get-LoginAntiAddictionDrift {
	param(
		[Parameter(Mandatory = $true)]$Live,
		[AllowEmptyString()][string]$AppId = '',
		[AllowEmptyString()][string]$BizId = ''
	)

	$drifts = [System.Collections.Generic.List[string]]::new()
	$liveErrors = @(@(Get-ClientEntryMember -Object $Live -Path 'Errors') | Where-Object { -not [string]::IsNullOrEmpty($_) })
	if (@($liveErrors).Count -gt 0) {
		$drifts.Add("the AntiAddiction section of the live login ConfigMap cannot be read ($(@($liveErrors) -join '; ')), so it is unknown whether this deployment turns anti-addiction off or switches its NPPA app")
		return [pscustomobject]@{ Drifts = [string[]]$drifts.ToArray(); KeepArgs = '' }
	}
	if (-not [bool](Get-ClientEntryMember -Object $Live -Path 'Enabled')) {
		return [pscustomobject]@{ Drifts = [string[]]@(); KeepArgs = '' }
	}
	$liveAppId = [string](Get-ClientEntryMember -Object $Live -Path 'AppId')
	$liveBizId = [string](Get-ClientEntryMember -Object $Live -Path 'BizId')
	if ([string]::IsNullOrEmpty($AppId)) {
		$drifts.Add('anti-addiction is on in the live login ConfigMap and -LoginNppaAppId / -LoginNppaBizId were not given: new login Pods are rendered without the NPPA secretKey and the Secret login-nppa is deleted while the runtime config Secret still enables AntiAddiction, so every Pod the rollout replaces refuses to start (to turn it off, remove AntiAddiction from that Secret without restarting login, then run this deployment with the confirmation so that its rollout replaces login)')
	}
	else {
		if ($AppId -cne $liveAppId) {
			$drifts.Add('AntiAddiction.Nppa.AppId differs from the live one (-LoginNppaAppId changed): the injected secretKey must belong to the app named in the runtime config Secret of login, otherwise every real-name check fails, so update that Secret in the same change')
		}
		if ($BizId -cne $liveBizId) {
			$drifts.Add('AntiAddiction.Nppa.BizId differs from the live one (-LoginNppaBizId changed): login keeps using the BizId in its runtime config Secret until that Secret is updated')
		}
	}
	$shown = @($liveAppId, $liveBizId | ForEach-Object { if ($_ -cmatch '^[A-Za-z0-9_.-]+\z') { $_ } else { '<see ConfigMap>' } })
	$keepArgs = if ($drifts.Count -gt 0) { "-LoginNppaAppId $($shown[0]) -LoginNppaBizId $($shown[1])" } else { '' }
	return [pscustomobject]@{ Drifts = [string[]]$drifts.ToArray(); KeepArgs = $keepArgs }
}

<#
.SYNOPSIS
	读一个 zone namespace 里 login 配置模板的 AntiAddiction 段现状。只读,返回 { ConfigMapPresent; Live }。

.DESCRIPTION
	口径与第 10 节的 Get-LoginPasswordAuthLiveState 相同,读的是同一份 ConfigMap(名字取自 Get-ClientEntryContract):不存在 = Live.Present 为 $false;
	在却没有配置键、或返回不是 JSON:记进 Live.Errors(判不出,调用方 fail-closed)。任何 kubectl 失败都 throw(查不到不等于没开)。
	不支持 DryRun,调用方在 DryRun 下不调用。看的是部署脚本上次渲染的模板,不是 login 实际读的 runtimeConfigSecret,也不读 Secret login-nppa。
#>
function Get-LoginAntiAddictionLiveState {
	param(
		[Parameter(Mandatory = $true)][string]$Namespace,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
		[Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig
	)

	$contract = Get-ClientEntryContract
	$configMap = Invoke-ClientEntryKubectl -KubectlArgs @('get', 'configmap', $contract.LoginConfigMapName, '-n', $Namespace, '--ignore-not-found', '-o', 'json') `
		-KubeContext $KubeContext -KubeConfig $KubeConfig -CaptureOutput
	if ([string]::IsNullOrWhiteSpace($configMap.Stdout)) {
		return [pscustomobject]@{ ConfigMapPresent = $false; Live = (ConvertFrom-LoginAntiAddictionYaml -LoginYaml '') }
	}
	$unreadable = {
		param([string]$Reason)
		[pscustomobject]@{ Present = $true; Enabled = $false; AppId = ''; BizId = ''; Errors = [string[]]@($Reason) }
	}
	$document = $null
	try { $document = $configMap.Stdout | ConvertFrom-Json -ErrorAction Stop }
	catch {
		return [pscustomobject]@{ ConfigMapPresent = $true; Live = (& $unreadable "configmap/$($contract.LoginConfigMapName) did not come back as JSON") }
	}
	$loginYaml = Get-ClientEntryMember -Object $document -Path 'data', $contract.LoginConfigMapKey
	if ($null -eq $loginYaml) {
		return [pscustomobject]@{ ConfigMapPresent = $true; Live = (& $unreadable "configmap/$($contract.LoginConfigMapName) has no data.$($contract.LoginConfigMapKey)") }
	}
	return [pscustomobject]@{ ConfigMapPresent = $true; Live = (ConvertFrom-LoginAntiAddictionYaml -LoginYaml ([string]$loginYaml)) }
}
