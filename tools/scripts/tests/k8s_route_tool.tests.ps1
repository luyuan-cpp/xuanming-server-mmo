#requires -Version 7
<#
.SYNOPSIS
    route-tool 一次性 Job 入口(tools/scripts/k8s_route_tool.ps1)与 Job 模板(deploy/k8s/manifests/go-svc/data-service-route-tool.yaml)的契约测试。
.DESCRIPTION
    D1 第 1b-3 批(docs/handoff/launch-readiness-20261013/spec_D1_batch1b2_2_3.md §7 第 3 条、§13.4 第 3 条)。
    只测渲染与参数校验:从脚本 AST 抽函数直接调用(不执行入口);另以子进程跑两次 -DryRun / 非法参数,PATH 最前面放一个
    一被调用就记账的假 kubectl,断言这两条路径**一次都不调用 kubectl**、不建报告目录。不访问任何集群。
.EXAMPLE
    pwsh -NoProfile -File tools/scripts/tests/k8s_route_tool.tests.ps1
#>

$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"
# Get-RepoRoot / Get-ToolsScriptsDir / Invoke-ToolScript / Get-ManifestBlocks,以及 release_common(Resolve-ImagePullPolicy)。
. "$PSScriptRoot/lib/deploy_capture.ps1"

$script:RouteToolScript = Join-Path (Get-ToolsScriptsDir) 'k8s_route_tool.ps1'
$parseTokens = $null
$parseErrors = $null
$script:RouteToolAst = [Management.Automation.Language.Parser]::ParseFile($script:RouteToolScript, [ref]$parseTokens, [ref]$parseErrors)
if ($parseErrors.Count -gt 0) { throw "k8s_route_tool.ps1 语法错误: $($parseErrors.Message -join '; ')" }
foreach ($node in $script:RouteToolAst.FindAll({ param($a) $a -is [Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    Set-Item -Path "Function:script:$($node.Name)" -Value $node.Body.GetScriptBlock()
}
foreach ($name in @('Get-RouteToolContract', 'Get-RouteToolArgErrors', 'New-RouteToolRunId', 'ConvertTo-RouteToolArgsYaml', 'New-RouteToolJobManifest',
        'Get-RouteToolSchemaPermissionSecret', 'Assert-RouteToolSchemaSecretKeys', 'Split-RouteToolLog', 'Resolve-RouteToolExitCode', 'Get-RouteToolJobPhase', 'Invoke-RouteTool',
        'Save-RouteToolSummary', 'Save-RouteToolReportText')) {
    if (-not (Test-Path "Function:$name")) { throw "k8s_route_tool.ps1 缺少函数 $name(后续断言无意义)" }
}
# Read-MaintenanceJson:脚本 dot-source 它来读 SQL boot 目录;这里只抽了脚本自己的函数,要同样 dot-source(只定义函数,不执行维护命令)。
. (Join-Path (Get-ToolsScriptsDir) 'maintenance_drain.ps1')

# SQL boot 目录夹具(deploy_capture.ps1 的 New-SqlWriterCatalogFixture):zone z1 的 data-service 条目带 schemaPermissionSecret = fixture-schema-permission。
$script:CatalogFixtureRoot = Join-Path ([IO.Path]::GetTempPath()) ('route-tool-catalog-' + [guid]::NewGuid().ToString('N'))
$script:CatalogFixture = New-SqlWriterCatalogFixture -Root $script:CatalogFixtureRoot -Namespaces @('mmorpg-zone-z1')
$script:FixtureSchemaSecret = 'fixture-schema-permission'

function Read-RepoText {
    param([Parameter(Mandatory = $true)][string]$RelativePath)
    return ([IO.File]::ReadAllText((Join-Path (Get-RepoRoot) $RelativePath)) -replace "`r`n", "`n")
}

function Get-ThrownMessage {
    param([Parameter(Mandatory = $true)][scriptblock]$Action)
    try { & $Action | Out-Null } catch { return $_.Exception.Message }
    return ''
}

# 渲染一份清单(缺省参数可逐项覆盖)。
function New-TestManifest {
    param(
        [string]$RunId = '20261019-120000-00ab',
        [string]$Image = 'ghcr.io/luyuancpp/mmorpg-data-service:0123456789ab',
        [string]$PullPolicy = 'IfNotPresent',
        [string[]]$Arguments = @('tidb-prepare', '-zones=1,2'),
        [int]$TimeoutSeconds = 2400,
        [string]$TemplateText = (Read-RepoText (Get-RouteToolContract).JobTemplate),
        [string]$SchemaPermissionSecret = $script:FixtureSchemaSecret
    )
    return New-RouteToolJobManifest -TemplateText $TemplateText -RunId $RunId -Image $Image -PullPolicy $PullPolicy -Arguments $Arguments `
        -TimeoutSeconds $TimeoutSeconds -SchemaPermissionSecret $SchemaPermissionSecret
}

# 清单里容器 args 那一行(JSON 数组)还原成字符串数组。
function Get-ManifestArgs {
    param([Parameter(Mandatory = $true)][string]$Manifest)
    $lines = @([regex]::Matches($Manifest, '(?m)^[ ]+args:[ ]*(?<v>\[.*\])[ ]*$'))
    if ($lines.Count -ne 1) { throw "清单里 args 行应恰好一处(实际 $($lines.Count) 处)" }
    return [string[]]@($lines[0].Groups['v'].Value | ConvertFrom-Json)
}

Write-Host ''
Write-Host '=== k8s_route_tool.ps1 / data-service-route-tool.yaml contract tests ==='

Test-Case '参数块:-ZoneName / -RouteToolArgs 必填;-TimeoutSeconds 缺省 2400 且有上下限;与 k8s_deploy.ps1 同名的 -NamespacePrefix / -KubeContext / -KubeConfig 缺省值一致' {
    $params = @{}
    foreach ($p in $script:RouteToolAst.ParamBlock.Parameters) { $params[$p.Name.VariablePath.UserPath] = $p }
    foreach ($name in @('ZoneName', 'RouteToolArgs', 'ReportDir', 'TimeoutSeconds', 'Image', 'DryRun', 'NamespacePrefix', 'KubeContext', 'KubeConfig')) {
        Assert-True -Condition $params.ContainsKey($name) -Because "缺少参数 -$name"
    }
    Assert-Equal -Expected 2400 -Actual $params['TimeoutSeconds'].DefaultValue.Value -Because '缺省 40 分钟:大于子命令自己的 -timeout 缺省 30m 再加启动开销,K8s 不会抢在 route-tool 自己超时之前杀它'
    $range = @($params['TimeoutSeconds'].Attributes | Where-Object { $_ -is [Management.Automation.Language.AttributeAst] -and $_.TypeName.Name -eq 'ValidateRange' })
    Assert-Equal -Expected 1 -Actual $range.Count -Because '-TimeoutSeconds 必须有 ValidateRange'
    $deployAst = [Management.Automation.Language.Parser]::ParseFile((Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1'), [ref]$null, [ref]$null)
    foreach ($name in @('NamespacePrefix', 'KubeContext', 'KubeConfig')) {
        $deployParam = @($deployAst.ParamBlock.Parameters | Where-Object { $_.Name.VariablePath.UserPath -eq $name })
        Assert-Equal -Expected 1 -Actual $deployParam.Count -Because "k8s_deploy.ps1 应当有 -$name"
        Assert-Equal -Expected $deployParam[0].DefaultValue.Extent.Text -Actual $params[$name].DefaultValue.Extent.Text -Because "-$name 的缺省值与 k8s_deploy.ps1 一致(namespace = <NamespacePrefix>-<ZoneName> 同一口径)"
    }
    $zonePattern = @($params['ZoneName'].Attributes | Where-Object { $_ -is [Management.Automation.Language.AttributeAst] -and $_.TypeName.Name -eq 'ValidatePattern' })
    Assert-Equal -Expected 1 -Actual $zonePattern.Count -Because '-ZoneName 必须有 ValidatePattern(进 namespace 名,只许 DNS 标签字符)'
}

Test-Case '契约字面量与源头一致:固定 args 的配置文件名 == data-service.yaml 选中的那一份;ConfigMap 名 == migrate Job 与部署目录;cli.go 的每个子命令恰好归 Job 或运维机一组;SQL boot 目录与 k8s_deploy.ps1 同一份;镜像 ENTRYPOINT 是 /app/service' {
    $c = Get-RouteToolContract
    $serviceManifest = Read-RepoText 'deploy/k8s/manifests/go-svc/data-service.yaml'
    # 第一行 args 是 registrar init,取带 -f 的那一行(主容器)。常驻进程读本 boot 选中的配置(私有子目录),route-tool 的 Job 读 ConfigMap 挂载的模板,文件名相同。
    $serviceArgs = @([regex]::Matches($serviceManifest, '(?m)^[ ]+args:[ ]*(?<v>\[.*\])[ ]*$') | Where-Object { $_.Groups['v'].Value -match '"-f"' })
    Assert-Equal -Expected 1 -Actual $serviceArgs.Count -Because 'data-service.yaml 里主容器应当有一行带 -f 的 args: [...]'
    $serviceArgList = [string[]]@($serviceArgs[0].Groups['v'].Value | ConvertFrom-Json)
    Assert-Equal -Expected '-f /app/etc/private/data_service.yaml' -Actual (@($serviceArgList | Select-Object -Last 2) -join ' ') -Because '在役服务读写者启动目录选中的配置'
    Assert-Equal -Expected '-f /app/etc/data_service.yaml' -Actual (@($c.FixedArgs | Select-Object -First 2) -join ' ') -Because 'route-tool 读同名配置文件,挂 ConfigMap'
    Assert-Equal -Expected '-route-tool' -Actual $c.FixedArgs[2] -Because 'data_service.go 的工具入口 flag 是 -route-tool'
    Assert-Match -Text (Read-RepoText 'go/data_service/data_service.go') -Pattern '"route-tool"' -Because 'data_service.go 里要有 -route-tool 这个 flag'
    # data-service.yaml 不挂这个 ConfigMap:常驻进程的配置在本 Pod 的私有 emptyDir(Add-SqlWriterBootManifest、manifests/go-svc/data-service.yaml)。
    foreach ($path in @('deploy/k8s/manifests/go-svc/data-service-migrate.yaml', $c.JobTemplate)) {
        Assert-Match -Text (Read-RepoText $path) -Pattern ('(?m)^[ ]+name:[ ]*' + [regex]::Escape($c.ConfigMapName) + '[ ]*$') -Because "$path 挂的是同一个 ConfigMap $($c.ConfigMapName)"
    }
    Assert-Match -Text (Read-RepoText 'tools/scripts/k8s_deploy.ps1') -Pattern ('"data-service"\s*=\s*@\{\s*ConfigMap\s*=\s*"' + [regex]::Escape($c.ConfigMapName) + '"') -Because 'ConfigMap 名来自部署目录 $GoSvcCatalogue."data-service"'
    $cli = Read-RepoText 'go/data_service/internal/routetoolcli/cli.go'
    $subs = @([regex]::Matches($cli, '(?m)^\s*sub[A-Z][A-Za-z0-9]*\s*=\s*"(?<s>[a-z][a-z0-9-]*)"') | ForEach-Object { $_.Groups['s'].Value })
    Assert-True -Condition ($subs.Count -ge 3) -Because "cli.go 里应当至少有 3 个 sub* 子命令常量(实际 $($subs.Count) 个),正则失配时这条先红"
    foreach ($sub in $subs) {
        $inJob = $c.Subcommands -ccontains $sub
        $onOperator = $c.OperatorSideSubcommands -ccontains $sub
        Assert-True -Condition ($inJob -xor $onOperator) -Because "cli.go 的子命令 '$sub' 必须恰好在 Get-RouteToolContract 的 Subcommands(Job 跑)或 OperatorSideSubcommands(运维机跑)其中一组里"
    }
    Assert-Equal -Expected (@($subs | Sort-Object) -join ',') -Actual (@(@($c.Subcommands) + @($c.OperatorSideSubcommands) | Sort-Object) -join ',') -Because '两组合起来就是 cli.go 的全部子命令,不多不少'
    Assert-Equal -Expected 'tidb-prepare' -Actual (@($c.Subcommands) -join ',') -Because 'Job 只跑 tidb-prepare:freeze / unfreeze 用维护 owner 的身份,不进集群'
    # 前置核对查的键(SchemaSecretKeys)就是 Job 模板经 secretKeyRef 引用的键,不多不少:模板加了键而核对没跟上,缺键的 Secret 又会让 Pod 卡到 deadline。
    $templateKeys = @([regex]::Matches((Read-RepoText $c.JobTemplate), 'secretKeyRef: \{name: PLACEHOLDER_SCHEMA_PERMISSION_SECRET, key: (?<k>[a-z0-9._-]+),') | ForEach-Object { $_.Groups['k'].Value })
    Assert-Equal -Expected (@($c.SchemaSecretKeys | Sort-Object) -join ',') -Actual (@($templateKeys | Sort-Object -Unique) -join ',') -Because 'SchemaSecretKeys 与 Job 模板引用的 schema Secret 键一致'
    # SQL boot 目录:同一个环境变量、同一个字段名(k8s_deploy.ps1 的 Get-SqlWriterCatalogEntry 与 Add-SchemaPermissionManifest)。
    $deploy = Read-RepoText 'tools/scripts/k8s_deploy.ps1'
    Assert-Match -Text $deploy -Pattern ("GetEnvironmentVariable\('" + [regex]::Escape($c.BootCatalogEnv) + "','Process'\)") -Because '与 k8s_deploy.ps1 读同一个 SQL boot 目录'
    Assert-Match -Text $deploy -Pattern ('\$entry\.' + [regex]::Escape($c.SchemaSecretField) + '\b') -Because 'schema 身份的 Secret 名与 Add-SchemaPermissionManifest 取的是同一个字段'
    Assert-Match -Text (Read-RepoText 'deploy/k8s/Dockerfile.go-svc') -Pattern '(?m)^ENTRYPOINT \["/app/service"\]' -Because '模板写了 command,要显式调 /app/service;镜像入口改了这里先红'
}

Test-Case 'Get-RouteToolArgErrors:合法组合放行;空、未知子命令、运维机子命令、入口参数、控制字符、整条命令行塞成一项都拒绝并点名' {
    foreach ($ok in @(
            @('tidb-prepare'), @('tidb-prepare', '-zones=1,2,3', '-dry-run=false'), @('tidb-prepare', '-timeout', '60m')
        )) {
        $errors = @(Get-RouteToolArgErrors -Arguments $ok)
        Assert-Equal -Expected 0 -Actual $errors.Count -Because "合法参数 '$($ok -join ' ')' 不该被拒:$($errors -join ';')"
    }
    foreach ($case in @(
            @{ Args = @(); Pattern = 'is empty' }
            @{ Args = @('tidb-prepare -zones=1'); Pattern = 'the whole command line seems to have been passed as one string' }
            @{ Args = @('tidb-prepare,-zones=1'); Pattern = 'the whole command line seems to have been passed as one string' }
            @{ Args = @('Freeze'); Pattern = "'Freeze' is not a known subcommand" }
            @{ Args = @('-zones=1', 'tidb-prepare'); Pattern = 'is not a known subcommand' }
            @{ Args = @('audit'); Pattern = "'audit' is not a known subcommand" }
            @{ Args = @('tidb-prepare', '-f', 'other.yaml'); Pattern = "'-f' is an entry flag" }
            @{ Args = @('tidb-prepare', '--f=other.yaml'); Pattern = "'--f=other.yaml' is an entry flag" }
            @{ Args = @('tidb-prepare', '-route-tool'); Pattern = 'is an entry flag' }
            @{ Args = @('tidb-prepare', '-migrate'); Pattern = 'is an entry flag' }
            @{ Args = @('tidb-prepare', '-version'); Pattern = 'is an entry flag' }
            @{ Args = @('tidb-prepare', ''); Pattern = 'item 2 is an empty string' }
            @{ Args = @('tidb-prepare', "-zones=1`n2"); Pattern = 'control character' }
            @{ Args = @('tidb-prepare', "-zones=1`t2"); Pattern = 'control character' }
            # freeze / unfreeze 用维护 owner 的身份,在运维机上跑:拒绝并给出跑法,不当成「不认识的子命令」。
            @{ Args = @('freeze', '-reason=全局库回档 2026-10-19'); Pattern = "'freeze' does not run as a K8s Job[\s\S]*MMORPG_SQL_MAINTENANCE_DSN[\s\S]*-route-tool freeze" }
            @{ Args = @('unfreeze', '-ticket-id=00112233445566778899aabbccddeeff'); Pattern = "'unfreeze' does not run as a K8s Job[\s\S]*maintenance_drain\.ps1" }
        )) {
        $errors = @(Get-RouteToolArgErrors -Arguments $case.Args)
        Assert-True -Condition ($errors.Count -gt 0) -Because "非法参数 '$($case.Args -join '|')' 必须被拒"
        Assert-Match -Text ($errors -join ';') -Pattern $case.Pattern -Because "拒绝文本要点名原因('$($case.Args -join '|')')"
    }
    Assert-True -Condition (@(Get-RouteToolArgErrors -Arguments $null).Count -gt 0) -Because '$null 与空数组同样拒绝'
}

Test-Case 'New-RouteToolRunId:yyyyMMdd-HHmmss-<4 位小写十六进制>,能进 Job 名(≤ 63 字符的 DNS 标签)' {
    $id = New-RouteToolRunId -Now ([datetime]::new(2026, 10, 19, 7, 5, 9)) -Random 0xAB
    Assert-Equal -Expected '20261019-070509-00ab' -Actual $id -Because '时间按 InvariantCulture 格式化,随机数补零到 4 位小写十六进制'
    Assert-Equal -Expected '20261019-070509-ffff' -Actual (New-RouteToolRunId -Now ([datetime]::new(2026, 10, 19, 7, 5, 9)) -Random 65535) -Because '上界'
    $jobName = "$((Get-RouteToolContract).JobNamePrefix)-$id"
    Assert-True -Condition ($jobName.Length -le 63 -and $jobName -cmatch '^[a-z0-9]([-a-z0-9]*[a-z0-9])?$') -Because "Job 名 '$jobName' 必须是 ≤ 63 字符的 DNS 标签(Pod 的 job-name 标签值同长)"
}

Test-Case 'New-RouteToolJobManifest:Job 名 / 运行号 / 镜像 / 拉取策略 / deadline / schema 身份 Secret 替换到位,args = 固定前缀 + 子命令,backoffLimit 0、restartPolicy Never、不带 app=data-service,不残留占位' {
    $c = Get-RouteToolContract
    $manifest = New-TestManifest -TimeoutSeconds 4200
    Assert-Match -Text $manifest -Pattern '(?m)^kind: Job$' -Because '渲染结果是一个 Job'
    Assert-Match -Text $manifest -Pattern ('(?m)^  name: ' + [regex]::Escape("$($c.JobNamePrefix)-20261019-120000-00ab") + '$') -Because 'Job 名 = 前缀 + 运行号(每次新名字,不删上一次的 Job)'
    Assert-Match -Text $manifest -Pattern '(?m)^  backoffLimit: 0$' -Because '不自动重试:重跑与否由人看过输出再定'
    Assert-Match -Text $manifest -Pattern '(?m)^  activeDeadlineSeconds: 4200$' -Because 'activeDeadlineSeconds = -TimeoutSeconds'
    Assert-Match -Text $manifest -Pattern '(?m)^  ttlSecondsAfterFinished: \d+$' -Because '结束的 Job 由 K8s 自己回收(报告目录才是长期留档)'
    Assert-Match -Text $manifest -Pattern '(?m)^      restartPolicy: Never$' -Because 'Pod 不原地重启'
    Assert-Match -Text $manifest -Pattern ('(?m)^          image: "' + [regex]::Escape('ghcr.io/luyuancpp/mmorpg-data-service:0123456789ab') + '"$') -Because '镜像原样写入(JSON 字符串)'
    Assert-Match -Text $manifest -Pattern '(?m)^          imagePullPolicy: IfNotPresent$' -Because '拉取策略原样写入'
    Assert-Match -Text $manifest -Pattern ('(?m)^        - name: ' + [regex]::Escape($c.ContainerName) + '$') -Because "容器名是 $($c.ContainerName)(取退出码与日志按它认)"
    Assert-Match -Text $manifest -Pattern '(?m)^              value: "20261019-120000-00ab"$' -Because '运行号进容器环境变量,标记行带它'
    Assert-Match -Text $manifest -Pattern '(?m)^            - name: svc-config$' -Because '容器挂载 svc-config 卷'
    Assert-Match -Text $manifest -Pattern '(?m)^              mountPath: /app/etc$' -Because 'ConfigMap 挂到 /app/etc(与在役服务同一路径)'
    Assert-NotMatch -Text $manifest -Pattern '(?m)^\s+app: data-service\s*$' -Because '标签刻意不用 app=data-service:Service / PDB 的 selector 会把工具 Pod 当成 gRPC 后端'
    Assert-Match -Text $manifest -Pattern ('(?m)^    app: ' + [regex]::Escape($c.JobAppLabel) + '$') -Because '查在途 Job 按 app=data-service-route-tool'
    Assert-NotMatch -Text $manifest -Pattern '(?-i)PLACEHOLDER_|__[A-Z][A-Z0-9_]*__' -Because '不残留任何占位'
    $renderedArgs = Get-ManifestArgs -Manifest $manifest
    Assert-Equal -Expected '-f|/app/etc/data_service.yaml|-route-tool|tidb-prepare|-zones=1,2' -Actual ($renderedArgs -join '|') -Because 'args = -f /app/etc/data_service.yaml -route-tool <子命令与参数>'
    # 连库身份:data-service 的 schema 身份,两个键都从 SQL boot 目录登记的那份 Secret 引用;不写 optional,缺了 Pod 起不来。
    foreach ($pair in @(@('MMORPG_SQL_SCHEMA_DSN', 'dsn'), @('MMORPG_SQL_SCHEMA_PRINCIPAL', 'principal'))) {
        $pattern = '(?m)^[ ]+- name: ' + $pair[0] + '\n[ ]+valueFrom:\n[ ]+secretKeyRef: \{name: ' + [regex]::Escape($script:FixtureSchemaSecret) + ', key: ' + $pair[1] + ', optional: false\}$'
        Assert-Match -Text $manifest -Pattern $pattern -Because "$($pair[0]) 只经 schema 身份 Secret 的键 $($pair[1]) 引用,清单里没有明文 value"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($manifest, '(?m)^[ ]+- name: ' + $pair[0] + '[ ]*$').Count) -Because "$($pair[0]) 只注入一次"
    }
    Assert-NotMatch -Text $manifest -Pattern 'MMORPG_MYSQL_PASSWORD|mysql-auth' -Because '不再注入共享数据库口令:账号、口令、地址都来自 schema 身份的连接串'
    # 只看 env 条目:模板文件头的注释为了说明跑法会提到这几个变量名。
    Assert-NotMatch -Text $manifest -Pattern '(?m)^[ ]+- name: (MMORPG_SQL_MAINTENANCE_DSN|MMORPG_SQL_OPERATOR_PRINCIPAL|MMORPG_SQL_PHYSICAL_AUTHORITY_SHA256)[ ]*$' -Because '维护身份不进集群(freeze / unfreeze 在运维机上跑)'
}

