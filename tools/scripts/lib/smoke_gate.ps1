#Requires -Version 7.0
<#
.SYNOPSIS
    一键冒烟门禁(tools/scripts/smoke_gate.ps1)的场景清单与判定函数。只定义函数,dot-source 不产生任何动作。
.DESCRIPTION
    设计与取舍:docs/design/smoke-only-defect-gates.md 第 7 节 B。
    拆成库是为了让 tests/smoke_gate.tests.ps1 不起服就能验证:判红规则、白名单、场景清单是否完整。
    面向本机回环环境;不连任何远端,不改任何服务配置。
#>

# ---- 场景清单 ---------------------------------------------------------------

function Get-SmokeGateScenarioConfigs {
    <#
    .SYNOPSIS
        默认起服(start_game.ps1:1 / 2 / 3 三个区,每区 1 gate + 1 scene,全局 1 battle)下前置条件都满足的冒烟配置,
        顺序即执行顺序(先单机器人,后多机器人与跨区)。文件都在 robot/etc 下。
    #>
    return @(
        'attribute_smoke.yaml'
        'pet_smoke.yaml'
        'pet_acquisition_smoke.yaml'
        'equip_smoke.yaml'
        'equip_forge_smoke.yaml'
        'channel_smoke.yaml'
        'heartbeat_idle_smoke.yaml'
        'ordering_smoke.yaml'
        'ranked_tournament_read_smoke.yaml'
        'tactical_puzzle_smoke.yaml'
        'tournament_registration_smoke.yaml'
        'tournament_season_smoke.yaml'
        'tournament_bracket_smoke.yaml'
        'battle_smoke.yaml'
        'battle_smoke_cross_zone.yaml'
        'battle_smoke_lobby.yaml'
        'chat_smoke.yaml'
        'friend_smoke.yaml'
        'sync_smoke.yaml'
        'mail_smoke.yaml'
        'team_smoke.yaml'
        'team_follow_smoke.yaml'
        'team_backfill_smoke.yaml'
        'trade_smoke.yaml'
        'travel_smoke.yaml'
        'rank_smoke.yaml'
        'guild_smoke.yaml'
    )
}

function Get-SmokeGateScenarioTimeoutSeconds {
    <#
    .SYNOPSIS
        单个场景跑多久算卡死(秒),到点门禁杀掉它、判 TIMEOUT。默认 600。
    .DESCRIPTION
        超时只为不让卡死的场景挂住门禁,是最后一道:场景每一步有自己的等待预算(一局战斗是开战 30 秒、变阵 40 秒、终局 120 秒),
        卡在某一步时多半先以 *_FAIL step=… 失败、说清卡在哪;被门禁杀掉时看场景输出里最后一行 PASS step=… 停在哪一步。
        锦标赛两个场景要真打 5 局战斗,整季冒烟还要等一次 60 秒的 BO3 局间换阵,正常 5~8 分钟,给 1200 秒:
        是正常时长的两倍以上,容得下几局打满回合上限、等级落盘慢这类慢而健康的情形。其余场景沿用原来的 600 秒。
    #>
    param([Parameter(Mandatory = $true)][string]$Config)
    switch ($Config) {
        'tournament_season_smoke.yaml' { return 1200 }
        'tournament_bracket_smoke.yaml' { return 1200 }
        default { return 600 }
    }
}

