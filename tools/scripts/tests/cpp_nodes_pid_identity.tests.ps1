#requires -Version 7
<#
.SYNOPSIS
    cpp_nodes.ps1 认 PID 文件里的 PID 之前先核对可执行文件:重启后同一个号被别的程序重用时,
    start 不把它当成「已在运行」,stop 不杀它,status 不报 RUNNING。
.DESCRIPTION
    只加载 cpp_nodes.ps1 的 AST 里的函数与节点目录(纯字面量);进程查询、停进程与 PID 文件读写都用桩。
    不起、不停任何真实进程,不读写真实的 run/pids。
.EXAMPLE
    pwsh -File tools/scripts/tests/cpp_nodes_pid_identity.tests.ps1
#>
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"

$launcherPath = Join-Path $PSScriptRoot '../cpp_nodes.ps1'
$parseErrors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($launcherPath, [ref]$null, [ref]$parseErrors)
if ($parseErrors.Count) { throw ($parseErrors | Out-String) }
foreach ($definition in $ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    . ([scriptblock]::Create($definition.Extent.Text))
}
# 真实节点目录:是纯字面量哈希表,只对它的右值求值,不执行脚本其它部分。
$catalogueAssignment = $ast.Find({ param($node) $node -is [System.Management.Automation.Language.AssignmentStatementAst] -and $node.Left.Extent.Text -eq '$NodeCatalogue' }, $false)
if (-not $catalogueAssignment) { throw '在 cpp_nodes.ps1 中找不到 $NodeCatalogue 赋值' }
$NodeCatalogue = & ([scriptblock]::Create($catalogueAssignment.Right.Extent.Text))
# 只用来拼路径,不建目录。
$BinDir = Join-Path ([IO.Path]::GetTempPath()) 'mmorpg-cpp-pid-identity-fixture/bin'
$Nodes = @()

# ── 桩(定义在加载脚本函数之后,同名的以桩为准)───────────────────────
$script:Processes = @{}
$script:PidMap = [pscustomobject]@{}
$script:Stopped = @()
$script:Written = $null
function Get-Process {
    [CmdletBinding()] param([int]$Id)
    if ($script:Processes.ContainsKey($Id)) { return $script:Processes[$Id] }
    return $null
}
function Stop-Process {
    [CmdletBinding()] param([Parameter(ValueFromPipeline = $true)]$InputObject, [int]$Id, [switch]$Force)
    process { $script:Stopped += @(if ($null -ne $InputObject) { $InputObject.Id } else { $Id }) }
}
# stop 默认先发 Ctrl+C;本文件只核对「动哪些进程」,用 -ForceStop 走强杀分支。优雅停另见 cpp_nodes_graceful_stop.tests.ps1。
# 这个桩保证本文件无论如何都不会向真实进程发信号。
$ForceStop = $true
$StopTimeoutSeconds = 40
function Send-NodeStopSignal { param([int]$ProcessId) throw "本文件不该发停机信号: PID $ProcessId" }
function Read-PidFile { return $script:PidMap }
function Write-PidFile { param($Map) $script:Written = $Map }
function New-TestProcess([int]$ProcessId, [string]$Path, [bool]$HasExited = $false) {
    return [pscustomobject]@{ Id = $ProcessId; HasExited = $HasExited; Path = $Path }
}
function Reset-TestState {
    $script:Processes = @{}
    $script:Stopped = @()
    $script:Written = $null
}

Test-Case '实例键去掉区前缀与序号就是节点名;认不出的键没有可执行文件' {
    foreach ($case in @(@('gate', 'gate'), @('gate_2', 'gate'), @('z1_scene', 'scene'), @('z2_scene_3', 'scene'), @('z990017_battle', 'battle'))) {
        Assert-Equal $case[1] (Get-NodeNameFromInstanceKey -InstanceKey $case[0]) "$($case[0]) 的节点名"
    }
    Assert-Equal (Join-Path $BinDir 'gate.exe') (Get-NodeExecutablePath -InstanceKey 'z1_gate_2') 'gate 实例对应 bin 下的 gate.exe'
    Assert-Equal $null (Get-NodeExecutablePath -InstanceKey 'robot') '目录里没有的节点不认'
}

