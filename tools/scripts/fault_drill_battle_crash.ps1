#requires -Version 7
<#
.SYNOPSIS
    故障演练 2:建房前、建房中、建房后强杀战斗服并重启(各再做一次同时重启 match),这一局被提前作废,参战者能重新开局。
.DESCRIPTION
    对应 2026-12-10 的事故(docs/ops/incident-battle-create-crash-and-unknown-recovery-hang-2026-12-10.md §2 的 A2):
    建房途中战斗服崩溃,这一局没有被作废,玩家卡在「连接战斗中」直到权威截止。修复见
    docs/design/battle-instance-loss-early-abort.md:match 对可疑的战斗服实例取证,两次「已不在」相隔 30 秒确认后提前作废。

    一共六格:时点(before / during / after)× 是否同时重启 match。每一格(理由与否决的做法见
    docs/design/smoke-only-defect-gates.md 第 7 节 C):
      1. battle 腿登录、做完地域探测;
      2. 按时点让 battle.exe 崩溃(需要时紧接着杀 match):
           before = 先杀,再放行机器人排队;
           during = 先把战斗服换成开着故障点的(BATTLE_FAULT_POINT=crash_before_create_battle_reply,
                    等被换下的那个的注册过期,它就是唯一在册的战斗服),再起机器人;建房请求到它那里时,
                    局已建好、开局公告已交给 Kafka producer、应答还没发出,它自己退出;
           after  = 机器人拿到这一局的战斗直连后杀(这一局确定已经建成);
      3. 立刻重跑 start_game.ps1 补起(不带故障点;不等旧注册消失。注册已不在而地址拒连,或新实例在原地址应答,match 都据此判定旧实例已不在);
      4. 机器人按客户端的做法自救:直连不通就补签,被放出来就重新排队,直到正常打完一局;
      5. 按 match 的日志与机器人的结果判定。

    故障点(cpp/nodes/battle/battle_fault_point.h)只在 BATTLE_RUN_MODE 为 dev / test 时认,生产模式设了也不开;
    它只经这里的 start_game.ps1 子进程传给那一次补起的战斗服,本 shell 里设着它时脚本拒绝运行。
    「建房中」一格中途失败时,开着故障点的战斗服若还活着,会被换回不带故障点的,不留给下一格或之后的冒烟。

    退出码:0 = 选中的格子全部通过;1 = 有格子不通过、等待超时或环境没备好。
    前置:这套服已经用 tools/scripts/start_game.ps1 起好,battle.exe 已编进故障点。只面向本机回环环境,
    六格全跑约 20~35 分钟(旧注册要等租约过期时,「建房中」两格各多等约 1 分钟)。
.EXAMPLE
    pwsh -NoProfile -File tools/scripts/fault_drill_battle_crash.ps1
.EXAMPLE
    pwsh -NoProfile -File tools/scripts/fault_drill_battle_crash.ps1 -Points after -MatchRestart no
#>
[CmdletBinding()]
param(
    # 跑哪些时点:before、during、after,逗号分隔。
    [string[]]$Points = @('before', 'during', 'after'),
    # 是否同时重启 match:no、yes,或 both(两种各跑一遍)。
    [ValidateSet('both', 'no', 'yes')][string]$MatchRestart = 'both',
    # 新战斗服(与 match)就绪后,多少秒内这一局必须被作废:取证退避上限 30 秒 + 两次观察相隔 30 秒 + 重试 5 秒 + 余量。
    [int]$AbortDeadlineSeconds = 75,
    # 作废与就绪都发生之后(建房前被杀时只看就绪),多少秒内必须开出新的一局。
    [int]$RequeueDeadlineSeconds = 60,
    # 每一格里机器人的总时限。
    [int]$CellDeadlineSeconds = 600,
    # 六格各用一个账号:robot_<AccountBase> 起连续六个。上一次失败留下的会话可能还没清,重跑时可以换一段。
    [int]$AccountBase = 9963,
    # 演练哪个区;0 = 这套服开着的第一个区。
    [int]$Zone = 0,
    # 现场目录;默认 run/logs/fault-drill/battle-crash-<时刻>。
    [string]$OutDir = '',
    # 不重新编译 robot.exe(它必须已经认识 fault-drill 模式)。
    [switch]$SkipRobotBuild
)
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'lib/fault_drill_common.ps1')

# 与 match 的工作租约一致(go/match 的建房工作租约 120 秒):match 重启后,「建房中」的局要等它到期才会被恢复。
$workLeaseSeconds = 120
$allPoints = @('before', 'during', 'after')
# 战斗服的故障点(cpp/nodes/battle/battle_fault_point.h 的 kEnv 与名字)。
$faultPointEnv = 'BATTLE_FAULT_POINT'
$faultPointName = 'crash_before_create_battle_reply'