Test-Case 'args 逐项 JSON 转义:引号、反斜杠、中文、逗号、等号原样往返;镜像里的说明文字(含空格与括号)也是合法 YAML 字符串' {
    $tricky = @('tidb-prepare', '-max-report=回档 "PITR" C:\tmp, 2026-10-19', '-zones=1,2')
    $manifest = New-TestManifest -Arguments $tricky -Image '(resolved at run time from statefulset/data-service in mmorpg-zone-z1)'
    $renderedArgs = Get-ManifestArgs -Manifest $manifest
    Assert-Equal -Expected (@('-f', '/app/etc/data_service.yaml', '-route-tool') + $tricky -join '|') -Actual ($renderedArgs -join '|') -Because '每一项都必须原样还原(不按逗号 / 空格切,不吞引号与反斜杠)'
    $imageLine = [regex]::Match($manifest, '(?m)^          image: (?<v>.*)$').Groups['v'].Value
    Assert-Equal -Expected '(resolved at run time from statefulset/data-service in mmorpg-zone-z1)' -Actual ($imageLine | ConvertFrom-Json) -Because '镜像写成 JSON 字符串,说明文字不会被 YAML 误解析'
}

Test-Case 'New-RouteToolJobManifest 负向:运行号形状、拉取策略、镜像含换行、参数非法、运维机子命令、schema 身份 Secret 名非法、模板多出未知占位都 throw' {
    Assert-Match -Text (Get-ThrownMessage { New-TestManifest -RunId 'NOT-A-RUN-ID' }) -Pattern '运行号' -Because '运行号进 Job 名,形状不对就拒绝'
    Assert-Match -Text (Get-ThrownMessage { New-TestManifest -PullPolicy 'always' }) -Pattern '拉取策略' -Because 'K8s 枚举区分大小写'
    Assert-Match -Text (Get-ThrownMessage { New-TestManifest -Image "a`nb" }) -Pattern '镜像引用' -Because '镜像不许含控制字符'
    Assert-Match -Text (Get-ThrownMessage { New-TestManifest -Arguments @('drop-everything') }) -Pattern 'is not a known subcommand' -Because '渲染前再核一遍参数(纵深防御)'
    Assert-Match -Text (Get-ThrownMessage { New-TestManifest -Arguments @('freeze', '-reason=x') }) -Pattern 'does not run as a K8s Job' -Because 'freeze 渲染不出 Job(维护身份不进集群)'
    foreach ($bad in @('Bad_Name', 'with space', "a`nb", ('x' * 254))) {
        Assert-Match -Text (Get-ThrownMessage { New-TestManifest -SchemaPermissionSecret $bad }) -Pattern 'not a valid Secret name' -Because "Secret 名 '$bad' 不是合法的 DNS 子域名,渲染前拒绝"
    }
    $template = (Read-RepoText (Get-RouteToolContract).JobTemplate) + "`n# PLACEHOLDER_SOMETHING_NEW`n"
    Assert-Match -Text (Get-ThrownMessage { New-TestManifest -TemplateText $template }) -Pattern 'PLACEHOLDER_SOMETHING_NEW' -Because '模板加了新占位而渲染没跟上时 fail-closed,点名占位'
}

