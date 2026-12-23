#requires -Version 7
<#
.SYNOPSIS
    故障演练脚本共用:判定函数(纯函数)与运行期辅助。
.DESCRIPTION
    由 tools/scripts/fault_drill_scene_restart.ps1、fault_drill_battle_crash.ps1、fault_drill_gate_orphan_lease.ps1 点源。
    设计、时点怎么卡与否决的做法见 docs/design/smoke-only-defect-gates.md 第 7 节 C。

    分两部分:
      1. 判定:只吃「日志事件 + 机器人结果」,不读盘、不起服。契约测试 tools/scripts/tests/fault_drill_judgement.tests.ps1
         喂样例日志跑它们,任何环境都能跑。
      2. 运行期:杀进程、读注册中心、重启、起机器人腿、读日志。只面向本机回环环境(start_game.ps1 起的那一套)。

    退出码(三个脚本一致):0 = 期望全部成立;1 = 期望被违反、超时或环境没备好;2 = 没走到要演练的路径(不算通过)。
    提示码不在这里写数字:机器人把「有没有见到进入场景失败的提示」写进结果文件(robot/fault_drill_scenario.go)。
    日志判红的规则与白名单直接用一键冒烟门禁的(lib/smoke_gate.ps1,第 7 节 B),不另维护一份。
#>

# 只定义函数,点源不产生任何动作。
. (Join-Path $PSScriptRoot 'smoke_gate.ps1')

# ---------------------------------------------------------------------------------------------------------------------
# 判定(纯函数)
# ---------------------------------------------------------------------------------------------------------------------

# muduo 日志行首的时刻 yyyyMMdd HH:mm:ss.ffffff。C++ 节点固定按 UTC+8 写(node.cpp 的 Node::SetupTimeZone),与本机时区无关。
function ConvertFrom-FaultDrillMuduoTime {
    param([Parameter(Mandatory)][string]$Text)
    [DateTimeOffset]::new([DateTime]::ParseExact($Text, 'yyyyMMdd HH:mm:ss.ffffff', [Globalization.CultureInfo]::InvariantCulture), [TimeSpan]::FromHours(8))
}

# 把日志行解成事件 {Time, Level, Content, Raw}。Raw 是原始行(去掉行尾回车),判红规则与一键冒烟门禁一样对它匹配。
#   Go 服务(go-zero):一行一个 JSON,content 里的 > < & 被写成反斜杠加 u003e 这一类 Unicode 转义,解码后才是 Content;
#   C++ 节点(muduo):行首是时刻、线程号、级别;Windows 上行首还带控制台颜色码,Content 去掉颜色码;
#   别的行(panic 堆栈、stderr 里各个库的输出、muduo 一条日志跨行时的续行)Content 是原文,Time 为 $null。
#   续行的时刻由 ConvertFrom-FaultDrillLogChunk 按所在文件补上。
function ConvertTo-FaultDrillLogEvent {
    param([AllowNull()][AllowEmptyCollection()][AllowEmptyString()][string[]]$Lines)
    foreach ($line in $Lines) {
        if ([string]::IsNullOrWhiteSpace($line)) { continue }
        $line = $line.TrimEnd("`r")
        $time = $null
        $level = ''
        $content = $line
        if (-not $line.TrimStart().StartsWith('{')) {
            $content = [regex]::Replace($line, '\x1b\[[0-9;]*m', '')
            $muduo = [regex]::Match($content, '^(\d{8} \d{2}:\d{2}:\d{2}\.\d{6}) \d+ ([A-Z]+)\s')
            if ($muduo.Success) {
                $time = ConvertFrom-FaultDrillMuduoTime $muduo.Groups[1].Value
                $level = $muduo.Groups[2].Value
            }
        } else {
            try {
                $document = [System.Text.Json.JsonDocument]::Parse($line)
                try {
                    $element = [System.Text.Json.JsonElement]::new()
                    if ($document.RootElement.TryGetProperty('content', [ref]$element)) {
                        $content = if ($element.ValueKind -eq [System.Text.Json.JsonValueKind]::String) { $element.GetString() } else { $element.GetRawText() }
                    }
                    if ($document.RootElement.TryGetProperty('level', [ref]$element)) { $level = [string]$element.GetString() }
                    if ($document.RootElement.TryGetProperty('@timestamp', [ref]$element)) {
                        $time = [DateTimeOffset]::Parse($element.GetString(), [Globalization.CultureInfo]::InvariantCulture)
                    }
                } finally {
                    $document.Dispose()
                }
            } catch {
                $time = $null
                $level = ''
                $content = $line
            }
        }
        [pscustomobject]@{ Time = $time; Level = $level; Content = $content; Raw = $line }
    }
}

# 一块日志文本(若干完整的行)里命中 HitPattern 的行 → 事件(HitPattern 按多行模式匹配,一行命中几处只出一个事件)。
# 命中的行若是 muduo 一条日志的续行(自己没有时刻),沿用它所属那一条的时刻:往前找最近的 muduo 行,
# 这一块里没有就用 InheritedTime(同一份文件上一块里最后一条 muduo 行的时刻)。
# 别的没有时刻的行(Go 日志里混进来的非 JSON 行、stderr 里各来源的输出)保持没有时刻、不按时间筛:它们和前一行
# 不是同一条日志,前一行的时刻只是个下界,拿来筛会把时间窗开始之后才写的 panic 筛掉。
# 返回 {Events, LastMuduoTime}:LastMuduoTime 给同一份文件的下一块继承。
function ConvertFrom-FaultDrillLogChunk {
    param(
        [AllowEmptyString()][string]$Text,
        [Parameter(Mandatory)][string]$HitPattern,
        [Nullable[DateTimeOffset]]$InheritedTime = $null
    )
    $options = [Text.RegularExpressions.RegexOptions]::Multiline -bor [Text.RegularExpressions.RegexOptions]::CultureInvariant
    $hit = [regex]::new($HitPattern, $options)
    $muduoLine = [regex]::new('^(?:\x1b\[[0-9;]*m)*(?<time>\d{8} \d{2}:\d{2}:\d{2}\.\d{6}) ', $options -bor [Text.RegularExpressions.RegexOptions]::RightToLeft)
    $events = [Collections.Generic.List[object]]::new()
    $position = 0
    while ($position -lt $Text.Length) {
        $match = $hit.Match($Text, $position)
        if (-not $match.Success) { break }
        $lineStart = if ($match.Index -eq 0) { 0 } else { $Text.LastIndexOf([char]10, $match.Index - 1) + 1 }
        $lineEnd = $Text.IndexOf([char]10, $match.Index)
        if ($lineEnd -lt 0) { $lineEnd = $Text.Length }
        # 从下一行开头接着找:命中跨了行(规则里的 \s 能匹配换行)也不会吞掉下一行自己的命中。
        $position = $lineEnd + 1
        $logEvent = @(ConvertTo-FaultDrillLogEvent -Lines $Text.Substring($lineStart, $lineEnd - $lineStart)) | Select-Object -First 1
        if ($null -eq $logEvent) { continue }
        if ($null -eq $logEvent.Time) {
            $owner = $muduoLine.Match($Text, 0, $lineStart)
            $logEvent.Time = if ($owner.Success) { ConvertFrom-FaultDrillMuduoTime $owner.Groups['time'].Value } else { $InheritedTime }
        }
        $events.Add($logEvent)
    }
    $last = $muduoLine.Match($Text)
    [pscustomobject]@{
        Events        = $events.ToArray()
        LastMuduoTime = if ($last.Success) { ConvertFrom-FaultDrillMuduoTime $last.Groups['time'].Value } else { $InheritedTime }
    }
}

# 按时间窗与正则筛事件。没有时刻的事件(stderr 里的行等,见 ConvertFrom-FaultDrillLogChunk)不按时间筛:宁可多看一行,不漏掉一条 panic。
function Select-FaultDrillLogEvent {
    param(
        [AllowNull()][AllowEmptyCollection()][object[]]$Events,
        [string]$Pattern = '',
        [Nullable[DateTimeOffset]]$Since = $null,
        [Nullable[DateTimeOffset]]$Until = $null
    )
    foreach ($logEvent in $Events) {
        if ($null -eq $logEvent) { continue }
        if ($null -ne $logEvent.Time) {
            if ($null -ne $Since -and $logEvent.Time -lt $Since) { continue }
            if ($null -ne $Until -and $logEvent.Time -gt $Until) { continue }
        }
        if ($Pattern -and $logEvent.Content -notmatch $Pattern) { continue }
        $logEvent
    }
}

