#Requires -Version 7.0
<#
.SYNOPSIS
    一键冒烟门禁:确认程序是现在的源码编的 → 起服 → 确认没有服务被跳过或退出 → 依次跑全部机器人冒烟场景
    → 扫本次各进程日志(判红的行、反复变慢的接口)→ 退出码 0 = 全过。
.DESCRIPTION
    设计、判红条件、白名单与没覆盖的接口:docs/design/smoke-only-defect-gates.md 第 7 节 B。
    用法(仓库根目录,不带参数):
        pwsh -NoProfile -File tools/scripts/smoke_gate.ps1
    只面向本机回环环境。起服复用 start_game.ps1(默认 1 / 2 / 3 三个区),已在运行的进程会被它原样复用。
    改过代码之后要先跑 build_and_start_game.ps1(它会先停服再编译),再跑本脚本;忘了的话本脚本在起服之前就停下,
    并指出哪份源码比程序新。
    日志判红看的是各进程自启动以来的整份日志:复用了早先启动的进程时,早先留下的 panic 之类同样判红。
    输出目录:run/logs/smoke-gate/<时间戳>/(起服输出、robot 编译输出、每个场景的输出、summary.txt)。

    刻意不提供"只跑某几个场景"或"跳过起服"的参数:跑了一部分的绿容易被读成全过(设计文档第 7 节 B「否决的方案」)。
    单个场景照旧在 robot/ 下直接跑 .\robot.exe -c etc/<场景>.yaml。
#>
[CmdletBinding()]
param()
$ErrorActionPreference = 'Stop'

$repoRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../..'))
. (Join-Path $PSScriptRoot 'lib/smoke_gate.ps1')
. (Join-Path $PSScriptRoot 'lib/mail_admin_dev_token.ps1')

# 超时只为不让一个卡死的子进程把门禁挂住,都取得很宽:
# 起服含 Docker 基础设施与建表;robot 首次编译在限两路并行时要几分钟。
# 单个场景的超时按场景取(Get-SmokeGateScenarioTimeoutSeconds:默认 600 秒,锦标赛两个长场景 1200 秒)。
$startTimeoutSeconds = 1800
$robotBuildTimeoutSeconds = 1200

$robotDir = Join-Path $repoRoot 'robot'
$robotExe = Join-Path $robotDir 'robot.exe'
$gateDir = [IO.Path]::GetFullPath((Join-Path $repoRoot "run/logs/smoke-gate/$(Get-Date -Format 'yyyyMMdd-HHmmss-fff')"))
New-Item -ItemType Directory -Path $gateDir -Force | Out-Null

$redReasons = [System.Collections.Generic.List[string]]::new()
$scenarioResults = [System.Collections.Generic.List[object]]::new()
$trackedInstances = @()
$exitedInstanceKeys = [System.Collections.Generic.List[string]]::new()
$startSummary = 'not started'
$logSummary = 'not scanned'

function Write-GateStep([string]$Message) {
    Write-Host "`n[$(Get-Date -Format HH:mm:ss)] $Message" -ForegroundColor Cyan
}

# 记下新发现的已退出进程(每个只记一次)。
function Update-ExitedInstances([string]$Moment) {
    foreach ($instance in $trackedInstances) {
        if ($exitedInstanceKeys.Contains($instance.Key) -or (Test-SmokeGateInstanceAlive -Instance $instance)) { continue }
        $exitedInstanceKeys.Add($instance.Key)
        $redReasons.Add("process exited: $($instance.Key) (PID $($instance.ProcessId)) $Moment")
        Write-Host "  process exited: $($instance.Key) (PID $($instance.ProcessId)) $Moment" -ForegroundColor Red
    }
}

