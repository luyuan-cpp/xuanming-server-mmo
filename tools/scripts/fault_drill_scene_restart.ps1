#requires -Version 7
<#
.SYNOPSIS
    故障演练 1:机器人在线时强杀场景服与 scene_manager,重启完立刻进场,第一次就成功。
.DESCRIPTION
    对应 2026-12-09 的事故(docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md):整服重启后,
    玩家的位置还记在旧场景服实例名下,新场景服拿回了同一个节点号,scene_manager 的再入屏障把进场挡了多次。

    步骤(每一步的理由与否决的做法见 docs/design/smoke-only-defect-gates.md 第 7 节 C):
      1. hold 腿登录进场并留在线上;
      2. 强杀场景服与 scene_manager;
      3. 等旧场景服的注册从注册中心过期(新进程才会拿回原节点号),重跑 start_game.ps1 补起。注册一消失,网关约 3 秒后
         断开 hold 腿(docs/design/scene-node-loss-player-recovery.md),它的 30 秒断线租约从这时开始走;
      4. 补起完立刻由 enter-once 腿用同一账号登录,只发一次 EnterGame。再入屏障 20 秒,从「scene_manager 起来」与
         「新场景服注册」两者中晚的那个起算,这时还没过:login 在服务端等到能进为止,玩家只点一次。断线租约还没到期时
         login 等的是 scene_manager 放行;到期了(补起超过约 30 秒)等的是 player_locator 清完上一条会话,清理也要等同一道屏障;
      5. 按机器人的结果文件与 gate / login / scene_manager 的日志判定。

    退出码:0 = 网关断开了 hold 腿、一次进场成功、login 替玩家等过,走的是「原节点号被新进程顶替」的放行(path=owner-replaced)
                或「断线租约先到期、清理等过屏障」(path=session-cleanup);
            1 = 期望被违反、等待超时或环境没备好;
            2 = 没走到那两条路径(结果行的 path= 是别的值,或 login_waited=False),不算通过。
    前置:这套服已经用 tools/scripts/start_game.ps1 起好。只面向本机回环环境,全程约 2~3 分钟(旧注册要等租约过期时约 3~4 分钟)。
.EXAMPLE
    pwsh -NoProfile -File tools/scripts/fault_drill_scene_restart.ps1
#>
[CmdletBinding()]
param(
    # 演练用的机器人账号(要带 robot_ 前缀)。上一次演练失败后留下的会话可能还没清,重跑时可以换一个。
    [string]$Account = 'robot_9961',
    # 演练哪个区;0 = 这套服开着的第一个区。
    [int]$Zone = 0,
    # 现场目录;默认 run/logs/fault-drill/scene-restart-<时刻>。
    [string]$OutDir = '',
    # 不重新编译 robot.exe(它必须已经认识 fault-drill 模式)。
    [switch]$SkipRobotBuild
)
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'lib/fault_drill_common.ps1')

$scenario = 'scene-restart'
$context = $null
$restart = $null
$serversKilled = $false
$legs = @()
$exitCode = 1
try {
    $context = New-FaultDrillContext -Scenario $scenario -OutDir $OutDir -Zone $Zone
    Assert-FaultDrillServicesRunning $context @('gate', 'scene', 'scene_manager', 'login', 'player_locator')
    if (-not $SkipRobotBuild) { Build-FaultDrillRobot $context }

    # 1. 机器人登录进场并留在线上:位置记在即将被杀的那个场景服实例名下。
    $hold = Start-FaultDrillRobotLeg $context -Label 'hold' -Leg 'hold' -Account $Account -DeadlineSeconds 900
    $legs += $hold
    $playerId = [string](Wait-FaultDrillPhase -Leg $hold -Name 'hold.ready' -TimeoutSeconds 90).player_id
    Write-Host "[fault-drill] player $playerId is online in the scene"

    # 2. 强杀场景服与 scene_manager。
    $oldScene = @(Get-FaultDrillRegisteredNode -Name scene -Zone $context.Zone | ForEach-Object Uuid)
    if ($oldScene.Count -eq 0) { throw "no scene node is registered in etcd for zone $($context.Zone)" }
    $serversKilled = $true
    $sceneKilledAt = (Stop-FaultDrillService $context 'scene').KilledAt
    $null = Stop-FaultDrillService $context 'scene_manager'

    # 3. 旧注册过期后再重启:新场景服取最小的空闲节点号,旧注册还占着号时它拿到的是另一个号,走不到要演练的路径。
    Wait-FaultDrillRegistrationExpired -Name scene -Zone $context.Zone -OldUuids $oldScene
    $restart = Start-FaultDrillServerRestart $context 'restart'
    Wait-FaultDrillServerRestart -Restart $restart

    # 4. 同一账号立刻重登,只发一次 EnterGame。不等屏障过去:玩家就是服一起来就点进入的,屏障剩下的时间由 login 替他等。
    $enterAt = [DateTimeOffset]::Now
    $enter = Start-FaultDrillRobotLeg $context -Label 'enter' -Leg 'enter-once' -Account $Account -DeadlineSeconds 60
    $legs += $enter
    $enterExit = Wait-FaultDrillRobotLeg -Leg $enter -TimeoutSeconds 90
    $enterResult = Read-FaultDrillPhase $enter 'enter.result'
    Set-FaultDrillSignal -Leg $hold -Name 'hold.stop'
    $null = Wait-FaultDrillRobotLeg -Leg $hold -TimeoutSeconds 15

    # 5. 判定。scene_manager 的日志从杀场景服算起:断线租约先到期时,清理在 enter-once 腿启动之前就开始等屏障了。
    $verdict = Get-FaultDrillSceneRestartVerdict -PlayerId $playerId -EnterResult $enterResult -EnterExitCode $enterExit `
        -GateEvents (Get-FaultDrillLogEvent $context -Name gate -Since $sceneKilledAt -Contains 'scene node is gone') `
        -LoginEvents (Get-FaultDrillLogEvent $context -Name login -Since $enterAt -Contains 'EnterGame', '[enter-scene]', '[enter-session]') `
        -SceneManagerEvents (Get-FaultDrillLogEvent $context -Name scene_manager -Since $sceneKilledAt -Contains 'reentry barrier', 'treating as unowned', '[LeaveRelease]')
    $red = Get-FaultDrillServiceRed -Context $context -Names 'login', 'scene_manager', 'player_locator', 'scene', 'gate' -Since $context.StartedAt
    $verdict = Add-FaultDrillFailure -Verdict $verdict -Failures $red
    $exitCode = Complete-FaultDrill -Context $context -Verdict $verdict -Extra @{ player_id = $playerId }
} catch {
    $exitCode = Complete-FaultDrillAbort -Context $context -Scenario $scenario -Message $_.Exception.Message
    if ($null -ne $context -and $serversKilled) { Restore-FaultDrillServer -Context $context -Restart $restart }
} finally {
    foreach ($leg in $legs) { Stop-FaultDrillRobotLeg $leg }
}
exit $exitCode
