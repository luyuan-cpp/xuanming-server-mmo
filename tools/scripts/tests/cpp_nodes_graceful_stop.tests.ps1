#requires -Version 7
<#
.SYNOPSIS
    cpp_nodes.ps1 的 stop 先向每个节点的控制台投递 Ctrl+C,让节点走自己的停机(scene 逐个玩家退出存盘),
    到 -StopTimeoutSeconds 还没退出的才强杀;-ForceStop 直接强杀。dev_tools.ps1 的 dev-stop 先停 C++ 节点、再停 Go 服务。
.DESCRIPTION
    只加载 cpp_nodes.ps1 的 AST 里的函数与节点目录(纯字面量);发信号、等退出、进程查询、强杀与 PID 文件读写都用桩。
    不起、不停任何真实进程,不读写真实的 run/pids。为什么这样停见 cpp_nodes.ps1 的 Invoke-Stop 头注释与
    docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md §7.9。
.EXAMPLE
    pwsh -File tools/scripts/tests/cpp_nodes_graceful_stop.tests.ps1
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
$BinDir = Join-Path ([IO.Path]::GetTempPath()) 'mmorpg-cpp-graceful-stop-fixture/bin'
$Nodes = @()
$ForceStop = $false
$StopTimeoutSeconds = 40

# ── 桩(定义在加载脚本函数之后,同名的以桩为准)───────────────────────
# $script:Calls 按发生顺序记 send:<PID> / wait:<PID>:<毫秒> / kill:<PID>。
$script:Processes = @{}
$script:PidMap = [pscustomobject]@{}
$script:Calls = [System.Collections.Generic.List[string]]::new()
$script:SendFails = @()
$script:NeverExits = @()
$script:Written = $null
function Get-Process {
    [CmdletBinding()] param([int]$Id)
    if ($script:Processes.ContainsKey($Id)) { return $script:Processes[$Id] }
    return $null
}
function Stop-Process {
    [CmdletBinding()] param([Parameter(ValueFromPipeline = $true)]$InputObject, [int]$Id, [switch]$Force)
    process { $script:Calls.Add("kill:$(if ($null -ne $InputObject) { $InputObject.Id } else { $Id })") }
}
function Send-NodeStopSignal {
    param([int]$ProcessId)
    $script:Calls.Add("send:$ProcessId")
    return -not ($script:SendFails -contains $ProcessId)
}
function Wait-NodeExit {
    param($Process, [int]$TimeoutMilliseconds)
    $script:Calls.Add("wait:$($Process.Id):$TimeoutMilliseconds")
    return -not ($script:NeverExits -contains $Process.Id)
}
function Read-PidFile { return $script:PidMap }
function Write-PidFile { param($Map) $script:Written = $Map }
function Reset-TestState {
    param([System.Collections.IDictionary]$Tracked)  # 传 [ordered]:发信号、等待的顺序按插入顺序核对
    $script:Processes = @{}
    $script:Calls.Clear()
    $script:SendFails = @()
    $script:NeverExits = @()
    $script:Written = $null
    $map = [ordered]@{}
    foreach ($key in $Tracked.Keys) {
        $procId = $Tracked[$key]
        $map[$key] = $procId
        $script:Processes[$procId] = [pscustomobject]@{ Id = $procId; HasExited = $false; Path = (Get-NodeExecutablePath -InstanceKey $key) }
    }
    $script:PidMap = [pscustomobject]$map
}
function Get-CallsOf([string]$Kind) {
    return (@($script:Calls | Where-Object { $_ -like "${Kind}:*" } | ForEach-Object { ($_ -split ':')[1] }) -join ',')
}

Test-Case '优雅停:向每个节点发 Ctrl+C,时限内退出,不强杀,记录全部清掉' {
    Reset-TestState -Tracked ([ordered]@{ z1_gate = 101; z1_scene = 202; z1_battle = 303 })
    Invoke-Stop
    Assert-Equal '101,202,303' (Get-CallsOf 'send') '三个节点都发了停机信号'
    Assert-Equal '101,202,303' (Get-CallsOf 'wait') '三个节点都等了退出'
    Assert-Equal '' (Get-CallsOf 'kill') '都按时退出,没有强杀'
    Assert-Equal 0 @($script:Written.PSObject.Properties).Count '记录全部清掉'
}

Test-Case '先对全部节点发信号,再逐个等:总时长不是各节点等待之和' {
    Reset-TestState -Tracked ([ordered]@{ z1_gate = 101; z1_scene = 202 })
    Invoke-Stop
    $kinds = @($script:Calls | ForEach-Object { ($_ -split ':')[0] }) -join ','
    Assert-Equal 'send,send,wait,wait' $kinds '两次发信号都在第一次等待之前'
}

Test-Case '等待时限:第一个节点等满 -StopTimeoutSeconds,不超过它' {
    Reset-TestState -Tracked ([ordered]@{ z1_scene = 202 })
    $StopTimeoutSeconds = 40
    Invoke-Stop
    $waitMs = [int](($script:Calls | Where-Object { $_ -like 'wait:*' } | Select-Object -First 1) -split ':')[2]
    Assert-True ($waitMs -le 40000 -and $waitMs -ge 35000) "第一次等待约 40000 毫秒,实际 $waitMs"
}

