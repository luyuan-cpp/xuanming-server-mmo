#requires -Version 7
<#
.SYNOPSIS
    「读不到注册表的副本不当领导者」与判死复核的告警、指标和 main 接线的契约测试(2026-12-05)。

.DESCRIPTION
    deploy/k8s/scene-manager-alerts.yaml 的四条规则(SceneManagerLeaderCandidacySuspended、
    SceneManagerLeaderCandidacyWithdrawn、SceneManagerRegistryViewStale、SceneManagerRegistryRecheckFailing)
    读 go/scene_manager 的指标(设计见 docs/design/cross-zone-scene-travel.md §11.6 ~ §11.8)。
    这里钉的都是「写错了不报错、只会永远不响」或「改掉了 Go 单测仍然全绿」的东西:
      - 四条规则在 scene-manager.node-role-split 组里,severity / summary / description / runbook_url / for 齐全;
      - 规则引用的指标名由 go/scene_manager/internal/metrics 定义,并登记在 register() 里;
      - SceneManagerRegistryViewStale 选的 result 取值、分组用的标签名与 Go 源码逐字一致;
      - SceneManagerRegistryRecheckFailing 对三个复核计数各只选出错的那一种,取值与标签名与 Go 源码逐字一致(2026-12-05 加);
      - own_zone_gone_recheck_total 的预建序列列全了 scope / result 常量,main 在启动时调用了预建
        (increase() 看不到序列从「不存在」到 1 的第一次跳变);
      - main 用 logic.RunLeaderCandidacy 起停参选,不直接 go elector.Run。这条接线没有 Go 单测盯着:
        改回 `go elector.Run(ctx, nil)` 之后 leader_candidacy_test.go 仍然全绿;
      - 四条告警名在 deploy/k8s 的全部告警文件里不重名。
    只读文本,不执行部署入口,不访问任何集群。规则语法由 promtool 另验。
    本文件 2026-12-05 写成时没有运行过(AGENTS §10.1),待 Gemini 执行。

.EXAMPLE
    pwsh -NoProfile -File tools/scripts/tests/scene_manager_leader_candidacy_alerts_contract.tests.ps1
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
$script:CandidacyMetricsSource = Read-RepoText -RelativePath 'go/scene_manager/internal/metrics/leader_candidacy.go'
$script:MainSource = Read-RepoText -RelativePath 'go/scene_manager/scene_manager_service.go'

# 规则名 → 期望的 severity、for,以及表达式引用的全部指标(按字母序)。
$script:ExpectedRules = [ordered]@{
    'SceneManagerLeaderCandidacySuspended' = [pscustomobject]@{ Severity = 'warning'; For = '2m'; Metrics = @('scene_manager_leader_candidacy_suspended') }
    'SceneManagerLeaderCandidacyWithdrawn' = [pscustomobject]@{ Severity = 'info'; For = '0m'; Metrics = @('scene_manager_leader_candidacy_withdrawals_total') }
    'SceneManagerRegistryViewStale'        = [pscustomobject]@{ Severity = 'warning'; For = '0m'; Metrics = @('scene_manager_own_zone_gone_recheck_total') }
    'SceneManagerRegistryRecheckFailing'   = [pscustomobject]@{ Severity = 'warning'; For = '10m'; Metrics = @(
            'scene_manager_foreign_zone_registry_reads_total', 'scene_manager_own_zone_gone_recheck_total', 'scene_manager_owner_replaced_recheck_total') }
}

# 取 scene-manager.node-role-split 组里指定名字的那一条规则;不是恰好一条就失败。
function Get-ExpectedRule {
    param([Parameter(Mandatory = $true)][string]$Name)
    $group = Get-AlertGroupText -Text $script:Alerts -Group 'scene-manager.node-role-split'
    $found = @(Get-AlertRules -GroupText $group | Where-Object { $_.Name -ceq $Name })
    Assert-Equal -Expected 1 -Actual $found.Count -Because "$Name 在 scene-manager.node-role-split 组里恰好一条"
    return $found[0]
}