function New-FaultDrillVerdict {
    param([string[]]$Failures = @(), [string[]]$Inconclusive = @(), [hashtable]$Facts = @{})
    $outcome = if ($Failures.Count -gt 0) { 'fail' } elseif ($Inconclusive.Count -gt 0) { 'inconclusive' } else { 'pass' }
    [pscustomobject]@{ Outcome = $outcome; Reasons = @($Failures) + @($Inconclusive); Facts = $Facts }
}

function Get-FaultDrillExitCode {
    param([Parameter(Mandatory)][string]$Outcome)
    switch ($Outcome) {
        'pass' { 0 }
        'inconclusive' { 2 }
        default { 1 }
    }
}

# 日志原文截短后放进失败原因,免得一行原因把终端刷满。
function Format-FaultDrillExcerpt {
    param([string]$Text, [int]$Limit = 240)
    if ($Text.Length -le $Limit) { return $Text }
    $Text.Substring(0, $Limit) + '...'
}

# 演练的判红规则:一键冒烟门禁的规则(按日志类别:cpp = gate / scene / battle,go = Go 服务),去掉「依赖拒绝连接」与
# 兜底的通用错误级别规则(UnclaimedOnly):演练本来就在杀进程,别的服务连它被拒、超时与预期错误日志都是正常症状;
# 真正的后果(作废晚了、进不了场)由各场景的判定去抓。
function Get-FaultDrillRedRule {
    param([Parameter(Mandatory)][ValidateSet('cpp', 'go')][string]$LogKind)
    @(Get-SmokeGateLogRedRules | Where-Object { $_.LogKind -eq $LogKind -and $_.Id -ne 'go-dependency-refused' -and -not $_.UnclaimedOnly })
}

# 通用判红:事件的原始行逐条套规则(区分大小写),白名单只免掉它绑定的那条规则,与 Find-SmokeGateLogRedLines 同一判法。
# 返回 "<规则>: <摘录>" 列表。
function Get-FaultDrillGenericRed {
    param([AllowNull()][AllowEmptyCollection()][object[]]$Events, [Parameter(Mandatory)][ValidateSet('cpp', 'go')][string]$LogKind)
    $options = [Text.RegularExpressions.RegexOptions]::CultureInvariant
    $rules = @(Get-FaultDrillRedRule -LogKind $LogKind)
    $whitelist = @(Get-SmokeGateLogWhitelist)
    foreach ($logEvent in @($Events)) {
        if ($null -eq $logEvent) { continue }
        foreach ($rule in $rules) {
            if (-not [regex]::IsMatch($logEvent.Raw, $rule.Pattern, $options)) { continue }
            if (@($whitelist | Where-Object { $_.RuleId -eq $rule.Id -and [regex]::IsMatch($logEvent.Raw, $_.Pattern, $options) }).Count -gt 0) { continue }
            "$($rule.Id): $(Format-FaultDrillExcerpt $logEvent.Content)"
        }
    }
}

# enter-once 腿的共同期望(场景 1、3):只发了一次 EnterGame,就进了场,客户端没收到进入场景失败的提示,
# login 没有为这名玩家记进场失败。返回失败原因列表(空 = 都成立)。
function Get-FaultDrillEnterFailure {
    param(
        [Parameter(Mandatory)][string]$PlayerId,
        [AllowNull()]$EnterResult,
        [AllowNull()][Nullable[int]]$EnterExitCode,
        [AllowNull()][AllowEmptyCollection()][object[]]$LoginEvents
    )
    $failures = [Collections.Generic.List[string]]::new()
    if ($null -eq $EnterResult) {
        $failures.Add("the enter-once robot leg left no result file (exit code $EnterExitCode): it never sent EnterGame")
    } else {
        $tips = @($EnterResult.tips) -join ','
        if (-not $EnterResult.entered) {
            $failures.Add("the first EnterGame did not enter the scene: tips=[$tips] elapsed_ms=$($EnterResult.elapsed_ms)")
        }
        if ($EnterResult.saw_enter_scene_failed) {
            $failures.Add("the client received the enter-scene-failed tip $($EnterResult.enter_scene_failed_tip): tips=[$tips]")
        }
    }
    if ($null -eq $EnterExitCode) {
        $failures.Add('the enter-once robot leg timed out')
    } elseif ($EnterExitCode -ne 0) {
        $failures.Add("the enter-once robot leg exited with code $EnterExitCode")
    }
    $id = [regex]::Escape($PlayerId)
    foreach ($logEvent in @(Select-FaultDrillLogEvent -Events $LoginEvents -Pattern "EnterGame apply session failed \[PlayerId=$id\]")) {
        $failures.Add('login rejected the enter: ' + (Format-FaultDrillExcerpt $logEvent.Content))
    }
    foreach ($logEvent in @(Select-FaultDrillLogEvent -Events $LoginEvents -Pattern "EnterGame failure tip sent \[PlayerId=$id ")) {
        $failures.Add('login pushed a failure tip: ' + (Format-FaultDrillExcerpt $logEvent.Content))
    }
    , $failures.ToArray()
}

# 场景 1:强杀场景服与 scene_manager,重启完立刻进场。
#   通过:网关断开了 hold 腿(场景服没了,留着连接的真实客户端会一直停在冻住的画面上);一次进场成功;login 替这名玩家等过,
#         等的是下面两样之一,背后是同一道再入屏障:
#           path=owner-replaced:scene_manager 回可重试的拒绝,屏障过后走了「原节点号被新进程顶替」的放行;
#           path=session-cleanup:hold 腿的断线租约先到期,清理时 scene_manager 因屏障没过保留了位置,login 等它清完。
#   没走到:两样都没有(新场景服没拿回原节点号,或进场时屏障已经过了、位置已经被清掉),
#           这次演练没碰到 2026-12-09 事故的那条路径。
# LoginEvents 由调用方截到 enter-once 腿启动之后(不含 hold 腿自己的登录);GateEvents / SceneManagerEvents 截到杀场景服之后。
function Get-FaultDrillSceneRestartVerdict {
    param(
        [Parameter(Mandatory)][string]$PlayerId,
        [AllowNull()]$EnterResult,
        [AllowNull()][Nullable[int]]$EnterExitCode,
        [Parameter(Mandatory)][AllowNull()][AllowEmptyCollection()][object[]]$GateEvents,
        [AllowNull()][AllowEmptyCollection()][object[]]$LoginEvents,
        [AllowNull()][AllowEmptyCollection()][object[]]$SceneManagerEvents
    )
    $failures = [Collections.Generic.List[string]]::new()
    $inconclusive = [Collections.Generic.List[string]]::new()
    $failures.AddRange([string[]](Get-FaultDrillEnterFailure -PlayerId $PlayerId -EnterResult $EnterResult -EnterExitCode $EnterExitCode -LoginEvents $LoginEvents))

    $id = [regex]::Escape($PlayerId)
    if (@(Select-FaultDrillLogEvent -Events $GateEvents -Pattern "\[SceneEntry\] scene node is gone and no new route arrived, .* player_id=$id(\D|$)").Count -eq 0) {
        $failures.Add("the gate never closed the connection of player $PlayerId after its scene node was gone: a real client would be stuck on a frozen picture")
    }
    # 「屏障从现在起算」是修复之前的行为:scene_manager 重启后看不到原持有实例何时消失,把屏障起点记成第一次有人来进场的时刻。
    # login 会替玩家等,它再回来时玩家只觉得进场慢了些、照样一次进去,只有这里抓得到。
    foreach ($logEvent in @(Select-FaultDrillLogEvent -Events $SceneManagerEvents -Pattern "reentry barrier .* starts now: player=$id(\D|$)")) {
        $failures.Add('scene_manager started the reentry barrier at the first enter: ' + (Format-FaultDrillExcerpt $logEvent.Content))
    }

    $replaced = @(Select-FaultDrillLogEvent -Events $SceneManagerEvents -Pattern "\[OwnerReplaced\] Location owner process was replaced .* treating as unowned: player=$id(\D|$)")
    $dead = @(Select-FaultDrillLogEvent -Events $SceneManagerEvents -Pattern "Location owner node confirmed dead .* treating as unowned: player=$id(\D|$)")
    $waitedForScene = @(Select-FaultDrillLogEvent -Events $LoginEvents -Pattern "\[enter-scene\] scene_manager asked for a later resend of EnterScene; waiting: player=$id(\D|$)")
    $waitedForCleanup = @(Select-FaultDrillLogEvent -Events $LoginEvents -Pattern "\[enter-session\] previous session cleanup is still pending, waiting before redoing the commit: player=$id(\D|$)")
    $cleanupKept = @(Select-FaultDrillLogEvent -Events $SceneManagerEvents -Pattern "\[LeaveRelease\] keeping location until the holder releases: player=$id(\D|$)")
    $path = if ($replaced.Count -gt 0) { 'owner-replaced' } elseif ($dead.Count -gt 0) { 'owner-dead' }
        elseif ($waitedForCleanup.Count -gt 0 -and $cleanupKept.Count -gt 0) { 'session-cleanup' } else { 'none' }
    if ($path -eq 'owner-dead') {
        $inconclusive.Add('scene_manager released the location through the owner-dead path: the restarted scene node did not take back the old node id, so the owner-replaced barrier was not exercised')
    } elseif ($path -eq 'none') {
        $inconclusive.Add("scene_manager has no 'treating as unowned' line for player $PlayerId`: the location was already cleared before the enter, so no reentry barrier was exercised")
    }
    $loginWaited = $waitedForScene.Count -gt 0 -or $waitedForCleanup.Count -gt 0
    if (-not $loginWaited) {
        $inconclusive.Add("login never waited on behalf of player $PlayerId`: the reentry barrier had already elapsed when the robot entered, so the server-side wait was not exercised")
    }
    $facts = @{ path = $path; login_waited = $loginWaited }
    if ($null -ne $EnterResult) { $facts.enter_elapsed_ms = $EnterResult.elapsed_ms }
    New-FaultDrillVerdict -Failures $failures.ToArray() -Inconclusive $inconclusive.ToArray() -Facts $facts
}