try {
    # ---- 0. 场景清单是否完整;程序是不是现在的源码编的 ----
    $unclassified = @(Get-SmokeGateUnclassifiedScenarioConfigs -RobotEtcDir (Join-Path $robotDir 'etc'))
    foreach ($config in $unclassified) {
        $redReasons.Add("robot/etc/$config is in neither the run list nor the excluded list of tools/scripts/lib/smoke_gate.ps1")
    }
    # 程序比源码旧就不往下跑:二十多分钟跑出来的是上一版的结论。
    $staleBinaries = @(Get-SmokeGateStaleBinaries -RepoRoot $repoRoot)
    if ($staleBinaries.Count -gt 0) {
        throw "server binaries do not match the current source, run tools/scripts/build_and_start_game.ps1 first ($($staleBinaries -join '; '))"
    }

    # ---- 1. 起服:复用 start_game.ps1,不重写启动逻辑 ----
    Write-GateStep "1/4 Start servers with start_game.ps1 (output: $gateDir\start_game.stdout.log)"
    $start = Invoke-SmokeGateProcess -File (Get-Process -Id $PID).Path `
        -Arguments @('-NoLogo', '-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', (Join-Path $PSScriptRoot 'start_game.ps1')) `
        -WorkingDirectory $repoRoot -TimeoutSeconds $startTimeoutSeconds `
        -StdoutPath (Join-Path $gateDir 'start_game.stdout.log') -StderrPath (Join-Path $gateDir 'start_game.stderr.log')
    $startLines = @($start.Output -split "\r?\n")
    $startLines | Where-Object { $_.Trim() -ne '' } | Select-Object -Last 15 | ForEach-Object { Write-Host "  | $_" }
    $serversUp = $false
    if ($start.TimedOut) {
        $startSummary = "start_game.ps1 timed out after $startTimeoutSeconds s"
        $redReasons.Add($startSummary)
    } elseif ($start.ExitCode -ne 0) {
        $startSummary = "start_game.ps1 exited with code $($start.ExitCode)"
        $redReasons.Add("$startSummary (see $gateDir\start_game.stdout.log)")
    } else {
        $serversUp = $true
        # 可选服务缺 exe 或建表失败时 start_game.ps1 照样退出 0,只在收尾打一行红字;判红在这里。
        $skippedServices = @(Get-SmokeGateSkippedServices -LauncherOutput $startLines)
        foreach ($service in $skippedServices) {
            $redReasons.Add("service skipped at startup: $service (missing exe or failed schema step)")
        }
        $startSummary = "start_game.ps1 exit 0; skipped services: $(if ($skippedServices.Count) { $skippedServices -join ', ' } else { 'none' })"
    }

    if ($serversUp) {
        # ---- 2. 本次起服的进程清单;之后每跑完一个场景核对一次是否还活着 ----
        Write-GateStep '2/4 Check tracked processes'
        $trackedInstances = @(Get-SmokeGateTrackedInstances -RepoRoot $repoRoot)
        foreach ($kind in @('cpp', 'go', '')) {
            if (@($trackedInstances | Where-Object { $_.LogKind -eq $kind }).Count -eq 0) {
                $label = switch ($kind) { 'cpp' { 'C++ node' } 'go' { 'Go service' } default { 'Java gateway' } }
                $redReasons.Add("no $label is recorded under run/pids after startup")
            }
        }
        Update-ExitedInstances 'right after startup'
        Write-Host "  $($trackedInstances.Count) processes tracked, $($exitedInstanceKeys.Count) exited"

        # ---- 3. 编译 robot,依次跑全部场景 ----
        Write-GateStep '3/4 Build robot and run smoke scenarios'
        $goCommand = Get-Command go -ErrorAction SilentlyContinue
        $robotReady = $false
        if (-not $goCommand) {
            $redReasons.Add('go toolchain not found on PATH; robot.exe cannot be built, no scenario was run')
        } else {
            # 低核数机器:与 go_services.ps1 的构建同一条限制;调用方自己设了就不动。
            $savedGoMaxProcs = $env:GOMAXPROCS
            $savedGoFlags = $env:GOFLAGS
            if ([string]::IsNullOrWhiteSpace($env:GOMAXPROCS) -and "$env:GOFLAGS" -notmatch '(^|\s)-p[=\s]') {
                $env:GOMAXPROCS = '2'
                $env:GOFLAGS = "$env:GOFLAGS -p=2".Trim()
            }
            try {
                $build = Invoke-SmokeGateProcess -File $goCommand.Source -Arguments @('build', '-o', 'robot.exe', '.') `
                    -WorkingDirectory $robotDir -TimeoutSeconds $robotBuildTimeoutSeconds `
                    -StdoutPath (Join-Path $gateDir 'robot_build.stdout.log') -StderrPath (Join-Path $gateDir 'robot_build.stderr.log')
            } finally {
                $env:GOMAXPROCS = $savedGoMaxProcs
                $env:GOFLAGS = $savedGoFlags
            }
            if ($build.TimedOut -or $build.ExitCode -ne 0) {
                $redReasons.Add("robot build failed (see $gateDir\robot_build.stderr.log); no scenario was run")
                @($build.Output -split "\r?\n") | Where-Object { $_.Trim() -ne '' } | Select-Object -First 20 | ForEach-Object { Write-Host "  | $_" }
            } else {
                $robotReady = $true
            }
        }

        $scenarioConfigs = @(Get-SmokeGateScenarioConfigs)
        $scenarioIndex = 0
        foreach ($config in $scenarioConfigs) {
            $scenarioIndex++
            $name = [IO.Path]::GetFileNameWithoutExtension($config)
            $result = [pscustomobject]@{ Name = $name; Outcome = 'NOT_RUN'; Seconds = 0; Detail = '' }
            $scenarioResults.Add($result)
            if (-not $robotReady) { $result.Detail = 'robot.exe was not built'; continue }
            # 有进程已经退出:后面的场景结果没有意义,不再跑(都记 NOT_RUN,同样判红)。
            if ($exitedInstanceKeys.Count -gt 0) { $result.Detail = "a tracked process had exited: $($exitedInstanceKeys -join ', ')"; continue }
            if (-not (Test-Path -LiteralPath (Join-Path $robotDir "etc/$config"))) {
                $result.Outcome = 'FAIL'
                $result.Detail = "robot/etc/$config not found"
                Write-Host ("  [{0}/{1}] {2,-34} FAIL  {3}" -f $scenarioIndex, $scenarioConfigs.Count, $name, $result.Detail) -ForegroundColor Red
                continue
            }

            # robot 从 robot/ 目录跑(配置里的 table_dir 是相对路径)。
            $configArgument = "etc/$config"
            if ($config -eq 'guild_smoke.yaml') {
                # 捐献和活动的个人次数按游戏日记:每次换新账号,同一天才能跑多次(见 New-SmokeGateGuildSmokeConfigText)。
                # 标记用秒级时间戳就够(一次门禁要跑几分钟),账号名也比毫秒级短三位。
                $configArgument = Join-Path $gateDir 'guild_smoke.yaml'
                $derivedText = New-SmokeGateGuildSmokeConfigText -BaseText (Get-Content -LiteralPath (Join-Path $robotDir "etc/$config") -Raw) `
                    -RunTag ([DateTimeOffset]::UtcNow.ToUnixTimeSeconds())
                Set-Content -LiteralPath $configArgument -Value $derivedText -Encoding UTF8 -NoNewline
            }
            # mail-smoke 要带 MailAdmin 令牌。只在跑它的这一小段放进环境:令牌只该给 mail 与 robot,
            # 不能在起服之前就留在本进程里被各服务继承(lib/mail_admin_dev_token.ps1 头注释)。值不回显。
            $needsMailToken = $config -eq 'mail_smoke.yaml'
            $savedMailToken = if ($needsMailToken) { Backup-MailAdminDevToken }
            $scenarioTimeoutSeconds = Get-SmokeGateScenarioTimeoutSeconds -Config $config
            $stopwatch = [Diagnostics.Stopwatch]::StartNew()
            try {
                if ($needsMailToken) { Initialize-MailAdminDevToken -RepoRoot $repoRoot | Out-Null }
                $run = Invoke-SmokeGateProcess -File $robotExe -Arguments @('-c', $configArgument) `
                    -WorkingDirectory $robotDir -TimeoutSeconds $scenarioTimeoutSeconds `
                    -StdoutPath (Join-Path $gateDir "robot.$name.stdout.log") -StderrPath (Join-Path $gateDir "robot.$name.stderr.log")
            } finally {
                # 只还原自己动过的:跑别的场景时不碰调用方环境里的这个变量。
                if ($needsMailToken) { Restore-MailAdminDevToken $savedMailToken }
            }
            $result.Seconds = [int]$stopwatch.Elapsed.TotalSeconds
            $result.Outcome = Get-SmokeGateScenarioOutcome -TimedOut $run.TimedOut -ExitCode $run.ExitCode -Output $run.Output
            if ($result.Outcome -ne 'PASS') {
                $result.Detail = Get-SmokeGateScenarioFailureLine -Output $run.Output
                if ($result.Outcome -eq 'TIMEOUT') { $result.Detail = "killed after $scenarioTimeoutSeconds s. $($result.Detail)".Trim() }
                if (-not $result.Detail) { $result.Detail = "exit code $($run.ExitCode), no *_FAIL line; see $gateDir\robot.$name.stderr.log" }
            }
            $color = if ($result.Outcome -eq 'PASS') { 'Green' } else { 'Red' }
            Write-Host ("  [{0}/{1}] {2,-34} {3,-7} {4,4}s  {5}" -f $scenarioIndex, $scenarioConfigs.Count, $name, $result.Outcome, $result.Seconds, $result.Detail) -ForegroundColor $color
            Update-ExitedInstances "during or right after scenario $name"
        }
        foreach ($result in $scenarioResults) {
            if ($result.Outcome -ne 'PASS') { $redReasons.Add("scenario $($result.Name): $($result.Outcome) $($result.Detail)".Trim()) }
        }

        # ---- 4. 扫本次各进程的日志 ----
        Write-GateStep '4/4 Scan process logs'
        $scannedFiles = 0
        $redLineTotal = 0
        $whitelistedTotals = @{}
        $slowRpcTotals = @{}
        foreach ($instance in $trackedInstances) {
            foreach ($logPath in $instance.LogPaths) {
                if (-not (Test-Path -LiteralPath $logPath)) {
                    $redReasons.Add("log file missing, cannot judge $($instance.Key): $logPath")
                    continue
                }
                $scannedFiles++
                $scan = Find-SmokeGateLogRedLines -Path $logPath -LogKind $instance.LogKind
                foreach ($entry in $scan.WhitelistedCounts.GetEnumerator()) {
                    $whitelistedTotals[$entry.Key] = [int]$whitelistedTotals[$entry.Key] + $entry.Value
                }
                foreach ($entry in $scan.SlowRpcCounts.GetEnumerator()) {
                    $slowRpcTotals[$entry.Key] = [int]$slowRpcTotals[$entry.Key] + $entry.Value
                }
                # 同一条规则(兜底规则按错误种类)在同一份日志里只进一次汇总(带行数与第一处),全部命中行看日志本身。
                foreach ($group in @($scan.RedLines | Group-Object RuleId, Kind)) {
                    $first = $group.Group[0]
                    $redLineTotal += $group.Count
                    $redReasons.Add("log $([IO.Path]::GetFileName($logPath)): $($group.Count) line(s) match $($first.RuleId) ($($first.Reason)); first at line $($first.LineNumber): $($first.Text)")
                }
            }
        }
        foreach ($slowRpc in @(Get-SmokeGateRepeatedlySlowRpcs -Counts $slowRpcTotals)) {
            $redReasons.Add("slow RPC: $($slowRpc.Method) took 500 ms or more $($slowRpc.Count) times; see the rpc_slow lines of that service")
        }
        $whitelistedText = if ($whitelistedTotals.Count) { ($whitelistedTotals.GetEnumerator() | Sort-Object Key | ForEach-Object { "$($_.Key)=$($_.Value)" }) -join ', ' } else { 'none' }
        $logSummary = "$scannedFiles files scanned, $redLineTotal red line(s); whitelisted noise lines: $whitelistedText"
        Write-Host "  $logSummary"
    }
} catch {
    # 门禁自己出错也是红:没跑完的检查不能当成过了。
    $redReasons.Add("smoke gate aborted: $($_.Exception.Message) (at $($_.InvocationInfo.ScriptName):$($_.InvocationInfo.ScriptLineNumber))")
}

