#requires -Version 7
<#
.SYNOPSIS
    故障演练 1:机器人在线时强杀场景服与 scene_manager,重启后第一次进场就成功。
.DESCRIPTION
    对应 2026-12-09 的事故(docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md):整服重启后,
    玩家的位置还记在旧场景服实例名下,新场景服拿回了同一个节点号,scene_manager 的再入屏障把进场挡了多次。

    步骤(每一步的理由与否决的做法见 docs/design/smoke-only-defect-gates.md 第 7 节 C):
      1. hold 腿登录进场并留在线上;
      2. 强杀场景服与 scene_manager;
      3. 等旧场景服的注册从注册中心过期(新进程才会拿回原节点号),重跑 start_game.ps1 补起;
      4. 再等 BarrierWaitSeconds:再入屏障 20 秒,从「scene_manager 起来」与「新场景服注册」两者中晚的那个起算;
      5. enter-once 腿用同一账号登录,只发一次 EnterGame;
      6. 按机器人的结果文件与 login / scene_manager 的日志判定。

    退出码:0 = 一次进场成功、没有再入屏障拒绝、scene_manager 走的是「原节点号被新进程顶替」的放行;
            1 = 期望被违反、等待超时或环境没备好;
            2 = 没走到那条路径(结果行的 path= 不是 owner-replaced),不算通过。
    前置:这套服已经用 tools/scripts/start_game.ps1 起好。只面向本机回环环境,全程约 5~6 分钟。
.EXAMPLE
    pwsh -NoProfile -File tools/scripts/fault_drill_scene_restart.ps1
#>
[CmdletBinding()]
param(
    # 演练用的机器人账号(要带 robot_ 前缀)。上一次演练失败后留下的会话可能还没清,重跑时可以换一个。
    [string]$Account = 'robot_9961',
    # 演练哪个区;0 = 这套服开着的第一个区。
    [int]$Zone = 0,
    # 重启完成后再等多久才进场。
    [int]$BarrierWaitSeconds = 25,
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
    $null = Stop-FaultDrillService $context 'scene'
    $null = Stop-FaultDrillService $context 'scene_manager'

    # 3. 旧注册过期后再重启:新场景服取最小的空闲节点号,旧注册还占着号时它拿到的是另一个号,走不到要演练的路径。
    Wait-FaultDrillRegistrationExpired -Name scene -Zone $context.Zone -OldUuids $oldScene
    $restart = Start-FaultDrillServerRestart $context 'restart'
    Wait-FaultDrillServerRestart -Restart $restart

    # 4. 屏障没过时进场被挡是设计如此(事故报告里登记的残余);要验的是屏障过了以后第一次就放行。
    #    修复之前屏障从第一次有人进场才起算,等多久第一次都会被挡。
    Write-Host "[fault-drill] waiting ${BarrierWaitSeconds}s for the reentry barrier to elapse..."
    Start-Sleep -Seconds $BarrierWaitSeconds

    # 5. 同一账号重登,只发一次 EnterGame。hold 腿那条连接还在,这次登录会顶掉它。
    $enterAt = [DateTimeOffset]::Now
    $enter = Start-FaultDrillRobotLeg $context -Label 'enter' -Leg 'enter-once' -Account $Account -DeadlineSeconds 60
    $legs += $enter
    $enterExit = Wait-FaultDrillRobotLeg -Leg $enter -TimeoutSeconds 90
    $enterResult = Read-FaultDrillPhase $enter 'enter.result'
    Set-FaultDrillSignal -Leg $hold -Name 'hold.stop'
    $null = Wait-FaultDrillRobotLeg -Leg $hold -TimeoutSeconds 15

    # 6. 判定。
    $verdict = Get-FaultDrillSceneRestartVerdict -PlayerId $playerId -EnterResult $enterResult -EnterExitCode $enterExit `
        -LoginEvents (Get-FaultDrillLogEvent $context -Name login -Since $enterAt -Contains 'EnterGame', 'reentry barrier') `
        -SceneManagerEvents (Get-FaultDrillLogEvent $context -Name scene_manager -Since $enterAt -Contains 'reentry barrier', 'treating as unowned')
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