# 正在跑的战斗服是不是开着故障点:看它当前的 stderr 里有没有 armed 那一行。每次启动前上一轮的日志已挪进归档,
# 当前文件只属于正在跑的这个进程。
function Test-FaultDrillBattleArmed {
    param([Parameter(Mandatory)]$Context)
    $battle = Get-FaultDrillService $Context 'battle'
    if (-not $battle.Process) { return $false }
    $stderr = Join-Path (Get-FaultDrillLogDirectory $Context $battle) "$($battle.Key).stderr.log"
    (Read-FaultDrillSharedText $stderr).Contains('[FaultPoint] armed: ')
}

# 开着故障点的战斗服还活着(「建房中」一格没走到建房就失败了,或上一次演练留下的):杀掉、不带故障点补起。
# 尽力而为,失败只打印,不盖过调用方原来的失败原因。
function Reset-FaultDrillArmedBattle {
    param([Parameter(Mandatory)]$Context)
    try {
        if (-not (Test-FaultDrillBattleArmed $Context)) { return }
        Write-Host '[fault-drill] the running battle node has the fault point armed; restarting it without one'
        $null = Stop-FaultDrillService $Context 'battle'
        Wait-FaultDrillServerRestart -Restart (Start-FaultDrillServerRestart $Context 'disarm')
    } catch {
        Write-Host "[fault-drill] could not restart the battle node without the fault point: $($_.Exception.Message)" -ForegroundColor Red
    }
}