# ---- 汇总:结论放在输出的最后 ----
$summary = [System.Collections.Generic.List[string]]::new()
$summary.Add('==================== Smoke gate summary ====================')
$summary.Add("Servers:   $startSummary")
$summary.Add("Processes: $($trackedInstances.Count) tracked, $($exitedInstanceKeys.Count) exited$(if ($exitedInstanceKeys.Count) { ': ' + ($exitedInstanceKeys -join ', ') })")
$passed = @($scenarioResults | Where-Object { $_.Outcome -eq 'PASS' }).Count
$summary.Add("Scenarios: $passed of $(@(Get-SmokeGateScenarioConfigs).Count) passed")
foreach ($result in $scenarioResults) {
    $summary.Add(("  {0,-7} {1,-34} {2,4}s  {3}" -f $result.Outcome, $result.Name, $result.Seconds, $result.Detail).TrimEnd())
}
$summary.Add('Excluded scenarios (never run by this gate):')
foreach ($entry in (Get-SmokeGateExcludedScenarioConfigs).GetEnumerator()) {
    $summary.Add("  $([IO.Path]::GetFileNameWithoutExtension($entry.Key)): $($entry.Value)")
}
$summary.Add("Logs:      $logSummary")
$summary.Add("Details:   $gateDir")
if ($redReasons.Count -gt 0) {
    $summary.Add("Red ($($redReasons.Count)):")
    foreach ($reason in $redReasons) { $summary.Add("  - $reason") }
    $summary.Add("SMOKE_GATE_FAIL reasons=$($redReasons.Count)")
} else {
    $summary.Add('SMOKE_GATE_OK')
}
Set-Content -LiteralPath (Join-Path $gateDir 'summary.txt') -Value $summary -Encoding UTF8
Write-Host ''
foreach ($line in $summary) {
    $color = if ($line -match '^SMOKE_GATE_OK') { 'Green' } elseif ($line -match '^SMOKE_GATE_FAIL|^Red |^  - ') { 'Red' } else { 'Gray' }
    Write-Host $line -ForegroundColor $color
}
exit $(if ($redReasons.Count -gt 0) { 1 } else { 0 })
