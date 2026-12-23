#requires -Version 7
<#
.SYNOPSIS
    撤销已不存在的 GameServer 上的场景节点登记(Agones 部署)的告警、配置键与 main 接线的契约测试(2026-12-21)。

.DESCRIPTION
    设计见 docs/design/cross-zone-scene-travel.md §11.10,代码在 go/scene_manager/internal/logic/agones_gone_registration.go。
    这里钉的都是「写错了不报错、只会永远不响」或「改掉了 Go 单测仍然全绿」的东西:
      - deploy/k8s/scene-manager-alerts.yaml 的 SceneManagerAgonesGameServerEvidenceUnusable 在 scene-manager.node-role-split 组里,
        severity / summary / description / runbook_url / for 齐全;
      - 它引用的指标由 go/scene_manager/internal/metrics 定义并登记在 register() 里,标签名与 result 取值与 Go 源码逐字一致,
        description 按 result 分条写的处置覆盖了每一种判不了的取值;
      - 部署脚本写进 ConfigMap 的键与 Go 侧 AgonesConfig 的字段同名(对不上时开关按缺省关着,这条路静默不工作);
      - main 在开关开着时构造 K8s 客户端并起撤销循环,而且不只在接管容量(Agones.Enabled)时起。这条接线没有 Go 单测盯着;
      - 告警名在 deploy/k8s 的全部告警文件里不重名。
    部署脚本渲染出的 ConfigMap、身份与 RBAC 由 k8s_deploy_contract.tests.ps1 的 Agones 用例核对,这里不重复。
    只读文本,不执行部署入口,不访问任何集群。规则语法由 promtool 另验。
    本文件写成时没有运行过(AGENTS §10.1),待 Gemini 执行。

.EXAMPLE
    pwsh -NoProfile -File tools/scripts/tests/scene_manager_agones_gone_registration_contract.tests.ps1
#>

$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"

$script:RepoRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../..'))

function Read-RepoText {
    param([Parameter(Mandatory = $true)][string]$RelativePath)
    return ([IO.File]::ReadAllText((Join-Path $script:RepoRoot $RelativePath))) -replace "`r`n", "`n"
}

# 告警文件里某一组的文本:从 `    - name: <组名>` 到下一个组或文件尾。
function Get-AlertGroupText {
    param([Parameter(Mandatory = $true)][string]$Text, [Parameter(Mandatory = $true)][string]$Group)
    $m = [regex]::Match($Text, ('(?ms)^    - name:[ ]*{0}[ ]*\n(?<body>.*?)(?=^    - name:|\z)' -f [regex]::Escape($Group)))
    if (-not $m.Success) { throw "找不到告警组 $Group" }
    return $m.Groups['body'].Value
}

# 一组里的每条规则:名字与规则体(到下一条规则、规则前注释或组尾为止)。
function Get-AlertRules {
    param([Parameter(Mandatory = $true)][string]$GroupText)
    return @([regex]::Matches($GroupText, '(?ms)^        - alert:[ ]*(?<name>\S+)[ ]*\n(?<body>.*?)(?=^        - alert:|^        #|\z)') |
            ForEach-Object { [pscustomobject]@{ Name = $_.Groups['name'].Value; Body = $_.Groups['body'].Value } })
}

function Get-RuleExpr {
    param([Parameter(Mandatory = $true)][string]$Body)
    $m = [regex]::Match($Body, '(?ms)^          expr: \|\n(?<e>.*?)(?=^          for:)')
    if (-not $m.Success) { throw '规则里找不到 `expr: |` 段(或它后面不是 for:)' }
    return $m.Groups['e'].Value
}

$script:Alerts = Read-RepoText -RelativePath 'deploy/k8s/scene-manager-alerts.yaml'
$script:MetricsSource = Read-RepoText -RelativePath 'go/scene_manager/internal/metrics/metrics.go'
$script:MainSource = Read-RepoText -RelativePath 'go/scene_manager/scene_manager_service.go'
$script:ConfigSource = Read-RepoText -RelativePath 'go/scene_manager/internal/config/config.go'
$script:DeploySource = Read-RepoText -RelativePath 'tools/scripts/k8s_deploy.ps1'

$script:RuleName = 'SceneManagerAgonesGameServerEvidenceUnusable'
$script:MetricName = 'agones_gameserver_evidence_total'

