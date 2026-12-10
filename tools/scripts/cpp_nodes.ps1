<#
.SYNOPSIS
    C++ node launcher for local Windows development.

.DESCRIPTION
    Starts, stops, or queries C++ game-server nodes (gate, scene) from the bin/ directory.
    Each node runs as a separate background process with PID tracking and per-node logging.

.PARAMETER Command
    start   – launch selected nodes (default: all)
    stop    – stop running nodes launched by this script
    status  – show which nodes are currently running
    list    – print the available node catalogue

.PARAMETER Nodes
    Comma-separated node names to start (e.g. "gate,scene").
    Defaults to all nodes.

.PARAMETER GateCount
    Number of gate.exe instances to launch (default: 1).

.PARAMETER SceneCount
    Number of scene.exe instances to launch (default: 1).

.PARAMETER BattleCount
    Number of battle.exe instances to launch (default: 1).
    battle 是全局池(不分 zone),多 zone 压测整个集群起一份即可;
    dev_tools.ps1 的 dev-start-zones 只在第一个 zone 传非零值。

.PARAMETER NodeIp
    Address these nodes advertise into etcd (NODE_IP). Defaults to this
    machine's detected physical-NIC IPv4, so no configuration is needed for
    either same-box or off-box clients. Accepts an explicit address, or
    'loopback' / 'engine' to opt out of detection. See the parameter block.

.EXAMPLE
    # Start all nodes with default counts
    pwsh -File tools/scripts/cpp_nodes.ps1 -Command start

    # Start 2 gates and 4 scenes
    pwsh -File tools/scripts/cpp_nodes.ps1 -Command start -GateCount 2 -SceneCount 4

    # Start only scene nodes
    pwsh -File tools/scripts/cpp_nodes.ps1 -Command start -Nodes scene

    # Pin the advertised address instead of detecting it
    pwsh -File tools/scripts/cpp_nodes.ps1 -Command start -NodeIp 192.168.2.28

    # Strictly single-box stack; never goes stale when the network changes
    pwsh -File tools/scripts/cpp_nodes.ps1 -Command start -NodeIp loopback

    # Check what's running
    pwsh -File tools/scripts/cpp_nodes.ps1 -Command status

    # Stop all nodes
    pwsh -File tools/scripts/cpp_nodes.ps1 -Command stop
#>
param(
    [Parameter(Mandatory = $true)]
    [ValidateSet("start", "stop", "stop-and-report", "status", "list")]
    [string]$Command,

    [string[]]$Nodes = @(),

    [int]$GateCount  = 1,
    [int]$SceneCount = 1,
    [int]$BattleCount = 1,

    # Local multi-zone launch. When > 0:
    #   * Instance keys are prefixed with 'z<Zone>_' so a second zone can
    #     coexist in the same PID file (e.g. z1_gate_1, z2_gate_1).
    #   * Each child process inherits ZONE_ID=<Zone>, which the C++ engine
    #     honours via libs/engine/config/config.cpp readGameConfig() override.
    # Zone=0 (default) keeps legacy single-zone behaviour.
    [int]$Zone = 0,

    # Address these nodes publish into etcd for other nodes and clients to dial,
    # passed to the child process as NODE_IP (see Node::ResolveNodeIp).
    #
    # This is the *advertise* address, not the bind address: nodes always listen
    # on 0.0.0.0 (override with BIND_IP). The two are separate on purpose, the
    # same way etcd splits --listen-client-urls from --advertise-client-urls and
    # Kafka splits listeners from advertised.listeners. Publishing an address
    # that is local-but-wrong is the classic failure mode here — every process
    # reports healthy and nothing can connect.
    #
    #   (empty)    default — detect this machine's physical-NIC IPv4, falling
    #              back to 127.0.0.1. Requires no configuration from anyone and
    #              works whether the client runs on this box or another device.
    #   auto       same detection, but ignore any inherited NODE_IP
    #   <ip>       advertise exactly this address
    #   loopback   force 127.0.0.1 — most robust for a strictly single-box stack,
    #              since it never goes stale when the network changes
    #   engine     leave NODE_IP unset and let the C++ side pick
    #              (libs/engine/core/network/process_info.cpp localip())
    #
    # Detection asks Windows for physical adapters instead of matching names, so
    # Hyper-V / WSL / Docker 'vEthernet' switches, VMware, VirtualBox and VPN
    # tunnels are all excluded — see Find-PhysicalNicIPv4 for why that matters.
    # Deliberately not a hard-coded LAN address: that would be wrong on every
    # other machine. An already-exported NODE_IP beats detection but loses to an
    # explicit -NodeIp.
    [string]$NodeIp = "",
    [string]$MaintenancePlanPath = "",
    [string]$StopReportPath = "",
    [switch]$PrepareOnly,

    # 本机压测抓 C++ 指标用(docs/stress/stress-gap-items-verification-20261111.md §4):> 0 时给每个实例设一个独立的
    # MMORPG_METRICS_PORT,规则在 lib/cpp_metrics_ports.ps1(基准 + 1000 × zone + 节点偏移 + 序号,建议基准 19400);
    # stress_snap.ps1 -CppMetricsBasePort 传同一个基准就能按 PID 文件抓到全部实例。0 = 不设(沿用继承来的环境变量)。
    # 没给参数时读环境变量 MMORPG_METRICS_BASE_PORT,这样经 dev_tools.ps1 -Command cpp-node-start / dev-start 起节点也能用。
    [int]$MetricsBasePort = 0
)

