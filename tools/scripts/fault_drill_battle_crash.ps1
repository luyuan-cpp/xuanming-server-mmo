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
      2. 按时点强杀 battle.exe(需要时连 match 一起杀):
           before = 先杀,再放行机器人排队;
           during = 机器人的排队被受理后立刻杀(可用 -KillDelayMs 往后挪);
           after  = 机器人拿到这一局的战斗直连后杀(这一局确定已经建成);
      3. 立刻重跑 start_game.ps1 补起(不等旧注册过期:新实例在原地址应答,match 据此判定旧实例已不在);
      4. 机器人按客户端的做法自救:直连不通就补签,被放出来就重新排队,直到正常打完一局;
      5. 按 match 的日志与机器人的结果判定。

    「建房中」没有稳定的外部卡点(能力查询成功到建房请求发出只有两次落库,几十毫秒)。这里退而求其次:
    杀的时刻尽量贴近,实际落在哪由 match 的日志归类(结果里的 landed=),并按实际落点的期望判定。
    请求 during 而落在 before 或 after 不算失败;这条路径确定性的覆盖在 match 的单测里
    (go/match/internal/logic/instance_loss_suspect_wiring_test.go)。

    退出码:0 = 选中的格子全部通过;1 = 有格子不通过、等待超时或环境没备好。
    前置:这套服已经用 tools/scripts/start_game.ps1 起好。只面向本机回环环境,六格全跑约 20~35 分钟。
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
    # during 时点:排队被受理后再等多少毫秒才杀。
    [int]$KillDelayMs = 0,
    # 新战斗服(与 match)就绪后,多少秒内这一局必须被作废:取证退避上限 30 秒 + 两次观察相隔 30 秒 + 重试 5 秒 + 余量。
    [int]$AbortDeadlineSeconds = 75,
    # 作废后(或建房前被杀时,就绪后)多少秒内必须开出新的一局。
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

    # 1. 机器人登录并做完地域探测(探测要连战斗服,必须趁它还活着)。
    $leg = Start-FaultDrillRobotLeg $Context -Label $label -Leg 'battle' -Account $Account -DeadlineSeconds $CellDeadlineSeconds `
        -WaitGoFile:($Point -eq 'before') -HoldFirstBattle:($Point -eq 'after')
    $script:legs += $leg
    $null = Wait-FaultDrillPhase -Leg $leg -Name 'battle.entered' -TimeoutSeconds 120

    # 2. 卡时点。
    $heldBattleId = ''
    if ($Point -eq 'during') {
        $null = Wait-FaultDrillPhase -Leg $leg -Name 'battle.queued.1' -TimeoutSeconds 60
        if ($KillDelayMs -gt 0) { Start-Sleep -Milliseconds $KillDelayMs }
    } elseif ($Point -eq 'after') {
        $heldBattleId = [string](Wait-FaultDrillPhase -Leg $leg -Name 'battle.direct' -TimeoutSeconds 120).battle_id
    }
    $script:serversKilled = $true
    $null = Stop-FaultDrillService $Context 'battle'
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
        -Finished (Read-FaultDrillPhase $leg 'battle.finished') -HeldBattleId $heldBattleId -MatchEvents $matchEvents -ReadyAt $readyAt `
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

    $context = New-FaultDrillContext -Scenario $scenario -OutDir $OutDir -Zone $Zone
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