# 取 scene-manager.node-role-split 组里的这条规则;不是恰好一条就失败。
function Get-EvidenceRule {
    $group = Get-AlertGroupText -Text $script:Alerts -Group 'scene-manager.node-role-split'
    $found = @(Get-AlertRules -GroupText $group | Where-Object { $_.Name -ceq $script:RuleName })
    Assert-Equal -Expected 1 -Actual $found.Count -Because "$($script:RuleName) 在 scene-manager.node-role-split 组里恰好一条"
    return $found[0]
}

# metrics.go 里某个字符串常量的值;找不到就失败。
function Get-MetricsConst {
    param([Parameter(Mandatory = $true)][string]$Name)
    $m = [regex]::Match($script:MetricsSource, ('(?m)^\s*' + [regex]::Escape($Name) + '\s*=\s*"(?<v>[a-z_]+)"'))
    Assert-True -Condition $m.Success -Because "夹具前提:metrics.go 里有常量 $Name"
    return $m.Groups['v'].Value
}

Test-Case "scene-manager-alerts.yaml:$($script:RuleName) 的 severity / summary / description / runbook_url / for 齐全" {
    $rule = Get-EvidenceRule
    Assert-Match -Text $rule.Body -Pattern '(?m)^            severity:[ ]*warning[ ]*$' -Because '判不了只会撤得慢、不会撤错:warning'
    Assert-Match -Text $rule.Body -Pattern '(?m)^            summary:' -Because '要有 summary'
    Assert-Match -Text $rule.Body -Pattern '(?m)^            description:' -Because '要有 description'
    Assert-Match -Text $rule.Body -Pattern '(?m)^            runbook_url:[ ]*docs/design/cross-zone-scene-travel\.md[ ]*$' -Because '指向设计文档(§11.10)'
    Assert-Match -Text $rule.Body -Pattern '(?m)^          for:[ ]*10m[ ]*$' -Because '窗口 5m 加 for 10m:偶尔一轮判不了不响'
}