Test-Case '超时还没退出的强杀,按时退出的不动' {
    Reset-TestState -Tracked ([ordered]@{ z1_gate = 101; z1_scene = 202 })
    $script:NeverExits = @(202)
    Invoke-Stop
    Assert-Equal '202' (Get-CallsOf 'kill') '只强杀了没退出的 scene'
    Assert-Equal 0 @($script:Written.PSObject.Properties).Count '记录全部清掉'
}

Test-Case 'Ctrl+C 投递不出去时立即强杀,不等它' {
    Reset-TestState -Tracked ([ordered]@{ z1_gate = 101; z1_scene = 202 })
    $script:SendFails = @(101)
    Invoke-Stop
    Assert-Equal '101' (Get-CallsOf 'kill') '投递失败的 gate 被强杀'
    Assert-Equal '202' (Get-CallsOf 'wait') '只等投递成功的 scene'
}

Test-Case '-ForceStop:不发信号、不等,直接强杀' {
    Reset-TestState -Tracked ([ordered]@{ z1_gate = 101; z1_scene = 202 })
    $ForceStop = $true
    Invoke-Stop
    Assert-Equal '' (Get-CallsOf 'send') '没发信号'
    Assert-Equal '' (Get-CallsOf 'wait') '没等'
    Assert-Equal '101,202' (Get-CallsOf 'kill') '两个都强杀'
}

Test-Case 'PID 已被别的程序重用(重启之后):不发信号、不强杀,记录照样清掉' {
    Reset-TestState -Tracked ([ordered]@{ z1_gate = 101; z1_scene = 202 })
    $script:Processes[101] = [pscustomobject]@{ Id = 101; HasExited = $false; Path = 'editor.exe' }
    Invoke-Stop
    Assert-Equal '202' (Get-CallsOf 'send') '只向还是 scene.exe 的 202 发了信号'
    Assert-Equal '' (Get-CallsOf 'kill') '没有强杀'
    Assert-Equal 0 @($script:Written.PSObject.Properties).Count '记录全部清掉'
}

Test-Case '契约:Invoke-Start 的 Start-Process 是 -WindowStyle Hidden 且不带 -NoNewWindow(每个节点一个独立控制台)' {
    $startFn = $ast.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq 'Invoke-Start' }, $false)
    Assert-True ($null -ne $startFn) '找到 Invoke-Start'
    $calls = @($startFn.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Start-Process' }, $true))
    Assert-True ($calls.Count -gt 0) 'Invoke-Start 用 Start-Process 起节点'
    foreach ($call in $calls) {
        $elements = @($call.CommandElements)
        $windowStyle = $null
        for ($i = 0; $i -lt $elements.Count; $i++) {
            $element = $elements[$i]
            if ($element -isnot [System.Management.Automation.Language.CommandParameterAst]) { continue }
            Assert-True ($element.ParameterName -ne 'NoNewWindow') "共用控制台时 Ctrl+C 会送到同一控制台上的全部进程: $($call.Extent.Text)"
            if ($element.ParameterName -eq 'WindowStyle') {
                $windowStyle = if ($element.Argument) { $element.Argument.Extent.Text } elseif ($i + 1 -lt $elements.Count) { $elements[$i + 1].Extent.Text } else { $null }
            }
        }
        Assert-Equal 'Hidden' $windowStyle "每个节点必须有自己的隐藏控制台: $($call.Extent.Text)"
    }
}

Test-Case '契约:dev_tools.ps1 的 dev-stop 先停 C++ 节点、再停 Go 服务(scene 退出存盘要提交给 go/db)' {
    $devToolsPath = Join-Path $PSScriptRoot '../dev_tools.ps1'
    $devErrors = $null
    $devAst = [System.Management.Automation.Language.Parser]::ParseFile($devToolsPath, [ref]$null, [ref]$devErrors)
    if ($devErrors.Count) { throw ($devErrors | Out-String) }
    $bodies = @(foreach ($switch in $devAst.FindAll({ param($node) $node -is [System.Management.Automation.Language.SwitchStatementAst] }, $true)) {
            foreach ($clause in $switch.Clauses) {
                if ($clause.Item1 -is [System.Management.Automation.Language.StringConstantExpressionAst] -and $clause.Item1.Value -eq 'dev-stop') { $clause.Item2.Extent.Text }
            }
        })
    Assert-Equal 1 $bodies.Count '找到唯一的 dev-stop 分支'
    $cppAt = $bodies[0].IndexOf('cpp_nodes.ps1')
    $goAt = $bodies[0].IndexOf('go_services.ps1')
    Assert-True ($cppAt -ge 0 -and $goAt -ge 0) 'dev-stop 同时停 C++ 节点与 Go 服务'
    Assert-True ($cppAt -lt $goAt) 'C++ 节点先停'
}

exit (Complete-TestRun -SuiteName 'cpp_nodes 优雅停')
