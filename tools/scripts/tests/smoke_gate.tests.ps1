#requires -Version 7
<#
.SYNOPSIS
    一键冒烟门禁(tools/scripts/smoke_gate.ps1)的契约测试:判红规则、白名单、场景清单、进程清单、子进程退出码。
.DESCRIPTION
    不起服、不连任何服务:样例日志写在独立临时目录里;只读仓库里的 robot/etc、start_game.ps1 与 go/shared/kafkautil/group_lag.go;
    另起几个一闪即过的 pwsh 子进程(退出码、超时、读不了日志时的行为)。样例行取自 2026-12-10 本机日志与事故报告。
    谁跑:Claude 改门禁相关文件之后、Gemini 实跑门禁之前各跑一次;红了先修到绿再实跑门禁。
    CI 也跑(.github/workflows/deploy-config-tests.yml,Linux 上的 pwsh;改到 tools/scripts/**、robot/etc 下的冒烟配置或 group_lag.go 时触发),
    所以这里的写法要两个平台都能跑;「子进程」那一条只在 Windows 跑,原因写在用例旁边。
.EXAMPLE
    pwsh -File tools/scripts/tests/smoke_gate.tests.ps1
#>
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"
. "$PSScriptRoot/../lib/smoke_gate.ps1"

$repoRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../..'))
$robotEtcDir = Join-Path $repoRoot 'robot/etc'
$testRoot = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-smoke-gate-tests-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $testRoot -Force | Out-Null
$esc = [char]27

# 把样例行写成一份日志并扫描,返回 Find-SmokeGateLogRedLines 的结果。
function Invoke-SampleLogScan {
    param([string]$FileName, [string]$LogKind, [string[]]$Lines)
    $path = Join-Path $testRoot $FileName
    Set-Content -LiteralPath $path -Value $Lines -Encoding UTF8
    return Find-SmokeGateLogRedLines -Path $path -LogKind $LogKind
}

$otlpRefusedLine = '{"@timestamp":"2026-12-10T11:44:20.123-05:00","caller":"trace/agent.go:148","content":"[otel] error: traces export: context deadline exceeded: rpc error: code = Unavailable desc = connection error: desc = \"transport: Error while dialing: dial tcp 127.0.0.1:4317: connectex: No connection could be made because the target machine actively refused it.\"","level":"error"}'

try {
    Test-Case 'C++ 日志:Check failed、崩溃转储、FATAL、断言、未捕获异常、ERROR 级别的存盘重试各判一条红' {
        $scan = Invoke-SampleLogScan 'cpp-red.log' 'cpp' @(
            'F1210 13:33:12.418647   41532 generated_message_tctable_lite.cc:228] Check failed: VerifyHasBitConsistency(msg, table) is OK (INTERNAL: Has bits mismatch for Type=BattleActorState Field=41'
            "$esc[0;32;31m20261210 13:33:12.500000 41532 ERROR === FATAL SIGNAL (todo #105) === signal=11 - node.cpp:640"
            '20261211 00:44:36.000001 37140 FATAL bind failed - Socket.cc:55'
            'Assertion failed: index < size, file battle_room.cpp, line 88'
            'terminate called after throwing an instance of std::bad_alloc'
            'F1210 13:40:00.000001   41532 arena.cc:99] out of arena space'
            "$esc[0;32;31m20261211 01:30:00.120000 37140 ERROR [player_store] save of player 8545318271738224235 seq 1840049382028288 has not reached a definite result after 1 attempt(s); keeping the snapshot and retrying (metric=player_store_save_retry) - player_store_client.cpp:553"
        )
        $ruleIds = @($scan.RedLines | ForEach-Object { $_.RuleId })
        foreach ($expected in 'cpp-check-failed', 'cpp-fatal-signal-dump', 'cpp-muduo-fatal', 'cpp-assertion-failed', 'cpp-unhandled-exception', 'cpp-player-store-save-retry') {
            Assert-Equal 1 @($ruleIds | Where-Object { $_ -eq $expected }).Count "规则 $expected 恰好命中一行"
        }
        # 事故那一行同时是 abseil 的 FATAL 行;第六行没有 Check failed,只靠 FATAL 行规则抓住。
        Assert-Equal 2 @($ruleIds | Where-Object { $_ -eq 'cpp-absl-fatal-log' }).Count 'abseil FATAL 行规则命中两行'
        Assert-Equal 1 ($scan.RedLines | Where-Object { $_.RuleId -eq 'cpp-check-failed' }).LineNumber '行号从 1 起'
        Assert-Equal 0 $scan.WhitelistedCounts.Count 'C++ 没有白名单'
    }
    Test-Case 'C++ 日志:健康启动里的行不判红(含崩溃处理器安装提示、OTLP 拒连、go/db 换连接后存盘第一次没发出去)' {
        $scan = Invoke-SampleLogScan 'cpp-healthy.log' 'cpp' @(
            "$esc[0;32;33m20261211 01:01:02.388783 37140 WARN  [player_store] save of player 8545318271738224235 seq 1840048191883264 was not sent (no READY player store node, or the request could not be signed); keeping the snapshot and retrying (metric=player_store_save_retry) - player_store_client.cpp:560"
            "$esc[0;32;32m20261211 00:44:31.120000 37140 INFO  Fatal-signal crash-dump handler installed for SIGSEGV/SIGABRT/SIGFPE/SIGILL (todo #105) - node.cpp:700"
            '20261211 00:44:34.763471 37140 WARN  [Tracing] OTLP span export to http://127.0.0.1:4318/v1/traces failed: connect failed (errno 10061); dropped 12 span(s). Batches are dropped (not retried) until the collector accepts again - otlp_span_exporter.cpp:210'
            '20261211 00:44:35.000000 37140 ERROR Connector::handleError state=1 - Connector.cc:224'
            '20261211 00:44:35.100000 37140 ERROR [idsegment] kind=1 allocate failed: send unavailable (no ready DataService node) - id_segment.cpp:77'
            '%3|1765385074.123|FAIL|rdkafka#consumer-3| [thrd:localhost:9092/bootstrap]: localhost:9092/bootstrap: Connect to ipv6#[::1]:9092 failed: Unknown error (after 2034ms in state CONNECT)'
            '20261211 00:44:36.000000 37140 INFO  rpc summary refused=0 timeout=0 - rpc_stats.cpp:40'
        )
        Assert-Equal 0 @($scan.RedLines).Count '健康启动的样例行一条都不判红'
    }
    Test-Case 'Go 日志:panic、fatal error、MySQL 1792 / 1364 / 1213、依赖拒连、消费组一直入不了组都判红' {
        $scan = Invoke-SampleLogScan 'go-red.log' 'go' @(
            'panic: runtime error: invalid memory address or nil pointer dereference'
            '{"content":"runtime error: index out of range [3] with length 3\n\ngoroutine 88 [running]:\nruntime/debug.Stack()\n\t/go/src/runtime/debug/stack.go:26 +0x5e\nruntime.gopanic({0x1a2b3c0?, 0xc000a1e0f0?})\n\t/go/src/runtime/panic.go:770 +0x132","level":"error"}'
            'fatal error: concurrent map writes'
            '{"@timestamp":"2026-12-10T08:30:51.235-05:00","caller":"logic/rankedlogic.go:56","content":"[ranked] GetRankedProfile failed player=8545318271738224235: Error 1792 (25006): Cannot execute statement in a READ ONLY transaction.","level":"error"}'
            '{"content":"[tournament] GetTournamentOverview failed player=1: Error 1364 (HY000): Field ''rule_version'' doesn''t have a default value","level":"error"}'
            '{"content":"settle failed: Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction","level":"error"}'
            '{"content":"ping mysql: dial tcp 127.0.0.1:3306: connectex: No connection could be made because the target machine actively refused it.","level":"error"}'
            '{"content":"dial redis: dial tcp 127.0.0.1:6379: connect: connection refused","level":"error"}'
            '{"caller":"kafkautil/group_lag.go:1236","content":"[kafka-bound] group=guild-trial: waiting for the next generation failed (8 in a row); STILL NOT IN THE GROUP, nothing is consumed until it joins; retry in about 30s: EOF","level":"error"}'
        )
        $ruleIds = @($scan.RedLines | ForEach-Object { $_.RuleId })
        Assert-Equal 2 @($ruleIds | Where-Object { $_ -eq 'go-panic' }).Count '崩溃输出与被拦截器接住的 panic 都算'
        Assert-Equal 1 @($ruleIds | Where-Object { $_ -eq 'go-fatal-error' }).Count 'Go 运行时 fatal error'
        Assert-Equal 1 @($ruleIds | Where-Object { $_ -eq 'go-mysql-1792' }).Count '事故 B3 那一行'
        Assert-Equal 1 @($ruleIds | Where-Object { $_ -eq 'go-mysql-1364' }).Count 'MySQL 1364'
        Assert-Equal 1 @($ruleIds | Where-Object { $_ -eq 'go-mysql-1213' }).Count 'MySQL 1213'
        Assert-Equal 2 @($ruleIds | Where-Object { $_ -eq 'go-dependency-refused' }).Count 'MySQL 与 Redis 的拒连(Windows 与 Linux 两种文案)'
        Assert-Equal 1 @($ruleIds | Where-Object { $_ -eq 'go-kafka-group-not-joined' }).Count '消费组连续第 8 次入组失败(error 档)'
        Assert-Equal 0 $scan.WhitelistedCounts.Count '这些行没有一条被白名单放行'
    }
    Test-Case '日志原文:go-kafka-group-not-joined 认的那句仍是 group_lag.go 里入组持续失败时打的 error 文案' {
        # 只改了 Go 的措辞,消费组一直入不了组也不会判红;所以按源码里的格式串拼出一行来对规则。
        $source = Get-Content -LiteralPath (Join-Path $repoRoot 'go/shared/kafkautil/group_lag.go') -Raw
        $formats = @([regex]::Matches($source, 'logx\.Errorf\("(\[kafka-bound\] group=%s: waiting for the next generation failed[^"]*)"') | ForEach-Object { $_.Groups[1].Value })
        Assert-Equal 1 $formats.Count 'group_lag.go 里入组失败的 error 档恰好一处'
        $line = '{"content":"' + ($formats[0] -replace '%s', 'guild-trial' -replace '%d', '8' -replace '%v', 'EOF') + '","level":"error"}'
        $scan = Invoke-SampleLogScan 'go-kafka-source.log' 'go' @($line)
        Assert-Equal 'go-kafka-group-not-joined' (@($scan.RedLines | ForEach-Object { $_.RuleId }) -join ',') '按源码格式串拼出的行只命中这一条规则'
    }
    Test-Case 'Go 日志:OTLP 拒连走白名单并计数;健康启动里 error 级别的告警不判红' {
        $scan = Invoke-SampleLogScan 'go-healthy.log' 'go' @(
            $otlpRefusedLine
            $otlpRefusedLine
            # 消费组连续入组失败的前 7 次是 info 档(几个实例同时起停的再均衡),不判红;第 8 次起的 error 档见上一条用例。
            '{"caller":"kafkautil/group_lag.go:1232","content":"[kafka-bound] group=guild-trial: waiting for the next generation failed (3 in a row); consumer keeps running, retry in about 4s: [27] Rebalance In Progress","level":"info"}'
            '{"content":"[contentguard] chat runs with ContentGuard.Optional: true: unchecked text is let through (local development only)","level":"error"}'
            '{"caller":"internal/discovbuilder.go:35","content":"bad resolver state","level":"error"}'
            '{"content":"SECURITY WARNING: development password auth ENABLED for account prefixes [robot_ dev_]","level":"error"}'
            '{"content":"[trade] schemamigrate.Plan warning: extra table (never dropped): role_fence is not in the table list","level":"error"}'
        )
        Assert-Equal 0 @($scan.RedLines).Count '样例行一条都不判红'
        Assert-Equal 2 $scan.WhitelistedCounts['otlp-collector-absent'] '两条 OTLP 拒连计入白名单'
    }
    Test-Case '白名单只放行它绑定的那一条规则、那一个端点' {
        $scan = Invoke-SampleLogScan 'go-whitelist-limits.log' 'go' @(
            # OTLP 拒连那一行里夹了 panic:拒连规则被放行,panic 规则照样判红。
            ($otlpRefusedLine -replace 'traces export', 'traces export after panic')
            # 同一个端点,但不是 OpenTelemetry 错误处理器打的行。
            '{"content":"dial tcp 127.0.0.1:4317: connectex: No connection could be made because the target machine actively refused it.","level":"error"}'
            # OpenTelemetry 打的行,但拒连的是别的端点。
            '{"content":"[otel] error: exporter: dial tcp 127.0.0.1:3306: connectex: No connection could be made because the target machine actively refused it.","level":"error"}'
        )
        $ruleIds = @($scan.RedLines | ForEach-Object { $_.RuleId } | Sort-Object)
        Assert-Equal 'go-dependency-refused,go-dependency-refused,go-panic' ($ruleIds -join ',') '三行各判一条红'
        Assert-Equal 1 $scan.WhitelistedCounts['otlp-collector-absent'] '只有第一行的拒连被放行'
    }
    Test-Case '规则与白名单的自洽:Id 唯一、白名单都绑定存在的规则并写了原因' {
        $rules = @(Get-SmokeGateLogRedRules)
        Assert-Equal $rules.Count @($rules | ForEach-Object { $_.Id } | Sort-Object -Unique).Count '规则 Id 不重复'
        foreach ($rule in $rules) {
            Assert-True ($rule.LogKind -in 'cpp', 'go') "规则 $($rule.Id) 的 LogKind 是 cpp 或 go"
            Assert-True (-not [string]::IsNullOrWhiteSpace($rule.Reason)) "规则 $($rule.Id) 写了原因"
        }
        $whitelist = @(Get-SmokeGateLogWhitelist)
        Assert-True ($whitelist.Count -ge 1) '至少有 OTLP 这一条白名单'
        foreach ($entry in $whitelist) {
            Assert-True ($entry.RuleId -in @($rules | ForEach-Object { $_.Id })) "白名单 $($entry.Id) 绑定的规则存在"
            Assert-True ($entry.Reason.Length -ge 40) "白名单 $($entry.Id) 写明了为什么无害"
            Assert-True ($entry.Pattern -notmatch '^\.\*$|^$') "白名单 $($entry.Id) 不是宽泛的忽略"
        }
    }
    Test-Case '读不了的日志:报错,不返回"零红";调用方没设 ErrorActionPreference 也一样' {
        # 本进程里测不出来(这里是 Stop,Test-Case 还包着 try/catch),所以起一个默认设置、没有 try/catch 的子进程。
        # 由来:2026-12-11 F: 盘掉线时手工扫日志,每个文件都打不开,得到的却是"0 red"。
        $libPath = Join-Path $repoRoot 'tools/scripts/lib/smoke_gate.ps1'
        $missingLog = Join-Path $testRoot 'no-such.stderr.log'
        $probe = ". '$libPath'; `$scan = Find-SmokeGateLogRedLines -Path '$missingLog' -LogKind go; 'RETURNED red=' + @(`$scan.RedLines).Count"
        # 只收标准输出:RETURNED 那一行走的是标准输出,报错怎么排版与本条无关。
        $output = & (Get-Process -Id $PID).Path -NoProfile -NonInteractive -Command $probe 2>$null | Out-String
        Assert-True ($output -notmatch 'RETURNED') '打不开日志时函数没有正常返回'
        Assert-True ($LASTEXITCODE -ne 0) '子进程以非 0 结束'
    }
    Test-Case '进程清单:只认 PID 记录里的实例,顶层残留的旧日志与 archive 不算本次' {
        $fakeRoot = Join-Path $testRoot 'repo'
        New-Item -ItemType Directory -Force -Path (Join-Path $fakeRoot 'run/pids'), (Join-Path $fakeRoot 'run/logs/cpp_nodes/archive/20261209-063300-000'), (Join-Path $fakeRoot 'run/logs/go_services') | Out-Null
        Set-Content -LiteralPath (Join-Path $fakeRoot 'run/pids/cpp_nodes.pid.json') -Value '{ "z1_gate": 41552, "z2_gate_3": 41553, "z1_battle": 6788 }'
        Set-Content -LiteralPath (Join-Path $fakeRoot 'run/pids/go_services.pid.json') -Value '{ "z1_login": { "Pid": 16300, "Port": 53000, "Service": "login" }, "match": 39272 }'
        Set-Content -LiteralPath (Join-Path $fakeRoot 'run/pids/gateway_node.pid') -Value '4242'
        # 上一次三区起服留下的日志、更早的归档:都不该出现在清单里。
        Set-Content -LiteralPath (Join-Path $fakeRoot 'run/logs/cpp_nodes/z3_scene.stderr.log') -Value 'Check failed: stale'
        Set-Content -LiteralPath (Join-Path $fakeRoot 'run/logs/cpp_nodes/archive/20261209-063300-000/z1_gate.stderr.log') -Value 'Check failed: archived'

        $instances = @(Get-SmokeGateTrackedInstances -RepoRoot $fakeRoot)
        Assert-Equal 'gateway_node,match,z1_battle,z1_gate,z1_login,z2_gate_3' ((@($instances | ForEach-Object { $_.Key }) | Sort-Object) -join ',') '恰好是记录里的六个实例'
        $allLogPaths = @($instances | ForEach-Object { $_.LogPaths })
        Assert-Equal 10 $allLogPaths.Count '五个 C++ / Go 实例各两份日志,网关不扫'
        Assert-Equal 0 @($allLogPaths | Where-Object { $_ -match 'archive|z3_scene' }).Count '清单里没有归档与残留日志'

        $gate3 = $instances | Where-Object { $_.Key -eq 'z2_gate_3' }
        Assert-Equal ([IO.Path]::GetFullPath((Join-Path $fakeRoot 'bin/gate.exe'))) $gate3.ExpectedPaths[0] 'z2_gate_3 是 gate.exe'
        Assert-Equal 'cpp' $gate3.LogKind 'C++ 节点按 cpp 规则扫'
        $login = $instances | Where-Object { $_.Key -eq 'z1_login' }
        Assert-Equal 16300 $login.ProcessId '对象格式的记录取 Pid 字段'
        Assert-Match $login.ExpectedPaths[0] 'go_services[\\/]login\.exe$' '按区实例的服务名取记录里的 Service'
        Assert-Match $login.LogPaths[1] 'go_services[\\/]z1_login\.stderr\.log$' '日志按实例名取'
        $match = $instances | Where-Object { $_.Key -eq 'match' }
        Assert-Equal 39272 $match.ProcessId '旧格式的记录只有一个 PID'
        $gateway = $instances | Where-Object { $_.Key -eq 'gateway_node' }
        Assert-Equal 'java' $gateway.ExpectedProcessName '网关按进程名验活'
        Assert-Equal 0 @($gateway.LogPaths).Count '网关不扫日志'
    }
    Test-Case '验活:PID 在且是那个程序才算活着' {
        $self = Get-Process -Id $PID
        Assert-Equal $true (Test-SmokeGateInstanceAlive -Instance ([pscustomobject]@{ ProcessId = $PID; ExpectedPaths = @($self.Path); ExpectedProcessName = '' })) '路径相符'
        Assert-Equal $false (Test-SmokeGateInstanceAlive -Instance ([pscustomobject]@{ ProcessId = $PID; ExpectedPaths = @((Join-Path $testRoot 'gate.exe')); ExpectedProcessName = '' })) 'PID 被别的程序占了不算'
        Assert-Equal $true (Test-SmokeGateInstanceAlive -Instance ([pscustomobject]@{ ProcessId = $PID; ExpectedPaths = @(); ExpectedProcessName = $self.ProcessName })) '按进程名'
        $exited = [Diagnostics.Process]::Start($self.Path, '-NoProfile -Command "exit 0"')
        $exited.WaitForExit()
        Assert-Equal $false (Test-SmokeGateInstanceAlive -Instance ([pscustomobject]@{ ProcessId = $exited.Id; ExpectedPaths = @($self.Path); ExpectedProcessName = '' })) '已退出的进程'
    }
    Test-Case '起服输出:Started WITHOUT 那一行解析出被跳过的服务;格式漂移不当成没跳过' {
        $launcherSource = Get-Content -LiteralPath (Join-Path $repoRoot 'tools/scripts/start_game.ps1') -Raw
        Assert-Match $launcherSource 'Started WITHOUT: \$\(\$skippedServices -join '', ''\) \(' 'start_game.ps1 收尾那行的格式没变(变了要同步改 Get-SmokeGateSkippedServices)'
        $skipped = @(Get-SmokeGateSkippedServices -LauncherOutput @(
            'Server started. Gateway: http://127.0.0.1:8081; open zones: 1,2,3.'
            'Started WITHOUT: chat, trade (missing exe or failed schema step; their requests return service unavailable). See the warnings above and F:\run\logs.'
        ))
        Assert-Equal 'chat,trade' ($skipped -join ',') '两个服务名'
        Assert-Equal 0 @(Get-SmokeGateSkippedServices -LauncherOutput @('Server started. Gateway: http://127.0.0.1:8081; open zones: 1,2,3.')).Count '没有那一行 = 没有被跳过的服务'
        Assert-Equal 0 @(Get-SmokeGateSkippedServices -LauncherOutput @()).Count '空输出'
        Assert-Equal 'unknown' (@(Get-SmokeGateSkippedServices -LauncherOutput @('Started WITHOUT (see above)')) -join ',') '有那一行却解析不出名字'
    }
    Test-Case '场景清单:robot/etc 下每个 *_smoke*.yaml 都已归类,运行清单里的都是会自己退出的冒烟模式' {
        Assert-Equal '' ((Get-SmokeGateUnclassifiedScenarioConfigs -RobotEtcDir $robotEtcDir) -join ',') '没有未归类的冒烟配置(新增场景要进运行清单或排除清单)'
        $runList = @(Get-SmokeGateScenarioConfigs)
        $excluded = Get-SmokeGateExcludedScenarioConfigs
        Assert-Equal $runList.Count @($runList | Sort-Object -Unique).Count '运行清单不重复'
        Assert-Equal 0 @($runList | Where-Object { $excluded.Contains($_) }).Count '运行清单与排除清单不重叠'
        foreach ($config in $runList) {
            $path = Join-Path $robotEtcDir $config
            Assert-True (Test-Path -LiteralPath $path) "robot/etc/$config 存在"
            Assert-Match (Get-Content -LiteralPath $path -Raw) '(?m)^mode:\s*"[a-z-]+-smoke"' "$config 的 mode 是 *-smoke(stress 之类不会自己退出,没有退出码)"
        }
        foreach ($entry in $excluded.GetEnumerator()) {
            Assert-True (Test-Path -LiteralPath (Join-Path $robotEtcDir $entry.Key)) "排除清单里的 $($entry.Key) 存在(删了场景要同步删这一项)"
            Assert-True ($entry.Value.Length -ge 30) "$($entry.Key) 写明了为什么不进门禁"
        }
    }
    Test-Case '场景超时:默认 600 秒,锦标赛两个长场景 1200 秒,运行清单里每个场景都不小于 600 秒' {
        Assert-Equal 600 (Get-SmokeGateScenarioTimeoutSeconds -Config 'battle_smoke.yaml') '一般场景'
        Assert-Equal 1200 (Get-SmokeGateScenarioTimeoutSeconds -Config 'tournament_season_smoke.yaml') '整季冒烟:5 局战斗加 BO3 局间换阵'
        Assert-Equal 1200 (Get-SmokeGateScenarioTimeoutSeconds -Config 'tournament_bracket_smoke.yaml') '对阵树冒烟:5 局海选战斗'
        Assert-Equal 600 (Get-SmokeGateScenarioTimeoutSeconds -Config 'not_listed_smoke.yaml') '不认识的配置用默认值'
        foreach ($config in @(Get-SmokeGateScenarioConfigs)) {
            Assert-True ((Get-SmokeGateScenarioTimeoutSeconds -Config $config) -ge 600) "$config 的超时不小于 600 秒"
        }
    }
    Test-Case '场景结论:只有退出码 0 且没有 SKIP 标记才算过' {
        Assert-Equal 'PASS' (Get-SmokeGateScenarioOutcome -TimedOut $false -ExitCode 0 -Output 'INFO BATTLE_SMOKE_OK battle_id=7') '退出码 0'
        Assert-Equal 'FAIL' (Get-SmokeGateScenarioOutcome -TimedOut $false -ExitCode 1 -Output 'ERROR CHAT_SMOKE_FAIL step=send reason=timeout') '退出码 1'
        Assert-Equal 'TIMEOUT' (Get-SmokeGateScenarioOutcome -TimedOut $true -ExitCode -1 -Output '') '超时被杀'
        Assert-Equal 'SKIP' (Get-SmokeGateScenarioOutcome -TimedOut $false -ExitCode 0 -Output 'WARN CHANNEL_SMOKE_SKIP reason=single_channel player_id=1') '退出码 0 但什么都没验'
        Assert-Equal 'PASS' (Get-SmokeGateScenarioOutcome -TimedOut $false -ExitCode 0 -Output '') '没有输出也只看退出码'
        $failure = Get-SmokeGateScenarioFailureLine -Output "2026-12-10T11:00:00 INFO login ok`n2026-12-10T11:00:05 ERROR GUILD_SMOKE_ACTIVITIES_FAIL step=S1 reason=same-game-day-rerun account=robot_9216`nlater line"
        Assert-Match $failure '^2026-12-10T11:00:05 ERROR GUILD_SMOKE_ACTIVITIES_FAIL step=S1' '取第一条 *_FAIL 行'
        Assert-Equal '' (Get-SmokeGateScenarioFailureLine -Output 'no marker here') '没有标记行返回空串'
    }
    Test-Case 'guild-smoke 派生配置:只换 activity_accounts 这一行,四个新账号互不相同' {
        $baseText = Get-Content -LiteralPath (Join-Path $robotEtcDir 'guild_smoke.yaml') -Raw
        $derived = New-SmokeGateGuildSmokeConfigText -BaseText $baseText -RunTag '1765385074123'
        Assert-Match $derived '(?m)^\s*activity_accounts: \[robot_9217653850741230, robot_9217653850741231, robot_9217653850741232, robot_9217653850741233\]' '换成了带本次标记的四个账号'
        $accountLine = '(?m)^\s*activity_accounts:.*$'
        Assert-Equal ($baseText -replace $accountLine, '') ($derived -replace $accountLine, '') '其余内容逐字不变'
        Assert-Match ([regex]::Match($derived, $accountLine).Value) '#' '行尾注释还在'
        $threw = $false
        try { New-SmokeGateGuildSmokeConfigText -BaseText "guild_smoke:`n  activities: true`n" -RunTag '1' | Out-Null } catch { $threw = $true }
        Assert-Equal $true $threw '找不到 activity_accounts 行就报错,不悄悄用回固定账号'
    }
    # Invoke-SmokeGateProcess 只给门禁本体用,门禁只在 Windows 开发机上跑(start_game.ps1 起的是各个 .exe)。
    # 它用的 Start-Process -WindowStyle 是 Windows 专有的参数,输出重定向在别的平台走的也是另一套实现,
    # 在 Linux 上验它说明不了门禁的行为,所以 CI 不跑这一条,只打一行 SKIP。
    if ($IsWindows) {
        Test-Case '子进程:退出码原样返回,输出落文件;超时被杀并如实标记' {
            $pwshPath = (Get-Process -Id $PID).Path
            $run = Invoke-SmokeGateProcess -File $pwshPath -Arguments @('-NoProfile', '-Command', '[Console]::Out.WriteLine("to stdout"); [Console]::Error.WriteLine("to stderr"); exit 3') `
                -WorkingDirectory $testRoot -TimeoutSeconds 60 -StdoutPath (Join-Path $testRoot 'child.stdout.log') -StderrPath (Join-Path $testRoot 'child.stderr.log')
            Assert-Equal $false $run.TimedOut '没超时'
            Assert-Equal 3 $run.ExitCode '退出码 3'
            Assert-Match $run.Output 'to stdout' '标准输出'
            Assert-Match $run.Output 'to stderr' '标准错误'
            $slow = Invoke-SmokeGateProcess -File $pwshPath -Arguments @('-NoProfile', '-Command', 'Start-Sleep -Seconds 120') `
                -WorkingDirectory $testRoot -TimeoutSeconds 2 -StdoutPath (Join-Path $testRoot 'slow.stdout.log') -StderrPath (Join-Path $testRoot 'slow.stderr.log')
            Assert-Equal $true $slow.TimedOut '两秒后判超时'
            Assert-Equal 'TIMEOUT' (Get-SmokeGateScenarioOutcome -TimedOut $slow.TimedOut -ExitCode $slow.ExitCode -Output $slow.Output) '超时的场景不算过'
        }
    } else {
        Write-Host '  [SKIP] 子进程:退出码原样返回,输出落文件;超时被杀并如实标记 (Windows only)' -ForegroundColor Yellow
    }
}
finally {
    if (Test-Path -LiteralPath $testRoot) { Remove-Item -LiteralPath $testRoot -Recurse -Force }
}
exit (Complete-TestRun -SuiteName '一键冒烟门禁')
