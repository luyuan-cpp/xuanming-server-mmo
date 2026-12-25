#requires -Version 7
<#
.SYNOPSIS
    挑 gate 回落告警的契约测试(缺口清单第 7 条,2026-11-05;11-06 排空并入分档)。

.DESCRIPTION
    login 的三处挑 gate 与 scene_manager 的跨 zone 重定向给候选分档:没有完全合格的 gate 时退到连得上的(排空中或到水位),
    全部停写才退到全部,退档只计 fallback、不拒绝。这两个计数的告警在 deploy/k8s/login-alerts.yaml(login.gate-pick 组)
    与 deploy/k8s/scene-manager-alerts.yaml(scene-manager.gate-redirect 组)。这里钉的都是「写错了不报错、只会永远不响」的东西:
      - 规则引用的指标名必须由代码注册(go-zero 的 Namespace / Subsystem / Name 三段,scene_manager 的 subsystem + Name);
      - reason 取值必须是 go/shared/gatepick/eligibility.go 的 Reason* 常量,login 两条规则合起来覆盖全部取值;
      - 两个计数都不预置 0 值序列,每条规则都要带「新序列」分支(unless … offset),否则第一次回落 increase() 看不见;
      - PrometheusRule 形状、每条规则有 severity / summary / description / for,告警名在 deploy/k8s 的告警文件里不重名。
    2026-11-10 起同文件还有 login.queue-capacity 组(排队的区容量被 gate 承载压低):钉住它引用的两个 gauge 由 loginqueue 注册、
    两边按同一组标签聚合。
    只读文本,不执行部署入口,不访问任何集群。规则语法由 promtool 另验(见 docs/PROGRESS.md 对应条目)。

.EXAMPLE
    pwsh -NoProfile -File tools/scripts/tests/gate_pick_alerts_contract.tests.ps1
#>

$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"

$script:RepoRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../..'))

function Read-RepoText {
    param([Parameter(Mandatory = $true)][string]$RelativePath)
    return ([IO.File]::ReadAllText((Join-Path $script:RepoRoot $RelativePath))) -replace "`r`n", "`n"
}

# 告警文件里某一组的文本:从 `    - name: <组名>` 到下一个组、组前注释或文件尾。
function Get-AlertGroupText {
    param([Parameter(Mandatory = $true)][string]$Text, [Parameter(Mandatory = $true)][string]$Group)
    $m = [regex]::Match($Text, ('(?ms)^    - name:[ ]*{0}[ ]*\n(?<body>.*?)(?=^    - name:|^    #|\z)' -f [regex]::Escape($Group)))
    if (-not $m.Success) { throw "找不到告警组 $Group" }
    return $m.Groups['body'].Value
}

# 一组里的每条规则:名字与规则体(到下一条规则、规则前注释、组尾为止)。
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

function Assert-RuleShape {
    param([Parameter(Mandatory = $true)]$Rule, [Parameter(Mandatory = $true)][string]$Severity)
    Assert-Match -Text $Rule.Body -Pattern ('(?m)^            severity:[ ]*{0}[ ]*$' -f $Severity) -Because "$($Rule.Name) 的 severity 应为 $Severity"
    Assert-Match -Text $Rule.Body -Pattern '(?m)^            summary:' -Because "$($Rule.Name) 要有 summary"
    Assert-Match -Text $Rule.Body -Pattern '(?m)^            description:' -Because "$($Rule.Name) 要有 description"
    Assert-Match -Text $Rule.Body -Pattern '(?m)^            runbook_url:' -Because "$($Rule.Name) 要有 runbook_url"
    Assert-Match -Text $Rule.Body -Pattern '(?m)^          for:[ ]*\d+[ms][ ]*$' -Because "$($Rule.Name) 要写 for"
    $expr = Get-RuleExpr -Body $Rule.Body
    Assert-Match -Text $expr -Pattern '\bincrease\(' -Because "$($Rule.Name) 的第一支按 increase() 判"
    Assert-Match -Text $expr -Pattern '\bunless\b[^\n]*\boffset 10m\b' -Because "$($Rule.Name) 要带「新序列」分支:计数不预置 0 值序列,第一次回落 increase() 看不见"
}