Test-Case 'scene-manager-alerts.yaml:四条规则在 scene-manager.node-role-split 组里,severity / summary / description / runbook_url / for 齐全' {
    foreach ($name in $script:ExpectedRules.Keys) {
        $expected = $script:ExpectedRules[$name]
        $rule = Get-ExpectedRule -Name $name
        Assert-Match -Text $rule.Body -Pattern ('(?m)^            severity:[ ]*{0}[ ]*$' -f $expected.Severity) -Because "$name 的 severity 应为 $($expected.Severity)"
        Assert-Match -Text $rule.Body -Pattern '(?m)^            summary:' -Because "$name 要有 summary"
        Assert-Match -Text $rule.Body -Pattern '(?m)^            description:' -Because "$name 要有 description"
        Assert-Match -Text $rule.Body -Pattern '(?m)^            runbook_url:[ ]*docs/design/cross-zone-scene-travel\.md[ ]*$' -Because "$name 指向设计文档(§11.6 ~ §11.8)"
        Assert-Match -Text $rule.Body -Pattern ('(?m)^          for:[ ]*{0}[ ]*$' -f $expected.For) -Because "$name 的 for 应为 $($expected.For)"
    }
}

Test-Case '四条规则引用的指标由 go/scene_manager 的 metrics 包定义,并登记在 register() 里' {
    $subsystem = [regex]::Match($script:MetricsSource, '(?m)^const subsystem = "(?<s>[a-z_]+)"').Groups['s'].Value
    Assert-Equal -Expected 'scene_manager' -Actual $subsystem -Because '指标全名的前缀'
    $defined = @(@($script:MetricsSource, $script:CandidacyMetricsSource) | ForEach-Object {
            [regex]::Matches($_, '(?m)^\s*Name:\s*"(?<n>[a-z0-9_]+)"')
        } | ForEach-Object { $subsystem + '_' + $_.Groups['n'].Value })
    foreach ($name in $script:ExpectedRules.Keys) {
        $expected = $script:ExpectedRules[$name]
        $expr = Get-RuleExpr -Body (Get-ExpectedRule -Name $name).Body
        $referenced = @([regex]::Matches($expr, '\bscene_manager_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
        Assert-Equal -Expected ((@($expected.Metrics) | Sort-Object -Unique) -join ',') -Actual ($referenced -join ',') -Because "$name 的表达式只引用 $($expected.Metrics -join ', ')"
        foreach ($metric in $expected.Metrics) {
            Assert-True -Condition ($defined -ccontains $metric) -Because "$metric 必须由 metrics 包定义(改名后告警静默失效)"
        }
    }
    # 定义了还要登记:不在 register() 的 MustRegister 里,序列不存在,告警永远不响。
    Assert-Match -Text $script:MetricsSource -Pattern '(?m)^\s*leaderCandidacySuspended,\s*leaderCandidacyWithdrawalsTotal,' -Because '两个参选指标登记在 register() 的 MustRegister 里'
    foreach ($var in @('ownZoneGoneRecheckTotal', 'ownerReplacedRecheckTotal', 'foreignZoneRegistryReadsTotal')) {
        Assert-Match -Text $script:MetricsSource -Pattern ('(?m)^\s*{0},' -f $var) -Because "$var 登记在 register() 的 MustRegister 里"
    }
}

Test-Case 'SceneManagerRegistryRecheckFailing:三个复核计数各只选出错的那一种,取值与标签名与 Go 源码逐字一致' {
    $expr = Get-RuleExpr -Body (Get-ExpectedRule -Name 'SceneManagerRegistryRecheckFailing').Body
    foreach ($c in @(
            @{ Metric = 'own_zone_gone_recheck_total'; Label = 'result'; Const = 'OwnZoneGoneRecheckError' }
            @{ Metric = 'owner_replaced_recheck_total'; Label = 'result'; Const = 'OwnerReplacedRecheckError' }
            @{ Metric = 'foreign_zone_registry_reads_total'; Label = 'outcome'; Const = 'ForeignZoneRegistryReadError' })) {
        $value = [regex]::Match($script:MetricsSource, ('(?m)^\s*{0}\s*=\s*"(?<v>[a-z_]+)"' -f $c.Const))
        Assert-True -Condition $value.Success -Because "夹具前提:metrics.go 里有常量 $($c.Const)"
        $labels = [regex]::Match($script:MetricsSource, ('(?s)Name:\s*"{0}",.*?\[\]string\{{(?<l>[^}}]*)\}}' -f $c.Metric))
        Assert-True -Condition $labels.Success -Because "夹具前提:metrics.go 里 $($c.Metric) 的定义带标签名列表"
        $labelNames = @([regex]::Matches($labels.Groups['l'].Value, '"(?<v>[a-z_]+)"') | ForEach-Object { $_.Groups['v'].Value })
        Assert-True -Condition (($labelNames -ccontains 'zone_id') -and ($labelNames -ccontains $c.Label)) -Because "$($c.Metric) 带 zone_id 与 $($c.Label) 标签:告警按 zone_id 汇总、按 $($c.Label) 选"
        $selectors = @([regex]::Matches($expr, ('\bscene_manager_{0}\{{(?<sel>[^}}]*)\}}' -f $c.Metric)) | ForEach-Object { $_.Groups['sel'].Value })
        Assert-Equal -Expected ('{0}="{1}"' -f $c.Label, $value.Groups['v'].Value) -Actual ($selectors -join ';') -Because "$($c.Metric) 只选出错的那一种,取值必须是 $($c.Const) 的字面量"
    }
    Assert-Equal -Expected 3 -Actual ([regex]::Matches($expr, '\bsum by \(zone_id\) \(increase\(')).Count -Because '三段都按 zone_id 汇总、看增量'
}

Test-Case 'SceneManagerRegistryViewStale:result 取值、分组标签与 Go 源码逐字一致;序列按全部 scope × result 预建,main 在启动时调用' {
    $expr = Get-RuleExpr -Body (Get-ExpectedRule -Name 'SceneManagerRegistryViewStale').Body

    # 计数器的标签名:Name 行之后第一个 []string{...}。
    $labels = [regex]::Match($script:MetricsSource, '(?s)Name:\s*"own_zone_gone_recheck_total",.*?\[\]string\{(?<l>[^}]*)\}')
    Assert-True -Condition $labels.Success -Because '夹具前提:metrics.go 里 own_zone_gone_recheck_total 的定义带标签名列表'
    $labelNames = @([regex]::Matches($labels.Groups['l'].Value, '"(?<v>[a-z_]+)"') | ForEach-Object { $_.Groups['v'].Value })
    Assert-Equal -Expected 'zone_id,scope,result' -Actual ($labelNames -join ',') -Because '标签名;改了要同步告警的选择器与 sum by'
    Assert-Match -Text $expr -Pattern '\bsum by \(zone_id, scope\)' -Because '按 zone 与 scope 分开报:scope 区分是副本的镜像滞后还是领导者写的负载集滞后'

    # scope / result 的取值常量(权威来源)。
    $scopes = @([regex]::Matches($script:MetricsSource, '(?m)^\s*(?<c>OwnZoneGoneRecheckScope[A-Za-z]+)\s*=\s*"(?<v>[a-z_]+)"') |
            ForEach-Object { [pscustomobject]@{ Const = $_.Groups['c'].Value; Value = $_.Groups['v'].Value } })
    $results = @([regex]::Matches($script:MetricsSource, '(?m)^\s*(?<c>OwnZoneGoneRecheck(?!Scope)[A-Za-z]+)\s*=\s*"(?<v>[a-z_]+)"') |
            ForEach-Object { [pscustomobject]@{ Const = $_.Groups['c'].Value; Value = $_.Groups['v'].Value } })
    Assert-Equal -Expected 'channel_owner,node,zone' -Actual ((@($scopes | ForEach-Object { $_.Value }) | Sort-Object) -join ',') -Because 'scope 取值;增删取值要同步告警说明与本用例'
    Assert-Equal -Expected 'absent,error,present' -Actual ((@($results | ForEach-Object { $_.Value }) | Sort-Object) -join ',') -Because 'result 取值;增删取值要同步告警与本用例'

    $selectors = @([regex]::Matches($expr, '\bscene_manager_own_zone_gone_recheck_total\{(?<sel>[^}]*)\}') | ForEach-Object { $_.Groups['sel'].Value })
    Assert-Equal -Expected 'result="present"' -Actual ($selectors -join ';') -Because '只数「存活视图说它没了、etcd 里它在册」的那一种,取值必须是 OwnZoneGoneRecheckPresent 的字面量'

    # 预建序列的两张取值表必须列全常量:漏一个,那个取值第一次出现时 increase() 看不见。
    foreach ($list in @(
            @{ Var = 'ownZoneGoneRecheckScopes'; Consts = $scopes }
            @{ Var = 'ownZoneGoneRecheckResults'; Consts = $results })) {
        $m = [regex]::Match($script:MetricsSource, ('(?m)^\s*{0}\s*=\s*\[\]string\{{(?<body>[^}}]*)\}}' -f $list.Var))
        Assert-True -Condition $m.Success -Because "夹具前提:metrics.go 里有 $($list.Var) = []string{...}"
        $listed = @($m.Groups['body'].Value -split ',' | ForEach-Object { $_.Trim() } | Where-Object { $_ } | Sort-Object)
        $declared = @($list.Consts | ForEach-Object { $_.Const } | Sort-Object)
        Assert-Equal -Expected ($declared -join ',') -Actual ($listed -join ',') -Because "$($list.Var) 要列全对应的常量(PrimeOwnZoneGoneRecheck 按它预建序列)"
    }
    Assert-Match -Text $script:MetricsSource -Pattern '(?s)func PrimeOwnZoneGoneRecheck\(zoneID uint32\) \{.*?range ownZoneGoneRecheckScopes.*?range ownZoneGoneRecheckResults.*?\.Add\(0\)' -Because 'PrimeOwnZoneGoneRecheck 对每个 scope × result 预建值为 0 的序列'
    Assert-Match -Text $script:MainSource -Pattern '(?m)^\s*metrics\.PrimeOwnZoneGoneRecheck\(c\.ZoneId\)\s*$' -Because 'main 在启动时预建序列,否则第一次 present 不触发告警'
}

Test-Case 'scene_manager_service.go:参选经 logic.RunLeaderCandidacy 起停,不直接 go elector.Run' {
    Assert-Match -Text $script:MainSource -Pattern '(?s)if c\.LeaderEligible \{\s*(//[^\n]*\n\s*)*go logic\.RunLeaderCandidacy\(' -Because '可参选的副本只在读得到 etcd 里本 zone 的注册表时参选(logic/leader_candidacy.go)'
    Assert-Match -Text $script:MainSource -Pattern '\belector\.Run\(campaignCtx, nil\)' -Because '参选本身仍是 elector.Run,拿的是参选循环给的 ctx:这条 ctx 结束就让位'
    Assert-NotMatch -Text $script:MainSource -Pattern '(?m)^\s*go elector\.Run\(' -Because '直接起 elector.Run 会绕过「读不到注册表不参选」,而 Go 单测盯不到这条接线'
    Assert-Match -Text $script:MainSource -Pattern '(?m)^\s*proc\.AddShutdownListener\(elector\.Stop\)\s*$' -Because '优雅退出仍由 elector.Stop 放锁;参选循环看到选主器停了就不再起'
}

Test-Case '四条告警的名字在 deploy/k8s 的全部告警文件里各只出现一次' {
    $all = @(Get-ChildItem -LiteralPath (Join-Path $script:RepoRoot 'deploy/k8s') -Filter '*-alerts.yaml' -File | ForEach-Object {
            ([IO.File]::ReadAllText($_.FullName)) -replace "`r`n", "`n"
        } | ForEach-Object { [regex]::Matches($_, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') } | ForEach-Object { $_.Groups[1].Value })
    foreach ($name in $script:ExpectedRules.Keys) {
        Assert-Equal -Expected 1 -Actual (@($all | Where-Object { $_ -ceq $name })).Count -Because "$name 在 Alertmanager 里按 alertname 分组,重名会互相掩盖"
    }
}

exit (Complete-TestRun -SuiteName 'scene_manager_leader_candidacy_alerts_contract')