Test-Case '告警引用的指标由 metrics 包定义并登记;标签名与 result 取值与 Go 源码逐字一致' {
    $subsystem = [regex]::Match($script:MetricsSource, '(?m)^const subsystem = "(?<s>[a-z_]+)"').Groups['s'].Value
    Assert-Equal -Expected 'scene_manager' -Actual $subsystem -Because '指标全名的前缀'
    $expr = Get-RuleExpr -Body (Get-EvidenceRule).Body
    $referenced = @([regex]::Matches($expr, '\bscene_manager_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-Equal -Expected "scene_manager_$($script:MetricName)" -Actual ($referenced -join ',') -Because '表达式只引用证据计数'

    # 定义:变量名、Name 与标签名列表(Name 行之后第一个 []string{...})。
    $definition = [regex]::Match($script:MetricsSource,
        '(?s)(?<var>\w+)\s*=\s*prometheus\.NewCounterVec\(prometheus\.CounterOpts\{\s*Subsystem:\s*subsystem,\s*Name:\s*"' +
        [regex]::Escape($script:MetricName) + '",.*?\[\]string\{(?<l>[^}]*)\}')
    Assert-True -Condition $definition.Success -Because "metrics.go 用 NewCounterVec 定义 $($script:MetricName)(改名后告警静默失效)"
    $labelNames = @([regex]::Matches($definition.Groups['l'].Value, '"(?<v>[a-z_]+)"') | ForEach-Object { $_.Groups['v'].Value })
    Assert-Equal -Expected 'zone_id,result' -Actual ($labelNames -join ',') -Because '标签名;改了要同步告警的选择器与 sum by'
    # 定义了还要登记:不在 register() 的 MustRegister 列表里,序列不存在,告警永远不响。
    $var = $definition.Groups['var'].Value
    Assert-Match -Text $script:MetricsSource -Pattern ('(?m)^\s*' + [regex]::Escape($var) + ',') -Because "$var 登记在 register() 的 MustRegister 里"

    $complete = Get-MetricsConst -Name 'AgonesGameServerEvidenceComplete'
    $selectors = @([regex]::Matches($expr, ('\bscene_manager_' + [regex]::Escape($script:MetricName) + '\{(?<sel>[^}]*)\}')) | ForEach-Object { $_.Groups['sel'].Value })
    Assert-Equal -Expected ('result!="{0}";result="{0}"' -f $complete) -Actual ($selectors -join ';') `
        -Because '先数判不了的轮次,再排除同一时段里有过完整列表的 zone;取值必须是 AgonesGameServerEvidenceComplete 的字面量'
    Assert-Match -Text $expr -Pattern '\bsum by \(zone_id, result\) \(increase\(' -Because '按 zone 与判不了的原因分开报'
    Assert-Match -Text $expr -Pattern '\bunless on \(zone_id\) sum by \(zone_id\) \(increase\(' -Because '同一时段里有过一份完整列表的 zone 不报'
}

Test-Case 'description 按 result 分条写的处置覆盖了每一种判不了的取值' {
    $body = (Get-EvidenceRule).Body
    foreach ($const in @('AgonesGameServerEvidenceListFailed', 'AgonesGameServerEvidenceEmpty', 'AgonesGameServerEvidenceMissingPodIP')) {
        $value = Get-MetricsConst -Name $const
        Assert-Match -Text $body -Pattern ('(?m)^\s+\d\. ' + [regex]::Escape($value) + ':') -Because "$const 的取值 $value 要有一条处置"
    }
    # 取值集合与 Go 常量一一对应:Go 侧多出一种判不了的结论,这里要跟着补一条处置。
    $declared = @([regex]::Matches($script:MetricsSource, '(?m)^\s*(?<c>AgonesGameServerEvidence[A-Za-z]+)\s*=\s*"') | ForEach-Object { $_.Groups['c'].Value } | Sort-Object)
    Assert-Equal -Expected 'AgonesGameServerEvidenceComplete,AgonesGameServerEvidenceEmpty,AgonesGameServerEvidenceListFailed,AgonesGameServerEvidenceMissingPodIP' `
        -Actual ($declared -join ',') -Because '证据结论的常量;增删取值要同步告警的处置与本用例'
}

Test-Case '部署脚本写进 ConfigMap 的键与 Go 侧 AgonesConfig 的字段同名,缺省关' {
    $body = [regex]::Match($script:ConfigSource, '(?ms)^type AgonesConfig struct \{\n(?<b>.*?)^\}').Groups['b'].Value
    Assert-True -Condition ($body.Length -gt 0) -Because '夹具前提:config.go 里有 type AgonesConfig struct'
    Assert-Match -Text $body -Pattern '(?m)^\tRevokeGoneGameServerRegistrations[ ]+bool[ ]+`json:",default=false"`$' `
        -Because 'Go 侧字段,缺省关:Deployment 部署与本机开发不开(那里靠 C++ 侧同机撤销,§11.9)'
    Assert-Match -Text $script:DeploySource -Pattern "'  RevokeGoneGameServerRegistrations: true'" `
        -Because 'k8s_deploy.ps1 在 Agones 段写同名的键(渲染结果由 k8s_deploy_contract.tests.ps1 核对)'
}

Test-Case 'scene_manager_service.go:开关开着时构造 K8s 客户端并起撤销循环,不只在接管容量时起' {
    Assert-Match -Text $script:MainSource -Pattern '(?m)^\tif c\.Agones\.Enabled \|\| c\.Agones\.RevokeGoneGameServerRegistrations \{$' `
        -Because '只开撤销、不接管容量时也要构造 K8s 客户端'
    # 与 `if c.Agones.Enabled {` 同一层(两个制表符),不在它里面:不接管容量的 Agones 部署也要起。
    Assert-Match -Text $script:MainSource -Pattern '(?m)^\t\tlogic\.StartAgonesGoneRegistrationRevoker\(ctx, svcCtx, allocator\)$' `
        -Because '撤销循环由 main 起,接线没有 Go 单测盯着'
    $clientAt = $script:MainSource.IndexOf('if c.Agones.Enabled || c.Agones.RevokeGoneGameServerRegistrations {')
    $startAt = $script:MainSource.IndexOf('logic.StartAgonesGoneRegistrationRevoker(ctx, svcCtx, allocator)')
    Assert-True -Condition ($clientAt -ge 0 -and $startAt -gt $clientAt) -Because '在构造客户端的那个分支里起'
}

Test-Case '告警名在 deploy/k8s 的全部告警文件里只出现一次' {
    $all = @(Get-ChildItem -LiteralPath (Join-Path $script:RepoRoot 'deploy/k8s') -Filter '*-alerts.yaml' -File | ForEach-Object {
            ([IO.File]::ReadAllText($_.FullName)) -replace "`r`n", "`n"
        } | ForEach-Object { [regex]::Matches($_, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') } | ForEach-Object { $_.Groups[1].Value })
    Assert-Equal -Expected 1 -Actual (@($all | Where-Object { $_ -ceq $script:RuleName })).Count -Because "$($script:RuleName) 在 Alertmanager 里按 alertname 分组,重名会互相掩盖"
}

exit (Complete-TestRun -SuiteName 'scene_manager_agones_gone_registration_contract')