function Get-SmokeGateExcludedScenarioConfigs {
    <#
    .SYNOPSIS
        不进门禁的冒烟配置,每个都写明默认起服缺什么。原因会打印在汇总里,所以用英文。
        新增一个 robot/etc/*_smoke*.yaml 必须进上面的运行清单或这里,否则门禁与契约测试都判红。
    #>
    return [ordered]@{
        'afk_pass_follow_smoke.yaml' = 'needs at least 2 scene nodes in one zone and 3 channel lines on the start map; start_game.ps1 starts 1 scene node per zone'
        'gate_migrate_smoke.yaml'    = 'needs 2 gates in one zone and an operator marking one of them as draining in Redis while the scenario waits'
        'mall_arrival_smoke.yaml'    = 'needs java/mall_game on 127.0.0.1:18120 with its own database and trade.yaml edits; start_game.ps1 does not start it'
        'merchant_smoke.yaml'        = 'needs the scene_manager MysteryMerchant overrides, which must stay commented out in the committed config; without them it ends in MERCHANT_SMOKE_SKIP'
        'pvp_team_smoke.yaml'        = 'three manual phases: prepare, go/match cmd/ratingfixture writing ratings into MySQL, then run'
        'robot_smoke.yaml'           = 'mode stress never exits, so there is no exit code to judge'
    }
}

function Get-SmokeGateUnclassifiedScenarioConfigs {
    <#
    .SYNOPSIS
        robot/etc 下既不在运行清单也不在排除清单里的 *_smoke*.yaml;非空 = 有人加了场景却没决定它进不进门禁。
    #>
    param([Parameter(Mandatory = $true)][string]$RobotEtcDir)
    $known = @(Get-SmokeGateScenarioConfigs) + @((Get-SmokeGateExcludedScenarioConfigs).Keys)
    return @(Get-ChildItem -LiteralPath $RobotEtcDir -Filter '*_smoke*.yaml' -File |
        ForEach-Object { $_.Name } | Where-Object { $_ -notin $known } | Sort-Object)
}

function New-SmokeGateGuildSmokeConfigText {
    <#
    .SYNOPSIS
        从 robot/etc/guild_smoke.yaml 派生一份只换了 activity_accounts 的配置文本。
    .DESCRIPTION
        帮会活动的个人次数按玩家、按游戏日记,解散帮会清不掉(robot/guild_activity_smoke.go 头注释):
        固定账号同一游戏日第二次跑会在 S1 以 same-game-day-rerun 失败。门禁一天要能跑多次,
        所以每次换四个新账号(与 pet-acquisition-smoke 每次用新账号同一做法)。其余字段原样保留。
        找不到恰好一行 activity_accounts 就抛错:悄悄用回固定账号会让门禁变成"每天只有第一次是绿的"。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$BaseText,
        [Parameter(Mandatory = $true)][string]$RunTag
    )
    $pattern = [regex]::new('(?m)^(?<lead>[ \t]*activity_accounts:[ \t]*)\[[^\]\r\n]*\]')
    if ($pattern.Matches($BaseText).Count -ne 1) {
        throw 'guild_smoke.yaml must contain exactly one "activity_accounts: [...]" line; the smoke gate replaces it with fresh accounts.'
    }
    # 前缀必须是 robot_(login 的开发用密码认证只认这个前缀);92 是帮会冒烟的账号段。
    $accounts = (0..3 | ForEach-Object { "robot_92$RunTag$_" }) -join ', '
    return $pattern.Replace($BaseText, { param($m) "$($m.Groups['lead'].Value)[$accounts]" })
}

function Get-SmokeGateScenarioOutcome {
    <#
    .SYNOPSIS
        一次 robot 运行的结论:PASS / FAIL / TIMEOUT / SKIP。只有 PASS 算过。
    .DESCRIPTION
        SKIP(退出码 0 但打印了 *_SMOKE_SKIP)在门禁里按没过算:运行清单里的场景,前置条件都该由默认起服满足,
        跳过说明这个场景这次什么都没验。
    #>
    param(
        [Parameter(Mandatory = $true)][bool]$TimedOut,
        [Parameter(Mandatory = $true)][int]$ExitCode,
        [AllowEmptyString()][AllowNull()][string]$Output
    )
    if ($TimedOut) { return 'TIMEOUT' }
    if ($ExitCode -ne 0) { return 'FAIL' }
    if ($Output -cmatch '_SMOKE_SKIP\b') { return 'SKIP' }
    return 'PASS'
}

function Get-SmokeGateScenarioFailureLine {
    <#
    .SYNOPSIS
        robot 输出里第一条 *_FAIL / *_SKIP 标记行(各场景约定打印 step= 与 reason=),供汇总直接给出首错;没有则返回空串。
    #>
    param([AllowEmptyString()][AllowNull()][string]$Output)
    if ([string]::IsNullOrEmpty($Output)) { return '' }
    foreach ($line in ($Output -split "\r?\n")) {
        if ($line -cmatch '[A-Z][A-Z_]*_(?:FAIL|SKIP)\b') { return $line.Trim() }
    }
    return ''
}

# ---- 子进程 -----------------------------------------------------------------

function Read-SmokeGateSharedText {
    <#
    .SYNOPSIS
        读一份可能还被别的进程开着写的文本文件(起服脚本拉起的后台服务会继承它的输出句柄)。文件不在返回空串。
    #>
    param([Parameter(Mandatory = $true)][string]$Path)
    if (-not (Test-Path -LiteralPath $Path)) { return '' }
    $stream = [IO.FileStream]::new($Path, [IO.FileMode]::Open, [IO.FileAccess]::Read, ([IO.FileShare]::ReadWrite -bor [IO.FileShare]::Delete))
    $reader = [IO.StreamReader]::new($stream, [Text.Encoding]::UTF8)
    try { return $reader.ReadToEnd() } finally { $reader.Dispose() }
}

function Invoke-SmokeGateProcess {
    <#
    .SYNOPSIS
        跑一个子进程到结束或超时,输出落到两个文件。返回 @{ TimedOut; ExitCode; Output }(Output = 标准输出 + 标准错误)。
    .DESCRIPTION
        与 start_game.ps1 的 Invoke-Program 同一做法:输出重定向到文件而不是管道 —— 起服脚本拉起的后台服务会继承管道,
        读管道会永远等不到结束。超时只杀这一个进程,不杀它拉起的服务。
        只在 Windows 上用(-WindowStyle 是 Windows 专有的参数);契约测试在 Linux 的 CI 上不调本函数。
    #>
    param(
        [Parameter(Mandatory = $true)][string]$File,
        [string[]]$Arguments = @(),
        [Parameter(Mandatory = $true)][string]$WorkingDirectory,
        [Parameter(Mandatory = $true)][int]$TimeoutSeconds,
        [Parameter(Mandatory = $true)][string]$StdoutPath,
        [Parameter(Mandatory = $true)][string]$StderrPath
    )
    # 起不了进程或读不了输出必须报错,不能返回一份半截的结果(原因同 Find-SmokeGateLogRedLines)。
    $ErrorActionPreference = 'Stop'
    $quoted = foreach ($argument in $Arguments) {
        $escaped = [regex]::Replace($argument, '(\\*)"', '$1$1\"')
        $escaped = [regex]::Replace($escaped, '(\\+)$', '$1$1')
        '"' + $escaped + '"'
    }
    $startArguments = @{
        FilePath = $File; WorkingDirectory = $WorkingDirectory; WindowStyle = 'Hidden'; PassThru = $true
        RedirectStandardOutput = $StdoutPath; RedirectStandardError = $StderrPath
    }
    if (@($quoted).Count -gt 0) { $startArguments.ArgumentList = ($quoted -join ' ') }
    $process = Start-Process @startArguments
    try {
        $timedOut = -not $process.WaitForExit($TimeoutSeconds * 1000)
        if ($timedOut) {
            $process.Kill()
            $process.WaitForExit(5000) | Out-Null
        }
        $exitCode = if ($timedOut) { -1 } else { [int]$process.ExitCode }
        $output = (Read-SmokeGateSharedText -Path $StdoutPath) + "`n" + (Read-SmokeGateSharedText -Path $StderrPath)
        return @{ TimedOut = $timedOut; ExitCode = $exitCode; Output = $output }
    } finally {
        $process.Dispose()
    }
}

# ---- 起服结果 ---------------------------------------------------------------

function Get-SmokeGateSkippedServices {
    <#
    .SYNOPSIS
        从 start_game.ps1 的输出里取被跳过的服务名(收尾那行 "Started WITHOUT: a, b (...)")。
    .DESCRIPTION
        可选服务缺 exe 或建表失败时 start_game.ps1 仍然退出 0(它的既有取舍,见设计文档第 8 节),判红放在门禁里。
        那一行在却解析不出名字时返回 'unknown':格式漂移不能被当成"没有服务被跳过"。
    #>
    param([AllowNull()][AllowEmptyCollection()][AllowEmptyString()][string[]]$LauncherOutput)
    $names = [System.Collections.Generic.List[string]]::new()
    foreach ($line in @($LauncherOutput)) {
        if ($line -notmatch 'Started WITHOUT') { continue }
        $parsed = @()
        if ($line -match 'Started WITHOUT:\s*(?<names>[^(]*)') {
            $parsed = @($Matches.names -split ',' | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne '' })
        }
        if ($parsed.Count -eq 0) { $parsed = @('unknown') }
        foreach ($name in $parsed) { if (-not $names.Contains($name)) { $names.Add($name) } }
    }
    return $names.ToArray()
}

# ---- 进程 -------------------------------------------------------------------

function Get-SmokeGateTrackedInstances {
    <#
    .SYNOPSIS
        读 run/pids 下的三份 PID 记录,返回本次起服的进程清单(含各自的日志路径)。
    .DESCRIPTION
        日志只按这里列出的实例取:run/logs 顶层会留着别的拓扑的旧日志(比如上次三区起服留下的 z2_gate.*),
        按目录扫会把它们算进本次。archive/ 下是更早几次启动的日志,同样不看。
        Java 网关只验活、不扫日志:它的判红模式归 Java 版自己的门禁(设计文档第 7 节 B)。
    #>
    param([Parameter(Mandatory = $true)][string]$RepoRoot)
    # 读不了 PID 记录必须报错,不能返回一份缺了实例的清单(原因同 Find-SmokeGateLogRedLines)。
    $ErrorActionPreference = 'Stop'
    $root = [IO.Path]::GetFullPath($RepoRoot)
    $instances = [System.Collections.Generic.List[object]]::new()

    $cppPidPath = Join-Path $root 'run/pids/cpp_nodes.pid.json'
    if (Test-Path -LiteralPath $cppPidPath) {
        $records = Get-Content -LiteralPath $cppPidPath -Raw | ConvertFrom-Json
        foreach ($property in $records.PSObject.Properties) {
            # 与 cpp_nodes.ps1 的 Invoke-Stop 同一条规则:z2_gate_3 -> gate。
            $nodeName = (($property.Name -replace '^z\d+_', '') -split '_')[0]
            $instances.Add([pscustomobject]@{
                Key = $property.Name; LogKind = 'cpp'; ProcessId = [int]$property.Value
                ExpectedPaths = @([IO.Path]::GetFullPath((Join-Path $root "bin/$nodeName.exe"))); ExpectedProcessName = ''
                LogPaths = @((Join-Path $root "run/logs/cpp_nodes/$($property.Name).stdout.log"), (Join-Path $root "run/logs/cpp_nodes/$($property.Name).stderr.log"))
            })
        }
    }

    $goPidPath = Join-Path $root 'run/pids/go_services.pid.json'
    if (Test-Path -LiteralPath $goPidPath) {
        $records = Get-Content -LiteralPath $goPidPath -Raw | ConvertFrom-Json
        foreach ($property in $records.PSObject.Properties) {
            $entry = $property.Value
            # 旧格式的记录只有一个 PID;服务名按实例名去掉区前缀推出。
            $isObject = $entry -is [System.Management.Automation.PSCustomObject]
            $service = if ($isObject -and $entry.Service) { [string]$entry.Service } else { $property.Name -replace '^z\d+_', '' }
            $processId = if ($isObject) { [int]$entry.Pid } else { [int]$entry }
            # 与 start_game.ps1 核对 Go 服务身份用的两条路径相同。
            $instances.Add([pscustomobject]@{
                Key = $property.Name; LogKind = 'go'; ProcessId = $processId
                ExpectedPaths = @(
                    [IO.Path]::GetFullPath((Join-Path $root "bin/go_services/$service.exe")),
                    [IO.Path]::GetFullPath((Join-Path $root "go/$service/$service.exe")))
                ExpectedProcessName = ''
                LogPaths = @((Join-Path $root "run/logs/go_services/$($property.Name).stdout.log"), (Join-Path $root "run/logs/go_services/$($property.Name).stderr.log"))
            })
        }
    }

    $gatewayPidPath = Join-Path $root 'run/pids/gateway_node.pid'
    if (Test-Path -LiteralPath $gatewayPidPath) {
        $gatewayPid = 0
        if ([int]::TryParse((Get-Content -LiteralPath $gatewayPidPath -Raw).Trim(), [ref]$gatewayPid) -and $gatewayPid -gt 0) {
            $instances.Add([pscustomobject]@{
                Key = 'gateway_node'; LogKind = ''; ProcessId = $gatewayPid
                ExpectedPaths = @(); ExpectedProcessName = 'java'; LogPaths = @()
            })
        }
    }
    return $instances.ToArray()
}

function Test-SmokeGateInstanceAlive {
    <#
    .SYNOPSIS
        记录的 PID 还在,而且还是那个程序(PID 会被系统复用,只看 PID 存活会把别的进程当成它)。
    #>
    param([Parameter(Mandatory = $true)]$Instance)
    $process = Get-Process -Id $Instance.ProcessId -ErrorAction SilentlyContinue
    if (-not $process -or $process.HasExited) { return $false }
    if (@($Instance.ExpectedPaths).Count -gt 0) { return ($process.Path -in $Instance.ExpectedPaths) }
    return ($process.ProcessName -eq $Instance.ExpectedProcessName)
}

# ---- 日志判红 ---------------------------------------------------------------

function Get-SmokeGateLogRedRules {
    <#
    .SYNOPSIS
        日志判红规则。每条只对一类日志生效(cpp = gate / scene / battle,go = Go 服务),正则区分大小写,逐行匹配。
    .DESCRIPTION
        没有"出现 error 级别就判红"这一条:2026-12-10 一次健康的本机启动里,Go 服务有七类 error 级别的行
        (写成 error 的告警、Kafka 消费组等待下一代的 EOF 重试等),C++ 的 Connector::handleError 不带对端地址、
        分不清连的是谁。那样的规则只能配一份很宽的忽略表,等于没有规则(设计文档第 7 节 B「否决的方案」)。
        同理 C++ 侧没有"拒连"规则:C++ 日志里的 OTLP 导出失败是 WARN 级别的
        "[Tracing] OTLP span export to http://127.0.0.1:4318/... failed",不命中下面任何一条,不需要白名单。
    #>
    return @(
        [pscustomobject]@{ Id = 'cpp-check-failed'; LogKind = 'cpp'; Pattern = 'Check failed'
            Reason = 'protobuf / abseil CHECK aborted the node (2026-12-10 incident A1: has-bits mismatch at CreateBattle)' }
        [pscustomobject]@{ Id = 'cpp-absl-fatal-log'; LogKind = 'cpp'; Pattern = '^F\d{4} \d{2}:\d{2}:\d{2}\.\d+\s+\d+ \S+:\d+\] '
            Reason = 'abseil FATAL-severity log line; the process aborts right after printing it' }
        [pscustomobject]@{ Id = 'cpp-fatal-signal-dump'; LogKind = 'cpp'; Pattern = '=== FATAL SIGNAL'
            Reason = 'crash dump written by the fatal-signal handler (SIGSEGV / SIGABRT / SIGFPE / SIGILL)' }
        [pscustomobject]@{ Id = 'cpp-muduo-fatal'; LogKind = 'cpp'; Pattern = '\d{8} \d{2}:\d{2}:\d{2}\.\d+\s+\d+\s+FATAL\s'
            Reason = 'muduo LOG_FATAL / LOG_SYSFATAL; the process aborts after flushing the log' }
        [pscustomobject]@{ Id = 'cpp-assertion-failed'; LogKind = 'cpp'; Pattern = 'Assertion failed'
            Reason = 'C runtime assert fired' }
        [pscustomobject]@{ Id = 'cpp-unhandled-exception'; LogKind = 'cpp'; Pattern = 'Unhandled exception|terminate called'
            Reason = 'uncaught C++ exception terminated the process' }
        # 只认 ERROR 级别:go/db 按连接寿命换连接之后,下一笔存盘第一次没发出去是常态,记 WARN,不命中(设计文档第 7 节 B)。
        [pscustomobject]@{ Id = 'cpp-player-store-save-retry'; LogKind = 'cpp'; Pattern = '\d{8} \d{2}:\d{2}:\d{2}\.\d+\s+\d+\s+ERROR\s.*\(metric=player_store_save_retry\)'
            Reason = 'a player save has no definite result: sent but got no reply within the deadline, answered with a retryable rejection (NO_OWNER and the like), or not sendable for 13 attempts in a row (no READY go/db for about 48s)' }
        [pscustomobject]@{ Id = 'go-panic'; LogKind = 'go'; Pattern = 'panic'
            Reason = 'Go panic: either the crash output or a panic recovered by an RPC interceptor' }
        [pscustomobject]@{ Id = 'go-fatal-error'; LogKind = 'go'; Pattern = 'fatal error: '
            Reason = 'Go runtime fatal error (concurrent map writes, deadlock, out of memory); recover cannot catch it' }
        [pscustomobject]@{ Id = 'go-mysql-1792'; LogKind = 'go'; Pattern = '\bError 1792\b'
            Reason = 'MySQL 1792: a write ran inside a READ ONLY transaction (2026-12-10 incident B3: GetRankedProfile)' }
        [pscustomobject]@{ Id = 'go-mysql-1364'; LogKind = 'go'; Pattern = '\bError 1364\b'
            Reason = 'MySQL 1364: a column has no default value, so the writer and the table schema disagree' }
        [pscustomobject]@{ Id = 'go-mysql-1213'; LogKind = 'go'; Pattern = '\bError 1213\b'
            Reason = 'MySQL 1213: deadlock found when trying to get a lock' }
        [pscustomobject]@{ Id = 'go-dependency-refused'; LogKind = 'go'; Pattern = 'actively refused|connection refused'
            Reason = 'a dependency endpoint refused the TCP connection (MySQL / Redis / Kafka / etcd / a peer service is down)' }
        # 只认 error 档:消费组连续入组失败的前 7 次记 info(几个实例同时起停的 RebalanceInProgress、broker 刚起时协调者还在加载位点),
        # 连续第 8 次起记 error 并写 STILL NOT IN THE GROUP(go/shared/kafkautil/group_lag.go 的 logBoundJoinFailure,设计文档第 7 节 B)。
        [pscustomobject]@{ Id = 'go-kafka-group-not-joined'; LogKind = 'go'; Pattern = '\[kafka-bound\] group=\S+: waiting for the next generation failed \(\d+ in a row\); STILL NOT IN THE GROUP'
            Reason = 'a Kafka consumer group failed to join 8 times in a row (about a minute or longer), so it consumes nothing (2026-12-11: kafka-go v0.4.47 sent JoinGroup v1 to a Kafka 4.0.0 broker and three groups never joined for 8 days)' }
    )
}

function Get-SmokeGateLogWhitelist {
    <#
    .SYNOPSIS
        已知无害噪音的白名单。每条绑定一条规则(RuleId),只能放行那条规则命中的行,
        放行不了 panic、MySQL 错误、Check failed 这些。加条目必须写清楚为什么无害。
    #>
    return @(
        [pscustomobject]@{
            Id      = 'otlp-collector-absent'
            RuleId  = 'go-dependency-refused'
            # 必须同时是 OpenTelemetry 错误处理器打的行([otel] error:)和 OTLP gRPC 端点 127.0.0.1:4317。
            Pattern = '\[otel\] error: .*dial tcp 127\.0\.0\.1:4317: '
            Reason  = 'this machine runs no OTLP Collector on 127.0.0.1:4317, so the OpenTelemetry trace exporter of every Go service retries and logs a refused connection every few seconds; traces are dropped, nothing else is affected'
        }
    )
}

function Find-SmokeGateLogRedLines {
    <#
    .SYNOPSIS
        扫一份日志,返回判红的行与被白名单放行的行数。
    .DESCRIPTION
        一行命中多条规则时逐条判定:某条规则的白名单只免掉那一条,别的规则照样判红。
        用共享读方式打开:服务还在跑,日志文件正被它写。
    .OUTPUTS
        @{ RedLines = [{RuleId, Reason, LineNumber, Text}...]; WhitelistedCounts = @{ <白名单 Id> = 行数 } }
    #>
    param(
        [Parameter(Mandatory = $true)][string]$Path,
        [Parameter(Mandatory = $true)][ValidateSet('cpp', 'go')][string]$LogKind
    )
    $options = [Text.RegularExpressions.RegexOptions]::CultureInvariant
    $whitelist = @(Get-SmokeGateLogWhitelist)
    $rules = @(Get-SmokeGateLogRedRules | Where-Object { $_.LogKind -eq $LogKind } | ForEach-Object {
        $rule = $_
        [pscustomobject]@{
            Rule      = $rule
            Regex     = [regex]::new($rule.Pattern, $options)
            Whitelist = @($whitelist | Where-Object { $_.RuleId -eq $rule.Id } | ForEach-Object {
                [pscustomobject]@{ Id = $_.Id; Regex = [regex]::new($_.Pattern, $options) } })
        }
    })
    # 绝大多数行什么都不命中:先用一条合并的正则筛掉它们。
    $anyRule = [regex]::new((($rules | ForEach-Object { "(?:$($_.Rule.Pattern))" }) -join '|'), $options)

    $redLines = [System.Collections.Generic.List[object]]::new()
    $whitelistedCounts = @{}
    $reader = $null
    try {
        $stream = [IO.FileStream]::new($Path, [IO.FileMode]::Open, [IO.FileAccess]::Read, ([IO.FileShare]::ReadWrite -bor [IO.FileShare]::Delete))
        $reader = [IO.StreamReader]::new($stream, [Text.Encoding]::UTF8)
        $lineNumber = 0
        while ($null -ne ($line = $reader.ReadLine())) {
            $lineNumber++
            if (-not $anyRule.IsMatch($line)) { continue }
            foreach ($item in $rules) {
                if (-not $item.Regex.IsMatch($line)) { continue }
                $noise = $item.Whitelist | Where-Object { $_.Regex.IsMatch($line) } | Select-Object -First 1
                if ($noise) {
                    $whitelistedCounts[$noise.Id] = 1 + [int]$whitelistedCounts[$noise.Id]
                    continue
                }
                $redLines.Add([pscustomobject]@{
                    RuleId = $item.Rule.Id; Reason = $item.Rule.Reason; LineNumber = $lineNumber
                    Text = if ($line.Length -gt 300) { $line.Substring(0, 300) + '...' } else { $line }
                })
            }
        }
    } catch {
        # 读不了日志必须让调用方停下,不能返回"零红"。不接住的话,调用方没设 ErrorActionPreference 时打不开文件只是
        # 一条非终止错误,函数接着往下走并返回一份空结果(2026-12-11 F: 盘掉线时手工扫日志就得到过假的 "0 red")。
        throw "cannot read log file ${Path}: $($_.Exception.Message)"
    } finally {
        if ($reader) { $reader.Dispose() }
    }
    return @{ RedLines = $redLines.ToArray(); WhitelistedCounts = $whitelistedCounts }
}