Test-Case '只有「还活着且可执行文件就是这个节点的 exe」的进程才算被跟踪' {
    Reset-TestState
    $gateExe = Join-Path $BinDir 'gate.exe'
    $script:Processes[101] = New-TestProcess 101 $gateExe.ToUpperInvariant()
    $script:Processes[102] = New-TestProcess 102 'C:\Program Files\Editor\editor.exe'
    $script:Processes[103] = New-TestProcess 103 $gateExe -HasExited $true
    $script:Processes[104] = New-TestProcess 104 $null
    Assert-Equal 101 (Get-TrackedNodeProcess -ProcessId 101 -ExecutablePath $gateExe).Id '同一个 exe(路径大小写不同)认'
    Assert-Equal $null (Get-TrackedNodeProcess -ProcessId 102 -ExecutablePath $gateExe) '重启后号被别的程序重用:不认'
    Assert-Equal $null (Get-TrackedNodeProcess -ProcessId 103 -ExecutablePath $gateExe) '已退出:不认'
    Assert-Equal $null (Get-TrackedNodeProcess -ProcessId 104 -ExecutablePath $gateExe) '读不到路径(别的用户的进程):不认'
    Assert-Equal $null (Get-TrackedNodeProcess -ProcessId 105 -ExecutablePath $gateExe) '查不到:不认'
    Assert-Equal $null (Get-TrackedNodeProcess -ProcessId 101 -ExecutablePath '') '认不出的键没有 exe:一律不认'
}

Test-Case 'stop 只杀核对过的节点进程:号被别的程序重用、已退出、认不出的键都不碰,记录全部清掉' {
    Reset-TestState
    $script:Processes[101] = New-TestProcess 101 (Join-Path $BinDir 'gate.exe')
    $script:Processes[202] = New-TestProcess 202 'C:\Program Files\Editor\editor.exe'
    $script:Processes[404] = New-TestProcess 404 (Join-Path $BinDir 'robot.exe')
    $script:PidMap = [pscustomobject]@{ z1_gate = 101; z1_scene = 202; z1_battle = 303; robot = 404 }
    $Nodes = @()
    Invoke-Stop
    Assert-Equal '101' ($script:Stopped -join ',') '只杀了还是 gate.exe 的 101'
    Assert-Equal 0 @($script:Written.PSObject.Properties).Count '四条记录都清掉:不是本节点的号留着也没用'
}

Test-Case 'stop 按节点名过滤时,只动点名的节点,其余记录原样保留' {
    Reset-TestState
    $script:Processes[101] = New-TestProcess 101 (Join-Path $BinDir 'gate.exe')
    $script:Processes[202] = New-TestProcess 202 (Join-Path $BinDir 'scene.exe')
    $script:PidMap = [pscustomobject]@{ z1_gate = 101; z1_scene_2 = 202 }
    $Nodes = @('scene')
    Invoke-Stop
    Assert-Equal '202' ($script:Stopped -join ',') '只杀了 scene'
    Assert-Equal 'z1_gate' (@($script:Written.PSObject.Properties.Name) -join ',') 'gate 的记录还在'
}

Test-Case '契约:start、stop、status 不直接按 PID 查进程,一律经 Get-TrackedNodeProcess 核对' {
    foreach ($functionName in @('Invoke-Start', 'Invoke-Stop', 'Invoke-Status')) {
        $definition = $ast.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $functionName }, $false)
        Assert-True ($null -ne $definition) "找到 $functionName"
        $direct = @($definition.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Get-Process' }, $true))
        Assert-Equal 0 $direct.Count "$functionName 直接调用了 Get-Process:PID 文件里的号可能已被别的程序重用"
        $verified = @($definition.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Get-TrackedNodeProcess' }, $true))
        Assert-True ($verified.Count -gt 0) "$functionName 用 Get-TrackedNodeProcess 核对 PID"
    }
}

exit (Complete-TestRun -SuiteName 'cpp_nodes PID 核对')
