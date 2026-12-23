#requires -Version 7
<#
.SYNOPSIS
    故障演练 3:网关崩溃后,卡在孤儿会话租约到期清理的那一刻重登,一次进场成功。
.DESCRIPTION
    对应 2026-12-10 事故报告的 §6.2(docs/ops/incident-battle-create-crash-and-unknown-recovery-hang-2026-12-10.md):
    网关崩溃留下的孤儿会话 30 秒租约到期、player_locator 正在清理的那一刻,重登的 EnterGame 被拒,客户端收到进入场景失败的提示。
    修复后 login 遇到「上一条会话还在清理」先等(至多 25 秒)再重做提交。

    步骤(每一步的理由与否决的做法见 docs/design/smoke-only-defect-gates.md 第 7 节 C):
      1. hold 腿登录进场;
      2. 强杀网关,hold 腿不发下线直接退出(客户端随网关一起没了),场景服上留着这名玩家的实体;
      3. 立刻重跑 start_game.ps1 补起网关;
      4. 等 player_locator 的清扫器把孤儿会话转成断线保活(死网关的注册消失后连续两拍见不到它:通常 1~2 分钟,注册要等租约过期时最长约 3 分钟);
      5. enter-once 腿登录待命(不发 EnterGame);
      6. 盯 player_locator 的清理日志:它开始处理这条到期租约的那一刻放行 EnterGame。不是从第 4 步数 30 秒——
         清理器在租约到期后 0~16 秒才轮到它,数秒卡不准;
      7. 按机器人的结果文件与 login / player_locator 的日志判定。

    退出码:0 = 一次进场成功,login 记了「上一条会话还在清理,等一等」之后记了 EnterGame complete;
            1 = 期望被违反、等待超时或环境没备好;
            2 = EnterGame 没落在清理窗口里(login 没有那条等待日志),不算通过。
    结果行的 cleanup_window_s 是「清理中」持续了多久:约 2 秒是正常,30 秒以上说明租约清理没有按 scene_manager 给的重试提示
    提前重试(go/player_locator/internal/logic/leasemonitor.go 的 scheduleCleanupRetry),login 的等待盖不住。
    前置:这套服已经用 tools/scripts/start_game.ps1 起好。只面向本机回环环境,全程约 3~4 分钟(旧注册要等租约过期时约 5 分钟)。
.EXAMPLE
    pwsh -NoProfile -File tools/scripts/fault_drill_gate_orphan_lease.ps1
#>
[CmdletBinding()]
param(
    # 演练用的机器人账号(要带 robot_ 前缀)。上一次演练失败后留下的会话可能还没清,重跑时可以换一个。
    [string]$Account = 'robot_9962',
    # 演练哪个区;0 = 这套服开着的第一个区。
    [int]$Zone = 0,
    # 杀网关之后,最多等多久清扫器把孤儿会话转成断线保活:注册租约 60 秒 + 清扫两拍 120 秒 + 余量。
    [int]$OrphanTimeoutSeconds = 240,
    # 现场目录;默认 run/logs/fault-drill/gate-orphan-lease-<时刻>。
    [string]$OutDir = '',
    # 不重新编译 robot.exe(它必须已经认识 fault-drill 模式)。
    [switch]$SkipRobotBuild
)
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'lib/fault_drill_common.ps1')