$ErrorActionPreference = "Stop"

if ($MetricsBasePort -le 0 -and -not [string]::IsNullOrWhiteSpace($env:MMORPG_METRICS_BASE_PORT)) {
    $MetricsBasePort = [int]$env:MMORPG_METRICS_BASE_PORT
}

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot  = Resolve-Path (Join-Path $ScriptDir "..\..")
$BinDir    = Join-Path $RepoRoot "bin"
# Runtime artifacts (logs, pid files) live under run/, kept separate from
# build outputs and the C++ runtime working dir in bin/.
# See docs/ops/log-management.md.
$RunDir    = Join-Path $RepoRoot "run"
$PidFile   = Join-Path $RunDir   "pids\cpp_nodes.pid.json"
$LogDir    = Join-Path $RunDir   "logs\cpp_nodes"
# 本次启动前,同一实例上一轮的 stdout / stderr 挪到这里(lib/previous_run_log_archive.ps1);真有文件要挪时才建目录。
$LogArchiveDir = Join-Path $LogDir ("archive\" + (Get-Date -Format 'yyyyMMdd-HHmmss-fff'))
# Legacy fallback for pid file written under bin/ before the run/ split.
$LegacyPidFile = Join-Path $RepoRoot "bin\cpp_nodes.pid.json"

# 资产通道(docs/design/guild-phase2/04-asset-channel.md §4.32)的本机开发密钥来源。
# scene 用 MMORPG_ASSET_OP_SECRET_<CALLER> 验签,guild / trade 用同名变量签名,值必须一致,
# 否则每一次资产 RPC 都回 27008(AssetAuthFailed)。密钥值不写进仓库,见该文件的说明。
. (Join-Path $ScriptDir "lib\assetop_dev_secret.ps1")
. (Join-Path $ScriptDir "lib\account_directory_dev_secret.ps1")
# 邮件生产者签名:scene 以 battle 身份把两包都放不下的战斗掉落寄进邮箱(docs/design/battle-overflow-mail.md),
# 与 go_services.ps1 起的 mail 取同一把(run/secrets/producer-dev.env)。
. (Join-Path $ScriptDir "lib\producer_dev_secret.ps1")
. (Join-Path $ScriptDir "lib\match_dev_secret.ps1")
. (Join-Path $ScriptDir "lib\gate_identity_environment.ps1")
. (Join-Path $ScriptDir "lib\cpp_metrics_ports.ps1")
. (Join-Path $ScriptDir "lib\previous_run_log_archive.ps1")

# ── Node catalogue ───────────────────────────────────────────────
$NodeCatalogue = [ordered]@{
    gate   = @{ Exe = "gate.exe";   Desc = "Gate Node (client TCP bridge + Kafka routing)" }
    scene  = @{ Exe = "scene.exe";  Desc = "Scene Node (gameplay + ECS systems)" }
    battle = @{ Exe = "battle.exe"; Desc = "Battle Node (turn-based battle rooms, gRPC, global pool)" }
}

# ── Helpers ──────────────────────────────────────────────────────
. (Join-Path $PSScriptRoot "maintenance_drain.ps1")

function Resolve-NodeList {
    param([string[]]$Requested)
    if ($Requested.Count -eq 0) {
        return @($NodeCatalogue.Keys)
    }
    foreach ($n in $Requested) {
        if (-not $NodeCatalogue.Contains($n)) {
            throw "Unknown node '$n'. Run with -Command list to see available nodes."
        }
    }
    return $Requested
}

function Get-InstanceCount {
    param([string]$NodeName)
    switch ($NodeName) {
        "gate"   { return $GateCount }
        "scene"  { return $SceneCount }
        "battle" { return $BattleCount }
        default  { return 1 }
    }
}

function Find-PhysicalNicIPv4 {
    # Pick this machine's real LAN IPv4 by asking Windows which adapters are
    # physical, rather than by pattern-matching adapter names.
    #
    # Get-NetAdapter -Physical is what makes this reliable: it excludes Hyper-V /
    # WSL / Docker Desktop 'vEthernet' switches, VMware and VirtualBox adapters,
    # VPN tunnels, and loopback in one shot. Those are exactly the addresses that
    # make naive detection pick a wrong-but-local IP -- gethostbyname(hostname)
    # returns them in an order set by interface metric, and probing the routing
    # table follows the default route straight into an active VPN tunnel.
    #
    # Remaining filters: link-local (169.254.x, adapter up but unconfigured) and
    # PrefixOrigin WellKnown are not usable addresses. When a box has several
    # physical NICs up (laptop docked over Ethernet with WiFi still on), the
    # lowest InterfaceMetric is the one Windows itself prefers.
    #
    # Returns $null when nothing qualifies or the cmdlets are unavailable (non-
    # Windows pwsh); the caller falls back to loopback.
    try {
        $physicalIndexes = @(
            Get-NetAdapter -Physical -ErrorAction Stop |
                Where-Object { $_.Status -eq 'Up' } |
                Select-Object -ExpandProperty InterfaceIndex
        )
        if ($physicalIndexes.Count -eq 0) { return $null }

        $candidates = @(
            Get-NetIPAddress -AddressFamily IPv4 -ErrorAction Stop |
                Where-Object {
                    $_.InterfaceIndex -in $physicalIndexes -and
                    $_.PrefixOrigin -in 'Dhcp', 'Manual' -and
                    $_.IPAddress -ne '127.0.0.1' -and
                    $_.IPAddress -notlike '169.254.*' -and
                    -not $_.SkipAsSource
                }
        )
        if ($candidates.Count -eq 0) { return $null }

        $best = $candidates |
            Sort-Object { (Get-NetIPInterface -InterfaceIndex $_.InterfaceIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue).InterfaceMetric } |
            Select-Object -First 1

        if ($candidates.Count -gt 1) {
            $others = ($candidates | Where-Object { $_.IPAddress -ne $best.IPAddress } | ForEach-Object { "$($_.IPAddress) ($($_.InterfaceAlias))" }) -join ', '
            Write-Host "[addr]  multiple physical NICs up; chose lowest-metric one, ignoring: $others" -ForegroundColor DarkGray
        }
        return $best
    } catch {
        return $null
    }
}

function Resolve-AdvertiseIp {
    # Precedence: explicit -NodeIp > already-exported NODE_IP > detected LAN IP
    # > loopback. Returns $null only for 'engine', meaning "leave NODE_IP unset
    # and let the C++ side decide".
    #
    # Detecting a LAN address rather than defaulting to loopback is what keeps
    # this zero-configuration for the off-box case too: a client running on a
    # phone or a second PC can reach the gate without anyone passing a flag.
    # It is safe to guess here because nodes bind 0.0.0.0 -- if detection picks
    # some other local address, same-box traffic still connects; only an off-box
    # client would notice, and that is the case where you would pass -NodeIp
    # explicitly anyway.
    switch ($NodeIp) {
        "engine"   { return $null }
        "loopback" { return "127.0.0.1" }
    }
    if (-not [string]::IsNullOrWhiteSpace($NodeIp) -and $NodeIp -ne "auto") {
        return $NodeIp.Trim()
    }
    if ($NodeIp -ne "auto" -and -not [string]::IsNullOrWhiteSpace($env:NODE_IP)) {
        return $env:NODE_IP.Trim()
    }

    $detected = Find-PhysicalNicIPv4
    if ($null -ne $detected) {
        Write-Host "[addr]  detected LAN address on '$($detected.InterfaceAlias)'" -ForegroundColor DarkGray
        return $detected.IPAddress
    }

    Write-Host "[addr]  no usable physical NIC found; falling back to loopback (off-box clients will not connect)" -ForegroundColor Yellow
    return "127.0.0.1"
}

function Wait-ForStartupBanner {
    param(
        [string]$LogFile,
        [string]$InstanceKey,
        [int]$TimeoutSeconds = 30
    )
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        try {
            if (Test-Path $LogFile) {
                $content = Get-Content $LogFile -Raw -ErrorAction SilentlyContinue
                if ($content -and ($content -match "STARTED SUCCESSFULLY")) {
                    # Extract lines between the first and last ===== separator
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
    Write-Host "        [timeout] $InstanceKey did not report startup within ${TimeoutSeconds}s - check logs" -ForegroundColor Yellow
}

function Read-PidFile {
    if (Test-Path $PidFile) {
        return Get-Content $PidFile -Raw | ConvertFrom-Json
    }
    if (Test-Path $LegacyPidFile) {
        return Get-Content $LegacyPidFile -Raw | ConvertFrom-Json
    }
    return [pscustomobject]@{}
}

function Write-PidFile {
    param($Map)
    $dir = Split-Path -Parent $PidFile
    if (-not (Test-Path $dir)) { New-Item -ItemType Directory -Path $dir -Force | Out-Null }
    $Map | ConvertTo-Json | Set-Content $PidFile -Encoding UTF8
}

# ── Commands ─────────────────────────────────────────────────────
function Invoke-Start {
    $preparePlan=$null
    if($PrepareOnly){
        if(-not [IO.Path]::IsPathRooted($MaintenancePlanPath)){throw 'prepare-only必须显式固定维护计划'}
        $preparePlan=Read-MaintenanceJson -Path $MaintenancePlanPath
        $release=Invoke-MaintenancePublicationVerification -Plan $preparePlan -Prestart
        $fence=Join-Path (Get-PublicationFenceRoot -RepoRoot $RepoRoot) ($preparePlan.operationId+'.closed.json')
        if(-not [IO.File]::Exists($fence)){throw 'prepare-only缺本run永久launcher围栏'}
        Assert-PublicationStartAllowed -RepoRoot $RepoRoot -PrepareRunId $release.runId -PrepareRuntime $release
    }else{
        if(-not [string]::IsNullOrEmpty([Environment]::GetEnvironmentVariable('MMORPG_MAINTENANCE_PREPARE_ONLY','Process'))){throw 'prepare-only须显式参数与同run SQL资格，不接受仅环境旁路'}
        Assert-PublicationStartAllowed -RepoRoot $RepoRoot
    }
    $names = Resolve-NodeList -Requested $Nodes
    # 维护控制目录属于单个真实 boot；多节点不能继承同一目录争用动作与收据。
    $control=if($PrepareOnly){Assert-MaintenanceControlDirectory -Plan $preparePlan}else{[Environment]::GetEnvironmentVariable('MMORPG_MAINTENANCE_CONTROL_DIR','Process')}
    if($PrepareOnly){foreach($name in @('boot-identity.nodeinfo.json','active.runtime.json','prepared.source.json','open-source.request','source.open.ack.json')){if([IO.File]::Exists((Join-Path $control $name))){throw 'prepare-only必须使用当前新boot私有目录，不消费旧boot原件'}}}
    if(-not [string]::IsNullOrWhiteSpace($control)){
        $total=0;foreach($selected in $names){$total+=Get-InstanceCount -NodeName $selected}
        if($total -ne 1){throw '维护模式每次只可启动一个具名节点，控制目录不得跨boot共用'}
        if(-not [IO.Path]::IsPathRooted($control) -or -not [IO.Directory]::Exists($control) -or ((Get-Item -LiteralPath $control).Attributes -band [IO.FileAttributes]::ReparsePoint)){throw '维护控制目录必须是既有绝对私有目录'}
        $helper=[Environment]::GetEnvironmentVariable('MMORPG_SQL_PRIVATE_FILE_HELPER','Process')
        $helperSha=[Environment]::GetEnvironmentVariable('MMORPG_SQL_PRIVATE_FILE_HELPER_SHA256','Process')
        if([string]::IsNullOrWhiteSpace($helper) -or -not [IO.Path]::IsPathRooted($helper) -or -not [IO.File]::Exists($helper) -or $helperSha -cnotmatch '^[A-Fa-f0-9]{64}$' -or ((Get-Item -LiteralPath $helper).Attributes -band [IO.FileAttributes]::ReparsePoint) -or (Get-MaintenanceSha256 $helper) -cne $helperSha.ToLowerInvariant()){throw '维护私有文件助手必须为绝对路径和固定SHA的已资格工件'}
        # 三项环境只由当前启动命令继承；Node 再用固定助手强验目录ACL，并独占消费实际UUID marker。
    }
    $pids  = Read-PidFile
    $launchedInstances = @()

    # Resolved once so every instance in this batch advertises the same address.
    $advertiseIp = Resolve-AdvertiseIp
    if ($null -eq $advertiseIp) {
        Write-Host "[addr]  NODE_IP unset - nodes will detect their own address" -ForegroundColor DarkGray
    } else {
        Write-Host "[addr]  advertising NODE_IP=$advertiseIp (listen stays 0.0.0.0)" -ForegroundColor DarkGray
    }

    if (-not (Test-Path $LogDir)) { New-Item -ItemType Directory -Path $LogDir -Force | Out-Null }

    # muduo AsyncLogging fopen("a") does NOT create intermediate directories on
    # Windows; a missing folder triggers assert(fp_) in FileUtil::AppendFile and
    # aborts gate.exe / scene.exe before any log line reaches disk. Node uses
    # cwd-relative "logs/cpp_nodes/<short>" as the rolled-log basename, so make
    # sure that folder exists under the working directory (bin\) before launch.
    $MuduoLogDir = Join-Path $BinDir "logs\cpp_nodes"
    if (-not (Test-Path $MuduoLogDir)) { New-Item -ItemType Directory -Path $MuduoLogDir -Force | Out-Null }

    foreach ($name in $names) {
        $info = $NodeCatalogue[$name]
        $exePath = Join-Path $BinDir $info.Exe

        if (-not (Test-Path $exePath)) {
            Write-Warning "Skipping '$name': $exePath not found. Build the solution first (msbuild game.sln)."
            continue
        }

        $count = Get-InstanceCount -NodeName $name
        $zonePrefix = if ($Zone -gt 0) { "z${Zone}_" } else { "" }

        for ($i = 1; $i -le $count; $i++) {
            $bareKey = if ($count -eq 1) { $name } else { "${name}_${i}" }
            $instanceKey = "${zonePrefix}${bareKey}"

            # Skip if already running
            if ($pids.PSObject.Properties.Name -contains $instanceKey) {
                $existingPid = $pids.$instanceKey
                try {
                    $proc = Get-Process -Id $existingPid -ErrorAction Stop
                    if (-not $proc.HasExited) {
                        Write-Host "[skip]  $instanceKey (PID $existingPid already running)" -ForegroundColor Yellow
                        continue
                    }
                } catch {
                    # process gone; will restart
                }
            }

            $logOut = Join-Path $LogDir "$instanceKey.stdout.log"
            $logErr = Join-Path $LogDir "$instanceKey.stderr.log"
            # 下面 Start-Process 的重定向会截断同名文件,先把上一轮的挪走。
            Move-PreviousRunLog -LogFile $logOut, $logErr -ArchiveDir $LogArchiveDir

            Write-Host "[start] $instanceKey  ($($info.Desc))" -ForegroundColor Cyan

            # ZONE_ID and NODE_IP are read by the C++ engine at startup and
            # override the YAML ZoneId / detected address respectively. Temporarily
            # mutate the parent shell env so the child process inherits them;
            # Start-Process has no native per-process env override on Windows
            # PowerShell. Both are restored in the finally block, including the
            # "was not set before" case.
            # Prometheus 出口端口(-MetricsBasePort):先算端口再改任何环境变量,键认不出或端口越界直接报错,不留半改的环境。
            $metricsPort = if ($MetricsBasePort -gt 0) { Get-CppMetricsPort -BasePort $MetricsBasePort -Key $instanceKey } else { 0 }
            $prevMetricsPortEnv = $env:MMORPG_METRICS_PORT
            $prevZoneEnv   = $env:ZONE_ID
            $prevNodeIpEnv = $env:NODE_IP
            if ($Zone -gt 0) { $env:ZONE_ID = "$Zone" }
            if ($null -ne $advertiseIp) { $env:NODE_IP = $advertiseIp }
            # P0-a：GM 客户端指令（GmAddCurrency / GmSetPlayerLevel / GmGrantPet 等六条）
            # 的开关是各节点自己的运行模式，默认（未设置）= prod = 关闭。本机联调与 robot
            # 的 attribute / pet / currency-crash 冒烟都依赖这些指令，所以这里兜底成 dev。
            # 只在“没设”时兜底：显式 `$env:GATE_RUN_MODE='prod'` 再拉一次，是收口验收的做法。
            # 部署链（k8s_deploy.ps1）从不注入这两个变量，生产恒关闭。见 cpp/nodes/gate/SECURITY.md §3。
            $prevGateRunMode  = $env:GATE_RUN_MODE
            $prevSceneRunMode = $env:SCENE_RUN_MODE
            if ([string]::IsNullOrWhiteSpace($env:GATE_RUN_MODE))  { $env:GATE_RUN_MODE = 'dev' }
            if ([string]::IsNullOrWhiteSpace($env:SCENE_RUN_MODE)) { $env:SCENE_RUN_MODE = 'dev' }
            # 资产通道签名密钥（规格 §4.32 / §4.41 第 30 项）。scene 读
            # MMORPG_ASSET_OP_SECRET_GUILD / _TRADE 验签，两把都缺时帮会 / 聚宝斋的每一次资产
            # RPC 都被判 27008(AssetAuthFailed)——本机冒烟会整片变红且无线索。
            # 与上面两个运行模式同一条纪律：**只在没设时兜底**，值只在本机生成一次并复用
            # （run/secrets/assetop-dev.env，已被 .gitignore 覆盖），绝不落仓库；finally 里还原。
            # 这是**仅限本机 dev 的约定**：预发 / 生产的密钥必须由部署侧注入
            # （k8s_deploy.ps1 的 Resolve-InjectedSecret -MinLength 32，§4.43 第 29 项），
            # 部署链从不调用这里。
            # **只对 scene 注入**：验签发生在 scene，gate / battle 不读这两个变量。
            # 按最小权限给（AGENTS §11.3）：多注入一个进程就多一处密钥可能被打印、被 dump 的地方。
            $prevAssetOpSecrets = $null
            $injectAssetOpSecrets = ($name -eq 'scene')
            $previousAccountDirectorySecrets = $null
            $previousProducerSecrets = $null
            $previousAuthorityEnvironment=$null
            # 全球匹配：探测与终局证明由 battle 签、match 验，两端要同一把；机房号决定 match 能不能把局放到这个节点。
            # 值取自 run/secrets/match-dev.env，只在没设时兜底、不回显、finally 里还原；部署链（k8s_deploy.ps1）从不调用这里。
            $previousMatchDevSecrets = $null
            $previousGateIdentityEnvironment = $null
            try {
                if ($metricsPort -gt 0) { $env:MMORPG_METRICS_PORT = "$metricsPort" }
                if ($name -eq 'gate') {
                    $previousGateIdentityEnvironment = Enter-LocalGateIdentityEnvironment -RepoRoot $RepoRoot -AllowDevelopmentDefault ($env:GATE_RUN_MODE -in @('dev','test')) -IncludeSigningKey
                }
                if ($name -eq 'scene') {
                    $previousAccountDirectorySecrets = Backup-AccountDirectoryDevSecrets -Service 'scene'
                    Initialize-AccountDirectoryDevSecrets -RepoRoot $RepoRoot -Service 'scene'
                    $previousProducerSecrets = Backup-ProducerDevSecrets -Service 'scene'
                    Initialize-ProducerDevSecrets -RepoRoot $RepoRoot -Service 'scene'
                }
                if ($injectAssetOpSecrets) {
                    # Backup 必须在 try **之内**：Initialize 抛错时环境变量可能已经被改了一半，
                    # 放在 try 外面就进不了下面的 finally，那一半改动会留在父 shell 里。
                    $prevAssetOpSecrets = Backup-AssetOpDevSecrets
                    Initialize-AssetOpDevSecrets -RepoRoot $RepoRoot | Out-Null
                }
                if ($name -eq 'battle') {
                    $previousMatchDevSecrets = Backup-MatchDevSecrets -Service 'battle'
                    Initialize-MatchDevSecrets -RepoRoot $RepoRoot -Service 'battle'
                }
                $childAuthorityEnvironment=@{MMORPG_MAINTENANCE_CONTROL_DIR=$control;MMORPG_MAINTENANCE_PREPARE_ONLY=$(if($PrepareOnly){'1'}else{$null})}
                $previousAuthorityEnvironment=Enter-SqlWriterBootEnvironment -Environment $childAuthorityEnvironment
                $proc = Start-Process -FilePath $exePath `
                    -WorkingDirectory $BinDir `
                    -RedirectStandardOutput $logOut `
                    -RedirectStandardError  $logErr `
                    -PassThru `
                    -WindowStyle Hidden
            } finally {
                if ($null -eq $prevMetricsPortEnv) { Remove-Item Env:MMORPG_METRICS_PORT -ErrorAction SilentlyContinue }
                else { $env:MMORPG_METRICS_PORT = $prevMetricsPortEnv }
                if ($null -eq $prevZoneEnv) { Remove-Item Env:ZONE_ID -ErrorAction SilentlyContinue }
                else { $env:ZONE_ID = $prevZoneEnv }
                if ($null -eq $prevNodeIpEnv) { Remove-Item Env:NODE_IP -ErrorAction SilentlyContinue }
                else { $env:NODE_IP = $prevNodeIpEnv }
                if ($null -eq $prevGateRunMode) { Remove-Item Env:GATE_RUN_MODE -ErrorAction SilentlyContinue }
                else { $env:GATE_RUN_MODE = $prevGateRunMode }
                if ($null -eq $prevSceneRunMode) { Remove-Item Env:SCENE_RUN_MODE -ErrorAction SilentlyContinue }
                else { $env:SCENE_RUN_MODE = $prevSceneRunMode }
                # 没注入过就没什么可还原的（$prevAssetOpSecrets 仍是 $null）。
                if ($injectAssetOpSecrets) { Restore-AssetOpDevSecrets $prevAssetOpSecrets }
                Restore-AccountDirectoryDevSecrets $previousAccountDirectorySecrets
                Restore-ProducerDevSecrets $previousProducerSecrets
                Restore-MatchDevSecrets $previousMatchDevSecrets
                if ($null -ne $previousGateIdentityEnvironment) { Restore-LocalGateIdentityEnvironment $previousGateIdentityEnvironment }
                Restore-SqlWriterBootEnvironment $previousAuthorityEnvironment
            }

            $pids | Add-Member -NotePropertyName $instanceKey -NotePropertyValue $proc.Id -Force
            Write-Host "        PID $($proc.Id)  logs -> run\logs\cpp_nodes\$instanceKey.*.log" -ForegroundColor DarkGray
            if ($metricsPort -gt 0) { Write-Host "        metrics -> http://127.0.0.1:$metricsPort/metrics" -ForegroundColor DarkGray }
            $launchedInstances += @{ Key = $instanceKey; LogFile = $logOut }

            # Small delay between launches (same pattern as original start_server.bat)
            if ($i -lt $count) {
                Start-Sleep -Milliseconds 500
            }
        }

        # Delay between different node types
        Start-Sleep -Milliseconds 500
    }

    Write-PidFile $pids

    if ($launchedInstances.Count -gt 0) {
        Write-Host "`nWaiting for startup confirmation..." -ForegroundColor DarkGray
        foreach ($inst in $launchedInstances) {
            Wait-ForStartupBanner -LogFile $inst.LogFile -InstanceKey $inst.Key
        }
    }

    if($PrepareOnly){
        $identityFile=Join-Path $control 'boot-identity.nodeinfo.json';$clock=[Diagnostics.Stopwatch]::StartNew()
        while(-not [IO.File]::Exists($identityFile)){if($clock.ElapsedMilliseconds -ge 60000){throw '新boot没有实际身份原件，保持关闭'};Start-Sleep -Milliseconds 50}
        $identity=Read-MaintenanceJson -Path $identityFile
        if([string]::IsNullOrEmpty([string]$identity.nodeUuid) -or [uint32]$identity.nodeId -eq 0){throw '新boot身份尚未实际分配'}
        Write-Host 'prepare-only: new boot identity written; bind the actual UUID to activate the runtime, then wait for the prepared record. This does not mean SOURCE is open.' -ForegroundColor Yellow
    }else{Write-Host "`nAll requested nodes launched. Use -Command status to check." -ForegroundColor Green}
}

function Invoke-Stop {
    $pids = Read-PidFile
    if (@($pids.PSObject.Properties).Count -eq 0) {
        Write-Host "No tracked nodes to stop." -ForegroundColor Yellow
        return
    }

    $requestedNames = if ($Nodes.Count -gt 0) { Resolve-NodeList -Requested $Nodes } else { $null }

    foreach ($prop in @($pids.PSObject.Properties)) {
        $instanceKey = $prop.Name
        $procId = $prop.Value

        # Filter by node name if specified
        if ($null -ne $requestedNames) {
            # Strip optional zone prefix (z<N>_) and instance suffix (_<i>) to
            # recover the catalogue base name (e.g. z2_gate_3 -> gate).
            $baseName = $instanceKey
            if ($baseName -match '^z\d+_(?<rest>.+)$') { $baseName = $Matches.rest }
            $baseName = ($baseName -split '_')[0]
            if ($baseName -notin $requestedNames) { continue }
        }

        try {
            $proc = Get-Process -Id $procId -ErrorAction Stop
            if (-not $proc.HasExited) {
                Stop-Process -Id $procId -Force
                Write-Host "[stop]  $instanceKey (PID $procId)" -ForegroundColor Magenta
            } else {
                Write-Host "[gone]  $instanceKey (PID $procId already exited)" -ForegroundColor DarkGray
            }
        } catch {
            Write-Host "[gone]  $instanceKey (PID $procId not found)" -ForegroundColor DarkGray
        }
        $pids.PSObject.Properties.Remove($instanceKey)
    }

    Write-PidFile $pids
}

function Invoke-Status {
    $pids = Read-PidFile
    if (@($pids.PSObject.Properties).Count -eq 0) {
        Write-Host "No tracked nodes." -ForegroundColor Yellow
        return
    }
    Write-Host ("{0,-18} {1,-8} {2}" -f "NODE", "PID", "STATUS") -ForegroundColor White
    Write-Host ("{0,-18} {1,-8} {2}" -f "----", "---", "------")
    foreach ($prop in $pids.PSObject.Properties) {
        $instanceKey = $prop.Name
        $procId = $prop.Value
        $status = "UNKNOWN"
        try {
            $proc = Get-Process -Id $procId -ErrorAction Stop
            $status = if ($proc.HasExited) { "EXITED" } else { "RUNNING" }
        } catch {
            $status = "GONE"
        }
        $color = switch ($status) { "RUNNING" { "Green" } "EXITED" { "Red" } default { "DarkGray" } }
        Write-Host ("{0,-18} {1,-8} {2}" -f $instanceKey, $procId, $status) -ForegroundColor $color
    }
}

function Invoke-List {
    Write-Host "`nAvailable C++ nodes:`n" -ForegroundColor Cyan
    Write-Host ("{0,-10} {1,-15} {2}" -f "NAME", "EXECUTABLE", "DESCRIPTION") -ForegroundColor White
    Write-Host ("{0,-10} {1,-15} {2}" -f "----", "----------", "-----------")
    foreach ($kv in $NodeCatalogue.GetEnumerator()) {
        Write-Host ("{0,-10} {1,-15} {2}" -f $kv.Key, $kv.Value.Exe, $kv.Value.Desc)
    }
    Write-Host "`nInstance counts (adjustable): -GateCount $GateCount  -SceneCount $SceneCount  -BattleCount $BattleCount" -ForegroundColor DarkGray
    Write-Host ""
}

function Invoke-StopAndReport {
    if ([string]::IsNullOrWhiteSpace($MaintenancePlanPath) -or [string]::IsNullOrWhiteSpace($StopReportPath)) { throw '严格停止必须有固定计划及永久输出' }
    $signalScript=Join-Path $PSScriptRoot 'go_services.ps1'
    Invoke-LocalStopAndCollect -PlanFile $MaintenancePlanPath -ReportFile $StopReportPath -Family cpp -RepoRoot $RepoRoot -Tracked (Read-PidFile) -Signal {
        param($processId)
        # 复用既有唯一控制台信号实现，不把force-kill/日志当闭合；缺Node正式app原件会HOLD。
        & $signalScript -Command signal-only -SignalProcessId $processId
        return $?
    }
}

# ── Dispatch ─────────────────────────────────────────────────────
switch ($Command) {
    "start"  { Invoke-Start }
    "stop"   { Invoke-Stop }
    "stop-and-report" { Invoke-StopAndReport }
    "status" { Invoke-Status }
    "list"   { Invoke-List }
}
