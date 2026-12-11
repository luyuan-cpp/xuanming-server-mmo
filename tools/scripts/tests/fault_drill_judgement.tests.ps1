#requires -Version 7
<#
.SYNOPSIS
    故障演练脚本(tools/scripts/fault_drill_*.ps1)判定逻辑的契约测试:喂样例日志与机器人结果,不起服、不杀进程。
.DESCRIPTION
    被测的是 tools/scripts/lib/fault_drill_common.ps1 里的判定函数,以及读日志、读阶段文件这几个只碰文件的辅助
    (在独立临时目录里跑,不碰真实的 run/)。另有两条不喂样例的用例:
      * 三个演练脚本与共用库语法解析无错;
      * 判定认的日志原文、机器人写的阶段文件名,仍然原样出现在对应的 Go 源码里。样例日志是照源码抄的,
        源码改了措辞而这里不跟着改,演练会在实跑时才判红或判「没走到」。
    设计见 docs/design/smoke-only-defect-gates.md 第 7 节 C。
.EXAMPLE
    pwsh -NoProfile -File tools/scripts/tests/fault_drill_judgement.tests.ps1
#>
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"
. "$PSScriptRoot/../lib/fault_drill_common.ps1"

$repoRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../..'))
$testRoot = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-fault-drill-tests-' + [guid]::NewGuid().ToString('N'))
$baseTime = [DateTimeOffset]::Parse('2026-12-11T01:00:00.000-05:00', [Globalization.CultureInfo]::InvariantCulture)
# 2^62 + 1:按浮点数读会丢掉末位。永久 ID 是 63 位的,判定全程按十进制字符串比对。
$playerId = '4611686018427387905'

# 一行 go-zero 日志,时刻 = 基准时刻 + Seconds。与 Go 的 encoding/json 一样把 > < & 写成 Unicode 转义。
function New-DrillLogLine {
    param([Parameter(Mandatory)][double]$Seconds, [Parameter(Mandatory)][string]$Content, [string]$Level = 'info')
    $stamp = $baseTime.AddSeconds($Seconds).ToString('yyyy-MM-ddTHH:mm:ss.fffzzz', [Globalization.CultureInfo]::InvariantCulture)
    '{"@timestamp":"' + $stamp + '","caller":"logic/sample.go:1","content":' + (ConvertTo-Json -InputObject $Content -EscapeHandling EscapeHtml) + ',"level":"' + $Level + '"}'
}
function Get-DrillEvent {
    param([string[]]$Lines)
    @(ConvertTo-FaultDrillLogEvent -Lines $Lines)
}
# 机器人的结果文件与脚本读到的一样,都是 JSON 文本解出来的对象。
function New-EnterResult {
    param([bool]$Entered = $true, [int[]]$Tips = @(), [bool]$SawEnterSceneFailed = $false, [int]$ElapsedMs = 412)
    @{ player_id = [long]$playerId; sent_at_ms = 1; elapsed_ms = $ElapsedMs; entered = $Entered; tips = $Tips
        enter_scene_failed_tip = 4242; saw_enter_scene_failed = $SawEnterSceneFailed } | ConvertTo-Json | ConvertFrom-Json
}

# ---- 样例日志(照 Go 源码里的格式串) ----
$ownerReplaced = "[OwnerReplaced] Location owner process was replaced by a new process reusing its node id and the reentry barrier elapsed; treating as unowned: player=$playerId zone=1 node=1 scene=1001 owner_epoch=3 gate_zone=1 target_zone=1"
$ownerDead = "Location owner node confirmed dead and reentry barrier elapsed; treating as unowned: player=$playerId dead_zone=1 dead_node=1 scene=1001"
$barrierStartsNow = "[OwnerReplaced] holder instance is gone from etcd while node 1 is now registered by instance scene-new; reentry barrier 20s starts now: player=$playerId zone=1 holder_instance=scene-old owner_epoch=3 suppressed=0"
$barrierRejected = "EnterGame apply session failed [PlayerId=$playerId]: rpc error: code = Unavailable desc = location owner process was replaced by a new process reusing its node id; reentry barrier not elapsed, retry"
$failureTip = "EnterGame failure tip sent [PlayerId=$playerId session=77 stage=apply-session gate=1 tip=4242]"
$enterComplete = "EnterGame complete (decision=1) playerId=$playerId"
$orphaned = "GateSweeper: orphaned ONLINE session -> DISCONNECTING player=$playerId session=77 dead_gate_instance=gate-old"
$holderWaiting = "LeaseMonitor: waiting for location holder to release player=$playerId; claim retained for retry: rpc error: code = FailedPrecondition desc = holder release pending"
$leaseExpired = "LeaseMonitor: lease expired player=$playerId session=77 version=5 gate=1 scene=1001"
function New-PendingLine {
    param([double]$Seconds, [int]$Round)
    New-DrillLogLine $Seconds "[enter-session] previous session cleanup is still pending, waiting before redoing the commit: player=$playerId session=78 wait=200ms round=$Round/5"
}
function New-StartedLine {
    param([double]$Seconds, [string]$BattleId)
    New-DrillLogLine $Seconds "[gather] Battle started successfully battle=$BattleId mode=MATCH_MODE_PVE_SOLO config=1 node=1 members=[$playerId] elapsed=35ms"
}
function New-AbortedLine {
    param([double]$Seconds, [string]$BattleId, [string]$Instance = 'battle-old')
    New-DrillLogLine $Seconds "battle aborted early because its executing instance is gone: battle_id=$BattleId instance=$Instance endpoint=127.0.0.1:20010"
}
function New-ConfirmedLine {
    param([double]$Seconds, [string]$Instance = 'battle-old')
    New-DrillLogLine $Seconds "battle instance $Instance confirmed gone: seen gone twice, 30.4s apart, without an answer in between; its unfinished battles are aborted"
}
function New-Finished {
    param([string]$BattleId)
    "{`"battle_id`":$BattleId,`"round`":2,`"voided`":1}" | ConvertFrom-Json
}