$scenario = 'gate-orphan-lease'
$context = $null
$restart = $null
$serversKilled = $false
$legs = @()
$exitCode = 1
try {
    $context = New-FaultDrillContext -Scenario $scenario -OutDir $OutDir -Zone $Zone
    Assert-FaultDrillServicesRunning $context @('gate', 'scene', 'scene_manager', 'login', 'player_locator')
    if (-not $SkipRobotBuild) { Build-FaultDrillRobot $context }

    # 1. 机器人登录进场。
    $hold = Start-FaultDrillRobotLeg $context -Label 'hold' -Leg 'hold' -Account $Account -DeadlineSeconds 900
    $legs += $hold
    $playerId = [string](Wait-FaultDrillPhase -Leg $hold -Name 'hold.ready' -TimeoutSeconds 90).player_id
    $id = [regex]::Escape($playerId)
    Write-Host "[fault-drill] player $playerId is online in the scene"

    # 2. 强杀网关。没有人替这条会话发下线:它在 player_locator 里还是在线,场景服上的实体成了没人管的僵尸。
    $serversKilled = $true
    $killedGate = Stop-FaultDrillService $context 'gate'
    Set-FaultDrillSignal -Leg $hold -Name 'hold.stop'
    $null = Wait-FaultDrillRobotLeg -Leg $hold -TimeoutSeconds 15

    # 3. 立刻补起网关(不等旧注册过期:清扫器按实例认死网关,新旧网关同时在册不影响它)。
    $restart = Start-FaultDrillServerRestart $context 'restart'
    Wait-FaultDrillServerRestart -Restart $restart

    # 4. 等清扫器判定孤儿会话。
    Write-Host "[fault-drill] waiting for player_locator to turn the orphaned session into DISCONNECTING (up to ${OrphanTimeoutSeconds}s after the kill)..."
    $orphanWait = [math]::Max(30, $OrphanTimeoutSeconds - [int]([DateTimeOffset]::Now - $killedGate.KilledAt).TotalSeconds)
    $orphan = Wait-FaultDrillLogEvent -Context $context -Name player_locator -Since $killedGate.KilledAt -Contains 'orphaned ONLINE session' `
        -Pattern "GateSweeper: orphaned ONLINE session -> DISCONNECTING player=$id(\D|`$)" -TimeoutSeconds $orphanWait -PollMilliseconds 1000
    if (-not $orphan) {
        throw "player_locator did not turn the orphaned session of player $playerId into DISCONNECTING within ${OrphanTimeoutSeconds}s after the gate was killed"
    }
    Write-Host '[fault-drill] orphaned session detected; its disconnect lease is running'

    # 5. 现在才登录待命:离租约到期还有约 30 秒,登录只要一两秒。太早待命只是让一条没进游戏的连接白白挂着。
    $enter = Start-FaultDrillRobotLeg $context -Label 'enter' -Leg 'enter-once' -Account $Account -DeadlineSeconds 180 -WaitGoFile
    $legs += $enter
    $null = Wait-FaultDrillPhase -Leg $enter -Name 'enter.armed' -TimeoutSeconds 25

    # 6. 卡时点。清理器第一次处理这条租约时,场景服上的僵尸实体还没放,它记「等持有者释放」:这一刻会话键已删、
    #    认领未结,正是重登会撞上「清理中」的窗口。先见到 lease expired(没有等待释放这一步)也放行,由判定给出「没走到」。
    $cleanup = Wait-FaultDrillLogEvent -Context $context -Name player_locator -Since $killedGate.KilledAt `
        -Contains 'LeaseMonitor: waiting for location holder to release', 'LeaseMonitor: lease expired' `
        -Pattern "LeaseMonitor: (waiting for location holder to release|lease expired) player=$id(\D|`$)" -TimeoutSeconds 90 -PollMilliseconds 100
    if (-not $cleanup) {
        throw "player_locator did not start cleaning up the expired lease of player $playerId within 90s after the robot was armed"
    }
    Set-FaultDrillSignal -Leg $enter -Name 'enter.go'
    Write-Host "[fault-drill] lease cleanup seen ($(Format-FaultDrillExcerpt $cleanup.Content 70)); EnterGame released"
    $enterExit = Wait-FaultDrillRobotLeg -Leg $enter -TimeoutSeconds 60
    $enterResult = Read-FaultDrillPhase $enter 'enter.result'

    # 7. 判定。
    $verdict = Get-FaultDrillGateOrphanLeaseVerdict -PlayerId $playerId -EnterResult $enterResult -EnterExitCode $enterExit `
        -LoginEvents (Get-FaultDrillLogEvent $context -Name login -Since $enter.StartedAt -Contains 'EnterGame', 'enter-session') `
        -LocatorEvents (Get-FaultDrillLogEvent $context -Name player_locator -Since $killedGate.KilledAt -Contains 'LeaseMonitor: ')
    $red = Get-FaultDrillServiceRed -Context $context -Names 'login', 'player_locator', 'scene_manager', 'scene', 'gate' -Since $context.StartedAt
    $verdict = Add-FaultDrillFailure -Verdict $verdict -Failures $red
    $exitCode = Complete-FaultDrill -Context $context -Verdict $verdict -Extra @{ player_id = $playerId }
} catch {
    $exitCode = Complete-FaultDrillAbort -Context $context -Scenario $scenario -Message $_.Exception.Message
    if ($null -ne $context -and $serversKilled) { Restore-FaultDrillServer -Context $context -Restart $restart }
} finally {
    foreach ($leg in $legs) { Stop-FaultDrillRobotLeg $leg }
}
exit $exitCode