# 跑一格,返回判定。抛错(等待超时、机器人腿提前退出)由调用方按这一格失败处理。
function Invoke-FaultDrillBattleCrashCell {
    param([Parameter(Mandatory)]$Context, [Parameter(Mandatory)][string]$Point, [Parameter(Mandatory)][bool]$WithMatch, [Parameter(Mandatory)][string]$Account)
    $label = "$Point-$(if ($WithMatch) { 'match-restarted' } else { 'match-kept' })"
    Assert-FaultDrillServicesRunning $Context @('gate', 'scene', 'battle', 'match', 'login', 'scene_manager', 'player_locator')

    # 上一格被杀的战斗服注册还没过期时先等它过期:每一格都从「只有一个战斗服在册」开始,互不影响。
    $battleZone = (Get-FaultDrillService $Context 'battle').Zone
    $single = Wait-FaultDrillCondition -TimeoutSeconds 240 -PollMilliseconds 2000 -Condition {
        @(Get-FaultDrillRegisteredNode -Name battle -Zone $battleZone).Count -eq 1
    }
    if (-not $single) { throw 'expected exactly one battle node registered in etcd before the cell starts (a stale registration did not expire within 240s)' }
    $oldBattle = @(Get-FaultDrillRegisteredNode -Name battle -Zone $battleZone | ForEach-Object Uuid)
    $oldMatchProcessId = (Get-FaultDrillService $Context 'match').ProcessId

    # 0. 建房中:把战斗服换成开着故障点的。等被换下的那个的注册过期,match 只能把局放到开着故障点的这一个上。
    if ($Point -eq 'during') {
        $script:serversKilled = $true
        $null = Stop-FaultDrillService $Context 'battle'
        Wait-FaultDrillRegistrationExpired -Name battle -Zone $battleZone -OldUuids $oldBattle
        $armedSince = [DateTimeOffset]::Now
        $script:restart = Start-FaultDrillServerRestart $Context "$label.arm" -Environment @{ $faultPointEnv = $faultPointName }
        Wait-FaultDrillServerRestart -Restart $script:restart
        $armedNode = Wait-FaultDrillCondition -TimeoutSeconds 300 -Condition {
            @(Get-FaultDrillRegisteredNode -Name battle -Zone $battleZone | Where-Object { $_.Uuid -notin $oldBattle }) | Select-Object -First 1
        }
        if (-not $armedNode) { throw 'the battle node restarted with the fault point did not register in etcd within 300s' }
        $armedLine = Wait-FaultDrillLogEvent $Context -Name battle -Since $armedSince -Contains '[FaultPoint] armed: ' `
            -Pattern ('^\[FaultPoint\] armed: ' + [regex]::Escape($faultPointName) + ' ') -TimeoutSeconds 30
        if (-not $armedLine) {
            throw "the restarted battle node did not arm the fault point $faultPointName (no armed line in its stderr): rebuild battle.exe and check that BATTLE_RUN_MODE is dev or test"
        }
        $armed = Get-FaultDrillService $Context 'battle'
        if (-not $armed.Process) { throw 'the battle node restarted with the fault point is not running' }
        $oldBattle = @($armedNode.Uuid)
        Write-Host "[fault-drill] [$label] battle instance $($armedNode.Uuid) pid=$($armed.ProcessId) is the only one registered and has $faultPointName armed"
    }

    # 1. 机器人登录并做完地域探测(探测要连战斗服,必须趁它还活着)。
    $leg = Start-FaultDrillRobotLeg $Context -Label $label -Leg 'battle' -Account $Account -DeadlineSeconds $CellDeadlineSeconds `
        -WaitGoFile:($Point -eq 'before') -HoldFirstBattle:($Point -eq 'after')
    $script:legs += $leg
    $null = Wait-FaultDrillPhase -Leg $leg -Name 'battle.entered' -TimeoutSeconds 120

    # 2. 卡时点。
    $heldBattleId = ''
    $faultPointBattleId = ''
    if ($Point -eq 'during') {
        # 机器人排队、成局,建房请求只能落到开着故障点的这一个上;等它自己退出。
        $null = Wait-FaultDrillCondition -TimeoutSeconds 180 -PollMilliseconds 200 -Condition { $armed.Process.HasExited -or $leg.Process.HasExited }
        if (-not $armed.Process.HasExited) {
            if ($leg.Process.HasExited) { throw "robot leg '$label' exited with code $($leg.Process.ExitCode) before the battle node reached the fault point; see $($leg.Log)" }
            throw "the battle node did not reach the fault point $faultPointName within 180s after the robot entered the game"
        }
        $faultPointBattleId = Get-FaultDrillFaultPointBattleId -Name $faultPointName `
            -Events (Get-FaultDrillLogEvent $Context -Name battle -Since $armedSince -Contains '[FaultPoint] ')
        if (-not $faultPointBattleId) { throw "the battle node with $faultPointName armed exited without its fired line in stderr: it crashed or was killed somewhere else" }
        Write-Host "[fault-drill] [$label] the battle node reached the fault point while creating battle $faultPointBattleId and exited"
    } else {
        if ($Point -eq 'after') {
            $heldBattleId = [string](Wait-FaultDrillPhase -Leg $leg -Name 'battle.direct' -TimeoutSeconds 120).battle_id
        }
        $script:serversKilled = $true
        $null = Stop-FaultDrillService $Context 'battle'
    }
    if ($WithMatch) { $null = Stop-FaultDrillService $Context 'match' }
    if ($Point -eq 'before') { Set-FaultDrillSignal -Leg $leg -Name 'battle.go' }

    # 3. 立刻补起,记下就绪时刻:新战斗服注册上;match 也重启时再等它换了进程并且端口连得上,两者取晚。
    $script:restart = Start-FaultDrillServerRestart $Context "$label.restart"
    $fresh = Wait-FaultDrillCondition -TimeoutSeconds 300 -Condition {
        @(Get-FaultDrillRegisteredNode -Name battle -Zone $battleZone | Where-Object { $_.Uuid -notin $oldBattle }) | Select-Object -First 1
    }
    if (-not $fresh) { throw 'the restarted battle node did not register in etcd within 300s' }
    if ($WithMatch) {
        $matchBack = Wait-FaultDrillCondition -TimeoutSeconds 300 -Condition {
            $candidate = Get-FaultDrillService $Context 'match'
            $candidate.Process -and $candidate.ProcessId -ne $oldMatchProcessId -and $candidate.Port -gt 0 -and (Test-FaultDrillTcpPort $candidate.Port)
        }
        if (-not $matchBack) { throw 'the restarted match service did not listen on its port within 300s' }
    }
    $readyAt = [DateTimeOffset]::Now
    Write-Host "[fault-drill] [$label] restarted servers ready at $($readyAt.ToString('HH:mm:ss.fff')) (new battle instance $($fresh.Uuid))"
    Wait-FaultDrillServerRestart -Restart $script:restart

    # 4. 等机器人自救到正常打完一局(或到时限)。
    $robotExit = Wait-FaultDrillRobotLeg -Leg $leg -TimeoutSeconds ($CellDeadlineSeconds + 30)

    # 5. 判定。
    $matchEvents = Get-FaultDrillLogEvent $Context -Name match -Since $leg.StartedAt -Contains 'Battle started successfully', 'aborted early because', 'confirmed gone'
    $verdict = Get-FaultDrillBattleCrashVerdict -Point $Point -MatchRestarted $WithMatch -RobotExitCode $robotExit `
        -Finished (Read-FaultDrillPhase $leg 'battle.finished') -HeldBattleId $heldBattleId -FaultPointBattleId $faultPointBattleId `
        -MatchEvents $matchEvents -ReadyAt $readyAt `
        -AbortDeadlineSeconds $AbortDeadlineSeconds -WorkLeaseSeconds $workLeaseSeconds -RequeueDeadlineSeconds $RequeueDeadlineSeconds
    Add-FaultDrillFailure -Verdict $verdict -Failures (Get-FaultDrillServiceRed -Context $Context -Names 'match', 'battle' -Since $leg.StartedAt)
}

$scenario = 'battle-crash'
$context = $null
$restart = $null
$serversKilled = $false
$legs = @()
$exitCode = 1
try {
    # 经 pwsh -File 传进来的 "before,during,after" 是一个字符串,这里拆开再校验。
    $Points = @($Points | ForEach-Object { ([string]$_) -split '[,;]' } | ForEach-Object { $_.Trim().ToLowerInvariant() } | Where-Object { $_ -ne '' })
    $unknown = @($Points | Where-Object { $_ -notin $allPoints })
    if ($unknown.Count -gt 0) { throw "unknown point(s): $($unknown -join ', '); valid points are $($allPoints -join ', ')" }
    $matchModes = @(switch ($MatchRestart) { 'no' { $false } 'yes' { $true } default { $false; $true } })

    # 故障点只给「建房中」那一格补起的战斗服开:本 shell 里设着它,别的格子(以及中途失败时的补起)也会把它带给战斗服。
    if (-not [string]::IsNullOrEmpty([Environment]::GetEnvironmentVariable($faultPointEnv, 'Process'))) {
        throw "$faultPointEnv is set in this shell; unset it first: the drill sets it only for the battle node it restarts in a during cell"
    }
    $context = New-FaultDrillContext -Scenario $scenario -OutDir $OutDir -Zone $Zone
    # 上一次演练中途失败可能留下开着故障点的战斗服。
    Reset-FaultDrillArmedBattle -Context $context
    if (Test-FaultDrillBattleArmed -Context $context) {
        throw 'the running battle node has the fault point armed and could not be restarted without it; stop it and rerun tools/scripts/start_game.ps1 without BATTLE_FAULT_POINT'
    }
    if (-not $SkipRobotBuild) { Build-FaultDrillRobot $context }

    $cellResults = [Collections.Generic.List[object]]::new()
    foreach ($point in $allPoints) {
        if ($point -notin $Points) { continue }
        foreach ($withMatch in $matchModes) {
            # 账号按格子在六格里的固定位置取,只跑其中几格时账号也不变。
            $account = 'robot_{0:d4}' -f ($AccountBase + $allPoints.IndexOf($point) * 2 + [int]$withMatch)
            Write-Host "[fault-drill] ---- cell point=$point match_restart=$(if ($withMatch) { 'yes' } else { 'no' }) account=$account ----"
            $serversKilled = $false
            $restart = $null
            try {
                $cellVerdict = Invoke-FaultDrillBattleCrashCell -Context $context -Point $point -WithMatch $withMatch -Account $account
            } catch {
                $cellVerdict = New-FaultDrillVerdict -Failures @("drill aborted: $($_.Exception.Message)")
                if ($serversKilled) { Restore-FaultDrillServer -Context $context -Restart $restart }
                # 「建房中」一格没走到建房就失败时,开着故障点的战斗服还活着:换回不带故障点的,免得下一格一建房就崩。
                if ($point -eq 'during') { Reset-FaultDrillArmedBattle -Context $context }
            }
            foreach ($leg in $legs) { Stop-FaultDrillRobotLeg $leg }
            $cellResults.Add([pscustomobject]@{ Point = $point; MatchRestart = $withMatch; Verdict = $cellVerdict })
            $cellLine = Format-FaultDrillResultLine -Scenario $scenario -Verdict $cellVerdict -Extra @{ point = $point; match_restart = $(if ($withMatch) { 'yes' } else { 'no' }) }
            Write-Host ($cellLine -replace '^FAULT_DRILL_', 'FAULT_DRILL_CELL_')
            Add-Content -LiteralPath (Join-Path $context.OutDir 'cells.txt') -Value ($cellLine -replace '^FAULT_DRILL_', 'FAULT_DRILL_CELL_') -Encoding utf8
        }
    }
    $exitCode = Complete-FaultDrill -Context $context -Verdict (Get-FaultDrillBattleCrashSummary -CellResults $cellResults.ToArray())
} catch {
    $exitCode = Complete-FaultDrillAbort -Context $context -Scenario $scenario -Message $_.Exception.Message
} finally {
    foreach ($leg in $legs) { Stop-FaultDrillRobotLeg $leg }
}
exit $exitCode