Test-Case 'Get-RouteToolSchemaPermissionSecret:取 SQL boot 目录里 <namespace>/data-service 的 schemaPermissionSecret;目录没给、读不了、没有条目、没有字段、名字非法一律 throw' {
    $envName = (Get-RouteToolContract).BootCatalogEnv
    $saved = [Environment]::GetEnvironmentVariable($envName, 'Process')
    $customRoot = Join-Path ([IO.Path]::GetTempPath()) ('route-tool-catalog-custom-' + [guid]::NewGuid().ToString('N'))
    $null = New-Item -ItemType Directory -Path $customRoot
    try {
        [Environment]::SetEnvironmentVariable($envName, $script:CatalogFixture, 'Process')
        Assert-Equal -Expected $script:FixtureSchemaSecret -Actual (Get-RouteToolSchemaPermissionSecret -Namespace 'mmorpg-zone-z1') -Because '与 k8s_deploy.ps1 同一份目录、同一个条目、同一个字段'
        Assert-Match -Text (Get-ThrownMessage { Get-RouteToolSchemaPermissionSecret -Namespace 'mmorpg-zone-z2' }) -Pattern 'has no entry mmorpg-zone-z2/data-service' -Because '本 namespace 没有条目就拒绝,不借别区的身份'
        foreach ($case in @(
                @{ Why = '条目没有 schemaPermissionSecret'; Json = '{"mmorpg-zone-z1/data-service":{"schemaConfigSecret":"fixture-schema-config"}}'; Pattern = 'has no schemaPermissionSecret' }
                @{ Why = '条目不是对象'; Json = '{"mmorpg-zone-z1/data-service":"fixture-schema-permission"}'; Pattern = 'has no schemaPermissionSecret' }
                @{ Why = '名字不是合法的 Secret 名'; Json = '{"mmorpg-zone-z1/data-service":{"schemaPermissionSecret":"Bad_Name"}}'; Pattern = 'is not a valid Secret name' }
                @{ Why = '名字为空'; Json = '{"mmorpg-zone-z1/data-service":{"schemaPermissionSecret":""}}'; Pattern = 'is not a valid Secret name' }
            )) {
            $path = Join-Path $customRoot ([guid]::NewGuid().ToString('N') + '.json')
            [IO.File]::WriteAllText($path, $case.Json, [Text.UTF8Encoding]::new($false))
            [Environment]::SetEnvironmentVariable($envName, $path, 'Process')
            Assert-Match -Text (Get-ThrownMessage { Get-RouteToolSchemaPermissionSecret -Namespace 'mmorpg-zone-z1' }) -Pattern $case.Pattern -Because $case.Why
        }
        [Environment]::SetEnvironmentVariable($envName, (Join-Path $customRoot 'missing.json'), 'Process')
        Assert-True -Condition ((Get-ThrownMessage { Get-RouteToolSchemaPermissionSecret -Namespace 'mmorpg-zone-z1' }) -ne '') -Because '目录文件读不了就 throw'
        [Environment]::SetEnvironmentVariable($envName, $null, 'Process')
        Assert-Match -Text (Get-ThrownMessage { Get-RouteToolSchemaPermissionSecret -Namespace 'mmorpg-zone-z1' }) -Pattern ([regex]::Escape($envName) + ' is not set') -Because '没给目录就拒绝,不猜 Secret 名'
    }
    finally {
        [Environment]::SetEnvironmentVariable($envName, $saved, 'Process')
        Remove-Item -LiteralPath $customRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case 'Assert-RouteToolSchemaSecretKeys:只读键名(go-template,不取值);两个键都在放行;没有这个 Secret、缺任一键、kubectl 失败一律 throw 并点名' {
    $script:SecretKeysCalls = [System.Collections.Generic.List[string]]::new()
    $script:SecretKeysReply = ''
    # 调用方作用域里的同名函数就是替身(Assert-RouteToolSchemaSecretKeys 按动态作用域找它)。
    function Invoke-RouteToolKubectlChecked {
        param([string[]]$Arguments, [string]$What)
        $script:SecretKeysCalls.Add($Arguments -join ' ')
        if ($script:SecretKeysReply -ceq 'THROW') { throw "$What failed: forbidden" }
        return $script:SecretKeysReply
    }
    $script:SecretKeysReply = "found`ndsn`nprincipal`n"
    Assert-Equal -Expected '' -Actual (Get-ThrownMessage { Assert-RouteToolSchemaSecretKeys -Namespace 'mmorpg-zone-z1' -SecretName 'fixture-schema-permission' }) -Because '两个键都在就放行'
    $call = $script:SecretKeysCalls[0]
    Assert-Match -Text $call -Pattern '^get secret fixture-schema-permission -n mmorpg-zone-z1 --ignore-not-found -o go-template=' -Because '查本 namespace 的这一份 Secret,不存在时不报 kubectl 错而是空输出'
    Assert-Match -Text $call -Pattern '\{\{\$key\}\}' -Because '模板只输出键名'
    Assert-NotMatch -Text $call -Pattern '\{\{\$value\}\}|-o json|-o yaml|jsonpath' -Because '值不出 kubectl:不取 json / yaml,也不打印值'
    $script:SecretKeysReply = "found`r`nprincipal`r`ndsn`r`nextra`r`n"
    Assert-Equal -Expected '' -Actual (Get-ThrownMessage { Assert-RouteToolSchemaSecretKeys -Namespace 'mmorpg-zone-z1' -SecretName 'fixture-schema-permission' }) -Because 'CRLF、键的先后、多余的键都不影响'
    foreach ($case in @(
            @{ Why = '没有这个 Secret(--ignore-not-found 下是空输出)'; Reply = ''; Pattern = 'does not exist in namespace mmorpg-zone-z1' }
            @{ Why = 'Secret 一个键都没有'; Reply = "found`n"; Pattern = 'lacks the key\(s\) dsn, principal' }
            @{ Why = '缺 dsn(以前只有 principal 的 data-service 条目)'; Reply = "found`nprincipal`n"; Pattern = 'lacks the key\(s\) dsn:' }
            @{ Why = '缺 principal'; Reply = "found`ndsn`n"; Pattern = 'lacks the key\(s\) principal:' }
            @{ Why = '键名大小写不同不算'; Reply = "found`nDSN`nprincipal`n"; Pattern = 'lacks the key\(s\) dsn:' }
            @{ Why = 'kubectl 读失败(没有 get secrets 权限等)'; Reply = 'THROW'; Pattern = 'read the key names of Secret fixture-schema-permission in namespace mmorpg-zone-z1 failed' }
        )) {
        $script:SecretKeysReply = $case.Reply
        Assert-Match -Text (Get-ThrownMessage { Assert-RouteToolSchemaSecretKeys -Namespace 'mmorpg-zone-z1' -SecretName 'fixture-schema-permission' }) -Pattern $case.Pattern -Because $case.Why
    }
}

Test-Case 'Job 模板的 sh 包装:标记行与 Get-RouteToolContract 的格式一致、带运行号;stdout 先进 emptyDir 再打印;以 route-tool 的退出码退出' {
    $c = Get-RouteToolContract
    $template = Read-RepoText $c.JobTemplate
    $begin = $c.StdoutBeginFormat -f '${ROUTE_TOOL_RUN_ID}'
    $end = $c.StdoutEndFormat -f '${ROUTE_TOOL_RUN_ID}'
    Assert-Match -Text $template -Pattern ([regex]::Escape("printf '%s\n' `"$begin`"")) -Because 'BEGIN 行由 printf 打印,后面紧跟换行'
    Assert-Match -Text $template -Pattern ([regex]::Escape("printf '\n%s\n' `"$end`"")) -Because 'END 行前面固定一个换行(Split-RouteToolLog 按它还原 stdout 末尾有没有换行)'
    Assert-Match -Text $template -Pattern '(?m)^\s+/app/service "\$@" >"\$out"$' -Because 'stdout 先写进文件;stderr 直接进容器日志'
    Assert-Match -Text $template -Pattern '(?m)^\s+out=/tmp/route-tool/stdout$' -Because 'stdout 文件在 emptyDir 里'
    Assert-Match -Text $template -Pattern '(?m)^\s+mountPath: /tmp/route-tool$' -Because 'emptyDir 挂在 /tmp/route-tool'
    Assert-Match -Text $template -Pattern '(?m)^\s+exit "\$rc"$' -Because '容器以 route-tool 自己的退出码退出(本脚本原样返回 0 / 2)'
    Assert-Match -Text $template -Pattern '(?m)^\s+- name: ROUTE_TOOL_RUN_ID$' -Because '运行号经环境变量交给包装'
}

Test-Case 'Split-RouteToolLog:统计行末尾有无换行都原样还原;stdout 为空;标记缺失时整段算 stderr;别的运行号的标记不认' {
    $run = '20261019-120000-00ab'
    $c = Get-RouteToolContract
    $b = $c.StdoutBeginFormat -f $run
    $e = $c.StdoutEndFormat -f $run
    $cases = @(
        @{ Why = '统计行带换行'; Log = "NOTE x`nTarget host=mysql db=g`n$b`nroute_tidb_prepare zones=2`n`n$e`n"; Out = "route_tidb_prepare zones=2`n"; Err = "NOTE x`nTarget host=mysql db=g`n"; Found = $true }
        @{ Why = '统计行不带换行'; Log = "e1`n$b`nroute_tidb_prepare zones=2`n$e`n"; Out = 'route_tidb_prepare zones=2'; Err = "e1`n"; Found = $true }
        @{ Why = 'stdout 为空'; Log = "e1`ne2`n$b`n`n$e`n"; Out = ''; Err = "e1`ne2`n"; Found = $true }
        @{ Why = 'CRLF'; Log = "e1`r`n$b`r`nline`r`n`r`n$e`r`n"; Out = "line`n"; Err = "e1`n"; Found = $true }
        @{ Why = '进程被杀,没有标记'; Log = "e1`ne2`n"; Out = ''; Err = "e1`ne2`n"; Found = $false }
        @{ Why = '只有 BEGIN 没有 END'; Log = "e1`n$b`npartial"; Out = ''; Err = "e1`n$b`npartial"; Found = $false }
        @{ Why = '别的运行号的标记'; Log = "e1`n$($c.StdoutBeginFormat -f '20261019-000000-0000')`nx`n`n$($c.StdoutEndFormat -f '20261019-000000-0000')`n"; Out = ''; Found = $false }
    )
    foreach ($case in $cases) {
        $split = Split-RouteToolLog -Text $case.Log -RunId $run
        Assert-Equal -Expected $case.Found -Actual $split.MarkersFound -Because "$($case.Why):MarkersFound"
        Assert-Equal -Expected $case.Out -Actual $split.Stdout -Because "$($case.Why):stdout"
        if ($case.ContainsKey('Err')) { Assert-Equal -Expected $case.Err -Actual $split.Stderr -Because "$($case.Why):stderr" }
    }
}

Test-Case 'Resolve-RouteToolExitCode:0 / 2 原样返回;取不到退出码、OOMKilled 137、127、route-tool 没有的 1 / 3 一律 2' {
    foreach ($pair in @(@(0, 0, 'clean'), @(2, 2, 'failed'))) {
        $r = Resolve-RouteToolExitCode -ContainerExitCode $pair[0]
        Assert-Equal -Expected "$($pair[1])/$($pair[2])" -Actual "$($r.ExitCode)/$($r.Verdict)" -Because "容器退出码 $($pair[0]) 原样返回"
    }
    foreach ($code in @(137, 127, 143, -1, 4, 1, 3)) {
        $r = Resolve-RouteToolExitCode -ContainerExitCode $code
        Assert-Equal -Expected 2 -Actual $r.ExitCode -Because "容器退出码 $code 不是 route-tool 的 0 / 2,按失败(2)报"
        Assert-Match -Text $r.Verdict -Pattern "unexpected-exit-code-$code" -Because '判定里点名原始退出码'
    }
    $none = Resolve-RouteToolExitCode -ContainerExitCode $null
    Assert-Equal -Expected '2/no-exit-code' -Actual "$($none.ExitCode)/$($none.Verdict)" -Because '取不到退出码(Pod 没起来、被 deadline 删掉)按失败报,不猜'
}

Test-Case 'Get-RouteToolJobPhase:Complete / SuccessCriteriaMet → complete;Failed / FailureTarget → failed;其余 running' {
    foreach ($case in @(
            @{ Types = @(); Phase = 'running' }
            @{ Types = @('Complete'); Phase = 'complete' }
            @{ Types = @('SuccessCriteriaMet'); Phase = 'complete' }
            @{ Types = @('Failed'); Phase = 'failed' }
            @{ Types = @('FailureTarget'); Phase = 'failed' }
            @{ Types = @('Suspended'); Phase = 'running' }
        )) {
        $job = [pscustomobject]@{ status = [pscustomobject]@{ conditions = @($case.Types | ForEach-Object { [pscustomobject]@{ type = $_; status = 'True' } }) } }
        Assert-Equal -Expected $case.Phase -Actual (Get-RouteToolJobPhase -Job $job) -Because "conditions=$($case.Types -join ',')"
    }
    $falseCondition = [pscustomobject]@{ status = [pscustomobject]@{ conditions = @([pscustomobject]@{ type = 'Complete'; status = 'False' }) } }
    Assert-Equal -Expected 'running' -Actual (Get-RouteToolJobPhase -Job $falseCondition) -Because 'status=False 的条件不算'
}

# ─── 子进程:-DryRun 与非法参数都不调用 kubectl ───

# 一个一被调用就往 calls.txt 记一行、以 99 退出的假 kubectl。PATH 最前面放它所在目录,子进程里的 Get-Command kubectl 会先找到它。
function New-FakeKubectlDir {
    $dir = Join-Path ([IO.Path]::GetTempPath()) ("route-tool-test-" + [guid]::NewGuid().ToString('N'))
    $null = New-Item -ItemType Directory -Path $dir
    if ($IsWindows) {
        [IO.File]::WriteAllText((Join-Path $dir 'kubectl.cmd'), "@echo off`r`necho FAKE_KUBECTL_CALLED %*>>`"%~dp0calls.txt`"`r`nexit /b 99`r`n")
    }
    else {
        $path = Join-Path $dir 'kubectl'
        [IO.File]::WriteAllText($path, "#!/bin/sh`necho `"FAKE_KUBECTL_CALLED `$*`" >> `"`$(dirname `"`$0`")/calls.txt`"`nexit 99`n")
        & chmod +x $path
    }
    return $dir
}

Test-Case '子进程 -DryRun:退出码 0,打印 BEGIN / END MANIFEST 之间的 Job,一次都不调用 kubectl,不建报告目录;没给 -Image 时清单写说明文字并提示;没给 SQL boot 目录时以 2 退出、什么都不建' {
    $fake = New-FakeKubectlDir
    try {
        $report = Join-Path $fake 'report-should-not-exist'
        $fakeEnv = @{ PATH = "$fake$([IO.Path]::PathSeparator)$env:PATH"; MMORPG_SQL_K8S_BOOT_CATALOG = $script:CatalogFixture }
        $withImage = Invoke-ToolScript -ScriptName 'k8s_route_tool.ps1' -Env $fakeEnv -Arguments @(
            '-ZoneName', 'z1', '-RouteToolArgs', 'tidb-prepare', '-Image', 'ghcr.io/luyuancpp/mmorpg-data-service:0123456789ab', '-DryRun', '-ReportDir', $report, '-KubeContext', 'contract-bogus')
        Assert-Equal -Expected 0 -Actual $withImage.ExitCode -Because "DryRun 应当成功。输出: $($withImage.Output)"
        $blocks = @(Get-ManifestBlocks -Output $withImage.Output)
        Assert-Equal -Expected 1 -Actual $blocks.Count -Because 'DryRun 打印恰好一份清单(与 k8s_deploy.ps1 同一对标记)'
        Assert-Match -Text $blocks[0] -Pattern '(?m)^kind: Job\s*$' -Because '打印的是 Job'
        Assert-Match -Text $blocks[0] -Pattern 'mmorpg-data-service:0123456789ab' -Because '给了 -Image 就用它'
        $renderedArgs = Get-ManifestArgs -Manifest ($blocks[0] -replace "`r`n", "`n")
        Assert-Equal -Expected '-f|/app/etc/data_service.yaml|-route-tool|tidb-prepare' -Actual ($renderedArgs -join '|') -Because 'args 原样'
        Assert-Match -Text $withImage.Output -Pattern 'namespace=mmorpg-zone-z1 ' -Because 'namespace = <NamespacePrefix>-<ZoneName>'
        # 连库身份只按名字引用 SQL boot 目录登记的 schema 身份 Secret;DryRun 不读 Secret 的内容,输出里不会有口令值(dev 回落口令以 Mmorpg# 开头)。
        Assert-NotMatch -Text $withImage.Output -Pattern 'Mmorpg#' -Because 'DryRun 不读 ConfigMap 与 Secret,输出里不会有口令值'
        $block = $blocks[0] -replace "`r`n", "`n"
        foreach ($pair in @(@('MMORPG_SQL_SCHEMA_DSN', 'dsn'), @('MMORPG_SQL_SCHEMA_PRINCIPAL', 'principal'))) {
            Assert-Match -Text $block -Pattern ('(?m)^[ ]+- name: ' + $pair[0] + '\n[ ]+valueFrom:\n[ ]+secretKeyRef: \{name: ' + [regex]::Escape($script:FixtureSchemaSecret) + ', key: ' + $pair[1] + ', optional: false\}$') -Because "$($pair[0]) 引用目录里 mmorpg-zone-z1/data-service 的 schemaPermissionSecret"
        }
        Assert-NotMatch -Text $block -Pattern 'MMORPG_MYSQL_PASSWORD|mysql-auth' -Because '不再注入共享数据库口令'
        Assert-Match -Text $withImage.Output -Pattern ('schema_secret=' + [regex]::Escape($script:FixtureSchemaSecret)) -Because 'DryRun 的摘要行点名用的是哪份 schema 身份 Secret'
        Assert-Match -Text $withImage.Output -Pattern ('a real run first checks that Secret ' + [regex]::Escape($script:FixtureSchemaSecret) + ' in mmorpg-zone-z1 has the keys dsn and principal') -Because 'DryRun 不连集群,但说明真跑之前会核这份 Secret 的键'

        $noImage = Invoke-ToolScript -ScriptName 'k8s_route_tool.ps1' -Env $fakeEnv -Arguments @('-ZoneName', 'z1', '-RouteToolArgs', 'tidb-prepare', '-DryRun', '-ReportDir', $report)
        Assert-Equal -Expected 0 -Actual $noImage.ExitCode -Because "没给 -Image 的 DryRun 也应当成功。输出: $($noImage.Output)"
        Assert-Match -Text $noImage.Output -Pattern 'resolved at run time from statefulset/data-service in mmorpg-zone-z1' -Because '清单里的镜像写成说明文字'
        Assert-Match -Text $noImage.Output -Pattern '-Image not given' -Because '提示真跑时从 statefulset/data-service 读镜像'

        # 没给 SQL boot 目录:取不到 schema 身份就不渲染、不调 kubectl,以 2 退出(不换别的身份去连库)。
        $noCatalogEnv = @{ PATH = $fakeEnv.PATH; MMORPG_SQL_K8S_BOOT_CATALOG = '' }
        $noCatalog = Invoke-ToolScript -ScriptName 'k8s_route_tool.ps1' -Env $noCatalogEnv -Arguments @('-ZoneName', 'z1', '-RouteToolArgs', 'tidb-prepare', '-DryRun', '-ReportDir', $report)
        Assert-Equal -Expected 2 -Actual $noCatalog.ExitCode -Because "没给 SQL boot 目录以 2 退出。输出: $($noCatalog.Output)"
        Assert-Match -Text $noCatalog.Output -Pattern 'cannot take the schema identity Secret[\s\S]*MMORPG_SQL_K8S_BOOT_CATALOG is not set' -Because '点名缺的是 SQL boot 目录'
        Assert-Equal -Expected 0 -Actual @(Get-ManifestBlocks -Output $noCatalog.Output).Count -Because '取不到身份就不打印清单'

        Assert-True -Condition (-not (Test-Path -LiteralPath (Join-Path $fake 'calls.txt'))) -Because "DryRun 不得调用 kubectl(假 kubectl 记了:$(if (Test-Path -LiteralPath (Join-Path $fake 'calls.txt')) { Get-Content -LiteralPath (Join-Path $fake 'calls.txt') -Raw }))"
        Assert-True -Condition (-not (Test-Path -LiteralPath $report)) -Because 'DryRun 不建报告目录'
    }
    finally {
        Remove-Item -LiteralPath $fake -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case '子进程非法参数:退出码 2、点名原因,在任何 kubectl 之前(pwsh -File 下整条命令行 / 逗号列表塞成一个字符串、未知子命令、运维机子命令)' {
    # 入口参数(-f / -migrate …)的拒绝只在纯函数用例里测:pwsh -File 会把 '-migrate' 当成本脚本的参数名去绑定,到不了校验。
    $fake = New-FakeKubectlDir
    try {
        $fakeEnv = @{ PATH = "$fake$([IO.Path]::PathSeparator)$env:PATH" }
        foreach ($case in @(
                @{ Args = @('-ZoneName', 'z1', '-RouteToolArgs', 'tidb-prepare -zones=1'); Pattern = 'the whole command line seems to have been passed as one string' }
                @{ Args = @('-ZoneName', 'z1', '-RouteToolArgs', 'tidb-prepare,-zones=1'); Pattern = 'the whole command line seems to have been passed as one string' }
                @{ Args = @('-ZoneName', 'z1', '-RouteToolArgs', 'drop-everything'); Pattern = "'drop-everything' is not a known subcommand" }
                @{ Args = @('-ZoneName', 'z1', '-RouteToolArgs', 'freeze'); Pattern = "'freeze' does not run as a K8s Job" }
                @{ Args = @('-ZoneName', 'z1', '-RouteToolArgs', 'unfreeze'); Pattern = "'unfreeze' does not run as a K8s Job" }
            )) {
            $run = Invoke-ToolScript -ScriptName 'k8s_route_tool.ps1' -Env $fakeEnv -Arguments $case.Args
            Assert-Equal -Expected 2 -Actual $run.ExitCode -Because "非法参数 '$($case.Args -join ' ')' 以 2 退出。输出: $($run.Output)"
            Assert-Match -Text $run.Output -Pattern $case.Pattern -Because "输出点名原因('$($case.Args -join ' ')')"
        }
        Assert-True -Condition (-not (Test-Path -LiteralPath (Join-Path $fake 'calls.txt'))) -Because '参数校验在任何 kubectl 之前'
    }
    finally {
        Remove-Item -LiteralPath $fake -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case '脚本入口:函数之外只有参数、$ErrorActionPreference、两个路径变量、两个 dot-source 与入口两条;入口以 Invoke-RouteTool 的返回值作退出码,未预料的异常兜成 2' {
    $statements = @($script:RouteToolAst.EndBlock.Statements | Where-Object { $_ -isnot [Management.Automation.Language.FunctionDefinitionAst] })
    $texts = @($statements | ForEach-Object { $_.Extent.Text })
    Assert-Equal -Expected 7 -Actual $statements.Count -Because "函数之外只有 7 条语句(主流程不得漏在入口里,测不到):$($texts -join ' || ')"
    Assert-Match -Text $texts[3] -Pattern 'release_common\.ps1' -Because '第一个 dot-source 是 release_common.ps1'
    Assert-Match -Text $texts[4] -Pattern 'maintenance_drain\.ps1' -Because '第二个 dot-source 是 maintenance_drain.ps1(Read-MaintenanceJson 读 SQL boot 目录;它在 dot-source 时只定义函数)'
    Assert-Match -Text $texts[5] -Pattern '^try\s*\{\s*\$exitCode = Invoke-RouteTool\s*\}\s*catch\s*\{' -Because '入口调用 Invoke-RouteTool,外面包一层 try(review B3-7 / OPS-5)'
    Assert-Match -Text $texts[5] -Pattern '\$exitCode = \(Get-RouteToolContract\)\.ExitFailed' -Because '未预料的异常按本脚本自己的失败(2)退出:pwsh -File 下未捕获异常是 1,与「完成但需要人工处理」撞号'
    Assert-Equal -Expected 'exit ([int]$exitCode)' -Actual $texts[6] -Because '以主流程返回值作退出码(0 / 2 原样)'
}

# ─── 退出码兜底(review B3-7 / OPS-5):本脚本自己的失败一律 2,Job 之后的落盘失败不盖掉容器退出码 ───

# 在本进程里调 Invoke-RouteTool:它按动态作用域读脚本参数,这里在调用方作用域给全;调用方作用域里定义的同名函数就是替身。
# 返回 { Codes(返回值,应恰好一个);Text(Write-Host 与 Write-Warning 合并)}。
function Invoke-RouteToolInProcess {
    param([Parameter(Mandatory = $true)][hashtable]$Variables)
    foreach ($name in $Variables.Keys) { Set-Variable -Name $name -Value $Variables[$name] }
    $items = @(Invoke-RouteTool 3>&1 6>&1)
    $isStream = { param($item) $item -is [Management.Automation.InformationRecord] -or $item -is [Management.Automation.WarningRecord] }
    $codes = @($items | Where-Object { -not (& $isStream $_) } | ForEach-Object { [string]$_ })
    $text = (@($items | Where-Object { & $isStream $_ } | ForEach-Object { [string]$_ })) -join "`n"
    return [pscustomobject]@{ Codes = ($codes -join ','); Text = $text }
}

Test-Case 'Invoke-RouteTool:Job 模板读不到时返回 2 并点名原因,不 throw 到入口、不调用 kubectl、不建报告目录(DryRun 与真跑同口径)' {
    $missingRoot = Join-Path ([IO.Path]::GetTempPath()) ('route-tool-no-template-' + [guid]::NewGuid().ToString('N'))
    $kubectlCalls = [System.Collections.Generic.List[string]]::new()
    function Invoke-RouteToolKubectlChecked { param([string[]]$Arguments, [string]$What) $kubectlCalls.Add($Arguments -join ' '); return '' }
    function Invoke-RouteToolKubectl { param([string[]]$Arguments, [int]$TimeoutSeconds) $kubectlCalls.Add($Arguments -join ' '); return [pscustomobject]@{ TimedOut = $false; ExitCode = 0; Output = ''; ErrorOutput = '' } }
    foreach ($dry in @($true, $false)) {
        $r = Invoke-RouteToolInProcess -Variables @{ RepoRoot = $missingRoot; RouteToolArgs = @('tidb-prepare'); ZoneName = 'z1'; NamespacePrefix = 'mmorpg-zone'; Image = ''
            TimeoutSeconds = 2400; ReportDir = ''; DryRun = $dry; KubeContext = ''; KubeConfig = '' }
        Assert-Equal -Expected '2' -Actual $r.Codes -Because "DryRun=${dry}:模板读不到是本脚本自己的失败,返回 2(以前 throw 出去,pwsh -File 下是 1)。输出: $($r.Text)"
        Assert-Match -Text $r.Text -Pattern 'cannot read the Job template, nothing was created' -Because "DryRun=${dry}:点名原因,并说明什么都没建"
    }
    Assert-Equal -Expected 0 -Actual $kubectlCalls.Count -Because '模板读不到时在任何 kubectl 之前返回'
    Assert-True -Condition (-not (Test-Path -LiteralPath $missingRoot)) -Because '不建报告目录'
}

Test-Case 'Invoke-RouteTool:Job 跑完、容器退出 0 之后 stdout.txt / stderr.txt / summary.txt 都写不了:只告警,仍返回 0,done 一行照常打出;真跑的清单引用 SQL boot 目录登记的 schema 身份 Secret' {
    $c = Get-RouteToolContract
    $runId = '20261022-120000-00ab'
    # Get-Command kubectl -CommandType Application 要找得到一个 kubectl;真正的 kubectl 调用全部经下面的替身函数,假 kubectl 一次都不该被调。
    $fake = New-FakeKubectlDir
    $report = Join-Path $fake 'report'
    # 三个报告文件的位置先建成同名目录:WriteAllText 在 Windows / Linux 上都必然失败(确定、可重复,不靠磁盘满)。
    foreach ($name in @('stdout.txt', 'stderr.txt', 'summary.txt')) { $null = New-Item -ItemType Directory -Force -Path (Join-Path $report $name) }
    $kubectlCalls = [System.Collections.Generic.List[string]]::new()
    function New-RouteToolRunId { param($Now, $Random) return '20261022-120000-00ab' }
    # 前置核对读 schema 身份 Secret 的键名:回两个键都在;其余调用(namespace、apply)回空。
    function Invoke-RouteToolKubectlChecked {
        param([string[]]$Arguments, [string]$What)
        $kubectlCalls.Add($Arguments -join ' ')
        if ($Arguments[0] -eq 'get' -and $Arguments[1] -eq 'secret') { return "found`ndsn`nprincipal`n" }
        return ''
    }
    function Get-ActiveRouteToolJobs { return @() }
    function Get-RouteToolJobState { param($Namespace, $JobName) return [pscustomobject]@{ Phase = 'complete'; Reason = ''; Uid = 'uid-1' } }
    function Get-RouteToolPodResult { param($Namespace, $JobName, $JobUid) return [pscustomobject]@{ PodName = 'route-tool-pod'; ExitCode = 0; Reason = 'Completed' } }
    function Invoke-RouteToolKubectl {
        param([string[]]$Arguments, [int]$TimeoutSeconds)
        $kubectlCalls.Add($Arguments -join ' ')
        $log = "prepare note`n" + ($c.StdoutBeginFormat -f $runId) + "`nroute_tidb_prepare zones=2`n`n" + ($c.StdoutEndFormat -f $runId) + "`n"
        return [pscustomobject]@{ TimedOut = $false; ExitCode = 0; Output = $log; ErrorOutput = '' }
    }
    $savedPath = $env:PATH
    $catalogEnv = $c.BootCatalogEnv
    $savedCatalog = [Environment]::GetEnvironmentVariable($catalogEnv, 'Process')
    try {
        $env:PATH = "$fake$([IO.Path]::PathSeparator)$env:PATH"
        [Environment]::SetEnvironmentVariable($catalogEnv, $script:CatalogFixture, 'Process')
        $r = Invoke-RouteToolInProcess -Variables @{ RepoRoot = (Get-RepoRoot); RouteToolArgs = @('tidb-prepare'); ZoneName = 'z1'; NamespacePrefix = 'mmorpg-zone'
            Image = 'ghcr.io/luyuancpp/mmorpg-data-service:0123456789ab'; TimeoutSeconds = 2400; ReportDir = $report; DryRun = $false; KubeContext = ''; KubeConfig = '' }
        Assert-Equal -Expected '0' -Actual $r.Codes -Because "容器退出码 0 必须原样返回,报告写不了也不能盖成 2。输出: $($r.Text)"
        Assert-Match -Text $r.Text -Pattern 'could not write [^\n]*stdout\.txt' -Because 'stdout.txt 写不了要告警'
        Assert-Match -Text $r.Text -Pattern 'could not write [^\n]*stderr\.txt' -Because 'stderr.txt 写不了要告警'
        Assert-Match -Text $r.Text -Pattern 'could not write [^\n]*summary\.txt' -Because 'summary.txt 写不了要告警'
        Assert-Match -Text $r.Text -Pattern 'done: job_phase=complete container_exit=0 verdict=clean exit=0 ' -Because 'done 一行照常打出,运维在控制台看得到结局'
        Assert-Match -Text $r.Text -Pattern 'route_tidb_prepare zones=2' -Because '统计行照常打到控制台'
        Assert-True -Condition (Test-Path -LiteralPath (Join-Path $report 'manifest.yaml') -PathType Leaf) -Because 'apply 之前写的清单照常落盘(apply 读的就是它)'
        $applied = [IO.File]::ReadAllText((Join-Path $report 'manifest.yaml')) -replace "`r`n", "`n"
        Assert-Match -Text $applied -Pattern ('secretKeyRef: \{name: ' + [regex]::Escape($script:FixtureSchemaSecret) + ', key: dsn, optional: false\}') -Because '真跑的清单引用 SQL boot 目录登记的 schema 身份 Secret'
        Assert-NotMatch -Text $applied -Pattern 'MMORPG_MYSQL_PASSWORD|mysql-auth' -Because '真跑的清单也不注入共享数据库口令'
        Assert-Equal -Expected 1 -Actual @($kubectlCalls | Where-Object { $_ -like 'apply -n mmorpg-zone-z1 -f *' }).Count -Because '夹具前提:走到了 apply'
        $secretCheck = @($kubectlCalls).IndexOf((@($kubectlCalls | Where-Object { $_ -like "get secret $($script:FixtureSchemaSecret) -n mmorpg-zone-z1 *" }) | Select-Object -First 1))
        $apply = @($kubectlCalls).IndexOf((@($kubectlCalls | Where-Object { $_ -like 'apply -n mmorpg-zone-z1 -f *' }) | Select-Object -First 1))
        Assert-True -Condition ($secretCheck -ge 0 -and $secretCheck -lt $apply) -Because "apply 之前先核 schema 身份 Secret 的键名。调用序列:$($kubectlCalls -join ' | ')"
        Assert-True -Condition (-not (Test-Path -LiteralPath (Join-Path $fake 'calls.txt'))) -Because '夹具前提:kubectl 调用全部经替身函数,假 kubectl 没被直接调用'
    }
    finally {
        $env:PATH = $savedPath
        [Environment]::SetEnvironmentVariable($catalogEnv, $savedCatalog, 'Process')
        Remove-Item -LiteralPath $fake -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case 'Invoke-RouteTool:schema 身份 Secret 缺 dsn 时在 apply 之前返回 2,点名缺的键,不建报告目录、不建 Job' {
    $fake = New-FakeKubectlDir
    $report = Join-Path $fake 'report-should-not-exist'
    $kubectlCalls = [System.Collections.Generic.List[string]]::new()
    function Invoke-RouteToolKubectlChecked {
        param([string[]]$Arguments, [string]$What)
        $kubectlCalls.Add($Arguments -join ' ')
        # data-service 条目的 Secret 以前只给 migrate Job 用,只有 principal:第 8 批起 route-tool 还要 dsn。
        if ($Arguments[0] -eq 'get' -and $Arguments[1] -eq 'secret') { return "found`nprincipal`n" }
        return ''
    }
    function Get-ActiveRouteToolJobs { $kubectlCalls.Add('get jobs --all-namespaces'); return @() }
    function Invoke-RouteToolKubectl { param([string[]]$Arguments, [int]$TimeoutSeconds) $kubectlCalls.Add($Arguments -join ' '); return [pscustomobject]@{ TimedOut = $false; ExitCode = 0; Output = ''; ErrorOutput = '' } }
    $savedPath = $env:PATH
    $catalogEnv = (Get-RouteToolContract).BootCatalogEnv
    $savedCatalog = [Environment]::GetEnvironmentVariable($catalogEnv, 'Process')
    try {
        $env:PATH = "$fake$([IO.Path]::PathSeparator)$env:PATH"
        [Environment]::SetEnvironmentVariable($catalogEnv, $script:CatalogFixture, 'Process')
        $r = Invoke-RouteToolInProcess -Variables @{ RepoRoot = (Get-RepoRoot); RouteToolArgs = @('tidb-prepare'); ZoneName = 'z1'; NamespacePrefix = 'mmorpg-zone'
            Image = 'ghcr.io/luyuancpp/mmorpg-data-service:0123456789ab'; TimeoutSeconds = 2400; ReportDir = $report; DryRun = $false; KubeContext = ''; KubeConfig = '' }
        Assert-Equal -Expected '2' -Actual $r.Codes -Because "Secret 缺键是本脚本的前置失败,返回 2。输出: $($r.Text)"
        Assert-Match -Text $r.Text -Pattern 'preflight failed, nothing was created: Secret fixture-schema-permission in namespace mmorpg-zone-z1 lacks the key\(s\) dsn' -Because '点名哪份 Secret、缺哪个键,并说明什么都没建'
        Assert-Equal -Expected 0 -Actual @($kubectlCalls | Where-Object { $_ -like 'apply *' }).Count -Because '不建 Job(缺键的 Job 会卡在 CreateContainerConfigError 直到 deadline)'
        Assert-True -Condition (-not (Test-Path -LiteralPath $report)) -Because '不建报告目录'
        Assert-True -Condition (-not (Test-Path -LiteralPath (Join-Path $fake 'calls.txt'))) -Because '夹具前提:kubectl 调用全部经替身函数'
    }
    finally {
        $env:PATH = $savedPath
        [Environment]::SetEnvironmentVariable($catalogEnv, $savedCatalog, 'Process')
        Remove-Item -LiteralPath $fake -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Remove-Item -LiteralPath $script:CatalogFixtureRoot -Recurse -Force -ErrorAction SilentlyContinue
exit (Complete-TestRun -SuiteName 'k8s_route_tool')
