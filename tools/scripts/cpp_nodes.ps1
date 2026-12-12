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

.PARAMETER ForceStop
    stop 时不发停机信号,直接强杀(旧行为)。对节点而言等同崩溃:丢掉最后一次存盘之后的进度,
    交接资格留在已不存在的进程实例上。只在模拟崩溃或节点卡死时用。
    默认不加:先向每个节点的控制台投递 Ctrl+C,让节点走自己的停机(scene 逐个玩家退出存盘),超时再强杀。

.PARAMETER StopTimeoutSeconds
    stop 时 Ctrl+C 之后等节点自行退出的秒数,缺省 40,到点强杀。节点收到 Ctrl+C 后最多等 20 秒收尾
    (node.cpp 的 kShutdownCompletionWaitTimeout,其中排空看门狗 kShutdownDrainBudget 15 秒),40 秒留一倍余量。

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

    # Stop all nodes (Ctrl+C first, kill whatever is still running after -StopTimeoutSeconds)
    pwsh -File tools/scripts/cpp_nodes.ps1 -Command stop

    # Kill without the graceful shutdown (simulates a crash)
    pwsh -File tools/scripts/cpp_nodes.ps1 -Command stop -ForceStop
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

    # stop:跳过 Ctrl+C 直接强杀(旧行为)。见 Invoke-Stop 头注释。
    [switch]$ForceStop,

    # stop:Ctrl+C 之后等节点自行退出的秒数,到点强杀。
    [ValidateRange(1, 3600)]
    [int]$StopTimeoutSeconds = 40,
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
# 本次启动前,同一实例上一轮的 stdout / stderr 挪到这里;真有文件要挪时才建目录。目录名的来历见 Get-PreviousRunLogArchiveStamp。
$LogArchiveDir = Join-Path $LogDir ("archive\" + (Get-PreviousRunLogArchiveStamp))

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

# 实例键(gate、gate_2、z1_gate、z1_gate_2)对应的节点可执行文件;认不出的键返回 $null。
function Get-NodeExecutablePath {
    param([Parameter(Mandatory = $true)][string]$InstanceKey)
    $node = Get-NodeNameFromInstanceKey -InstanceKey $InstanceKey
    if (-not $NodeCatalogue.Contains($node)) { return $null }
    return Join-Path $BinDir $NodeCatalogue[$node].Exe
}

# 去掉可选的区前缀(z<N>_)与序号(_<i>)后的节点名,如 z2_gate_3 -> gate。
function Get-NodeNameFromInstanceKey {
    param([Parameter(Mandatory = $true)][string]$InstanceKey)
    $baseName = $InstanceKey
    if ($baseName -match '^z\d+_(?<rest>.+)$') { $baseName = $Matches.rest }
    return ($baseName -split '_')[0]
}

# PID 文件只记 PID。重启之后同一个号可能已经发给了别的程序:认它之前先核对可执行文件就是本仓 bin\ 下这个节点的 exe,
# 否则 start 会把它当成「已在运行」而不起节点,stop 会把别人的进程杀掉(与 start_game.ps1 的 Repair-PidRecords 同一判据)。
# 查不到、已退出、读不到路径或不是这个 exe,都返回 $null。
function Get-TrackedNodeProcess {
    param(
        [Parameter(Mandatory = $true)][int]$ProcessId,
        [AllowEmptyString()][string]$ExecutablePath
    )
    if ([string]::IsNullOrEmpty($ExecutablePath)) { return $null }
    $proc = Get-Process -Id $ProcessId -ErrorAction SilentlyContinue
    if ($null -eq $proc -or $proc.HasExited) { return $null }
    if (-not [string]::Equals([string]$proc.Path, $ExecutablePath, [StringComparison]::OrdinalIgnoreCase)) { return $null }
    return $proc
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

            # Skip if already running: the recorded PID must still be this node's exe (Get-TrackedNodeProcess).
            if ($pids.PSObject.Properties.Name -contains $instanceKey) {
                $existingPid = $pids.$instanceKey
                if (Get-TrackedNodeProcess -ProcessId $existingPid -ExecutablePath $exePath) {
                    Write-Host "[skip]  $instanceKey (PID $existingPid already running)" -ForegroundColor Yellow
                    continue
                }
            }

            $logOut = Join-Path $LogDir "$instanceKey.stdout.log"
            $logErr = Join-Path $LogDir "$instanceKey.stderr.log"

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
                # 重定向会截断同名文件:紧挨着 Start-Process 先把上一轮的挪走(契约见 tests/previous_run_log_archive.tests.ps1)。
                Move-PreviousRunLog -LogFile $logOut, $logErr -ArchiveDir $LogArchiveDir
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
            # 起一个记一个:后面的节点抛错时,已经起来的进程照样在 PID 文件里,stop 停得到,下次 start 也认得出。
            Write-PidFile $pids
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

# 让节点自己停:经 go_services.ps1 -Command signal-only 向它的控制台投递 Ctrl+C(仓库里唯一的控制台信号实现,
# stop-and-report 也用它),返回是否投递出去。依赖每个节点有独立控制台:Invoke-Start 的 Start-Process 带 -WindowStyle Hidden、
# 不加 -NoNewWindow;共用控制台时,Ctrl+C 会送到附着在同一控制台上的全部进程。
function Send-NodeStopSignal {
    param([Parameter(Mandatory = $true)][int]$ProcessId)
    try {
        $null = & (Join-Path $PSScriptRoot 'go_services.ps1') -Command signal-only -SignalProcessId $ProcessId
        return $true
    } catch {
        Write-Warning "console interrupt for PID $ProcessId was not delivered: $($_.Exception.Message)"
        return $false
    }
}

# 等节点进程退出,返回是否已退出。
function Wait-NodeExit {
    param([Parameter(Mandatory = $true)]$Process, [Parameter(Mandatory = $true)][int]$TimeoutMilliseconds)
    return [bool]$Process.WaitForExit([Math]::Max(0, $TimeoutMilliseconds))
}

# 停止本脚本启动的节点。默认优雅停,与 go_services.ps1 的 stop 同一套,分两段:
#   1. 对全部目标投递 Ctrl+C(-ForceStop 时直接强杀);投递不出去的立刻强杀。
#   2. 逐个等退出,截止时间一起算(信号是一起发的);到 -StopTimeoutSeconds 还没退出的强杀。
# 为什么不直接强杀:强杀对节点等同崩溃。scene 收到 Ctrl+C 走 Node::Shutdown():在线玩家逐个退出存盘、等 Redis 确认与
# Kafka 刷完、写断线释放标记,然后退出(cpp/nodes/scene/main.cpp 的 SetBeforeShutdown / SetShutdownDrainComplete,
# 受 15 秒排空看门狗约束)。强杀会丢掉最后一次存盘之后的进度,交接资格也留在已不存在的进程实例上,下次启动只能走
# 「被同号新进程顶替」的接管(docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md §7.9)。
# 存盘直接提交给 go/db,所以 C++ 节点要在 Go 服务之前停,dev_tools.ps1 的 dev-stop 就是这个顺序。
function Invoke-Stop {
    $pids = Read-PidFile
    if (@($pids.PSObject.Properties).Count -eq 0) {
        Write-Host "No tracked nodes to stop." -ForegroundColor Yellow
        return
    }

    $requestedNames = if ($Nodes.Count -gt 0) { Resolve-NodeList -Requested $Nodes } else { $null }

    # 第一段:先对全部目标发信号,再统一等;逐个「发、等」会让总时长变成各节点等待之和。
    $pending = @()
    foreach ($prop in @($pids.PSObject.Properties)) {
        $instanceKey = $prop.Name
        $procId = $prop.Value

        # Filter by node name if specified
        if ($null -ne $requestedNames -and (Get-NodeNameFromInstanceKey -InstanceKey $instanceKey) -notin $requestedNames) { continue }

        # 只动核对过的节点进程:PID 已被别的程序重用时不碰它,记录照样清掉(见 Get-TrackedNodeProcess)。
        $proc = Get-TrackedNodeProcess -ProcessId $procId -ExecutablePath (Get-NodeExecutablePath -InstanceKey $instanceKey)
        if (-not $proc) {
            Write-Host "[gone]  $instanceKey (PID $procId is no longer this node; left untouched)" -ForegroundColor DarkGray
        } elseif ($ForceStop) {
            $proc | Stop-Process -Force -ErrorAction SilentlyContinue
            Write-Host "[kill]  $instanceKey (PID $procId, -ForceStop)" -ForegroundColor Magenta
        } elseif (Send-NodeStopSignal -ProcessId $procId) {
            Write-Host "[signal] $instanceKey (PID $procId): shutting down" -ForegroundColor DarkGray
            $pending += [pscustomobject]@{ Key = $instanceKey; ProcessId = $procId; Process = $proc }
        } else {
            $proc | Stop-Process -Force -ErrorAction SilentlyContinue
            Write-Warning "[kill]  $instanceKey (PID $procId): console interrupt not delivered, killed; progress since its last save may be lost"
        }
        $pids.PSObject.Properties.Remove($instanceKey)
    }

    # 第二段:按同一个截止时间逐个等,从信号全部发完时起算(每发一个要起一个辅助进程,先发的节点只会多等、不会少等)。
    $clock = [System.Diagnostics.Stopwatch]::StartNew()
    foreach ($entry in $pending) {
        $remainingMs = [int]([Math]::Max(0, $StopTimeoutSeconds * 1000 - $clock.ElapsedMilliseconds))
        if (Wait-NodeExit -Process $entry.Process -TimeoutMilliseconds $remainingMs) {
            Write-Host "[stop]  $($entry.Key) (PID $($entry.ProcessId))" -ForegroundColor Magenta
        } else {
            $entry.Process | Stop-Process -Force -ErrorAction SilentlyContinue
            Write-Warning "[kill]  $($entry.Key) (PID $($entry.ProcessId)): still running after $($StopTimeoutSeconds)s, killed; progress since its last save may be lost"
        }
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
        $status = if (Get-TrackedNodeProcess -ProcessId $procId -ExecutablePath (Get-NodeExecutablePath -InstanceKey $instanceKey)) { "RUNNING" } else { "GONE" }
        $color = if ($status -eq "RUNNING") { "Green" } else { "DarkGray" }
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