# 场景 3:网关崩溃后,卡在孤儿会话租约到期清理的那一刻重登。
#   通过:一次进场成功;login 先记了「上一条会话还在清理,等一等再重做提交」,之后记了 EnterGame complete。
#   没走到:login 没有那条等待日志(重登没落在清理窗口里)。
# LoginEvents 由调用方截到放行 EnterGame 之前不久;LocatorEvents 截到杀网关之后。
function Get-FaultDrillGateOrphanLeaseVerdict {
    param(
        [Parameter(Mandatory)][string]$PlayerId,
        [AllowNull()]$EnterResult,
        [AllowNull()][Nullable[int]]$EnterExitCode,
        [AllowNull()][AllowEmptyCollection()][object[]]$LoginEvents,
        [AllowNull()][AllowEmptyCollection()][object[]]$LocatorEvents
    )
    $failures = [Collections.Generic.List[string]]::new()
    $inconclusive = [Collections.Generic.List[string]]::new()
    $failures.AddRange([string[]](Get-FaultDrillEnterFailure -PlayerId $PlayerId -EnterResult $EnterResult -EnterExitCode $EnterExitCode -LoginEvents $LoginEvents))

    $id = [regex]::Escape($PlayerId)
    $pending = @(Select-FaultDrillLogEvent -Events $LoginEvents -Pattern "\[enter-session\] previous session cleanup is still pending, waiting before redoing the commit: player=$id(\D|$)")
    $complete = @(Select-FaultDrillLogEvent -Events $LoginEvents -Pattern "EnterGame complete \(decision=\d+\) playerId=$id(\D|$)")
    if ($pending.Count -eq 0) {
        $inconclusive.Add("login has no 'previous session cleanup is still pending' line for player $PlayerId`: the EnterGame did not land inside the cleanup window")
    } elseif (@($complete | Where-Object { $_.Time -ge $pending[0].Time }).Count -eq 0) {
        $failures.Add("login waited for the session cleanup of player $PlayerId but has no 'EnterGame complete' line after it")
    }

    $facts = @{ login_waited = ($pending.Count -gt 0) }
    if ($null -ne $EnterResult) { $facts.enter_elapsed_ms = $EnterResult.elapsed_ms }
    # 「等持有者释放」到「lease expired」的间隔:约 2 秒 = 按 scene_manager 的重试提示提前重试生效;30 秒以上 = 没生效(login 的 25 秒等待盖不住)。
    $waiting = @(Select-FaultDrillLogEvent -Events $LocatorEvents -Pattern "LeaseMonitor: waiting for location holder to release player=$id(\D|$)")
    if ($waiting.Count -gt 0) {
        $expired = @(Select-FaultDrillLogEvent -Events $LocatorEvents -Pattern "LeaseMonitor: lease expired player=$id(\D|$)" | Where-Object { $_.Time -ge $waiting[0].Time })
        if ($expired.Count -gt 0) {
            $facts.cleanup_window_s = [math]::Round(($expired[0].Time - $waiting[0].Time).TotalSeconds, 1)
        }
    }
    New-FaultDrillVerdict -Failures $failures.ToArray() -Inconclusive $inconclusive.ToArray() -Facts $facts
}

