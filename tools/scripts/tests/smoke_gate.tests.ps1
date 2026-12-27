#requires -Version 7
<#
.SYNOPSIS
    一键冒烟门禁(tools/scripts/smoke_gate.ps1)的契约测试:判红规则、白名单、场景清单、进程清单、子进程退出码。
.DESCRIPTION
    不起服、不连任何服务:样例日志写在独立临时目录里;只读仓库里的 robot/etc、start_game.ps1、build_and_start_game.ps1 与两处打日志的 Go 源码;
    另起几个一闪即过的 pwsh 子进程(退出码、超时、读不了日志时的行为)。样例行取自 2026-12-10、12-18 的本机日志与事故报告。
    谁跑:Claude 改门禁相关文件之后、Gemini 实跑门禁之前各跑一次;红了先修到绿再实跑门禁。
    CI 也跑(.github/workflows/deploy-config-tests.yml,Linux 上的 pwsh;改到 tools/scripts/**、robot/etc 下的冒烟配置、group_lag.go 或 interceptor.go 时触发),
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
        Assert-Equal 0 @($ruleIds | Where-Object { $_ -eq 'cpp-error-level' }).Count '已经有规则认领的 ERROR 行,兜底规则不再判第二次'
        Assert-Equal 0 $scan.WhitelistedCounts.Count '这些行没有一条被白名单放行'
    }
    Test-Case 'C++ 日志:健康启动里的行不判红;白名单里的 ERROR 各计一次' {
        $scan = Invoke-SampleLogScan 'cpp-healthy.log' 'cpp' @(
            "$esc[0;32;33m20261211 01:01:02.388783 37140 WARN  [player_store] save of player 8545318271738224235 seq 1840048191883264 was not sent (no READY player store node, or the request could not be signed); keeping the snapshot and retrying (metric=player_store_save_retry) - player_store_client.cpp:560"
            "$esc[0;32;32m20261211 00:44:31.120000 37140 INFO  Fatal-signal crash-dump handler installed for SIGSEGV/SIGABRT/SIGFPE/SIGILL (todo #105) - node.cpp:700"
            '20261211 00:44:34.763471 37140 WARN  [Tracing] OTLP span export to http://127.0.0.1:4318/v1/traces failed: connect failed (errno 10061); dropped 12 span(s). Batches are dropped (not retried) until the collector accepts again - otlp_span_exporter.cpp:210'
            '%3|1765385074.123|FAIL|rdkafka#consumer-3| [thrd:localhost:9092/bootstrap]: localhost:9092/bootstrap: Connect to ipv6#[::1]:9092 failed: Unknown error (after 2034ms in state CONNECT)'
            '20261211 00:44:36.000000 37140 INFO  rpc summary refused=0 timeout=0 - rpc_stats.cpp:40'
            "$esc[0;32;31m20261218 20:41:27.484608 40236 ERROR Connector::handleError state=1 - Connector.cc:224"
            "$esc[0;32;31m20261218 20:33:26.303063 36492 ERROR Preset RPC port 10000 is already registered in etcd for ip=127.0.0.1; nothing published to etcd, caller must retry - node_allocator.cpp:284"
            "$esc[0;32;31m20261218 20:33:26.303085 36492 ERROR RPC port allocation failed; nothing published to etcd, retrying in 1s - etcd_service.cpp:585"
            "$esc[0;32;31m20261218 20:39:52.249824 36492 ERROR connection reset (errno=108) TcpConnection::sendInLoop - TcpConnection.cc:167 [ctx trace_id=3406d78f4c39610a9ae1da770d70439e span_id=a84619dbb064118c]"
            "$esc[0;32;31m20261218 20:38:10.414722 46084 ERROR SceneManager.EnterScene error: player=1460649955736027008 corr=2 code=24 msg=channel switch is on cooldown (interval 10 seconds), retry later; player state untouched - player_lifecycle.cpp:553"
            "$esc[0;32;31m20261210 00:12:25.228186 16076 ERROR [idsegment] kind=item biz_tag=item allocate failed: send unavailable (no ready DataService node, or the shared channel is busy) (consecutive_failures=1 next_retry_sec=0.5) (kind=item enabled=1 stopped=0 step=20000) - guid_segment_client.cpp:396"
        )
        Assert-Equal '' ((@($scan.RedLines | ForEach-Object { $_.Text })) -join "`n") '健康启动的样例行一条都不判红'
        Assert-Equal 'cpp-channel-switch-cooldown=1,cpp-connect-failed=1,cpp-first-id-segment-request=1,cpp-rpc-port-of-previous-run=2,cpp-send-to-closed-client=1' `
            ((@($scan.WhitelistedCounts.GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }) | Sort-Object) -join ',') '每条白名单放行的行数'
    }
    Test-Case 'C++ 日志:没有规则认领的 ERROR 一律判红,和白名单相近的行也一样' {
        $lines = @(
            # 2026-12-18 真跑里的两类:换图去了已经删掉的地图;Redis 断开。
            "$esc[0;32;31m20261218 20:39:10.000000 46084 ERROR SceneManager.EnterScene error: player=1460649955736027008 corr=2 code=4 msg=no available channel for conf 2 in zone 1 - player_lifecycle.cpp:553"
            "$esc[0;32;31m20261218 20:39:11.000000 46084 ERROR Redis disconnected status=-1 err=Server closed the connection - redis_client.cpp:88"
            '20261218 20:39:12.000000 46084 ERROR Unexpected error in Connector::startInLoop 10024 - Connector.cc:123'
            '20261218 20:39:13.000000 46084 ERROR No available RPC port found (TryPortId was 10999) - node_allocator.cpp:339'
            '20261218 20:39:14.000000 46084 ERROR connection reset (errno=104) TcpConnection::handleRead - TcpConnection.cc:363'
            # 取号一直失败:客户端按次数再打一次,次数不是 1。
            '20261218 20:39:15.000000 46084 ERROR [idsegment] kind=item biz_tag=item allocate failed: send unavailable (no ready DataService node, or the shared channel is busy) (consecutive_failures=20 next_retry_sec=5) - guid_segment_client.cpp:396'
        )
        $scan = Invoke-SampleLogScan 'cpp-unclaimed.log' 'cpp' $lines
        Assert-Equal ((@('cpp-error-level') * $lines.Count) -join ',') ((@($scan.RedLines | ForEach-Object { $_.RuleId })) -join ',') '每行各判一条兜底红'
        Assert-Equal 0 $scan.WhitelistedCounts.Count '相近的行没有一条被白名单放行'
        Assert-Match $scan.RedLines[0].Kind '^SceneManager\.EnterScene error: player=# corr=# code=# msg=no available channel for conf # in zone #' '种类 = 正文去掉编号'
        Assert-Equal $lines.Count @($scan.RedLines | ForEach-Object { $_.Kind } | Sort-Object -Unique).Count '不相干的错误在汇总里各占一行'
    }
    Test-Case 'Go 日志:panic、fatal error、MySQL 1792 / 1364 / 1213 与别的错误码、依赖拒连、消费组一直入不了组都判红' {
        $scan = Invoke-SampleLogScan 'go-red.log' 'go' @(
            'panic: runtime error: invalid memory address or nil pointer dereference'
            '{"content":"runtime error: index out of range [3] with length 3\n\ngoroutine 88 [running]:\nruntime/debug.Stack()\n\t/go/src/runtime/debug/stack.go:26 +0x5e\nruntime.gopanic({0x1a2b3c0?, 0xc000a1e0f0?})\n\t/go/src/runtime/panic.go:770 +0x132","level":"error"}'
            'fatal error: concurrent map writes'
            '{"@timestamp":"2026-12-10T08:30:51.235-05:00","caller":"logic/rankedlogic.go:56","content":"[ranked] GetRankedProfile failed player=8545318271738224235: Error 1792 (25006): Cannot execute statement in a READ ONLY transaction.","level":"error"}'
            '{"content":"[tournament] GetTournamentOverview failed player=1: Error 1364 (HY000): Field ''rule_version'' doesn''t have a default value","level":"error"}'
            '{"content":"settle failed: Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction","level":"error"}'
            '{"content":"load squad failed: Error 1054 (42S22): Unknown column ''power_tier'' in ''field list''","level":"error"}'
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
        Assert-Equal 1 @($ruleIds | Where-Object { $_ -eq 'go-mysql-other-error' }).Count '别的 MySQL 错误码(表结构和代码对不上之类)'
        Assert-Equal 2 @($ruleIds | Where-Object { $_ -eq 'go-dependency-refused' }).Count 'MySQL 与 Redis 的拒连(Windows 与 Linux 两种文案)'
        Assert-Equal 1 @($ruleIds | Where-Object { $_ -eq 'go-kafka-group-not-joined' }).Count '消费组连续第 8 次入组失败(error 档)'
        Assert-Equal 0 @($ruleIds | Where-Object { $_ -eq 'go-error-level' }).Count '已经有规则认领的行,兜底规则不再判第二次'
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
    Test-Case 'Go 日志:健康启动和正常进出场景时的 error 行走白名单,各计各的数' {
        $scan = Invoke-SampleLogScan 'go-healthy.log' 'go' @(
            $otlpRefusedLine
            $otlpRefusedLine
            # 消费组连续入组失败的前 7 次是 info 档(几个实例同时起停的再均衡),不判红;第 8 次起的 error 档见上一条用例。
            '{"caller":"kafkautil/group_lag.go:1232","content":"[kafka-bound] group=guild-trial: waiting for the next generation failed (3 in a row); consumer keeps running, retry in about 4s: [27] Rebalance In Progress","level":"info"}'
            '{"caller":"trace/agent.go:129","content":"[otel] error: traces export: context deadline exceeded: rpc error: code = DeadlineExceeded desc = context deadline exceeded","level":"error"}'
            '{"caller":"clientplayerlogin/deprecation.go:127","content":"[DEPRECATION] ClientPlayerLogin.Login called via legacy cpp gate credential path (auth_type=password total_legacy=1 total_new=0). New clients should POST /api/login on Java Gateway; the gate path is kept for backwards compatibility until ops sets LegacyGateLoginEnabled=false.","level":"error"}'
            '{"caller":"contentguard/contentguard.go:144","content":"[contentguard] chat runs with ContentGuard.Optional: true: player text passes unchecked whenever the content guard is unreachable (local development only)","level":"error"}'
            '{"caller":"clientinterceptors/durationinterceptor.go:35","content":"fail - etcd:/contentguard.rpc/content_guard.ContentGuard/CheckText - scene:TEXT_SCENE_GUILD_NAME  text:\"保序210e8176\"  player_id:322540568815208439 - rpc error: code = Unavailable desc = last resolver error: resolve contentguard.rpc/: no instance is registered in etcd","duration":"0.0ms","level":"error"}'
            '{"caller":"contentguard/contentguard.go:282","content":"[contentguard] check failed (scene=TEXT_SCENE_GUILD_NAME), passing the text UNCHECKED because ContentGuard.Optional is true: rpc error: code = Unavailable desc = last resolver error: resolve contentguard.rpc/: no instance is registered in etcd","level":"error"}'
            '{"caller":"grpcclient/discovery.go:185","content":"[grpcclient] matchservice.rpc/ is unresolved, existing connections stay in use: no instance is registered in etcd","level":"error"}'
            '{"content":"[World] Failed to call CreateScene for conf 1 scene 96988212743929856: dial scene node 2: scene node 2 not found in etcd","level":"error"}'
            '{"content":"[LeaveRelease] session-ended ReleasePlayer failed (next LeaveScene retry will resend): player=192702348177183817 zone=2 node=2 expected_owner_epoch=1797598391351 covered_session=262153 covered_generation=1797598391307 err=dial scene node 2: scene node 2 not found in etcd","level":"error"}'
            '{"caller":"./login.go:106","content":"SECURITY WARNING: secret GateToken: the primary key is a placeholder value; it has been in git / deploy scripts / docs, so it is effectively public","level":"error"}'
            '{"caller":"clientinterceptors/durationinterceptor.go:35","content":"fail - etcd:/127.0.0.1:2379/scenemanagerservice.rpc/scene_manager.SceneManager/LeaveScene - player_id:8512340659283364828 scene_id:99205382236995588 session_id:131074 login_generation:1797522947118 - rpc error: code = FailedPrecondition desc = holder_release_pending: player=8512340659283364828 scene=99205382236995588 node=1 owner_epoch=1797522947278 verdict=pending waited=0s","duration":"37.5ms","level":"error"}'
            '{"caller":"clientinterceptors/durationinterceptor.go:35","content":"fail - etcd:/127.0.0.1:2379/dataservice.rpc/data_service.DataService/LookupAccountRole - player_id:8545318271738224235 auth:{caller:\"scene_manager\" timestamp_ms:1797591750375 signature_hex:\"dd0a12ef\"} - rpc error: code = NotFound desc = the account or role is not in the directory","duration":"3.8ms","level":"error"}'
        )
        Assert-Equal '' ((@($scan.RedLines | ForEach-Object { $_.Text })) -join "`n") '样例行一条都不判红'
        Assert-Equal 'content-guard-not-started=3,leaving-role-no-longer-exists=1,legacy-gate-login=1,local-development-secrets=1,otlp-collector-absent=2,otlp-export-timeout=1,previous-session-releasing=1,rpc-target-not-registered-yet=1,scene-node-not-registered-yet=2' `
            ((@($scan.WhitelistedCounts.GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }) | Sort-Object) -join ',') '每条白名单放行的行数'
    }
    Test-Case 'Go 日志:没有规则认领的 error 行一律判红,和白名单相近的行也一样' {
        $lines = @(
            # 2026-12-18 真跑里漏掉的三类:下线清理死循环、匹配轮次超时、指标端口没开起来。
            '{"content":"LeaseMonitor: cleanup side effects player=8545318271738224235 failed; claim retained for retry: SceneManager.LeaveScene player=8545318271738224235: rpc error: code = Unavailable","level":"error"}'
            '{"content":"[match.pool] Failed to read pool team launches segment=pool:1:2:3:region:0: authority SQL outcome unknown","level":"error"}'
            '{"caller":"prometheus/agent.go:42","content":"listen tcp 0.0.0.0:10101: bind: An attempt was made to access a socket in a way forbidden by its access permissions.","level":"error"}'
            # 发现名单读不到,是 etcd 出了问题,不是对端还没登记。
            '{"content":"[grpcclient] matchservice.rpc/ is unresolved, existing connections stay in use: read the instance list from etcd: context deadline exceeded","level":"error"}'
            # 内容审查起着,但是超时。
            '{"content":"[contentguard] check failed (scene=TEXT_SCENE_CHAT), passing the text UNCHECKED because ContentGuard.Optional is true: rpc error: code = DeadlineExceeded desc = context deadline exceeded","level":"error"}'
            # 场景一直不放人。
            '{"content":"fail - etcd:/127.0.0.1:2379/scenemanagerservice.rpc/scene_manager.SceneManager/LeaveScene - player_id:1 - rpc error: code = FailedPrecondition desc = holder_release_pending: player=1 scene=2 node=1 owner_epoch=3 verdict=pending waited=16s","level":"error"}'
            # 查不到角色的不是下线清理,是登录。
            '{"content":"fail - etcd:/127.0.0.1:2379/dataservice.rpc/data_service.DataService/LookupAccountRole - player_id:1 auth:{caller:\"login\" timestamp_ms:2} - rpc error: code = NotFound desc = the account or role is not in the directory","level":"error"}'
            # 场景节点在册,但是放人的请求失败了。
            '{"content":"[LeaveRelease] session-ended ReleasePlayer failed (next LeaveScene retry will resend): player=1 zone=2 node=2 expected_owner_epoch=3 covered_session=4 covered_generation=5 err=rpc error: code = DeadlineExceeded desc = context deadline exceeded","level":"error"}'
            '{"content":"SECURITY WARNING: secret PlayerStore: the primary key is a placeholder value; it is effectively public","level":"error"}'
            '{"content":"db write conflict","level":"severe"}'
        )
        $scan = Invoke-SampleLogScan 'go-unclaimed.log' 'go' $lines
        Assert-Equal ((@('go-error-level') * $lines.Count) -join ',') ((@($scan.RedLines | ForEach-Object { $_.RuleId })) -join ',') '每行各判一条兜底红'
        Assert-Equal 0 $scan.WhitelistedCounts.Count '相近的行没有一条被白名单放行'
        Assert-Match $scan.RedLines[0].Kind '^LeaseMonitor: cleanup side effects player=# failed;' '种类 = 正文去掉编号'
        Assert-Equal $lines.Count @($scan.RedLines | ForEach-Object { $_.Kind } | Sort-Object -Unique).Count '不相干的错误在汇总里各占一行'
        Assert-Equal 0 @((Invoke-SampleLogScan 'go-info.log' 'go' @('{"content":"an error that was handled","level":"info"}', '{"content":"rpc_slow","latency_ms":612,"level":"slow","method":"/a.B/C","slow_threshold_ms":500}')).RedLines).Count 'info 与 slow 不是错误级别'
    }
    Test-Case '反复变慢:同一个接口 5 次以上达到 500 毫秒才判红,EnterScene 不判' {
        # 只改了 Go 的事件名或字段名,慢请求就再也数不出来;所以先对一遍源码。
        $source = Get-Content -LiteralPath (Join-Path $repoRoot 'go/shared/serverbase/interceptor.go') -Raw
        Assert-Match $source '(?s)Sloww\(EventSlowRPC,\s*logx\.Field\("method", info\.FullMethod\)' 'interceptor.go 仍按 method 字段记慢请求'
        Assert-Match $source 'const EventSlowRPC = "rpc_slow"' '事件名仍是 rpc_slow'
        $slowLine = { param([string]$Method) '{"@timestamp":"2026-12-18T07:40:00.000-05:00","caller":"serverbase/interceptor.go:168","content":"rpc_slow","latency_ms":695,"level":"slow","method":"' + $Method + '","slow_threshold_ms":500}' }
        $scan = Invoke-SampleLogScan 'go-slow.log' 'go' @(
            1..5 | ForEach-Object { & $slowLine '/player_inbox.PlayerInbox/FetchItems' }
            1..4 | ForEach-Object { & $slowLine '/guildpb.GuildService/CreateGuild' }
            1..9 | ForEach-Object { & $slowLine '/scene_manager.SceneManager/EnterScene' }
        )
        Assert-Equal 0 @($scan.RedLines).Count '慢请求按次数判,单独一行不判红'
        Assert-Equal 5 $scan.SlowRpcCounts['/player_inbox.PlayerInbox/FetchItems'] '按接口计数'
        Assert-Equal '/player_inbox.PlayerInbox/FetchItems=5' (@(Get-SmokeGateRepeatedlySlowRpcs -Counts $scan.SlowRpcCounts | ForEach-Object { "$($_.Method)=$($_.Count)" }) -join ',') '只有满 5 次的那个接口'
        Assert-Equal 0 @(Get-SmokeGateRepeatedlySlowRpcs -Counts @{}).Count '一次慢请求都没有'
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
        Assert-Equal 'cpp-error-level,go-error-level' ((@($rules | Where-Object { $_.UnclaimedOnly } | ForEach-Object { $_.Id })) -join ',') '兜底规则两条,C++ 与 Go 各一条'
        Assert-Equal 'cpp-error-level,go-error-level' ((@($rules | Select-Object -Last 2 | ForEach-Object { $_.Id })) -join ',') '兜底规则排在最后:前面的规则先认领'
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
    Test-Case '旧程序:缺着的、比源码旧的都指出来;都是新的就不拦' {
        $staleRoot = Join-Path $testRoot 'stale-repo'
        New-Item -ItemType Directory -Force -Path (Join-Path $staleRoot 'cpp') | Out-Null
        Assert-Equal 'C++ nodes: missing,Go services: missing required,Java gateway: missing gateway-node jar' `
            ((@(Get-SmokeGateStaleBinaries -RepoRoot $staleRoot | ForEach-Object { $_ -replace '(missing(?: required)?):.*$', '$1' })) -join ',') '三类程序都没编过'

        $built = [datetime]::UtcNow.AddHours(-1)
        $binaries = @('gate', 'scene', 'battle' | ForEach-Object { "bin/$_.exe" }) +
            @('db', 'data_service', 'writer_authority', 'db_migrate', 'private_control_file', 'client_rpc_router', 'scene_manager', 'player_locator', 'login', 'match', 'chat',
                'guild', 'trade', 'friend', 'player_inbox', 'mail', 'rank' | ForEach-Object { "bin/go_services/$_.exe" }) + 'java/gateway_node/target/gateway-node-1.jar'
        foreach ($relativePath in $binaries) {
            $path = Join-Path $staleRoot $relativePath
            New-Item -ItemType Directory -Force -Path (Split-Path -Parent $path) | Out-Null
            Set-Content -LiteralPath $path -Value 'binary'
            [IO.File]::SetLastWriteTimeUtc($path, $built)
        }
        Assert-Equal '' ((@(Get-SmokeGateStaleBinaries -RepoRoot $staleRoot)) -join ',') '程序都比源码新'

        New-Item -ItemType Directory -Force -Path (Join-Path $staleRoot 'go/mail') | Out-Null
        Set-Content -LiteralPath (Join-Path $staleRoot 'cpp/room.cpp') -Value '// changed after the build'
        Set-Content -LiteralPath (Join-Path $staleRoot 'go/mail/mail.go') -Value 'package main'
        $stale = @(Get-SmokeGateStaleBinaries -RepoRoot $staleRoot)
        Assert-Equal 2 $stale.Count '改了 C++ 和一个 Go 服务,网关没动'
        Assert-Match $stale[0] '^C\+\+ nodes: source updated: cpp[\\/]room\.cpp$' '指出哪份源码更新'
        Assert-Match $stale[1] '^Go services: changed services: mail ' '指出哪个服务'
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
    Test-Case '场景配置:冒烟配置点名的地图都还在世界表里(删地图时要同步改)' {
        # 2026-12-18 的门禁里 team_smoke 红在 S6:换图候选还写着地图清理时删掉的 2、3 号图,scene_manager 回 no available channel。
        $worldMapIds = @((Get-Content -LiteralPath (Join-Path $repoRoot 'generated/tables/world.json') -Raw | ConvertFrom-Json).data |
            ForEach-Object { [uint32]$_.scene_id })
        Assert-True ($worldMapIds.Count -ge 1) 'generated/tables/world.json 里至少有一张世界地图'
        $namedMapCount = 0
        foreach ($file in Get-ChildItem -LiteralPath $robotEtcDir -Filter '*_smoke*.yaml' -File) {
            foreach ($line in Get-Content -LiteralPath $file.FullName) {
                $setting = ($line -split '#', 2)[0] # 去掉行尾注释;整行注释剩空串
                if ($setting -notmatch '^\s*(follow_scene_config_ids|scene_config_id)\s*:\s*(.+?)\s*$') { continue }
                $key = $Matches[1]
                foreach ($number in [regex]::Matches($Matches[2], '\d+')) {
                    $mapId = [uint32]$number.Value
                    if ($mapId -eq 0) { continue } # 0 = 由服务器挑默认大世界
                    $namedMapCount++
                    Assert-True ($mapId -in $worldMapIds) "$($file.Name) 的 $key 点名了地图 $mapId,世界表(generated/tables/world.json)里没有它"
                }
            }
        }
        Assert-True ($namedMapCount -ge 3) 'team_smoke.yaml 的三个换图候选被读到了(键改了名要同步改这条用例)'
    }
    Test-Case '聊天等级:聊天冒烟给发言人升的等级不低于开发配置的世界频道发言等级' {
        # 2026-12-18 的门禁里 chat_smoke 红在第 2 步:go/chat/etc/chat.yaml 的 WorldMinLevel 是 5,冒烟的新号是 1 级,chat 回 kChatLevelTooLow。
        $readSetting = {
            param([string]$Path, [string]$Key)
            foreach ($line in Get-Content -LiteralPath $Path) {
                if ((($line -split '#', 2)[0]) -match "^\s*$([regex]::Escape($Key))\s*:\s*(\d+)\s*$") { return [uint32]$Matches[1] }
            }
            throw "$Path 里没有读到 $Key(键改了名要同步改这条用例)"
        }
        $worldMinLevel = & $readSetting (Join-Path $repoRoot 'go/chat/etc/chat.yaml') 'WorldMinLevel'
        $senderLevel = & $readSetting (Join-Path $robotEtcDir 'chat_smoke.yaml') 'world_sender_level'
        Assert-True ($senderLevel -ge $worldMinLevel) "chat_smoke.yaml 的 world_sender_level=$senderLevel 低于 go/chat/etc/chat.yaml 的 WorldMinLevel=$worldMinLevel:发言人等级不够,世界频道那一步会被拒"
    }
    Test-Case '帮会经济:经济冒烟里写死的期望值和配表一致(改表要同步改 robot/guild_economy_smoke.go)' {
        # 2026-11-26 重做帮会数值(捐献三档并成一档、升级费下调、商店加到 17 件)之后,经济冒烟还按旧数写,
        # guild_smoke 从那以后必定红在经济段第 2 步(12-18 的门禁红在这里),12-21 才改。冒烟的期望值是故意写死的(为了同时盯住服务端有没有按表算),
        # 所以由这条用例盯住「表改了,写死的数没跟着改」。
        $source = Get-Content -LiteralPath (Join-Path $repoRoot 'robot/guild_economy_smoke.go') -Raw
        $expected = {
            param([string]$Name)
            if ($source -notmatch "(?m)^\s*$([regex]::Escape($Name))\s+(?:uint\d+\s+)?=\s*(\d+)\b") {
                throw "robot/guild_economy_smoke.go 里没有读到常量 $Name(常量改了名要同步改这条用例)"
            }
            return [uint64]$Matches[1]
        }
        $rowsOf = {
            param([string]$Table)
            return @((Get-Content -LiteralPath (Join-Path $repoRoot "generated/tables/$Table.json") -Raw | ConvertFrom-Json).data)
        }
        $rowById = {
            param([object[]]$Rows, [uint64]$Id, [string]$What)
            $row = @($Rows | Where-Object { [uint64]$_.id -eq $Id })
            if ($row.Count -ne 1) { throw "$What:配表里 id=$Id 的行有 $($row.Count) 条,应当正好 1 条" }
            return $row[0]
        }

        $weeklyLimit = & $expected 'econDonateWeeklyLimit'
        $donateRows = @(& $rowsOf 'guilddonate')
        Assert-Equal (& $expected 'econDonateOptionCount') ([uint64]$donateRows.Count) 'GuildDonate 的档位数'
        $donate = & $rowById $donateRows (& $expected 'econDonateID') '冒烟用的捐献档位 econDonateID'
        Assert-Equal ([uint64]0) ([uint64]$donate.currency_type) '捐献档位收的是银两(货币槽位 0):冒烟给帮主发的、核对的都是银两'
        Assert-Equal (& $expected 'econDonateCost') ([uint64]$donate.cost_amount) 'GuildDonate.cost_amount'
        Assert-Equal (& $expected 'econDonateGain') ([uint64]$donate.contribution_gain) 'GuildDonate.contribution_gain'
        Assert-Equal (& $expected 'econDonateFunds') ([uint64]$donate.funds_gain) 'GuildDonate.funds_gain'
        Assert-Equal $weeklyLimit ([uint64]$donate.weekly_limit) 'GuildDonate.weekly_limit'
        Assert-True ([uint64]$donate.min_guild_level -le 1) '冒烟用的捐献档位 1 级帮会就能捐'
        Assert-True ((& $expected 'econGmSilver') -ge ($weeklyLimit + [uint64]1) * (& $expected 'econDonateCost')) 'GM 发的银两够捐满每周次数再多一次:第四次被拒只能是因为次数'

        $levelRows = @(& $rowsOf 'guildlevel')
        $level1 = & $rowById $levelRows ([uint64]1) 'GuildLevel 第 1 级'
        $level2 = & $rowById $levelRows ([uint64]2) 'GuildLevel 第 2 级'
        Assert-Equal (& $expected 'econLevel1UpgradeCost') ([uint64]$level1.upgrade_cost_funds) 'GuildLevel[1].upgrade_cost_funds'
        Assert-Equal (& $expected 'econLevel1MaxMembers') ([uint64]$level1.max_members) 'GuildLevel[1].max_members'
        Assert-Equal (& $expected 'econLevel2MaxMembers') ([uint64]$level2.max_members) 'GuildLevel[2].max_members'
        Assert-True ($weeklyLimit * (& $expected 'econDonateFunds') -ge (& $expected 'econLevel1UpgradeCost')) '捐满每周次数攒下的资金够升 2 级:冒烟的升级那一步靠它'

        $shopRows = @(& $rowsOf 'guildshop')
        Assert-Equal (& $expected 'econShopGoodsCount') ([uint64]$shopRows.Count) 'GuildShop 的商品数'
        $pill = & $rowById $shopRows (& $expected 'econGoodsPill') '商品 econGoodsPill'
        Assert-Equal (& $expected 'econGoodsPillItem') ([uint64]$pill.item_id) 'econGoodsPill 的 item_id'
        Assert-Equal (& $expected 'econGoodsPillCount') ([uint64]$pill.item_count) 'econGoodsPill 的 item_count'
        Assert-Equal (& $expected 'econGoodsPillCost') ([uint64]$pill.cost_contribution) 'econGoodsPill 的 cost_contribution'
        Assert-Equal ([uint64]1) ([uint64]$pill.required_guild_level) 'econGoodsPill 1 级帮会就能兑:成员「帮贡不足」那一步不能先被等级挡住'
        Assert-True ($weeklyLimit * (& $expected 'econDonateGain') -ge (& $expected 'econGoodsPillCost')) '捐满每周次数挣的帮贡够兑一份 econGoodsPill'
        Assert-Equal ([uint64]2) ([uint64](& $rowById $shopRows (& $expected 'econGoodsLevel2') '商品 econGoodsLevel2').required_guild_level) 'econGoodsLevel2 要 2 级帮会:升级后应当解锁'
        Assert-Equal ([uint64]3) ([uint64](& $rowById $shopRows (& $expected 'econGoodsLevel3') '商品 econGoodsLevel3').required_guild_level) 'econGoodsLevel3 要 3 级帮会:升到 2 级仍然锁着'
        $amulet = & $rowById $shopRows (& $expected 'econGoodsAmulet') '商品 econGoodsAmulet'
        $amuletItem = & $rowById @(& $rowsOf 'item') ([uint64]$amulet.item_id) 'econGoodsAmulet 发的物品'
        Assert-Equal ([uint64]1) ([uint64]$amuletItem.max_stack_size) 'econGoodsAmulet 发的物品堆叠上限是 1:冒烟断言它单次最多兑 1 份、一次兑 2 份被拒'
    }
    Test-Case '帮会活动:guild_smoke.yaml 的两个开关和活动表的启用状态一致' {
        # 三个帮会活动因反「上班」整改全部停用之后,冒烟的活动段还开着,必定红在 S1,2026-12-25 才发现(在那之前一直先红在经济段)。
        # 反过来也要盯:活动重新启用了,冒烟的开关没打开,就没有人验它。
        $smokeConfig = Get-Content -LiteralPath (Join-Path $robotEtcDir 'guild_smoke.yaml') -Raw
        $activityRows = @((Get-Content -LiteralPath (Join-Path $repoRoot 'generated/tables/guildactivity.json') -Raw | ConvertFrom-Json).data)
        Assert-True ($activityRows.Count -gt 0) '活动表读到了行'
        foreach ($switch in @{ Key = 'activities'; Types = @(1, 2) }, @{ Key = 'trial'; Types = @(3) }) {
            if ($smokeConfig -notmatch "(?m)^\s*$($switch.Key):\s*(true|false)\b") { throw "guild_smoke.yaml 里没有读到 $($switch.Key)(键改了名要同步改这条用例)" }
            $switchOn = $Matches[1] -eq 'true'
            $openTypes = @($activityRows | Where-Object { $_.enabled -and $_.type -in $switch.Types } | ForEach-Object { $_.type } | Sort-Object -Unique)
            Assert-Equal ($openTypes.Count -eq $switch.Types.Count) $switchOn "guild_smoke.yaml 的 $($switch.Key) 要和 GuildActivity 里类型 $($switch.Types -join '、') 是否全部启用一致"
        }
    }
    Test-Case '场景超时:默认 600 秒,帮会冒烟 900 秒,锦标赛两个长场景 1200 秒,运行清单里每个场景都不小于 600 秒' {
        Assert-Equal 600 (Get-SmokeGateScenarioTimeoutSeconds -Config 'battle_smoke.yaml') '一般场景'
        Assert-Equal 1200 (Get-SmokeGateScenarioTimeoutSeconds -Config 'tournament_season_smoke.yaml') '整季冒烟:5 局战斗加 BO3 局间换阵'
        Assert-Equal 1200 (Get-SmokeGateScenarioTimeoutSeconds -Config 'tournament_bracket_smoke.yaml') '对阵树冒烟:5 局海选战斗'
        Assert-Equal 900 (Get-SmokeGateScenarioTimeoutSeconds -Config 'guild_smoke.yaml') '帮会冒烟:历练与帮战各一局'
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
        # 只有一步没验、或者降了级,场景照样以 *_OK 收尾、退出码 0。
        foreach ($unverified in @(
                'WARN [channel-smoke] SKIP step=C6-cooldown-reject 11s have passed since the switch'
                "INFO [guild-smoke] SKIP step4' used_this_week=3"
                'INFO [tournament-registration] PASS step=T3-low-level-create skipped: min_level=0 turns the level check off'
                'INFO GUILD_ECONOMY_SMOKE_OK mode=degraded guild_id=7'
                'INFO CHANNEL_SMOKE_OK player_id=1 cooldown_reject=skipped cooldown_switch_back=checked')) {
            Assert-Equal 'SKIP' (Get-SmokeGateScenarioOutcome -TimedOut $false -ExitCode 0 -Output "INFO login ok`n$unverified`nINFO SOME_SMOKE_OK") "没验的一步:$unverified"
            Assert-Equal $unverified (Get-SmokeGateScenarioFailureLine -Output "INFO login ok`n$unverified`nINFO SOME_SMOKE_OK") '汇总给出没验的那一步'
        }
        Assert-Equal 'PASS' (Get-SmokeGateScenarioOutcome -TimedOut $false -ExitCode 0 -Output "WARN Write skipped: no active connection`nINFO GUILD_ECONOMY_SMOKE_OK mode=full") '断线时没写出去的包不是跳过的步骤'
        $failure = Get-SmokeGateScenarioFailureLine -Output "2026-12-10T11:00:00 INFO login ok`n2026-12-10T11:00:05 ERROR GUILD_SMOKE_ACTIVITIES_FAIL step=S1 reason=same-game-day-rerun account=robot_9216`nlater line"
        Assert-Match $failure '^2026-12-10T11:00:05 ERROR GUILD_SMOKE_ACTIVITIES_FAIL step=S1' '取第一条 *_FAIL 行'
        Assert-Equal '' (Get-SmokeGateScenarioFailureLine -Output 'no marker here') '没有标记行返回空串'
    }
    Test-Case 'guild-smoke 派生配置:只换活动段四个账号和经济段两个账号,六个互不相同' {
        $baseText = Get-Content -LiteralPath (Join-Path $robotEtcDir 'guild_smoke.yaml') -Raw
        $derived = New-SmokeGateGuildSmokeConfigText -BaseText $baseText -RunTag '1765385074123'
        Assert-Match $derived '(?m)^\s*activity_accounts: \[robot_9217653850741230, robot_9217653850741231, robot_9217653850741232, robot_9217653850741233\]' '活动段换成了带本次标记的四个账号'
        Assert-Match $derived '(?m)^\s*economy_leader: robot_9217653850741234\b' '经济段帮主'
        Assert-Match $derived '(?m)^\s*economy_member: robot_9217653850741235\b' '经济段成员'
        $accountLine = '(?m)^\s*(?:activity_accounts|economy_leader|economy_member):.*$'
        Assert-Equal ($baseText -replace $accountLine, '') ($derived -replace $accountLine, '') '其余内容逐字不变'
        Assert-Equal 3 @([regex]::Matches($derived, $accountLine) | Where-Object { $_.Value.Contains('#') }).Count '三行的行尾注释都还在'
        foreach ($key in 'activity_accounts', 'economy_leader', 'economy_member') {
            $threw = $false
            try { New-SmokeGateGuildSmokeConfigText -BaseText ($baseText -replace "(?m)^\s*${key}:.*$", '') -RunTag '1' | Out-Null } catch { $threw = $true }
            Assert-Equal $true $threw "找不到 $key 行就报错,不悄悄用回固定账号"
        }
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