try {
    # ------------------------------------------------------------------------------------------------------------
    # 读日志
    # ------------------------------------------------------------------------------------------------------------
    Test-Case '日志解码:content 里被转义的 > 解回原文,时刻带时区' {
        $line = New-DrillLogLine 5 $orphaned
        Assert-NotMatch $line '->' '样例行与 go-zero 的输出一样,箭头在原文里是转义序列'
        $decoded = @(Get-DrillEvent @($line))
        Assert-Equal 1 $decoded.Count '一行一个事件'
        Assert-Equal $orphaned $decoded[0].Content '解码后是日志原文'
        Assert-Equal 'info' $decoded[0].Level '级别'
        Assert-True ($decoded[0].Time -eq $baseTime.AddSeconds(5)) -Because '时刻按偏移量解析'
    }
    Test-Case '日志解码:不是 JSON 的行保留原文且没有时刻,空行丢弃' {
        $decoded = @(Get-DrillEvent @('panic: runtime error: index out of range', '', '   ', '{"content": broken', 'goroutine 1 [running]:'))
        Assert-Equal 3 $decoded.Count '空行不产生事件'
        Assert-Equal 'panic: runtime error: index out of range' $decoded[0].Content 'panic 行原样保留'
        Assert-True ($null -eq $decoded[0].Time) -Because '非 JSON 行没有时刻'
        Assert-Equal '{"content": broken' $decoded[1].Content '坏掉的 JSON 行也原样保留'
    }
    Test-Case '按时间窗与正则筛事件:窗口外的丢掉,没有时刻的行不按时间筛' {
        $logEvents = Get-DrillEvent @((New-DrillLogLine 1 'alpha'), (New-DrillLogLine 10 'alpha late'), (New-DrillLogLine 20 'beta'), 'alpha raw line')
        $picked = @(Select-FaultDrillLogEvent -Events $logEvents -Pattern '^alpha' -Since $baseTime.AddSeconds(5) -Until $baseTime.AddSeconds(15))
        Assert-Equal 'alpha late|alpha raw line' (($picked | ForEach-Object Content) -join '|') '只剩窗口内的一条与没有时刻的一条'
    }
    Test-Case '通用判红:panic、fatal error、MySQL 1792/1364/1213、C++ 断言;不相干的行不红' {
        $red = @(Get-FaultDrillGenericRed -Events (Get-DrillEvent @(
                    'panic: runtime error: invalid memory address',
                    (New-DrillLogLine 1 'insert failed: Error 1213 (40001): Deadlock found when trying to get lock' 'error'),
                    (New-DrillLogLine 2 'Error 1364 (HY000): Field x has no default value' 'error'),
                    'F1211 01:00:00.000000 1 node.cpp:10] Check failed: entity != entt::null',
                    'fatal error: concurrent map writes')))
        Assert-Equal 5 $red.Count '五行都判红'
        $quiet = @(Get-FaultDrillGenericRed -Events (Get-DrillEvent @(
                    (New-DrillLogLine 1 'do not panic here'),
                    (New-DrillLogLine 2 'Error 12130 is not a deadlock'),
                    (New-DrillLogLine 3 'request failed: context deadline exceeded' 'error'))))
        Assert-Equal 0 $quiet.Count '普通的错误日志不在这条最小判红里'
    }
    Test-Case '读一个实例的日志:归档与当前文件都读,更早一轮的归档略过,正在被写的文件也读得出' {
        $root = Join-Path $testRoot 'logs'
        $logDir = Join-Path $root 'run/logs/go_services'
        $oldRound = Join-Path $logDir 'archive/20261211-005000-000'
        $thisRound = Join-Path $logDir 'archive/20261211-010030-000'
        New-Item -ItemType Directory -Force -Path $oldRound, $thisRound, (Join-Path $root 'run/pids') | Out-Null
        Set-Content -LiteralPath (Join-Path $root 'run/pids/go_services.pid.json') -Value '{"z1_login":{"Pid":999999,"Port":53000},"match":{"Pid":999997,"Port":50500}}'
        Set-Content -LiteralPath (Join-Path $oldRound 'z1_login.stdout.log') -Value (New-DrillLogLine 100 'EnterGame from an older round')
        Set-Content -LiteralPath (Join-Path $thisRound 'z1_login.stdout.log') -Value @((New-DrillLogLine -30 'EnterGame before the drill'), (New-DrillLogLine 10 'EnterGame before the restart'))
        # 归档文件保留它最后一次被写的时刻:更早一轮的那份早于演练开始,据此整份略过。
        [IO.File]::SetLastWriteTime((Join-Path $oldRound 'z1_login.stdout.log'), $baseTime.LocalDateTime.AddMinutes(-10))
        [IO.File]::SetLastWriteTime((Join-Path $thisRound 'z1_login.stdout.log'), $baseTime.LocalDateTime.AddSeconds(30))
        $current = Join-Path $logDir 'z1_login.stdout.log'
        $writer = [IO.FileStream]::new($current, [IO.FileMode]::Create, [IO.FileAccess]::Write, [IO.FileShare]::Read)
        try {
            $bytes = [Text.Encoding]::UTF8.GetBytes((New-DrillLogLine 40 'EnterGame after the restart') + "`n" + (New-DrillLogLine 41 'unrelated line') + "`n")
            $writer.Write($bytes, 0, $bytes.Length)
            $writer.Flush()
            $context = [pscustomobject]@{ Root = $root; Zone = 1; Zones = @(1) }
            $service = Get-FaultDrillService $context 'login'
            Assert-Equal 'z1_login' $service.Key '多区时按区的服务用 z<区>_<名> 作实例键'
            Assert-Equal 53000 $service.Port '端口取自 PID 记录'
            Assert-True ($null -eq $service.Process) -Because '记录里的进程不存在时不当它活着'
            Assert-Equal 'match' (Get-FaultDrillService $context 'match').Key '全局服务用裸服务名'
            $read = @(Get-FaultDrillLogEvent $context -Name login -Since $baseTime -Contains 'EnterGame')
            Assert-Equal 'EnterGame before the restart|EnterGame after the restart' (($read | ForEach-Object Content) -join '|') '归档在前、当前在后;更早一轮与时间窗之前的不要'
        } finally {
            $writer.Dispose()
        }
    }
    Test-Case '读阶段文件:19 位的玩家号不丢精度;机器人先退出了就报错并指到它的输出' {
        $phaseDir = Join-Path $testRoot 'phase'
        New-Item -ItemType Directory -Force -Path $phaseDir | Out-Null
        Set-Content -LiteralPath (Join-Path $phaseDir 'hold.ready.json') -Value "{`"at_ms`":1,`"player_id`":$playerId}"
        $leg = [pscustomobject]@{ Label = 'hold'; PhaseDir = $phaseDir; Log = 'hold.robot.stdout.log'; Process = [pscustomobject]@{ HasExited = $true; ExitCode = 1 } }
        Assert-Equal $playerId ([string](Wait-FaultDrillPhase -Leg $leg -Name 'hold.ready' -TimeoutSeconds 1).player_id) '玩家号逐位一致'
        Assert-True ($null -eq (Read-FaultDrillPhase $leg 'enter.result')) -Because '没写出来的阶段文件读成空'
        $message = ''
        try { $null = Wait-FaultDrillPhase -Leg $leg -Name 'enter.armed' -TimeoutSeconds 1 } catch { $message = $_.Exception.Message }
        Assert-Match $message "exited with code 1 before reaching phase 'enter.armed'; see hold.robot.stdout.log" '机器人先退出时不空等到超时'
    }
    Test-Case '注册中心输出解析:两种字段写法都认,没有键时是空' {
        $encode = { param($text) [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($text)) }
        $json = '{"header":{"revision":9},"kvs":[{"key":"a","value":"' + (& $encode '{"node_uuid":"battle-old","node_id":1,"endpoint":{"ip":"127.0.0.1","port":20010}}') +
            '"},{"key":"b","value":"' + (& $encode '{"nodeUuid":"battle-new","nodeId":2,"endpoint":{"port":20010}}') + '"}],"count":2}'
        $nodes = @(ConvertFrom-FaultDrillEtcdNodeList -Json $json)
        Assert-Equal 'battle-old:1:20010|battle-new:2:20010' (($nodes | ForEach-Object { "$($_.Uuid):$($_.NodeId):$($_.Port)" }) -join '|') '两条注册'
        Assert-Equal 0 @(ConvertFrom-FaultDrillEtcdNodeList -Json '{"header":{"revision":9}}').Count '没有键时输出里没有 kvs'
        Assert-Equal 0 @(ConvertFrom-FaultDrillEtcdNodeList -Json '').Count '空输出'
    }

    # ------------------------------------------------------------------------------------------------------------
    # 场景 1:强杀场景服与 scene_manager 后第一次进场
    # ------------------------------------------------------------------------------------------------------------
    Test-Case '场景 1 通过:一次进场成功,scene_manager 走了「原节点号被新进程顶替」的放行' {
        $verdict = Get-FaultDrillSceneRestartVerdict -PlayerId $playerId -EnterResult (New-EnterResult) -EnterExitCode 0 `
            -LoginEvents (Get-DrillEvent @(New-DrillLogLine 2 $enterComplete)) -SceneManagerEvents (Get-DrillEvent @(New-DrillLogLine 1 $ownerReplaced))
        Assert-Equal 'pass' $verdict.Outcome "判定(原因:$($verdict.Reasons -join ' / '))"
        Assert-Equal 0 (Get-FaultDrillExitCode $verdict.Outcome) '退出码'
        Assert-Equal 'owner-replaced' $verdict.Facts.path '走到了要演练的路径'
        Assert-Equal 412 $verdict.Facts.enter_elapsed_ms '进场耗时带进结果'
    }
    Test-Case '场景 1 失败(12-09 的事故):进场被再入屏障挡下,客户端收到进入场景失败的提示' {
        $verdict = Get-FaultDrillSceneRestartVerdict -PlayerId $playerId -EnterResult (New-EnterResult -Entered $false -Tips 4242 -SawEnterSceneFailed $true) -EnterExitCode 1 `
            -LoginEvents (Get-DrillEvent @((New-DrillLogLine 1 $barrierRejected 'error'), (New-DrillLogLine 2 $failureTip))) `
            -SceneManagerEvents (Get-DrillEvent @(New-DrillLogLine 1 $barrierStartsNow))
        Assert-Equal 'fail' $verdict.Outcome '判定'
        Assert-Equal 1 (Get-FaultDrillExitCode $verdict.Outcome) '退出码'
        $reasons = $verdict.Reasons -join "`n"
        Assert-Match $reasons 'did not enter the scene' '第一次进场没成'
        Assert-Match $reasons 'received the enter-scene-failed tip 4242' '提示码取自机器人的结果文件'
        Assert-Match $reasons 'login saw a reentry barrier rejection' 'login 日志里的屏障拒绝'
        Assert-Match $reasons 'login pushed a failure tip' 'login 推了失败提示'
        Assert-Match $reasons 'started the reentry barrier at the first enter' '屏障从第一次进场才起算(修复前的行为)'
    }
    Test-Case '场景 1 没走到:新场景服没拿回原节点号(走了节点判死的放行),退出码 2' {
        $verdict = Get-FaultDrillSceneRestartVerdict -PlayerId $playerId -EnterResult (New-EnterResult) -EnterExitCode 0 `
            -LoginEvents (Get-DrillEvent @(New-DrillLogLine 2 $enterComplete)) -SceneManagerEvents (Get-DrillEvent @(New-DrillLogLine 1 $ownerDead))
        Assert-Equal 'inconclusive' $verdict.Outcome '判定'
        Assert-Equal 2 (Get-FaultDrillExitCode $verdict.Outcome) '退出码'
        Assert-Equal 'owner-dead' $verdict.Facts.path '路径'
    }
    Test-Case '场景 1 没走到:位置早就被清掉了,scene_manager 没有放行日志' {
        $verdict = Get-FaultDrillSceneRestartVerdict -PlayerId $playerId -EnterResult (New-EnterResult) -EnterExitCode 0 `
            -LoginEvents (Get-DrillEvent @(New-DrillLogLine 2 $enterComplete)) -SceneManagerEvents @()
        Assert-Equal 'inconclusive' $verdict.Outcome '判定'
        Assert-Equal 'none' $verdict.Facts.path '路径'
    }
    Test-Case '场景 1:别的玩家的日志不算数(玩家号是另一个号的前缀也不算)' {
        $other = "${playerId}7"
        $verdict = Get-FaultDrillSceneRestartVerdict -PlayerId $playerId -EnterResult (New-EnterResult) -EnterExitCode 0 `
            -LoginEvents (Get-DrillEvent @((New-DrillLogLine 1 "EnterGame apply session failed [PlayerId=$other]: rpc error: code = Unavailable desc = busy" 'error'),
                (New-DrillLogLine 2 "EnterGame failure tip sent [PlayerId=$other session=9 stage=apply-session gate=1 tip=4242]"))) `
            -SceneManagerEvents (Get-DrillEvent @(New-DrillLogLine 1 ($ownerReplaced -replace "player=$playerId", "player=$other")))
        Assert-Equal 'inconclusive' $verdict.Outcome "别人的失败不算我们的失败,别人的放行也不算我们走到了(原因:$($verdict.Reasons -join ' / '))"
        Assert-Equal 'none' $verdict.Facts.path '路径'
    }
    Test-Case '场景 1 失败:机器人腿超时、没留下结果文件' {
        $verdict = Get-FaultDrillSceneRestartVerdict -PlayerId $playerId -EnterResult $null -EnterExitCode $null `
            -LoginEvents @() -SceneManagerEvents (Get-DrillEvent @(New-DrillLogLine 1 $ownerReplaced))
        Assert-Equal 'fail' $verdict.Outcome '判定'
        $reasons = $verdict.Reasons -join "`n"
        Assert-Match $reasons 'left no result file' '没有结果文件'
        Assert-Match $reasons 'timed out' '超时'
    }

    # ------------------------------------------------------------------------------------------------------------
    # 场景 3:网关崩溃后,卡在孤儿会话租约到期清理的那一刻重登
    # ------------------------------------------------------------------------------------------------------------
    Test-Case '场景 3 通过:login 等过「上一条会话还在清理」之后进场成功;清理窗口约 2 秒' {
        $verdict = Get-FaultDrillGateOrphanLeaseVerdict -PlayerId $playerId -EnterResult (New-EnterResult -ElapsedMs 2350) -EnterExitCode 0 `
            -LoginEvents (Get-DrillEvent @((New-PendingLine 30.2 1), (New-PendingLine 30.4 2), (New-PendingLine 30.8 3), (New-DrillLogLine 32.3 $enterComplete))) `
            -LocatorEvents (Get-DrillEvent @((New-DrillLogLine 0 $orphaned), (New-DrillLogLine 30.1 $holderWaiting), (New-DrillLogLine 32.2 $leaseExpired)))
        Assert-Equal 'pass' $verdict.Outcome "判定(原因:$($verdict.Reasons -join ' / '))"
        Assert-Equal 3 $verdict.Facts.pending_rounds '等了三轮'
        Assert-Equal 2.1 $verdict.Facts.cleanup_window_s '清理窗口'
        Assert-Equal 2350 $verdict.Facts.enter_elapsed_ms '进场耗时'
    }
    Test-Case '场景 3 失败(12-10 §6.2):等满五轮清理还没完,进场被拒;清理窗口 31 秒说明第一次重试没被提前' {
        $verdict = Get-FaultDrillGateOrphanLeaseVerdict -PlayerId $playerId -EnterResult (New-EnterResult -Entered $false -Tips 4242 -SawEnterSceneFailed $true) -EnterExitCode 1 `
            -LoginEvents (Get-DrillEvent @((New-PendingLine 30.2 1), (New-PendingLine 30.4 2), (New-PendingLine 30.8 3), (New-PendingLine 31.6 4), (New-PendingLine 33.2 5),
                (New-DrillLogLine 35.2 "EnterGame apply session failed [PlayerId=$playerId]: previous session cleanup is still pending" 'error'), (New-DrillLogLine 35.3 $failureTip))) `
            -LocatorEvents (Get-DrillEvent @((New-DrillLogLine 30.1 $holderWaiting), (New-DrillLogLine 61.1 $leaseExpired)))
        Assert-Equal 'fail' $verdict.Outcome '判定'
        $reasons = $verdict.Reasons -join "`n"
        Assert-Match $reasons 'received the enter-scene-failed tip' '客户端收到了提示'
        Assert-Match $reasons 'login rejected the enter' 'login 记了进场失败'
        Assert-Match $reasons "no 'EnterGame complete' line after it" '等过之后没有成功'
        Assert-Equal 5 $verdict.Facts.pending_rounds '等满五轮'
        Assert-Equal 31 $verdict.Facts.cleanup_window_s '清理窗口'
    }
    Test-Case '场景 3 没走到:EnterGame 没落在清理窗口里(login 没有等待日志),退出码 2' {
        $verdict = Get-FaultDrillGateOrphanLeaseVerdict -PlayerId $playerId -EnterResult (New-EnterResult) -EnterExitCode 0 `
            -LoginEvents (Get-DrillEvent @(New-DrillLogLine 33 $enterComplete)) -LocatorEvents (Get-DrillEvent @(New-DrillLogLine 32.2 $leaseExpired))
        Assert-Equal 'inconclusive' $verdict.Outcome '判定'
        Assert-Equal 2 (Get-FaultDrillExitCode $verdict.Outcome) '退出码'
        Assert-Equal 0 $verdict.Facts.pending_rounds '没有等待日志'
        Assert-True (-not $verdict.Facts.ContainsKey('cleanup_window_s')) -Because '没有「等持有者释放」这一步时不报清理窗口'
    }
    Test-Case '场景 3:等待日志之前的 EnterGame complete(更早那次登录)不算成功' {
        $verdict = Get-FaultDrillGateOrphanLeaseVerdict -PlayerId $playerId -EnterResult (New-EnterResult) -EnterExitCode 0 `
            -LoginEvents (Get-DrillEvent @((New-DrillLogLine -200 $enterComplete), (New-PendingLine 30.2 1))) -LocatorEvents @()
        Assert-Equal 'fail' $verdict.Outcome '判定'
        Assert-Match ($verdict.Reasons -join "`n") "no 'EnterGame complete' line after it" '原因'
    }

    # ------------------------------------------------------------------------------------------------------------
    # 场景 2:强杀战斗服(可同时重启 match)。就绪时刻 = 基准 + 40 秒。
    # ------------------------------------------------------------------------------------------------------------
    $readyAt = $baseTime.AddSeconds(40)
    Test-Case '场景 2 建房后·通过:持有的局在期限内被确认并作废,随后开出新局并打完' {
        $verdict = Get-FaultDrillBattleCrashVerdict -Point after -MatchRestarted $false -RobotExitCode 0 -Finished (New-Finished 9002) -HeldBattleId '9001' -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @((New-StartedLine 0 9001), (New-ConfirmedLine 95), (New-AbortedLine 95.2 9001), (New-StartedLine 101 9002)))
        Assert-Equal 'pass' $verdict.Outcome "判定(原因:$($verdict.Reasons -join ' / '))"
        Assert-Equal 'after' $verdict.Facts.landed '落点'
        Assert-Equal '9001' $verdict.Facts.aborted_battle_id '被作废的局'
        Assert-Equal 'battle-old' $verdict.Facts.instance '被确认已不在的实例'
        Assert-Equal '30.4s' $verdict.Facts.confirm_gap '两次观察的间隔'
        Assert-Equal 55.2 $verdict.Facts.abort_after_ready_s '就绪到作废'
        Assert-Equal 75 $verdict.Facts.abort_limit_s '期限'
        Assert-Equal 5.8 $verdict.Facts.requeue_s '作废到新局开战'
        Assert-Equal '9002' $verdict.Facts.finished_battle_id '正常打完的局'
    }
    Test-Case '场景 2 建房后·失败(12-10 的事故):这一局没人作废,冻到权威截止,机器人到时限' {
        $verdict = Get-FaultDrillBattleCrashVerdict -Point after -MatchRestarted $false -RobotExitCode $null -Finished $null -HeldBattleId '9001' -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @(New-StartedLine 0 9001))
        Assert-Equal 'fail' $verdict.Outcome '判定'
        Assert-Equal 'after' $verdict.Facts.landed '机器人拿到过直连,落点就是建房后'
        $reasons = $verdict.Reasons -join "`n"
        Assert-Match $reasons 'battle\(s\) 9001 started but neither finished normally nor were aborted early' '开了战却没有收场'
        Assert-Match $reasons 'the battle robot leg timed out' '机器人超时'
        Assert-Match $reasons 'held battle 9001 .* never aborted it early' '持有的局没被作废'
    }
    Test-Case '场景 2 建房后·失败:作废晚于期限' {
        $verdict = Get-FaultDrillBattleCrashVerdict -Point after -MatchRestarted $false -RobotExitCode 0 -Finished (New-Finished 9002) -HeldBattleId '9001' -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @((New-StartedLine 0 9001), (New-ConfirmedLine 129.8), (New-AbortedLine 130 9001), (New-StartedLine 135 9002)))
        Assert-Equal 'fail' $verdict.Outcome '判定'
        Assert-Match ($verdict.Reasons -join "`n") 'aborted early 90s after the restarted servers were ready, limit 75s' '原因带实测值与期限'
    }
    Test-Case '场景 2 失败:作废后迟迟开不出新局(死实例的注册还在被选中)' {
        $verdict = Get-FaultDrillBattleCrashVerdict -Point after -MatchRestarted $false -RobotExitCode 0 -Finished (New-Finished 9002) -HeldBattleId '9001' -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @((New-StartedLine 0 9001), (New-ConfirmedLine 90), (New-AbortedLine 90 9001), (New-StartedLine 180 9002)))
        Assert-Equal 'fail' $verdict.Outcome '判定'
        Assert-Match ($verdict.Reasons -join "`n") 'needed 90s after the abort to start a new battle, limit 60s' '原因'
    }
    Test-Case '场景 2 建房中·落在建房中:被作废的局没有开战成功的记录;match 也重启时期限加上工作租约' {
        $logEvents = Get-DrillEvent @((New-ConfirmedLine 189.9), (New-AbortedLine 190 9001), (New-StartedLine 196 9002))
        $restarted = Get-FaultDrillBattleCrashVerdict -Point during -MatchRestarted $true -RobotExitCode 0 -Finished (New-Finished 9002) -ReadyAt $readyAt -MatchEvents $logEvents
        Assert-Equal 'pass' $restarted.Outcome "match 也重启:150 秒在 195 秒的期限内(原因:$($restarted.Reasons -join ' / '))"
        Assert-Equal 'during' $restarted.Facts.landed '落点'
        Assert-Equal 195 $restarted.Facts.abort_limit_s '期限 = 75 + 工作租约 120'
        $kept = Get-FaultDrillBattleCrashVerdict -Point during -MatchRestarted $false -RobotExitCode 0 -Finished (New-Finished 9002) -ReadyAt $readyAt -MatchEvents $logEvents
        Assert-Equal 'fail' $kept.Outcome 'match 没重启时同样的 150 秒超了 75 秒的期限'
        Assert-Match ($kept.Reasons -join "`n") 'limit 75s' '原因'
    }
    Test-Case '场景 2 建房中·落在建房前:成局干净失败回队,就绪后很快开出一局,没有局被作废' {
        $verdict = Get-FaultDrillBattleCrashVerdict -Point during -MatchRestarted $false -RobotExitCode 0 -Finished ('{"battle_id":9003,"round":1,"voided":0}' | ConvertFrom-Json) -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @(New-StartedLine 52 9003))
        Assert-Equal 'pass' $verdict.Outcome "判定(原因:$($verdict.Reasons -join ' / '))"
        Assert-Equal 'before' $verdict.Facts.landed '落点如实报成建房前'
        Assert-Equal 12 $verdict.Facts.start_after_ready_s '就绪到开战'
    }
    Test-Case '场景 2 建房中·落在建房后:没有持有的局,按被作废的那一局判' {
        $verdict = Get-FaultDrillBattleCrashVerdict -Point during -MatchRestarted $false -RobotExitCode 0 -Finished (New-Finished 9002) -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @((New-StartedLine 5 9001), (New-ConfirmedLine 100), (New-AbortedLine 100.3 9001), (New-StartedLine 104 9002)))
        Assert-Equal 'pass' $verdict.Outcome "判定(原因:$($verdict.Reasons -join ' / '))"
        Assert-Equal 'after' $verdict.Facts.landed '落点'
    }
    Test-Case '场景 2 建房前·失败:就绪后迟迟开不出一局' {
        $verdict = Get-FaultDrillBattleCrashVerdict -Point before -MatchRestarted $false -RobotExitCode 0 -Finished ('{"battle_id":9003,"round":1,"voided":0}' | ConvertFrom-Json) -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @(New-StartedLine 140 9003))
        Assert-Equal 'fail' $verdict.Outcome '判定'
        Assert-Match ($verdict.Reasons -join "`n") 'first battle started 100s after the restarted servers were ready, limit 60s' '原因'
    }
    Test-Case '场景 2 失败:match 撤回了已确认的结论;作废没有对应的确认;打完的局被作废或没有开战记录' {
        $withdrawn = Get-FaultDrillBattleCrashVerdict -Point after -MatchRestarted $false -RobotExitCode 0 -Finished (New-Finished 9002) -HeldBattleId '9001' -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @((New-StartedLine 0 9001), (New-ConfirmedLine 95), (New-AbortedLine 95.2 9001), (New-StartedLine 101 9002),
                (New-DrillLogLine 120 'battle instance battle-old answered after it was confirmed gone; both observations were wrong' 'error')))
        Assert-Match ($withdrawn.Reasons -join "`n") 'withdrew a confirmed-gone verdict' '撤回确认'
        $unconfirmed = Get-FaultDrillBattleCrashVerdict -Point after -MatchRestarted $false -RobotExitCode 0 -Finished (New-Finished 9002) -HeldBattleId '9001' -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @((New-StartedLine 0 9001), (New-ConfirmedLine 95 'some-other-instance'), (New-AbortedLine 95.2 9001), (New-StartedLine 101 9002)))
        Assert-Match ($unconfirmed.Reasons -join "`n") "no 'confirmed gone' line for instance battle-old" '作废之前没有这个实例的确认'
        $both = Get-FaultDrillBattleCrashVerdict -Point during -MatchRestarted $false -RobotExitCode 0 -Finished (New-Finished 9001) -ReadyAt $readyAt `
            -MatchEvents (Get-DrillEvent @((New-StartedLine 0 9001), (New-ConfirmedLine 95), (New-AbortedLine 95.2 9001)))
        Assert-Match ($both.Reasons -join "`n") 'battle 9001 finished normally on the client but match aborted it early' '同一局不能既打完又被作废'
        $unknown = Get-FaultDrillBattleCrashVerdict -Point before -MatchRestarted $false -RobotExitCode 0 -Finished (New-Finished 9009) -ReadyAt $readyAt -MatchEvents @()
        Assert-Match ($unknown.Reasons -join "`n") "no 'Battle started successfully' line for the finished battle 9009" '打完的局在 match 日志里要有开战记录'
    }
    Test-Case '场景 2 总判定:全部通过才通过,原因带上是哪一格,落点逐格列出' {
        $pass = New-FaultDrillVerdict -Facts @{ landed = 'after' }
        $landedBefore = New-FaultDrillVerdict -Facts @{ landed = 'before' }
        $aborted = New-FaultDrillVerdict -Failures @('drill aborted: robot leg timed out')
        $allGood = Get-FaultDrillBattleCrashSummary -CellResults @(
            [pscustomobject]@{ Point = 'during'; MatchRestart = $false; Verdict = $landedBefore }, [pscustomobject]@{ Point = 'after'; MatchRestart = $true; Verdict = $pass })
        Assert-Equal 'pass' $allGood.Outcome '两格都过'
        Assert-Equal 'during/match-kept:before,after/match-restarted:after' $allGood.Facts.landed '请求 during 落在 before 如实报出,不判失败'
        Assert-Equal 2 $allGood.Facts.passed '通过格数'
        $oneBad = Get-FaultDrillBattleCrashSummary -CellResults @(
            [pscustomobject]@{ Point = 'after'; MatchRestart = $false; Verdict = $pass }, [pscustomobject]@{ Point = 'after'; MatchRestart = $true; Verdict = $aborted })
        Assert-Equal 'fail' $oneBad.Outcome '一格失败整体失败'
        Assert-Match ($oneBad.Reasons -join "`n") '^\[after/match-restarted\] drill aborted: robot leg timed out$' '原因指到格子'
        Assert-Equal 'after/match-kept:after,after/match-restarted:unknown' $oneBad.Facts.landed '中途失败的格子落点未知'
        Assert-Equal 'fail' (Get-FaultDrillBattleCrashSummary -CellResults @()).Outcome '一格都没选不算通过'
    }

    # ------------------------------------------------------------------------------------------------------------
    # 结果行与退出码
    # ------------------------------------------------------------------------------------------------------------
    Test-Case '结果行:三种结论各一个固定前缀,事实按键名排序,失败带原因;退出码 0 / 1 / 2' {
        $pass = New-FaultDrillVerdict -Facts @{ path = 'owner-replaced'; enter_elapsed_ms = 412 }
        Assert-Equal 'FAULT_DRILL_PASS scenario=scene-restart player_id=7 enter_elapsed_ms=412 path=owner-replaced' (Format-FaultDrillResultLine -Scenario 'scene-restart' -Verdict $pass -Extra @{ player_id = 7 }) '通过'
        $fail = New-FaultDrillVerdict -Failures @('first', 'second') -Inconclusive @('third')
        Assert-Equal 'FAULT_DRILL_FAIL scenario=x reasons=first || second || third' (Format-FaultDrillResultLine -Scenario 'x' -Verdict $fail) '失败优先于没走到'
        $inconclusive = New-FaultDrillVerdict -Inconclusive @('not exercised')
        Assert-Match (Format-FaultDrillResultLine -Scenario 'x' -Verdict $inconclusive) '^FAULT_DRILL_INCONCLUSIVE scenario=x reasons=not exercised$' '没走到'
        Assert-Equal '0,1,2' ((@($pass, $fail, $inconclusive) | ForEach-Object { Get-FaultDrillExitCode $_.Outcome }) -join ',') '退出码'
    }
    Test-Case '追加通用判红:有追加就判失败,原来的原因与事实保留;没有追加原样返回' {
        $inconclusive = New-FaultDrillVerdict -Inconclusive @('not exercised') -Facts @{ path = 'none' }
        Assert-Equal 'inconclusive' (Add-FaultDrillFailure -Verdict $inconclusive -Failures @()).Outcome '没有追加'
        Assert-Equal 'inconclusive' (Add-FaultDrillFailure -Verdict $inconclusive -Failures $null).Outcome '空'
        $red = Add-FaultDrillFailure -Verdict $inconclusive -Failures @('login: panic: boom')
        Assert-Equal 'fail' $red.Outcome '判失败'
        Assert-Equal 'login: panic: boom || not exercised' ($red.Reasons -join ' || ') '原因在前,原来的保留'
        Assert-Equal 'none' $red.Facts.path '事实保留'
    }

    # ------------------------------------------------------------------------------------------------------------
    # 脚本本身与它们依赖的源码原文
    # ------------------------------------------------------------------------------------------------------------
    Test-Case '三个演练脚本与共用库语法解析无错,都点源共用库并以退出码收尾' {
        $scriptsDir = Join-Path $PSScriptRoot '..'
        foreach ($relative in @('lib/fault_drill_common.ps1', 'fault_drill_scene_restart.ps1', 'fault_drill_battle_crash.ps1', 'fault_drill_gate_orphan_lease.ps1')) {
            $path = Join-Path $scriptsDir $relative
            $tokens = $null
            $parseErrors = $null
            $null = [System.Management.Automation.Language.Parser]::ParseFile($path, [ref]$tokens, [ref]$parseErrors)
            Assert-Equal 0 @($parseErrors).Count "$relative 解析无错(首个错误:$(@($parseErrors | ForEach-Object Message) | Select-Object -First 1))"
            if ($relative -notmatch '^lib/') {
                $text = Get-Content -LiteralPath $path -Raw
                Assert-Match $text "(?m)^\. \(Join-Path \`$PSScriptRoot 'lib/fault_drill_common\.ps1'\)" "$relative 点源共用库"
                Assert-Match $text '(?m)^exit \$exitCode\s*$' "$relative 以退出码收尾"
                Assert-Match $text 'Complete-FaultDrillAbort' "$relative 中途抛错也按失败收尾"
            }
        }
    }
    Test-Case '判定认的日志原文与阶段文件名仍在对应的 Go 源码里' {
        $required = [ordered]@{
            'go/login/internal/logic/clientplayerlogin/entergamelogic.go' = @(
                'EnterGame apply session failed [PlayerId=%d]',
                'EnterGame complete (decision=%d) playerId=%d',
                'EnterGame failure tip sent [PlayerId=%d ',
                '[enter-session] previous session cleanup is still pending, waiting before redoing the commit: player=%d')
            'go/scene_manager/internal/logic/enterscenelogic.go'          = @(
                '[OwnerReplaced] Location owner process was replaced by a new process reusing its node id and the reentry barrier elapsed; treating as unowned: player=%d',
                'Location owner node confirmed dead and reentry barrier elapsed; treating as unowned: player=%d',
                'reentry barrier not elapsed')
            'go/scene_manager/internal/logic/owner_replaced.go'           = @('reentry barrier %v starts now: player=%d')
            'go/player_locator/internal/logic/gate_sweep.go'              = @('GateSweeper: orphaned ONLINE session -> DISCONNECTING player=%d')
            'go/player_locator/internal/logic/leasemonitor.go'            = @(
                'LeaseMonitor: waiting for location holder to release player=%d',
                'LeaseMonitor: lease expired player=%d')
            'go/match/internal/logic/gather.go'                           = @('[gather] Battle started successfully battle=%d')
            'go/match/internal/logic/global_instance_loss.go'             = @(
                'battle instance %s confirmed gone: seen gone twice, %s apart',
                'battle aborted early because its executing instance is gone: battle_id=%d instance=%s',
                'answered after it was confirmed gone')
            'robot/fault_drill_scenario.go'                               = @(
                '"hold.ready"', '"enter.armed"', '"enter.result"', '"battle.entered"', '"battle.queued.%d"', '"battle.direct"', '"battle.finished"',
                '"enter.go"', '"battle.go"', '"hold.stop"', '"player_id"', '"battle_id"', '"entered"', '"tips"', '"elapsed_ms"',
                '"enter_scene_failed_tip"', '"saw_enter_scene_failed"')
        }
        foreach ($relative in $required.Keys) {
            $path = Join-Path $repoRoot $relative
            Assert-True (Test-Path -LiteralPath $path) -Because "$relative 存在(挪了位置就同步改这张表)"
            $text = Get-Content -LiteralPath $path -Raw
            foreach ($needle in $required[$relative]) {
                Assert-True $text.Contains($needle) -Because "$relative 里仍有原文「$needle」;改了措辞就同步改 lib/fault_drill_common.ps1 的判定与本文件的样例"
            }
        }
    }
} finally {
    Remove-Item -LiteralPath $testRoot -Recurse -Force -ErrorAction SilentlyContinue
}

exit (Complete-TestRun -SuiteName 'fault_drill_judgement')