# 场景 2 的一格:在某个时点让战斗服崩溃(可同时重启 match),看这一局多久被作废、参战者能不能重新开局。
#
# 三个时点都是确定的:
#   before = 先杀战斗服,再放行机器人排队;
#   during = 战斗服开着故障点 crash_before_create_battle_reply,局已建好、建房应答发出之前自己退出(FaultPointBattleId 是那一局);
#   after  = 机器人拿到这一局的战斗直连(HeldBattleId)之后才杀。
# 落点(结果里的 landed):during / after 按上面的卡法定;其余按 match 日志归类:被提前作废的局有过「Battle started successfully」
# 为 after,没有为 during,没有局被提前作废为 before。
# 期望:
#   after / during:match 记了该实例 confirmed gone 与这一局 aborted early;作废不晚于就绪后 AbortDeadlineSeconds
#     (during 且 match 也重启时再加 WorkLeaseSeconds:恢复要等这一局的工作租约到期);作废且就绪之后
#     RequeueDeadlineSeconds 内开出新的一局,并且正常打完;
#   during 另要求:故障点那一局在 match 里没有开战成功的记录(应答没发出去,match 不能当它开战成功);
#   before:就绪后 RequeueDeadlineSeconds 内开出一局并正常打完。
#   任何落点:开战成功的局要么正常打完、要么被提前作废(否则就是冻到权威截止);match 不得撤回已确认的结论。
#
# MatchEvents 由调用方截到这条腿启动之后。ReadyAt = 新战斗服注册上(match 也重启时再取它可连的时刻,两者取晚)。
function Get-FaultDrillBattleCrashVerdict {
    param(
        [Parameter(Mandatory)][ValidateSet('before', 'during', 'after')][string]$Point,
        [bool]$MatchRestarted,
        [AllowNull()][Nullable[int]]$RobotExitCode,
        [AllowNull()]$Finished,
        [string]$HeldBattleId = '',
        [string]$FaultPointBattleId = '',
        [AllowNull()][AllowEmptyCollection()][object[]]$MatchEvents,
        [Parameter(Mandatory)][DateTimeOffset]$ReadyAt,
        [int]$AbortDeadlineSeconds = 75,
        [int]$WorkLeaseSeconds = 120,
        [int]$RequeueDeadlineSeconds = 60
    )
    $failures = [Collections.Generic.List[string]]::new()
    $started = [Collections.Generic.List[object]]::new()
    $aborted = [Collections.Generic.List[object]]::new()
    $confirmed = [Collections.Generic.List[object]]::new()
    foreach ($logEvent in @(Select-FaultDrillLogEvent -Events $MatchEvents)) {
        if ($logEvent.Content -match '\[gather\] Battle started successfully battle=(\d+)') {
            $started.Add([pscustomobject]@{ Id = $Matches[1]; Time = $logEvent.Time })
        } elseif ($logEvent.Content -match 'battle aborted early because its executing instance is gone: battle_id=(\d+) instance=(\S+)') {
            $aborted.Add([pscustomobject]@{ Id = $Matches[1]; Instance = $Matches[2]; Time = $logEvent.Time })
        } elseif ($logEvent.Content -match 'battle instance (\S+) confirmed gone: seen gone twice, (\S+) apart') {
            $confirmed.Add([pscustomobject]@{ Instance = $Matches[1]; Gap = $Matches[2]; Time = $logEvent.Time })
        } elseif ($logEvent.Content -match 'answered after it was confirmed gone') {
            $failures.Add('match withdrew a confirmed-gone verdict (both observations were wrong): ' + (Format-FaultDrillExcerpt $logEvent.Content))
        }
    }
    $startedIds = @($started | ForEach-Object Id | Select-Object -Unique)
    $abortedIds = @($aborted | ForEach-Object Id | Select-Object -Unique)
    $finishedId = if ($null -ne $Finished) { [string]$Finished.battle_id } else { '' }

    # 故障点触发了 / 机器人报了持有的局:落点由卡法确定,不靠日志猜。
    $landed = if ($Point -eq 'during' -and $FaultPointBattleId) { 'during' }
    elseif (($Point -eq 'after' -and $HeldBattleId) -or @($abortedIds | Where-Object { $_ -in $startedIds }).Count -gt 0) { 'after' }
    elseif ($abortedIds.Count -gt 0) { 'during' }
    else { 'before' }
    $facts = @{ landed = $landed; finished_battle_id = $finishedId }

    $leaked = @($startedIds | Where-Object { $_ -notin $abortedIds -and $_ -ne $finishedId })
    if ($leaked.Count -gt 0) {
        $failures.Add("battle(s) $($leaked -join ',') started but neither finished normally nor were aborted early: they stay frozen until the authoritative deadline")
    }
    if ($null -eq $RobotExitCode) {
        $failures.Add('the battle robot leg timed out')
    } elseif ($RobotExitCode -ne 0 -or -not $finishedId) {
        $failures.Add("the participant never finished a battle normally after the crash (robot exit code $RobotExitCode)")
    }
    if ($finishedId -and $finishedId -in $abortedIds) {
        $failures.Add("battle $finishedId finished normally on the client but match aborted it early")
    }
    $finishedStart = @($started | Where-Object { $_.Id -eq $finishedId }) | Select-Object -First 1
    if ($finishedId -and $null -eq $finishedStart) {
        $failures.Add("match has no 'Battle started successfully' line for the finished battle $finishedId")
    }

    if ($Point -eq 'after') {
        if (-not $HeldBattleId) {
            $failures.Add('the robot never reported the held battle (battle.direct phase file missing)')
        } elseif ($HeldBattleId -notin $abortedIds) {
            $failures.Add("the held battle $HeldBattleId was running on the killed battle node but match never aborted it early")
        }
    }
    if ($Point -eq 'during') {
        if (-not $FaultPointBattleId) {
            $failures.Add('the battle node never reached the fault point (no fired line), so no battle was cut off mid-creation')
        } else {
            if ($FaultPointBattleId -in $startedIds) {
                $failures.Add("match logged battle $FaultPointBattleId as started although the battle node exited before replying to its creation")
            }
            if ($FaultPointBattleId -notin $abortedIds) {
                $failures.Add("battle $FaultPointBattleId was being created when the battle node exited but match never aborted it early")
            }
        }
    }

    # 要判作废时点的那一局:持有的那一局 / 故障点那一局;两者都没有(before)才取最早被作废的。
    $focusId = if ($Point -eq 'during') { $FaultPointBattleId } elseif ($Point -eq 'after') { $HeldBattleId } else { '' }
    $target = if ($focusId) { @($aborted | Where-Object { $_.Id -eq $focusId }) | Select-Object -First 1 } else { $aborted | Sort-Object Time | Select-Object -First 1 }
    if ($null -eq $target) {
        # 没有局被作废:落在建房前时只看就绪后多久开出一局。(请求 after 而持有的局没被作废,上面已经记了失败。)
        if ($landed -eq 'before' -and $null -ne $finishedStart) {
            $startAfterReady = [math]::Round(($finishedStart.Time - $ReadyAt).TotalSeconds, 1)
            $facts.start_after_ready_s = $startAfterReady
            if ($startAfterReady -gt $RequeueDeadlineSeconds) {
                $failures.Add("the first battle started ${startAfterReady}s after the restarted servers were ready, limit ${RequeueDeadlineSeconds}s")
            }
        }
    } else {
        $facts.aborted_battle_id = $target.Id
        $facts.instance = $target.Instance
        # 作废事务紧跟在确认之后,同一秒内两行的先后不保证,留 1 秒。
        $confirmation = @($confirmed | Where-Object { $_.Instance -eq $target.Instance -and $_.Time -le $target.Time.AddSeconds(1) }) | Select-Object -Last 1
        if ($null -eq $confirmation) {
            $failures.Add("battle $($target.Id) was aborted early but match has no 'confirmed gone' line for instance $($target.Instance) before it")
        } else {
            $facts.confirm_gap = $confirmation.Gap
        }
        $limit = $AbortDeadlineSeconds
        if ($MatchRestarted -and $landed -eq 'during') { $limit += $WorkLeaseSeconds }
        $abortAfterReady = [math]::Round(($target.Time - $ReadyAt).TotalSeconds, 1)
        $facts.abort_after_ready_s = $abortAfterReady
        $facts.abort_limit_s = $limit
        if ($abortAfterReady -gt $limit) {
            $failures.Add("battle $($target.Id) was aborted early ${abortAfterReady}s after the restarted servers were ready, limit ${limit}s")
        }
        if ($null -ne $finishedStart) {
            # 作废可以早于就绪(死战斗服的登记几秒就被同机别的节点撤掉),那段时间没有战斗服,开不出局:从两者里晚的那个算。
            $canRequeueAt = if ($target.Time -gt $ReadyAt) { $target.Time } else { $ReadyAt }
            $requeue = [math]::Round(($finishedStart.Time - $canRequeueAt).TotalSeconds, 1)
            $facts.requeue_s = $requeue
            if ($requeue -gt $RequeueDeadlineSeconds) {
                $failures.Add("the participant needed ${requeue}s to start a new battle, counted from the later of the abort and the servers being ready, limit ${RequeueDeadlineSeconds}s (is the dead battle registration still being picked?)")
            }
        }
    }
    New-FaultDrillVerdict -Failures $failures.ToArray() -Facts $facts
}

# etcdctl get --prefix --write-out=json 的输出 → 注册着的节点 {Uuid, NodeId, Port}。没有键时输出里没有 kvs 字段。
function ConvertFrom-FaultDrillEtcdNodeList {
    param([AllowNull()][AllowEmptyString()][string]$Json)
    if ([string]::IsNullOrWhiteSpace($Json)) { return }
    $reply = $Json | ConvertFrom-Json
    if (-not $reply.PSObject.Properties['kvs']) { return }
    foreach ($record in $reply.kvs) {
        $node = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($record.value)) | ConvertFrom-Json
        $uuid = if ($node.PSObject.Properties['node_uuid']) { $node.node_uuid } elseif ($node.PSObject.Properties['nodeUuid']) { $node.nodeUuid } else { $null }
        if (-not $uuid) { continue }
        $nodeId = if ($node.PSObject.Properties['node_id']) { $node.node_id } elseif ($node.PSObject.Properties['nodeId']) { $node.nodeId } else { 0 }
        $port = if ($node.PSObject.Properties['endpoint'] -and $node.endpoint.PSObject.Properties['port']) { $node.endpoint.port } else { 0 }
        [pscustomobject]@{ Uuid = [string]$uuid; NodeId = $nodeId; Port = $port }
    }
}

# 一行结果:FAULT_DRILL_PASS / FAULT_DRILL_FAIL / FAULT_DRILL_INCONCLUSIVE,后面是 key=value 与原因。
function Format-FaultDrillResultLine {
    param([Parameter(Mandatory)][string]$Scenario, [Parameter(Mandatory)]$Verdict, [hashtable]$Extra = @{})
    $word = switch ($Verdict.Outcome) { 'pass' { 'PASS' } 'inconclusive' { 'INCONCLUSIVE' } default { 'FAIL' } }
    $parts = [Collections.Generic.List[string]]::new()
    $parts.Add("FAULT_DRILL_$word scenario=$Scenario")
    foreach ($key in @($Extra.Keys | Sort-Object)) { $parts.Add("$key=$($Extra[$key])") }
    foreach ($key in @($Verdict.Facts.Keys | Sort-Object)) { $parts.Add("$key=$($Verdict.Facts[$key])") }
    $line = $parts -join ' '
    if ($Verdict.Reasons.Count -gt 0) { $line += ' reasons=' + ($Verdict.Reasons -join ' || ') }
    $line
}

# 给已有判定追加失败原因(通用判红):有追加就判失败,原来的原因与事实保留。
function Add-FaultDrillFailure {
    param([Parameter(Mandatory)]$Verdict, [AllowNull()][AllowEmptyCollection()][string[]]$Failures)
    if ($null -eq $Failures -or $Failures.Count -eq 0) { return $Verdict }
    [pscustomobject]@{ Outcome = 'fail'; Reasons = @($Failures) + @($Verdict.Reasons); Facts = $Verdict.Facts }
}

# 战斗服故障点触发时往 stderr 直写的那一行(cpp/nodes/battle/battle_fault_point.h 的 ExitProcessNow)→ 那一局的 battle_id。
# 有几行取最后一行(当前进程的 stderr 最后读到),没有返回空串。
function Get-FaultDrillFaultPointBattleId {
    param([AllowNull()][AllowEmptyCollection()][object[]]$Events, [Parameter(Mandatory)][string]$Name)
    $battleId = ''
    $pattern = '^\[FaultPoint\] ' + [regex]::Escape($Name) + ' fired: battle_id=(\d+)'
    foreach ($logEvent in @($Events)) {
        if ($null -ne $logEvent -and $logEvent.Content -match $pattern) { $battleId = $Matches[1] }
    }
    $battleId
}