# expr 里 <Metric>{...} 选择器中 reason 的字面量(| 分隔的逐个拆开)。
function Get-ReasonLiterals {
    param([Parameter(Mandatory = $true)][string]$Expr, [Parameter(Mandatory = $true)][string]$Metric)
    $literals = New-Object System.Collections.Generic.List[string]
    foreach ($sel in [regex]::Matches($Expr, ('\b{0}\{{(?<sel>[^}}]*)\}}' -f [regex]::Escape($Metric)))) {
        foreach ($m in [regex]::Matches($sel.Groups['sel'].Value, '\breason\s*(=~|=)\s*"(?<v>[^"]*)"')) {
            foreach ($v in ($m.Groups['v'].Value -split '\|')) { $literals.Add($v) }
        }
    }
    return @($literals | Sort-Object -Unique)
}

$script:LoginAlerts = Read-RepoText -RelativePath 'deploy/k8s/login-alerts.yaml'
$script:SceneManagerAlerts = Read-RepoText -RelativePath 'deploy/k8s/scene-manager-alerts.yaml'
$script:GatepickSource = Read-RepoText -RelativePath 'go/shared/gatepick/eligibility.go'
$script:Reasons = @([regex]::Matches($script:GatepickSource, '(?m)^\s*Reason[A-Za-z]+\s*=\s*"(?<v>[a-z]+)"') | ForEach-Object { $_.Groups['v'].Value } | Sort-Object -Unique)

Test-Case '夹具:gatepick 的 Reason* 常量是 draining / full / mixed / stale' {
    Assert-Equal -Expected 'draining,full,mixed,stale' -Actual ($script:Reasons -join ',') -Because 'reason 取值的权威来源;增删取值要同步两份告警与本用例'
}

Test-Case 'login-alerts.yaml:PrometheusRule 形状,login.gate-pick 组恰好两条规则,severity / summary / description / for / 新序列分支齐全' {
    Assert-Match -Text $script:LoginAlerts -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule(与 owner-epoch-alerts.yaml 同一安装方式)'
    Assert-Match -Text $script:LoginAlerts -Pattern '(?m)^  name:[ ]*login-alerts[ ]*$' -Because 'metadata.name'
    Assert-Match -Text $script:LoginAlerts -Pattern '(?m)^    role:[ ]*alert-rules[ ]*$' -Because '与其余告警文件同一组选择标签'
    $group = Get-AlertGroupText -Text $script:LoginAlerts -Group 'login.gate-pick'
    Assert-Match -Text $group -Pattern '(?m)^      interval:[ ]*30s[ ]*$' -Because '评估间隔'
    $rules = Get-AlertRules -GroupText $group
    Assert-Equal -Expected 'LoginGatePickFallbackDegraded,LoginGatePickFallbackStale' -Actual ((@($rules | ForEach-Object { $_.Name }) | Sort-Object) -join ',') -Because '规则名单钉死'
    foreach ($rule in $rules) {
        $severity = if ($rule.Name -eq 'LoginGatePickFallbackStale') { 'critical' } else { 'warning' }
        Assert-RuleShape -Rule $rule -Severity $severity
    }
}