# 场景 2 的总判定:选中的格子全部通过才通过。CellResults 的每一项是 {Point, MatchRestart, Verdict}。
# 每格的落点由卡法确定(「建房中」由故障点保证),landed 逐格列出备查。
function Get-FaultDrillBattleCrashSummary {
    param([AllowNull()][AllowEmptyCollection()][object[]]$CellResults)
    $failures = [Collections.Generic.List[string]]::new()
    $landed = [Collections.Generic.List[string]]::new()
    $passed = 0
    foreach ($cell in $CellResults) {
        $name = "$($cell.Point)/$(if ($cell.MatchRestart) { 'match-restarted' } else { 'match-kept' })"
        if ($cell.Verdict.Outcome -eq 'pass') { $passed++ }
        foreach ($reason in $cell.Verdict.Reasons) { $failures.Add("[$name] $reason") }
        $landing = if ($cell.Verdict.Facts.ContainsKey('landed')) { $cell.Verdict.Facts.landed } else { 'unknown' }
        $landed.Add("${name}:$landing")
    }
    if (@($CellResults).Count -eq 0) { $failures.Add('no cell was selected') }
    New-FaultDrillVerdict -Failures $failures.ToArray() -Facts @{ cells = @($CellResults).Count; passed = $passed; landed = ($landed -join ',') }
}

# ---------------------------------------------------------------------------------------------------------------------
# 运行期辅助(本机回环环境)
# ---------------------------------------------------------------------------------------------------------------------

function Read-FaultDrillPidFile {
    param([Parameter(Mandatory)][string]$Path)
    if (-not (Test-Path -LiteralPath $Path)) { return @{} }
    $raw = Get-Content -LiteralPath $Path -Raw
    if ([string]::IsNullOrWhiteSpace(($raw -replace "`0", ''))) { return @{} }
    $raw | ConvertFrom-Json -AsHashtable
}

# 建演练上下文:仓库根、这套服开着哪些区、产物目录。服没起(找不到 gate 的记录)就抛错。
function New-FaultDrillContext {
    param([Parameter(Mandatory)][string]$Scenario, [string]$OutDir = '', [int]$Zone = 0)
    $root = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../..'))
    $cpp = Read-FaultDrillPidFile (Join-Path $root 'run/pids/cpp_nodes.pid.json')
    $zones = @($cpp.Keys | ForEach-Object { if ($_ -match '^z(\d+)_gate$') { [int]$Matches[1] } } | Sort-Object)
    if ($zones.Count -eq 0) {
        throw 'no gate is recorded in run/pids/cpp_nodes.pid.json; start the servers with tools/scripts/start_game.ps1 first'
    }
    if ($Zone -eq 0) { $Zone = $zones[0] }
    if ($Zone -notin $zones) { throw "zone $Zone is not running (running zones: $($zones -join ','))" }
    if (-not $OutDir) { $OutDir = Join-Path $root "run/logs/fault-drill/$Scenario-$(Get-Date -Format 'yyyyMMdd-HHmmss')" }
    $OutDir = [IO.Path]::GetFullPath($OutDir)
    New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
    [pscustomobject]@{
        Scenario   = $Scenario
        Root       = $root
        OutDir     = $OutDir
        Zones      = $zones
        Zone       = $Zone
        RobotDir   = Join-Path $root 'robot'
        GatewayUrl = 'http://127.0.0.1:8081'
        StartedAt  = [DateTimeOffset]::Now
    }
}

# 一个服务实例此刻的记录:实例键、PID、端口、可执行文件、是否还活着。名字是 gate / scene / battle 或 Go 服务名。
# 实例键与 start_game.ps1 一致:C++ 节点恒为 z<区>_<名>(battle 全局一份,挂在首区);Go 服务单区时是裸服务名,
# 多区时按区的四个服务是 z<区>_<名>。PID 可能被别的程序复用,所以活着与否还要核对可执行文件路径。
function Get-FaultDrillService {
    param([Parameter(Mandatory)]$Context, [Parameter(Mandatory)][string]$Name)
    $isCpp = $Name -in @('gate', 'scene', 'battle')
    $processId = 0
    $port = 0
    if ($isCpp) {
        $records = Read-FaultDrillPidFile (Join-Path $Context.Root 'run/pids/cpp_nodes.pid.json')
        $key = "z$($Context.Zone)_$Name"
        if ($Name -eq 'battle') {
            $key = @($records.Keys | Where-Object { $_ -match '^z\d+_battle$' } | Sort-Object) | Select-Object -First 1
            if (-not $key) { $key = "z$($Context.Zones[0])_battle" }
        }
        if ($records.ContainsKey($key)) { $processId = [int]$records[$key] }
        $exePaths = @(Join-Path $Context.Root "bin/$Name.exe")
    } else {
        $records = Read-FaultDrillPidFile (Join-Path $Context.Root 'run/pids/go_services.pid.json')
        $key = if ($records.ContainsKey("z$($Context.Zone)_$Name")) { "z$($Context.Zone)_$Name" } else { $Name }
        if ($records.ContainsKey($key)) {
            $entry = $records[$key]
            if ($entry -is [Collections.IDictionary]) {
                $processId = [int]$entry.Pid
                $port = [int]$entry.Port
            } else {
                $processId = [int]$entry
            }
        }
        $exePaths = @((Join-Path $Context.Root "bin/go_services/$Name.exe"), (Join-Path $Context.Root "go/$Name/$Name.exe"))
    }
    $exePaths = @($exePaths | ForEach-Object { [IO.Path]::GetFullPath($_) })
    $process = if ($processId -gt 0) { Get-Process -Id $processId -ErrorAction SilentlyContinue } else { $null }
    if ($process -and -not ($process.Path -and ([IO.Path]::GetFullPath($process.Path) -in $exePaths))) { $process = $null }
    [pscustomobject]@{
        Name      = $Name
        Kind      = if ($isCpp) { 'cpp' } else { 'go' }
        Key       = $key
        Zone      = if ($key -match '^z(\d+)_') { [int]$Matches[1] } else { $Context.Zone }
        ProcessId = $processId
        Port      = $port
        Process   = $process
    }
}

# 演练开始前:这些服务必须都活着,否则不是在演练故障,而是在一套残缺的服上空转。
function Assert-FaultDrillServicesRunning {
    param([Parameter(Mandatory)]$Context, [Parameter(Mandatory)][string[]]$Names)
    $down = @($Names | Where-Object { -not (Get-FaultDrillService $Context $_).Process })
    if ($down.Count -gt 0) {
        throw "not running: $($down -join ', '); start the servers with tools/scripts/start_game.ps1 -Zones $($Context.Zones -join ',') first"
    }
}

# 强杀一个服务实例(kill -9 语义,不走有序停服)。只杀 PID 记录里、可执行文件路径对得上的那一个进程。
function Stop-FaultDrillService {
    param([Parameter(Mandatory)]$Context, [Parameter(Mandatory)][string]$Name)
    $service = Get-FaultDrillService $Context $Name
    if (-not $service.Process) { throw "$($service.Key) is not running; nothing to kill" }
    Stop-Process -Id $service.ProcessId -Force
    $killedAt = [DateTimeOffset]::Now
    if (-not $service.Process.WaitForExit(10000)) { throw "$($service.Key) pid=$($service.ProcessId) did not exit within 10s after the kill" }
    Write-Host "[fault-drill] killed $($service.Key) pid=$($service.ProcessId) at $($killedAt.ToString('HH:mm:ss.fff'))"
    $service | Add-Member -NotePropertyName KilledAt -NotePropertyValue $killedAt -PassThru
}

function Get-FaultDrillDocker {
    $found = Get-Command 'docker.exe' -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($found) { return $found.Source }
    foreach ($candidate in @((Join-Path $env:LOCALAPPDATA 'Programs/DockerDesktop/resources/bin/docker.exe'), (Join-Path $env:ProgramFiles 'Docker/Docker/resources/bin/docker.exe'))) {
        if (Test-Path -LiteralPath $candidate -PathType Leaf) { return $candidate }
    }
    throw 'docker.exe not found; the drill reads node registrations from the local etcd container'
}

# 注册中心里某类节点此刻的注册(本机 etcd 容器,与 start_game.ps1 同一种读法)。
function Get-FaultDrillRegisteredNode {
    param([Parameter(Mandatory)][ValidateSet('gate', 'scene', 'battle')][string]$Name, [Parameter(Mandatory)][int]$Zone)
    $serviceName = @{ gate = 'GateNodeService'; scene = 'SceneNodeService'; battle = 'BattleNodeService' }[$Name]
    $docker = Get-FaultDrillDocker
    $raw = & $docker --context desktop-linux exec etcd etcdctl get "$serviceName.rpc/zone/$Zone/" --prefix --write-out=json 2>$null
    if ($LASTEXITCODE -ne 0) { throw "etcdctl get $serviceName.rpc/zone/$Zone/ failed with exit code $LASTEXITCODE" }
    @(ConvertFrom-FaultDrillEtcdNodeList -Json (($raw | Out-String).Trim()))
}

# 轮询直到条件为真,返回条件的值;超时返回 $null。
function Wait-FaultDrillCondition {
    param([Parameter(Mandatory)][scriptblock]$Condition, [Parameter(Mandatory)][int]$TimeoutSeconds, [int]$PollMilliseconds = 500)
    $drillTimer = [Diagnostics.Stopwatch]::StartNew()
    while ($true) {
        $drillValue = & $Condition
        if ($drillValue) { return $drillValue }
        if ($drillTimer.Elapsed.TotalSeconds -ge $TimeoutSeconds) { return $null }
        Start-Sleep -Milliseconds $PollMilliseconds
    }
}

# 等被杀节点的旧注册从注册中心消失:同机还活着的 C++ 节点几秒内就会撤掉它(docs/design/cross-zone-scene-travel.md §11.9),
# 撤不掉时等租约过期,最长 60 秒(NodeTTLSeconds)。脚本自己不 revoke:要演练的就是没人替它收尾。
# 等它消失,新进程才会拿回原来的节点号。OldUuids 是杀之前记下的那批注册。
function Wait-FaultDrillRegistrationExpired {
    param([Parameter(Mandatory)][string]$Name, [Parameter(Mandatory)][int]$Zone, [string[]]$OldUuids = @(), [int]$TimeoutSeconds = 120)
    Write-Host "[fault-drill] waiting for the old $Name registration to expire from etcd (up to ${TimeoutSeconds}s)..."
    $gone = Wait-FaultDrillCondition -TimeoutSeconds $TimeoutSeconds -PollMilliseconds 2000 -Condition {
        $left = @(Get-FaultDrillRegisteredNode -Name $Name -Zone $Zone | Where-Object { $_.Uuid -in $OldUuids })
        $left.Count -eq 0
    }
    if (-not $gone) { throw "the old $Name registration is still in etcd after ${TimeoutSeconds}s" }
}