Test-Case 'login-alerts.yaml:引用的指标由 loginqueue 的 go-zero 计数注册;reason 取值是 gatepick 常量,两条规则合起来覆盖全部取值' {
    $dir = Join-Path $script:RepoRoot 'go/login/internal/logic/pkg/loginqueue'
    $sources = @(Get-ChildItem -LiteralPath $dir -Filter '*.go' -File | Where-Object { $_.Name -notlike '*_test.go' } |
            ForEach-Object { [IO.File]::ReadAllText($_.FullName) })
    $registered = @($sources | ForEach-Object {
            [regex]::Matches($_, '(?s)Namespace:\s*"(?<ns>[a-z_]+)",\s*Subsystem:\s*"(?<sub>[a-z_]*)",\s*Name:\s*"(?<n>[a-z0-9_]+)"')
        } | ForEach-Object {
            if ($_.Groups['sub'].Value) { '{0}_{1}_{2}' -f $_.Groups['ns'].Value, $_.Groups['sub'].Value, $_.Groups['n'].Value }
            else { '{0}_{1}' -f $_.Groups['ns'].Value, $_.Groups['n'].Value }
        } | Sort-Object -Unique)
    Assert-True -Condition ($registered -ccontains 'login_gate_pick_fallback_total') -Because '夹具前提:gate_eligibility.go 注册 login_gate_pick_fallback_total(三段写法变了要同步本用例)'

    $covered = New-Object System.Collections.Generic.List[string]
    foreach ($rule in (Get-AlertRules -GroupText (Get-AlertGroupText -Text $script:LoginAlerts -Group 'login.gate-pick'))) {
        $expr = Get-RuleExpr -Body $rule.Body
        $referenced = @([regex]::Matches($expr, '\blogin_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
        Assert-Equal -Expected 'login_gate_pick_fallback_total' -Actual ($referenced -join ',') -Because "$($rule.Name) 只引用回落计数"
        foreach ($metric in $referenced) {
            Assert-True -Condition ($registered -ccontains $metric) -Because "$($rule.Name):$metric 必须由代码注册(改名后告警静默失效)"
        }
        $literals = @(Get-ReasonLiterals -Expr $expr -Metric 'login_gate_pick_fallback_total')
        Assert-True -Condition ($literals.Count -gt 0) -Because "$($rule.Name) 要按 reason 选择(两条规则分了 severity)"
        foreach ($literal in $literals) {
            Assert-True -Condition ($script:Reasons -ccontains $literal) -Because "$($rule.Name):reason=$literal 必须是 gatepick.Reason* 常量之一"
            $covered.Add($literal)
        }
        # 两支(increase 与新序列)要选同一批 reason,否则某个取值的第一次回落会漏。
        $selectors = @([regex]::Matches($expr, '\blogin_gate_pick_fallback_total\{(?<sel>[^}]*)\}') | ForEach-Object { $_.Groups['sel'].Value } | Sort-Object -Unique)
        Assert-Equal -Expected 1 -Actual $selectors.Count -Because "$($rule.Name) 的各个选择器要完全相同"
    }
    Assert-Equal -Expected ($script:Reasons -join ',') -Actual ((@($covered) | Sort-Object -Unique) -join ',') -Because '每个回落原因都要有一条规则管'
    Assert-Equal -Expected $covered.Count -Actual (@($covered | Sort-Object -Unique)).Count -Because '同一个原因不能被两条规则重复管(会双报)'
}

Test-Case 'scene-manager-alerts.yaml:scene-manager.gate-redirect 组的 SceneManagerGateRedirectFallback 形状齐全,指标由 metrics.go 注册' {
    $group = Get-AlertGroupText -Text $script:SceneManagerAlerts -Group 'scene-manager.gate-redirect'
    Assert-Match -Text $group -Pattern '(?m)^      interval:[ ]*30s[ ]*$' -Because '评估间隔'
    $rules = @(Get-AlertRules -GroupText $group)
    Assert-Equal -Expected 'SceneManagerGateRedirectFallback' -Actual ((@($rules | ForEach-Object { $_.Name }) | Sort-Object) -join ',') -Because '规则名单钉死'
    Assert-RuleShape -Rule $rules[0] -Severity 'warning'

    $source = Read-RepoText -RelativePath 'go/scene_manager/internal/metrics/metrics.go'
    $subsystem = [regex]::Match($source, '(?m)^const subsystem = "(?<s>[a-z_]+)"').Groups['s'].Value
    Assert-Equal -Expected 'scene_manager' -Actual $subsystem -Because '指标全名的前缀'
    $registered = @([regex]::Matches($source, '(?m)^\s*Name:\s*"(?<n>[a-z0-9_]+)"') | ForEach-Object { $subsystem + '_' + $_.Groups['n'].Value })
    $expr = Get-RuleExpr -Body $rules[0].Body
    $referenced = @([regex]::Matches($expr, '\bscene_manager_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-Equal -Expected 'scene_manager_gate_redirect_fallback_total' -Actual ($referenced -join ',') -Because '只引用重定向回落计数'
    Assert-True -Condition ($registered -ccontains 'scene_manager_gate_redirect_fallback_total') -Because 'scene_manager_gate_redirect_fallback_total 必须由 metrics.go 注册(改名后告警静默失效)'
    Assert-Match -Text $expr -Pattern '\bsum by \(zone_id, reason\)' -Because '按目标 zone 与原因分开报'
    foreach ($literal in (Get-ReasonLiterals -Expr $expr -Metric 'scene_manager_gate_redirect_fallback_total')) {
        Assert-True -Condition ($script:Reasons -ccontains $literal) -Because "reason=$literal 必须是 gatepick.Reason* 常量之一"
    }
}

Test-Case '三条回落告警的名字在 deploy/k8s 的全部告警文件里各只出现一次' {
    $names = @('LoginGatePickFallbackStale', 'LoginGatePickFallbackDegraded', 'SceneManagerGateRedirectFallback')
    $all = @(Get-ChildItem -LiteralPath (Join-Path $script:RepoRoot 'deploy/k8s') -Filter '*-alerts.yaml' -File | ForEach-Object {
            ([IO.File]::ReadAllText($_.FullName)) -replace "`r`n", "`n"
        } | ForEach-Object { [regex]::Matches($_, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') } | ForEach-Object { $_.Groups[1].Value })
    foreach ($name in $names) {
        Assert-Equal -Expected 1 -Actual (@($all | Where-Object { $_ -ceq $name })).Count -Because "$name 在 Alertmanager 里按 alertname 分组,重名会互相掩盖"
    }
}

Test-Case 'login-alerts.yaml:login.queue-capacity 组只有 LoginQueueCapacityLimitedByGates,引用的两个 gauge 由 loginqueue 注册,两边按 (namespace, zone) 比较' {
    $group = Get-AlertGroupText -Text $script:LoginAlerts -Group 'login.queue-capacity'
    Assert-Match -Text $group -Pattern '(?m)^      interval:[ ]*30s[ ]*$' -Because '评估间隔'
    $rules = @(Get-AlertRules -GroupText $group)
    Assert-Equal -Expected 'LoginQueueCapacityLimitedByGates' -Actual ((@($rules | ForEach-Object { $_.Name }) | Sort-Object) -join ',') -Because '规则名单钉死'
    $rule = $rules[0]
    Assert-Match -Text $rule.Body -Pattern '(?m)^            severity:[ ]*warning[ ]*$' -Because '不断线、不多放,只是容量规划与实际不符'
    foreach ($field in @('summary', 'description', 'runbook_url')) {
        Assert-Match -Text $rule.Body -Pattern ('(?m)^            {0}:' -f $field) -Because "要有 $field"
    }
    Assert-Match -Text $rule.Body -Pattern '(?m)^          for:[ ]*10m[ ]*$' -Because 'gauge 按次写,gate 刚重启、刚标排空时会短暂压低,持续 10 分钟才报'

    # 两个 gauge 用包级常量 metricNamespace 作 Namespace,不是字面量,按常量值拼全名。
    $metricsSource = Read-RepoText -RelativePath 'go/login/internal/logic/pkg/loginqueue/metrics.go'
    $ns = [regex]::Match($metricsSource, '(?m)^const metricNamespace = "(?<v>[a-z_]+)"').Groups['v'].Value
    Assert-Equal -Expected 'login_queue' -Actual $ns -Because '夹具前提:loginqueue 指标的 Namespace 常量'
    $registered = @([regex]::Matches($metricsSource, '(?s)Namespace:\s*metricNamespace,\s*Subsystem:\s*"(?<sub>[a-z_]*)",\s*Name:\s*"(?<n>[a-z0-9_]+)"') | ForEach-Object {
            if ($_.Groups['sub'].Value) { '{0}_{1}_{2}' -f $ns, $_.Groups['sub'].Value, $_.Groups['n'].Value }
            else { '{0}_{1}' -f $ns, $_.Groups['n'].Value }
        })
    $expr = Get-RuleExpr -Body $rule.Body
    $referenced = @([regex]::Matches($expr, '\blogin_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-Equal -Expected 'login_queue_capacity,login_queue_configured_capacity' -Actual ($referenced -join ',') -Because '只比较实际容量与配置容量'
    foreach ($metric in $referenced) {
        Assert-True -Condition ($registered -ccontains $metric) -Because "$metric 必须由 loginqueue/metrics.go 注册(改名后告警静默失效)"
    }
    Assert-Equal -Expected 2 -Actual ([regex]::Matches($expr, '\bmin by \(namespace, zone\) \(login_queue_[a-z_]+\)')).Count -Because '两边按同一组标签取各副本最小值,否则比较对不上序列'
    Assert-Match -Text $expr -Pattern '\(login_queue_capacity\)\s*<\s*min by \(namespace, zone\) \(login_queue_configured_capacity\)' -Because '实际容量小于配置容量才报;没配容量时配置值为 0,永远不报'

    $all = @(Get-ChildItem -LiteralPath (Join-Path $script:RepoRoot 'deploy/k8s') -Filter '*-alerts.yaml' -File | ForEach-Object {
            ([IO.File]::ReadAllText($_.FullName)) -replace "`r`n", "`n"
        } | ForEach-Object { [regex]::Matches($_, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') } | ForEach-Object { $_.Groups[1].Value })
    Assert-Equal -Expected 1 -Actual (@($all | Where-Object { $_ -ceq 'LoginQueueCapacityLimitedByGates' })).Count -Because '告警名不重名'
}

Test-Case 'login-alerts.yaml:login.queue-length 组只有 LoginQueueFull,引用的计数由 loginqueue 注册,outcome 取值是源码里的常量' {
    $group = Get-AlertGroupText -Text $script:LoginAlerts -Group 'login.queue-length'
    Assert-Match -Text $group -Pattern '(?m)^      interval:[ ]*30s[ ]*$' -Because '评估间隔'
    $rules = @(Get-AlertRules -GroupText $group)
    Assert-Equal -Expected 'LoginQueueFull' -Actual ((@($rules | ForEach-Object { $_.Name }) | Sort-Object) -join ',') -Because '规则名单钉死'
    $rule = $rules[0]
    Assert-Match -Text $rule.Body -Pattern '(?m)^            severity:[ ]*critical[ ]*$' -Because '队列满了新玩家连排位都拿不到,要马上有人看'
    foreach ($field in @('summary', 'description', 'runbook_url')) {
        Assert-Match -Text $rule.Body -Pattern ('(?m)^            {0}:' -f $field) -Because "要有 $field"
    }
    Assert-Match -Text $rule.Body -Pattern '(?m)^          for:[ ]*[1-9]\d*m[ ]*$' -Because '按持续判,for 要大于 0'

    $metricsSource = Read-RepoText -RelativePath 'go/login/internal/logic/pkg/loginqueue/metrics.go'
    $ns = [regex]::Match($metricsSource, '(?m)^const metricNamespace = "(?<v>[a-z_]+)"').Groups['v'].Value
    Assert-Match -Text $metricsSource -Pattern '(?s)Namespace:\s*metricNamespace,\s*Subsystem:\s*"",\s*Name:\s*"assign_total"' -Because "${ns}_assign_total 必须由 loginqueue/metrics.go 注册(改名后告警静默失效)"
    Assert-Match -Text $metricsSource -Pattern '(?m)^\s*AssignOutcomeQueueFull\s*=\s*"queue_full"' -Because 'outcome="queue_full" 是队列到上限时的取值'
    $expr = Get-RuleExpr -Body $rule.Body
    $referenced = @([regex]::Matches($expr, '\blogin_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-Equal -Expected "${ns}_assign_total" -Actual ($referenced -join ',') -Because '只引用一个计数'
    Assert-Match -Text $expr -Pattern ('\b{0}\{{outcome="queue_full"\}}' -f [regex]::Escape("${ns}_assign_total")) -Because '只看 outcome="queue_full"'
    Assert-Match -Text $expr -Pattern '\bincrease\(' -Because '按 increase() 判'
    Assert-Match -Text $expr -Pattern '\bsum by \(namespace, zone\)' -Because '按 zone 报:一个 zone 满了不能被别的 zone 摊平'

    $all = @(Get-ChildItem -LiteralPath (Join-Path $script:RepoRoot 'deploy/k8s') -Filter '*-alerts.yaml' -File | ForEach-Object {
            ([IO.File]::ReadAllText($_.FullName)) -replace "`r`n", "`n"
        } | ForEach-Object { [regex]::Matches($_, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') } | ForEach-Object { $_.Groups[1].Value })
    Assert-Equal -Expected 1 -Actual (@($all | Where-Object { $_ -ceq 'LoginQueueFull' })).Count -Because '告警名不重名'
}

Test-Case 'login-alerts.yaml:login.queue-dispatcher 组只有 LoginQueueDispatcherNotExactlyOne,按区判放行者恰好一个,for 盖住交接' {
    $group = Get-AlertGroupText -Text $script:LoginAlerts -Group 'login.queue-dispatcher'
    Assert-Match -Text $group -Pattern '(?m)^      interval:[ ]*30s[ ]*$' -Because '评估间隔'
    $rules = @(Get-AlertRules -GroupText $group)
    Assert-Equal -Expected 'LoginQueueDispatcherNotExactlyOne' -Actual ((@($rules | ForEach-Object { $_.Name }) | Sort-Object) -join ',') -Because '规则名单钉死'
    $rule = $rules[0]
    Assert-Match -Text $rule.Body -Pattern '(?m)^            severity:[ ]*critical[ ]*$' -Because '没人放行时排着的玩家一个都进不来'
    foreach ($field in @('summary', 'description', 'runbook_url')) {
        Assert-Match -Text $rule.Body -Pattern ('(?m)^            {0}:' -f $field) -Because "要有 $field"
    }

    $metricsSource = Read-RepoText -RelativePath 'go/login/internal/logic/pkg/loginqueue/metrics.go'
    $ns = [regex]::Match($metricsSource, '(?m)^const metricNamespace = "(?<v>[a-z_]+)"').Groups['v'].Value
    Assert-Match -Text $metricsSource -Pattern '(?s)Namespace:\s*metricNamespace,\s*Subsystem:\s*"",\s*Name:\s*"dispatcher_is_leader",.*?Labels:\s*\[\]string\{"pod", "zone"\}' -Because "${ns}_dispatcher_is_leader 必须由 loginqueue/metrics.go 注册,且带 zone 标签(改名后告警静默失效)"
    Assert-Match -Text (Get-RuleExpr -Body $rule.Body) -Pattern ('^\s*sum by \(namespace, zone\) \({0}\) != 1\s*$' -f [regex]::Escape("${ns}_dispatcher_is_leader")) -Because '按区判:一个区没人放行不能被别的区盖住;0 个与 2 个以上都要报'

    # for 要盖过最坏的交接:锁的最长寿命(缺省 TTL)加一次竞选间隔,否则每次强杀都误报。
    $forMinutes = [int][regex]::Match($rule.Body, '(?m)^          for:[ ]*(?<v>\d+)m[ ]*$').Groups['v'].Value
    $config = Read-RepoText -RelativePath 'go/login/etc/login.yaml'
    $ttlSeconds = [int][regex]::Match($config, '(?m)^\s*DispatcherLockTTL:\s*(?<v>\d+)s').Groups['v'].Value
    Assert-True -Condition ($ttlSeconds -gt 0) -Because '夹具前提:login.yaml 写着 Queue.DispatcherLockTTL(秒)'
    Assert-True -Condition ($forMinutes * 60 -ge 2 * $ttlSeconds) -Because "for ${forMinutes}m 至少是锁 TTL(${ttlSeconds}s)的两倍"

    $all = @(Get-ChildItem -LiteralPath (Join-Path $script:RepoRoot 'deploy/k8s') -Filter '*-alerts.yaml' -File | ForEach-Object {
            ([IO.File]::ReadAllText($_.FullName)) -replace "`r`n", "`n"
        } | ForEach-Object { [regex]::Matches($_, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') } | ForEach-Object { $_.Groups[1].Value })
    Assert-Equal -Expected 1 -Actual (@($all | Where-Object { $_ -ceq 'LoginQueueDispatcherNotExactlyOne' })).Count -Because '告警名不重名'
}

Test-Case 'login-alerts.yaml:login.gate-health 组两条持续型规则,引用的计数由 loginqueue 注册,标签取值是源码里的常量' {
    $rules = Get-AlertRules -GroupText (Get-AlertGroupText -Text $script:LoginAlerts -Group 'login.gate-health')
    Assert-Equal -Expected 'LoginGateStaleExcludedSustained,LoginQueueAdmitRecheckBlind' -Actual ((@($rules | ForEach-Object { $_.Name }) | Sort-Object) -join ',') -Because '规则名单钉死'

    $eligibility = Read-RepoText -RelativePath 'go/login/internal/logic/pkg/loginqueue/gate_eligibility.go'
    $recheck = Read-RepoText -RelativePath 'go/login/internal/logic/pkg/loginqueue/admit_recheck.go'
    $metricsSource = Read-RepoText -RelativePath 'go/login/internal/logic/pkg/loginqueue/metrics.go'
    $ns = [regex]::Match($metricsSource, '(?m)^const metricNamespace = "(?<v>[a-z_]+)"').Groups['v'].Value
    Assert-Match -Text $eligibility -Pattern '(?s)Namespace:\s*"login",\s*Subsystem:\s*"gate_pick",\s*Name:\s*"excluded_total"' -Because 'login_gate_pick_excluded_total 由 gate_eligibility.go 注册'
    Assert-Match -Text $recheck -Pattern '(?s)Namespace:\s*metricNamespace,\s*Subsystem:\s*"",\s*Name:\s*"admit_gate_recheck_total"' -Because "${ns}_admit_gate_recheck_total 由 admit_recheck.go 注册"
    Assert-Match -Text $recheck -Pattern '(?m)^\s*admitRecheckUnchecked\s*=\s*"unchecked"' -Because 'outcome="unchecked" 是复核读不到候选时的取值'

    # 两条都按「持续」判:for 必须大于 0,严重级别分开(停写 gate 上的玩家多半卡住了,要马上有人看)。
    $expect = @{
        'LoginGateStaleExcludedSustained' = @{ Severity = 'critical'; Metric = 'login_gate_pick_excluded_total'; Selector = 'reason="stale"' }
        'LoginQueueAdmitRecheckBlind'     = @{ Severity = 'warning'; Metric = "${ns}_admit_gate_recheck_total"; Selector = 'outcome="unchecked"' }
    }
    foreach ($rule in $rules) {
        $want = $expect[$rule.Name]
        Assert-Match -Text $rule.Body -Pattern ('(?m)^            severity:[ ]*{0}[ ]*$' -f $want.Severity) -Because "$($rule.Name) 的 severity 应为 $($want.Severity)"
        Assert-Match -Text $rule.Body -Pattern '(?m)^            summary:' -Because "$($rule.Name) 要有 summary"
        Assert-Match -Text $rule.Body -Pattern '(?m)^            description:' -Because "$($rule.Name) 要有 description"
        Assert-Match -Text $rule.Body -Pattern '(?m)^            runbook_url:' -Because "$($rule.Name) 要有 runbook_url"
        Assert-Match -Text $rule.Body -Pattern '(?m)^          for:[ ]*[1-9]\d*m[ ]*$' -Because "$($rule.Name) 按持续判,for 要大于 0"
        $expr = Get-RuleExpr -Body $rule.Body
        $referenced = @([regex]::Matches($expr, '\blogin_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
        Assert-Equal -Expected $want.Metric -Actual ($referenced -join ',') -Because "$($rule.Name) 只引用一个计数"
        Assert-Match -Text $expr -Pattern ('\b{0}\{{{1}\}}' -f [regex]::Escape($want.Metric), [regex]::Escape($want.Selector)) -Because "$($rule.Name) 只看 $($want.Selector)"
        Assert-Match -Text $expr -Pattern '\bincrease\(' -Because "$($rule.Name) 按 increase() 判"
    }

    $all = @(Get-ChildItem -LiteralPath (Join-Path $script:RepoRoot 'deploy/k8s') -Filter '*-alerts.yaml' -File | ForEach-Object {
            ([IO.File]::ReadAllText($_.FullName)) -replace "`r`n", "`n"
        } | ForEach-Object { [regex]::Matches($_, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') } | ForEach-Object { $_.Groups[1].Value })
    foreach ($name in @('LoginGateStaleExcludedSustained', 'LoginQueueAdmitRecheckBlind')) {
        Assert-Equal -Expected 1 -Actual (@($all | Where-Object { $_ -ceq $name })).Count -Because "$name 告警名不重名"
    }
}

Test-Case 'login-alerts.yaml:login.role-list 组只有 LoginRoleListHomeZoneFallbackSustained,引用的计数由 homezone 注册' {
    $group = Get-AlertGroupText -Text $script:LoginAlerts -Group 'login.role-list'
    Assert-Match -Text $group -Pattern '(?m)^      interval:[ ]*30s[ ]*$' -Because '评估间隔'
    $rules = @(Get-AlertRules -GroupText $group)
    Assert-Equal -Expected 'LoginRoleListHomeZoneFallbackSustained' -Actual ((@($rules | ForEach-Object { $_.Name }) | Sort-Object) -join ',') -Because '规则名单钉死'
    $rule = $rules[0]
    Assert-Match -Text $rule.Body -Pattern '(?m)^            severity:[ ]*warning[ ]*$' -Because '登录照常放行,只是归属可能显示旧区'
    foreach ($field in @('summary', 'description', 'runbook_url')) {
        Assert-Match -Text $rule.Body -Pattern ('(?m)^            {0}:' -f $field) -Because "要有 $field"
    }
    Assert-Match -Text $rule.Body -Pattern '(?m)^          for:[ ]*10m[ ]*$' -Because '单次超时不报,持续 10 分钟才报'
    $expr = Get-RuleExpr -Body $rule.Body
    Assert-Match -Text $expr -Pattern '\brate\(login_role_list_home_zone_fallback_total\[5m\]\)' -Because '按持续速率判'
    $source = Read-RepoText -RelativePath 'go/login/internal/logic/pkg/homezone/homezone.go'
    Assert-Match -Text $source -Pattern '(?m)^\s*Name:\s*"login_role_list_home_zone_fallback_total",' -Because '计数由 homezone 注册(改名后告警静默失效)'

    $all = @(Get-ChildItem -LiteralPath (Join-Path $script:RepoRoot 'deploy/k8s') -Filter '*-alerts.yaml' -File | ForEach-Object {
            ([IO.File]::ReadAllText($_.FullName)) -replace "`r`n", "`n"
        } | ForEach-Object { [regex]::Matches($_, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') } | ForEach-Object { $_.Groups[1].Value })
    Assert-Equal -Expected 1 -Actual (@($all | Where-Object { $_ -ceq 'LoginRoleListHomeZoneFallbackSustained' })).Count -Because '告警名不重名'
}

Test-Case 'login-alerts.yaml:login.passport-session 组只有 CheckFailing 与 MassRevocation,引用的计数由 passportsession 注册,result 取值是源码里的常量' {
    $group = Get-AlertGroupText -Text $script:LoginAlerts -Group 'login.passport-session'
    Assert-Match -Text $group -Pattern '(?m)^      interval:[ ]*30s[ ]*$' -Because '评估间隔'
    $rules = @(Get-AlertRules -GroupText $group)
    Assert-Equal -Expected 'LoginPassportSessionCheckFailing,LoginPassportSessionMassRevocation' -Actual ((@($rules | ForEach-Object { $_.Name }) | Sort-Object) -join ',') -Because '规则名单钉死'
    $rule = @($rules | Where-Object { $_.Name -ceq 'LoginPassportSessionCheckFailing' })[0]
    Assert-Match -Text $rule.Body -Pattern '(?m)^            severity:[ ]*warning[ ]*$' -Because '登录照常,只是改密 / 封禁踢不掉游戏登录'
    foreach ($field in @('summary', 'description', 'runbook_url')) {
        Assert-Match -Text $rule.Body -Pattern ('(?m)^            {0}:' -f $field) -Because "要有 $field"
    }
    Assert-Match -Text $rule.Body -Pattern '(?m)^          for:[ ]*10m[ ]*$' -Because '偶发超时不报,持续 10 分钟才报'
    $expr = Get-RuleExpr -Body $rule.Body
    Assert-Match -Text $expr -Pattern 'rate\(login_passport_session_check_total\{result="error"\}\[10m\]\)' -Because '分子是核对不了(照常续期)的那一档'
    Assert-Match -Text $expr -Pattern '/ sum by \(namespace\) \(rate\(login_passport_session_check_total\[10m\]\)\) > 0\.5' -Because '按占比判,分母是全部核对'
    $source = Read-RepoText -RelativePath 'go/login/internal/logic/pkg/passportsession/passportsession.go'
    Assert-Match -Text $source -Pattern 'Namespace:\s*"login",\s*Subsystem:\s*"passport",\s*Name:\s*"session_check_total",' -Because '计数由 passportsession 注册(改名后告警静默失效)'
    Assert-Match -Text $source -Pattern '(?m)^\s*resultError\s+=\s*"error"' -Because 'result="error" 是源码里核对不了时记的取值'

    # 成批误吊销(Endpoint 指到别的通行证时查谁都查不到):按「查不到」的次数报 critical。
    $mass = @($rules | Where-Object { $_.Name -ceq 'LoginPassportSessionMassRevocation' })[0]
    Assert-Match -Text $mass.Body -Pattern '(?m)^            severity:[ ]*critical[ ]*$' -Because '玩家正被成批踢下线'
    Assert-Match -Text $mass.Body -Pattern '(?m)^          for:[ ]*5m[ ]*$' -Because '持续 5 分钟才报'
    foreach ($field in @('summary', 'description', 'runbook_url')) {
        Assert-Match -Text $mass.Body -Pattern ('(?m)^            {0}:' -f $field) -Because "要有 $field"
    }
    Assert-Match -Text (Get-RuleExpr -Body $mass.Body) -Pattern 'increase\(login_passport_session_check_total\{result="user_gone"\}\[10m\]\)\) > 20' -Because '10 分钟 20 次以上判查不到'
    $authSource = Read-RepoText -RelativePath 'go/login/internal/logic/pkg/auth/passport_admin.go'
    Assert-Match -Text $authSource -Pattern '(?m)PassportSessionUserGone\s+=\s*"user_gone"' -Because 'result="user_gone" 是源码里判查不到时记的取值'

    $all = @(Get-ChildItem -LiteralPath (Join-Path $script:RepoRoot 'deploy/k8s') -Filter '*-alerts.yaml' -File | ForEach-Object {
            ([IO.File]::ReadAllText($_.FullName)) -replace "`r`n", "`n"
        } | ForEach-Object { [regex]::Matches($_, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') } | ForEach-Object { $_.Groups[1].Value })
    foreach ($name in @('LoginPassportSessionCheckFailing', 'LoginPassportSessionMassRevocation')) {
        Assert-Equal -Expected 1 -Actual (@($all | Where-Object { $_ -ceq $name })).Count -Because "告警名 $name 不重名"
    }
}

exit (Complete-TestRun -SuiteName 'gate_pick_alerts_contract')