# 在设好 Environment 的环境里执行 Action,执行完还原(值为 $null 的变量在执行期间删掉)。
# Start-Process 没有给子进程单独设环境的参数,子进程继承的就是本进程此刻的环境(cpp_nodes.ps1 给节点设 ZONE_ID 等是同一种做法)。
function Invoke-FaultDrillWithEnvironment {
    param([Parameter(Mandatory)][hashtable]$Environment, [Parameter(Mandatory)][scriptblock]$Action)
    $saved = @{}
    try {
        foreach ($name in $Environment.Keys) {
            $saved[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
            [Environment]::SetEnvironmentVariable($name, $Environment[$name], 'Process')
        }
        & $Action
    } finally {
        foreach ($name in $saved.Keys) { [Environment]::SetEnvironmentVariable($name, $saved[$name], 'Process') }
    }
}

# 后台重跑 start_game.ps1(可重入:只补起缺的进程)。不自己拼各服务的启动命令:写者服务的单次启动授权、
# 节点专用的环境变量与 Kafka 契约记录都在它里面。不等它的输出句柄(被拉起的服务会继承),只看进程退出。
# Environment:只给这一次拉起的进程设的环境变量,经 start_game.ps1 → dev_tools.ps1 → 节点一路继承(如战斗服的故障点)。
function Start-FaultDrillServerRestart {
    param([Parameter(Mandatory)]$Context, [Parameter(Mandatory)][string]$Label, [hashtable]$Environment = @{})
    $log = Join-Path $Context.OutDir "$Label.start_game.log"
    $script = Join-Path $Context.Root 'tools/scripts/start_game.ps1'
    $arguments = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', "`"$script`"", '-Zones', ($Context.Zones -join ','))
    $process = Invoke-FaultDrillWithEnvironment -Environment $Environment -Action {
        Start-Process -FilePath (Join-Path $PSHOME 'pwsh.exe') -ArgumentList $arguments -WorkingDirectory $Context.Root `
            -RedirectStandardOutput $log -RedirectStandardError "$log.err" -WindowStyle Hidden -PassThru
    }
    $null = $process.Handle # 不先取句柄,进程退出后读不到 ExitCode
    # 只打印变量名,不回显值(这个函数不该知道值是不是机密)。
    $note = if ($Environment.Count -gt 0) { " with $(@($Environment.Keys | Sort-Object) -join ', ') set for it" } else { '' }
    Write-Host "[fault-drill] restarting the missing servers via start_game.ps1 -Zones $($Context.Zones -join ',')$note (launcher output: $log)"
    [pscustomobject]@{ Process = $process; Log = $log }
}

function Wait-FaultDrillServerRestart {
    param([Parameter(Mandatory)]$Restart, [int]$TimeoutSeconds = 420)
    if (-not $Restart.Process.WaitForExit($TimeoutSeconds * 1000)) {
        Stop-Process -Id $Restart.Process.Id -Force -ErrorAction SilentlyContinue
        throw "start_game.ps1 did not finish within ${TimeoutSeconds}s; launcher output: $($Restart.Log)"
    }
    if ($Restart.Process.ExitCode -ne 0) {
        throw "start_game.ps1 exited with code $($Restart.Process.ExitCode); launcher output: $($Restart.Log)"
    }
    Write-Host '[fault-drill] start_game.ps1 finished: servers are back'
}

# 演练中途失败时把服补回来(尽力而为),免得下一个演练一上来就撞上残缺的环境:已有启动器在跑就等它,没有就起一个。
# 补不回来只打印,不盖过原来的失败原因。
function Restore-FaultDrillServer {
    param([Parameter(Mandatory)]$Context, [AllowNull()]$Restart)
    try {
        if ($null -eq $Restart -or $Restart.Process.HasExited) { $Restart = Start-FaultDrillServerRestart $Context 'restore' }
        Wait-FaultDrillServerRestart -Restart $Restart
    } catch {
        Write-Host "[fault-drill] could not bring the servers back: $($_.Exception.Message)" -ForegroundColor Red
    }
}

# 本机某个端口此刻连不连得上(判断重启的 Go 服务是否已经在听)。
function Test-FaultDrillTcpPort {
    param([Parameter(Mandatory)][int]$Port)
    $client = [Net.Sockets.TcpClient]::new()
    try {
        $client.ConnectAsync('127.0.0.1', $Port).Wait(500) -and $client.Connected
    } catch {
        $false
    } finally {
        $client.Dispose()
    }
}

# 编译机器人。默认每次都编(增量,几秒到几十秒):旧的 robot.exe 不认识 fault-drill 模式,演练会在第一步就失败。
function Build-FaultDrillRobot {
    param([Parameter(Mandatory)]$Context)
    Write-Host '[fault-drill] building robot.exe...'
    # 低核数机器:与 go_services.ps1、smoke_gate.ps1 的构建同一条限制(两路并行);调用方自己设了就不动。
    $savedGoMaxProcs = $env:GOMAXPROCS
    $savedGoFlags = $env:GOFLAGS
    if ([string]::IsNullOrWhiteSpace($env:GOMAXPROCS) -and "$env:GOFLAGS" -notmatch '(^|\s)-p[=\s]') {
        $env:GOMAXPROCS = '2'
        $env:GOFLAGS = "$env:GOFLAGS -p=2".Trim()
    }
    Push-Location $Context.RobotDir
    try {
        & go build -o robot.exe . 2>&1 | Out-Host
        if ($LASTEXITCODE -ne 0) { throw "go build of the robot failed with exit code $LASTEXITCODE" }
    } finally {
        Pop-Location
        $env:GOMAXPROCS = $savedGoMaxProcs
        $env:GOFLAGS = $savedGoFlags
    }
}

# 起一条机器人腿(后台)。配置现生成,阶段文件目录每条腿一个。
function Start-FaultDrillRobotLeg {
    param(
        [Parameter(Mandatory)]$Context,
        [Parameter(Mandatory)][string]$Label,
        [Parameter(Mandatory)][ValidateSet('hold', 'enter-once', 'battle')][string]$Leg,
        [Parameter(Mandatory)][string]$Account,
        [Parameter(Mandatory)][int]$DeadlineSeconds,
        [switch]$WaitGoFile,
        [switch]$HoldFirstBattle,
        [int]$BattleConfigId = 1
    )
    $exe = Join-Path $Context.RobotDir 'robot.exe'
    if (-not (Test-Path -LiteralPath $exe)) { throw "robot.exe not found at $exe; run without -SkipRobotBuild" }
    # 本机开发登录口令不在这里写死:与 start_game.ps1 一样从 robot/etc/robot.yaml 读,只写进这条腿的配置,不回显。
    $passwordMatch = [regex]::Match((Get-Content -LiteralPath (Join-Path $Context.RobotDir 'etc/robot.yaml') -Raw), '(?m)^password:\s*"([^"\r\n]+)"')
    if (-not $passwordMatch.Success) { throw 'robot/etc/robot.yaml has no password line; the drill logs in with the local dev password configured there' }
    $phaseDir = Join-Path $Context.OutDir "$Label.phase"
    New-Item -ItemType Directory -Force -Path $phaseDir | Out-Null
    $config = Join-Path $Context.OutDir "$Label.yaml"
    $yaml = @"
gateway_addr: "$($Context.GatewayUrl)"
zone_id: $($Context.Zone)
robot_count: 1
account_fmt: "robot_%04d"
password: "$($passwordMatch.Groups[1].Value)"
skill_ids: []
table_dir: "../generated/tables"
action_interval: 3
report_interval: 5
mode: "fault-drill"
auth_type: "password"
fault_drill:
  leg: "$Leg"
  account: "$Account"
  phase_dir: "$($phaseDir.Replace('\', '/'))"
  deadline_seconds: $DeadlineSeconds
  wait_go_file: $($WaitGoFile.IsPresent.ToString().ToLowerInvariant())
  hold_first_battle: $($HoldFirstBattle.IsPresent.ToString().ToLowerInvariant())
  battle_config_id: $BattleConfigId
"@
    Set-Content -LiteralPath $config -Value $yaml -Encoding utf8
    $stdout = Join-Path $Context.OutDir "$Label.robot.stdout.log"
    $process = Start-Process -FilePath $exe -ArgumentList @('-c', "`"$config`"") -WorkingDirectory $Context.RobotDir `
        -RedirectStandardOutput $stdout -RedirectStandardError (Join-Path $Context.OutDir "$Label.robot.stderr.log") -WindowStyle Hidden -PassThru
    $null = $process.Handle # 不先取句柄,进程退出后读不到 ExitCode
    Write-Host "[fault-drill] robot leg '$Label' started: leg=$Leg account=$Account pid=$($process.Id) (output: $stdout)"
    [pscustomobject]@{ Label = $Label; Process = $process; PhaseDir = $phaseDir; Log = $stdout; StartedAt = [DateTimeOffset]::Now }
}

# 等机器人腿退出,返回退出码;超时就杀掉它并返回 $null。
function Wait-FaultDrillRobotLeg {
    param([Parameter(Mandatory)]$Leg, [Parameter(Mandatory)][int]$TimeoutSeconds)
    if (-not $Leg.Process.WaitForExit($TimeoutSeconds * 1000)) {
        Stop-Process -Id $Leg.Process.Id -Force -ErrorAction SilentlyContinue
        Write-Host "[fault-drill] robot leg '$($Leg.Label)' did not exit within ${TimeoutSeconds}s and was killed"
        return $null
    }
    [int]$Leg.Process.ExitCode
}

# 演练收尾:还活着的机器人腿一律杀掉,不给下一次演练留在线的会话。
function Stop-FaultDrillRobotLeg {
    param([AllowNull()]$Leg)
    if ($null -ne $Leg -and -not $Leg.Process.HasExited) { Stop-Process -Id $Leg.Process.Id -Force -ErrorAction SilentlyContinue }
}

function Read-FaultDrillPhase {
    param([Parameter(Mandatory)]$Leg, [Parameter(Mandatory)][string]$Name)
    $path = Join-Path $Leg.PhaseDir "$Name.json"
    if (-not (Test-Path -LiteralPath $path)) { return $null }
    try { Get-Content -LiteralPath $path -Raw | ConvertFrom-Json } catch { $null }
}

# 等机器人写出某个阶段文件。机器人先退出了、或超时,都抛错并指到它的输出。
function Wait-FaultDrillPhase {
    param([Parameter(Mandatory)]$Leg, [Parameter(Mandatory)][string]$Name, [Parameter(Mandatory)][int]$TimeoutSeconds)
    $phaseTimer = [Diagnostics.Stopwatch]::StartNew()
    while ($true) {
        $phase = Read-FaultDrillPhase $Leg $Name
        if ($phase) { return $phase }
        if ($Leg.Process.HasExited) {
            throw "robot leg '$($Leg.Label)' exited with code $($Leg.Process.ExitCode) before reaching phase '$Name'; see $($Leg.Log)"
        }
        if ($phaseTimer.Elapsed.TotalSeconds -ge $TimeoutSeconds) {
            throw "robot leg '$($Leg.Label)' did not reach phase '$Name' within ${TimeoutSeconds}s; see $($Leg.Log)"
        }
        Start-Sleep -Milliseconds 50
    }
}

# 给机器人放一个放行 / 停止文件(enter.go、battle.go、hold.stop)。
function Set-FaultDrillSignal {
    param([Parameter(Mandatory)]$Leg, [Parameter(Mandatory)][string]$Name)
    Set-Content -LiteralPath (Join-Path $Leg.PhaseDir $Name) -Value ([DateTimeOffset]::Now.ToString('o')) -Encoding utf8
}

# 一个服务实例的日志目录:C++ 节点在 run/logs/cpp_nodes,Go 服务在 run/logs/go_services(cpp_nodes.ps1 / go_services.ps1 的重定向目标)。
function Get-FaultDrillLogDirectory {
    param([Parameter(Mandatory)]$Context, [Parameter(Mandatory)]$Service)
    Join-Path $Context.Root ('run/logs/' + $(if ($Service.Kind -eq 'cpp') { 'cpp_nodes' } else { 'go_services' }))
}

# 读正在被写的日志(写它的进程没让出写权限,普通打开方式会失败)。
function Read-FaultDrillSharedText {
    param([Parameter(Mandatory)][string]$Path)
    try {
        $stream = [IO.File]::Open($Path, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::ReadWrite -bor [IO.FileShare]::Delete)
    } catch [IO.FileNotFoundException], [IO.DirectoryNotFoundException] {
        return '' # 刚被挪进归档:下一轮再读
    }
    $reader = [IO.StreamReader]::new($stream)
    try { $reader.ReadToEnd() } finally { $reader.Dispose() }
}

# 跟着读一个服务实例从 Since 起可能写过的日志:当前的 stdout / stderr,以及演练里重启时被挪进 archive/<启动标识>/ 的旧文件
# (lib/previous_run_log_archive.ps1;归档保留最后一次写入的时刻,早于 Since 的整份略过)。记住每份文件读到哪里,
# 每轮只读新写完的行:Wait-FaultDrillLogEvent 每半秒一轮,不再把几百 MB 的日志整份重读。
# 换文件的认法:
#   * 归档里出现了这份日志的新一代 = 服务重启过,当前路径上已是新文件,从头读;新的一代本身也从头读
#     (读重几行对「等某一行出现」无害,漏读才有害);
#   * 当前文件比读到的位置还短,或开头的字节变了 = 被换过,从头读。
#   不用文件的创建时刻认:NTFS 的「文件系统隧道」让同一目录里 15 秒内删掉或改名、再新建的同名文件继承旧文件的创建时刻,
#   而重启正是先把旧日志挪走、紧接着建同名的新文件。
function New-FaultDrillLogFollower {
    param([Parameter(Mandatory)]$Context, [Parameter(Mandatory)][string]$Name, [Parameter(Mandatory)][DateTimeOffset]$Since)
    $service = Get-FaultDrillService $Context $Name
    [pscustomobject]@{
        Directory = Get-FaultDrillLogDirectory $Context $service
        Names     = @("$($service.Key).stdout.log", "$($service.Key).stderr.log")
        Since     = $Since
        Cursors   = @{} # 路径 → {Offset, Head, MuduoTime}
        Archived  = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    }
}

# 一份日志从上次读到的位置起新写完的行里命中 HitPattern 的事件。没写完的最后一行留到下一轮;按块读,不把整份文件读进内存。
function Read-FaultDrillLogFile {
    param([Parameter(Mandatory)]$Follower, [Parameter(Mandatory)][string]$Path, [Parameter(Mandatory)][string]$HitPattern)
    $cursor = $Follower.Cursors[$Path]
    if ($null -eq $cursor) {
        $cursor = [pscustomobject]@{ Offset = 0L; Head = [byte[]]::new(0); MuduoTime = $null }
        $Follower.Cursors[$Path] = $cursor
    }
    try {
        $stream = [IO.File]::Open($Path, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::ReadWrite -bor [IO.FileShare]::Delete)
    } catch [IO.FileNotFoundException], [IO.DirectoryNotFoundException] {
        return # 还没建,或刚被挪进归档:下一轮再读
    }
    try {
        $length = $stream.Length
        $head = [byte[]]::new([Math]::Min(64L, $length))
        $filled = 0
        while ($filled -lt $head.Length) {
            $read = $stream.Read($head, $filled, $head.Length - $filled)
            if ($read -le 0) { break }
            $filled += $read
        }
        [Array]::Resize([ref]$head, $filled)
        $known = [Math]::Min($cursor.Head.Length, $head.Length)
        $sameFile = $length -ge $cursor.Offset -and [Convert]::ToBase64String($head, 0, $known) -ceq [Convert]::ToBase64String($cursor.Head, 0, $known)
        if (-not $sameFile) {
            $cursor.Offset = 0L
            $cursor.MuduoTime = $null
        }
        if (-not $sameFile -or $head.Length -gt $cursor.Head.Length) { $cursor.Head = $head }
        $block = [byte[]]::new(4MB)
        while ($cursor.Offset -lt $length) {
            $null = $stream.Seek($cursor.Offset, [IO.SeekOrigin]::Begin)
            $count = $stream.Read($block, 0, [int][Math]::Min([long]$block.Length, $length - $cursor.Offset))
            if ($count -le 0) { break }
            $usable = [Array]::LastIndexOf($block, [byte]10, $count - 1) + 1
            if ($usable -eq 0) {
                if ($count -lt $block.Length) { break } # 最后一行还没写完
                $usable = $count # 一行超过一块:按块切开,不卡住
            }
            # 在换行处切块:换行不会出现在 UTF-8 的多字节字符中间。
            $chunk = ConvertFrom-FaultDrillLogChunk -Text ([Text.Encoding]::UTF8.GetString($block, 0, $usable)) -HitPattern $HitPattern -InheritedTime $cursor.MuduoTime
            $cursor.MuduoTime = $chunk.LastMuduoTime
            $cursor.Offset += $usable
            Select-FaultDrillLogEvent -Events $chunk.Events -Since $Follower.Since
        }
    } finally {
        $stream.Dispose()
    }
}

# 读跟随器下各份日志新写完的行里命中 HitPattern 的事件:stdout 在前、stderr 在后,每种都是归档里的旧代在前、当前文件在后。
function Read-FaultDrillLogFollower {
    param([Parameter(Mandatory)]$Follower, [Parameter(Mandatory)][string]$HitPattern)
    $archive = Join-Path $Follower.Directory 'archive'
    foreach ($name in $Follower.Names) {
        $current = Join-Path $Follower.Directory $name
        $generations = if (Test-Path -LiteralPath $archive) { @(Get-ChildItem -LiteralPath $archive -Directory | Get-ChildItem -File -Filter $name | Sort-Object FullName) } else { @() }
        foreach ($generation in $generations) {
            if (-not $Follower.Archived.Add($generation.FullName)) { continue }
            $Follower.Cursors.Remove($current) # 新的一代 = 当前路径上的文件换过了
            if ($generation.LastWriteTime -ge $Follower.Since.LocalDateTime.AddSeconds(-5)) {
                Read-FaultDrillLogFile -Follower $Follower -Path $generation.FullName -HitPattern $HitPattern
            }
        }
        Read-FaultDrillLogFile -Follower $Follower -Path $current -HitPattern $HitPattern
    }
}

# 子串粗筛 → 多行模式的命中正则。没给子串就是每个非空行。
function Get-FaultDrillNeedlePattern {
    param([AllowNull()][AllowEmptyCollection()][string[]]$Contains)
    if (@($Contains).Count -eq 0) { return '\S' }
    (@($Contains) | ForEach-Object { [regex]::Escape($_) }) -join '|'
}

# 一个服务实例从 Since 起的日志事件。Contains 是先在原文上做的子串粗筛(都不含 > < & 这类会被 JSON 转义的字符),
# 只为少解码几行;给了就只返回含其中任一子串的行。
function Get-FaultDrillLogEvent {
    param(
        [Parameter(Mandatory)]$Context,
        [Parameter(Mandatory)][string]$Name,
        [Parameter(Mandatory)][DateTimeOffset]$Since,
        [string[]]$Contains = @()
    )
    $follower = New-FaultDrillLogFollower -Context $Context -Name $Name -Since $Since
    @(Read-FaultDrillLogFollower -Follower $follower -HitPattern (Get-FaultDrillNeedlePattern $Contains))
}

# 等某个服务的日志里(Since 之后)出现匹配 Pattern 的一行,返回那条事件;超时返回 $null。每轮只读新写完的行。
function Wait-FaultDrillLogEvent {
    param(
        [Parameter(Mandatory)]$Context,
        [Parameter(Mandatory)][string]$Name,
        [Parameter(Mandatory)][DateTimeOffset]$Since,
        [Parameter(Mandatory)][string[]]$Contains,
        [Parameter(Mandatory)][string]$Pattern,
        [Parameter(Mandatory)][int]$TimeoutSeconds,
        [int]$PollMilliseconds = 500
    )
    $follower = New-FaultDrillLogFollower -Context $Context -Name $Name -Since $Since
    $hitPattern = Get-FaultDrillNeedlePattern $Contains
    Wait-FaultDrillCondition -TimeoutSeconds $TimeoutSeconds -PollMilliseconds $PollMilliseconds -Condition {
        @(Read-FaultDrillLogFollower -Follower $follower -HitPattern $hitPattern | Where-Object { $_.Content -match $Pattern }) | Select-Object -First 1
    }
}

# 演练涉及的服务从 Since 起有没有判红的日志(Get-FaultDrillGenericRed)。返回 "<服务>: <规则>: <摘录>" 列表。
function Get-FaultDrillServiceRed {
    param([Parameter(Mandatory)]$Context, [Parameter(Mandatory)][string[]]$Names, [Parameter(Mandatory)][DateTimeOffset]$Since)
    foreach ($name in $Names) {
        $kind = (Get-FaultDrillService $Context $name).Kind
        $hitPattern = (Get-FaultDrillRedRule -LogKind $kind | ForEach-Object { "(?:$($_.Pattern))" }) -join '|'
        $follower = New-FaultDrillLogFollower -Context $Context -Name $name -Since $Since
        $events = @(Read-FaultDrillLogFollower -Follower $follower -HitPattern $hitPattern)
        foreach ($excerpt in (Get-FaultDrillGenericRed -Events $events -LogKind $kind)) { "${name}: $excerpt" }
    }
}

# 收尾:打印结果行与现场位置,返回退出码。
function Complete-FaultDrill {
    param([Parameter(Mandatory)]$Context, [Parameter(Mandatory)]$Verdict, [hashtable]$Extra = @{})
    $line = Format-FaultDrillResultLine -Scenario $Context.Scenario -Verdict $Verdict -Extra $Extra
    Set-Content -LiteralPath (Join-Path $Context.OutDir 'result.txt') -Value $line -Encoding utf8
    $color = switch ($Verdict.Outcome) { 'pass' { 'Green' } 'inconclusive' { 'Yellow' } default { 'Red' } }
    Write-Host $line -ForegroundColor $color
    Write-Host "Evidence: $($Context.OutDir) (robot output, launcher output, result.txt); server logs: $(Join-Path $Context.Root 'run/logs/go_services'), $(Join-Path $Context.Root 'run/logs/cpp_nodes') (restarted services also under archive/)"
    Get-FaultDrillExitCode -Outcome $Verdict.Outcome
}

# 演练中途抛错(环境没备好、等待超时、机器人腿提前退出):按失败收尾,原因里带上抛错的原文。
# 上下文还没建成(服没起)时没有现场目录,只打印结果行。
function Complete-FaultDrillAbort {
    param([AllowNull()]$Context, [Parameter(Mandatory)][string]$Scenario, [Parameter(Mandatory)][string]$Message, [hashtable]$Extra = @{})
    $verdict = New-FaultDrillVerdict -Failures @("drill aborted: $Message")
    if ($null -eq $Context) {
        Write-Host (Format-FaultDrillResultLine -Scenario $Scenario -Verdict $verdict -Extra $Extra) -ForegroundColor Red
        return 1
    }
    Complete-FaultDrill -Context $Context -Verdict $verdict -Extra $Extra
}
