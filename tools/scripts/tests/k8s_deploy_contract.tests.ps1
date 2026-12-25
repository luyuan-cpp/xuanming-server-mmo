#requires -Version 7
<#
.SYNOPSIS
    k8s_deploy.ps1 的部署生成器契约测试。

.DESCRIPTION
    背景:k8s_deploy.ps1 1600+ 行、零测试,产物又不入库(每次 apply 现生成),
    于是它写死的常数和各服务 etc/*.yaml 之间静默漂移过一堆压测期已知会炸的值:
      - Locker.PlayerLockTTL       生成器 5   vs etc 120(30s 都被证明会丢锁)
      - Database.MaxOpenConn       生成器 10  vs etc 60(10 就是那个瓶颈)
      - Database.User/Passwd       生成器 root/root vs 集群 MYSQL_ROOT_PASSWORD

    所以本套测试的核心判据是**跨文件一致**:生成的 ConfigMap 值必须等于服务
    自己 etc/*.yaml 里的值,而不是"生成器里也有一份差不多的常数"。

    负向用例一律断言**错误文本**,不只断退出码 —— 退出码 1 可能来自任何地方
    (打错参数、脚本语法错),只断退出码的负向测试等于没测。

.EXAMPLE
    pwsh -File tools/scripts/tests/k8s_deploy_contract.tests.ps1
#>

$ErrorActionPreference = "Stop"

. "$PSScriptRoot/lib/test_harness.ps1"
. "$PSScriptRoot/lib/deploy_capture.ps1"

# 拍平后的 manifest 里某个路径本身及其全部子键(序数比较;'Queue' 不会误中 'QueueXxx')。
function Get-FlatSubtreeKeys {
    param(
        [Parameter(Mandatory = $true)]$Flat,
        [Parameter(Mandatory = $true)][string]$Path
    )
    return @($Flat.Scalars.Keys | ForEach-Object { [string]$_ } | Where-Object {
        $_ -ceq $Path -or $_.StartsWith("$Path.", [System.StringComparison]::Ordinal) -or $_.StartsWith("$Path[", [System.StringComparison]::Ordinal)
    })
}

Write-Host ""
Write-Host "=== k8s_deploy.ps1 deployment generator contract tests ==="

# 仅本套DryRun夹具补明确、虚构的外部SQL入口/独立库清单；显式参数与显式Env负例优先。
# 不改生产fallback，也不连接此主机；所有后续临时分支都仍运行正式部署脚本。
function Invoke-DeployDryRun {
    param([Parameter(Mandatory = $true)][string[]]$Arguments, [hashtable]$Env = @{})
    if ($Arguments -notcontains '-DryRun') { throw '部署合同夹具只允许显式-DryRun，禁止连接或写集群。' }
    $fixtureEnv = @{ MMORPG_DB_ALLOWED_DATABASES = $PlayerStoreAllowlistFixture }
    foreach ($key in $Env.Keys) { $fixtureEnv[$key] = $Env[$key] }
    $fixtureArgs = @($Arguments)
    if (-not ($fixtureArgs | Where-Object { $_ -match '^-GlobalAuthorityTiDBHost(?::|$)' })) {
        $fixtureArgs += @('-GlobalAuthorityTiDBHost', 'tidb.invalid:4000')
    }
    # 仅部署渲染夹具：12条entry满足两副本的最小容量（副本数×6）；实际registrar仍必须校验完整正式请求，不能用本夹具注册。
    $fixtureRoot=Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-roster-render-'+[Guid]::NewGuid().ToString('N'))
    $null=[IO.Directory]::CreateDirectory($fixtureRoot)
    try {
        if(-not $fixtureEnv.ContainsKey('MMORPG_SQL_K8S_BOOT_CATALOG')){
            $rosterPath=Join-Path $fixtureRoot 'roster.json'
            $rosterEntry='{"requests":[{"authoritySchema":"fixture_db","protectedSchemas":["fixture_db"]}]}'
            [IO.File]::WriteAllText($rosterPath,('{"format":"SQL_WRITER_BOOT_ROSTER_V2","entries":['+((@($rosterEntry)*12) -join ',')+']}'),[Text.UTF8Encoding]::new($false))
            $rosterSha=(Get-FileHash -LiteralPath $rosterPath -Algorithm SHA256).Hash.ToLowerInvariant()
            # data-service 的名册要恰好覆盖片库、流水库和存档库，部署脚本会核（Assert-DataServiceRosterSchemas）；空 entry 不核，只验容量。
            $dataServiceRosterPath=Join-Path $fixtureRoot 'roster-data-service.json'
            [IO.File]::WriteAllText($dataServiceRosterPath,('{"format":"SQL_WRITER_BOOT_ROSTER_V2","entries":['+((@('{}')*12) -join ',')+']}'),[Text.UTF8Encoding]::new($false))
            $dataServiceRosterSha=(Get-FileHash -LiteralPath $dataServiceRosterPath -Algorithm SHA256).Hash.ToLowerInvariant()
            $zone='contract-test';$prefix='mmorpg-zone';$infra='mmorpg-infra';$zonesPath=Join-Path (Get-RepoRoot) 'deploy/k8s/zones.json'
            for($i=0;$i -lt $fixtureArgs.Count-1;$i++){
                switch($fixtureArgs[$i]){'-ZoneName'{$zone=$fixtureArgs[$i+1]};'-NamespacePrefix'{$prefix=$fixtureArgs[$i+1]};'-InfraNamespace'{$infra=$fixtureArgs[$i+1]};'-ZonesConfigPath'{$zonesPath=$fixtureArgs[$i+1]}}
            }
            # all-up 按 zones 配置部署:每个 zone 的服务都要有写者计划。配置读不了时交给部署脚本自己报错,这里不抢。
            $zoneNames=@($zone)
            try{$zoneNames+=@((Get-Content -LiteralPath $zonesPath -Raw -ErrorAction Stop | ConvertFrom-Json -ErrorAction Stop).zones | ForEach-Object {[string]$_.name})}catch{}
            $catalog=@{}
            foreach($ns in @(@($zoneNames | Sort-Object -Unique | ForEach-Object {$prefix+'-'+$_})+$infra)){
                foreach($svc in @('login','gateway','data-service','db','chat','friend','guild','mail','match','player-inbox','rank','trade','payment','mall')){
                    $catalog[$ns+'/'+$svc]=@{requestSecret='fixture-request';registrarSecret='fixture-registrar';registrarImage=('fixture.invalid/registrar@sha256:'+('a'*64));physicalAuthoritySha256=('b'*64);runtimeConfigSecret='fixture-runtime';replicas=2;rosterFile=$(if($svc -ceq 'data-service'){$dataServiceRosterPath}else{$rosterPath});rosterSha256=$(if($svc -ceq 'data-service'){$dataServiceRosterSha}else{$rosterSha});schemaConfigSecret='fixture-schema-config';schemaPermissionSecret='fixture-schema-permission'}
                }
            }
            $catalogPath=Join-Path $fixtureRoot 'catalog.json'
            [IO.File]::WriteAllText($catalogPath,($catalog | ConvertTo-Json -Depth 8 -Compress),[Text.UTF8Encoding]::new($false))
            $fixtureEnv.MMORPG_SQL_K8S_BOOT_CATALOG=$catalogPath
        }
        return Invoke-CapturedPwsh -ScriptPath (Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1') -Arguments $fixtureArgs -Env $fixtureEnv
    } finally {
        $full=[IO.Path]::GetFullPath($fixtureRoot);$allowed=[IO.Path]::GetFullPath([IO.Path]::GetTempPath()).TrimEnd('\','/')+[IO.Path]::DirectorySeparatorChar
        if(-not $full.StartsWith($allowed,[StringComparison]::OrdinalIgnoreCase) -or (Split-Path -Leaf $full) -notlike 'mmorpg-roster-render-*'){throw '渲染夹具清理范围非法'}
        Remove-Item -LiteralPath $full -Recurse -Force
    }
}

# 一次 DryRun 供多个用例复用(子进程启动比断言贵得多)
$BaseArgs = @(
    "-Command", "zone-up",
    "-ZoneName", "contract-test",
    "-ZoneId", "101",
    "-DryRun",
    # 正式全球SQL契约的虚构入口；本套只有DryRun，不解析或连接此主机。
    "-GlobalAuthorityTiDBHost", "tidb.invalid:4000",
    "-GoSvcRegistry", "registry.invalid/test",
    "-JavaSvcRegistry", "registry.invalid/test"
)

$devRun = Invoke-DeployDryRun -Arguments $BaseArgs
if ($devRun.ExitCode -ne 0) {
    Write-Host $devRun.Output
    throw "基线 DryRun 自己就失败了(exit=$($devRun.ExitCode)),后续断言无意义"
}
$devOut = $devRun.Output

# ─── 工作负载密钥的断言工具(docs/design/workload-secrets-via-k8s-secret.md;用例在本文件靠后的同名一节与前面改写过的几条里) ───
# 契约表:每把密钥的变量名与 Secret 键。与 k8s_deploy.ps1 的 $script:WorkloadSecretCatalog 逐项一致由那一节的第一条用例核。
$WorkloadSecretSpecs = [ordered]@{
    'gate-token'        = @{ Env = 'MMORPG_GATE_TOKEN_SECRET'; Key = 'secret'; Consumers = @('cpp:gate', 'cpp:battle', 'login', 'scene-manager', 'gateway') }
    'spectate-token'    = @{ Env = 'MMORPG_SPECTATE_TOKEN_SECRET'; Key = 'secret'; Consumers = @('cpp:gate', 'match') }
    'battle-token'      = @{ Env = 'MMORPG_BATTLE_TOKEN_SECRET'; Key = 'secret'; Consumers = @('cpp:battle') }
    'match-ops-caller'  = @{ Env = 'MMORPG_MATCH_OPS_CALLER_SECRET'; Key = 'secret'; Consumers = @('match') }
    # 官方商城四个调用角色的密钥与 devpay 联调密钥(用例在 k8s_mall_payment_deploy_contract.tests.ps1)。
    'commerce-gateway'  = @{ Env = 'MMORPG_COMMERCE_GATEWAY_SECRET'; Key = 'secret'; Consumers = @('mall', 'trade') }
    'commerce-payment'  = @{ Env = 'MMORPG_COMMERCE_PAYMENT_SECRET'; Key = 'secret'; Consumers = @('mall', 'payment') }
    'commerce-delivery' = @{ Env = 'MMORPG_COMMERCE_DELIVERY_SECRET'; Key = 'secret'; Consumers = @('mall', 'trade') }
    'commerce-admin'    = @{ Env = 'MMORPG_COMMERCE_ADMIN_SECRET'; Key = 'secret'; Consumers = @('mall', 'gm-admin') }
    'payment-devpay'    = @{ Env = 'MMORPG_PAYMENT_DEVPAY_SECRET'; Key = 'secret'; Consumers = @('payment') }
    'login-queue-token' = @{ Env = 'MMORPG_LOGIN_QUEUE_TOKEN_SECRET'; Key = 'secret'; Consumers = @('login') }
    'login-wechat-minigame' =@{ Env = 'MMORPG_LOGIN_WECHAT_MINIGAME_APP_SECRET'; Key = 'secret'; Consumers = @('login') }
    'login-douyin-minigame' = @{ Env = 'MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET'; Key = 'secret'; Consumers = @('login') }
    'login-apple-signin'    = @{ Env = 'MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY'; Key = 'private-key'; Consumers = @('login') }
    'login-passport-admin'  = @{ Env = 'MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET'; Key = 'client-secret'; Consumers = @('login') }
    'login-nppa'            = @{ Env = 'MMORPG_LOGIN_NPPA_SECRET_KEY'; Key = 'secret'; Consumers = @('login') }
    # 官方通行证回调入口的共享密钥(可选,docs/design/official-passport-registration.md §3.7;基线用例在本文件末尾)。
    'gateway-passport-webhook' = @{ Env = 'MMORPG_GATEWAY_PASSPORT_WEBHOOK_SECRET'; Key = 'secret'; Consumers = @('gateway') }
    # content-guard 外部平台审核的两把 AppSecret(infra namespace;用例在本文件末尾「content-guard 外部平台审核」一节)。
    'content-guard-wechat'  = @{ Env = 'MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET'; Key = 'secret'; Consumers = @('content-guard') }
    'content-guard-douyin'  = @{ Env = 'MMORPG_CONTENT_GUARD_DOUYIN_APP_SECRET'; Key = 'secret'; Consumers = @('content-guard') }
    # GM 后台与各资源服务管理入口(双人复核批 7,docs/design/admin-identity-and-dual-control.md §11.4;用例在 k8s_gm_admin_deploy_contract.tests.ps1)。
    # 每把只给后台与资源服务本身;全部可空,本文件的基线与 prod 运行都不注入它们。
    'gm-admin-oidc'             = @{ Env = 'MMORPG_GM_OIDC_CLIENT_SECRET'; Key = 'client-secret'; Consumers = @('gm-admin') }
    'trade-manual-resolution'   = @{ Env = 'MMORPG_TRADE_MANUAL_RESOLUTION_SECRET'; Key = 'secret'; Consumers = @('trade', 'gm-admin') }
    'match-manual-resolution'   = @{ Env = 'MMORPG_MATCH_MANUAL_RESOLUTION_SECRET'; Key = 'secret'; Consumers = @('match', 'gm-admin') }
    'data-service-admin-token'  = @{ Env = 'MMORPG_DATA_SERVICE_ADMIN_TOKEN'; Key = 'token'; Consumers = @('data-service', 'gm-admin') }
    'login-admin-token'         = @{ Env = 'MMORPG_LOGIN_ADMIN_TOKEN'; Key = 'token'; Consumers = @('login', 'gm-admin') }
    'gateway-admin-machine-key' = @{ Env = 'MMORPG_GATEWAY_ADMIN_MACHINE_KEY'; Key = 'key'; Consumers = @('gateway') }
}

# C++ 节点角色读的工作负载密钥,按契约表顺序(= 目录表顺序 = Pod 模板上指纹的先后,见 k8s_deploy.ps1 的 New-CppPodAnnotationBlock)。
function Get-CppRoleWorkloadSecretNames {
    param([Parameter(Mandatory = $true)][string]$Role)
    return @($WorkloadSecretSpecs.Keys | Where-Object { $WorkloadSecretSpecs[$_].Consumers -contains "cpp:$Role" })
}

# 这些指纹在注解段里的行,拼进逐行核对注解段的正则(-Indent 是注解键所在的列)。这个角色一把都不读时是空串。
function Get-CppRoleWorkloadSecretHashLines {
    param([Parameter(Mandatory = $true)][string]$Role, [Parameter(Mandatory = $true)][string]$Indent)
    return (@(Get-CppRoleWorkloadSecretNames -Role $Role | ForEach-Object { $Indent + [regex]::Escape("mmorpg.io/$_-hash") + ': "[0-9a-f]{12}"[ ]*\r?\n' }) -join '')
}

# DryRun 输出里名为 -Name 的工作负载(Deployment / StatefulSet / Fleet)那一份文档(manifest 块按 --- 切开)。不是恰好 1 份即 throw。
function Select-WorkloadSecretDoc {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Output,
        [Parameter(Mandatory = $true)][string]$Name,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $namePattern = '(?m)^  name:[ \t]*' + [regex]::Escape($Name) + '[ \t]*$'
    $docs = @(foreach ($block in (Get-ManifestBlocks -Output $Output)) {
            foreach ($doc in (($block -replace "`r`n", "`n") -split '(?m)^---[ \t]*$')) {
                if ($doc -cmatch '(?m)^kind:[ \t]*(Deployment|StatefulSet|Fleet)[ \t]*$' -and $doc -cmatch $namePattern) { $doc }
            }
        })
    if ($docs.Count -ne 1) { throw "${Label}:DryRun 输出里名为 $Name 的工作负载应恰好 1 份,实际 $($docs.Count) 份" }
    return $docs[0]
}

# 工作负载里 -SecretName 对应的变量:恰好一条,secretKeyRef 到本 namespace 同名 Secret 的键,不是 optional,不写明文 value。
# 认四种写法:Add-GoSvcSecretEnv 的块式(不写 optional)、lib 的块式(optional: false)、本脚本 C++ Deployment 的流式(optional: false)、
# 手写清单(迁移 Job)的「valueFrom: 换行 secretKeyRef: {流式}」(optional: false)。
function Assert-WorkloadSecretEnvRef {
    param(
        [Parameter(Mandatory = $true)][string]$Doc,
        [Parameter(Mandatory = $true)][string]$SecretName,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $spec = $WorkloadSecretSpecs[$SecretName]
    $text = $Doc -replace "`r`n", "`n"
    $env = [regex]::Escape($spec.Env); $name = [regex]::Escape($SecretName); $key = [regex]::Escape($spec.Key)
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($text, '(?m)^[ ]*- name: ' + $env + '[ ]*$').Count) -Because "${Label}:$($spec.Env) 只能注入一份"
    $block = '(?m)^[ ]*- name: ' + $env + '[ ]*\n[ ]+valueFrom:[ ]*\n[ ]+secretKeyRef:[ ]*\n[ ]+name: ' + $name + '[ ]*\n[ ]+key: ' + $key + '[ ]*\n(?:[ ]+optional: false[ ]*\n|(?![ ]+optional:))'
    $flow = '(?m)^[ ]*- name: ' + $env + '[ ]*\n[ ]+valueFrom: \{secretKeyRef: \{name: ' + $name + ', key: ' + $key + ', optional: false\}\}[ ]*$'
    $mixed = '(?m)^[ ]*- name: ' + $env + '[ ]*\n[ ]+valueFrom:[ ]*\n[ ]+secretKeyRef: \{name: ' + $name + ', key: ' + $key + ', optional: false\}[ ]*$'
    Assert-True -Condition (($text -cmatch $block) -or ($text -cmatch $flow) -or ($text -cmatch $mixed)) -Because "${Label}:$($spec.Env) 必须 secretKeyRef 到本 namespace 的 Secret $SecretName 的 $($spec.Key) 键,且不是 optional"
}

# 只哈希这把密钥的期望指纹(与 k8s_deploy.ps1 Get-InjectedSecretFingerprint 同一算法:SHA256("<Secret 名>/workload`n<值>") 的前 12 位十六进制)。
function Get-ExpectedWorkloadSecretHash {
    param([Parameter(Mandatory = $true)][string]$SecretName, [Parameter(Mandatory = $true)][string]$Value)
    $sha256 = [System.Security.Cryptography.SHA256]::Create()
    try { $bytes = $sha256.ComputeHash([System.Text.Encoding]::UTF8.GetBytes("$SecretName/workload`n$Value")) } finally { $sha256.Dispose() }
    return ((($bytes | ForEach-Object { $_.ToString('x2') }) -join '').Substring(0, 12))
}

# Pod 模板上 -SecretName 的指纹恰好一条,值加双引号,等于只由这把密钥算出的期望值。
function Assert-WorkloadSecretHash {
    param(
        [Parameter(Mandatory = $true)][string]$Doc,
        [Parameter(Mandatory = $true)][string]$SecretName,
        [Parameter(Mandatory = $true)][string]$Value,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $text = $Doc -replace "`r`n", "`n"
    $found = [regex]::Matches($text, '(?m)^[ ]+' + [regex]::Escape("mmorpg.io/$SecretName-hash") + ': "(?<hash>[0-9a-f]{12})"[ ]*$')
    Assert-Equal -Expected 1 -Actual $found.Count -Because "${Label}:Pod 模板上 mmorpg.io/$SecretName-hash 应恰好 1 条"
    Assert-True -Condition ($found.Count -eq 1 -and $found[0].Groups['hash'].Value -ceq (Get-ExpectedWorkloadSecretHash -SecretName $SecretName -Value $Value)) -Because "${Label}:$SecretName 的指纹只由这把密钥决定(换密钥即滚动)"
}

# 不该读某把密钥的工作负载:不注入、不带指纹。
function Assert-NoWorkloadSecret {
    param(
        [Parameter(Mandatory = $true)][string]$Doc,
        [Parameter(Mandatory = $true)][string]$SecretName,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $text = $Doc -replace "`r`n", "`n"
    Assert-True -Condition ($text -notmatch ('(?m)^[ ]*- name: ' + [regex]::Escape($WorkloadSecretSpecs[$SecretName].Env) + '[ ]*$')) -Because "${Label}:不读 $SecretName,不得注入 $($WorkloadSecretSpecs[$SecretName].Env)"
    Assert-True -Condition (-not $text.Contains("mmorpg.io/$SecretName-hash")) -Because "${Label}:不读 $SecretName,不得带它的指纹"
}

# Agones 渲染路径复用同一次 DryRun(Fleet 与 Deployment 是两套模板,sidecar / 日志保留
# 这类断言必须两边都过 —— 只改一边正是本仓踩过的坑)。
$agonesRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SceneOrchestrator', 'agones', '-SkipGoSvc', '-SkipJavaSvc'))
if ($agonesRun.ExitCode -ne 0) {
    Write-Host $agonesRun.Output
    throw "Agones DryRun 基线自己就失败了(exit=$($agonesRun.ExitCode)),后续断言无意义"
}
$agonesOut = $agonesRun.Output

# ─────────────────────────────────────────────────────────────────
# 0. 采集链路自检
# ─────────────────────────────────────────────────────────────────

Test-Case "自检:子进程输出的中文必须无损带回(否则后面断错误文本的用例全是假红)" {
    # 本套测试的负向用例断的是子进程打出来的中文错误文本。PowerShell 按
    # [Console]::OutputEncoding 解码原生进程输出,而 Windows 控制台默认码页是
    # ibm437/GBK 这类 OEM 码页 —— 中文会在编解码往返里被整体打成 '?',于是 6 条
    # 断中文的用例集体变红,红的却是编码链路而不是被测脚本。这个坑真踩过一次,
    # 排查成本远高于这条自检本身,所以在这里钉一条。
    # 兜底逻辑在 tests/lib/deploy_capture.ps1 的 Invoke-CapturedPwsh。
    #
    # 判据用"输出里还有没有汉字",不锚定具体措辞:生成器往 ConfigMap 里写的
    # 中文注释会随代码改,而"一个汉字都不剩"只可能是编码坏了。
    # 注意本条只能抓住"汉字被打成 '?'"这一类(ibm437 路径);GBK 误解码可能
    # 仍落在汉字区间,那种情况由下面各条断具体错误文本的用例兜住。
    Assert-Match -Text $devOut -Pattern '[一-龥]' -Because "捕获回来的子进程输出里一个汉字都没有 = 采集链路的编码坏了,不是被测脚本的问题"
}

# ─────────────────────────────────────────────────────────────────
# 1. 生成的 ConfigMap 必须与各服务 etc/*.yaml 跨文件一致
# ─────────────────────────────────────────────────────────────────

Test-Case "db ConfigMap 不再写本区库的池参数(A17c:go/db 只连地域存档库,池参数只在 Placement.Store*)" {
    $block = Select-ManifestByName -Output $devOut -Name "go-svc-db-config"
    Assert-True -Condition ($null -ne $block) -Because "DryRun 输出里应当有 go-svc-db-config"
    $flat = ConvertTo-FlatManifest -Block $block
    # go/db 的 DatabaseConfig 已经没有这两个字段(docs/design/player-data-tidb-scaling-plan.md §7.2 A17c),写出来 go-zero 也不读,
    # 只会让看 ConfigMap 的人以为它还生效。
    foreach ($retired in @('data.db.yaml.ServerConfig.Database.MaxOpenConn', 'data.db.yaml.ServerConfig.Database.MaxIdleConn')) {
        Assert-True -Condition (-not $flat.Scalars.Contains($retired)) -Because "$retired 已随本区库退役,ConfigMap 不该再写"
    }
    foreach ($retiredKey in @('ZoneStoreMaxOpenConn', 'ZoneStoreMaxIdleConn', 'NonZoneStoreMaxOpenConn', 'NonZoneStoreMaxIdleConn', 'ExtraStoreConnMaxIdleSeconds')) {
        Assert-NotMatch -Text $block -Pattern ('(?m)^\s+' + $retiredKey + ':') -Because "Placement.$retiredKey 是 A17c 之前的旧键,存档库池只写 Store* 三个键"
    }
}

Test-Case "data-service ConfigMap 的 Kafka 关键值 == go/data_service/etc/data_service.yaml" {
    # 审计 topic 的世代 / 分区数是不可变契约,player_snapshot 消费者的批量 / 并发旋钮与 lag 探针(G2a)决定落库路径:
    # 生成器一旦自带常数,集群跑的就不是仓库里评审过的那份(比如服务 yaml 仍是逐条,ConfigMap 却悄悄开了批量)。
    $block = Select-ManifestByName -Output $devOut -Name "go-svc-data-service-config"
    Assert-True -Condition ($null -ne $block) -Because "DryRun 输出里应当有 go-svc-data-service-config"
    $flat = ConvertTo-FlatManifest -Block $block

    $keys = @(
        'TopicGeneration', 'TransactionLogPartitions', 'SnapshotPartitions', 'RetentionMs',
        'SnapshotBatchMaxRows', 'SnapshotBatchMaxBytes', 'SnapshotFlushIntervalMs', 'SnapshotMaxInflightFlushes', 'LagProbeIntervalMs',
        'TransactionLogMaxInflightFlushes'
    )
    foreach ($k in $keys) {
        $expected = Get-EtcValue -RelativePath 'go/data_service/etc/data_service.yaml' -KeyPath "Kafka.$k"
        $actual = Get-FlatValue -Flat $flat -KeyPath "data.data_service.yaml.Kafka.$k"
        Assert-Equal -Expected $expected -Actual $actual -Because "Kafka.$k 必须与 go/data_service/etc/data_service.yaml 一致(生成器不得自带常数)"
    }
}

Test-Case "ConfigMap 镜像 MySQL 池参数 == 服务 yaml(db Placement、data-service PlayerName / RouteStore、gateway Hikari),login 不写 PasswordAuth" {
    # 背景(G2b,docs/handoff/launch-readiness-20261013/spec_G2b.md §4.1.4):所有 zone 的 go/db、data_service、Java gateway 共用同一台
    # MySQL,连接总账(k8s_deploy.ps1 的 Get-MysqlConnectionLedgerInputs)读的是服务自己的配置。这几组池参数以前不进 ConfigMap,
    # 集群里生效的是「Go 默认值 / jar 内那份恰好等于服务 yaml」:两边一漂移,总账算的就不是集群的账,而且不会有任何报错。
    # db 的存档库池(A17c 起 go/db 只连地域存档库)上限、空闲数,外加池内空闲连接的回收秒数,三个键都镜像。
    # 字段名用 PoolKeys 而不是 Keys:哈希表自带 Keys 属性,同名字段读起来有歧义。
    $mirrors = @(
        @{ ConfigMap = 'go-svc-db-config'; Prefix = 'data.db.yaml.'; Source = 'go/db/etc/db.yaml'
           PoolKeys = @('Placement.StoreMaxOpenConn', 'Placement.StoreMaxIdleConn', 'Placement.StoreConnMaxIdleSeconds') }
        @{ ConfigMap = 'go-svc-data-service-config'; Prefix = 'data.data_service.yaml.'; Source = 'go/data_service/etc/data_service.yaml'
           PoolKeys = @('PlayerName.MaxOpenConn', 'PlayerName.MaxIdleConn', 'RouteStore.MaxOpenConn', 'RouteStore.MaxIdleConn', 'Directory.StoragePools.MaxOpenConn', 'Directory.StoragePools.MaxIdleConn', 'Directory.StoragePools.ConnMaxIdleSeconds') }
        @{ ConfigMap = 'java-svc-gateway-config'; Prefix = 'data.application.yaml.'; Source = 'java/gateway_node/src/main/resources/application.yaml'
           PoolKeys = @('spring.datasource.hikari.maximum-pool-size', 'spring.datasource.hikari.minimum-idle', 'spring.datasource.hikari.connection-timeout') }
    )
    foreach ($mirror in $mirrors) {
        $block = Select-ManifestByName -Output $devOut -Name $mirror.ConfigMap
        Assert-True -Condition ($null -ne $block) -Because "DryRun 输出里应当有 $($mirror.ConfigMap)"
        $flat = ConvertTo-FlatManifest -Block $block
        foreach ($key in $mirror.PoolKeys) {
            $expected = Get-EtcValue -RelativePath $mirror.Source -KeyPath $key
            $actual = Get-FlatValue -Flat $flat -KeyPath ($mirror.Prefix + $key)
            Assert-Equal -Expected $expected -Actual $actual -Because "$($mirror.ConfigMap) 的 $key 必须与 $($mirror.Source) 一致(生成器不得自带常数;MySQL 连接总账读的是同一个键)"
        }
    }

    # login 的 PasswordAuth 自带一个 MySQL 连接池(go/login/etc/login.yaml 里 MaxOpenConns 20),总账没有登记它:前提是 K8s 的
    # login ConfigMap 不写这一段、默认不启用。一旦写出来,每个 login 实例就多一组不在账上的连接 —— 要启用,先在
    # Get-MysqlConnectionLedgerInputs / Get-MysqlConnectionLedger 里登记,再改这里。
    # DevPasswordAuth 是另一个顶层键(拍平后是 data.login.yaml.DevPasswordAuth...),不会被这条判据误中。
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-login-config')
    $passwordAuthKeys = @($loginFlat.Scalars.Keys | Where-Object { $_ -eq 'data.login.yaml.PasswordAuth' -or $_ -like 'data.login.yaml.PasswordAuth.*' })
    Assert-True -Condition ($passwordAuthKeys.Count -eq 0) -Because "login ConfigMap 不得写 PasswordAuth 段(实际出现:$($passwordAuthKeys -join ', ')):它的 MySQL 连接池不在连接总账里"
}

Test-Case "login ConfigMap 的 Timeout/Node/Locker 关键值 == go/login/etc/login.yaml,Kafka 段只有生产者的四个键" {
    $block = Select-ManifestByName -Output $devOut -Name "go-svc-login-config"
    Assert-True -Condition ($null -ne $block) -Because "DryRun 输出里应当有 go-svc-login-config"
    $flat = ConvertTo-FlatManifest -Block $block

    # Timeout:C++ deadline 预算门禁(Assert-GrpcClientDeadlineBudget)核对的是 login.yaml,ConfigMap 必须是同一个值,
    # 否则门禁放行的不是集群里真正生效的那份(生成器以前在模板里写死 100000)。
    $pairs = @(
        @{ Gen = 'data.login.yaml.Timeout';                Etc = 'Timeout' }
        @{ Gen = 'data.login.yaml.Node.SessionExpireMin';  Etc = 'Node.SessionExpireMin' }
        @{ Gen = 'data.login.yaml.Node.MaxLoginDevices';   Etc = 'Node.MaxLoginDevices' }
        @{ Gen = 'data.login.yaml.Node.LeaseTTL';          Etc = 'Node.LeaseTTL' }
        @{ Gen = 'data.login.yaml.Locker.AccountLockTTL';  Etc = 'Locker.AccountLockTTL' }
        @{ Gen = 'data.login.yaml.Locker.PlayerLockTTL';   Etc = 'Locker.PlayerLockTTL' }
    )
    foreach ($p in $pairs) {
        $expected = Get-EtcValue -RelativePath 'go/login/etc/login.yaml' -KeyPath $p.Etc
        $actual = Get-FlatValue -Flat $flat -KeyPath $p.Gen
        Assert-Equal -Expected $expected -Actual $actual -Because "$($p.Etc) 必须与 go/login/etc/login.yaml 一致"
    }
    # login 只生产控制面命令(go/login/internal/config KafkaConfig):db_task 的世代号、分区数、保留期都不该再写。
    $kafkaKeys = @($flat.Scalars.Keys | Where-Object { $_ -like 'data.login.yaml.Kafka.*' -and $_ -notlike 'data.login.yaml.Kafka.Brokers*' } | ForEach-Object { $_ -replace '^data\.login\.yaml\.Kafka\.', '' } | Sort-Object)
    Assert-Equal -Expected 'DialTimeout,ReadTimeout,WriteTimeout' -Actual ($kafkaKeys -join ',') -Because 'login ConfigMap 的 Kafka 段只写生产者认的键'
    foreach ($key in @('PersistSchemaRegressionMode', 'PlayerStorePath', 'Timeouts.TaskManagerCleanInterval', 'Timeouts.TaskBatchExpireTime')) {
        Assert-True -Condition (-not $flat.Scalars.Contains("data.login.yaml.$key")) -Because "$key 在 go/login 的配置里已经没有了"
    }
    # PlayerId 只由号段发,login 不再申领 snowflake 槽位:集群号、槽位缓存目录与 bwmarrin 位宽都不再写。
    $snowflakeKeys = @($flat.Scalars.Keys | Where-Object { $_ -in @('data.login.yaml.ClusterId', 'data.login.yaml.SnowflakeCacheDir') -or $_ -like 'data.login.yaml.Snowflake.*' })
    Assert-True -Condition ($snowflakeKeys.Count -eq 0) -Because "login ConfigMap 不该再写 snowflake 槽位相关的键(实际出现:$($snowflakeKeys -join ', '))"
}

Test-Case "player-locator ConfigMap 的 LeaseTTL == go/player_locator/etc/player_locator.yaml" {
    $block = Select-ManifestByName -Output $devOut -Name "go-svc-player-locator-config"
    Assert-True -Condition ($null -ne $block) -Because "DryRun 输出里应当有 go-svc-player-locator-config"
    $flat = ConvertTo-FlatManifest -Block $block

    foreach ($key in @('Node.LeaseTTL', 'Lease.DefaultTTLSeconds')) {
        $expected = Get-EtcValue -RelativePath 'go/player_locator/etc/player_locator.yaml' -KeyPath $key
        $actual = Get-FlatValue -Flat $flat -KeyPath "data.player_locator.yaml.$key"
        Assert-Equal -Expected $expected -Actual $actual -Because "$key 必须与 player_locator.yaml 一致"
    }
}

Test-Case 'player-locator 指标端口:ConfigMap Prometheus 段 0.0.0.0:9190 与 manifest 9190 metrics 端口 + prometheus 注解一致' {
    # 背景(B0-1,2026-10-18):会话对账改为全服单 leader 后,leader 卡死 / 无 leader 只能靠 player_locator 的
    # reconcile 指标与 deploy/k8s/player-locator-alerts.yaml 发现。以前 ConfigMap 没有 Prometheus 段(go-zero 的
    # StartAgent 在 Host 为空时直接 return)、manifest 也没有 metrics 端口,集群里一条序列都抓不到。
    # 三处要一起对上:ConfigMap 让进程监听,容器端口声明它,注解让 Prometheus 来抓;只有注解没有监听时抓取目标是 down。
    $block = @(Get-ManifestBlocks -Output $devOut | Where-Object {
        $_ -cmatch '(?m)^kind: Deployment\s*$' -and $_ -cmatch '(?m)^  name: player-locator\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $block) -Because 'DryRun 输出里应当有 player-locator 的 Deployment'
    # 按行首锚定:manifest 的注释里也提到 9190 与 prometheus.io/port,不能让注释把断言喂饱。
    Assert-Match -Text $block -Pattern '(?m)^[ ]+- containerPort: 9190\s+name: metrics\s*$' -Because '容器必须声明名为 metrics 的 9190 端口'
    Assert-Match -Text $block -Pattern '(?m)^[ ]+prometheus\.io/scrape: "true"\s*$' -Because 'Pod 模板必须带抓取注解,否则指标端口开了也没人抓'
    Assert-Match -Text $block -Pattern '(?m)^[ ]+prometheus\.io/port: "9190"\s*$' -Because '抓取端口注解必须与容器的 metrics 端口一致'
    Assert-Match -Text $block -Pattern '(?m)^[ ]+prometheus\.io/path: "/metrics"\s*$' -Because '抓取路径注解必须是 /metrics'

    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-player-locator-config')
    Assert-Equal -Expected '0.0.0.0' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.player_locator.yaml.Prometheus.Host') -Because 'Host 为空 go-zero 不起 /metrics;绑 127.0.0.1(dev yaml 的值)时 Pod 外抓不到'
    Assert-Equal -Expected '9190' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.player_locator.yaml.Prometheus.Port') -Because 'ConfigMap 的端口必须与 manifest 的 9190 一致'
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/player_locator/etc/player_locator.yaml' -KeyPath 'Prometheus.Port') -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.player_locator.yaml.Prometheus.Port') -Because '端口分工与 dev yaml 一致(9190 = player_locator)'
    Assert-Equal -Expected '/metrics' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.player_locator.yaml.Prometheus.Path') -Because '路径必须与注解一致'
    # Reconcile 各项是全服单 leader 的参数,事实源是代码默认值;ConfigMap 不得单独写值(dev yaml 一侧由 go/player_locator/internal/config/config_test.go 守住)。
    foreach ($key in @('Lease.ReconcileIntervalSeconds', 'Lease.Reconcile.AuditIntervalSeconds', 'Lease.Reconcile.ScanCount', 'Lease.Reconcile.ScanPagesPerSecond', 'Lease.Reconcile.MaxTransitionsPerSecond', 'Lease.Reconcile.DeadGateMembersPerRound')) {
        Assert-True -Condition (-not $flat.Scalars.Contains("data.player_locator.yaml.$key")) -Because "$key 不得写进 ConfigMap:全服必须一致,事实源是代码默认值"
    }
}

Test-Case "zone 内 go-svc Deployment 统一注入控制面命令 topic 契约,值 == bin/etc/base_deploy_config.yaml" {
    # 背景:go/shared/kafkacmd 不配 KAFKA_COMMAND_TOPIC_* 就回落到 256 / 1,而 C++ gate / scene 与 kafka-topic-init
    # 用的是 base_deploy_config.yaml 的代号(当前 2)。两边不一致时 login 的会话绑定、顶号踢人、scene-manager 的换场景
    # 等 Go → gate / scene 命令落进没人消费的 topic,静默丢失;本机 start_game.ps1 会注入,所以只有 K8s 上才出事。
    $partitions = Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Kafka.CommandTopicPartitions'
    $generation = Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Kafka.CommandTopicGeneration'
    foreach ($name in @('login', 'player-locator', 'scene-manager', 'db', 'data-service')) {
        # 按「kind: Deployment + metadata 里的名字」挑块:ConfigMap 里 go-zero 的 Name: 字段也可能等于服务名。
        $block = @(Get-ManifestBlocks -Output $devOut | Where-Object {
            $_ -cmatch '(?m)^kind: (?:Deployment|StatefulSet)\s*$' -and $_ -cmatch "(?m)^  name: $([regex]::Escape($name))\s*$"
        }) | Select-Object -First 1
        Assert-True -Condition ($null -ne $block) -Because "DryRun 输出里应当有 $name 的 Deployment"
        Assert-Match -Text $block -Pattern "- name: KAFKA_COMMAND_TOPIC_PARTITIONS\s+value: `"$partitions`"" -Because "$name 的命令分区数必须与 C++ / topic 预建同一契约"
        Assert-Match -Text $block -Pattern "- name: KAFKA_COMMAND_TOPIC_GENERATION\s+value: `"$generation`"" -Because "$name 的命令代号必须与 C++ / topic 预建同一契约"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, 'name: KAFKA_COMMAND_TOPIC_GENERATION').Count) -Because '只能注入一份'
        # topic 副本数同样统一注入:dev 档是单 broker,所以是 1(多 broker 的取值见下面「Kafka 拓扑」一节)。
        Assert-Match -Text $block -Pattern '- name: KAFKA_TOPIC_REPLICATION_FACTOR\s+value: "1"' -Because "$name 建 topic 的副本数必须与 broker 数同源,不能各服务各写各的"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, 'name: KAFKA_TOPIC_REPLICATION_FACTOR').Count) -Because '只能注入一份'
    }
}

# ─────────────────────────────────────────────────────────────────
# 发布轨道 -ReleaseTrack(docs/design/release-track-gray-canary.md §2.1、§2.2、§2.5)
# ─────────────────────────────────────────────────────────────────

Test-Case '发布轨道:缺省 stable 不写 MMORPG_RELEASE_TRACK,生成物与引入参数之前逐字相同' {
    # 进程不设即 stable(Go shared/releasetrack、C++ release_track.h),stable 一律不写:已有 zone 不会因为引入参数而滚动。
    Assert-NotMatch -Text $devOut -Pattern 'MMORPG_RELEASE_TRACK' -Because 'stable 是缺省,Deployment 模板与 Go 服务都不应写出发布轨道 env'
    Assert-NotMatch -Text $agonesOut -Pattern 'MMORPG_RELEASE_TRACK' -Because 'Agones Fleet 模板同样不应写出'
    # 轨道标签同一判据(§5.3):stable 不写,Pod 模板不变,已有 zone 不会因为引入标签而滚动。status 命令的 -L 列名不在部署产物里。
    Assert-NotMatch -Text $devOut -Pattern 'mmorpg\.io/release-track:' -Because 'stable 的 Pod 模板不带轨道标签'
    Assert-NotMatch -Text $agonesOut -Pattern 'mmorpg\.io/release-track:' -Because 'stable 的 Fleet 同样不带'
}

$releaseTrackCanaryEnv = '- name: MMORPG_RELEASE_TRACK\s+value: "canary"'
# C++ 模板与 external gate:轨道标签紧跟在 Pod 模板 labels 的 app 行后面(selector 里的 app 后面不跟它)。
$releaseTrackCanaryPodLabel = '(?m)^([ \t]+)app: [a-z-]+[ \t]*\n\1mmorpg\.io/release-track: canary[ \t]*$'

# DryRun 输出里 kind + metadata.name 恰好一份的 manifest 块。本组用例排在 Select-CppWorkloadBlock 的定义之前
# (脚本按顺序执行,那个函数在本文件后面才定义,这里调用不到),所以自带一个同口径的选块函数。
function Select-ReleaseTrackWorkload {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Output,
        [Parameter(Mandatory = $true)][string]$Kind,
        [Parameter(Mandatory = $true)][string]$Name
    )
    $found = @(Get-ManifestBlocks -Output $Output | Where-Object {
        $_ -cmatch ('(?m)^kind:[ ]*' + [regex]::Escape($Kind) + '[ ]*$') -and $_ -cmatch ('(?m)^  name:[ ]*' + [regex]::Escape($Name) + '[ ]*$')
    })
    if ($found.Count -ne 1) { throw "DryRun 输出里 kind=$Kind name=$Name 的 manifest 应恰好 1 份,实际 $($found.Count) 份" }
    return $found[0]
}

$canaryZoneRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-ReleaseTrack', 'canary'))

Test-Case '发布轨道:zone-up -ReleaseTrack canary 给 gate / scene 与 zone 内 Go 服务写 canary,data-service、player-locator 不重新下发' {
    Assert-Equal -Expected 0 -Actual $canaryZoneRun.ExitCode -Because "金丝雀 zone 的 DryRun 必须成功。输出: $($canaryZoneRun.Output)"
    foreach ($name in @('gate', 'scene')) {
        $block = Select-ReleaseTrackWorkload -Output $canaryZoneRun.Output -Kind 'Deployment' -Name $name
        Assert-Match -Text $block -Pattern $releaseTrackCanaryEnv -Because "$name 是 zone 内工作负载,金丝雀 zone 里必须是 canary"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, 'name: MMORPG_RELEASE_TRACK').Count) -Because "$name 只能写一份"
        Assert-Match -Text $block -Pattern $releaseTrackCanaryPodLabel -Because "$name 的 Pod 模板要带轨道标签,紧跟 app 标签"
    }
    foreach ($name in @('login', 'scene-manager', 'db')) {
        $block = @(Get-ManifestBlocks -Output $canaryZoneRun.Output | Where-Object {
            $_ -cmatch '(?m)^kind: (?:Deployment|StatefulSet)\s*$' -and $_ -cmatch "(?m)^  name: $([regex]::Escape($name))\s*$"
        }) | Select-Object -First 1
        Assert-True -Condition ($null -ne $block) -Because "金丝雀 zone 的 DryRun 输出里应当有 $name 的 Deployment"
        Assert-Match -Text $block -Pattern $releaseTrackCanaryEnv -Because "$name 跟着 zone 的轨道走"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, 'name: MMORPG_RELEASE_TRACK').Count) -Because "$name 只能注入一份"
        Assert-Match -Text $block -Pattern '(?m)^      labels:[ \t]*\n        mmorpg\.io/release-track: canary[ \t]*$' -Because "$name 的 Pod 模板 labels 第一行是轨道标签"
    }
    foreach ($name in @('data-service', 'player-locator')) {
        $blocks = @(Get-ManifestBlocks -Output $canaryZoneRun.Output | Where-Object {
            $_ -cmatch '(?m)^kind: (?:Deployment|StatefulSet)\s*$' -and $_ -cmatch "(?m)^  name: $([regex]::Escape($name))\s*$"
        })
        Assert-Equal -Expected 0 -Actual $blocks.Count -Because "$name 的后台是全局作用域,金丝雀 zone 不重新下发,线上 stable 那份照跑(设计文档 §2.5)"
        Assert-Match -Text $canaryZoneRun.Output -Pattern "\[keep-stable\] $([regex]::Escape($name)) " -Because "跳过 $name 要在输出里写明"
    }
}

Test-Case '发布轨道:金丝雀 zone 的 Agones Fleet 与 external gate StatefulSet 同样写 canary' {
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-ReleaseTrack', 'canary', '-SkipGoSvc', '-SkipJavaSvc', '-SceneOrchestrator', 'agones',
        '-ClientEntryMode', 'external', '-GateServiceType', 'NodePort', '-GateNodePortBase', '30000', '-ClientPublicHost', '127.0.0.1'))
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "金丝雀 zone(Agones + external)的 DryRun 必须成功。输出: $($run.Output)"
    $fleet = Select-ReleaseTrackWorkload -Output $run.Output -Kind 'Fleet' -Name 'scene'
    Assert-Match -Text $fleet -Pattern $releaseTrackCanaryEnv -Because 'scene Fleet 走本脚本自己的模板,同样要写 canary'
    Assert-Equal -Expected 2 -Actual ([regex]::Matches($fleet, '(?m)^[ \t]+mmorpg\.io/release-track: canary[ \t]*$').Count) -Because 'Fleet 的 GameServer 模板与 Pod 模板各带一处轨道标签,Fleet 自己的 labels 不加'
    $gate = Select-ReleaseTrackWorkload -Output $run.Output -Kind 'StatefulSet' -Name 'gate'
    Assert-Match -Text $gate -Pattern $releaseTrackCanaryEnv -Because 'external gate 走 lib 的生成器(PodCommon.ReleaseTrack),同样要写 canary'
    Assert-Match -Text $gate -Pattern $releaseTrackCanaryPodLabel -Because 'external gate 的 Pod 模板同样带轨道标签'
}

Test-Case '发布轨道:canary 只能用于 zone-up,取值区分大小写' {
    $zoneArgsWithoutCommand = @($BaseArgs | Select-Object -Skip 2)
    foreach ($command in @('infra-up', 'all-up')) {
        $run = Invoke-DeployDryRun -Arguments (@('-Command', $command) + $zoneArgsWithoutCommand + @('-SkipGoSvc', '-SkipJavaSvc', '-ReleaseTrack', 'canary'))
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "$command 带 -ReleaseTrack canary 必须拒绝:金丝雀以 zone 为单位"
        Assert-Match -Text $run.Output -Pattern 'can only be used with zone-up' -Because "$command 的拒绝原因要写明"
    }
    $upper = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-ReleaseTrack', 'Canary'))
    Assert-True -Condition ($upper.ExitCode -ne 0) -Because '进程只认小写 canary,参数不能放过大写'
}

# 全局服务的金丝雀副本(-CanaryServices,发布轨道设计 §2.4、§2.5,§7 批 2b)。本文件后面的 $BattleInfraArgs 还没定义,这里自带一份同形参数。
# namespace 名里不能带 canary:稳定版清单处处引用 infra namespace(etcd、Kafka、MySQL 地址),带了会让「稳定版不引用金丝雀」的断言误中。
$canaryInfraNamespace = 'contract-track-infra'
$canaryInfraArgs = @('-Command', 'infra-up', '-DryRun', '-SkipPreflight', '-SkipJavaSvc', '-InfraNamespace', $canaryInfraNamespace,
    '-NodeImage', 'registry.invalid/test/mmorpg-node:0123456789ab', '-GoSvcRegistry', 'registry.invalid/test', '-KafkaBrokers', '3')
$canaryInfraEnv = @{ MMORPG_BATTLE_TOKEN_SECRET = 'contract-battle-ticket-0123456789abcdef012345'; MMORPG_GATE_TOKEN_SECRET = 'contract-gate-ticket-0123456789abcdef012345' }

# 带 <ns>/chat-canary、<ns>/guild-canary 条目的 boot 目录跑一次 DryRun。目录照 Invoke-DeployDryRun 的夹具,给 infra namespace 里写 SQL 的
# 全局服务各一条;另加两条金丝雀:三个 Secret 名与稳定版都不同、副本 1,用来证明金丝雀副本按自己的条目注入,不借稳定版那份。
# chat 的 Pod 模板 labels 是块式,guild 是行内式,两种写法都要覆盖到。
function Invoke-CanaryCatalogDryRun {
    param([Parameter(Mandatory = $true)][string[]]$Arguments)
    $root = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-canary-catalog-' + [Guid]::NewGuid().ToString('N'))
    $null = [IO.Directory]::CreateDirectory($root)
    try {
        $rosterPath = Join-Path $root 'roster.json'
        $rosterEntry = '{"requests":[{"authoritySchema":"fixture_db","protectedSchemas":["fixture_db"]}]}'
        [IO.File]::WriteAllText($rosterPath, ('{"format":"SQL_WRITER_BOOT_ROSTER_V2","entries":[' + ((@($rosterEntry) * 12) -join ',') + ']}'), [Text.UTF8Encoding]::new($false))
        $rosterSha = (Get-FileHash -LiteralPath $rosterPath -Algorithm SHA256).Hash.ToLowerInvariant()
        $pinned = @{ registrarImage = ('fixture.invalid/registrar@sha256:' + ('a' * 64)); physicalAuthoritySha256 = ('b' * 64); rosterFile = $rosterPath; rosterSha256 = $rosterSha }
        $catalog = @{}
        foreach ($svc in @('chat', 'friend', 'guild', 'mail', 'match', 'player-inbox', 'rank', 'trade', 'payment')) {
            $catalog["$canaryInfraNamespace/$svc"] = $pinned + @{ requestSecret = 'fixture-request'; registrarSecret = 'fixture-registrar'; runtimeConfigSecret = 'fixture-runtime'
                replicas = 2; schemaConfigSecret = 'fixture-schema-config'; schemaPermissionSecret = 'fixture-schema-permission' }
        }
        foreach ($svc in @('chat', 'guild')) {
            $catalog["$canaryInfraNamespace/$svc-canary"] = $pinned + @{ requestSecret = "$svc-canary-request"; registrarSecret = "$svc-canary-registrar"
                runtimeConfigSecret = "$svc-canary-runtime"; replicas = 1 }
        }
        $catalogPath = Join-Path $root 'catalog.json'
        [IO.File]::WriteAllText($catalogPath, ($catalog | ConvertTo-Json -Depth 8 -Compress), [Text.UTF8Encoding]::new($false))
        return Invoke-DeployDryRun -Arguments $Arguments -Env ($canaryInfraEnv + @{ MMORPG_SQL_K8S_BOOT_CATALOG = $catalogPath })
    }
    finally {
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}

# 一个 Deployment 名对应的那份 manifest 块(块里可能还有同服务的 Service、PDB)。
function Select-CanaryTestDeployment {
    param([Parameter(Mandatory = $true)][string]$Output, [Parameter(Mandatory = $true)][string]$Name)
    return @(Get-ManifestBlocks -Output $Output | Where-Object {
        $_ -cmatch '(?m)^kind: (?:Deployment|StatefulSet)\s*$' -and $_ -cmatch "(?m)^  name: $([regex]::Escape($Name))\s*$"
    })
}

$canaryGlobalRun = Invoke-CanaryCatalogDryRun -Arguments ($canaryInfraArgs + @('-CanaryServices', 'client-rpc-router,chat,guild', '-CanaryGoSvcTag', 'fedcba987654'))

Test-Case '发布轨道:infra-up -CanaryServices 给全局服务起 <svc>-canary,换镜像、换 app 标签、写 canary,稳定版不变' {
    Assert-Equal -Expected 0 -Actual $canaryGlobalRun.ExitCode -Because "带金丝雀副本的 infra-up DryRun 必须成功。输出: $($canaryGlobalRun.Output)"
    foreach ($svc in @('client-rpc-router', 'chat', 'guild')) {
        $canary = @(Select-CanaryTestDeployment -Output $canaryGlobalRun.Output -Name "$svc-canary")
        Assert-Equal -Expected 1 -Actual $canary.Count -Because "应当恰好渲染一份 $svc-canary"
        Assert-Match -Text $canary[0] -Pattern "image: registry\.invalid/test/mmorpg-$([regex]::Escape($svc)):fedcba987654" -Because "$svc-canary 跑 -CanaryGoSvcTag 的镜像"
        Assert-Match -Text $canary[0] -Pattern $releaseTrackCanaryEnv -Because "$svc-canary 必须写 MMORPG_RELEASE_TRACK=canary"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($canary[0], 'name: MMORPG_RELEASE_TRACK').Count) -Because "$svc-canary 只能写一份发布轨道 env"
        Assert-Match -Text $canary[0] -Pattern '(?m)^  replicas: 1\s*$' -Because '副本数取 -CanaryReplicas(缺省 1)'
        Assert-True -Condition ([regex]::Matches($canary[0], "\bapp:[ \t]*$([regex]::Escape($svc))-canary\b").Count -ge 2) -Because "selector 与 Pod 模板都要换成 app: $svc-canary"
        Assert-NotMatch -Text $canary[0] -Pattern "(?m)\bapp:[ \t]*$([regex]::Escape($svc))[ \t]*(\r?$|[,}])" -Because "$svc-canary 不能带稳定版的 app 标签,否则稳定版 Service 会选中它"
        Assert-NotMatch -Text $canary[0] -Pattern '(?m)^kind:[ \t]*(Service|PodDisruptionBudget)[ \t]*$' -Because 'Service、PDB 归稳定版,金丝雀副本只 apply 自己的 Deployment'
        Assert-Match -Text $canary[0] -Pattern '(?m)(^[ \t]+|[{,][ \t]*)mmorpg\.io/release-track: canary\b' -Because "$svc-canary 的 Pod 模板要带轨道标签(块式与行内式 labels 都要加上)"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($canary[0], 'mmorpg\.io/release-track:').Count) -Because "$svc-canary 只加一处标签,selector 不动"
        $stable = @(Select-CanaryTestDeployment -Output $canaryGlobalRun.Output -Name $svc)
        Assert-Equal -Expected 1 -Actual $stable.Count -Because "$svc 的稳定版照常渲染"
        Assert-NotMatch -Text $stable[0] -Pattern ('MMORPG_RELEASE_TRACK|mmorpg\.io/release-track|\b' + [regex]::Escape($svc) + '-canary\b') -Because "$svc 的稳定版不写发布轨道 env 与标签,也不引用 $svc-canary"
    }
}

Test-Case '发布轨道:写 SQL 的服务的金丝雀副本用 <ns>/<svc>-canary 自己的 boot 条目,不借稳定版的 Secret 与名册' {
    foreach ($svc in @('chat', 'guild')) {
        $canary = @(Select-CanaryTestDeployment -Output $canaryGlobalRun.Output -Name "$svc-canary")
        Assert-Equal -Expected 1 -Actual $canary.Count -Because "应当恰好渲染一份 $svc-canary"
        foreach ($secret in @("$svc-canary-request", "$svc-canary-registrar", "$svc-canary-runtime")) {
            Assert-Match -Text $canary[0] -Pattern ([regex]::Escape($secret)) -Because "$svc-canary 要用自己条目里的 Secret $secret"
        }
        Assert-NotMatch -Text $canary[0] -Pattern 'fixture-(request|registrar|runtime)\b' -Because '两个 Deployment 共用一份名册会领到同一条 boot,金丝雀不能借稳定版的条目'
        Assert-Match -Text $canary[0] -Pattern 'mmorpg\.io/sql-writer: "true"' -Because "$svc-canary 的写者 Pod 同样要带回收 CronJob 认的 label"
    }
}

Test-Case '发布轨道:可金丝雀却没列出的服务,删掉以前留下的 <svc>-canary(不粘滞)' {
    foreach ($svc in @('friend', 'mail', 'match', 'rank', 'trade')) {
        Assert-Match -Text $canaryGlobalRun.Output -Pattern "kubectl delete deployment,statefulset $([regex]::Escape($svc))-canary -n $canaryInfraNamespace --ignore-not-found" -Because "$svc 没列在 -CanaryServices 里,要删掉旧的 $svc-canary"
    }
    foreach ($svc in @('client-rpc-router', 'chat', 'guild')) {
        Assert-NotMatch -Text $canaryGlobalRun.Output -Pattern "kubectl delete deployment,statefulset $([regex]::Escape($svc))-canary\b" -Because "$svc 这次列出了,不能删"
    }
    Assert-NotMatch -Text $canaryGlobalRun.Output -Pattern 'player-inbox-canary' -Because 'player-inbox 不提供金丝雀,不起也不删'
    Assert-NotMatch -Text $canaryGlobalRun.Output -Pattern 'payment-canary|mall-canary' -Because 'payment 与官方商城 mall 不提供金丝雀,不起也不删'
}

Test-Case '发布轨道:金丝雀写者缺 <ns>/<svc>-canary 条目或副本数对不上,在任何写操作之前拒绝' {
    # 缺条目:Invoke-DeployDryRun 自带的夹具只有稳定版条目。
    $missing = Invoke-DeployDryRun -Arguments ($canaryInfraArgs + @('-CanaryServices', 'chat', '-CanaryGoSvcTag', 'fedcba987654')) -Env $canaryInfraEnv
    Assert-True -Condition ($missing.ExitCode -ne 0) -Because 'chat-canary 没有 boot 目录条目,必须拒绝部署'
    Assert-Match -Text $missing.Output -Pattern '部署实例缺少预固定per-boot计划及独立Secret' -Because '拒绝原因是 boot 目录缺条目'
    Assert-Equal -Expected 0 -Actual @(Get-ManifestBlocks -Output $missing.Output).Count -Because '缺条目要在写路径入口拦下,不能先 apply 基础设施与稳定版'
    # 副本数对不上:条目是 1 副本,本次要 2 个。
    $mismatch = Invoke-CanaryCatalogDryRun -Arguments ($canaryInfraArgs + @('-CanaryServices', 'chat', '-CanaryGoSvcTag', 'fedcba987654', '-CanaryReplicas', '2'))
    Assert-True -Condition ($mismatch.ExitCode -ne 0) -Because '条目副本数与 -CanaryReplicas 不同,必须拒绝'
    Assert-Match -Text $mismatch.Output -Pattern 'chat-canary has replicas 1, but -CanaryReplicas is 2' -Because '拒绝原因要写明两边的副本数'
    Assert-Equal -Expected 0 -Actual @(Get-ManifestBlocks -Output $mismatch.Output).Count -Because '副本数对不上同样在写操作之前拒绝'
}

Test-Case '发布轨道:Add-PodTemplateLabel 认块式和行内式两种 Pod 模板 labels,清单里已经写了这个键或形状不对就拒绝' {
    # 纯函数按 AST 抽出来直接调(本文件后面的 $deadlineDeployAst 这时还没解析,这里自己解析一次)。
    $parseErrors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1'), [ref]$null, [ref]$parseErrors)
    Assert-Equal -Expected 0 -Actual $parseErrors.Count -Because '夹具前提:部署脚本能解析'
    $fn = $ast.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -ceq 'Add-PodTemplateLabel' }, $true)
    Assert-True -Condition ($null -ne $fn) -Because '部署脚本要有 Add-PodTemplateLabel'
    Set-Item -Path 'Function:script:Add-PodTemplateLabel' -Value $fn.Body.GetScriptBlock()

    $block = "spec:`n  template:`n    metadata:`n      labels:`n        app: chat`n    spec: {}`n"
    $out = Add-PodTemplateLabel -SvcName 'chat' -ManifestContent $block -Key 'mmorpg.io/release-track' -Value 'canary'
    Assert-Match -Text $out -Pattern '(?m)^      labels:\n        mmorpg\.io/release-track: canary\n        app: chat$' -Because '块式:新标签写在 labels 下第一行'
    $inline = "spec:`n  template:`n    metadata:`n      labels: {app: guild, tier: go-svc}`n    spec: {}`n"
    $out = Add-PodTemplateLabel -SvcName 'guild' -ManifestContent $inline -Key 'mmorpg.io/release-track' -Value 'canary'
    Assert-Match -Text $out -Pattern '(?m)^      labels: \{app: guild, tier: go-svc, mmorpg\.io/release-track: canary\}$' -Because '行内式:追加在花括号里'
    $bad = @(
        @{ Text = $block.Replace('        app: chat', "        app: chat`n        mmorpg.io/release-track: canary"); Pattern = 'already sets the label'; Why = '块式里已有这个键' }
        @{ Text = $inline.Replace('tier: go-svc}', 'tier: go-svc, mmorpg.io/release-track: stable}'); Pattern = 'already sets the label'; Why = '行内式里已有这个键' }
        @{ Text = "spec:`n  template:`n    metadata:`n      annotations: {}`n      labels:`n        app: chat`n"; Pattern = 'exactly one Pod template labels section'; Why = 'labels 不紧跟 template.metadata' }
    )
    foreach ($case in $bad) {
        $message = ''
        try { $null = Add-PodTemplateLabel -SvcName 'chat' -ManifestContent $case.Text -Key 'mmorpg.io/release-track' -Value 'canary' } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern $case.Pattern -Because "必须拒绝:$($case.Why)"
    }
}

Test-Case '发布轨道:-CanaryServices 只用于部署全局 Go 服务的 infra-up,只收已接好的服务,要带 -CanaryGoSvcTag' {
    $cases = @(
        @{ Args = ($canaryInfraArgs + @('-CanaryServices', 'player-inbox', '-CanaryGoSvcTag', 'fedcba987654')); Pattern = 'without canary support'; Why = 'player-inbox 没有客户端路由,不提供金丝雀' }
        @{ Args = ($canaryInfraArgs + @('-CanaryServices', 'chat')); Pattern = 'needs -CanaryGoSvcTag'; Why = '金丝雀副本不能沿用稳定版的 tag' }
        @{ Args = ($canaryInfraArgs + @('-CanaryServices', 'chat,chat', '-CanaryGoSvcTag', 'fedcba987654')); Pattern = 'more than once'; Why = '重复的服务要拒绝' }
        @{ Args = ($canaryInfraArgs + @('-SkipGoSvc', '-CanaryServices', 'chat', '-CanaryGoSvcTag', 'fedcba987654')); Pattern = 'needs the global Go services to be deployed'; Why = '不部署全局 Go 服务时金丝雀副本不起也不删,参数等于没生效' }
        @{ Args = ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-CanaryServices', 'chat', '-CanaryGoSvcTag', 'fedcba987654')); Pattern = 'can only be used with infra-up'; Why = '全局服务的金丝雀副本部署在 infra namespace' }
    )
    foreach ($case in $cases) {
        $run = Invoke-DeployDryRun -Arguments $case.Args -Env $canaryInfraEnv
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "必须拒绝:$($case.Why)"
        Assert-Match -Text $run.Output -Pattern $case.Pattern -Because "拒绝原因要写明:$($case.Why)"
        Assert-Equal -Expected 0 -Actual @(Get-ManifestBlocks -Output $run.Output).Count -Because "参数错误要在任何写操作之前拒绝:$($case.Why)"
    }
}

# SQL 写者(data-service、db、guild、mail、rank 等)是 StatefulSet:Pod 序号就是写者名册的槽位
# (docs/design/writer-roster-exhaustion-20261106.md §5.5)。同一序号同时只能有一个 Pod,所以不能先起新的:
# 滚动一次换一个副本,另一个副本与 PDB 保住服务。StatefulSet 没有 maxSurge,写了说明还按 Deployment 理解。
# 只认非注释行:这些清单的注释里写着「不能 maxSurge」,DryRun 输出与原文件都保留注释。
$WriterMaxSurgeKeyPattern = '(?m)^[^#\r\n]*\bmaxSurge\b'

Test-Case "data-service 是多副本形态:2 副本滚动更新 + PDB + 反亲和,ConfigMap 要求 store 必备,迁移 Job 先于 Deployment" {
    # 背景(docs/design/no-single-node-horizontal-scaling-20261001.md §4):data-service 管发号段与审计落库,
    # 以前钉成 1 副本 + Recreate。多副本的两个服务侧前提是迁移互斥与 Store.Required,部署侧要一起到位。
    $block = @(Get-ManifestBlocks -Output $devOut | Where-Object {
        $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch '(?m)^  name: data-service\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $block) -Because 'DryRun 输出里应当有 data-service 的 StatefulSet'
    Assert-Match -Text $block -Pattern '(?m)^  replicas: 2\s*$' -Because '单副本 = 这个 zone 的发号与审计落库是单点'
    Assert-NotMatch -Text $block -Pattern 'type: Recreate' -Because 'Recreate 会在发布时出现一个实例都没有的窗口'
    Assert-Match -Text $block -Pattern '(?m)^  serviceName: data-service\s*$' -Because 'StatefulSet 要 serviceName,用同名 Service'
    Assert-Match -Text $block -Pattern '(?m)^  podManagementPolicy: Parallel\s*$' -Because '起副本不按序号排队,一个副本卡住不挡别的'
    Assert-Match -Text $block -Pattern 'updateStrategy:\s+(?:type: RollingUpdate|\{type: RollingUpdate\})' -Because '模板变了自动滚动,一次换一个副本,另一个副本还在发号'
    Assert-NotMatch -Text $block -Pattern $WriterMaxSurgeKeyPattern -Because 'StatefulSet 没有 maxSurge;写了说明还按 Deployment 理解'
    Assert-Match -Text $block -Pattern 'podAntiAffinity' -Because '两个副本不该落在同一个节点上'
    Assert-Match -Text $block -Pattern '(?s)kind: PodDisruptionBudget.*?name: data-service-pdb.*?minAvailable: 1' -Because 'PDB 必须写在主 manifest 里,独立文件不会被 apply'
    Assert-Match -Text $block -Pattern 'fieldPath: status.podIP' -Because 'C++ 约定注册仍要通告 Pod IP'
    Assert-Match -Text $block -Pattern 'containerPort: 9260\s+name: metrics' -Because '多副本后要能按 Pod 抓指标'

    $configMap = Select-ManifestByName -Output $devOut -Name 'go-svc-data-service-config'
    Assert-Match -Text $configMap -Pattern '(?m)^\s+Store:\s*\r?\n\s+Required: true\s*$' -Because 'store 装配不起来的实例不能进发现池'
    Assert-Match -Text $configMap -Pattern 'MetricsListenAddr: ":9260"' -Because '指标端口要与 manifest 一致'

    $job = Select-ManifestByName -Output $devOut -Name 'data-service-migrate'
    Assert-True -Condition ($null -ne $job) -Because 'staging/prod do not create tables at startup, so the data-service migrate Job must exist'
    Assert-Match -Text $job -Pattern 'args: \["-f", "/app/etc/data_service.yaml", "-migrate"\]' -Because 'Job 必须用与服务同一份配置跑 -migrate'
    # (?-i):占位是全大写;断言助手默认不分大小写,不关掉会把无关的小写双下划线词也算进去。
    Assert-NotMatch -Text $job -Pattern '(?-i)__[A-Z][A-Z0-9_]*__|PLACEHOLDER_' -Because '占位必须全部替换'
    $jobIndex = $devOut.IndexOf('name: data-service-migrate')
    $deployIndex = $devOut.IndexOf('name: data-service-pdb')
    Assert-True -Condition ($jobIndex -ge 0 -and $deployIndex -gt $jobIndex) -Because '迁移 Job 必须先于 StatefulSet apply'
}


Test-Case "db 是多副本形态:2 副本滚动更新 + PDB + 反亲和" {
    # 背景(docs/design/no-single-node-horizontal-scaling-20261001.md §3):go/db 提供玩家存盘接口(docs/design/player-save-direct-commit.md),
    # 接口无状态,按 zone 多副本;调用密钥缺了 go/db 拒绝启动,所以 secretKeyRef 不能是 optional。
    $block = @(Get-ManifestBlocks -Output $devOut | Where-Object {
        $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch '(?m)^  name: db\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $block) -Because 'DryRun 输出里应当有 db 的 StatefulSet'
    Assert-Match -Text $block -Pattern '(?m)^  replicas: 2\s*$' -Because '单副本 = 这个 zone 的存档落库是单点'
    Assert-Match -Text $block -Pattern '(?m)^  serviceName: db\s*$' -Because 'StatefulSet 要 serviceName,用同名 Service'
    Assert-Match -Text $block -Pattern '(?m)^  podManagementPolicy: Parallel\s*$' -Because '起副本不按序号排队,一个副本卡住不挡别的'
    Assert-Match -Text $block -Pattern 'updateStrategy:\s+(?:type: RollingUpdate|\{type: RollingUpdate\})' -Because '模板变了自动滚动,一次换一个副本,发布期间不出现零实例'
    Assert-NotMatch -Text $block -Pattern $WriterMaxSurgeKeyPattern -Because 'StatefulSet 没有 maxSurge;写了说明还按 Deployment 理解'
    Assert-Match -Text $block -Pattern 'podAntiAffinity' -Because '两个副本不该落在同一个节点上'
    Assert-Match -Text $block -Pattern '(?s)kind: PodDisruptionBudget.*?name: db-pdb.*?minAvailable: 1' -Because 'PDB 必须写在主 manifest 里,独立文件不会被 apply'
    Assert-Match -Text $block -Pattern 'terminationGracePeriodSeconds: 60' -Because '停机要依次注销、等在途存盘返回(MethodTimeouts 12s)、停审计转发,最坏 54s(算法见 db.yaml)'
    Assert-Match -Text $block -Pattern '(?m)^  minReadySeconds: 20\s*$' -Because '新 Pod Ready 后观察 20s 再停旧 Pod,刚起来就崩的不算可用'
    Assert-NotMatch -Text $block -Pattern 'mmorpg\.io/db-consumer-group|mmorpg\.io/db-group-handoff-from|PLACEHOLDER_DB_' -Because 'go/db 没有 Kafka 消费组了,注解与占位都不该留'
    Assert-Match -Text $block -Pattern 'name: MMORPG_PLAYER_STORE_SECRET_SCENE\s+valueFrom:\s+secretKeyRef: \{name: domain-service-secrets, key: player-store-scene, optional: false\}' -Because '存盘接口是唯一路径,调用密钥缺失要在建 Pod 时就暴露'
}

Test-Case 'db 指标端口:ConfigMap MetricsListenAddr ":9160" 与 manifest 9160 metrics 端口 + prometheus 注解一致' {
    # 背景(G2b):以前 K8s 上 db 的 ConfigMap 不写 MetricsListenAddr(缺省空串 = go/db 不起 /metrics 端口),manifest 也没有这个端口,
    # 连接池指标 mmorpg_sql_pool_*{sql_client="db"} 与 db_player_store_* 的抓取前提在集群里都不成立。
    # 三处要一起对上:ConfigMap 让进程监听,容器端口声明它,注解让 Prometheus 来抓。只对上一部分时没有任何报错 ——
    # 没有序列的告警规则不触发,和「一切正常」长得一样(deploy/k8s/mysql-connection-alerts.yaml 文件头的抓取前提)。
    $block = @(Get-ManifestBlocks -Output $devOut | Where-Object {
        $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch '(?m)^  name: db\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $block) -Because 'DryRun 输出里应当有 db 的 StatefulSet'
    # 按行首锚定:manifest 的注释里也提到 9160 与 prometheus.io/port,不能让注释把断言喂饱。
    Assert-Match -Text $block -Pattern '(?m)^[ ]+- containerPort: 9160\s+name: metrics\s*$' -Because '容器必须声明名为 metrics 的 9160 端口(与 data-service 的 9260 同形)'
    Assert-Match -Text $block -Pattern '(?m)^[ ]+prometheus\.io/scrape: "true"\s*$' -Because 'Pod 模板必须带抓取注解,否则指标端口开了也没人抓'
    Assert-Match -Text $block -Pattern '(?m)^[ ]+prometheus\.io/port: "9160"\s*$' -Because '抓取端口注解必须与容器的 metrics 端口一致'
    Assert-Match -Text $block -Pattern '(?m)^[ ]+prometheus\.io/path: "/metrics"\s*$' -Because '抓取路径注解必须是 /metrics'

    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-db-config')
    Assert-Equal -Expected ':9160' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.db.yaml.MetricsListenAddr') -Because 'ConfigMap 不写(或写别的端口)时,manifest 声明的 9160 上没有监听,抓取恒失败'
}


Test-Case "scene-manager ConfigMap 必须指名 gate 令牌的变量 GateTokenSecretEnv,且不写明文(否则跨 zone 重定向签不了令牌)" {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-scene-manager-config")
    Assert-Equal -Expected 'MMORPG_GATE_TOKEN_SECRET' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.scene_manager_service.yaml.GateTokenSecretEnv') -Because "gate_redirect.go 在空值时直接返回 'GateTokenSecret not configured';密钥由 ResolveGateTokenSecret 从这个变量填"
    Assert-True -Condition (-not $flat.Scalars.Contains('data.scene_manager_service.yaml.GateTokenSecret')) -Because '密钥明文不进 ConfigMap(经 Secret gate-token 注入)'
}

Test-Case "scene-manager ConfigMap 的 Timeout / KafkaWriteTimeoutSeconds / HomeZoneLookupTimeoutMs == go/scene_manager/etc/scene_manager_service.yaml" {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-scene-manager-config")
    foreach ($key in @('Timeout', 'KafkaWriteTimeoutSeconds', 'HomeZoneLookupTimeoutMs')) {
        $expected = Get-EtcValue -RelativePath 'go/scene_manager/etc/scene_manager_service.yaml' -KeyPath $key
        $actual = Get-FlatValue -Flat $flat -KeyPath "data.scene_manager_service.yaml.$key"
        Assert-Equal -Expected $expected -Actual $actual -Because "$key 必须与 scene_manager_service.yaml 一致(生成器不得自带常数)"
    }
}

# EnterScene 第一条腿在逐段 RPC 与等待的预算之外的 Redis 往返余量(毫秒):读 location、预占频道、铸造 / CAS Lua、
# 路由失败时的回滚 Lua。口径 = cross-zone-scene-travel.md §12.2,与 scene_manager_service.yaml 的 Timeout 注释
# (11500 = 1500 + 1500 + 2000 + 5000 + 1500)是同一个数;全仓只在这里做判定。
$SceneManagerEnterSceneMarginMs = 1500

# 角色目录强读的预算(毫秒)。EnterScene 每次进场先做一次 Lookup,预算写死在 go/scene_manager/internal/svc/role_directory.go 的
# roleDirectoryLookupTimeout,不进 yaml。从源码读,不在这里另抄一份数;写法变了这里报错,不会悄悄按 0 算。
function Get-SceneManagerRoleDirectoryLookupMs {
    $source = [System.IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/scene_manager/internal/svc/role_directory.go'))
    $found = [regex]::Matches($source, '(?m)^\s*(?:const\s+)?roleDirectoryLookupTimeout\s*=\s*(\d+)\s*\*\s*time\.Millisecond\s*$')
    if ($found.Count -ne 1) {
        throw ("role_directory.go 里 roleDirectoryLookupTimeout 应恰好定义一次,写成「整数 * time.Millisecond」(实际匹配 {0} 处)" -f $found.Count)
    }
    return [long]$found[0].Groups[1].Value
}

# scene-manager 超时预算判定。$Scalars = ConvertFrom-YamlToFlatMap 的 Scalars;$KeyPrefix 对 ConfigMap 是
# 'data.scene_manager_service.yaml.',对服务 yaml 是 ''。$RoleDirectoryLookupMs 是角色目录强读的预算
# (生产判定传 Get-SceneManagerRoleDirectoryLookupMs,自检夹具传定值)。返回违例文本数组,空 = 通过。
#
# 不等式是成功路径上逐段串行的预算之和:角色目录强读 + 归属查询 + 铸造的 WAITAOF + Kafka 同步写 + Redis 往返余量。
# 少算一段,前面几段在各自上限之内却慢一点时,后面的段就被截短(2026-11-12 以前只算了归属查询与 Kafka:前置 RPC 一慢,
# 铸造的 WAITAOF 就被截短,首登与换节点回 3)。
function Get-SceneManagerTimeoutBudgetViolations {
    param(
        [Parameter(Mandatory = $true)][System.Collections.IDictionary]$Scalars,
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$KeyPrefix,
        [Parameter(Mandatory = $true)][long]$RoleDirectoryLookupMs
    )
    $violations = New-Object System.Collections.Generic.List[string]

    # go-zero(zrpc/server.go)只在 Timeout > 0 时装超时拦截器并带上 MethodTimeouts;k8s_deploy.ps1 只镜像标量 Timeout、
    # 不搬 MethodTimeouts。用它只放宽 EnterScene 时本地生效、K8s 静默退回全局值 —— 真要用,先在生成器里整块镜像
    # (Get-AuthoritativeYamlBlock)再改这里。
    $methodKeys = @($Scalars.Keys | Where-Object { $_ -like "${KeyPrefix}MethodTimeouts*" })
    if ($methodKeys.Count -gt 0) {
        $violations.Add("出现 MethodTimeouts($($methodKeys -join ', ')):k8s_deploy.ps1 不镜像它,只许用全局 Timeout")
    }

    # 四项都要显式正整数:Timeout <= 0 = 不装超时拦截器,EnterScene 应答时刻无上界;另三项 <= 0 时运行期回落默认值
    # (svc/servicecontext.go、logic/home_zone.go、config.OwnerEpochMintConfig.EffectiveWaitAOFTimeout),这里不另抄一份默认值去猜。
    $keys = @('Timeout', 'KafkaWriteTimeoutSeconds', 'HomeZoneLookupTimeoutMs', 'OwnerEpochMint.WaitAOFTimeoutMs')
    $values = @{}
    foreach ($key in $keys) {
        $raw = $Scalars["$KeyPrefix$key"]
        $parsed = [long]0
        if ($null -eq $raw -or -not [long]::TryParse([string]$raw, [ref]$parsed) -or $parsed -le 0) {
            $violations.Add("$key='$raw' 必须是正整数")
            continue
        }
        $values[$key] = $parsed
    }
    if ($RoleDirectoryLookupMs -le 0) {
        $violations.Add("RoleDirectoryLookupMs=$RoleDirectoryLookupMs 必须是正整数(go/scene_manager/internal/svc/role_directory.go 的 roleDirectoryLookupTimeout)")
    }
    if ($values.Count -eq $keys.Count -and $RoleDirectoryLookupMs -gt 0) {
        $need = $RoleDirectoryLookupMs + $values['HomeZoneLookupTimeoutMs'] + $values['OwnerEpochMint.WaitAOFTimeoutMs'] +
            $values['KafkaWriteTimeoutSeconds'] * 1000 + $SceneManagerEnterSceneMarginMs
        if ($values['Timeout'] -lt $need) {
            $violations.Add(("Timeout={0} < 角色目录强读({1}) + HomeZoneLookupTimeoutMs({2}) + OwnerEpochMint.WaitAOFTimeoutMs({3}) + KafkaWriteTimeoutSeconds({4})*1000 + {5} = {6}" -f
                    $values['Timeout'], $RoleDirectoryLookupMs, $values['HomeZoneLookupTimeoutMs'], $values['OwnerEpochMint.WaitAOFTimeoutMs'],
                    $values['KafkaWriteTimeoutSeconds'], $SceneManagerEnterSceneMarginMs, $need))
        }
    }
    return $violations.ToArray()
}

Test-Case "scene-manager 的 zrpc Timeout 必须为正、盖住角色目录强读 + 归属查询 + 铸造 WAITAOF + Kafka 同步写 + 1500ms 余量且不用 MethodTimeouts(否则前置 RPC 一慢铸造就被截短,EnterScene 的失败应答也回不到 C++ 源 scene)" {
    # 服务 yaml 与 K8s 产物各算一遍:以后谁调大 KafkaWriteTimeoutSeconds / HomeZoneLookupTimeoutMs / OwnerEpochMint.WaitAOFTimeoutMs /
    # roleDirectoryLookupTimeout 而忘了同步调 Timeout,或改用 MethodTimeouts,这里点名失败(cross-zone-scene-travel.md §12.2)。
    $roleDirectoryMs = Get-SceneManagerRoleDirectoryLookupMs
    $yamlPath = 'go/scene_manager/etc/scene_manager_service.yaml'
    $views = @(
        @{ Name = 'K8s ConfigMap go-svc-scene-manager-config'; Prefix = 'data.scene_manager_service.yaml.'
           Scalars = (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-scene-manager-config")).Scalars }
        @{ Name = $yamlPath; Prefix = ''
           Scalars = (ConvertFrom-YamlToFlatMap -Text (Get-Content -LiteralPath (Join-Path (Get-RepoRoot) $yamlPath) -Raw)).Scalars }
    )
    foreach ($v in $views) {
        $violations = @(Get-SceneManagerTimeoutBudgetViolations -Scalars $v.Scalars -KeyPrefix $v.Prefix -RoleDirectoryLookupMs $roleDirectoryMs)
        Assert-True -Condition ($violations.Count -eq 0) -Because ("{0}:{1}" -f $v.Name, ($violations -join ';'))
    }
}

Test-Case "自检:scene-manager 超时预算判定对 8000(改前值)/ 2000 / 11499 / 0 / 缺键 / WAITAOF 或角色目录调大没跟 / MethodTimeouts 报违例、对 11500 通过(守卫不得静默放行)" {
    $base = "KafkaWriteTimeoutSeconds: 5`nHomeZoneLookupTimeoutMs: 1500"
    $mint = "`nOwnerEpochMint:`n  WaitAOFTimeoutMs: 2000"
    $pass = (ConvertFrom-YamlToFlatMap -Text ("Timeout: 11500`n" + $base + $mint)).Scalars
    $got = @(Get-SceneManagerTimeoutBudgetViolations -Scalars $pass -KeyPrefix '' -RoleDirectoryLookupMs 1500)
    Assert-True -Condition ($got.Count -eq 0) -Because ("11500 = 1500 + 1500 + 2000 + 5000 + 1500 应通过,实际报:{0}" -f ($got -join ';'))
    $cases = @(
        @{ Why = '改前的 8000(漏了角色目录强读与 WAITAOF 两段)'; Text = "Timeout: 8000`n" + $base + $mint }
        @{ Why = '改前 K8s 落的 go-zero 默认 2000'; Text = "Timeout: 2000`n" + $base + $mint }
        @{ Why = '差 1ms(余量是 1500 不是 1000)'; Text = "Timeout: 11499`n" + $base + $mint }
        @{ Why = 'Timeout 0 = 不装超时拦截器'; Text = "Timeout: 0`n" + $base + $mint }
        @{ Why = '缺 Timeout 键(go-zero 会落默认 2000)'; Text = $base + $mint }
        @{ Why = 'KafkaWriteTimeoutSeconds 0(运行期回落 5s,判定不猜)'; Text = "Timeout: 11500`nKafkaWriteTimeoutSeconds: 0`nHomeZoneLookupTimeoutMs: 1500" + $mint }
        @{ Why = '缺 OwnerEpochMint.WaitAOFTimeoutMs(运行期回落缺省,判定不猜)'; Text = "Timeout: 11500`n" + $base }
        @{ Why = 'WAITAOF 调大到 2500 而 Timeout 没跟'; Text = "Timeout: 11500`n" + $base + "`nOwnerEpochMint:`n  WaitAOFTimeoutMs: 2500" }
        @{ Why = 'MethodTimeouts 只放宽 EnterScene(K8s 不镜像)'; Text = "Timeout: 11500`n" + $base + $mint + "`nMethodTimeouts:`n  - FullMethod: /scene_manager.SceneManager/EnterScene`n    Timeout: 8s" }
    )
    foreach ($c in $cases) {
        $got = @(Get-SceneManagerTimeoutBudgetViolations -Scalars (ConvertFrom-YamlToFlatMap -Text $c.Text).Scalars -KeyPrefix '' -RoleDirectoryLookupMs 1500)
        Assert-True -Condition ($got.Count -gt 0) -Because "$($c.Why) 必须报违例"
    }
    Assert-True -Condition (@(Get-SceneManagerTimeoutBudgetViolations -Scalars $pass -KeyPrefix '' -RoleDirectoryLookupMs 1501).Count -gt 0) -Because '角色目录强读调大 1ms 而 Timeout 没跟,必须报违例'
    Assert-True -Condition (@(Get-SceneManagerTimeoutBudgetViolations -Scalars $pass -KeyPrefix '' -RoleDirectoryLookupMs 0).Count -gt 0) -Because '角色目录强读读成 0 必须报违例,不能按 0 算放行'
    $prefixed = [ordered]@{
        'data.scene_manager_service.yaml.Timeout' = '11499'; 'data.scene_manager_service.yaml.KafkaWriteTimeoutSeconds' = '5'
        'data.scene_manager_service.yaml.HomeZoneLookupTimeoutMs' = '1500'; 'data.scene_manager_service.yaml.OwnerEpochMint.WaitAOFTimeoutMs' = '2000'
    }
    Assert-True -Condition (@(Get-SceneManagerTimeoutBudgetViolations -Scalars $prefixed -KeyPrefix 'data.scene_manager_service.yaml.' -RoleDirectoryLookupMs 1500).Count -gt 0) -Because "ConfigMap 前缀下的 11499 也必须报违例"
}

# login → scene-manager 的调用方超时必须 ≥ scene-manager 服务端 Timeout + 2000(上游比下游宽,与下面 C++ deadline 同一条规则)。
# 小了的话 scene-manager 还在落点 / 推路由时 login 就按失败收口、给客户端推 3023,服务端随后却可能已放行(结果未知)。
# 返回违例文本数组,空 = 通过。$LoginTimeout / $SceneManagerTimeout 是原样字符串(缺键为 $null)。
function Get-LoginSceneManagerRpcTimeoutViolations {
    param(
        [AllowNull()][object]$LoginTimeout,
        [AllowNull()][object]$SceneManagerTimeout
    )
    $login = [long]0
    $sm = [long]0
    if ($null -eq $LoginTimeout -or -not [long]::TryParse([string]$LoginTimeout, [ref]$login) -or $login -le 0) {
        return @("login SceneManagerRpc.Timeout='$LoginTimeout' 必须是正整数")
    }
    if ($null -eq $SceneManagerTimeout -or -not [long]::TryParse([string]$SceneManagerTimeout, [ref]$sm) -or $sm -le 0) {
        return @("scene-manager Timeout='$SceneManagerTimeout' 必须是正整数")
    }
    if ($login -lt $sm + 2000) {
        return @(("login SceneManagerRpc.Timeout={0} < scene-manager Timeout({1}) + 2000 = {2}" -f $login, $sm, ($sm + 2000)))
    }
    return @()
}

Test-Case "login 调 scene-manager 的 SceneManagerRpc.Timeout ≥ scene-manager Timeout + 2000(仓库 yaml 与 K8s 产物各算一遍)" {
    $root = Get-RepoRoot
    $loginYaml = (ConvertFrom-YamlToFlatMap -Text (Get-Content -LiteralPath (Join-Path $root 'go/login/etc/login.yaml') -Raw)).Scalars
    $smYaml = (ConvertFrom-YamlToFlatMap -Text (Get-Content -LiteralPath (Join-Path $root 'go/scene_manager/etc/scene_manager_service.yaml') -Raw)).Scalars
    $got = @(Get-LoginSceneManagerRpcTimeoutViolations -LoginTimeout $loginYaml['SceneManagerRpc.Timeout'] -SceneManagerTimeout $smYaml['Timeout'])
    Assert-True -Condition ($got.Count -eq 0) -Because ("仓库 yaml:{0}" -f ($got -join ';'))

    $loginFlat = (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-login-config')).Scalars
    $smFlat = (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-scene-manager-config')).Scalars
    $got = @(Get-LoginSceneManagerRpcTimeoutViolations -LoginTimeout $loginFlat['data.login.yaml.SceneManagerRpc.Timeout'] -SceneManagerTimeout $smFlat['data.scene_manager_service.yaml.Timeout'])
    Assert-True -Condition ($got.Count -eq 0) -Because ("K8s ConfigMap:{0}" -f ($got -join ';'))
    Assert-Equal -Expected ([string]$loginYaml['SceneManagerRpc.Timeout']) -Actual ([string]$loginFlat['data.login.yaml.SceneManagerRpc.Timeout']) -Because "login ConfigMap 的 SceneManagerRpc.Timeout 必须镜像 login.yaml(生成器不得自带常数)"
}

Test-Case "自检:login → scene-manager 超时判定对 5000 / 9999 / 0 / 缺键报违例、对 10000 通过(守卫不得静默放行)" {
    Assert-True -Condition (@(Get-LoginSceneManagerRpcTimeoutViolations -LoginTimeout '10000' -SceneManagerTimeout '8000').Count -eq 0) -Because "10000 = 8000 + 2000 应通过"
    foreach ($c in @(
            @{ Why = '改前的 5000'; Login = '5000'; Sm = '8000' }
            @{ Why = '差 1ms'; Login = '9999'; Sm = '8000' }
            @{ Why = 'login 0'; Login = '0'; Sm = '8000' }
            @{ Why = 'login 缺键'; Login = $null; Sm = '8000' }
            @{ Why = 'scene-manager 缺键'; Login = '10000'; Sm = $null }
        )) {
        Assert-True -Condition (@(Get-LoginSceneManagerRpcTimeoutViolations -LoginTimeout $c.Login -SceneManagerTimeout $c.Sm).Count -gt 0) -Because "$($c.Why) 必须报违例"
    }
}

# ─────────────────────────────────────────────────────────────────
# C++ gRPC 客户端 deadline 预算(docs/design/grpc-muduo-transport.md §16.3 / §16.4)
# ─────────────────────────────────────────────────────────────────
# 上面守的是 scene-manager 服务端 Timeout 盖住它自己的内部预算;这里守反方向:C++ deadline ≥ 目标 Go 服务的
# zrpc Timeout + 2000(上游比下游宽),以及 node ConfigMap 把 GrpcClient 块原样搬进集群。
# 判定规则只有一份,在 k8s_deploy.ps1:Get-GrpcClientDeadlineBudgetViolations(纯函数)+ Assert-GrpcClientDeadlineBudget
# (读文件、不满足即 throw,由写路径入口调用)。这里按 AST 把这组函数(名单见下)抽出来直接调用,不另抄一份判定,也不执行脚本入口
# (与 k8s_migrate_gate.tests.ps1 同一做法)。它们用到的 ConvertFrom-YamlToFlatMap 来自 deploy_capture.ps1 dot-source 的
# release_common.ps1;Assert 读 $RepoRoot,由各用例自己设。
$deadlineParseTokens = $null
$deadlineParseErrors = $null
$deadlineDeployAst = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1'), [ref]$deadlineParseTokens, [ref]$deadlineParseErrors)
if ($deadlineParseErrors.Count -gt 0) { throw "k8s_deploy.ps1 语法错误: $($deadlineParseErrors.Message -join '; ')" }
$deadlineFunctionNames = @(
    'ConvertTo-ZrpcDurationMs', 'Get-ZrpcMethodTimeouts', 'Get-GrpcClientMethodsNotCalledFromCpp',
    'Get-GrpcClientDeadlineBudgetViolations', 'Assert-GrpcClientDeadlineBudget'
)
foreach ($deadlineFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($deadlineFunctionNames -contains $deadlineFnAst.Name) {
        Set-Item -Path "Function:script:$($deadlineFnAst.Name)" -Value $deadlineFnAst.Body.GetScriptBlock()
    }
}
foreach ($deadlineFnName in $deadlineFunctionNames) {
    if (-not (Test-Path "Function:$deadlineFnName")) { throw "k8s_deploy.ps1 缺少函数 $deadlineFnName(deadline 预算守卫被删了?后续断言无意义)" }
}

# ConfigMap 拍平后的键带 data.<文件名>. 前缀;去掉它才能与服务 yaml 用同一个判定函数、同一套键名。
function ConvertTo-UnprefixedScalars {
    param(
        [Parameter(Mandatory = $true)][System.Collections.IDictionary]$Scalars,
        [Parameter(Mandatory = $true)][string]$Prefix
    )
    $out = [ordered]@{}
    foreach ($key in $Scalars.Keys) {
        if (([string]$key).StartsWith($Prefix, [System.StringComparison]::Ordinal)) {
            $out[([string]$key).Substring($Prefix.Length)] = $Scalars[$key]
        }
    }
    return $out
}

# node ConfigMap 以 readOnly 整目录挂到 /app/bin/etc,完全遮蔽镜像里的 base_deploy_config.yaml:漏搬 GrpcClient 块 =
# K8s 上所有目标落回 C++ 内置默认 10000,号段 fetchTimeout / 换图在途 TTL 跟着偏离仓库口径,且不会有任何报错。
function Assert-GrpcClientBlockMirrored {
    param(
        [Parameter(Mandatory = $true)][string]$Output,
        [Parameter(Mandatory = $true)][string]$ConfigMapName
    )
    $authoritative = (ConvertFrom-YamlToFlatMap -Text (Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'bin/etc/base_deploy_config.yaml') -Raw)).Scalars
    $expectedKeys = @($authoritative.Keys | Where-Object { $_ -like 'GrpcClient.CallDeadlineMs.*' })
    Assert-True -Condition ($expectedKeys.Count -gt 0) -Because 'bin/etc/base_deploy_config.yaml 里应当有 GrpcClient.CallDeadlineMs(本断言的前提)'
    $generated = ConvertTo-UnprefixedScalars -Scalars (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $Output -Name $ConfigMapName)).Scalars -Prefix 'data.base_deploy_config.yaml.'
    $generatedKeys = @($generated.Keys | Where-Object { $_ -like 'GrpcClient.CallDeadlineMs.*' })
    Assert-Equal -Expected ($expectedKeys -join ',') -Actual ($generatedKeys -join ',') -Because "$ConfigMapName 的 GrpcClient.CallDeadlineMs 键集合必须与权威文件逐项相同(整块搬运,不增不减)"
    foreach ($key in $expectedKeys) {
        Assert-Equal -Expected $authoritative[$key] -Actual $generated[$key] -Because "$ConfigMapName 的 $key 必须与 bin/etc/base_deploy_config.yaml 一致"
    }
}

Test-Case "C++ gRPC deadline 预算:仓库配置满足 deadline ≥ 目标 Go 服务 zrpc Timeout + 2000,六个目标(含 PlayerInbox)全部显式配置(部署门禁对当前配置放行)" {
    # 不满足时 Assert 抛出的文本就是失败原因,逐项点名是哪个目标、差多少。
    $RepoRoot = Get-RepoRoot
    Assert-GrpcClientDeadlineBudget | Out-Null
}

Test-Case "zone-up 写路径入口先过 deadline 预算门禁,之后才有任何 kubectl 写操作" {
    $okAt = $devOut.IndexOf('GrpcClient deadline budget OK')
    $firstKubectlAt = $devOut.IndexOf('[dry-run] kubectl')
    Assert-True -Condition ($okAt -ge 0) -Because 'zone-up DryRun 必须经过 Assert-GrpcClientDeadlineBudget(写路径入口门禁),否则守卫等于没挂'
    Assert-True -Condition ($firstKubectlAt -lt 0 -or $okAt -lt $firstKubectlAt) -Because '预算核对必须先于任何 kubectl 写操作,不留半截部署'
}

Test-Case "node ConfigMap 的 GrpcClient.CallDeadlineMs 逐项 == bin/etc/base_deploy_config.yaml(ConfigMap 遮蔽镜像,漏搬 = K8s 上全部落回默认 10000)" {
    Assert-GrpcClientBlockMirrored -Output $devOut -ConfigMapName 'node-config'
}

# ConfigMap 里某个内嵌文件(data: <文件名>: |)的原文,去掉块缩进。找不到即 throw(fail-closed)。
function Get-ConfigMapEmbeddedText {
    param(
        [Parameter(Mandatory = $true)][string]$Block,
        [Parameter(Mandatory = $true)][string]$FileName
    )
    $lines = ($Block -replace "`r`n", "`n") -split "`n"
    $start = -1
    for ($i = 0; $i -lt $lines.Count; $i++) {
        if ($lines[$i] -match ('^  ' + [regex]::Escape($FileName) + ':\s*\|')) { $start = $i; break }
    }
    if ($start -lt 0) { throw "ConfigMap 里找不到内嵌文件 $FileName" }
    $out = New-Object System.Collections.Generic.List[string]
    for ($i = $start + 1; $i -lt $lines.Count; $i++) {
        $line = $lines[$i]
        if ($line.Length -eq 0 -or $line -match '^\s*$') { $out.Add(''); continue }
        if (-not $line.StartsWith('    ')) { break }
        $out.Add($line.Substring(4))
    }
    return ($out -join "`n")
}

Test-Case "K8s 生成物同样满足 deadline 预算:node-config 的 GrpcClient × zone 内 go-svc ConfigMap 实际写出的 Timeout(login 镜像 login.yaml、data-service 不写)" {
    # 部署门禁比对的是服务 yaml;这里再按集群里真正生效的那份核一遍不等式,防的是生成器与门禁悄悄分家:
    # scene-manager / login 的 Timeout 镜像被改回常数(login 以前就是模板里写死 100000),或 data-service 的 ConfigMap
    # 某天写出一个服务 yaml 里没有的 Timeout(它现在不写 = go-zero 默认 2000)。ConfigMap 键改名会让 Timeout 落回
    # 默认 2000、本条反而放行 —— 那一类由上面 login / scene-manager 的「ConfigMap 值 == 服务 yaml」逐键用例兜住(查不到键即失败)。
    # 全局服务(match / 路由服)不在 zone-up 产物里,它们的 ConfigMap Timeout 由 Get-AuthoritativeScalar 镜像服务 yaml,已被上面的门禁用例覆盖。
    $deployScalars = ConvertTo-UnprefixedScalars -Scalars (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'node-config')).Scalars -Prefix 'data.base_deploy_config.yaml.'
    $targets = [ordered]@{}
    foreach ($t in @(
        @{ Target = 'SceneManagerNodeService'; ConfigMap = 'go-svc-scene-manager-config'; Prefix = 'data.scene_manager_service.yaml.'; File = 'scene_manager_service.yaml' }
        @{ Target = 'LoginNodeService';        ConfigMap = 'go-svc-login-config';         Prefix = 'data.login.yaml.';                File = 'login.yaml' }
        @{ Target = 'DataServiceNodeService';  ConfigMap = 'go-svc-data-service-config';  Prefix = 'data.data_service.yaml.';         File = 'data_service.yaml' }
        @{ Target = 'PlayerStoreNodeService';  ConfigMap = 'go-svc-db-config';            Prefix = 'data.db.yaml.';                   File = 'db.yaml' }
    )) {
        $block = Select-ManifestByName -Output $devOut -Name $t.ConfigMap
        $flat = ConvertTo-FlatManifest -Block $block
        $targets[$t.Target] = @{ Source = "K8s ConfigMap $($t.ConfigMap)"; Scalars = (ConvertTo-UnprefixedScalars -Scalars $flat.Scalars -Prefix $t.Prefix) }
        # go/db 的 ConfigMap 写了存盘接口的 MethodTimeouts:与部署门禁同样逐条核对,解析的是 ConfigMap 里真正生效的那份文本,
        # 登记为「C++ 不调用」的方法才可以高于 deadline。
        $embedded = Get-ConfigMapEmbeddedText -Block $block -FileName $t.File
        if ($embedded -match '(?m)^MethodTimeouts\s*:') {
            $targets[$t.Target]['MethodTimeouts'] = @(Get-ZrpcMethodTimeouts -Text $embedded)
            $notCalled = Get-GrpcClientMethodsNotCalledFromCpp
            if ($notCalled.Contains($t.Target)) { $targets[$t.Target]['MethodsNotCalledFromCpp'] = @($notCalled[$t.Target]) }
        }
    }
    $violations = @(Get-GrpcClientDeadlineBudgetViolations -DeployScalars $deployScalars -Targets $targets)
    Assert-True -Condition ($violations.Count -eq 0) -Because ("K8s 生成物违例:{0}" -f ($violations -join ';'))
}

Test-Case "自检:deadline 预算判定对 修复前的 2500 / 差 1ms / 缺席 / 0 / 非数字 / 服务端 Timeout 0 / 非数字 报违例并点名目标,对等号边界通过(守卫不得静默放行)" {
    $check = {
        param([string]$DeployText, [string]$ServiceText)
        $targets = [ordered]@{
            DataServiceNodeService = @{ Source = 'fixture/data_service.yaml'; Scalars = (ConvertFrom-YamlToFlatMap -Text $ServiceText).Scalars }
        }
        return @(Get-GrpcClientDeadlineBudgetViolations -DeployScalars (ConvertFrom-YamlToFlatMap -Text $DeployText).Scalars -Targets $targets)
    }
    $deployWith = "GrpcClient:`n  CallDeadlineMs:`n    DataServiceNodeService: "

    $passes = @(
        @{ Why = '4000 + 未写 Timeout(go-zero 默认 2000,等号边界)'; Deploy = "${deployWith}4000"; Service = "Name: dataservice.rpc" }
        @{ Why = '10000 + Timeout 8000(等号边界)'; Deploy = "${deployWith}10000"; Service = "Timeout: 8000" }
    )
    foreach ($c in $passes) {
        $got = @(& $check $c.Deploy $c.Service)
        Assert-True -Condition ($got.Count -eq 0) -Because ("{0} 应通过,实际报:{1}" -f $c.Why, ($got -join ';'))
    }

    $violationCases = @(
        @{ Why = '修复前的仓库值 2500 + 未写 Timeout(2500 < 2000 + 2000)'; Deploy = "${deployWith}2500"; Service = "Name: dataservice.rpc" }
        @{ Why = '差 1ms(余量是 2000)'; Deploy = "${deployWith}9999"; Service = "Timeout: 8000" }
        @{ Why = 'deadline 缺席(C++ 落到内置默认,预算不能依赖隐式值)'; Deploy = "GrpcClient:`n  CallDeadlineMs:`n    EtcdNodeService: 5000"; Service = "Timeout: 1000" }
        @{ Why = 'deadline 0(C++ 忽略后按默认)'; Deploy = "${deployWith}0"; Service = "Timeout: 1000" }
        @{ Why = 'deadline 非数字'; Deploy = "${deployWith}4s"; Service = "Timeout: 1000" }
        @{ Why = '服务端 Timeout 0(go-zero 不装超时拦截器)'; Deploy = "${deployWith}10000"; Service = "Timeout: 0" }
        @{ Why = '服务端 Timeout 非数字'; Deploy = "${deployWith}10000"; Service = "Timeout: 8s" }
    )
    foreach ($c in $violationCases) {
        $got = @(& $check $c.Deploy $c.Service)
        Assert-True -Condition ($got.Count -gt 0) -Because "$($c.Why) 必须报违例"
        Assert-Match -Text $got[0] -Pattern '^DataServiceNodeService:' -Because "$($c.Why) 的违例必须点名是哪个目标"
    }
}

# go-zero 的 MethodTimeouts 能把个别方法的服务端超时单独放宽。门禁逐条核对:C++ 会调用的方法照样要满足
# 「deadline ≥ 该方法超时 + 2000」;只有登记为「C++ 不调用」的方法(Get-GrpcClientMethodsNotCalledFromCpp)可以更高。
# 2026-10-09 之前的口径是「出现 MethodTimeouts 就拒绝」,使所有写路径在入口被拒(docs/handoff/repo-layout-20261007.md §6.3)。
# 现在登记表是空的(回档 RPC 已删),这里用夹具里的方法名验判定逻辑。
Test-Case "自检:MethodTimeouts 逐条核对,C++ 会调用的方法必须在预算内,登记为 C++ 不调用的方法才可以更高(守卫不得静默放行)" {
    $check = {
        param([string]$Deadline, [string]$ServiceText, [string[]]$NotCalledFromCpp = @(), [switch]$OmitParsedEntries)
        $target = @{
            Source                  = 'fixture/data_service.yaml'
            Scalars                 = (ConvertFrom-YamlToFlatMap -Text $ServiceText).Scalars
            MethodsNotCalledFromCpp = $NotCalledFromCpp
        }
        if (-not $OmitParsedEntries) { $target['MethodTimeouts'] = @(Get-ZrpcMethodTimeouts -Text $ServiceText) }
        $deployText = "GrpcClient:`n  CallDeadlineMs:`n    DataServiceNodeService: $Deadline"
        return @(Get-GrpcClientDeadlineBudgetViolations -DeployScalars (ConvertFrom-YamlToFlatMap -Text $deployText).Scalars -Targets ([ordered]@{ DataServiceNodeService = $target }))
    }
    $allocate = '/data_service.DataService/AllocateIdSegment'
    $opsOnly = '/data_service.DataService/OpsOnlyMethod'
    $block = {
        param([string[]]$Lines)
        return "MethodTimeouts:`n" + ($Lines -join "`n")
    }
    $entry = { param([string]$Method, [string]$Timeout) return "  - FullMethod: $Method`n    Timeout: $Timeout" }

    $passes = @(
        @{ Why = '等号边界:8s + 2000 = 10000'; Deadline = '10000'; Service = (& $block (& $entry $allocate '8s')) }
        @{ Why = '小数时长不多算:16.1s 恰好是 16100,加 2000 等于 18100'; Deadline = '18100'; Service = (& $block (& $entry $allocate '16.1s')) }
        @{ Why = '逐方法超时比全局默认还短'; Deadline = '4000'; Service = (& $block (& $entry $allocate '500ms')) }
        @{ Why = '登记为 C++ 不调用的方法可以远高于 deadline'; Deadline = '4000'; Service = (& $block (& $entry $opsOnly '14400s')); NotCalled = @($opsOnly) }
        @{ Why = '豁免只放行登记的那一条,另一条照常在预算内'; Deadline = '10000'; Service = (& $block @((& $entry $opsOnly '300s'), (& $entry $allocate '8s'))); NotCalled = @($opsOnly) }
        @{ Why = '显式空表 MethodTimeouts: []'; Deadline = '4000'; Service = 'MethodTimeouts: []' }
        @{ Why = '键名小写(go-zero 配置键不分大小写)且在预算内'; Deadline = '10000'; Service = "methodTimeouts:`n  - fullMethod: $allocate`n    timeout: 8s" }
    )
    foreach ($c in $passes) {
        $notCalled = if ($c.ContainsKey('NotCalled')) { $c.NotCalled } else { @() }
        $got = @(& $check $c.Deadline $c.Service $notCalled)
        Assert-True -Condition ($got.Count -eq 0) -Because ("{0} 应通过,实际报:{1}" -f $c.Why, ($got -join ';'))
    }

    $violationCases = @(
        @{ Why = '差 1ms(8s + 2000 > 9999)'; Deadline = '9999'; Service = (& $block (& $entry $allocate '8s')); Pattern = 'AllocateIdSegment 8s' }
        @{ Why = '运维方法没登记豁免就不放行,并提示登记到哪'; Deadline = '4000'; Service = (& $block (& $entry $opsOnly '300s')); Pattern = 'OpsOnlyMethod 300s.*Get-GrpcClientMethodsNotCalledFromCpp' }
        @{ Why = '登记的是别的方法,这一条不沾光'; Deadline = '4000'; Service = (& $block (& $entry $allocate '300s')); NotCalled = @($opsOnly); Pattern = 'AllocateIdSegment 300s' }
        @{ Why = '豁免逐字匹配,大小写不同不算(go-zero 按 FullMethod 原样查表)'; Deadline = '4000'; Service = (& $block (& $entry $opsOnly '300s')); NotCalled = @($opsOnly.ToLowerInvariant()); Pattern = 'OpsOnlyMethod 300s' }
        @{ Why = 'Timeout 是裸数字(go-zero 加载配置时直接报错,几乎一定是把毫秒写错了地方)'; Deadline = '10000'; Service = (& $block (& $entry $allocate '8000')); Pattern = "AllocateIdSegment 的 Timeout='8000' 解析不了" }
        @{ Why = 'Timeout 为 0'; Deadline = '10000'; Service = (& $block (& $entry $allocate '0s')); Pattern = '解析不了' }
        @{ Why = 'Timeout 单位大写(Go 不认)'; Deadline = '10000'; Service = (& $block (& $entry $allocate '8S')); Pattern = '解析不了' }
        @{ Why = 'FullMethod 不是 /包.服务/方法'; Deadline = '10000'; Service = (& $block (& $entry 'AllocateIdSegment' '1s')); Pattern = "FullMethod='AllocateIdSegment' 不是" }
        @{ Why = '键名小写同样被核到(否则换个大小写就绕过门禁)'; Deadline = '4000'; Service = "methodTimeouts:`n  - fullMethod: $allocate`n    timeout: 300s"; Pattern = 'AllocateIdSegment 300s' }
        @{ Why = '豁免不跳过全局 Timeout 的核对'; Deadline = '9999'; Service = ("Timeout: 8000`n" + (& $block (& $entry $opsOnly '300s'))); NotCalled = @($opsOnly); Pattern = 'Timeout 8000 \+ 2000 = 10000' }
        @{ Why = '豁免只免比大小,不免格式:豁免条目的超时写坏了也要报'; Deadline = '4000'; Service = (& $block (& $entry $opsOnly 'abc')); NotCalled = @($opsOnly); Pattern = "OpsOnlyMethod 的 Timeout='abc' 解析不了" }
        @{ Why = '豁免条目的超时是裸数字同样要报'; Deadline = '4000'; Service = (& $block (& $entry $opsOnly '3600')); NotCalled = @($opsOnly); Pattern = "OpsOnlyMethod 的 Timeout='3600' 解析不了" }
        @{ Why = '有这个键却一条也没有(键后什么都没写)'; Deadline = '4000'; Service = "MethodTimeouts:`nName: x"; Pattern = '有 MethodTimeouts 键却没有解析出任何条目' }
    )
    foreach ($c in $violationCases) {
        $notCalled = if ($c.ContainsKey('NotCalled')) { $c.NotCalled } else { @() }
        $got = @(& $check $c.Deadline $c.Service $notCalled)
        Assert-True -Condition ($got.Count -gt 0) -Because "$($c.Why) 必须报违例"
        Assert-Match -Text $got[0] -Pattern '^DataServiceNodeService:' -Because "$($c.Why) 的违例必须点名是哪个目标"
        Assert-Match -Text ($got -join "`n") -Pattern $c.Pattern -Because "$($c.Why) 的违例必须说清是哪一条、为什么"
    }

    # 服务 yaml 里明明有 MethodTimeouts,调用方却没把逐方法解析结果交进来:不能当作没有,必须拒绝。
    $got = @(& $check '10000' (& $block (& $entry $allocate '8s')) @() -OmitParsedEntries)
    Assert-True -Condition ($got.Count -gt 0) -Because '有 MethodTimeouts 却没给逐方法解析结果必须报违例'
    Assert-Match -Text $got[0] -Pattern '^DataServiceNodeService:.*没有拿到逐方法的解析结果' -Because '违例要说明缺的是逐方法解析结果'
    $got = @(& $check '10000' "methodTimeouts: [{FullMethod: $allocate, Timeout: 1h}]" @() -OmitParsedEntries)
    Assert-True -Condition ($got.Count -gt 0) -Because '键名小写时同样要认出「有 MethodTimeouts 却没给逐方法解析结果」(go-zero 的键不分大小写)'
    Assert-Match -Text $got[0] -Pattern '^DataServiceNodeService:.*没有拿到逐方法的解析结果' -Because '小写键的违例同样要说明缺的是逐方法解析结果'

    # 下面三种是「两套解析对不上」的情形,直接喂构造值(绕开 Get-ZrpcMethodTimeouts,它自己会先 throw)。
    $deployScalars = (ConvertFrom-YamlToFlatMap -Text "GrpcClient:`n  CallDeadlineMs:`n    DataServiceNodeService: 4000").Scalars
    $violationsFor = {
        param([string]$ServiceText, [object[]]$Entries)
        $target = @{
            Source                  = 'fixture/data_service.yaml'
            Scalars                 = (ConvertFrom-YamlToFlatMap -Text $ServiceText).Scalars
            MethodTimeouts          = $Entries
            MethodsNotCalledFromCpp = @($opsOnly)
        }
        return @(Get-GrpcClientDeadlineBudgetViolations -DeployScalars $deployScalars -Targets ([ordered]@{ DataServiceNodeService = $target }))
    }

    # 条数对不上(解析器漏读 / 调用方传错文件)。
    $got = @(& $violationsFor (& $block @((& $entry $opsOnly '300s'), (& $entry $allocate '300s'))) @(@{ FullMethod = $opsOnly; Timeout = '300s' }))
    Assert-True -Condition ($got.Count -gt 0) -Because '解析出 1 条而拍平表里有 2 条必须报违例(否则漏掉的那条 AllocateIdSegment 300s 就被放过了)'
    Assert-Match -Text $got[0] -Pattern '解析出 1 条,拍平表里数到 2 条' -Because '违例要给出两边的条数'

    # 交进来了逐方法条目,拍平表里却没有这个键:条目不能因此不被核对。
    $got = @(& $violationsFor 'Name: x' @(@{ FullMethod = $allocate; Timeout = '300s' }))
    Assert-True -Condition ($got.Count -gt 0) -Because '有逐方法条目而拍平表里没有 MethodTimeouts 键必须报违例(不能让这条 300s 不经核对)'
    Assert-Match -Text $got[0] -Pattern '解析出 1 条,拍平表里数到 0 条' -Because '违例要给出两边的条数'

    # 带引号的键 + 流式写法:拍平表认得出键、数不出条目,解析结果也是 0 条。0 == 0 不能算通过
    # (go-zero 走完整的 YAML 解析,这张表在服务端照常生效;评审时抓到的误放)。
    $flowText = "`"MethodTimeouts`": [{FullMethod: $allocate, Timeout: 1h}]"
    $got = @(& $violationsFor $flowText @())
    Assert-True -Condition ($got.Count -gt 0) -Because '有 MethodTimeouts 键、两边都数出 0 条、值又不是 [] 时必须报违例,不能当成空表放行'
    Assert-Match -Text $got[0] -Pattern '有 MethodTimeouts 键却没有解析出任何条目' -Because '违例要说明是有键却读不出条目'
}

Test-Case "自检:Get-ZrpcMethodTimeouts 读得出块式写法的每一条,读不懂的一律 throw(不拿读错的表去核预算)" {
    $text = @(
        'Name: dataservice.rpc'
        'MethodTimeouts:  # 逐方法超时'
        '  - FullMethod: /a.B/One   # 行尾注释'
        '    Timeout: 300s'
        ''
        '  # 两个键的先后顺序可以反过来,值可以带引号'
        '  - Timeout: "1m30s"'
        "    FullMethod: '/a.B/Two'"
        'Redis:'
        '  Timeout: 5s'
        '  FullMethod: /not.A/Method'
    ) -join "`n"
    foreach ($variant in @($text, ($text -replace "`n", "`r`n"))) {
        $got = @(Get-ZrpcMethodTimeouts -Text $variant)
        Assert-Equal -Expected 2 -Actual $got.Count -Because '应当读出两条(LF 与 CRLF 结果相同),块在下一个顶层键 Redis 处结束'
        Assert-Equal -Expected '/a.B/One' -Actual $got[0].FullMethod -Because '第一条的方法名'
        Assert-Equal -Expected '300s' -Actual $got[0].Timeout -Because '第一条的超时(行尾注释要去掉)'
        Assert-Equal -Expected '/a.B/Two' -Actual $got[1].FullMethod -Because '第二条的方法名(引号要去掉)'
        Assert-Equal -Expected '1m30s' -Actual $got[1].Timeout -Because '第二条的超时与方法名各归各位,不能串到别的条目上'
    }

    $lower = @(Get-ZrpcMethodTimeouts -Text "methodtimeouts:`n  - fullmethod: /a.B/One`n    timeout: 1s")
    Assert-Equal -Expected '/a.B/One=1s' -Actual ("{0}={1}" -f $lower[0].FullMethod, $lower[0].Timeout) -Because '键名不分大小写(与 go-zero 的配置加载一致)'
    Assert-Equal -Expected 0 -Actual @(Get-ZrpcMethodTimeouts -Text "Name: x`nTimeout: 8000").Count -Because '没有这个键 = 空'
    Assert-Equal -Expected 0 -Actual @(Get-ZrpcMethodTimeouts -Text 'MethodTimeouts: []').Count -Because '显式空表 = 空'
    Assert-Equal -Expected 0 -Actual @(Get-ZrpcMethodTimeouts -Text '').Count -Because '空文本 = 空'
    Assert-Equal -Expected 0 -Actual @(Get-ZrpcMethodTimeouts -Text "Name: x  # 注释里提到 MethodTimeouts 不算`n# MethodTimeouts: [{FullMethod: /a.B/One, Timeout: 1h}]").Count -Because '只在注释里出现不算'

    $one = "  - FullMethod: /a.B/One`n    Timeout: 1h"
    $malformed = @(
        @{ Why = '流式写法'; Text = 'MethodTimeouts: [{FullMethod: /a.B/One, Timeout: 1s}]'; Pattern = '只认块式写法' }
        @{ Why = '条目里有未知键'; Text = "MethodTimeouts:`n  - FullMethod: /a.B/One`n    Timeout: 1s`n    Retries: 3"; Pattern = '未知键 Retries' }
        @{ Why = '同一条目里键重复'; Text = "MethodTimeouts:`n  - FullMethod: /a.B/One`n    Timeout: 1s`n    Timeout: 2s"; Pattern = 'Timeout 写了两次' }
        @{ Why = '条目缺 Timeout'; Text = "MethodTimeouts:`n  - FullMethod: /a.B/One"; Pattern = '缺 FullMethod 或 Timeout' }
        @{ Why = '条目缺 FullMethod'; Text = "MethodTimeouts:`n  - Timeout: 1s"; Pattern = '缺 FullMethod 或 Timeout' }
        @{ Why = '条目不以 - 开头'; Text = "MethodTimeouts:`n  FullMethod: /a.B/One`n  Timeout: 1s"; Pattern = "必须以 '- ' 开头" }
        @{ Why = '列表项是标量'; Text = "MethodTimeouts:`n  - just-a-string"; Pattern = '看不懂的行' }
        @{ Why = '键只有名字没有值'; Text = "MethodTimeouts:`n  - FullMethod:`n    Timeout: 1s"; Pattern = '看不懂的行' }
        @{ Why = '顶层出现两次'; Text = "MethodTimeouts:`n$one`nName: x`nMethodTimeouts:`n$one"; Pattern = '不止一次' }
        # 以下几种这里都读不出来,必须拒绝而不能当作没有这张表。除「嵌在别的键下面」外,go-zero 都会让它们照常生效
        # (它走完整的 YAML 解析);嵌套的那种在服务端并不生效,但这里不去分辨。
        @{ Why = '列表项顶格写'; Text = "MethodTimeouts:`n- FullMethod: /a.B/One`n  Timeout: 1s`nNext: 1"; Pattern = '列表项要缩进书写' }
        @{ Why = '键带双引号 + 流式写法'; Text = "Name: x`n`"MethodTimeouts`": [{`"FullMethod`": `"/a.B/One`", `"Timeout`": `"1h`"}]"; Pattern = '提到了 MethodTimeouts' }
        @{ Why = '键带单引号 + 块式写法'; Text = "'MethodTimeouts':`n$one"; Pattern = '提到了 MethodTimeouts' }
        @{ Why = '键带引号 + 顶格列表'; Text = "`"MethodTimeouts`":`n- Timeout: 1h`n  FullMethod: /a.B/One"; Pattern = '提到了 MethodTimeouts' }
        @{ Why = '整份文档统一缩进'; Text = "  Name: x`n  MethodTimeouts: [{FullMethod: /a.B/One, Timeout: 1h}]"; Pattern = '提到了 MethodTimeouts' }
        @{ Why = '嵌在别的键下面'; Text = "Outer:`n  MethodTimeouts:`n    - FullMethod: /a.B/One`n      Timeout: 1h"; Pattern = '提到了 MethodTimeouts' }
        @{ Why = '标准写法之后又用带引号的键写了一遍(YAML 里后者覆盖前者)'; Text = "MethodTimeouts:`n$one`n`"MethodTimeouts`": [{FullMethod: /a.B/Two, Timeout: 2h}]"; Pattern = '提到了 MethodTimeouts' }
        @{ Why = '标准写法之后又用大小写不同的带引号键写了一遍(go-zero 的键不分大小写,两条会归并)'; Text = "MethodTimeouts:`n$one`n`"methodTimeouts`": [{FullMethod: /a.B/Two, Timeout: 2h}]"; Pattern = '提到了 MethodTimeouts' }
        @{ Why = '整份文档写成一行流式映射 / JSON(键在行中间)'; Text = '{"Name": "x", "MethodTimeouts": [{"FullMethod": "/a.B/One", "Timeout": "1h"}]}'; Pattern = '提到了 MethodTimeouts' }
        # yaml.v2 把单独的 CR 与 NEL / LS / PS 也当换行;这里只按 LF / CRLF 切行,注释后面跟一个这样的字符,后续内容会被当成注释漏读。
        @{ Why = '行尾是单独的 CR'; Text = "Name: x # c`rMethodTimeouts:`r  - FullMethod: /a.B/One`r    Timeout: 1h`r"; Pattern = '单独的 CR 或 NEL / LS / PS' }
        @{ Why = '注释后面跟 U+2028(LS)'; Text = "Name: x # c$([char]0x2028)MethodTimeouts:`n$one"; Pattern = '单独的 CR 或 NEL / LS / PS' }
        @{ Why = '注释后面跟 U+0085(NEL)'; Text = "Name: x # c$([char]0x85)MethodTimeouts:`n$one"; Pattern = '单独的 CR 或 NEL / LS / PS' }
        @{ Why = '块内条目之间用 U+2029(PS)分隔'; Text = "MethodTimeouts:`n  - FullMethod: /a.B/One`n    Timeout: 1h # c$([char]0x2029)  - FullMethod: /a.B/Two`n    Timeout: 2h"; Pattern = '单独的 CR 或 NEL / LS / PS' }
    )
    foreach ($c in $malformed) {
        $message = ''
        try { Get-ZrpcMethodTimeouts -Text $c.Text | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern $c.Pattern -Because "$($c.Why) 必须 throw 并说清原因,不能读出一份残缺的表"
    }
}

Test-Case "自检:ConvertTo-ZrpcDurationMs 认的是 Go 时长写法的子集,换算不多算,解析不了返回空(交给调用方报违例)" {
    $expected = [ordered]@{
        '300s'      = 300000
        '3600s'     = 3600000
        '14400s'    = 14400000
        '1m30s'     = 90000
        '1h2m3s4ms' = 3723004
        '500ms'     = 500
        '1.5s'      = 1500
        '16.1s'     = 16100
        '2.007s'    = 2007
        '2h'        = 7200000
        ' 8s '      = 8000
        '0.4ms'     = 1
    }
    foreach ($text in $expected.Keys) {
        Assert-Equal -Expected $expected[$text] -Actual (ConvertTo-ZrpcDurationMs -Text $text) -Because "'$text' 的毫秒数(小数不能多算,不足 1ms 向上取整)"
    }
    $fullWidthThree = [string][char]0xFF13
    foreach ($text in @('3000', '8S', '1m30S', '1H30m', '0s', '0ms', '-5s', '+5s', '.5s', '5.s', '1e3s', '1d', '10us', '5 s', 's', '', 'abc', '5s extra', "${fullWidthThree}s", "${fullWidthThree}s5s", "5s${fullWidthThree}ms", '99999999999999999999999999h')) {
        Assert-True -Condition ($null -eq (ConvertTo-ZrpcDurationMs -Text $text)) -Because "'$text' 不是带单位的正时长(单位只认小写的 ms / s / m / h,数字只认 0-9),必须返回空而不是抛异常"
    }
}

# 部署门禁读的全部文件。两条夹具用例都把它们拷到临时目录再改,不碰仓库。
$deadlineBudgetFixtureFiles = @(
    'bin/etc/base_deploy_config.yaml'
    'go/scene_manager/etc/scene_manager_service.yaml'
    'go/data_service/etc/data_service.yaml'
    'go/client_rpc_router/etc/client_rpc_router.yaml'
    'go/match/etc/match_service.yaml'
    'go/login/etc/login.yaml'
    # 第六个目标(玩家收件箱,docs/design/player-inbox-service.md §1.4):门禁同样读它的服务 yaml,缺了副本就是「找不到文件」。
    'go/player_inbox/etc/player_inbox.yaml'
    # 第七个目标(玩家存盘):门禁同样读 go/db 的服务 yaml。
    'go/db/etc/db.yaml'
    # 第八、九个目标(邮件、内容安全):门禁同样读 mail / content_guard 的服务 yaml。
    'go/mail/etc/mail.yaml'
    'go/content_guard/etc/content_guard.yaml'
    # 第十个目标(好友,scene 送好友外观赠礼前查好友与拉黑):门禁同样读 friend 的服务 yaml。
    'go/friend/etc/friend.yaml'
)

Test-Case "负向:DataService deadline 退回修复前的 2500 时部署门禁必须 throw 并只点名该项(夹具是临时目录里的配置副本,不碰仓库)" {
    $tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('grpc-deadline-budget-' + [guid]::NewGuid().ToString('N'))
    try {
        foreach ($rel in $deadlineBudgetFixtureFiles) {
            $dst = Join-Path $tempRoot $rel
            New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dst) | Out-Null
            Copy-Item -LiteralPath (Join-Path (Get-RepoRoot) $rel) -Destination $dst
        }
        $deployCopy = Join-Path $tempRoot 'bin/etc/base_deploy_config.yaml'
        $original = Get-Content -LiteralPath $deployCopy -Raw
        $mutated = [regex]::Replace($original, '(?m)^(\s+DataServiceNodeService:\s*)\d+', '${1}2500')
        Assert-True -Condition ($mutated -ne $original) -Because '夹具必须真的把 DataServiceNodeService 改成 2500,否则下面的负向断言是空转'
        [System.IO.File]::WriteAllText($deployCopy, $mutated, [System.Text.UTF8Encoding]::new($false))

        $RepoRoot = $tempRoot
        $message = ''
        try { Assert-GrpcClientDeadlineBudget | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '拒绝部署' -Because '预算不成立必须拒绝部署,不能只打警告'
        Assert-Match -Text $message -Pattern 'DataServiceNodeService:C\+\+ deadline 2500 < .*go-zero 默认 2000.* = 4000' -Because '错误必须点名目标、实际值与按 go-zero 默认 2000 算出的下限 4000'
        Assert-NotMatch -Text $message -Pattern 'SceneManagerNodeService|ClientRpcRouterNodeService|MatchNodeService|LoginNodeService|PlayerInboxNodeService' -Because '其余五项仍满足,只点名不满足的那一项'
    }
    finally {
        Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case "负向:给 C++ 会调用的 AllocateIdSegment 配一条超预算的 MethodTimeouts,或把这张表写坏,部署门禁都必须 throw(夹具是临时目录里的配置副本,不碰仓库)" {
    $tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('grpc-deadline-method-timeouts-' + [guid]::NewGuid().ToString('N'))
    try {
        foreach ($rel in $deadlineBudgetFixtureFiles) {
            $dst = Join-Path $tempRoot $rel
            New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dst) | Out-Null
            Copy-Item -LiteralPath (Join-Path (Get-RepoRoot) $rel) -Destination $dst
        }
        # 把副本里的 deadline 钉成 4000:本用例验的是判定逻辑,不该随仓库里这个值的调整变红。
        $deployCopy = Join-Path $tempRoot 'bin/etc/base_deploy_config.yaml'
        $deployText = Get-Content -LiteralPath $deployCopy -Raw
        Assert-Match -Text $deployText -Pattern '(?m)^\s+DataServiceNodeService:\s*\d+' -Because '夹具前提:base_deploy_config.yaml 里要有 DataServiceNodeService 的 deadline'
        [System.IO.File]::WriteAllText($deployCopy, [regex]::Replace($deployText, '(?m)^(\s+DataServiceNodeService:\s*)\d+', '${1}4000'), [System.Text.UTF8Encoding]::new($false))

        $serviceCopy = Join-Path $tempRoot 'go/data_service/etc/data_service.yaml'
        # 正式配置已有 GM 回收的 MethodTimeouts。仅在副本中移走完整顶层段，下面每个场景再写一份独立的表。
        $fixtureLines = [System.Collections.Generic.List[string]]::new()
        $skipMethodTimeouts = $false
        foreach ($line in ((Get-Content -LiteralPath $serviceCopy -Raw) -split "`r?`n")) {
            if ($line -match '^MethodTimeouts[ \t]*:') { $skipMethodTimeouts = $true; continue }
            if ($skipMethodTimeouts -and $line -match '^[^ \t#]') { $skipMethodTimeouts = $false }
            if (-not $skipMethodTimeouts) { $fixtureLines.Add($line) }
        }
        $original = ($fixtureLines -join "`n").TrimEnd()
        Assert-NotMatch -Text $original -Pattern '(?mi)^MethodTimeouts[ \t]*:' -Because '夹具必须先移除原表，避免与各场景追加的表重复'
        [System.IO.File]::WriteAllText($serviceCopy, $original, [System.Text.UTF8Encoding]::new($false))
        $RepoRoot = $tempRoot

        # 前提:副本不改就该放行。否则下面几条负向断言分不清是谁造成的失败。
        Assert-GrpcClientDeadlineBudget | Out-Null

        # 预算内的条目放行;登记表是空的,通过行不写豁免段。
        $withInBudget = $original + "`nMethodTimeouts:`n  - FullMethod: /data_service.DataService/AllocateIdSegment`n    Timeout: 1s`n"
        [System.IO.File]::WriteAllText($serviceCopy, $withInBudget, [System.Text.UTF8Encoding]::new($false))
        $passLine = [string](Assert-GrpcClientDeadlineBudget 6>&1 | Out-String)
        Assert-Match -Text $passLine -Pattern 'GrpcClient deadline budget OK' -Because '预算内的条目不该让门禁拒绝(夹具前提)'
        Assert-NotMatch -Text $passLine -Pattern 'AllocateIdSegment=' -Because '没登记的条目是经过 deadline 比较才通过的,不能出现在豁免清单里'

        $withAllocate = $original + "`nMethodTimeouts:`n  - FullMethod: /data_service.DataService/AllocateIdSegment`n    Timeout: 8s`n"
        [System.IO.File]::WriteAllText($serviceCopy, $withAllocate, [System.Text.UTF8Encoding]::new($false))
        $message = ''
        try { Assert-GrpcClientDeadlineBudget | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '拒绝部署' -Because 'C++ 会调用的方法被放宽到 deadline 之上必须拒绝部署'
        Assert-Match -Text $message -Pattern 'DataServiceNodeService:C\+\+ deadline 4000 < .*AllocateIdSegment 8s.*= 10000' -Because '错误必须点名目标、方法与按 8s + 2000 算出的下限'
        Assert-NotMatch -Text $message -Pattern 'SceneManagerNodeService|ClientRpcRouterNodeService|MatchNodeService|LoginNodeService|PlayerInboxNodeService|PlayerStoreNodeService' -Because '其余目标仍满足,只点名不满足的那一项'

        $withUnknownKey = $original + "`nMethodTimeouts:`n  - FullMethod: /data_service.DataService/AllocateIdSegment`n    Timeout: 1s`n    Retries: 3`n"
        [System.IO.File]::WriteAllText($serviceCopy, $withUnknownKey, [System.Text.UTF8Encoding]::new($false))
        $message = ''
        try { Assert-GrpcClientDeadlineBudget | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern 'go/data_service/etc/data_service\.yaml 的 MethodTimeouts 解析不了.*未知键 Retries' -Because '读不懂的 MethodTimeouts 必须拒绝部署并点名文件与原因,不能当作没有这张表'

        # 评审时抓到的误放:用带引号的键、流式写法,go-zero 照常生效。
        $withQuotedFlow = $original + "`n`"MethodTimeouts`": [{FullMethod: /data_service.DataService/AllocateIdSegment, Timeout: 1h}]`n"
        [System.IO.File]::WriteAllText($serviceCopy, $withQuotedFlow, [System.Text.UTF8Encoding]::new($false))
        $message = ''
        try { Assert-GrpcClientDeadlineBudget | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern 'go/data_service/etc/data_service\.yaml 的 MethodTimeouts 解析不了.*提到了 MethodTimeouts' -Because '带引号的键 + 流式写法必须拒绝部署,不能因为两套解析都读不出条目就放行'
    }
    finally {
        Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case "通过时回显按「C++ 不调用」放行的 MethodTimeouts 条目(部署的人看得到这次豁免了什么);登记表为空时不写豁免段" {
    $okLine = [string]($devOut -split "`r?`n" | Where-Object { $_ -match 'GrpcClient deadline budget OK' } | Select-Object -First 1)
    Assert-Match -Text $okLine -Pattern 'PlayerStoreNodeService' -Because '门禁通过的那一行要列出 go/db 的存盘目标'
    $table = Get-GrpcClientMethodsNotCalledFromCpp
    if ($table.Count -eq 0) {
        Assert-NotMatch -Text $okLine -Pattern 'MethodTimeouts exempt' -Because '登记表是空的,没有东西被豁免'
    }
    foreach ($target in $table.Keys) {
        foreach ($fullMethod in @($table[$target])) {
            Assert-Match -Text $okLine -Pattern ([regex]::Escape("$target $fullMethod=")) -Because "$fullMethod 在服务 yaml 里配了 MethodTimeouts 且已登记,通过时必须点名它"
        }
    }
}

Test-Case "「C++ 不调用」表名副其实:表里的方法 C++ 既不直接调用、gate 也不会按消息号转发,且每一项都对应服务 yaml 里的一条 MethodTimeouts(没有过期项)" {
    # 表里的目标 → 它的服务 yaml。新增目标时在这里补一行(与 Assert-GrpcClientDeadlineBudget 的 $targetSources 同值)。
    # 现在表里是 GM 回收的三个方法,运维直连。以后有人往表里加方法,这里立刻核它。
    $serviceYamlOf = @{ DataServiceNodeService = 'go/data_service/etc/data_service.yaml'; PlayerStoreNodeService = 'go/db/etc/db.yaml' }

    # 手写 C++ = cpp/ 下除生成物(cpp/generated,生成客户端自身的定义就在那里)与内嵌 muduo 之外的全部源码。
    $handWritten = @(Get-ChildItem -LiteralPath (Join-Path (Get-RepoRoot) 'cpp') -Recurse -File | Where-Object {
        @('.cpp', '.cc', '.h', '.hpp') -contains $_.Extension -and (($_.FullName -replace '\\', '/') -notmatch '/cpp/generated/|/muduo_windows/')
    })
    Assert-True -Condition ($handWritten.Count -gt 100) -Because "手写 C++ 源文件应当有几百个,实际只找到 $($handWritten.Count) 个(搜索范围写错了?)"

    # gate 直连模式不写任何符号:它拿客户端消息号查 gRpcMethodRegistry 再调 .sender 转发
    # (cpp/nodes/gate/handler/rpc/client_session_handler.cpp)。哪些消息号算客户端消息,由生成的 IsClientMessageId 决定。
    $registryText = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'cpp/generated/rpc/service_metadata/rpc_event_registry.cpp') -Raw
    $clientIdsFunction = [regex]::Match($registryText, '(?s)bool\s+IsClientMessageId\s*\([^)]*\)\s*\{(?<body>.*?)\r?\n\}')
    Assert-True -Condition $clientIdsFunction.Success -Because 'rpc_event_registry.cpp 里应当有 IsClientMessageId(生成器改了形状的话,本用例的「gate 会转发」判据要跟着改)'
    $clientMessageIds = @([regex]::Matches($clientIdsFunction.Groups['body'].Value, '\bcase\s+(?<id>[A-Za-z_][A-Za-z0-9_]*MessageId)\s*:') | ForEach-Object { $_.Groups['id'].Value })
    Assert-True -Condition ($clientMessageIds.Count -gt 20) -Because "IsClientMessageId 里应当列着上百个客户端消息号,实际只读到 $($clientMessageIds.Count) 个(解析写错了?)"

    $namesOf = {
        param([string]$FullMethod)
        $parts = [regex]::Match($FullMethod, '^/(?:[A-Za-z_][A-Za-z0-9_]*\.)*(?<service>[A-Za-z_][A-Za-z0-9_]*)/(?<method>[A-Za-z_][A-Za-z0-9_]*)$')
        if (-not $parts.Success) { throw "全方法名不是 /包.服务/方法 的形状: $FullMethod" }
        return $parts.Groups['service'].Value + $parts.Groups['method'].Value
    }
    # 直接调用:生成客户端的符号 Send<服务><方法> / Send<服务><方法>Erased,或它的消息号常量。
    $findDirectUses = {
        param([string]$FullMethod)
        $name = & $namesOf $FullMethod
        $symbol = '\b(?:Send' + $name + '(?:Erased)?|' + $name + 'MessageId)\b'
        return @($handWritten | Select-String -Pattern $symbol -CaseSensitive | ForEach-Object { "{0}:{1}" -f ($_.Path -replace '\\', '/'), $_.LineNumber })
    }
    $isForwardedByGate = { param([string]$FullMethod) return ($clientMessageIds -ccontains ((& $namesOf $FullMethod) + 'MessageId')) }

    # 正向对照:两种调用形态各拿一个已知会被调用的方法验一遍。搜不到它们,说明搜索本身坏了,下面的「搜不到」不能算证据。
    Assert-True -Condition (@(& $findDirectUses '/data_service.DataService/AllocateIdSegment').Count -gt 0) -Because '搜索必须能找到已知的直接调用 SendDataServiceAllocateIdSegment(scene 的号段领取),否则本用例的结论无效'
    Assert-True -Condition (& $isForwardedByGate '/loginpb.ClientPlayerLogin/Login') -Because 'Login 是 gate 直连模式按消息号转发的客户端消息,必须被判成「C++ 会调用」,否则本用例对这种调用形态是瞎的'
    Assert-True -Condition (-not (& $isForwardedByGate '/data_service.DataService/AllocateIdSegment')) -Because 'AllocateIdSegment 不是客户端消息,gate 不转发它(反向对照:判据不能把所有方法都判成会转发)'

    $table = Get-GrpcClientMethodsNotCalledFromCpp
    foreach ($target in $table.Keys) {
        Assert-True -Condition $serviceYamlOf.ContainsKey($target) -Because "本用例不认识目标 ${target}:在 `$serviceYamlOf 里补上它的服务 yaml"
        $configured = @(Get-ZrpcMethodTimeouts -Text (Get-Content -LiteralPath (Join-Path (Get-RepoRoot) $serviceYamlOf[$target]) -Raw) | ForEach-Object { [string]$_.FullMethod })
        foreach ($fullMethod in @($table[$target])) {
            $uses = @(& $findDirectUses $fullMethod)
            Assert-True -Condition ($uses.Count -eq 0) -Because ("{0} 登记为 C++ 不调用,但手写 C++ 里出现了它的生成客户端符号或消息号:{1}。C++ 一旦调用它,就必须满足 deadline ≥ 该方法超时 + 2000,不能再豁免" -f $fullMethod, ($uses -join ', '))
            Assert-True -Condition (-not (& $isForwardedByGate $fullMethod)) -Because "$fullMethod 登记为 C++ 不调用,但它的消息号列在 IsClientMessageId 里:gate 直连模式会按消息号把它转发给目标服务,不能豁免"
            Assert-True -Condition ($configured -ccontains $fullMethod) -Because "$fullMethod 登记在表里,但 $($serviceYamlOf[$target]) 的 MethodTimeouts 里没有这一条:过期的豁免要删掉,免得将来给它配长超时时无人复核"
        }
    }
}

Test-Case "node ConfigMap 的 GateTokenSecret 写空串,gate 必须经 Secret gate-token 拿 MMORPG_GATE_TOKEN_SECRET(否则 gate 在 prod 运行模式下拒绝启动)" {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "node-config")
    Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath 'data.base_deploy_config.yaml.GateTokenSecret') -ceq '') -Because '密钥明文不进 ConfigMap,config.cpp 用环境变量覆盖 yaml'
    $gate = Select-WorkloadSecretDoc -Output $devOut -Name 'gate' -Label 'dev gate'
    Assert-WorkloadSecretEnvRef -Doc $gate -SecretName 'gate-token' -Label 'dev gate'
}

Test-Case "node ConfigMap 的 NodeTTLSeconds 必须与 bin/etc 权威值一致" {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "node-config")
    $v = Get-FlatValue -Flat $flat -KeyPath 'data.base_deploy_config.yaml.Etcd.NodeTTLSeconds'
    $authoritative = Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Etcd.NodeTTLSeconds'
    Assert-Equal -Expected $authoritative -Actual $v -Because "生成器写死一个数,改 bin/etc 时 K8s 上的节点就悄悄用着旧值"
}

Test-Case "NodeTTLSeconds 的一半里必须容得下两次换 etcd 连接" {
    # 续约满 kUnansweredLimit 没有应答才换连接,而且只在每 KeepaliveInterval 一次的续约里检查。
    # 按两次算:第一次换到的,可能还是没来得及被 Service 摘掉的那个坏成员。
    $header = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'cpp/libs/engine/core/node/system/etcd/muduo_etcd_transport.h') -Raw -Encoding utf8
    $match = [regex]::Match($header, '(?m)^\s*static constexpr std::chrono::milliseconds kUnansweredLimit\{(?<ms>\d+)\};')
    Assert-True -Condition $match.Success -Because 'muduo_etcd_transport.h 里要有常量 kUnansweredLimit;换了写法就同步改这里'
    $limitSeconds = [int]$match.Groups['ms'].Value / 1000
    $ttlSeconds = [int](Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Etcd.NodeTTLSeconds')
    $intervalSeconds = [int](Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Etcd.KeepaliveInterval')
    $recoverySeconds = $intervalSeconds + 2 * ($limitSeconds + $intervalSeconds)
    Assert-True -Condition ($ttlSeconds / 2 -gt $recoverySeconds) -Because "半个租约(${ttlSeconds}s / 2)没有续约应答,C++ 节点就进入「身份不确认」;一个 etcd 成员坏掉,换两次连接最久要 ${recoverySeconds}s,不该走到那一步"
}

Test-Case "node ConfigMap 必须带 GateMaxConnections(缺了等于 gate 无连接数上限)" {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "node-config")
    $v = Get-FlatValue -Flat $flat -KeyPath 'data.base_deploy_config.yaml.GateMaxConnections'
    $authoritative = Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'GateMaxConnections'
    Assert-Equal -Expected $authoritative -Actual $v -Because "0/缺失 = 不限,而 gate 是唯一对公网开放的端口"
    Assert-True -Condition ([uint64]$v -gt 0) -Because "仓库默认/K8s 部署必须启用连接上限;0 只允许显式 dev/test 本地运行"
    Assert-True -Condition ([uint64]$v -le 131071) -Because "session id 低 17 位回绕;超过安全容量会让碰撞检查永久自旋"
}

Test-Case "db ConfigMap 的 AuditOutbox 与 data-service 的 Kafka 段同源;node ConfigMap 不再写 AuditTopicGeneration" {
    # 审计 topic 的有效名 = `<基名>_g<世代号>`。2026-11-12 起 go/db 的审计发件箱转发是 transaction_log / player_snapshot
    # 唯一的生产者(docs/design/player-audit-outbox.md §7),data-service 是唯一的消费者,topic 名是两边唯一的会合点 ——
    # 世代号或基名分家不报任何错:生产者往一个没人消费的 topic 写,30 天保留期一到就静默没了。
    $dbFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-db-config")
    $dsFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-data-service-config")
    foreach ($key in @('TopicGeneration', 'TransactionLogTopic', 'SnapshotTopic')) {
        $produced = Get-FlatValue -Flat $dbFlat -KeyPath "data.db.yaml.AuditOutbox.$key"
        $consumed = Get-FlatValue -Flat $dsFlat -KeyPath "data.data_service.yaml.Kafka.$key"
        Assert-Equal -Expected $consumed -Actual $produced -Because "生产者(go/db)与消费者(data-service)的 $key 不等 = 流水/快照写进没人消费的 topic,无任何报错"
        $authoritative = Get-EtcValue -RelativePath 'go/data_service/etc/data_service.yaml' -KeyPath "Kafka.$key"
        Assert-Equal -Expected $authoritative -Actual $produced -Because "AuditOutbox.$key 取 data-service 那份(与 kafka-topic-init 预建同源),不取 go/db/etc/db.yaml"
    }
    Assert-Equal -Expected 'kafka.mmorpg-infra:9092' -Actual (Get-FlatValue -Flat $dbFlat -KeyPath 'data.db.yaml.AuditOutbox.Brokers[0]') -Because 'go/db 的转发要连集群里的 Kafka;Brokers 为空 = 不投,发件箱只积不投'
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/db/etc/db.yaml' -KeyPath 'AuditOutbox.IntervalMs') -Actual (Get-FlatValue -Flat $dbFlat -KeyPath 'data.db.yaml.AuditOutbox.IntervalMs') -Because '转发节拍从服务 yaml 镜像,生成器不自带常数'
    # 本机配置同样要对得上:go/db/etc/db.yaml 的三项与 go/data_service/etc/data_service.yaml 相同(Go 单测也核这一条)。
    foreach ($key in @('TopicGeneration', 'TransactionLogTopic', 'SnapshotTopic')) {
        Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/data_service/etc/data_service.yaml' -KeyPath "Kafka.$key") `
            -Actual (Get-EtcValue -RelativePath 'go/db/etc/db.yaml' -KeyPath "AuditOutbox.$key") -Because "本机 go/db 与 data_service 的 $key 必须相同"
    }
    # C++ 不再直接发审计 topic(config.cpp 不读、config.proto 的字段已 reserved):node ConfigMap 与 bin/etc 都不该再写这一键。
    $nodeFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "node-config")
    Assert-True -Condition (-not $nodeFlat.Scalars.Contains('data.base_deploy_config.yaml.AuditTopicGeneration')) -Because 'node ConfigMap 不该再写 AuditTopicGeneration'
    $authoritativeNode = Get-YamlScalar -Path (Join-Path (Get-RepoRoot) 'bin/etc/base_deploy_config.yaml') -KeyPath 'AuditTopicGeneration'
    Assert-True -Condition (-not $authoritativeNode.Found) -Because 'bin/etc/base_deploy_config.yaml 不该再写 AuditTopicGeneration'
}

Test-Case "-AuditOutboxRelay paused:db ConfigMap 的 AuditOutbox.Brokers 写成空列表(不投、只积),其余键不变,并留下警告;缺省不暂停" {
    # 审计 topic 换代的「暂停转发」(docs/ops/audit-topic-generation-bump-runbook.md §2.2):go/db 见到空的 Brokers 就不起转发循环,
    # 流水与快照照常随存盘写进发件箱。暂停必须是显式参数,缺省部署绝不能把转发关掉 —— 关掉不报错,只是 GM 查不到流水。
    $paused = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-AuditOutboxRelay', 'paused'))
    Assert-Equal -Expected 0 -Actual $paused.ExitCode -Because '-AuditOutboxRelay paused 是合法取值,DryRun 必须成功'
    $pausedBlock = Select-ManifestByName -Output $paused.Output -Name "go-svc-db-config"
    Assert-Match -Text $pausedBlock -Pattern '(?m)^[ ]*AuditOutbox:[ ]*\r?\n[ ]*Brokers:[ ]*\[\][ ]*\r?$' -Because '暂停时 Brokers 必须是空列表,紧跟在 AuditOutbox: 之后'
    Assert-NotMatch -Text $pausedBlock -Pattern 'kafka\.mmorpg-infra:9092' -Because '暂停时 db 的 ConfigMap 里不该再有 Kafka 地址(go/db 连 Kafka 只有转发这一处)'
    $pausedFlat = ConvertTo-FlatManifest -Block $pausedBlock
    foreach ($key in @('TopicGeneration', 'TransactionLogTopic', 'SnapshotTopic', 'IntervalMs')) {
        Assert-Equal -Expected (Get-FlatValue -Flat (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-db-config")) -KeyPath "data.db.yaml.AuditOutbox.$key") `
            -Actual (Get-FlatValue -Flat $pausedFlat -KeyPath "data.db.yaml.AuditOutbox.$key") -Because "暂停只动 Brokers,AuditOutbox.$key 不变"
    }
    Assert-Match -Text $paused.Output -Pattern 'Audit outbox relay is PAUSED for this deploy' -Because '暂停要在部署输出里留下警告'
    Assert-NotMatch -Text $devOut -Pattern 'Audit outbox relay is PAUSED' -Because '缺省部署不暂停转发,也不该打这条警告'
    Assert-Match -Text (Select-ManifestByName -Output $devOut -Name "go-svc-db-config") -Pattern '(?m)^[ ]*AuditOutbox:[ ]*\r?\n[ ]*Brokers:[ ]*\r?\n[ ]*- "kafka\.mmorpg-infra:9092"[ ]*\r?$' -Because '缺省部署的 Brokers 是集群里的 Kafka'
}

Test-Case "node ConfigMap 不再写已退役的键:DbTaskTopicGeneration / PersistSchemaRegressionMode / PlayerStorePath / Kafka.Topics;bin/etc 同样没有" {
    # 玩家存盘只走 go/db 的 gRPC 接口(docs/design/player-save-direct-commit.md),这些键在 config.cpp 里都没有读者了。
    $nodeFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "node-config")
    foreach ($key in @('DbTaskTopicGeneration', 'PersistSchemaRegressionMode', 'PlayerStorePath')) {
        Assert-True -Condition (-not $nodeFlat.Scalars.Contains("data.base_deploy_config.yaml.$key")) -Because "node ConfigMap 不该再写 $key"
        $authoritative = Get-YamlScalar -Path (Join-Path (Get-RepoRoot) 'bin/etc/base_deploy_config.yaml') -KeyPath $key
        Assert-True -Condition (-not $authoritative.Found) -Because "bin/etc/base_deploy_config.yaml 不该再写 $key"
    }
    Assert-NotMatch -Text (Select-ManifestByName -Output $devOut -Name "node-config") -Pattern 'game-events|db_task_zone' -Because 'game-events 与 db_task topic 都已退役'
}

Test-Case "data-service 的 ControlRedis 指向控制端点(名字缓存与唤醒订阅都在这一段);旧的 NameCacheRedis / SharedRedis 不再渲染;go/db 的 ConfigMap 没有 Redis 句柄" {
    # 常驻 data_service 无条件要求 ControlRedis.Addrs(缺口第 34 条第 5 批收尾,ValidateControlRedis)。dev 不开控制集群:控制端点是核心单实例。
    $dsFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-data-service-config")
    Assert-Equal -Expected 'redis.mmorpg-infra:6379' -Actual (Get-FlatValue -Flat $dsFlat -KeyPath 'data.data_service.yaml.ControlRedis.Addrs[0]') -Because 'ControlRedis.Addrs 是必填键,缺了 data_service 起不来'
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/data_service/etc/data_service.yaml' -KeyPath 'ControlRedis.PoolSizePerNode') -Actual (Get-FlatValue -Flat $dsFlat -KeyPath 'data.data_service.yaml.ControlRedis.PoolSizePerNode') -Because '池上限镜像服务 yaml(连接总账读同一个键)'
    foreach ($key in @('NameCacheRedis', 'SharedRedis', 'MappingRedis', 'LegacyNonGlobal')) {
        Assert-Equal -Expected 0 -Actual @(Get-FlatSubtreeKeys -Flat $dsFlat -Path "data.data_service.yaml.$key").Count -Because "data-service ConfigMap 不该再写 $key"
    }
    # go/db 不连 Redis,选库调 data_service 的 GetPlayerRoute;这些键已从 go/db/internal/config 删掉,写了也没人读。
    $dbFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-db-config")
    foreach ($key in @('ServerConfig.RedisClient', 'Placement.Redis', 'Placement.Required', 'Placement.RequireRouteReady', 'LegacyNonGlobal')) {
        Assert-Equal -Expected 0 -Actual @(Get-FlatSubtreeKeys -Flat $dbFlat -Path "data.db.yaml.$key").Count -Because "go/db ConfigMap 不该再写 $key"
    }
}

Test-Case "login ConfigMap 必须带 Secrets.GateToken,且只写变量名(否则生产 login 拒绝启动);不再有 Secrets.InternalAuth" {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-login-config")
    Assert-True -Condition (-not $flat.Scalars.Contains('data.login.yaml.Secrets.InternalAuth.Env')) -Because "内部身份验签改由 gate 的 Ed25519 公钥(env MMORPG_INTERNAL_AUTH_PUBLIC_KEYS),login 的 Secrets 里不再有 InternalAuth(gate-online-identity.md §10.1)"
    Assert-Equal -Expected 'MMORPG_GATE_TOKEN_SECRET' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.login.yaml.Secrets.GateToken.Env') -Because 'gate 令牌改走 Secrets.GateToken.Env(顶层 GateTokenSecret 是不能轮换的兼容入口)'
    foreach ($key in @('data.login.yaml.Secrets.InternalAuth.Value', 'data.login.yaml.Secrets.GateToken.Value', 'data.login.yaml.GateTokenSecret')) {
        Assert-True -Condition (-not $flat.Scalars.Contains($key)) -Because "密钥明文不进 ConfigMap(不得写 $key)"
    }
}

Test-Case "db ConfigMap 必须带非空的库名白名单(否则 db 在 strict 档下拒启)" {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-db-config")
    $v = Get-FlatValue -Flat $flat -KeyPath 'data.db.yaml.ServerConfig.Database.AllowedDatabases[0]'
    Assert-True -Condition (-not [string]::IsNullOrWhiteSpace($v)) -Because "三个来源全空时 AllowlistEnforcement 默认 strict = 拒启"
}

# ─────────────────────────────────────────────────────────────────
# 2. 镜像不可变版本戳
# ─────────────────────────────────────────────────────────────────

Test-Case "生成的所有 image: 引用都不得是 latest 等可变 tag" {
    $imageLines = @([regex]::Matches($devOut, '(?m)^\s*image:\s*(?<ref>\S+)\s*$') | ForEach-Object { $_.Groups['ref'].Value })
    Assert-True -Condition ($imageLines.Count -gt 0) -Because "DryRun 输出里应当有 image: 行"
    foreach ($ref in $imageLines) {
        $tag = Get-ImageTagFromRef -ImageRef $ref
        $chk = Test-ImmutableImageTag -Tag $tag
        Assert-True -Condition $chk.Ok -Because "镜像引用 '$ref' 用了可变 tag,rollout undo 会退到同一个 digest($($chk.Reason))"
    }
}

Test-Case "显式传可变 tag 时 imagePullPolicy 必须是 Always" {
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @("-NodeImage", "ghcr.io/luyuancpp/mmorpg-node:latest"))
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档位允许可变 tag,只是要改 pullPolicy"
    Assert-Match -Text $run.Output -Pattern 'imagePullPolicy:\s*Always' -Because "可变 tag 配 IfNotPresent = 节点上有旧层就永远不拉新的"
}

Test-Case "不可变 tag 时 imagePullPolicy 是 IfNotPresent" {
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @("-NodeImage", "ghcr.io/luyuancpp/mmorpg-node:0123456789ab"))
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "基线 DryRun 应当成功"
    Assert-Match -Text $run.Output -Pattern 'imagePullPolicy:\s*IfNotPresent' -Because "内容不会变的 tag 没必要每次重拉"
}

# ─────────────────────────────────────────────────────────────────
# 3. prod 档位的密钥注入
# ─────────────────────────────────────────────────────────────────

$ProdEnv = @{
    MMORPG_GATE_TOKEN_SECRET  = 'contract-test-secret-0123456789abcdef0123'
    # 数据库口令不经部署脚本(写者、迁移 Job、route-tool 各用运维预置 Secret 里自己的身份),这里只给模板用户名。
    MMORPG_MYSQL_USER         = 'mmorpg_app'
    MMORPG_REDIS_PASSWORD     = 'contract-test-redis-pw-01'
    MMORPG_GATEWAY_DB_USER    = 'gateway_app'
    # gate 的会话身份签名私钥与验证方公钥列表(gate-online-identity.md §10.1):RFC 8032 §7.1 TEST 1 的公开测试密钥对,
    # 形状合格、两者配对;私钥是密钥(只进 Secret),公钥不是(明文进 env)。
    MMORPG_INTERNAL_AUTH_SIGNING_KEY = '9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60'
    MMORPG_INTERNAL_AUTH_PUBLIC_KEYS = 'd75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a'
    # db 库名白名单:三个来源全空时 db 在默认 strict 档下拒启。占位值由夹具换成本次地域的存档库(lib/deploy_capture.ps1)。
    MMORPG_DB_ALLOWED_DATABASES = $PlayerStoreAllowlistFixture
    # gateway 管理面口令(k8s-client-entry D91 纵深防御):非 dev 档缺失即拒绝部署;
    # 取 ≥32 位非占位串,且与上面各密钥都不同。
    MMORPG_GATEWAY_ADMIN_API_KEY = 'contract-test-gw-admin-key-0123456789abcdef'
    # login 登录排队令牌密钥(Secrets.QueueToken,G4b):staging / prod 缺省开排队,本次部署 login 时必填。
    # ≥32 位;与上面各值都不同(login 拒绝跨用途复用主密钥,部署侧对 GATE / INTERNAL_AUTH 两把同样拒绝);
    # 也不以 go/login/internal/config/secrets.go placeholderPrefixes 里的前缀开头(Go 侧按前缀判占位,比部署侧严)。
    MMORPG_LOGIN_QUEUE_TOKEN_SECRET = 'contract-test-queue-token-0123456789abcdef'
    # 观战订阅凭证密钥(docs/design/battle-spectate-tiered-fanout.md §15.7):非 dev 档部署 gate 或 match 时必填。
    # ≥32 字节、不含空白,与上面各值都不同。
    MMORPG_SPECTATE_TOKEN_SECRET = 'contract-test-spectate-token-0123456789abcdef'
    # 登录排队合入门槛的测试接缝(2026-10-15,k8s_deploy.ps1 Resolve-LoginQueueSwitch):门槛未清($script:LoginQueueMergeGateCleared
    # 为 $false)时 staging / prod 的 auto 解析为关。设为 1 只在 -DryRun 下视为门槛已清,让下面依赖「排队开」的 DryRun
    # ($prodRun、$peakStagingRun、$peakAllUpRun,以及用例 10 / 11 由本表拷贝出的 $env2)照旧拿到排队开的产物;
    # 不带 -DryRun 时 k8s_deploy.ps1 见到它就拒绝,所以它放不开任何真实部署。本文件所有部署子进程都带 -DryRun。
    # 断「门槛未清」的用例 19 / 20 与不依赖排队的 $peakProdOffRun 在各自的拷贝里显式置空。
    MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED = '1'
}
$ProdArgs = $BaseArgs + @(
    "-ReleaseProfile", "prod",
    "-SkipPreflight",
    "-NodeImage", "ghcr.io/luyuancpp/mmorpg-node:0123456789ab"
)

$prodRun = Invoke-DeployDryRun -Arguments $ProdArgs -Env $ProdEnv

Test-Case "prod 档位 + 注入环境变量时生成器可以正常出产物" {
    Assert-Equal -Expected 0 -Actual $prodRun.ExitCode -Because "注入齐全时不该失败。输出: $($prodRun.Output)"
}

Test-Case 'Pod 间加密(gate-online-identity.md §10.3):prod DryRun 没声明只告警、声明后不查集群;核对项逐项钉住;不认识的取值拒绝' {
    Assert-Match -Text $prodRun.Output -Pattern 'PodNetworkEncryption: none' -Because 'prod 档打出本次声明'
    Assert-Match -Text $prodRun.Output -Pattern 'WARNING: ReleaseProfile=prod requires pod-to-pod transparent encryption' -Because 'DryRun 没声明只告警,真部署会被拒'
    Assert-NotMatch -Text $devOut -Pattern 'requires pod-to-pod transparent encryption' -Because 'dev 档不要求 Pod 间加密'
    $declared = Invoke-DeployDryRun -Arguments ($ProdArgs + @('-PodNetworkEncryption', 'cilium-wireguard')) -Env $ProdEnv
    Assert-Equal -Expected 0 -Actual $declared.ExitCode -Because "声明后 DryRun 照常出产物。输出: $($declared.Output)"
    Assert-Match -Text $declared.Output -Pattern '\[dry-run\] pod network encryption check skipped \(no cluster access\): cilium-wireguard' -Because 'DryRun 不查集群'

    # 核对项在 lib/pod_network_encryption.ps1(部署前检与 k8s_netpol_probe.ps1 共用);逐节点公钥的判定由 k8s_netpol_probe.tests.ps1 钉住。
    $deployText = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1'))
    Assert-Match -Text $deployText -Pattern '(?m)^\. \(Join-Path \(Join-Path \$ScriptDir "lib"\) "pod_network_encryption\.ps1"\)' -Because '部署脚本 dot-source 加密核对库'
    Assert-Match -Text $deployText -Pattern 'Get-PodNetworkEncryptionClusterProblems -Mode \$mode' -Because '部署前检走共用的集群核对(开关 + 每个节点的公钥)'
    . (Join-Path (Join-Path (Get-ToolsScriptsDir) 'lib') 'pod_network_encryption.ps1')
    $cilium = Get-PodNetworkEncryptionProbe -Mode 'cilium-wireguard'
    Assert-Equal -Expected 'get configmap cilium-config -n kube-system -o jsonpath={.data.enable-wireguard}' -Actual ($cilium.Args -join ' ') -Because 'Cilium 的 WireGuard 开关在 kube-system/cilium-config'
    Assert-Equal -Expected 'true' -Actual $cilium.Expected -Because 'Cilium 开了透明加密时 enable-wireguard 为 "true"'
    $calico = Get-PodNetworkEncryptionProbe -Mode 'calico-wireguard'
    Assert-Equal -Expected 'get felixconfiguration default -o jsonpath={.spec.wireguardEnabled}' -Actual ($calico.Args -join ' ') -Because 'Calico 的 WireGuard 开关在 FelixConfiguration default'
    Assert-Equal -Expected 'true' -Actual $calico.Expected -Because 'Calico 开了透明加密时 wireguardEnabled 为 true'

    $bad = Invoke-DeployDryRun -Arguments $ProdArgs -Env ($ProdEnv + @{ MMORPG_POD_NETWORK_ENCRYPTION = 'ipsec' })
    Assert-True -Condition ($bad.ExitCode -ne 0) -Because '环境变量给了不认识的加密方式必须拒绝'
    Assert-Match -Text $bad.Output -Pattern "PodNetworkEncryption 'ipsec' is not one of" -Because '报错点名取值与来源'
}

Test-Case 'data-service ConfigMap 的 RouteStore 段只写连接池与合服映射刷新周期,取值镜像服务 yaml,池按目录片数摊开' {
    $source = 'go/data_service/etc/data_service.yaml'
    # dev 缺省 K=1,池就是服务 yaml 的值;prod 是 K=64,每片一个池,按 Get-DirectoryShardPoolLimit 收窄(设计 §5.1,总账用同一条规则)。
    foreach ($case in @(@{ Label = 'dev'; Output = $devOut; LogicalShards = 1 }, @{ Label = 'prod'; Output = $prodRun.Output; LogicalShards = 64 })) {
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $case.Output -Name 'go-svc-data-service-config')
        $prefix = 'data.data_service.yaml.RouteStore'
        $keys = @(Get-FlatSubtreeKeys -Flat $flat -Path $prefix | Where-Object { $_ -cne $prefix } | Sort-Object)
        Assert-Equal -Expected ("$prefix.MaxIdleConn,$prefix.MaxOpenConn,$prefix.MergedZoneRefreshSec") -Actual ($keys -join ',') -Because "$($case.Label):映射直读全局库之后 RouteStore 只剩这三项,Mode / ReadRequiresReady / Reconcile / WaitAOF* / Publish* 都已删除"
        $expectedOpen = Get-DirectoryShardPoolLimit -Base ([int](Get-EtcValue -RelativePath $source -KeyPath 'RouteStore.MaxOpenConn')) -LogicalShards $case.LogicalShards
        $expectedIdle = [Math]::Min([int](Get-EtcValue -RelativePath $source -KeyPath 'RouteStore.MaxIdleConn'), $expectedOpen)
        Assert-Equal -Expected $expectedOpen -Actual (Get-FlatValue -Flat $flat -KeyPath "$prefix.MaxOpenConn") -Because "$($case.Label):RouteStore.MaxOpenConn 是服务 yaml 的预算按 K=$($case.LogicalShards) 摊开"
        Assert-Equal -Expected $expectedIdle -Actual (Get-FlatValue -Flat $flat -KeyPath "$prefix.MaxIdleConn") -Because "$($case.Label):RouteStore.MaxIdleConn 不超过每片上限"
        Assert-Equal -Expected (Get-EtcValue -RelativePath $source -KeyPath 'RouteStore.MergedZoneRefreshSec') -Actual (Get-FlatValue -Flat $flat -KeyPath "$prefix.MergedZoneRefreshSec") -Because "$($case.Label):RouteStore.MergedZoneRefreshSec 镜像服务 yaml"
        Assert-Equal -Expected 'tidb.invalid:4000' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.data_service.yaml.SnapshotMySQL.Host') -Because '同一明确虚构TiDB入口，不回落zone MySQL'
        Assert-Equal -Expected 'tidb' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.data_service.yaml.SnapshotMySQL.Backend') -Because '部署缺省 tidb 档，实际身份由服务启动核验'
    }
}

Test-Case "prod 档位下 db 的 ConfigMap 模板用注入的 MySQL 用户名、口令写空串不指名变量;db 不拿共享口令(写者用 runtimeConfigSecret 里的槽位账号)" {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $prodRun.Output -Name "go-svc-db-config")
    Assert-Equal -Expected $ProdEnv.MMORPG_MYSQL_USER -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.db.yaml.ServerConfig.Database.User') -Because "用户名必须来自环境变量注入(root/root 是生成器以前写死的值,在真集群上连都连不上)"
    Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath 'data.db.yaml.ServerConfig.Database.Passwd') -ceq '') -Because '口令明文不进 ConfigMap(它只是运维抄进 runtimeConfigSecret / schemaConfigSecret 的模板)'
    Assert-True -Condition (-not $flat.Scalars.Contains('data.db.yaml.MySQLPasswordEnv')) -Because 'db 的 ConfigMap 不指名口令变量:部署脚本不给任何工作负载注入数据库口令'
    $doc = Select-WorkloadSecretDoc -Output $prodRun.Output -Name 'db' -Label 'prod db'
    Assert-NotMatch -Text $doc -Pattern 'MMORPG_MYSQL_PASSWORD|mysql-auth' -Because 'db 的工作负载不拿共享数据库口令(写者用 runtimeConfigSecret 里的槽位账号)'
}

Test-Case "prod 档位下所有 ConfigMap 都不得残留占位密钥串" {
    Assert-NotMatch -Text $prodRun.Output -Pattern 'change-me' -Because "生成器自己把占位常量写进生产 ConfigMap 是本轮要根除的问题"
    Assert-NotMatch -Text $prodRun.Output -Pattern 'password:\s*"?123456"?' -Because "Java Gateway 数据源密码以前写死 123456"
}

Test-Case "prod 档位下 login / scene-manager / gateway / gate 的 gate 令牌都指向同一个变量,经同一个 Secret gate-token 注入、带同一个指纹" {
    foreach ($case in @(
        @{ Cm = 'go-svc-login-config';         Key = 'data.login.yaml.Secrets.GateToken.Env';                Expected = 'MMORPG_GATE_TOKEN_SECRET' }
        @{ Cm = 'go-svc-scene-manager-config'; Key = 'data.scene_manager_service.yaml.GateTokenSecretEnv';   Expected = 'MMORPG_GATE_TOKEN_SECRET' }
        @{ Cm = 'java-svc-gateway-config';     Key = 'data.application.yaml.gate.token-secret';              Expected = '${MMORPG_GATE_TOKEN_SECRET}' }
    )) {
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $prodRun.Output -Name $case.Cm)
        Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath $case.Key) -ceq $case.Expected) -Because "$($case.Cm) 只写对 MMORPG_GATE_TOKEN_SECRET 的引用(期望 '$($case.Expected)')"
    }
    foreach ($name in @('login', 'scene-manager', 'gateway', 'gate')) {
        $doc = Select-WorkloadSecretDoc -Output $prodRun.Output -Name $name -Label "prod $name"
        Assert-WorkloadSecretEnvRef -Doc $doc -SecretName 'gate-token' -Label "prod $name"
        Assert-WorkloadSecretHash -Doc $doc -SecretName 'gate-token' -Value $ProdEnv.MMORPG_GATE_TOKEN_SECRET -Label "prod $name"
    }
}

Test-Case "login 的 go-zero Mode:dev 档必须写且 == go/login/etc/login.yaml,prod 档必须不写(保持 pro 门禁)" {
    # 背景(2026-09-03 kind B 档实跑):dev 档密钥是占位回落,login 的 secrets 门禁只在
    # Mode=dev/test 才降级为 WARN;ConfigMap 不写 Mode 就是默认 pro → login 起来即 panic
    # "HMAC 密钥配置不合格,拒绝启动"(2026-11-10 起文案为 "HMAC secret configuration invalid; refusing to start")。
    # 修法是 dev 档写 Mode(值与 etc 权威文件一致),
    # 但 prod 档绝不能跟着写 —— 写了等于把生产的 fail-closed 门禁一起关掉。
    $devFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name "go-svc-login-config")
    $expected = Get-EtcValue -RelativePath 'go/login/etc/login.yaml' -KeyPath 'Mode'
    $actual = Get-FlatValue -Flat $devFlat -KeyPath 'data.login.yaml.Mode'
    Assert-Equal -Expected $expected -Actual $actual -Because "dev 档 login ConfigMap 的 Mode 必须与 go/login/etc/login.yaml 一致(否则 login 在 K8s 上拒启)"

    $prodFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $prodRun.Output -Name "go-svc-login-config")
    Assert-True -Condition (-not $prodFlat.Scalars.Contains('data.login.yaml.Mode')) -Because "prod 档 login ConfigMap 不得写 Mode(默认 pro 才会对占位密钥 fail-closed)"
}

# ─────────────────────────────────────────────────────────────────
# 3a. C++ 节点的 Redis 口令(缺口第 34 条第 3、6b 批:只有 scene 连 Redis)
# ─────────────────────────────────────────────────────────────────
# gate、battle 不连 Redis:工作负载里没有任何 Redis 口令环境变量与指纹。scene 读控制域口令 CONTROL_REDIS_PASSWORD(控制端点的 Secret:
# 开了控制集群是 redis-control-auth,否则核心的 redis-auth,Get-ControlRedisEndpoint)与玩家域口令 PLAYER_REDIS_PASSWORD;node-config 的
# control_redis / player_redis 都不写口令;Pod 模板带控制域配置指纹 mmorpg.io/control-redis-config-hash(模式 + 种子 + 口令,只改 Secret 也会滚动)。
# 旧的 zoneredis / scene_control_redis 段与 ZONE_REDIS_PASSWORD / SCENE_CONTROL_REDIS_PASSWORD 一律不再出现(C++ 第 3 批起不读)。
# $prodRun 经 Add-PlayerRedisDeployFixture 开了两套集群(控制集群口令是夹具值 contract-control-redis-pw-01);dev 两套都不开,控制端点是核心单实例。
# 另起 2 个 DryRun:prod 只换控制集群口令、dev 注入核心口令的 external gate + Agones scene。生成期保护与指纹函数按 AST 抽出来直接调用。
# 断言一律不回显口令值(比较用 -ceq / Contains,不用会把文本打进失败信息的 Assert-Equal / Assert-Match)。
$cppRedisFunctionNames = @('Assert-RedisPasswordYamlSafe', 'Get-InjectedSecretFingerprint', 'Sync-RedisAuthSecret', 'Get-RedisCluster',
    'Get-RedisClusterParameters', 'Get-RedisClusterTopologyFor', 'Get-RedisClusterTopology', 'Get-ControlRedisEndpoint', 'Get-ControlRedisPasswordSource',
    'Get-SharedRedisClientSource', 'Get-SharedRedisClientPassword', 'Get-SceneControlRedisEnvLines', 'Get-SceneControlRedisAnnotations', 'New-NodeControlRedisBlock')
foreach ($cppRedisFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($cppRedisFunctionNames -contains $cppRedisFnAst.Name) {
        Set-Item -Path "Function:script:$($cppRedisFnAst.Name)" -Value $cppRedisFnAst.Body.GetScriptBlock()
    }
}
foreach ($cppRedisFnName in $cppRedisFunctionNames) {
    if (-not (Test-Path "Function:$cppRedisFnName")) { throw "k8s_deploy.ps1 缺少函数 $cppRedisFnName(scene 的 Redis 口令保护 / 指纹被删了?后续断言无意义)" }
}

# k8s_deploy.ps1 里 `$script:<名字> = '<字面量>'` 的值(按 AST 读,不在测试里抄一遍)。找不到、或右边不是单个字符串字面量即 throw。
function Get-ZoneRedisScriptVar {
    param([Parameter(Mandatory = $true)][string]$Name)
    $assigns = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq "`$script:$Name" }, $true))
    if ($assigns.Count -ne 1) { throw "k8s_deploy.ps1 里 `$script:$Name 应恰好赋值 1 次,实际 $($assigns.Count) 次" }
    $value = $assigns[0].Right.Find({ param($a) $a -is [System.Management.Automation.Language.StringConstantExpressionAst] }, $true)
    if ($null -eq $value) { throw "`$script:$Name 的右边不是字符串字面量" }
    return $value.Value
}
# 核心口令 Secret 的名字 / 键、scene 认的控制域口令变量与指纹注解名。被抽出来的函数按 $script: 读它们,这里一次装好(都是常量,不用复位)。
$ZoneRedisSecretVars = [ordered]@{}
foreach ($zoneRedisVarName in @('RedisAuthSecretName', 'RedisAuthSecretKey', 'ControlRedisPasswordEnv', 'ControlRedisConfigHashAnnotation')) {
    $ZoneRedisSecretVars[$zoneRedisVarName] = Get-ZoneRedisScriptVar -Name $zoneRedisVarName
    Set-Variable -Name $zoneRedisVarName -Value $ZoneRedisSecretVars[$zoneRedisVarName] -Scope Script
}
$ControlRedisHashKey = $ZoneRedisSecretVars.ControlRedisConfigHashAnnotation
# 第 3 批前 C++ 读的两个口令变量:任何 C++ 工作负载里都不该再出现。
$RetiredCppRedisEnvNames = @('ZONE_REDIS_PASSWORD', 'SCENE_CONTROL_REDIS_PASSWORD')
# 夹具给 prod 的控制集群口令(tests/lib/deploy_capture.ps1 的 Add-PlayerRedisDeployFixture)。
$ProdControlRedisPassword = 'contract-control-redis-pw-01'

# 工作负载块里经 secretKeyRef 注入的 env:名字 → 'Secret 名/键/optional=<值>'。两种写法都认:本脚本模板的流式
# `secretKeyRef: {name: X, key: Y, optional: false}`,与 lib 模板(Get-ClientEntryEnvYaml)的块式(name / key / optional 各一行)。
# 同一个名字出现多次时只记第一次(别的密钥可能在两个容器里各有一份)。
function Get-SecretEnvRefs {
    param([Parameter(Mandatory = $true)][string]$Block)
    $text = $Block -replace "`r`n", "`n"
    $refs = [ordered]@{}
    $flow = '(?m)^[ ]*- name: (?<n>[A-Z0-9_]+)[ ]*\n[ ]+valueFrom:[ ]*\n[ ]+secretKeyRef: \{name: (?<s>[^,}\s]+), key: (?<k>[^,}\s]+), optional: (?<o>true|false)\}[ ]*$'
    $blockStyle = '(?m)^[ ]*- name: (?<n>[A-Z0-9_]+)[ ]*\n[ ]+valueFrom:[ ]*\n[ ]+secretKeyRef:[ ]*\n[ ]+name: (?<s>\S+)[ ]*\n[ ]+key: (?<k>\S+)[ ]*\n[ ]+optional: (?<o>true|false)[ ]*$'
    foreach ($pattern in @($flow, $blockStyle)) {
        foreach ($m in [regex]::Matches($text, $pattern)) {
            $name = $m.Groups['n'].Value
            if ($refs.Contains($name)) { continue }
            $refs[$name] = '{0}/{1}/optional={2}' -f $m.Groups['s'].Value, $m.Groups['k'].Value, $m.Groups['o'].Value
        }
    }
    return $refs
}

# 断言 gate / battle 的工作负载块里没有任何 Redis 口令环境变量与 Redis 指纹(缺口第 34 条第 3 批:它们不连 Redis)。
function Assert-NoCppRedisAuth {
    param([Parameter(Mandatory = $true)][string]$Block, [Parameter(Mandatory = $true)][string]$Label)
    foreach ($envName in @($RetiredCppRedisEnvNames) + @($ZoneRedisSecretVars.ControlRedisPasswordEnv, 'PLAYER_REDIS_PASSWORD')) {
        Assert-Equal -Expected 0 -Actual ([regex]::Matches($Block, "(?m)^[ ]*- name: $envName[ ]*\r?$").Count) -Because "${Label}:不连 Redis,不该注入 $envName"
    }
    Assert-NotMatch -Text $Block -Pattern 'zone-redis-auth-hash|control-redis-config-hash|player-redis-config-hash' -Because "${Label}:不连 Redis,不该带 Redis 指纹注解"
}

# 按 kind + metadata.name 取唯一一份 manifest(external 下 gate 的 StatefulSet 与 PDB 同名,Select-ManifestByName 只按名字取第一份)。
# 找不到、多于一份、或不挂 /app/bin/etc(不是 C++ 节点工作负载)一律 throw。
function Select-CppWorkloadBlock {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Output,
        [Parameter(Mandatory = $true)][string]$Kind,
        [Parameter(Mandatory = $true)][string]$Name,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $found = @(Get-ManifestBlocks -Output $Output | Where-Object {
        $_ -match ('(?m)^kind:[ ]*' + [regex]::Escape($Kind) + '[ ]*\r?$') -and $_ -match ('(?m)^  name:[ ]*' + [regex]::Escape($Name) + '[ ]*\r?$')
    })
    if ($found.Count -ne 1) { throw "${Label}:DryRun 输出里 kind=$Kind name=$Name 的 manifest 应恰好 1 份,实际 $($found.Count) 份" }
    if ($found[0] -notmatch 'mountPath: /app/bin/etc') { throw "${Label}:$Kind/$Name 不挂 /app/bin/etc,不是 C++ 节点工作负载(夹具前提)" }
    return $found[0]
}

# Pod 模板上的控制域配置指纹。没有该注解返回 $null;有则必须恰好 1 处、在某个 annotations: 段里,值是加双引号的 12 位小写十六进制,否则 throw。
function Get-ControlRedisHash {
    param(
        [Parameter(Mandatory = $true)][string]$Block,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $count = [regex]::Matches($Block, [regex]::Escape($ControlRedisHashKey)).Count
    if ($count -eq 0) { return $null }
    if ($count -ne 1) { throw "${Label}:控制域配置指纹注解应恰好 1 处,实际 $count 处" }
    $pattern = '(?m)^(?<ind>[ ]+)annotations:[ ]*\r?\n(?:\k<ind>  [a-z0-9./-]+: "[^"\r\n]*"[ ]*\r?\n)*\k<ind>  ' + [regex]::Escape($ControlRedisHashKey) + ': "(?<hash>[0-9a-f]{12})"[ ]*\r?$'
    $m = [regex]::Match($Block, $pattern)
    if (-not $m.Success) { throw "${Label}:控制域配置指纹必须在 Pod 模板的 annotations: 段里,值为加双引号的 12 位小写十六进制" }
    return $m.Groups['hash'].Value
}

# prod 只换控制集群口令,其余与 $prodRun 相同;-SkipGoSvc / -SkipJavaSvc:本次只看 C++ 节点。
$ControlRedisRotatedPassword = 'contract-control-redis-rotated-03'
$controlRedisRotEnv = @{} + $ProdEnv
$controlRedisRotEnv['MMORPG_CONTROL_REDIS_PASSWORD'] = $ControlRedisRotatedPassword
$controlRedisRotRun = Invoke-DeployDryRun -Arguments ($ProdArgs + @('-SkipGoSvc', '-SkipJavaSvc')) -Env $controlRedisRotEnv
# dev 档注入核心口令(dev 非空即采用,release_common.ps1 Resolve-InjectedSecret):控制端点是核心单实例,scene 的 CONTROL_REDIS_PASSWORD
# 引用 redis-auth。gate 走 lib 的 StatefulSet、scene 走 Agones Fleet,覆盖另外两套模板。参数同 k8s_client_entry_contract.tests.ps1 的 $ExternalArgs。
$ZoneRedisDevPassword = 'contract-test-zone-redis-dev-04'
$zoneRedisEntryRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-SceneOrchestrator', 'agones',
    '-ClientEntryMode', 'external', '-GateServiceType', 'NodePort', '-GateNodePortBase', '30000', '-ClientPublicHost', '127.0.0.1')) -Env @{ MMORPG_REDIS_PASSWORD = $ZoneRedisDevPassword }

Test-Case 'scene 的控制域口令生成期保护:未解析 / 非 dev 档为空 / 含引号、反斜杠或控制字符一律 throw 且不回显值;dev 无口令不注入;口令来源随控制端点' {
    $InfraNamespace = 'contract-infra'
    try {
        # 控制集群开着(staging / prod 必然如此):口令来自 Secret redis-control-auth,输入变量 MMORPG_CONTROL_REDIS_PASSWORD。
        $ReleaseProfile = 'prod'
        $ControlRedisMasters = 3
        $script:ControlRedisPassword = $null
        $message = ''
        try { Get-SceneControlRedisEnvLines -Indent '  ' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern ([regex]::Escape('Redis 口令未解析(MMORPG_CONTROL_REDIS_PASSWORD)')) -Because '没跑 Initialize-InjectedSecrets 就渲染 scene 必须 throw,不能把「没解析」当成「没口令」'
        $script:ControlRedisPassword = ''
        $message = ''
        try { Get-SceneControlRedisEnvLines -Indent '  ' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern ([regex]::Escape('ReleaseProfile=prod 要求 Redis 口令非空(MMORPG_CONTROL_REDIS_PASSWORD)')) -Because '非 dev 档空口令在生成期 throw(Resolve-InjectedSecret 之后的纵深防御)'
        foreach ($bad in @(
            @{ Why = '双引号'; Value = 'contract-cr"pw-0001' }
            @{ Why = '反斜杠'; Value = 'contract-cr\npw-0001' }
            @{ Why = '换行'; Value = "contract-cr`npw-0001" }
            @{ Why = '制表符'; Value = "contract-cr`tpw-0001" }
        )) {
            $script:ControlRedisPassword = $bad.Value
            $message = ''
            try { Get-SceneControlRedisEnvLines -Indent '  ' | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern '含双引号、反斜杠、换行或其它控制字符' -Because "$($bad.Why):字符集不合格必须 throw"
            Assert-True -Condition (-not $message.Contains($bad.Value)) -Because "$($bad.Why):拒绝路径只点变量名,不回显口令值"
        }
        $script:ControlRedisPassword = 'contract-cr-pw-0001'
        $lines = (@(Get-SceneControlRedisEnvLines -Indent '      ') -join "`n")
        Assert-Equal -Expected ('redis-control-auth/password/optional=false') -Actual (Get-SecretEnvRefs -Block $lines)[$ZoneRedisSecretVars.ControlRedisPasswordEnv] -Because '控制集群开着:CONTROL_REDIS_PASSWORD 引用 Secret redis-control-auth,不写 optional: true'
        Assert-True -Condition (-not $lines.Contains($script:ControlRedisPassword)) -Because 'env 行只引用 Secret,不出现口令明文'
        $clusterHash = [string](Get-SceneControlRedisAnnotations)[$ControlRedisHashKey]
        Assert-Match -Text $clusterHash -Pattern '^[0-9a-f]{12}$' -Because '指纹是 12 位小写十六进制(Get-InjectedSecretFingerprint)'
        $script:ControlRedisPassword = 'contract-cr-pw-0002'
        Assert-True -Condition ([string](Get-SceneControlRedisAnnotations)[$ControlRedisHashKey] -ne $clusterHash) -Because '口令变了指纹必须变,否则只换 Secret 不会滚动 scene'

        # 控制集群没开(只有 dev):控制端点是核心单实例,口令来自 Secret redis-auth。
        $ReleaseProfile = 'dev'
        $ControlRedisMasters = 0
        $script:RedisPassword = ''
        Assert-Equal -Expected 0 -Actual @(Get-SceneControlRedisEnvLines -Indent '  ').Count -Because 'dev 无口令:不注入口令环境变量(Redis 不开 requirepass)'
        $devHash = [string](Get-SceneControlRedisAnnotations)[$ControlRedisHashKey]
        Assert-Match -Text $devHash -Pattern '^[0-9a-f]{12}$' -Because '指纹恒有:模式与种子同样是输入,换端点也要滚动 scene'
        $script:RedisPassword = 'contract-core-pw-0003'
        $lines = (@(Get-SceneControlRedisEnvLines -Indent '      ') -join "`n")
        Assert-Equal -Expected ('{0}/{1}/optional=false' -f $ZoneRedisSecretVars.RedisAuthSecretName, $ZoneRedisSecretVars.RedisAuthSecretKey) -Actual (Get-SecretEnvRefs -Block $lines)[$ZoneRedisSecretVars.ControlRedisPasswordEnv] -Because '控制端点是核心:CONTROL_REDIS_PASSWORD 引用 Secret redis-auth'
        $script:RedisPassword = $null
        $message = ''
        try { Get-SceneControlRedisEnvLines -Indent '  ' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern ([regex]::Escape('Redis 口令未解析(MMORPG_REDIS_PASSWORD)')) -Because '控制端点是核心时同样不把「没解析」当成「没口令」'
    }
    finally {
        Remove-Variable -Name RedisPassword, ControlRedisPassword -Scope Script -ErrorAction SilentlyContinue
    }
}

Test-Case 'C++ Redis 口令(prod,两套集群开着):node-config 写 control_redis(集群种子)与 player_redis,不写口令也没有旧段;gate 不连 Redis;scene 的两个口令经 Secret 注入、带控制域配置指纹' {
    Assert-Equal -Expected 0 -Actual $prodRun.ExitCode -Because "prod 基线 DryRun 应当成功。输出: $($prodRun.Output)"
    $nodeConfig = Select-ManifestByName -Output $prodRun.Output -Name 'node-config'
    $flat = ConvertTo-FlatManifest -Block $nodeConfig
    Assert-Equal -Expected 'cluster' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.game_config.yaml.control_redis.mode') -Because 'staging / prod 的控制域在 redis-control 集群上'
    Assert-Equal -Expected 'redis-control-0.mmorpg-infra:6379' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.game_config.yaml.control_redis.seeds[0]') -Because '种子固定序号 0、1、2 的 Service'
    Assert-Equal -Expected '' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.game_config.yaml.control_redis.password') -Because '口令不进 ConfigMap:scene 经 CONTROL_REDIS_PASSWORD 拿值(config.cpp 用环境变量覆盖 yaml)'
    Assert-Equal -Expected 'cluster' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.game_config.yaml.player_redis.mode') -Because '玩家域在 redis-player 集群上(开控制集群必须同时开玩家域集群)'
    foreach ($retired in @('zoneredis', 'scene_control_redis')) {
        Assert-Equal -Expected 0 -Actual @($flat.Scalars.Keys | Where-Object { ([string]$_).StartsWith("data.game_config.yaml.$retired.", [System.StringComparison]::Ordinal) }).Count -Because "旧段 $retired 第 3 批起 C++ 不读,不再渲染"
    }
    foreach ($value in @($ProdEnv.MMORPG_REDIS_PASSWORD, $ProdControlRedisPassword)) {
        Assert-True -Condition (-not $nodeConfig.Contains($value)) -Because 'node-config 里不得出现口令明文'
    }
    $gate = Select-CppWorkloadBlock -Output $prodRun.Output -Kind 'Deployment' -Name 'gate' -Label 'prod gate'
    Assert-NoCppRedisAuth -Block $gate -Label 'prod gate'
    # gate 的注解段:sidecar 指纹、本角色读的工作负载密钥指纹(gate 令牌与观战凭证)、抓取注解,没有任何 Redis 指纹。
    $gateWorkloadSecretLines = Get-CppRoleWorkloadSecretHashLines -Role 'gate' -Indent '        '
    Assert-Match -Text $gate -Pattern ('(?m)^      annotations:[ ]*\r?\n        mmorpg\.io/cpp-log-sidecar-config-hash: "[0-9a-f]{12}"[ ]*\r?\n' + $gateWorkloadSecretLines + '(?:        prometheus\.io/(?:scrape|port|path): "[^"]*"[ ]*\r?\n){3}      labels:') -Because 'gate 的指纹同在 Pod 模板的一个 annotations 段:sidecar 在前、gate 的工作负载密钥其次,没有 Redis 指纹'
    $scene = Select-CppWorkloadBlock -Output $prodRun.Output -Kind 'Deployment' -Name 'scene' -Label 'prod scene'
    $refs = Get-SecretEnvRefs -Block $scene
    Assert-Equal -Expected 'redis-control-auth/password/optional=false' -Actual $refs[$ZoneRedisSecretVars.ControlRedisPasswordEnv] -Because 'scene 的控制域口令来自控制集群的 Secret,不写 optional: true'
    Assert-Equal -Expected 'redis-player-auth/password/optional=false' -Actual $refs['PLAYER_REDIS_PASSWORD'] -Because 'scene 的玩家域口令来自玩家域集群的 Secret'
    foreach ($envName in $RetiredCppRedisEnvNames) {
        Assert-Equal -Expected 0 -Actual ([regex]::Matches($scene, "(?m)^[ ]*- name: $envName[ ]*\r?$").Count) -Because "scene 不再注入 $envName"
    }
    Assert-Match -Text (Get-ControlRedisHash -Block $scene -Label 'prod scene') -Pattern '^[0-9a-f]{12}$' -Because 'scene 带控制域配置指纹(C++ 只在启动时读 control_redis 与口令)'
    Assert-Match -Text $scene -Pattern ('(?m)^      annotations:[ ]*\r?\n        mmorpg\.io/cpp-log-sidecar-config-hash: "[0-9a-f]{12}"[ ]*\r?\n        ' + [regex]::Escape($ControlRedisHashKey) + ': "[0-9a-f]{12}"[ ]*\r?\n        mmorpg\.io/player-redis-config-hash: "[0-9a-f]{12}"[ ]*\r?\n(?:        prometheus\.io/(?:scrape|port|path): "[^"]*"[ ]*\r?\n){3}      labels:') -Because 'scene 的注解段:sidecar、控制域配置指纹、玩家域配置指纹、抓取注解,同在一个 annotations 段'
    foreach ($value in @($ProdEnv.MMORPG_REDIS_PASSWORD, $ProdControlRedisPassword)) {
        Assert-True -Condition (-not $scene.Contains($value)) -Because 'scene 工作负载里只有 Secret 引用与指纹,不出现口令明文'
    }
    # 控制集群口令的本 namespace 副本:DryRun 只打一行隐去值的意图,而且先于 scene(secretKeyRef 不是 optional)。
    $secretLine = [regex]::Match($prodRun.Output, '(?m)^\[dry-run\] kubectl apply -n mmorpg-zone-contract-test -f -   # Secret redis-control-auth \(key password; value hidden\)')
    $sceneAt = [regex]::Match($prodRun.Output, '(?m)^kind: Deployment[ ]*\r?\nmetadata:[ ]*\r?\n  name: scene[ ]*\r?$')
    Assert-True -Condition ($secretLine.Success -and $sceneAt.Success -and $secretLine.Index -lt $sceneAt.Index) -Because 'zone namespace 的 Secret redis-control-auth 必须先于 scene 落地,否则 Pod 停在 CreateContainerConfigError'
}

Test-Case 'C++ Redis 口令契约:scene 认的变量名 == config.cpp 读的环境变量;核心服务端与两套集群的口令出自各自 Secret 的 password 键' {
    $configCpp = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'cpp/libs/engine/config/config.cpp') -Raw -Encoding utf8
    foreach ($envName in @($ZoneRedisSecretVars.ControlRedisPasswordEnv, 'PLAYER_REDIS_PASSWORD')) {
        Assert-Match -Text $configCpp -Pattern ('GetNonEmptyEnv\("' + [regex]::Escape($envName) + '"\)') -Because "C++ 必须认 $envName,否则 K8s 注入的口令没人读、scene 拿着 yaml 里的空串不发 AUTH,全线 NOAUTH"
    }
    foreach ($envName in $RetiredCppRedisEnvNames) {
        Assert-NotMatch -Text $configCpp -Pattern ('GetNonEmptyEnv\("' + [regex]::Escape($envName) + '"\)') -Because "$envName 第 3 批起不再读,部署脚本也不再注入"
    }
    $redisYaml = (Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/infra/redis.yaml') -Raw -Encoding utf8) -replace "`r`n", "`n"
    $serverRef = '(?m)^[ ]+- name: REDIS_PASSWORD[ ]*\n[ ]+valueFrom:[ ]*\n[ ]+secretKeyRef:[ ]*\n[ ]+name: ' + [regex]::Escape($ZoneRedisSecretVars.RedisAuthSecretName) + '[ ]*\n[ ]+key: ' + [regex]::Escape($ZoneRedisSecretVars.RedisAuthSecretKey) + '[ ]*$'
    Assert-Match -Text $redisYaml -Pattern $serverRef -Because '核心服务端的 --requirepass 与控制端点是核心时客户端拿的口令出自同一个 Secret 的同一个键'
    $clusterYaml = (Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/infra/redis-cluster.yaml') -Raw -Encoding utf8) -replace "`r`n", "`n"
    Assert-Match -Text $clusterYaml -Pattern '(?m)^[ ]+- name: REDIS_PASSWORD[ ]*\n[ ]+valueFrom:[ ]*\n[ ]+secretKeyRef:[ ]*\n[ ]+name: __REDIS_CLUSTER_AUTH_SECRET__[ ]*\n[ ]+key: password[ ]*$' -Because '集群节点的口令出自本集群的 Secret(redis-player-auth / redis-control-auth)的 password 键,与客户端同源'
}

Test-Case 'Sync-RedisAuthSecret:口令非空 → Apply-InjectedSecret 建 redis-auth(键 password,不回显值);空串 → 删残留;未解析 → throw,不当成「没口令」去删' {
    # 被抽出的函数按动态作用域找命令:这里的两个替身只记调用,不起 kubectl。
    $calls = [System.Collections.Generic.List[string]]::new()
    function Invoke-Kubectl { [CmdletBinding()] param([string[]]$Args, [switch]$AllowFailure) $calls.Add('kubectl ' + ($Args -join ' ')) }
    function Apply-InjectedSecret {
        param([string]$Namespace, [string]$Name, [string]$Key, [string]$Value, [string]$AppLabel)
        $calls.Add("secret ns=$Namespace name=$Name key=$Key app=$AppLabel value-length=$($Value.Length)")
        $script:SyncedRedisPassword = $Value
    }
    try {
        $script:RedisPassword = $null
        $message = ''
        try { Sync-RedisAuthSecret -Namespace 'contract-ns' } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '共享 Redis 口令未解析' -Because '没跑 Initialize-InjectedSecrets 时不能把「没解析」当成「没口令」去删 Secret'
        Assert-Equal -Expected 0 -Actual $calls.Count -Because '未解析时什么都不做'

        $script:RedisPassword = ''
        Sync-RedisAuthSecret -Namespace 'contract-ns'
        Assert-Equal -Expected ("kubectl delete secret {0} -n contract-ns --ignore-not-found" -f $ZoneRedisSecretVars.RedisAuthSecretName) -Actual ($calls -join ' | ') -Because 'dev 无口令:删掉残留,服务端以无口令启动、客户端也不引用它'

        $calls.Clear()
        $script:RedisPassword = 'contract-sync-redis-pw-07'
        Sync-RedisAuthSecret -Namespace 'contract-ns'
        Assert-Equal -Expected ("secret ns=contract-ns name={0} key={1} app=redis value-length={2}" -f $ZoneRedisSecretVars.RedisAuthSecretName, $ZoneRedisSecretVars.RedisAuthSecretKey, $script:RedisPassword.Length) -Actual ($calls -join ' | ') -Because '口令非空:经 Apply-InjectedSecret 建或更新(DryRun 只打隐去值的一行),不删'
        Assert-True -Condition ($script:SyncedRedisPassword -ceq $script:RedisPassword) -Because 'Secret 里写的就是注入的口令'
    }
    finally {
        Remove-Variable -Name RedisPassword, SyncedRedisPassword -Scope Script -ErrorAction SilentlyContinue
    }
}

Test-Case 'C++ Prometheus 出口(-CppMetricsPort 缺省 9400):gate / scene 的 Deployment 与 scene Fleet 都带 MMORPG_METRICS_PORT、metrics 容器端口与 prometheus.io/* 抓取注解' {
    $cases = @(
        @{ Label = 'dev gate Deployment'; Block = (Select-CppWorkloadBlock -Output $devOut -Kind 'Deployment' -Name 'gate' -Label 'dev gate') },
        @{ Label = 'dev scene Deployment'; Block = (Select-CppWorkloadBlock -Output $devOut -Kind 'Deployment' -Name 'scene' -Label 'dev scene') },
        @{ Label = 'dev scene Fleet'; Block = (Select-CppWorkloadBlock -Output $agonesOut -Kind 'Fleet' -Name 'scene' -Label 'dev scene Fleet') }
    )
    foreach ($case in $cases) {
        $block = $case.Block -replace "`r`n", "`n"
        Assert-Match -Text $block -Pattern '- name: MMORPG_METRICS_PORT\s+value: "9400"' -Because "$($case.Label):进程按这个变量开 /metrics(cpp/libs/engine/core/metrics/metrics_http_exporter.h)"
        Assert-Match -Text $block -Pattern 'containerPort: 9400\s+name: metrics' -Because "$($case.Label):声明 metrics 容器端口"
        Assert-Match -Text $block -Pattern 'prometheus\.io/scrape: "true"' -Because "$($case.Label):与 Go 服务同一套抓取注解"
        Assert-Match -Text $block -Pattern 'prometheus\.io/port: "9400"' -Because "$($case.Label):抓取端口与 env 同值"
        Assert-Match -Text $block -Pattern 'prometheus\.io/path: "/metrics"' -Because "$($case.Label):出口只认 GET /metrics"
    }
}

Test-Case 'C++ Redis 口令(dev 基线,不注入):control_redis 指向核心单实例,scene 不注入口令,gate 不连 Redis,注解段按角色,残留 Secret 被删' {
    # 跑测进程不设 MMORPG_REDIS_PASSWORD(CI 与本机约定同全文件的 dev 基线);设了的话下面会红,而不是静默放过。
    foreach ($case in @(@{ Label = 'dev Deployment'; Output = $devOut }, @{ Label = 'dev Agones'; Output = $agonesOut })) {
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $case.Output -Name 'node-config')
        Assert-Equal -Expected 'standalone' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.game_config.yaml.control_redis.mode') -Because "$($case.Label):dev 不开控制集群,控制端点是核心单实例"
        Assert-Equal -Expected 'redis.mmorpg-infra:6379' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.game_config.yaml.control_redis.seeds[0]') -Because "$($case.Label):核心单实例的地址"
        Assert-Equal -Expected 0 -Actual @($flat.Scalars.Keys | Where-Object { ([string]$_).StartsWith('data.game_config.yaml.player_redis', [System.StringComparison]::Ordinal) }).Count -Because "$($case.Label):没开玩家域集群,player_redis 整段不写 = 整体沿用 control_redis"
        foreach ($envName in @($RetiredCppRedisEnvNames) + @($ZoneRedisSecretVars.ControlRedisPasswordEnv)) {
            Assert-NotMatch -Text $case.Output -Pattern ([regex]::Escape("name: $envName")) -Because "$($case.Label):口令为空时不注入 $envName"
        }
        Assert-NotMatch -Text $case.Output -Pattern 'zone-redis-auth-hash' -Because "$($case.Label):旧的 zone Redis 指纹不再出现"
        Assert-Match -Text $case.Output -Pattern ('(?m)^\[dry-run\] kubectl delete secret ' + [regex]::Escape($ZoneRedisSecretVars.RedisAuthSecretName) + ' -n mmorpg-zone-contract-test --ignore-not-found\s*$') -Because "$($case.Label):不粘滞:以前带口令部署过留下的 Secret 副本要删掉"
    }
    $gate = Select-CppWorkloadBlock -Output $devOut -Kind 'Deployment' -Name 'gate' -Label 'dev gate'
    Assert-NoCppRedisAuth -Block $gate -Label 'dev gate'
    # gate 读 gate 令牌与观战凭证:dev 档的回落值同样经 Secret 注入,所以这两条指纹在 dev 也有,跟在 sidecar 指纹之后。
    $gateWorkloadSecretLines = Get-CppRoleWorkloadSecretHashLines -Role 'gate' -Indent '        '
    Assert-Match -Text $gate -Pattern ('(?m)^    metadata:[ ]*\r?\n      annotations:[ ]*\r?\n        mmorpg\.io/cpp-log-sidecar-config-hash: "[0-9a-f]{12}"[ ]*\r?\n' + $gateWorkloadSecretLines + '(?:        prometheus\.io/(?:scrape|port|path): "[^"]*"[ ]*\r?\n){3}      labels:[ ]*\r?\n        app: gate[ ]*\r?$') -Because 'Deployment 模板的注解段由 New-CppPodAnnotationBlock 渲染:gate 不连 Redis,只有 sidecar 指纹、gate 的两条工作负载密钥指纹,其后是 -CppMetricsPort 的三条抓取注解'
    $fleet = Select-CppWorkloadBlock -Output $agonesOut -Kind 'Fleet' -Name 'scene' -Label 'dev scene Fleet'
    Assert-Match -Text $fleet -Pattern ('(?m)^        metadata:[ ]*\r?\n          annotations:[ ]*\r?\n            mmorpg\.io/cpp-log-sidecar-config-hash: "[0-9a-f]{12}"[ ]*\r?\n            ' + [regex]::Escape($ControlRedisHashKey) + ': "[0-9a-f]{12}"[ ]*\r?\n(?:            prometheus\.io/(?:scrape|port|path): "[^"]*"[ ]*\r?\n){3}          labels:[ ]*\r?\n            app: scene[ ]*\r?$') -Because 'Fleet 模板的 scene 注解段:sidecar 指纹、控制域配置指纹(恒有)、抓取注解(Pod 模板 metadata 子键在第 10 列)'
}

Test-Case '控制集群口令换了,scene 的控制域指纹跟着变(只改 Secret 也会滚动),gate 不受影响,node-config 逐字不变' {
    Assert-Equal -Expected 0 -Actual $controlRedisRotRun.ExitCode -Because "只换控制集群口令的 prod DryRun 应当成功。输出: $($controlRedisRotRun.Output)"
    $rotatedConfig = Select-ManifestByName -Output $controlRedisRotRun.Output -Name 'node-config'
    Assert-True -Condition (-not $rotatedConfig.Contains($ControlRedisRotatedPassword)) -Because 'node-config 里不得出现新口令明文'
    Assert-True -Condition (($rotatedConfig -replace "`r`n", "`n") -ceq ((Select-ManifestByName -Output $prodRun.Output -Name 'node-config') -replace "`r`n", "`n")) -Because '只换口令时 node-config 与换之前逐字相同:滚动只能来自 Pod 模板上的指纹'
    $rotatedScene = Select-CppWorkloadBlock -Output $controlRedisRotRun.Output -Kind 'Deployment' -Name 'scene' -Label '换口令 scene'
    $baselineScene = Select-CppWorkloadBlock -Output $prodRun.Output -Kind 'Deployment' -Name 'scene' -Label 'prod scene'
    $rotated = Get-ControlRedisHash -Block $rotatedScene -Label '换口令 scene'
    $baseline = Get-ControlRedisHash -Block $baselineScene -Label 'prod scene'
    Assert-True -Condition ($null -ne $rotated -and $rotated -ne $baseline) -Because "scene:口令变了指纹必须变(两者都是 $baseline),否则只改 Secret 不会滚动,scene 一直拿旧口令"
    $sidecarPattern = 'mmorpg\.io/cpp-log-sidecar-config-hash: "(?<h>[0-9a-f]{12})"'
    Assert-Equal -Expected ([regex]::Match($baselineScene, $sidecarPattern).Groups['h'].Value) -Actual ([regex]::Match($rotatedScene, $sidecarPattern).Groups['h'].Value) -Because 'sidecar 配置没变,它的指纹不该跟着口令变(两条注解各管各的输入)'
    $rotatedGate = Select-CppWorkloadBlock -Output $controlRedisRotRun.Output -Kind 'Deployment' -Name 'gate' -Label '换口令 gate'
    $baselineGate = Select-CppWorkloadBlock -Output $prodRun.Output -Kind 'Deployment' -Name 'gate' -Label 'prod gate'
    Assert-True -Condition (($rotatedGate -replace "`r`n", "`n") -ceq ($baselineGate -replace "`r`n", "`n")) -Because 'gate 不连 Redis:换控制集群口令不该改动 gate 的模板(改了就会无谓地滚动 gate、踢人)'
}

Test-Case 'C++ Redis 口令(dev 档注入核心口令):external gate StatefulSet(lib 模板)不连 Redis;Agones scene Fleet 的 CONTROL_REDIS_PASSWORD 引用核心的 redis-auth、带指纹' {
    Assert-Equal -Expected 0 -Actual $zoneRedisEntryRun.ExitCode -Because "external + Agones 的 dev DryRun 应当成功。输出: $($zoneRedisEntryRun.Output)"
    $nodeConfig = Select-ManifestByName -Output $zoneRedisEntryRun.Output -Name 'node-config'
    Assert-True -Condition (-not $nodeConfig.Contains($ZoneRedisDevPassword)) -Because 'node-config 里不得出现口令明文'
    $gate = Select-CppWorkloadBlock -Output $zoneRedisEntryRun.Output -Kind 'StatefulSet' -Name 'gate' -Label 'dev 注入 StatefulSet/gate'
    Assert-NoCppRedisAuth -Block $gate -Label 'dev 注入 StatefulSet/gate'
    $fleet = Select-CppWorkloadBlock -Output $zoneRedisEntryRun.Output -Kind 'Fleet' -Name 'scene' -Label 'dev 注入 Fleet/scene'
    Assert-Equal -Expected ('{0}/{1}/optional=false' -f $ZoneRedisSecretVars.RedisAuthSecretName, $ZoneRedisSecretVars.RedisAuthSecretKey) -Actual (Get-SecretEnvRefs -Block $fleet)[$ZoneRedisSecretVars.ControlRedisPasswordEnv] -Because 'dev 没开控制集群:控制端点是核心单实例,scene 的控制域口令引用 redis-auth'
    Assert-Match -Text (Get-ControlRedisHash -Block $fleet -Label 'dev 注入 Fleet/scene') -Pattern '^[0-9a-f]{12}$' -Because 'scene 带控制域配置指纹'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($fleet, '(?m)^[ ]+annotations:[ ]*\r?$').Count) -Because '一个 Pod 模板只能有一个 annotations: 段'
    foreach ($block in @($gate, $fleet)) {
        Assert-True -Condition (-not $block.Contains($ZoneRedisDevPassword)) -Because '工作负载里不出现口令明文'
    }
}

Test-Case 'prod 不读 MMORPG_REDIS_PASSWORD(核心单实例不部署,缺口第 34 条第 6b-2 批):为空照样出产物;控制集群口令为空仍在任何写操作之前拒绝' {
    $env2 = @{} + $ProdEnv
    $env2['MMORPG_REDIS_PASSWORD'] = ''
    $run = Invoke-DeployDryRun -Arguments $ProdArgs -Env $env2
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "staging / prod 的两个域都在 Redis Cluster 上,不要求核心口令。输出: $($run.Output)"
    Assert-NotMatch -Text $run.Output -Pattern '要求从环境变量 MMORPG_REDIS_PASSWORD' -Because '不读这个变量'
    $env3 = @{} + $ProdEnv
    $env3['MMORPG_CONTROL_REDIS_PASSWORD'] = ''
    $denied = Invoke-DeployDryRun -Arguments $ProdArgs -Env $env3
    Assert-True -Condition ($denied.ExitCode -ne 0) -Because "控制集群开着,空口令必须阻断。输出: $($denied.Output)"
    Assert-Match -Text $denied.Output -Pattern 'ReleaseProfile=prod 要求从环境变量 MMORPG_CONTROL_REDIS_PASSWORD' -Because '错误必须点名缺哪个环境变量,且说清是注入缺失'
    Assert-NotMatch -Text $denied.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
    Assert-NotMatch -Text $denied.Output -Pattern ([regex]::Escape($ControlRedisHashKey)) -Because '被拒时不该渲染出任何 C++ 工作负载'
}

Test-Case '负向:Redis 口令含双引号时在任何写操作之前拒绝,只点变量名不回显值(dev 的核心口令、prod 的控制集群口令)' {
    $badPassword = 'contract-test-zone"redis-05'
    foreach ($case in @(
            @{ Label = 'dev 核心'; Args = $BaseArgs; Env = @{ MMORPG_REDIS_PASSWORD = $badPassword }; EnvName = 'MMORPG_REDIS_PASSWORD' }
            @{ Label = 'prod 控制集群'; Args = $ProdArgs; Env = (@{} + $ProdEnv + @{ MMORPG_CONTROL_REDIS_PASSWORD = $badPassword }); EnvName = 'MMORPG_CONTROL_REDIS_PASSWORD' }
        )) {
        $run = Invoke-DeployDryRun -Arguments $case.Args -Env $case.Env
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "$($case.Label):口令含双引号必须阻断:口令要原样交给 redis-server 与各语言的客户端配置,会被转义改写"
        Assert-Match -Text $run.Output -Pattern '含双引号、反斜杠、换行或其它控制字符' -Because "$($case.Label):错误要说清是字符集问题"
        Assert-Match -Text $run.Output -Pattern $case.EnvName -Because "$($case.Label):错误要点名变量"
        Assert-True -Condition (-not ([string]$run.Output).Contains($badPassword)) -Because "$($case.Label):拒绝路径不回显口令值"
        Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because "$($case.Label):字符集检查在 Initialize-InjectedSecrets 里,先于任何写操作"
    }
}

# ─────────────────────────────────────────────────────────────────
# 3b. 削峰(G4b:docs/handoff/launch-readiness-20261013/spec_G4b.md §2、§6):gateway 限流(Lua 脚本 RedisRateLimitStore,2026-11-05 起不再用 Bucket4j)/ login 登录排队
# ─────────────────────────────────────────────────────────────────
# k8s_deploy.ps1 按 -ReleaseProfile 生成:dev 两项都关(产物与 G4b 之前逐字相同),staging / prod 两项都开;阈值只有一份
# ($script:PeakShavingLaunchTier,全部待压测确认)。-GatewayRateLimit / -LoginQueue 取 auto|on|off(auto = 跟随档位),
# off 只用于止血与基线压测。复用上面的 $devOut(dev 缺省)与 $prodRun(prod 缺省),另起 11 个 DryRun 子进程:下面 6 个,
# 用例 10 一个、用例 11 两个、用例 19 / 20 各一个在用例里起。部署子进程一律带 -DryRun($BaseArgs / $ProdArgs 已带),不碰任何集群。
# 2026-10-15 起排队还要过合入门槛(k8s_deploy.ps1 的 $script:LoginQueueMergeGateCleared):未清时任何档位都不开排队。下面断「排队开」
# 的 DryRun 经 $ProdEnv 或显式给的 MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED=1(只在 -DryRun 生效的测试接缝)视为门槛已清;门槛本身见用例 19–22。
# 计划行与警告是 Show-PeakShavingPlan 打的英文原文;警告只断开头不含空格的「[PeakShaving]Xxx=yyy」一段
# (Write-Warning 可能在空格处折行,同下文 MySQL 连接总账、gateway 管理面口令两节的说明)。
$PeakNodeImage = 'ghcr.io/luyuancpp/mmorpg-node:0123456789ab'
$peakStagingRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-ReleaseProfile', 'staging', '-SkipPreflight', '-NodeImage', $PeakNodeImage)) -Env $ProdEnv
# 两项都显式关,排队密钥置空:关排队时不该要求它。拷贝用 @{} + 再按键赋值(+ 合并同名键会抛异常)。
$peakProdOffEnv = @{} + $ProdEnv
$peakProdOffEnv['MMORPG_LOGIN_QUEUE_TOKEN_SECRET'] = ''
# 显式 off 不依赖排队开,不带合入门槛的测试接缝:顺带覆盖「门槛未清 + 显式 off」仍打原来的 LoginQueue=off 警告(用例 9)。
$peakProdOffEnv['MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED'] = ''
$peakProdOffRun = Invoke-DeployDryRun -Arguments ($ProdArgs + @('-GatewayRateLimit', 'off', '-LoginQueue', 'off')) -Env $peakProdOffEnv
# dev 档显式开两项(联调用法)。两个变量显式置空,结论不受跑测机器上残留的同名环境变量影响。
# -LoginQueue on 在门槛未清时直接拒绝,所以带上只在 -DryRun 生效的测试接缝(见 $ProdEnv 的说明)。
$peakDevOnRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-GatewayRateLimit', 'on', '-LoginQueue', 'on')) -Env @{ MMORPG_LOGIN_QUEUE_TOKEN_SECRET = ''; MMORPG_REDIS_PASSWORD = ''; MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED = '1' }
# 多 zone:zones.sample.json 的全部 zone。-ZonesConfigPath 给绝对路径(子进程的工作目录不保证是仓库根);
# -SkipInfra 不装配 battle 全局池(否则还要 battle 密钥),-SkipJavaSvc:本次只看 login。
$PeakAllUpArgs = @(
    '-Command', 'all-up', '-DryRun', '-SkipInfra', '-SkipJavaSvc',
    '-ZonesConfigPath', (Join-Path (Get-RepoRoot) 'deploy/k8s/zones.sample.json'),
    '-GoSvcRegistry', 'registry.invalid/test',
    '-ReleaseProfile', 'prod', '-SkipPreflight', '-NodeImage', $PeakNodeImage
)
$peakAllUpRun = Invoke-DeployDryRun -Arguments $PeakAllUpArgs -Env $ProdEnv
# 只换 gateway 连的那把 Redis 口令(gateway 削峰指纹的输入之一);-SkipGoSvc:本次只看 gateway。prod 开着控制集群
# (Add-PlayerRedisDeployFixture),gateway 的限流在控制域,口令是 MMORPG_CONTROL_REDIS_PASSWORD(缺口第 34 条第 6b 批)。
$PeakRotatedRedisPassword = 'contract-test-redis-pw-rotated-02'
$peakGwRedisRotEnv = @{} + $ProdEnv
$peakGwRedisRotEnv['MMORPG_CONTROL_REDIS_PASSWORD'] = $PeakRotatedRedisPassword
$peakGwRedisRotRun = Invoke-DeployDryRun -Arguments ($ProdArgs + @('-SkipGoSvc')) -Env $peakGwRedisRotEnv
# 只加可信代理网段(gateway 削峰指纹的另一份输入:rate-limit 段文本),密钥与 $prodRun 完全相同;-SkipGoSvc:本次只看 gateway。
# 没有 Ingress 时给可信代理不会被入口预检拒绝(lib/k8s_client_entry.ps1 只在给了 -GatewayIngressHost 却没给它时报错)。
$PeakTrustedProxies = '10.0.0.0/8'
$peakGwProxyRun = Invoke-DeployDryRun -Arguments ($ProdArgs + @('-SkipGoSvc', '-GatewayTrustedProxies', $PeakTrustedProxies)) -Env $ProdEnv

# Pod 模板上的削峰指纹注解(mmorpg.io/peak-shaving-hash)。gateway:紧跟在口令指纹那一行之后(Add-PodTemplateAnnotation 把 -Key
# 恒排在 annotations: 的下一行,下文 Get-GatewayAdminApiKeyHash 依赖这个位置),顺带取出口令指纹;login:annotations: 的下一行。
# Select-ManifestByName 已把块内换行统一成 LF,所以按 \n 锚定(整段原始输出在 Windows 上是 CRLF)。
# 缺失 / 多于一处 / 位置不对 / 不是加双引号的 12 位小写十六进制,一律 throw,不返回半截结果。
function Get-PeakShavingAnnotation {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Output,
        [Parameter(Mandatory = $true)][ValidateSet('gateway', 'login')][string]$Workload,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $block = Select-ManifestByName -Output $Output -Name $Workload
    if ($null -eq $block) { throw "${Label}:DryRun 输出里没有 $Workload 的 manifest" }
    $count = [regex]::Matches($block, 'mmorpg\.io/peak-shaving-hash').Count
    if ($count -ne 1) { throw "${Label}:$Workload manifest 里削峰指纹注解应恰好 1 处,实际 $count 处" }
    $pattern = 'annotations:[ ]*\n[ ]+mmorpg\.io/peak-shaving-hash: "(?<peak>[0-9a-f]{12})"'
    if ($Workload -eq 'gateway') {
        $pattern = 'annotations:[ ]*\n[ ]+mmorpg\.io/gateway-admin-api-key-hash: "(?<admin>[0-9a-f]{12})"[ ]*\n[ ]+mmorpg\.io/peak-shaving-hash: "(?<peak>[0-9a-f]{12})"'
    }
    $m = [regex]::Match($block, $pattern)
    if (-not $m.Success) { throw "${Label}:$Workload 的削峰指纹必须在 Pod 模板 annotations 下(gateway 排在口令指纹之后),值为加双引号的 12 位小写十六进制" }
    return [pscustomobject]@{ Peak = $m.Groups['peak'].Value; AdminKey = $m.Groups['admin'].Value }
}

# 从 manifest 块里取出「<SectionKey>:」那一行连同其下缩进更深的所有行(去掉行尾空白与空行),用于逐字比对两次运行的同一段配置。
# 该键必须恰好出现一处且下面至少有一行,否则 throw(fail-closed:两段都是空的也「相等」,不能算通过)。
function Get-ManifestSectionText {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][AllowNull()][string]$Block,
        [Parameter(Mandatory = $true)][string]$SectionKey,
        [Parameter(Mandatory = $true)][string]$Label
    )
    if ([string]::IsNullOrWhiteSpace($Block)) { throw "${Label}:manifest 块为空" }
    $lines = @($Block -split "`r?`n" | ForEach-Object { $_.TrimEnd() } | Where-Object { $_ -ne '' })
    $keyPattern = '^[ ]*' + [regex]::Escape($SectionKey) + ':$'
    $starts = @(for ($i = 0; $i -lt $lines.Count; $i++) { if ($lines[$i] -cmatch $keyPattern) { $i } })
    if ($starts.Count -ne 1) { throw "${Label}:「${SectionKey}:」应恰好 1 处,实际 $($starts.Count) 处" }
    $keyIndent = $lines[$starts[0]].Length - $lines[$starts[0]].TrimStart(' ').Length
    $section = New-Object System.Collections.Generic.List[string]
    $section.Add($lines[$starts[0]])
    for ($i = $starts[0] + 1; $i -lt $lines.Count; $i++) {
        if (($lines[$i].Length - $lines[$i].TrimStart(' ').Length) -le $keyIndent) { break }
        $section.Add($lines[$i])
    }
    if ($section.Count -lt 2) { throw "${Label}:「${SectionKey}:」下面没有任何子行" }
    return ($section -join "`n")
}

# 常量表自检(用例 16):按 AST 从 k8s_deploy.ps1 抽出下面三个函数直接调用(与上面 deadline 守卫、下文 Kafka 拓扑同一做法)。
#   - Get-GatewayRateLimitSettings 只读 $script:GatewayRateLimitOn 与 $script:PeakShavingLaunchTier;
#   - New-LoginQueueYaml 读 $script:LoginQueueOn、$script:PeakShavingLaunchTier,并经 Get-AuthoritativeScalar 按 $RepoRoot 读
#     go/login/etc/login.yaml(Get-YamlScalar 来自 deploy_capture.ps1 dot-source 的 release_common.ps1)。
# 脚本级变量由用例在本脚本作用域里设好、用完即删;$RepoRoot 由用例自己设(下文 MySQL 节同样抽 Get-AuthoritativeScalar,重设无害)。
$peakFunctionNames = @('Get-GatewayRateLimitSettings', 'New-LoginQueueYaml', 'Get-AuthoritativeScalar')
foreach ($peakFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($peakFunctionNames -contains $peakFnAst.Name) {
        Set-Item -Path "Function:script:$($peakFnAst.Name)" -Value $peakFnAst.Body.GetScriptBlock()
    }
}
foreach ($peakFnName in $peakFunctionNames) {
    if (-not (Test-Path "Function:$peakFnName")) { throw "k8s_deploy.ps1 缺少函数 $peakFnName(削峰阈值 / 排队段的生成与自检被删了?后续断言无意义)" }
}

Test-Case '削峰 dev 档缺省关:gateway 不写 gate.rate-limit.enabled,login 不写 Queue / Secrets.QueueToken,两者无 peak-shaving 注解(产物与 G4b 前相同)' {
    # dev 档(auto)两项都关:落回 jar 内 / login.yaml 的 enabled: false,本地与 kind 联调不受削峰影响。
    # 基线 DryRun 没给 -GatewayTrustedProxies,所以 gateway 的 application.yaml 里连 rate-limit 键都不该有。
    $gatewayFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'java-svc-gateway-config')
    $rateLimitKeys = @(Get-FlatSubtreeKeys -Flat $gatewayFlat -Path 'data.application.yaml.gate.rate-limit')
    Assert-True -Condition ($rateLimitKeys.Count -eq 0) -Because "dev 档 gateway ConfigMap 不得写 gate.rate-limit(实际出现:$($rateLimitKeys -join ', '))"
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-login-config')
    $queueKeys = @(@(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.Queue') + @(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.Secrets.QueueToken'))
    Assert-True -Condition ($queueKeys.Count -eq 0) -Because "dev 档 login ConfigMap 不得写 Queue / Secrets.QueueToken(实际出现:$($queueKeys -join ', '))"
    Assert-NotMatch -Text $devOut -Pattern 'peak-shaving-hash' -Because 'dev 档 gateway / login 的 Pod 模板都不该带削峰指纹(关 = 不写注解,模板与 G4b 之前相同)'
    Assert-Match -Text $devOut -Pattern 'PeakShaving: gateway_rate_limit=off\(-GatewayRateLimit auto\) login_queue=off\(-LoginQueue auto\) profile=dev ' -Because '写路径入口要打出两个开关的解析结果:dev 档 auto = 关'
}

Test-Case '削峰 staging / prod 档开:gateway 阈值 == 开服档起步值,rate-limit: 只有一个' {
    # 负责人 2026-10-13 拍板的开服档起步值:zone 2000/s、突发 5000;IP 5/s、突发 20;账号冷却 5000ms。
    # 排队的区容量 2026-11-10 起不在这张表里:只来自网关区服目录 zone_config.capacity(docs/design/zone-full-handling.md)。
    # 全部待压测确认(L-14)。这张表就是被评审的那个决定:改 k8s_deploy.ps1 的 $script:PeakShavingLaunchTier 要同步改这里。
    $expected = [ordered]@{
        'enabled'             = 'true'
        'zone-default-rps'    = '2000'
        'zone-default-burst'  = '5000'
        'ip-rps'              = '5'
        'ip-burst'            = '20'
        'account-cooldown-ms' = '5000'
    }
    foreach ($case in @(@{ Label = 'staging'; Run = $peakStagingRun }, @{ Label = 'prod'; Run = $prodRun })) {
        Assert-Equal -Expected 0 -Actual $case.Run.ExitCode -Because "$($case.Label) 档 DryRun 应当成功。输出: $($case.Run.Output)"
        $block = Select-ManifestByName -Output $case.Run.Output -Name 'java-svc-gateway-config'
        $flat = ConvertTo-FlatManifest -Block $block
        foreach ($key in $expected.Keys) {
            Assert-Equal -Expected $expected[$key] -Actual (Get-FlatValue -Flat $flat -KeyPath "data.application.yaml.gate.rate-limit.$key") -Because "$($case.Label) 档 gate.rate-limit.$key 必须是开服档起步值"
        }
        # 阈值与 trusted-proxies 共用一个 rate-limit: 键:另起一个就是重复键,Spring 的 SnakeYAML 直接拒启。
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, '(?m)^[ ]+rate-limit:[ ]*\r?$').Count) -Because "$($case.Label) 档 java-svc-gateway-config 里 rate-limit: 只能有一个"
        # 与 release_preflight.ps1 F 节同一条规则(rps ≥ 1、burst ≥ rps),这里核的是集群里真正生效的那份值。
        foreach ($pair in @(@('zone-default-rps', 'zone-default-burst'), @('ip-rps', 'ip-burst'))) {
            $rps = [long](Get-FlatValue -Flat $flat -KeyPath "data.application.yaml.gate.rate-limit.$($pair[0])")
            $burst = [long](Get-FlatValue -Flat $flat -KeyPath "data.application.yaml.gate.rate-limit.$($pair[1])")
            Assert-True -Condition ($rps -ge 1 -and $burst -ge $rps) -Because "$($case.Label) 档 $($pair[0])=$rps / $($pair[1])=$burst 必须满足 rps ≥ 1 且 burst ≥ rps"
        }
        $planPattern = 'PeakShaving: gateway_rate_limit=on\(-GatewayRateLimit auto\) login_queue=on\(-LoginQueue auto\) profile=' + $case.Label +
            ' initial values \(pending stress-test validation\) zone=2000/s burst=5000 ip=5/s burst=20 cooldown=5000ms queue_capacity=zone_config\.capacity'
        Assert-Match -Text $case.Run.Output -Pattern $planPattern -Because "$($case.Label) 档 auto = 开,写路径入口要打出开关解析结果与起步值"
    }
}

Test-Case '削峰 staging / prod 档开:login Queue 段除两项外 == go/login/etc/login.yaml,锁键带本 zone,不写区容量' {
    $loginYaml = 'go/login/etc/login.yaml'
    # Get-EtcValue 去掉引号后的基名。G1b 之后 login 把配置值当前缀、自己再拼一次 :zone:<id>;这里显式带 zone 防的是
    # rollout undo 退回 G1b 之前的镜像(见 k8s_deploy.ps1 New-LoginQueueYaml)。
    $lockKeyBase = Get-EtcValue -RelativePath $loginYaml -KeyPath 'Queue.DispatcherLockKey'
    foreach ($case in @(@{ Label = 'staging'; Run = $peakStagingRun }, @{ Label = 'prod'; Run = $prodRun })) {
        $block = Select-ManifestByName -Output $case.Run.Output -Name 'go-svc-login-config'
        $flat = ConvertTo-FlatManifest -Block $block
        Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.login.yaml.Queue.Enabled') -Because "$($case.Label) 档 login 排队必须打开"
        foreach ($key in @('DispatchInterval', 'AdmitTTL', 'QueueEntryTTL', 'SoftCapMultiplier', 'DefaultRetryAfterMs', 'DispatcherLockTTL', 'MaxAdmitPerTick', 'MaxQueueLength')) {
            Assert-Equal -Expected (Get-EtcValue -RelativePath $loginYaml -KeyPath "Queue.$key") -Actual (Get-FlatValue -Flat $flat -KeyPath "data.login.yaml.Queue.$key") -Because "$($case.Label) 档 Queue.$key 必须镜像 $loginYaml(生成器不得自带常数)"
        }
        $lockKey = Get-FlatValue -Flat $flat -KeyPath 'data.login.yaml.Queue.DispatcherLockKey'
        Assert-True -Condition ($lockKey -ceq "${lockKeyBase}:zone:101") -Because "$($case.Label) 档锁键必须是 <login.yaml 基名>:zone:<本 zone>(期望 '${lockKeyBase}:zone:101',实际 '$lockKey')"
        # 2026-11-10 起区容量只有网关区服目录 zone_config.capacity 一个来源(经 etcd 发布给本区 login),ConfigMap 不再写
        # ZoneCapacityOverride;写了也是 login 不认识的键,会让人误以为它在生效。
        $capacityKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.login.yaml.Queue.ZoneCapacityOverride')
        Assert-Equal -Expected 0 -Actual $capacityKeys.Count -Because "$($case.Label) 档不得再写 Queue.ZoneCapacityOverride(实际:$($capacityKeys -join ', '))"
        # ConfigMap 把 login.yaml 整体缩进 4 格嵌在 login.yaml: | 下;Queue 与 Secrets 都只能各有一个顶层键
        # (QueueToken 另起一个 Secrets: 就是重复键,后者覆盖前者,InternalAuth 会丢)。
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, '(?m)^ {4}Queue:[ ]*\r?$').Count) -Because "$($case.Label) 档 login.yaml 里顶层 Queue: 只能有一个"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, '(?m)^ {4}Secrets:[ ]*\r?$').Count) -Because "$($case.Label) 档 QueueToken 必须并进已有的 Secrets: 段"
    }
}

Test-Case '削峰写出的键名与服务自己的配置同名(拼错会被静默忽略)' {
    # Spring 对 gate.rate-limit 下不认识的键、go-zero 对 Queue 下不认识的键都不报错,只是不生效 —— 只能在这里逐键核对。
    $gatewayYaml = 'java/gateway_node/src/main/resources/application.yaml'
    $gatewayFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $prodRun.Output -Name 'java-svc-gateway-config')
    $rateLimitPrefix = 'data.application.yaml.gate.rate-limit.'
    $rateLimitKeys = @(Get-FlatSubtreeKeys -Flat $gatewayFlat -Path 'data.application.yaml.gate.rate-limit' |
        Where-Object { $_.StartsWith($rateLimitPrefix, [System.StringComparison]::Ordinal) } | ForEach-Object { $_.Substring($rateLimitPrefix.Length) })
    Assert-Equal -Expected 6 -Actual $rateLimitKeys.Count -Because "prod 基线(未给 -GatewayTrustedProxies)应恰好写出 6 个阈值键(实际:$($rateLimitKeys -join ', '))"
    foreach ($key in $rateLimitKeys) {
        $found = Get-YamlScalar -Path (Join-Path (Get-RepoRoot) $gatewayYaml) -KeyPath "gate.rate-limit.$key"
        Assert-True -Condition $found.Found -Because "gate.rate-limit.$key 在 $gatewayYaml 里查不到:键名拼错,Spring 静默忽略,限流不按写出的值生效"
    }

    $loginYaml = 'go/login/etc/login.yaml'
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $prodRun.Output -Name 'go-svc-login-config')
    $queuePrefix = 'data.login.yaml.Queue.'
    $queueKeys = @(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.Queue' |
        Where-Object { $_.StartsWith($queuePrefix, [System.StringComparison]::Ordinal) } | ForEach-Object { $_.Substring($queuePrefix.Length) } |
        Where-Object { -not $_.Contains('.') })
    Assert-True -Condition (-not ($queueKeys -ccontains 'ZoneCapacityOverride')) -Because "Queue.ZoneCapacityOverride 已删(区容量只来自区服目录),prod 基线不得再写(实际 Queue 下的键:$($queueKeys -join ', '))"
    $configGo = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'go/login/internal/config/config.go') -Raw
    $queueConf = [regex]::Match($configGo, '(?s)type QueueConf struct \{(?<body>.*?)\r?\n\}')
    Assert-True -Condition $queueConf.Success -Because 'go/login/internal/config/config.go 里应当有 type QueueConf struct(本断言的前提)'
    foreach ($key in $queueKeys) {
        # go-zero 按 json tag 绑定:每个写出的键都必须是 QueueConf 某个字段的 tag 名(区分大小写)。
        Assert-True -Condition ($queueConf.Groups['body'].Value -cmatch ('json:"' + [regex]::Escape($key) + '[,"]')) -Because "Queue.$key 不是 go/login/internal/config/config.go QueueConf 的字段:拼错的键 login 静默忽略"
        # 每个写出的键(Enabled、6 个镜像键、DispatcherLockKey)都必须在 login.yaml 里读得到。
        $found = Get-YamlScalar -Path (Join-Path (Get-RepoRoot) $loginYaml) -KeyPath "Queue.$key"
        Assert-True -Condition $found.Found -Because "Queue.$key 在 $loginYaml 里查不到:生成器写了服务自己的配置里没有的键"
    }
    Assert-True -Condition (-not $queueConf.Groups['body'].Value.Contains('json:"ZoneCapacityOverride')) -Because 'QueueConf 不得再有 ZoneCapacityOverride:区容量只来自区服目录(两份来源会各写各的)'
}

Test-Case '「不写即关」的前提:jar 内 gate.rate-limit.enabled 与 login.yaml Queue.Enabled 仍为 false,两处 Go/Java 缺省也是 false' {
    # dev 档与 off 靠「不写」关闭削峰:ConfigMap 不写这两段,就落回 jar 内 application.yaml / login.yaml,再落回类型缺省值。
    # 这四处任何一处翻成 true,dev 档就会在没人注意的情况下开着削峰跑。
    Assert-Equal -Expected 'false' -Actual (Get-EtcValue -RelativePath 'java/gateway_node/src/main/resources/application.yaml' -KeyPath 'gate.rate-limit.enabled') -Because 'jar 内 gate.rate-limit.enabled 必须保持 false'
    Assert-Equal -Expected 'false' -Actual (Get-EtcValue -RelativePath 'go/login/etc/login.yaml' -KeyPath 'Queue.Enabled') -Because 'go/login/etc/login.yaml 的 Queue.Enabled 必须保持 false'
    $propsText = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'java/gateway_node/src/main/java/com/game/gateway/ratelimit/RateLimitProperties.java') -Raw
    # 顶层字段缩进 4 格;嵌套类 WaveSchedule 里的同名字段缩进 8 格,不能拿它凑数。
    Assert-True -Condition ($propsText -cmatch '(?m)^ {4}private boolean enabled = false;') -Because 'RateLimitProperties 的总开关缺省必须是 false'
    $configGo = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'go/login/internal/config/config.go') -Raw
    $queueConf = [regex]::Match($configGo, '(?s)type QueueConf struct \{(?<body>.*?)\r?\n\}')
    Assert-True -Condition $queueConf.Success -Because 'go/login/internal/config/config.go 里应当有 type QueueConf struct(本断言的前提)'
    Assert-True -Condition ($queueConf.Groups['body'].Value -cmatch ('(?m)^\s*Enabled\s+bool\s+' + [regex]::Escape('`json:"Enabled,default=false"`'))) -Because 'QueueConf.Enabled 的 go-zero 缺省必须是 false'
}

Test-Case 'staging / prod 的 gateway 带 spring.data.redis.password,值只是对 SHARED_REDIS_PASSWORD 的引用;dev 无 Redis 口令时不写' {
    # 限流专用的 Lettuce 客户端只从 spring.data.redis.password 取口令;release 档 Redis 带 --requirepass,不写 = 限流的 Redis 调用过不了认证
    # (见 k8s_deploy.ps1 New-JavaSvcConfigMapYaml)。2026-11-06 起只写对容器环境变量的引用,口令经 Secret redis-auth 注入(注入与指纹由本文件
    # 「Go 服务与 gateway 的共享 Redis 口令」一节核)。只看口令是否非空,与限流开关无关。测试不回显口令值。
    foreach ($case in @(@{ Label = 'staging'; Run = $peakStagingRun }, @{ Label = 'prod'; Run = $prodRun })) {
        $block = Select-ManifestByName -Output $case.Run.Output -Name 'java-svc-gateway-config'
        $flat = ConvertTo-FlatManifest -Block $block
        $password = Get-FlatValue -Flat $flat -KeyPath 'data.application.yaml.spring.data.redis.password'
        Assert-True -Condition ($password -ceq '${SHARED_REDIS_PASSWORD}') -Because "$($case.Label) 档 gateway 的 spring.data.redis.password 只能逐字(区分大小写)是对容器环境变量 SHARED_REDIS_PASSWORD 的引用"
        Assert-True -Condition (-not $block.Contains($ProdEnv.MMORPG_REDIS_PASSWORD)) -Because "$($case.Label) 档 gateway 的 ConfigMap 里不得出现 Redis 口令明文"
    }
    Assert-Equal -Expected 0 -Actual $peakDevOnRun.ExitCode -Because "dev 档显式开削峰的 DryRun 应当成功。输出: $($peakDevOnRun.Output)"
    $devFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $peakDevOnRun.Output -Name 'java-svc-gateway-config')
    Assert-True -Condition (-not $devFlat.Scalars.Contains('data.application.yaml.spring.data.redis.password')) -Because 'dev 档没有 Redis 口令(MMORPG_REDIS_PASSWORD 为空)时不写 password 键,dev 产物逐字不变'
}

Test-Case 'login Secrets.QueueToken.Env == MMORPG_LOGIN_QUEUE_TOKEN_SECRET 且经 Secret login-queue-token 注入,InternalAuth / GateToken 不受影响' {
    foreach ($case in @(@{ Label = 'staging'; Run = $peakStagingRun }, @{ Label = 'prod'; Run = $prodRun })) {
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $case.Run.Output -Name 'go-svc-login-config')
        Assert-Equal -Expected 'MMORPG_LOGIN_QUEUE_TOKEN_SECRET' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.login.yaml.Secrets.QueueToken.Env') -Because "$($case.Label) 档 Secrets.QueueToken 只写变量名(生产模式开排队缺它 login 拒启)"
        Assert-True -Condition (-not $flat.Scalars.Contains('data.login.yaml.Secrets.QueueToken.Value')) -Because "$($case.Label) 档排队令牌明文不进 ConfigMap"
        Assert-True -Condition (-not $flat.Scalars.Contains('data.login.yaml.Secrets.InternalAuth.Env')) -Because "$($case.Label) 档 Secrets 里只剩 GateToken / QueueToken,不再有 InternalAuth(gate-online-identity.md §10.1)"
        Assert-Equal -Expected 'MMORPG_GATE_TOKEN_SECRET' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.login.yaml.Secrets.GateToken.Env') -Because "$($case.Label) 档 QueueToken 并进同一个 Secrets: 段,不能把 GateToken 挤掉"
        $doc = Select-WorkloadSecretDoc -Output $case.Run.Output -Name 'login' -Label "$($case.Label) login"
        Assert-WorkloadSecretEnvRef -Doc $doc -SecretName 'login-queue-token' -Label "$($case.Label) login"
        Assert-WorkloadSecretHash -Doc $doc -SecretName 'login-queue-token' -Value $ProdEnv.MMORPG_LOGIN_QUEUE_TOKEN_SECRET -Label "$($case.Label) login"
    }
}

Test-Case 'peak-shaving 指纹:gateway 在口令指纹之后多一条、login 一条;staging 与 prod 同输入同指纹;off 时消失' {
    # ConfigMap 只在进程启动时读:只改 ConfigMap 时 Pod 模板不变、apply 是 no-op。指纹进模板,开关 / 阈值 / 排队密钥一变就滚动。
    $stagingGateway = Get-PeakShavingAnnotation -Output $peakStagingRun.Output -Workload 'gateway' -Label 'staging'
    $prodGateway = Get-PeakShavingAnnotation -Output $prodRun.Output -Workload 'gateway' -Label 'prod'
    $stagingLogin = Get-PeakShavingAnnotation -Output $peakStagingRun.Output -Workload 'login' -Label 'staging'
    $prodLogin = Get-PeakShavingAnnotation -Output $prodRun.Output -Workload 'login' -Label 'prod'
    # 指纹只由「写进 ConfigMap 的那段配置 + 相关密钥」决定:两次独立子进程、不同档位、同一输入,指纹必须相同,否则每次重跑都无故滚动。
    Assert-Equal -Expected $prodGateway.Peak -Actual $stagingGateway.Peak -Because 'gateway:staging 与 prod 的 rate-limit 段与 Redis 口令相同,指纹必须相同'
    Assert-Equal -Expected $prodLogin.Peak -Actual $stagingLogin.Peak -Because 'login:staging 与 prod 的 Queue 段与排队密钥相同,指纹必须相同'
    Assert-Equal -Expected 0 -Actual $peakProdOffRun.ExitCode -Because "下面断「off 时没有指纹」的前提是这次 DryRun 成功。输出: $($peakProdOffRun.Output)"
    foreach ($case in @(@{ Label = '-GatewayRateLimit off -LoginQueue off(prod)'; Output = $peakProdOffRun.Output }, @{ Label = 'dev 缺省'; Output = $devOut })) {
        Assert-NotMatch -Text $case.Output -Pattern 'peak-shaving-hash' -Because "$($case.Label):关 = 不写指纹注解(开 → 关时模板变化,同样自动滚动)"
    }
    # 排队密钥是 login 指纹的输入:dev 档未注入(空串)与 prod 注入的值不同,Queue 段相同,指纹必须不同(轮换排队密钥自动滚动 login)。
    $devOnLogin = Get-PeakShavingAnnotation -Output $peakDevOnRun.Output -Workload 'login' -Label 'dev -LoginQueue on'
    Assert-True -Condition ($devOnLogin.Peak -ne $prodLogin.Peak) -Because "排队密钥不同,login 指纹必须不同(两者都是 $($prodLogin.Peak))"
}

Test-Case '-GatewayRateLimit off -LoginQueue off(prod):两段不写、不要求排队密钥、打出关闭警告' {
    Assert-Equal -Expected 0 -Actual $peakProdOffRun.ExitCode -Because "止血 / 基线压测路径:排队密钥置空也必须能部署。输出: $($peakProdOffRun.Output)"
    $gatewayFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $peakProdOffRun.Output -Name 'java-svc-gateway-config')
    Assert-True -Condition (-not $gatewayFlat.Scalars.Contains('data.application.yaml.gate.rate-limit.enabled')) -Because 'off 不写 gate.rate-limit.enabled,落回 jar 内的 false'
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $peakProdOffRun.Output -Name 'go-svc-login-config')
    $queueKeys = @(@(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.Queue') + @(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.Secrets.QueueToken'))
    Assert-True -Condition ($queueKeys.Count -eq 0) -Because "off 不写 Queue / Secrets.QueueToken(实际出现:$($queueKeys -join ', '))"
    Assert-Match -Text $peakProdOffRun.Output -Pattern 'PeakShaving: gateway_rate_limit=off\(-GatewayRateLimit off\) login_queue=off\(-LoginQueue off\) profile=prod ' -Because '计划行要打出显式 off 的解析结果'
    Assert-Match -Text $peakProdOffRun.Output -Pattern '\[PeakShaving\]GatewayRateLimit=off' -Because '非 dev 档关限流必须告警(只用于止血 / 基线压测,参数不粘滞)'
    Assert-Match -Text $peakProdOffRun.Output -Pattern '\[PeakShaving\]LoginQueue=off' -Because '非 dev 档关排队必须告警'
    # $peakProdOffRun 不带合入门槛的测试接缝(门槛未清):显式 off 的结论与门槛无关,仍打上面那条,不打门槛警告。
    Assert-NotMatch -Text $peakProdOffRun.Output -Pattern '\[PeakShaving\]LoginQueueGate=closed' -Because '显式 -LoginQueue off 时维持原来的 LoginQueue=off 警告,不改打合入门槛警告'
    Assert-NotMatch -Text $peakProdOffRun.Output -Pattern '\[PeakShaving\]GatewayTrustedProxies=unset' -Because '限流关着时不打「未配置可信代理」警告'
    # 对照:prod 缺省(两项都开、未给 -GatewayTrustedProxies)不打两条关闭警告,只打可信代理那一条 —— 否则区分不出「关了才告警」。
    Assert-NotMatch -Text $prodRun.Output -Pattern '\[PeakShaving\](GatewayRateLimit|LoginQueue)=off' -Because '对照:两项都开时不该打关闭警告'
    Assert-NotMatch -Text $prodRun.Output -Pattern '\[PeakShaving\]LoginQueueGate=closed' -Because '对照:$prodRun 带测试接缝(视为门槛已清),排队按档位开,不该打合入门槛警告'
    Assert-Match -Text $prodRun.Output -Pattern '\[PeakShaving\]GatewayTrustedProxies=unset' -Because '对照:限流开、部署 gateway 却没给 -GatewayTrustedProxies 时要告警(IP 桶按 socket 对端分)'
}

Test-Case '负向:prod 缺 MMORPG_LOGIN_QUEUE_TOKEN_SECRET 在任何写操作之前拒绝并点名变量' {
    $env2 = @{} + $ProdEnv
    $env2['MMORPG_LOGIN_QUEUE_TOKEN_SECRET'] = ''
    $run = Invoke-DeployDryRun -Arguments $ProdArgs -Env $env2
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "prod 开排队、部署 login 却缺排队密钥必须阻断:login 生产模式拒启,部署出来只会 CrashLoopBackOff。输出: $($run.Output)"
    # 其余生产密钥都已给齐($ProdEnv 基线能出产物),拒绝只能来自这一把;断 Resolve-InjectedSecret「未设置」分支的原文开头。
    Assert-Match -Text $run.Output -Pattern 'ReleaseProfile=prod 要求从环境变量 MMORPG_LOGIN_QUEUE_TOKEN_SECRET' -Because '错误必须点名缺哪个环境变量,且说清是注入缺失而不是别的失败'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
    # 计划行排在密钥解析之前(k8s_deploy.ps1 写路径入口):被拒时输出里已有 login_queue=on 可对照。
    Assert-Match -Text $run.Output -Pattern 'login_queue=on\(-LoginQueue auto\)' -Because '被拒时操作者要能看出排队是按档位(auto)开的'
}

Test-Case '负向:排队密钥与 GATE / INTERNAL_AUTH 相同时拒绝,只点变量名不回显值' {
    foreach ($reused in @(
        @{ EnvName = 'MMORPG_GATE_TOKEN_SECRET'; SecretValue = $ProdEnv.MMORPG_GATE_TOKEN_SECRET }
        @{ EnvName = 'MMORPG_INTERNAL_AUTH_SIGNING_KEY'; SecretValue = $ProdEnv.MMORPG_INTERNAL_AUTH_SIGNING_KEY }
    )) {
        $env2 = @{} + $ProdEnv
        $env2['MMORPG_LOGIN_QUEUE_TOKEN_SECRET'] = $reused.SecretValue
        $run = Invoke-DeployDryRun -Arguments $ProdArgs -Env $env2
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "排队密钥复用 $($reused.EnvName) 必须阻断(login 拒绝跨用途复用主密钥)。输出: $($run.Output)"
        Assert-Match -Text $run.Output -Pattern "必须与 $($reused.EnvName) 不同" -Because "错误必须点名与哪一把重复($($reused.EnvName))"
        Assert-NotMatch -Text $run.Output -Pattern ([regex]::Escape($reused.SecretValue)) -Because "$($reused.EnvName):拒绝路径只点变量名,不回显密钥值"
        Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because "$($reused.EnvName):复用检查先于任何写操作"
    }
}

Test-Case 'dev -GatewayRateLimit on -LoginQueue on:两段写出,不写 Secrets.QueueToken,不要求注入,Mode 仍为 dev' {
    Assert-Equal -Expected 0 -Actual $peakDevOnRun.ExitCode -Because "dev 档联调:排队密钥未注入也不阻断。输出: $($peakDevOnRun.Output)"
    $gatewayFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $peakDevOnRun.Output -Name 'java-svc-gateway-config')
    Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $gatewayFlat -KeyPath 'data.application.yaml.gate.rate-limit.enabled') -Because '显式 on 在任何档位都写限流段'
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $peakDevOnRun.Output -Name 'go-svc-login-config')
    Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $loginFlat -KeyPath 'data.login.yaml.Queue.Enabled') -Because '显式 on 在任何档位都写排队段'
    $queueTokenKeys = @(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.Secrets.QueueToken')
    Assert-True -Condition ($queueTokenKeys.Count -eq 0) -Because "dev 档排队密钥为空时不写 Secrets.QueueToken(login 宽松档回落 GateToken 密钥并告警)(实际出现:$($queueTokenKeys -join ', '))"
    # 回落只在宽松档(Mode dev / test)成立:dev 档照写 Mode,不写 QueueToken 的 login 才起得来。
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/login/etc/login.yaml' -KeyPath 'Mode') -Actual (Get-FlatValue -Flat $loginFlat -KeyPath 'data.login.yaml.Mode') -Because 'dev 档 login ConfigMap 的 Mode 必须仍与 go/login/etc/login.yaml 一致'
    Assert-Match -Text $peakDevOnRun.Output -Pattern 'PeakShaving: gateway_rate_limit=on\(-GatewayRateLimit on\) login_queue=on\(-LoginQueue on\) profile=dev ' -Because '计划行要打出显式 on 的解析结果'
}

Test-Case 'all-up 多 zone(prod):每个 zone 的 login 锁键只指向本 zone、不写区容量,两把锁键互不相同,login 削峰指纹也互不相同' {
    Assert-True -Condition ($PeakAllUpArgs -contains '-DryRun') -Because '夹具前提:all-up 必须是 DryRun(不带它会对本机当前 kubectl context 真执行 apply)'
    $expectedZoneIds = @((Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/zones.sample.json') -Raw | ConvertFrom-Json).zones | ForEach-Object { [string]$_.zoneId } | Sort-Object)
    Assert-True -Condition ($expectedZoneIds.Count -ge 2) -Because "夹具前提:deploy/k8s/zones.sample.json 至少有两个 zone(实际 $($expectedZoneIds.Count) 个)"
    Assert-Equal -Expected 0 -Actual $peakAllUpRun.ExitCode -Because "多 zone 的 prod all-up DryRun 应当成功。输出: $($peakAllUpRun.Output)"
    $lockKeyBase = Get-EtcValue -RelativePath 'go/login/etc/login.yaml' -KeyPath 'Queue.DispatcherLockKey'
    $blocks = @(Get-ManifestBlocks -Output $peakAllUpRun.Output | Where-Object { $_ -match '(?m)^kind: ConfigMap\s*$' -and $_ -match '(?m)^  name:\s*go-svc-login-config\s*$' })
    Assert-Equal -Expected $expectedZoneIds.Count -Actual $blocks.Count -Because '每个 zone 各有一份 go-svc-login-config'
    $zoneIds = @()
    $lockKeys = @()
    foreach ($block in $blocks) {
        $flat = ConvertTo-FlatManifest -Block $block
        $zoneId = Get-FlatValue -Flat $flat -KeyPath 'data.login.yaml.Node.ZoneId'
        $lockKey = Get-FlatValue -Flat $flat -KeyPath 'data.login.yaml.Queue.DispatcherLockKey'
        Assert-True -Condition ($lockKey -ceq "${lockKeyBase}:zone:$zoneId") -Because "zone $zoneId 的锁键必须带本 zone(期望 '${lockKeyBase}:zone:$zoneId',实际 '$lockKey')"
        $capacityKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.login.yaml.Queue.ZoneCapacityOverride')
        Assert-Equal -Expected 0 -Actual $capacityKeys.Count -Because "zone $zoneId 不得再写 Queue.ZoneCapacityOverride(区容量只来自区服目录)"
        $zoneIds += $zoneId
        $lockKeys += $lockKey
    }
    Assert-Equal -Expected ($expectedZoneIds -join ',') -Actual (@($zoneIds | Sort-Object) -join ',') -Because 'login ConfigMap 的 Node.ZoneId 与 zones.sample.json 的 zone 一一对应'
    Assert-Equal -Expected $expectedZoneIds.Count -Actual (@($lockKeys | Sort-Object -Unique).Count) -Because '各 zone 的锁键必须互不相同(同一把锁 = 全集群只有一个 leader,其它 zone 的队列不出队)'

    # login 指纹的输入里有配置文本(Queue 段),不只有排队密钥:各 zone 用同一把密钥,Queue 段只差 zone(锁键),
    # 指纹必须各不相同。指纹若退化成只含密钥,改排队配置后 login 不会滚动,而用例 8 的「dev on 对 prod」(两边只差密钥)照样绿。
    # 不用 Get-PeakShavingAnnotation:它经 Select-ManifestByName 只取第一个同名块,拿不到第二个 zone 的 login。
    $loginDeployments = @(Get-ManifestBlocks -Output $peakAllUpRun.Output | Where-Object {
        # login 是 SQL 写者,是 StatefulSet(Pod 序号就是写者名册的槽位)。
        $_ -match '(?m)^\s*kind:\s*StatefulSet\s*$' -and $_ -match '(?m)^\s*name:\s*login\s*$' -and $_.Contains('mmorpg.io/peak-shaving-hash')
    })
    Assert-Equal -Expected $expectedZoneIds.Count -Actual $loginDeployments.Count -Because '每个 zone 各有一份带削峰指纹的 login StatefulSet'
    $loginPeaks = @()
    foreach ($block in $loginDeployments) {
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, 'mmorpg\.io/peak-shaving-hash').Count) -Because 'login manifest 里削峰指纹注解应恰好 1 处'
        # Get-ManifestBlocks 已把块内换行统一成 LF,与 Get-PeakShavingAnnotation 同一个锚定写法。
        $peakMatch = [regex]::Match($block, 'annotations:[ ]*\n[ ]+mmorpg\.io/peak-shaving-hash: "(?<peak>[0-9a-f]{12})"')
        Assert-True -Condition $peakMatch.Success -Because 'login 的削峰指纹必须在 Pod 模板 annotations 的下一行,值为加双引号的 12 位小写十六进制'
        $loginPeaks += $peakMatch.Groups['peak'].Value
    }
    Assert-Equal -Expected $expectedZoneIds.Count -Actual (@($loginPeaks | Sort-Object -Unique).Count) -Because "同一把排队密钥下各 zone 的 Queue 段不同,login 指纹必须互不相同(实际:$($loginPeaks -join ', '))"
}

Test-Case 'staging 与 prod 的削峰产物逐字相同(档位只决定开关,不决定阈值)' {
    foreach ($section in @(
        @{ ConfigMap = 'java-svc-gateway-config'; SectionKey = 'rate-limit' }
        @{ ConfigMap = 'go-svc-login-config'; SectionKey = 'Queue' }
    )) {
        $stagingText = Get-ManifestSectionText -Block (Select-ManifestByName -Output $peakStagingRun.Output -Name $section.ConfigMap) -SectionKey $section.SectionKey -Label "staging $($section.ConfigMap)"
        $prodText = Get-ManifestSectionText -Block (Select-ManifestByName -Output $prodRun.Output -Name $section.ConfigMap) -SectionKey $section.SectionKey -Label "prod $($section.ConfigMap)"
        Assert-True -Condition ($stagingText -ceq $prodText) -Because "$($section.ConfigMap) 的 $($section.SectionKey): 段 staging 与 prod 必须逐字相同。staging:`n$stagingText`nprod:`n$prodText"
    }
}

Test-Case 'G4b-2 前置:G1b 与 G4b-G 已合入(DispatcherLockKey 是前缀,锁键按 zone 派生;在途占位是新键 ZSET)' {
    # 生成器给每个 zone 显式写 <基名>:zone:<id>,前提是 login 把配置值当前缀、只出队本 zone(G1b)。login 若改成「一个 leader
    # 覆盖全部 zone」,显式分 zone 键就变成 N 个 leader 同时出队所有 zone、超发准入 —— 这条只检查 G1b 的代码形状还在。
    # 2026-10-15 更正:此前这里与下面都写「钉成机械门禁」,不准确。本例只看 G1b / G4b-G 的代码形状,证明不了合入门槛
    # (G1b 多 zone 用例、G4b-G 由 Codex 跑绿,spec_G4b-G.md §8.4 真实 Redis 冒烟记进 PROGRESS);真正挡住打开排队的是
    # k8s_deploy.ps1 的 $script:LoginQueueMergeGateCleared(用例 19–22)。
    $dispatcherGo = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'go/login/internal/logic/pkg/loginqueue/dispatcher.go') -Raw
    Assert-True -Condition ($dispatcherGo -cmatch 'func ZoneDispatcherLockKey\(') -Because 'loginqueue.ZoneDispatcherLockKey 必须存在(G1b:锁键 = 配置前缀 + 本 zone)'
    # 2026-11-12 起锁键与本 zone 的排队键共用 hash tag(Redis 上 Cluster 第 4 批):<前缀>:{q:<id>}。
    Assert-True -Condition ($dispatcherGo.Contains('return base + ":" + queueTag(zoneID)')) -Because '锁键派生格式必须是 <前缀>:{q:<id>}(生成器显式写的键与排查时要查的键都按它推)'
    $svcGo = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'go/login/internal/svc/servicecontext.go') -Raw
    Assert-True -Condition (-not $svcGo.Contains('activeZones := func')) -Because 'G1b 之前「一个 leader 遍历 activeZones 出队」的实现必须已删除'
    # G4b-G:在途占位改成逐个到期的 admitted:zset:zone:{z}。G4b-2 一打开排队,G4b-G 之前的 SET 版本就把 Q1(快速通道占位被重复
    # 扣减、放一批停最长 60s)与 Q2(取走即撤占位、开区超发数倍容量)带上线 —— 下面两条只检查 G4b-G 的代码形状还在
    # (docs/handoff/launch-readiness-20261013/spec_G4b-G.md §5.5;不是对合入门槛的拦截,见上面 2026-10-15 更正)。
    $queueGo = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'go/login/internal/logic/pkg/loginqueue/queue.go') -Raw
    Assert-True -Condition ($queueGo.Contains('"admitted:zset:" + queueTag(zoneID)')) -Because '在途占位键必须是 admitted:zset:{q:<id>}(G4b-G:ZSET,成员按分数逐个到期;2026-11-12 起带 tag)'
    Assert-True -Condition (-not $queueGo.Contains('"admitted:zone:%d"')) -Because 'G4b-G 之前的 SET 键 "admitted:zone:%d" 必须已不再使用(新版本不读不写旧键)'
}

Test-Case '常量表自检:改坏 PeakShavingLaunchTier 时在任何写操作之前 throw' {
    # release_preflight.ps1 的「rps ≥ 1、burst ≥ rps」只查 jar 内 application.yaml;K8s 上真正生效的是 ConfigMap 里的值,
    # 同一条规则由 Get-GatewayRateLimitSettings 再守一次。每次取一份新的合法表,下面逐项改坏。
    $newTier = {
        [ordered]@{ ZoneDefaultRps = 2000; ZoneDefaultBurst = 5000; IpRps = 5; IpBurst = 20; AccountCooldownMs = 5000 }
    }
    try {
        $script:GatewayRateLimitOn = $true
        foreach ($bad in @(
            @{ Why = 'zone 突发小于速率'; Field = 'ZoneDefaultBurst'; NewValue = 1000; Expected = 'ZoneDefaultRps=2000 / ZoneDefaultBurst=1000 不满足 rps ≥ 1 且 burst ≥ rps' }
            @{ Why = 'IP 速率为 0'; Field = 'IpRps'; NewValue = 0; Expected = 'IpRps=0 / IpBurst=20 不满足 rps ≥ 1 且 burst ≥ rps' }
            @{ Why = '账号冷却为负'; Field = 'AccountCooldownMs'; NewValue = -1; Expected = 'AccountCooldownMs=-1 不能为负' }
        )) {
            $tier = & $newTier
            $tier[$bad.Field] = $bad.NewValue
            $script:PeakShavingLaunchTier = $tier
            $message = ''
            try { Get-GatewayRateLimitSettings | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern ([regex]::Escape($bad.Expected)) -Because "$($bad.Why) 必须 throw 并点名常量与值,不能把焊死(rps 0 = 全量排队)或自相矛盾的阈值写进 ConfigMap"
        }

        $script:PeakShavingLaunchTier = & $newTier
        $settings = Get-GatewayRateLimitSettings
        Assert-Equal -Expected 'enabled,zone-default-rps,zone-default-burst,ip-rps,ip-burst,account-cooldown-ms' -Actual (@($settings.Keys) -join ',') -Because '合法常量表不 throw,按固定顺序返回 6 个 Spring 属性名'
        $script:GatewayRateLimitOn = $false
        Assert-True -Condition ($null -eq (Get-GatewayRateLimitSettings)) -Because '限流关时返回 $null(什么都不写,落回 jar 内的 enabled: false)'

        # 排队段只镜像 go/login/etc/login.yaml 的 Queue.* 键并写本 zone 的锁键;区容量 2026-11-10 起不在常量表里,
        # 来自网关区服目录。Get-AuthoritativeScalar 按 $RepoRoot 定位仓库(在 k8s_deploy.ps1 里是脚本级变量,这里按动态作用域给)。
        $RepoRoot = Get-RepoRoot
        $script:LoginQueueOn = $true
        $script:PeakShavingLaunchTier = & $newTier
        $queueYaml = New-LoginQueueYaml -CurrentZoneId 101
        Assert-Match -Text $queueYaml -Pattern '(?m)^  DispatcherLockKey: ".+:zone:101"\s*$' -Because '排队开时写本 zone 的锁键'
        Assert-True -Condition (-not $queueYaml.Contains('ZoneCapacityOverride')) -Because '排队段不得再写区容量(只来自区服目录)'
        $script:LoginQueueOn = $false
        Assert-Equal -Expected '' -Actual (New-LoginQueueYaml -CurrentZoneId 101) -Because '排队关时返回空串(不写 Queue 段,落回 login.yaml 的 Enabled: false)'
    }
    finally {
        Remove-Variable -Name GatewayRateLimitOn, LoginQueueOn, PeakShavingLaunchTier -Scope Script -ErrorAction SilentlyContinue
    }

    # 「在任何写操作之前」:写路径入口的 Show-PeakShavingPlan(先于 Initialize-InjectedSecrets 与任何 kubectl 写操作)在本次部署
    # gateway 且限流开时先求一次 Get-GatewayRateLimitSettings,部署 login 且排队开时先求一次 New-LoginQueueYaml(容量越界、login.yaml
    # 缺 Queue 键都在这里 throw)。否则自检要等到生成 gateway / login ConfigMap 才跑,那时同一 zone 的 node ConfigMap / gate / scene
    # 已经 apply 过了,留下半截部署(spec_G4b §5 表头「部署期,都在任何 kubectl 写操作之前」)。
    $planFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Show-PeakShavingPlan' }, $true)
    Assert-True -Condition ($null -ne $planFn) -Because 'k8s_deploy.ps1 应当有 Show-PeakShavingPlan(写路径入口的削峰计划)'
    $selfCheckCall = $planFn.Body.Find({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Get-GatewayRateLimitSettings' }, $true)
    Assert-True -Condition ($null -ne $selfCheckCall) -Because 'Show-PeakShavingPlan 必须调用 Get-GatewayRateLimitSettings,把常量表自检提前到写路径入口'
    $queueSelfCheckCall = $planFn.Body.Find({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'New-LoginQueueYaml' }, $true)
    Assert-True -Condition ($null -ne $queueSelfCheckCall) -Because 'Show-PeakShavingPlan 必须调用 New-LoginQueueYaml,把排队容量越界与 login.yaml 缺 Queue 键的检查提前到写路径入口'
    $planAt = $prodRun.Output.IndexOf('PeakShaving: ')
    $firstKubectlAt = $prodRun.Output.IndexOf('[dry-run] kubectl')
    Assert-True -Condition ($planAt -ge 0 -and ($firstKubectlAt -lt 0 -or $planAt -lt $firstKubectlAt)) -Because '削峰计划(含常量表自检)必须先于任何 kubectl 写操作打出'
}

Test-Case 'gateway 削峰指纹随 Redis 口令变化(轮换口令自动滚动 gateway)' {
    # Lettuce 只在启动时读 spring.data.redis.password:轮换 gateway 连的那把口令(prod 是控制集群的 MMORPG_CONTROL_REDIS_PASSWORD)而 gateway 不滚动,
    # 旧口令被拒后限流一律 fail-open。
    # 所以口令是 gateway 削峰指纹的输入之一;管理面口令指纹只由管理面口令决定,不该跟着变。
    Assert-Equal -Expected 0 -Actual $peakGwRedisRotRun.ExitCode -Because "换 Redis 口令的 DryRun 应当成功。输出: $($peakGwRedisRotRun.Output)"
    $rotated = Get-PeakShavingAnnotation -Output $peakGwRedisRotRun.Output -Workload 'gateway' -Label '换 Redis 口令'
    $baseline = Get-PeakShavingAnnotation -Output $prodRun.Output -Workload 'gateway' -Label 'prod 基线'
    Assert-True -Condition ($rotated.Peak -ne $baseline.Peak) -Because "Redis 口令变了,gateway 削峰指纹必须变(两者都是 $($baseline.Peak))"
    Assert-Equal -Expected $baseline.AdminKey -Actual $rotated.AdminKey -Because '管理面口令没变,口令指纹必须不变(两条注解各管各的输入)'
    # 2026-11-06 起口令不进 ConfigMap:只换口令时 gateway 的 ConfigMap 逐字不变,gateway 换上新口令只靠 Pod 模板上的指纹 —— 上面的削峰指纹
    # (输入含口令,只在限流开时有)与只哈希口令的 mmorpg.io/shared-redis-auth-hash(与限流开关无关)。
    $rotatedCm = Select-ManifestByName -Output $peakGwRedisRotRun.Output -Name 'java-svc-gateway-config'
    Assert-True -Condition (-not $rotatedCm.Contains($PeakRotatedRedisPassword)) -Because 'gateway ConfigMap 里不得出现新口令明文'
    Assert-True -Condition (($rotatedCm -replace "`r`n", "`n") -ceq ((Select-ManifestByName -Output $prodRun.Output -Name 'java-svc-gateway-config') -replace "`r`n", "`n")) -Because '只换口令时 gateway ConfigMap 与换之前逐字相同:滚动只能来自 Pod 模板上的指纹'
    $sharedHashPattern = 'mmorpg\.io/shared-redis-auth-hash: "(?<h>[0-9a-f]{12})"'
    $rotatedShared = [regex]::Match((Select-ManifestByName -Output $peakGwRedisRotRun.Output -Name 'gateway'), $sharedHashPattern)
    $baselineShared = [regex]::Match((Select-ManifestByName -Output $prodRun.Output -Name 'gateway'), $sharedHashPattern)
    Assert-True -Condition ($rotatedShared.Success -and $baselineShared.Success) -Because '带口令时 gateway 的 Pod 模板必须带共享 Redis 口令指纹'
    Assert-True -Condition ($rotatedShared.Groups['h'].Value -ne $baselineShared.Groups['h'].Value) -Because "共享 Redis 口令指纹必须随口令变(两者都是 $($baselineShared.Groups['h'].Value)):限流关着时它是唯一让 gateway 换上新口令的信号"
}

Test-Case 'gateway 削峰指纹随 rate-limit 段文本变化(只改 -GatewayTrustedProxies,密钥不变,也要自动滚动 gateway)' {
    # 指纹输入 = 整段 rate-limit 文本 + Redis 口令。上面几例只验证了「随口令变」「同输入同指纹」「关时消失」:指纹输入若退化成只含口令,
    # 它们照样全绿,而改阈值、改可信代理网段都不会再滚动 gateway(ConfigMap 只在启动时读)。这里密钥与 $prodRun 完全相同,只多一段代理网段。
    Assert-Equal -Expected 0 -Actual $peakGwProxyRun.ExitCode -Because "只加 -GatewayTrustedProxies 的 prod DryRun 应当成功。输出: $($peakGwProxyRun.Output)"
    $gatewayCm = Select-ManifestByName -Output $peakGwProxyRun.Output -Name 'java-svc-gateway-config'
    Assert-Match -Text $gatewayCm -Pattern ('(?m)^[ ]+trusted-proxies:[ ]*\r?\n[ ]+- "' + [regex]::Escape($PeakTrustedProxies) + '"') -Because '夹具前提:rate-limit 段里要真的多出这段可信代理网段,否则下面「指纹变了」无从谈起'
    $withProxies = Get-PeakShavingAnnotation -Output $peakGwProxyRun.Output -Workload 'gateway' -Label '加可信代理'
    $baseline = Get-PeakShavingAnnotation -Output $prodRun.Output -Workload 'gateway' -Label 'prod 基线'
    Assert-True -Condition ($withProxies.Peak -ne $baseline.Peak) -Because "rate-limit 段文本变了(多了 trusted-proxies),gateway 削峰指纹必须变(两者都是 $($baseline.Peak))"
    Assert-Equal -Expected $baseline.AdminKey -Actual $withProxies.AdminKey -Because '管理面口令没变,口令指纹必须不变(两条注解各管各的输入)'
}

# 登录排队合入门槛(用例 19–22,2026-10-15;docs/handoff/launch-readiness-20261013/spec_G4b.md §7「合入门槛」)。
# G4b-2 的 login 段已先于门槛入库,k8s_deploy.ps1 用常量 $script:LoginQueueMergeGateCleared 挡住打开排队;未清时 Resolve-LoginQueueSwitch
# 把 auto 一律解析为关、把 on 拒在任何写操作之前。测试接缝 MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED=1 只在 -DryRun 下视为门槛已清。
# 「不带 -DryRun + 接缝变量 → 拒绝」只在用例 21 里对纯函数断言:不带 -DryRun 起部署子进程,万一没拒绝就会对本机当前 kubectl context
# 真执行,所以本文件不起这种子进程。用例 19 / 20 断的是门槛未清时的产物,负责人把常量改为 $true 的同一提交里要随之改写这两例
# (届时 staging auto = 开、-LoginQueue on 放行);刻意不写「常量必须为 $false」的断言,那会把放开门槛本身挡在测试上。
# 用例 21 按 AST 抽出下面两个函数直接调用(与上文 deadline 守卫、常量表自检同一做法)。
$loginQueueGateFunctionNames = @('Resolve-PeakShavingSwitch', 'Resolve-LoginQueueSwitch')
foreach ($loginQueueGateFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($loginQueueGateFunctionNames -contains $loginQueueGateFnAst.Name) {
        Set-Item -Path "Function:script:$($loginQueueGateFnAst.Name)" -Value $loginQueueGateFnAst.Body.GetScriptBlock()
    }
}
foreach ($loginQueueGateFnName in $loginQueueGateFunctionNames) {
    if (-not (Test-Path "Function:$loginQueueGateFnName")) { throw "k8s_deploy.ps1 缺少函数 $loginQueueGateFnName(登录排队的合入门槛被删了?后续断言无意义)" }
}

Test-Case '合入门槛未清(不带测试接缝):staging zone-up 的 -LoginQueue auto 解析为关,打 LoginQueueGate=closed,login 不写 Queue 段、不要求排队密钥,限流照开' {
    # 用例 19。门槛清掉后本例要随常量一起改(见上方说明)。
    # 显式置空接缝变量:不受跑测机器上残留的同名环境变量影响。排队密钥也置空:门槛未清时排队关,不该要求它。
    $env2 = @{} + $ProdEnv
    $env2['MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED'] = ''
    $env2['MMORPG_LOGIN_QUEUE_TOKEN_SECRET'] = ''
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-ReleaseProfile', 'staging', '-SkipPreflight', '-NodeImage', $PeakNodeImage)) -Env $env2
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "门槛未清时 staging 排队关,缺 MMORPG_LOGIN_QUEUE_TOKEN_SECRET 也必须能部署。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern 'PeakShaving: gateway_rate_limit=on\(-GatewayRateLimit auto\) login_queue=off\(-LoginQueue auto\) profile=staging ' -Because '计划行:限流仍按档位开,排队因门槛未清解析为关'
    Assert-Match -Text $run.Output -Pattern '\[PeakShaving\]LoginQueueGate=closed' -Because '门槛把本该开的排队关掉时,要用专门的警告点明原因与放开方法'
    Assert-NotMatch -Text $run.Output -Pattern '\[PeakShaving\]LoginQueue=off' -Because '门槛未清时不打 LoginQueue=off:它说的「不粘滞、下次部署按档位恢复」在门槛未清时不成立'
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $run.Output -Name 'go-svc-login-config')
    $queueKeys = @(@(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.Queue') + @(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.Secrets.QueueToken'))
    Assert-True -Condition ($queueKeys.Count -eq 0) -Because "门槛未清时 login ConfigMap 不得写 Queue / Secrets.QueueToken(实际出现:$($queueKeys -join ', '))"
    # 按「kind: Deployment + metadata 里的名字」挑 login 的 Deployment(同上文命令 topic 用例的挑法)。
    $loginDeployment = @(Get-ManifestBlocks -Output $run.Output | Where-Object {
        $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch '(?m)^  name: login\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $loginDeployment) -Because 'DryRun 输出里应当有 login 的 Deployment(本例断它不带削峰指纹的前提)'
    Assert-NotMatch -Text $loginDeployment -Pattern 'peak-shaving-hash' -Because '排队关 = login 的 Pod 模板不带削峰指纹'
    $gatewayFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $run.Output -Name 'java-svc-gateway-config')
    Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $gatewayFlat -KeyPath 'data.application.yaml.gate.rate-limit.enabled') -Because '合入门槛只管登录排队,gateway 限流仍按档位开'
    $null = Get-PeakShavingAnnotation -Output $run.Output -Workload 'gateway' -Label '门槛未清 staging'
}

Test-Case '合入门槛未清(不带测试接缝):prod -LoginQueue on 在参数解析后、任何 kubectl 之前拒绝并点名门槛' {
    # 用例 20。门槛清掉后本例要随常量一起改(见上方说明)。其余生产密钥都给齐:门槛已清时这次 DryRun 会成功,拒绝只能来自门槛。
    $env2 = @{} + $ProdEnv
    $env2['MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED'] = ''
    $run = Invoke-DeployDryRun -Arguments ($ProdArgs + @('-LoginQueue', 'on')) -Env $env2
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "门槛未清时 -LoginQueue on 必须拒绝。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern '-LoginQueue on 被拒绝' -Because '错误要说清是哪个参数值被拒'
    Assert-Match -Text $run.Output -Pattern '合入门槛未清' -Because '错误要说清拒绝原因是合入门槛'
    Assert-Match -Text $run.Output -Pattern 'LoginQueueMergeGateCleared' -Because '错误要点名放开门槛要改的常量'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl' -Because '门槛在参数解析后就拒绝,早于任何 kubectl(含只读)'
    # Release: 行与削峰计划行都在写路径入口才打,拒绝发生在它们之前 = 拒绝点在参数解析后(Resolve-LoginQueueSwitch 的调用处)。
    Assert-NotMatch -Text $run.Output -Pattern '(?m)^Release: profile=' -Because '拒绝必须早于 Release: 行(参数解析后、加载库之前)'
    Assert-NotMatch -Text $run.Output -Pattern '(?m)^PeakShaving: ' -Because '拒绝必须早于削峰计划行'
}

Test-Case '合入门槛纯函数:Resolve-LoginQueueSwitch 全组合(未清时 auto / off 恒关、on 拒绝;已清时与 Resolve-PeakShavingSwitch 逐格一致;测试接缝只在 DryRun 生效)' {
    # 用例 21。不依赖常量当前的值:常量以 -MergeGateCleared 参数传入。
    $profiles = @('dev', 'staging', 'prod')
    # 对照表本身先钉住:Resolve-PeakShavingSwitch 被改坏时,下面「与它一致」就失去意义。
    foreach ($profileName in $profiles) {
        Assert-Equal -Expected ($profileName -ne 'dev') -Actual (Resolve-PeakShavingSwitch -Value 'auto' -ReleaseProfileName $profileName) -Because "Resolve-PeakShavingSwitch:auto 在 $profileName 档应为 $($profileName -ne 'dev')(dev 关,其余开)"
        Assert-Equal -Expected $true -Actual (Resolve-PeakShavingSwitch -Value 'on' -ReleaseProfileName $profileName) -Because "Resolve-PeakShavingSwitch:on 在 $profileName 档应为开"
        Assert-Equal -Expected $false -Actual (Resolve-PeakShavingSwitch -Value 'off' -ReleaseProfileName $profileName) -Because "Resolve-PeakShavingSwitch:off 在 $profileName 档应为关"
    }

    # 门槛未清(常量 $false、不带接缝):DryRun 与否结论相同。'ON':ValidateSet 不分大小写,大写的 on 也必须被拒。
    foreach ($dryRunMode in @($false, $true)) {
        foreach ($profileName in $profiles) {
            foreach ($value in @('auto', 'off')) {
                $actual = Resolve-LoginQueueSwitch -Value $value -ReleaseProfileName $profileName -MergeGateCleared $false -DryRunMode $dryRunMode -TestOverride ''
                Assert-Equal -Expected $false -Actual $actual -Because "门槛未清时 -LoginQueue $value 在 $profileName 档必须解析为关(DryRun=$dryRunMode)"
            }
            foreach ($value in @('on', 'ON')) {
                $message = ''
                try { $null = Resolve-LoginQueueSwitch -Value $value -ReleaseProfileName $profileName -MergeGateCleared $false -DryRunMode $dryRunMode -TestOverride '' }
                catch { $message = $_.Exception.Message }
                Assert-Match -Text $message -Pattern '合入门槛未清' -Because "门槛未清时 -LoginQueue $value 在 $profileName 档必须 throw(DryRun=$dryRunMode)"
                Assert-Match -Text $message -Pattern 'LoginQueueMergeGateCleared' -Because '错误要点名放开门槛要改的常量'
                Assert-Match -Text $message -Pattern 'spec_G4b\.md §7' -Because '错误要给出三项门槛的出处'
                Assert-Match -Text $message -Pattern 'spec_G4b-G\.md §8\.4' -Because '错误要点名真实 Redis 冒烟那一项的出处'
            }
        }
    }

    # 门槛已清的三种来源,结论都与 Resolve-PeakShavingSwitch 逐格一致。
    foreach ($cleared in @(
        @{ Label = '常量 $true、非 DryRun'; MergeGateCleared = $true; DryRunMode = $false; TestOverride = '' }
        @{ Label = '常量 $true、DryRun'; MergeGateCleared = $true; DryRunMode = $true; TestOverride = '' }
        @{ Label = '常量 $false、DryRun + 接缝 1'; MergeGateCleared = $false; DryRunMode = $true; TestOverride = '1' }
    )) {
        foreach ($profileName in $profiles) {
            foreach ($value in @('auto', 'on', 'off', 'ON')) {
                $expected = Resolve-PeakShavingSwitch -Value $value -ReleaseProfileName $profileName
                $actual = Resolve-LoginQueueSwitch -Value $value -ReleaseProfileName $profileName -MergeGateCleared $cleared.MergeGateCleared -DryRunMode $cleared.DryRunMode -TestOverride $cleared.TestOverride
                Assert-Equal -Expected $expected -Actual $actual -Because "$($cleared.Label):-LoginQueue $value 在 $profileName 档必须与 Resolve-PeakShavingSwitch 一致"
            }
        }
    }

    # 接缝不带 -DryRun:只要设置了就 throw,常量为 $true 时也一样(fail-closed,它放不开真实部署)。
    foreach ($mergeGateCleared in @($false, $true)) {
        foreach ($override in @('1', '0', 'true')) {
            $message = ''
            try { $null = Resolve-LoginQueueSwitch -Value 'auto' -ReleaseProfileName 'prod' -MergeGateCleared $mergeGateCleared -DryRunMode $false -TestOverride $override }
            catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern 'MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED' -Because "不带 -DryRun 时设置了接缝变量(值 '$override',常量 $mergeGateCleared)必须 throw 并点名变量"
            Assert-Match -Text $message -Pattern '只在 -DryRun 下生效' -Because '错误要说清接缝只在 -DryRun 下生效'
        }
    }
    # 接缝在 DryRun 下只接受 1,其它值不猜含义。
    foreach ($override in @('0', 'true', ' 1')) {
        $message = ''
        try { $null = Resolve-LoginQueueSwitch -Value 'auto' -ReleaseProfileName 'prod' -MergeGateCleared $false -DryRunMode $true -TestOverride $override }
        catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '只接受 1' -Because "DryRun 下接缝变量为 '$override' 必须 throw(只接受 1)"
    }
    # 未设置:子进程里没设的环境变量读出来是 $null,与空串同样视为未设置。
    Assert-Equal -Expected $false -Actual (Resolve-LoginQueueSwitch -Value 'auto' -ReleaseProfileName 'prod' -MergeGateCleared $false -DryRunMode $false -TestOverride $null) -Because '接缝变量未设置($null)且门槛未清时,prod auto 解析为关、不 throw'
}

Test-Case '合入门槛源码形状:$script:LoginQueueOn 只由 Resolve-LoginQueueSwitch 赋值,门槛常量只能是字面量,测试接缝只读一处且绑本脚本的 -DryRun' {
    # 用例 22。用例 21 证明了纯函数本身;这里证明脚本真的经它取值、门槛参数绑的是常量与 -DryRun,不留绕过的路。
    $assignmentsTo = {
        param([string]$Target)
        @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -ieq $Target }, $true))
    }
    $topLevel = @($deadlineDeployAst.EndBlock.Statements)

    # 外层再包 @():脚本块返回的数组经管道会被展开,只有一个元素时就不再是数组。
    $queueAssigns = @(& $assignmentsTo '$script:LoginQueueOn')
    Assert-Equal -Expected 1 -Actual $queueAssigns.Count -Because 'k8s_deploy.ps1 里 $script:LoginQueueOn 只能有一处赋值(多一处就可能绕过合入门槛)'
    $queueAssign = $queueAssigns[0]
    Assert-True -Condition ($topLevel -contains $queueAssign) -Because '$script:LoginQueueOn 必须在脚本顶层赋值(参数解析后算一次)'
    $calls = @($queueAssign.Right.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] }, $true))
    Assert-True -Condition ($calls.Count -eq 1 -and $calls[0].GetCommandName() -eq 'Resolve-LoginQueueSwitch') -Because "`$script:LoginQueueOn 必须只由 Resolve-LoginQueueSwitch 算出(实际:$($queueAssign.Right.Extent.Text))"
    $callText = $calls[0].Extent.Text
    Assert-Match -Text $callText -Pattern '-MergeGateCleared[:\s]\s*\$script:LoginQueueMergeGateCleared(\s|$)' -Because '-MergeGateCleared 必须绑门槛常量 $script:LoginQueueMergeGateCleared'
    Assert-Match -Text $callText -Pattern '-DryRunMode[:\s]\s*\$DryRun\.IsPresent(\s|$)' -Because '-DryRunMode 必须绑本脚本的 -DryRun(测试接缝只在 DryRun 下生效的前提)'
    Assert-Match -Text $callText -Pattern '-TestOverride[:\s]\s*\$env:MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED(\s|$)' -Because '-TestOverride 必须读测试接缝变量本身'
    Assert-Match -Text $callText -Pattern '-Value[:\s]\s*\$LoginQueue(\s|$)' -Because '-Value 必须是 -LoginQueue 参数'

    # $DryRun 必须就是参数块里的 [switch]$DryRun,脚本里没有别处给它赋值。
    $dryRunParams = @($deadlineDeployAst.ParamBlock.Parameters | Where-Object { $_.Name.VariablePath.UserPath -eq 'DryRun' })
    Assert-True -Condition ($dryRunParams.Count -eq 1 -and $dryRunParams[0].StaticType -eq [System.Management.Automation.SwitchParameter]) -Because 'k8s_deploy.ps1 的参数块里应当有 [switch]$DryRun'
    $dryRunAssigns = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -match '(?i)\$(script:)?DryRun$' }, $true))
    Assert-Equal -Expected 0 -Actual $dryRunAssigns.Count -Because '脚本里不得给 $DryRun 赋值(否则接缝的生效条件就不再是调用方给的 -DryRun)'

    # 测试接缝变量只在上面那一处调用里读,也没有经 GetEnvironmentVariable / Env: 路径之类的字面量另读一次。
    $envReads = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.VariableExpressionAst] -and $a.VariablePath.UserPath -ieq 'env:MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED' }, $true))
    Assert-Equal -Expected 1 -Actual $envReads.Count -Because '$env:MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED 只能读一处'
    Assert-True -Condition ($envReads[0].Extent.StartOffset -ge $calls[0].Extent.StartOffset -and $envReads[0].Extent.EndOffset -le $calls[0].Extent.EndOffset) -Because '接缝变量唯一的读取点必须在 Resolve-LoginQueueSwitch 的调用里'
    $nameLiterals = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.StringConstantExpressionAst] -and $a.Value -imatch '^(env:)?MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED$' }, $true))
    Assert-Equal -Expected 0 -Actual $nameLiterals.Count -Because '不得以字符串字面量(GetEnvironmentVariable / Env: 路径)另读接缝变量'

    # 门槛常量:恰好一处、顶层、字面量 $true / $false,先于 $script:LoginQueueOn 的赋值。不断言它当前的值(放开门槛只改这一处)。
    $gateAssigns = @(& $assignmentsTo '$script:LoginQueueMergeGateCleared')
    Assert-Equal -Expected 1 -Actual $gateAssigns.Count -Because '$script:LoginQueueMergeGateCleared 只能有一处赋值'
    Assert-True -Condition ($topLevel -contains $gateAssigns[0]) -Because '门槛常量必须在脚本顶层赋值'
    Assert-Match -Text $gateAssigns[0].Right.Extent.Text -Pattern '^\$(true|false)$' -Because "门槛常量只能是字面量 `$true / `$false,不能改成读参数或环境变量(实际:$($gateAssigns[0].Right.Extent.Text))"
    Assert-True -Condition ($gateAssigns[0].Extent.StartOffset -lt $queueAssign.Extent.StartOffset) -Because '门槛常量必须先于 $script:LoginQueueOn 的赋值'

    # 早于任何写操作:排在顶层写路径门禁块 if ($Command -in @("zone-up", "all-up", "infra-up")) 之前(Show-PeakShavingPlan、密钥解析与 kubectl 都在它之后)。
    $writeGates = @($topLevel | Where-Object {
        $_ -is [System.Management.Automation.Language.IfStatementAst] -and
        $_.Clauses[0].Item1.Extent.Text -match '^\$Command\s+-in\s+@\(\s*"zone-up"\s*,\s*"all-up"\s*,\s*"infra-up"\s*\)$'
    })
    Assert-Equal -Expected 1 -Actual $writeGates.Count -Because 'k8s_deploy.ps1 顶层应当恰好有一个写路径门禁块'
    Assert-True -Condition ($queueAssign.Extent.StartOffset -lt $writeGates[0].Extent.StartOffset) -Because '$script:LoginQueueOn 的赋值(-LoginQueue on 的拒绝点)必须先于写路径门禁块'

    # 限流不受合入门槛影响:仍由 Resolve-PeakShavingSwitch 按档位算。
    $gatewayAssigns = @(& $assignmentsTo '$script:GatewayRateLimitOn')
    Assert-Equal -Expected 1 -Actual $gatewayAssigns.Count -Because '$script:GatewayRateLimitOn 只能有一处赋值'
    $gatewayCalls = @($gatewayAssigns[0].Right.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] }, $true))
    Assert-True -Condition ($gatewayCalls.Count -eq 1 -and $gatewayCalls[0].GetCommandName() -eq 'Resolve-PeakShavingSwitch') -Because '$script:GatewayRateLimitOn 仍只由 Resolve-PeakShavingSwitch 算出(合入门槛只管登录排队)'
}

# ─────────────────────────────────────────────────────────────────
# 4. 负向用例 —— 断错误文本,不只断退出码
# ─────────────────────────────────────────────────────────────────

Test-Case "负向:prod 档位缺 MMORPG_GATE_TOKEN_SECRET 必须 fail-closed 并点名该变量" {
    $env2 = @{}
    foreach ($k in $ProdEnv.Keys) { $env2[$k] = $ProdEnv[$k] }
    $env2['MMORPG_GATE_TOKEN_SECRET'] = ''
    $run = Invoke-DeployDryRun -Arguments $ProdArgs -Env $env2

    Assert-True -Condition ($run.ExitCode -ne 0) -Because "缺密钥必须阻断"
    Assert-Match -Text $run.Output -Pattern 'MMORPG_GATE_TOKEN_SECRET' -Because "错误必须点名缺哪个环境变量,否则运维只能猜"
    Assert-Match -Text $run.Output -Pattern '要求从环境变量' -Because "错误文本要说清是注入缺失,不是别的失败"
}

Test-Case "负向:prod 档位环境变量仍是占位串时必须拒绝" {
    $env2 = @{}
    foreach ($k in $ProdEnv.Keys) { $env2[$k] = $ProdEnv[$k] }
    # prod 不读核心口令(不部署核心),改用控制集群的口令验占位拒绝。
    $env2['MMORPG_CONTROL_REDIS_PASSWORD'] = 'change-me-in-production'
    $run = Invoke-DeployDryRun -Arguments $ProdArgs -Env $env2

    Assert-True -Condition ($run.ExitCode -ne 0) -Because "占位串必须阻断"
    Assert-Match -Text $run.Output -Pattern '仍是占位串' -Because "错误文本要指出是占位串问题"
    Assert-Match -Text $run.Output -Pattern 'MMORPG_CONTROL_REDIS_PASSWORD' -Because "要点名是哪个变量"
}

Test-Case "负向:prod 档位密钥长度不达标时必须拒绝" {
    $env2 = @{}
    foreach ($k in $ProdEnv.Keys) { $env2[$k] = $ProdEnv[$k] }
    $env2['MMORPG_GATE_TOKEN_SECRET'] = 'short'
    $run = Invoke-DeployDryRun -Arguments $ProdArgs -Env $env2

    Assert-True -Condition ($run.ExitCode -ne 0) -Because "短密钥必须阻断"
    Assert-Match -Text $run.Output -Pattern '长度 5 <' -Because "错误文本要给出实际长度和门槛"
}

Test-Case "负向:prod 档位传 latest 镜像必须被拒并说明回滚失效的理由" {
    $args2 = $BaseArgs + @("-ReleaseProfile", "prod", "-SkipPreflight", "-NodeImage", "ghcr.io/luyuancpp/mmorpg-node:latest")
    $run = Invoke-DeployDryRun -Arguments $args2 -Env $ProdEnv

    Assert-True -Condition ($run.ExitCode -ne 0) -Because "prod 不许可变 tag"
    Assert-Match -Text $run.Output -Pattern 'is mutable' -Because "错误文本要点出可变 tag"
    Assert-Match -Text $run.Output -Pattern 'rollout undo' -Because "错误文本要说清后果是回滚失效"
}

Test-Case "负向:prod 档位不加 -SkipPreflight 时预检必须真的被调用并阻断" {
    # 这条测的是"检查器有没有调用方"。仓库当前配置里 GateTokenSecret 等仍是占位串,
    # 所以预检必然 FAIL —— 如果这里居然过了,说明门禁根本没挂上。
    $args2 = $BaseArgs + @("-ReleaseProfile", "prod", "-NodeImage", "ghcr.io/luyuancpp/mmorpg-node:0123456789ab")
    $run = Invoke-DeployDryRun -Arguments $args2 -Env $ProdEnv

    Assert-True -Condition ($run.ExitCode -ne 0) -Because "预检未过必须阻断部署"
    Assert-Match -Text $run.Output -Pattern 'release preflight' -Because "错误必须来自发布预检,而不是别的失败路径"
    Assert-Match -Text $run.Output -Pattern '部署被阻断' -Because "错误文本要说清部署被拦住了"
}

Test-Case "负向:zone-down / zone-status 不受发布门禁影响(止血路径不能被挡)" {
    $run = Invoke-DeployDryRun -Arguments @("-Command", "zone-status", "-ZoneName", "contract-test", "-DryRun", "-ReleaseProfile", "prod", "-NodeImage", "ghcr.io/luyuancpp/mmorpg-node:latest")
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "出事时看状态/关 zone 绝不能被发布预检挡住。输出: $($run.Output)"
}

# battle 全局池与命令 topic 的跨文件部署契约。
Test-Case 'node ConfigMap 的 Kafka 命令 topic 世代和分区数必须与预建 Job 同源' {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'node-config')
    foreach ($key in @('CommandTopicPartitions', 'CommandTopicGeneration')) {
        Assert-Equal -Expected (Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath "Kafka.$key") -Actual (Get-FlatValue -Flat $flat -KeyPath "data.base_deploy_config.yaml.Kafka.$key") -Because '挂载 CM 后的消费者必须使用预建 topic 的同一寻址契约'
    }
}
$BattleInfraArgs = @('-Command', 'infra-up', '-DryRun', '-SkipPreflight', '-SkipGoSvc', '-SkipJavaSvc', '-WaitReady', '-InfraNamespace', 'contract-battle-infra', '-NodeImage', 'registry.invalid/test/mmorpg-node:0123456789ab')
$BattleTestEnv = @{ MMORPG_BATTLE_TOKEN_SECRET = 'contract-battle-ticket-0123456789abcdef012345'; MMORPG_GATE_TOKEN_SECRET = 'contract-gate-ticket-0123456789abcdef012345' }
$battleInfraRun = Invoke-DeployDryRun -Arguments $BattleInfraArgs -Env $BattleTestEnv
# P0-B 批 2(docs/handoff/global-singletons-p0-findings-20261014.md):node ConfigMap 的 Kafka.GroupID 从 bin/etc 镜像,不再由
# 生成器自带常数。紧跟上一条命令 topic 用例,只是要等 $battleInfraRun 就位,
# 好同时核 battle-node-config —— battle 只生产不消费,旧二进制在 GroupID 非空时拿不到生产端 broker,出事的正是它。
Test-Case 'node ConfigMap 的 Kafka.GroupID 从 bin/etc 镜像、不再写死共享组名、Kafka.Topics 不再写(node-config 与 battle-node-config)' {
    $expectedGroupId = Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Kafka.GroupID'
    foreach ($target in @(
        @{ Name = 'node-config'; Output = $devOut },
        @{ Name = 'battle-node-config'; Output = $battleInfraRun.Output }
    )) {
        $block = Select-ManifestByName -Output $target.Output -Name $target.Name
        $flat = ConvertTo-FlatManifest -Block $block
        Assert-Equal -Expected $expectedGroupId -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.base_deploy_config.yaml.Kafka.GroupID') -Because "$($target.Name) 整目录遮蔽镜像里的 bin/etc,GroupID 必须等于 bin/etc 的权威值(允许空串)。以前写死共享组名:旧二进制的 battle 拿不到生产端 broker,gate / scene 的旧路径全服挤进同一个消费组"
        Assert-NotMatch -Text $block -Pattern 'game-consumer-group' -Because "$($target.Name) 不得再出现生成器自带的共享组名常数(2026-05-27 本机改空后模板一直没跟)"
        Assert-True -Condition (-not $flat.Scalars.Contains('data.base_deploy_config.yaml.Kafka.Topics')) -Because "$($target.Name) 不再写 Kafka.Topics:game-events 已退役,C++ 也没有读者"
    }
}
# C++ 节点 LogLevel(2026-10-22):数值直接按 muduo Logger::LogLevel 枚举解释(0=TRACE 1=DEBUG 2=INFO 3=WARN 4=ERROR 5=FATAL,
# node.cpp 的 Node::InitLogSystem 直接 static_cast)。以前生成器写死 1,K8s 上 gate / scene / battle 全部带着 DEBUG 跑,
# 而 release_preflight.ps1 的 debug.cpp.loglevel 只查 bin/etc 那份(2),看不见集群里实际生效的值。现在两份 ConfigMap 都从
# bin/etc 镜像,结构校验在 ConvertTo-CppNodeLogLevel(按 AST 抽出来直接喂非法值,不另抄一份判定)。
foreach ($logLevelFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($logLevelFnAst.Name -eq 'ConvertTo-CppNodeLogLevel') {
        Set-Item -Path "Function:script:$($logLevelFnAst.Name)" -Value $logLevelFnAst.Body.GetScriptBlock()
    }
}
if (-not (Test-Path 'Function:ConvertTo-CppNodeLogLevel')) { throw 'k8s_deploy.ps1 缺少函数 ConvertTo-CppNodeLogLevel(LogLevel 结构校验被删了?后续断言无意义)' }
Test-Case 'node-config 与 battle-node-config 的 LogLevel 从 bin/etc 镜像、生成器不写死;仓库值 >= 2(muduo 2=INFO,与发布预检同一下界)' {
    $authoritative = Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'LogLevel'
    Assert-True -Condition ([int]$authoritative -ge 2) -Because "仓库默认值必须过 release_preflight.ps1 的 debug.cpp.loglevel(>= 2):1 = DEBUG、0 = TRACE(当前 '$authoritative')"
    foreach ($target in @(
        @{ Name = 'node-config'; Output = $devOut },
        @{ Name = 'battle-node-config'; Output = $battleInfraRun.Output }
    )) {
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $target.Output -Name $target.Name)
        Assert-Equal -Expected $authoritative -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.base_deploy_config.yaml.LogLevel') -Because "$($target.Name) 整目录遮蔽镜像里的 bin/etc,LogLevel 必须等于 bin/etc 的权威值(以前写死 1 = DEBUG)"
    }
}
Test-Case '自检:ConvertTo-CppNodeLogLevel 对 0..5 返回整数,对 6 / -1 / 空串 / INFO / 2.5 一律 throw 并给出 muduo 枚举对照(守卫不得静默放行)' {
    foreach ($ok in 0..5) {
        Assert-Equal -Expected $ok -Actual (ConvertTo-CppNodeLogLevel -Value "$ok") -Because "$ok 是 muduo 枚举项"
    }
    foreach ($bad in @('6', '-1', '', 'INFO', '2.5')) {
        $message = ''
        try { ConvertTo-CppNodeLogLevel -Value $bad | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '0\.\.5 的整数' -Because "'$bad' 不是 muduo 枚举项,生成期必须 throw"
        Assert-Match -Text $message -Pattern '1=DEBUG 2=INFO' -Because '错误文本要给出枚举对照,别让人再按「0=DEBUG」去猜'
    }
}
Test-Case 'release_preflight.ps1 的 debug.cpp.loglevel 查 bin/etc 的 LogLevel、下界 2(以前按「0=DEBUG」写成 1,恰好放过 DEBUG)' {
    # 预检的 PASS 行不打印下界,跑一遍只能看到 [PASS],钉不住下界;所以按 AST 静态核对这一次调用。
    $preflightTokens = $null
    $preflightErrors = $null
    $preflightAst = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path (Get-ToolsScriptsDir) 'release_preflight.ps1'), [ref]$preflightTokens, [ref]$preflightErrors)
    Assert-True -Condition ($preflightErrors.Count -eq 0) -Because "release_preflight.ps1 必须能解析: $($preflightErrors.Message -join '; ')"
    $calls = @($preflightAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Test-NumericFloor' -and $a.Extent.Text -match "-Id\s+'debug\.cpp\.loglevel'" }, $true))
    Assert-Equal -Expected 1 -Actual $calls.Count -Because 'debug.cpp.loglevel 必须恰好有一处 Test-NumericFloor 调用'
    $text = $calls[0].Extent.Text
    Assert-Match -Text $text -Pattern "-RelativePath\s+'bin/etc/base_deploy_config\.yaml'\s+-KeyPath\s+'LogLevel'" -Because '预检必须查 node-config 镜像的同一个键,否则又是两份各说各话'
    Assert-Match -Text $text -Pattern '-Floor\s+2(\s|$)' -Because 'muduo 枚举 1 = DEBUG、0 = TRACE,生产下界是 2(INFO)'
}
Test-Case 'infra-up 默认部署一个 battle 并等待 rollout；zone-up 不重复部署全局池' {
    Assert-Equal -Expected 0 -Actual $battleInfraRun.ExitCode -Because 'battle 全局装配 DryRun 必须成功'
    $battle = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $battleInfraRun.Output -Name 'battle')
    Assert-Equal -Expected 1 -Actual (Get-FlatValue -Flat $battle -KeyPath 'spec.replicas') -Because '与本地默认一个 battle 一致'
    Assert-Equal -Expected 'Deployment' -Actual (Get-FlatValue -Flat $battle -KeyPath 'kind') -Because 'battle 由 infra 管理一个全局 Deployment'
    Assert-Match -Text $battleInfraRun.Output -Pattern 'rollout status deployment/battle -n contract-battle-infra' -Because 'WaitReady 必须包含 battle'
    Assert-True -Condition ($null -eq (Select-ManifestByName -Output $devOut -Name 'battle')) -Because 'zone-up 不得每区复制全局 battle 池'
}
Test-Case 'battle 部署保留 POD_IP 和独立 TCP/gRPC 端口，exec 传递退出信号' {
    $block = Select-ManifestByName -Output $battleInfraRun.Output -Name 'battle'
    Assert-Match -Text $block -Pattern 'args: \["mkdir -p /app/bin/logs/cpp_nodes && .*&& exec \./battle"\]' -Because 'shell 必须 exec，退出信号直接到 battle 主进程'
    Assert-Match -Text $block -Pattern 'fieldPath: status.podIP' -Because '发现必须通告实际 Pod IP'
    Assert-Match -Text $block -Pattern 'name: RPC_PORT\s+value: "20000"' -Because 'TCP 端口必须在非 gate 合法区间'
    Assert-Match -Text $block -Pattern 'name: NODE_PORT\s+value: "20000"' -Because '两种端口环境别名必须一致'
    Assert-Match -Text $block -Pattern 'containerPort: 50000\s+name: grpc' -Because 'gRPC=TCP+30000'
    Assert-Match -Text $block -Pattern 'startupProbe:\s+tcpSocket:\s+port: 20000' -Because '先等待客户端直连面监听'
    Assert-Match -Text $block -Pattern 'startupProbe:\s+tcpSocket:\s+port: 20000\s+periodSeconds: 2\s+failureThreshold: 150' -Because 'startup 预算 300s 必须越过 etcd 租约(NodeTTLSeconds)加正常启动,否则同 Pod 重启撞旧注册时会被多杀几轮'
    Assert-Match -Text $block -Pattern 'readinessProbe:\s+tcpSocket:\s+port: 50000' -Because 'C++ 尚无 grpc.health.v1，必须使用可实现的 TCP 探针'
    Assert-NotMatch -Text $block -Pattern 'GATE_CLIENT_RPC_ROUTER|BATTLE_RUN_MODE' -Because '不能误注 gate 模式或关闭 battle 默认 prod 启动门禁'
}
# battle 不连 Redis(缺口第 34 条第 3 批):battle-node-config(与 zone 的 node-config 同一个生成器,-IncludeBattleSettings)不写任何 Redis 段,
# battle 的工作负载(默认 Deployment 形态 New-NodeDeploymentYaml、Agones Fleet 形态 lib New-BattleFleetYaml)没有 Redis 口令环境变量与指纹。
# 带核心口令的 infra-up 另起两个 DryRun,确认注入与否都不影响 battle;口令按 dev 档注入(dev 非空即采用)。工具函数
# (Select-CppWorkloadBlock / Assert-NoCppRedisAuth)见上文 3a 节。
$BattleZoneRedisPassword = 'contract-test-battle-zone-redis-06'
$battleZoneRedisEnv = $BattleTestEnv + @{ MMORPG_REDIS_PASSWORD = $BattleZoneRedisPassword }
$battleZoneRedisRun = Invoke-DeployDryRun -Arguments $BattleInfraArgs -Env $battleZoneRedisEnv
$battleZoneRedisFleetRun = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-BattleOrchestrator', 'agones', '-ClientEntryMode', 'external', '-ClientPublicHost', '127.0.0.1')) -Env $battleZoneRedisEnv
Test-Case 'battle 不连 Redis:battle-node-config 不写 Redis 段,battle(Deployment / Agones Fleet)不注入 Redis 口令、不带 Redis 指纹,整份输出不出现口令' {
    foreach ($case in @(
        @{ Label = 'battle Deployment'; Run = $battleZoneRedisRun; Kind = 'Deployment' }
        @{ Label = 'battle Agones Fleet'; Run = $battleZoneRedisFleetRun; Kind = 'Fleet' }
        @{ Label = 'battle 基线(不注入)'; Run = $battleInfraRun; Kind = 'Deployment' }
    )) {
        Assert-Equal -Expected 0 -Actual $case.Run.ExitCode -Because "$($case.Label):infra-up DryRun 应当成功。输出: $($case.Run.Output)"
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $case.Run.Output -Name 'battle-node-config')
        foreach ($section in @('control_redis', 'player_redis', 'zoneredis', 'scene_control_redis')) {
            Assert-Equal -Expected 0 -Actual @($flat.Scalars.Keys | Where-Object { ([string]$_).StartsWith("data.game_config.yaml.$section", [System.StringComparison]::Ordinal) }).Count -Because "$($case.Label):battle 不连 Redis,battle-node-config 不写 $section"
        }
        $block = Select-CppWorkloadBlock -Output $case.Run.Output -Kind $case.Kind -Name 'battle' -Label $case.Label
        Assert-NoCppRedisAuth -Block $block -Label $case.Label
        # -SkipGoSvc / -SkipJavaSvc:这几次 infra-up 里没有别的组件会写口令明文,整份 DryRun 输出都不该有它。
        Assert-True -Condition (-not $case.Run.Output.Contains($BattleZoneRedisPassword)) -Because "$($case.Label):DryRun 输出里不得出现口令明文"
    }
}
Test-Case 'gate 就绪探针只探唯一的监听口 18000,不探不存在的 gRPC 口,也不加会杀容器的探针' {
    $block = Select-ManifestByName -Output $devOut -Name 'gate'
    Assert-Match -Text $block -Pattern 'readinessProbe:\s+tcpSocket:\s+port: 18000\s+periodSeconds: 5\s+failureThreshold: 3' -Because '玩家连接与节点 RPC 共用 18000,它 listen 即已注册进 etcd'
    Assert-NotMatch -Text $block -Pattern 'port: 48000' -Because 'gate 不注册 gRPC 服务,RpcPort+30000 上没有监听,探它会恒失败'
    Assert-NotMatch -Text $block -Pattern 'livenessProbe|startupProbe' -Because 'tcpSocket 看不出 EventLoop 卡死;startup 预算给不准会在同 Pod 重启时多杀几轮'
}

# gate 客户端 RPC 路由模式(turn-based §22 D75):K8s 部署层默认 "1",C++ 进程默认值与单测不改(D-12)。
# 部署层默认值只允许存在于 k8s_deploy.ps1 一处;这里钉住「默认 "1"、只注入 gate、"0" 回退仍可生成、拼错在入口就拒、
# 包装入口留空不覆盖」。翻转之前这个开关零覆盖,默认值被悄悄改回去不会有任何报错。
Test-Case 'gate 默认以路由模式部署:GATE_CLIENT_RPC_ROUTER="1" 只注入 gate,scene(Deployment / Fleet)不带' {
    $gate = Select-ManifestByName -Output $devOut -Name 'gate'
    Assert-Match -Text $gate -Pattern 'name: GATE_CLIENT_RPC_ROUTER\s+value: "1"' -Because 'K8s 默认路由模式(D75);省略该变量 gate 按 C++ 默认落回直连,chat / friend / trade 全部不可达'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($gate, 'name: GATE_CLIENT_RPC_ROUTER').Count) -Because 'gate 只该注入一次,重复的 env 键以哪条为准不该交给 kubelet 决定'
    Assert-Match -Text (Select-ManifestByName -Output $agonesOut -Name 'gate') -Pattern 'name: GATE_CLIENT_RPC_ROUTER\s+value: "1"' -Because 'scene 编排方式不影响 gate 的默认模式'
    Assert-NotMatch -Text (Select-ManifestByName -Output $devOut -Name 'scene') -Pattern 'GATE_CLIENT_RPC_ROUTER' -Because 'scene 不读这个变量,注入只会让人误以为它也分模式'
    Assert-NotMatch -Text (Select-ManifestByName -Output $agonesOut -Name 'scene') -Pattern 'GATE_CLIENT_RPC_ROUTER' -Because 'Agones Fleet 模板同样不得注入'
}
Test-Case '-GateRouterMode 0 回退路径仍可生成,gate 显式写出 "0"' {
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-GateRouterMode', '0', '-SkipGoSvc', '-SkipJavaSvc'))
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "回退到直连模式的部署路径必须照样能生成。输出: $($run.Output)"
    Assert-Match -Text (Select-ManifestByName -Output $run.Output -Name 'gate') -Pattern 'name: GATE_CLIENT_RPC_ROUTER\s+value: "0"' -Because '"0" 也显式写出:kubectl 里一眼看出 gate 跑在直连模式,不靠猜 C++ 默认值'
}
Test-Case '负向:-GateRouterMode 只收 "0" / "1",拼错必须在入口被拒' {
    foreach ($bad in @('2', 'true')) {
        $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-GateRouterMode', $bad, '-SkipGoSvc', '-SkipJavaSvc'))
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "gate 侧除 1/true/on 外一律当关;'$bad' 必须在脚本入口被拒,而不是原样写进 env 让两边字面值分家"
        Assert-Match -Text $run.Output -Pattern 'GateRouterMode' -Because '不能把其他执行错误误判为参数校验成功'
        Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl apply' -Because '参数校验必须先于任何资源变更'
    }
}
Test-Case '发现前缀:node-config 含 ClientRpcRouterNodeService.rpc;battle-node-config 含 MatchNodeService.rpc' {
    Assert-Match -Text (Select-ManifestByName -Output $devOut -Name 'node-config') -Pattern '- "ClientRpcRouterNodeService\.rpc"' -Because '默认路由模式下 gate 的依赖门等 ClientRpcRouter,发现不到它 gate 永远过不了依赖门,登录 / 匹配全部 no_target'
    Assert-Match -Text (Select-ManifestByName -Output $battleInfraRun.Output -Name 'battle-node-config') -Pattern '- "MatchNodeService\.rpc"' -Because 'battle 的发现集合只有 Match(battle 自己只 watch 自己那一条发现键,不按 BattleNodeService 前缀看同类,connection-fanout-subsetting-20261106.md §3.4);配置里没有这一条,battle 一个发现范围都没有,启动即拒启'
}

Test-Case '队伍跟随在本地与 K8s 均能发现 TeamAuthority' {
    $teamPrefix = '(?m)^\s*-\s*"TeamNodeService\.rpc"'
    Assert-Match -Text (Select-ManifestByName -Output $devOut -Name 'node-config') -Pattern $teamPrefix -Because 'Scene 从挂载的 node-config 发现 TeamAuthority'
    $localDeploy = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'bin/etc/base_deploy_config.yaml') -Raw
    Assert-Match -Text $localDeploy -Pattern $teamPrefix -Because '本地和 Docker Debug 的基础配置也须发现 TeamAuthority'
}

Test-Case '玩家收件箱:node-config 与 bin/etc 都含 PlayerInboxNodeService.rpc,deadline 门禁核对了 PlayerInboxNodeService' {
    # scene 按这个前缀发现 player_inbox(docs/design/player-inbox-service.md §1.4)。两份前缀表任一漏写,收件箱在那一侧永远拉不到 ——
    # 弱依赖不报错(IB-7),只会表现为「GM 处置永不生效」。
    Assert-Match -Text (Select-ManifestByName -Output $devOut -Name 'node-config') -Pattern '- "PlayerInboxNodeService\.rpc"' -Because 'K8s 的 node ConfigMap 遮蔽镜像里的 bin/etc,前缀必须在生成器里也写出来'
    $authoritativeDeploy = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'bin/etc/base_deploy_config.yaml') -Raw
    Assert-Match -Text $authoritativeDeploy -Pattern '(?m)^\s*-\s*"PlayerInboxNodeService\.rpc"' -Because '本地栈读 bin/etc/base_deploy_config.yaml 的前缀表'
    $okLine = [string]($devOut -split "`r?`n" | Where-Object { $_ -match 'GrpcClient deadline budget OK' } | Select-Object -First 1)
    Assert-Match -Text $okLine -Pattern 'PlayerInboxNodeService' -Because 'Assert-GrpcClientDeadlineBudget 的目标表必须含 PlayerInboxNodeService(scene → player_inbox 的 deadline ≥ zrpc Timeout + 2000)'
    # 消费端开关(交接 player-inbox-handoff-20261015 §6 H1):node-config 的 player_inbox 段整段复制自 git 跟踪的 bin/etc/game_config.yaml,
    # 不由参数决定。不传 -PlayerInboxConsumer 时渲染值就是 yaml 的值 —— 以前钉的是「不传即 false」,那正是例行发布静默关掉消费的根因。
    # 键集合与值都逐项比对:periodic_fetch_minutes 跟着同一段走,以后往这一段加键也不必回来改模板。
    $authoritativeGame = (ConvertFrom-YamlToFlatMap -Text (Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'bin/etc/game_config.yaml') -Raw)).Scalars
    $expectedInboxKeys = @($authoritativeGame.Keys | Where-Object { $_ -like 'player_inbox.*' })
    Assert-True -Condition ($expectedInboxKeys -contains 'player_inbox.consumer_enabled') -Because 'bin/etc/game_config.yaml 必须显式写出 player_inbox.consumer_enabled(本断言与写前门禁的前提)'
    $nodeGame = ConvertTo-UnprefixedScalars -Scalars (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'node-config')).Scalars -Prefix 'data.game_config.yaml.'
    $renderedInboxKeys = @($nodeGame.Keys | Where-Object { $_ -like 'player_inbox.*' })
    Assert-Equal -Expected ($expectedInboxKeys -join ',') -Actual ($renderedInboxKeys -join ',') -Because 'node-config 的 player_inbox 键集合必须与 bin/etc/game_config.yaml 逐项相同(整段复制,不增不减)'
    foreach ($key in $expectedInboxKeys) {
        Assert-Equal -Expected $authoritativeGame[$key] -Actual $nodeGame[$key] -Because "node-config 的 $key 必须与 bin/etc/game_config.yaml 一致(不传 -PlayerInboxConsumer 也一样,开关不由参数渲染)"
    }
}

Test-Case '待寄邮件:node-config 与 bin/etc 都含 MailNodeService.rpc,deadline 门禁核对了 MailNodeService,scene 注入 battle 发件密钥' {
    # scene 按这个前缀发现 mail,以 battle 身份把两包都放不下的战斗掉落寄进邮箱(docs/design/battle-overflow-mail.md)。
    # 任一处漏写都不报错:前缀漏了发现不到 mail,密钥漏了签不了名,条目只会一直留在玩家的待寄队列里。
    Assert-Match -Text (Select-ManifestByName -Output $devOut -Name 'node-config') -Pattern '- "MailNodeService\.rpc"' -Because 'K8s 的 node ConfigMap 遮蔽镜像里的 bin/etc,前缀必须在生成器里也写出来'
    $authoritativeDeploy = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'bin/etc/base_deploy_config.yaml') -Raw
    Assert-Match -Text $authoritativeDeploy -Pattern '(?m)^\s*-\s*"MailNodeService\.rpc"' -Because '本地栈读 bin/etc/base_deploy_config.yaml 的前缀表'
    $okLine = [string]($devOut -split "`r?`n" | Where-Object { $_ -match 'GrpcClient deadline budget OK' } | Select-Object -First 1)
    Assert-Match -Text $okLine -Pattern 'MailNodeService' -Because 'Assert-GrpcClientDeadlineBudget 的目标表必须含 MailNodeService(scene → mail 的 deadline ≥ zrpc Timeout + 2000)'
    $scene = Select-ManifestByName -Output $devOut -Name 'scene'
    Assert-Match -Text $scene -Pattern 'name: MAIL_PRODUCER_SECRET_BATTLE\s+valueFrom:\s+secretKeyRef: \{name: domain-service-secrets, key: mail-producer-battle, optional: false\}' -Because 'scene 签名用的 battle 发件密钥只经 Secret 注入,缺键时 Pod 起不来,而不是带着空密钥让欠玩家的物品寄不出去'
    Assert-NotMatch -Text (Select-ManifestByName -Output $devOut -Name 'gate') -Pattern 'MAIL_PRODUCER_SECRET_BATTLE' -Because '只有 scene 寄信,gate 不该拿到这把密钥(最小权限)'
}

Test-Case '好友:node-config 与 bin/etc 都含 FriendNodeService.rpc,deadline 门禁核对了 FriendNodeService' {
    # scene 按这个前缀发现 friend,送好友外观赠礼之前查 7 天互为好友与拉黑(docs/design/fair-monetization-v2-asset-seams.md §2.5)。
    # 前缀漏写不报错:scene 发现不到它,送礼一直回「服务不可用」(一分不扣)。
    Assert-Match -Text (Select-ManifestByName -Output $devOut -Name 'node-config') -Pattern '- "FriendNodeService\.rpc"' -Because 'K8s 的 node ConfigMap 遮蔽镜像里的 bin/etc,前缀必须在生成器里也写出来'
    $authoritativeDeploy = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'bin/etc/base_deploy_config.yaml') -Raw
    Assert-Match -Text $authoritativeDeploy -Pattern '(?m)^\s*-\s*"FriendNodeService\.rpc"' -Because '本地栈读 bin/etc/base_deploy_config.yaml 的前缀表'
    $okLine = [string]($devOut -split "`r?`n" | Where-Object { $_ -match 'GrpcClient deadline budget OK' } | Select-Object -First 1)
    Assert-Match -Text $okLine -Pattern 'FriendNodeService' -Because 'Assert-GrpcClientDeadlineBudget 的目标表必须含 FriendNodeService(scene → friend 的 deadline ≥ zrpc Timeout + 2000)'
    $deadline = [int](Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'GrpcClient.CallDeadlineMs.FriendNodeService')
    $timeout = [int](Get-EtcValue -RelativePath 'go/friend/etc/friend.yaml' -KeyPath 'Timeout')
    Assert-True -Condition ($deadline -ge $timeout + 2000) -Because "scene 的 deadline($deadline)要不小于好友服务的 zrpc Timeout($timeout)+ 2000:下游先超时,scene 才收得到带真实错误码的应答"
}

Test-Case '好友外观赠礼按区开放:只有 zones 配置写了 cosmeticGiftSendEnabled: true 的区才开,没写、不在配置里、区号对不上都是关' {
    # 区服发行开关(docs/design/fair-monetization-v2-asset-seams.md §6.11)。无版号的区漏配也不能开出赠礼入口,
    # 所以缺省必须是关,并且不能把 bin/etc/game_config.yaml 里给本机开发用的 true 带上集群。
    $readSwitches = {
        param([string]$Output)
        @([regex]::Matches($Output, '(?m)^\s+cosmetic_gift:\s*\n\s+send_enabled: (\S+)\s*$') | ForEach-Object { $_.Groups[1].Value }) -join ','
    }
    Assert-Equal -Expected 'true' -Actual (Get-EtcValue -RelativePath 'bin/etc/game_config.yaml' -KeyPath 'cosmetic_gift.send_enabled') -Because '本机冒烟要能走送礼;它也是下面「不照抄」的对照'
    foreach ($output in @($devOut, $prodRun.Output)) {
        Assert-Equal -Expected 'false' -Actual (& $readSwitches $output) -Because '基线的区不在 zones 配置里:node-config 必须写明关,不能照抄 bin/etc 的 true'
    }

    $fixtureRoot = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-gift-zones-' + [Guid]::NewGuid().ToString('N'))
    $null = [IO.Directory]::CreateDirectory($fixtureRoot)
    try {
        $zonesPath = Join-Path $fixtureRoot 'zones.yaml'
        [IO.File]::WriteAllText($zonesPath, "zones:`n  - name: overseas`n    zoneId: 201`n    cosmeticGiftSendEnabled: true`n  - name: unlicensed`n    zoneId: 202`n", [Text.UTF8Encoding]::new($false))
        $allUp = Invoke-DeployDryRun -Arguments @('-Command', 'all-up', '-DryRun', '-SkipInfra', '-SkipGoSvc', '-SkipJavaSvc', '-ZonesConfigPath', $zonesPath)
        Assert-Equal -Expected 0 -Actual $allUp.ExitCode -Because "all-up 必须成功。输出: $($allUp.Output)"
        Assert-Equal -Expected 'true,false' -Actual (& $readSwitches $allUp.Output) -Because '两个区各取各的:写了 true 的开,没写的关'

        # zone-up(例行发 C++ 包也走它)读同一份配置,不用再传参数;区号对不上就不是同一个区,按关。
        foreach ($case in @(@{ ZoneId = '201'; Expected = 'true' }, @{ ZoneId = '999'; Expected = 'false' })) {
            $zoneUp = Invoke-DeployDryRun -Arguments @('-Command', 'zone-up', '-DryRun', '-ZoneName', 'overseas', '-ZoneId', $case.ZoneId, '-SkipGoSvc', '-SkipJavaSvc', '-ZonesConfigPath', $zonesPath)
            Assert-Equal -Expected 0 -Actual $zoneUp.ExitCode -Because "zone-up 必须成功。输出: $($zoneUp.Output)"
            Assert-Equal -Expected $case.Expected -Actual (& $readSwitches $zoneUp.Output) -Because "zone-up overseas/$($case.ZoneId)"
            # 清单里找不到本区(多半是忘带或带错 -ZonesConfigPath)要告警,否则开着的区会被悄悄关掉;找得到就不打扰。
            Assert-Equal -Expected ($case.Expected -eq 'false') -Actual ($zoneUp.Output -match '\[CosmeticGift\]ZoneNotListed:') -Because "zone-up overseas/$($case.ZoneId) 的告警"
        }

        # 带引号的 "false" 是字符串,转成布尔会变成「开」:必须在任何写操作之前拒绝。
        $quotedPath = Join-Path $fixtureRoot 'zones-quoted.json'
        [IO.File]::WriteAllText($quotedPath, '{"zones":[{"name":"overseas","zoneId":201,"cosmeticGiftSendEnabled":"false"}]}', [Text.UTF8Encoding]::new($false))
        $quoted = Invoke-DeployDryRun -Arguments @('-Command', 'all-up', '-DryRun', '-SkipInfra', '-SkipGoSvc', '-SkipJavaSvc', '-ZonesConfigPath', $quotedPath)
        Assert-True -Condition ($quoted.ExitCode -ne 0) -Because '不是布尔值必须拒绝部署'
        Assert-Match -Text $quoted.Output -Pattern 'cosmeticGiftSendEnabled' -Because '错误要点名写错的键'
        Assert-NotMatch -Text $quoted.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '校验必须先于任何资源变更'
    }
    finally {
        Remove-Item -LiteralPath $fixtureRoot -Recurse -Force
    }
}

Test-Case '内容安全:node-config 与 bin/etc 都含 ContentGuardNodeService.rpc,deadline 门禁核对了 ContentGuardNodeService' {
    # scene 按这个前缀发现内容安全服务,把玩家填写的名字(角色改名、宠物名)送它判定(docs/design/rename-and-content-safety.md §6.6)。
    # 前缀漏写不报错:scene 发现不到它,这些入口一直回「服务不可用」。
    Assert-Match -Text (Select-ManifestByName -Output $devOut -Name 'node-config') -Pattern '- "ContentGuardNodeService\.rpc"' -Because 'K8s 的 node ConfigMap 遮蔽镜像里的 bin/etc,前缀必须在生成器里也写出来'
    $authoritativeDeploy = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'bin/etc/base_deploy_config.yaml') -Raw
    Assert-Match -Text $authoritativeDeploy -Pattern '(?m)^\s*-\s*"ContentGuardNodeService\.rpc"' -Because '本地栈读 bin/etc/base_deploy_config.yaml 的前缀表'
    $okLine = [string]($devOut -split "`r?`n" | Where-Object { $_ -match 'GrpcClient deadline budget OK' } | Select-Object -First 1)
    Assert-Match -Text $okLine -Pattern 'ContentGuardNodeService' -Because 'Assert-GrpcClientDeadlineBudget 的目标表必须含 ContentGuardNodeService(scene → content-guard 的 deadline ≥ zrpc Timeout + 2000)'
    $deadline = [int](Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'GrpcClient.CallDeadlineMs.ContentGuardNodeService')
    $timeout = [int](Get-EtcValue -RelativePath 'go/content_guard/etc/content_guard.yaml' -KeyPath 'Timeout')
    Assert-True -Condition ($deadline -ge $timeout + 2000) -Because "scene 的 deadline($deadline)要不小于内容安全服务的 zrpc Timeout($timeout)+ 2000:下游先超时,scene 才收得到带真实错误码的应答"
    # 「内容安全可有可无」只是本机的写法:本机 bin/etc 写 ContentGuard.Optional: true,K8s 的 node-config(各档位)都不带这一段。
    Assert-Equal -Expected 'true' -Actual (Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'ContentGuard.Optional') -Because '本机不起内容安全时 scene 照样能改名'
    foreach ($nodeConfig in @((Select-ManifestByName -Output $devOut -Name 'node-config'), (Select-ManifestByName -Output $prodRun.Output -Name 'node-config'))) {
        Assert-True -Condition ($null -ne $nodeConfig) -Because 'DryRun 产物里应当有 node-config'
        Assert-True -Condition ($nodeConfig -notmatch '(?m)^\s*ContentGuard:' -and $nodeConfig -notmatch '(?m)^\s+Optional:') -Because '集群上内容安全必须可达:node-config 一旦带上 ContentGuard.Optional,没检过的名字就会被放行'
    }
}

Test-Case '玩家收件箱:-PlayerInboxConsumer 只核对、不改值 —— 与 yaml 一致时放行且渲染值仍取 yaml;不一致时在任何写操作之前拒绝并指向 yaml' {
    # 交接 §6 H1:任何路径都不能渲染出与 bin/etc/game_config.yaml 不同的值。参数保留下来只为把「我认为它开着 / 关着」写进发布命令。
    $yamlValue = Get-EtcValue -RelativePath 'bin/etc/game_config.yaml' -KeyPath 'player_inbox.consumer_enabled'
    Assert-True -Condition ($yamlValue -ceq 'true' -or $yamlValue -ceq 'false') -Because "前提:bin/etc/game_config.yaml 的 player_inbox.consumer_enabled 只能是小写 true / false(实际 '$yamlValue')"
    $same = if ($yamlValue -ceq 'true') { 'on' } else { 'off' }
    $other = if ($same -ceq 'on') { 'off' } else { 'on' }

    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-PlayerInboxConsumer', $same, '-SkipGoSvc', '-SkipJavaSvc'))
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "与 yaml 一致的 -PlayerInboxConsumer $same 必须放行。输出: $($run.Output)"
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $run.Output -Name 'node-config')
    Assert-Equal -Expected $yamlValue -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.game_config.yaml.player_inbox.consumer_enabled') -Because '渲染值只取 yaml'

    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-PlayerInboxConsumer', $other, '-SkipGoSvc', '-SkipJavaSvc'))
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "与 yaml 不一致的 -PlayerInboxConsumer $other 必须拒绝部署,不能渲染出与 yaml 不同的值"
    # 子进程的错误输出可能按控制台宽度折行,这里只断消息开头;完整文本(yaml 实际值、「去改 yaml」)由下文 AST 用例断 Exception.Message。
    Assert-Match -Text $run.Output -Pattern "PlayerInboxConsumer $other 与 bin/etc/game_config\.yaml" -Because '错误必须点名参数值与权威文件'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '核对必须先于任何资源变更'
}

Test-Case '玩家收件箱写前门禁:zone-up 与 infra-up 的写路径入口都先过门禁,之后才有任何 kubectl 写操作' {
    foreach ($entry in @(@{ Name = 'zone-up'; Output = $devOut }, @{ Name = 'infra-up'; Output = $battleInfraRun.Output })) {
        $gateAt = $entry.Output.IndexOf('player-inbox consumer gate: ')
        $firstKubectlAt = $entry.Output.IndexOf('[dry-run] kubectl')
        Assert-True -Condition ($gateAt -ge 0) -Because "$($entry.Name) DryRun 必须经过 Assert-PlayerInboxConsumerGate(写路径入口门禁),否则守卫等于没挂"
        Assert-True -Condition ($firstKubectlAt -lt 0 -or $gateAt -lt $firstKubectlAt) -Because "$($entry.Name) 的门禁必须先于任何 kubectl 写操作,不留半截部署"
    }
    Assert-Match -Text $devOut -Pattern 'player-inbox consumer gate: consumer_enabled=(true|false) \(bin/etc/game_config\.yaml\) enqueue_types=\d+ \(go/player_inbox/etc/player_inbox\.yaml\) head=\S+ worktree=(clean|dirty|unknown) live=\S+ OK' -Because '放行时打一行门禁结果,写明两个值各取自哪份文件,以及 HEAD、两份 yaml 是否已提交、线上交叉核对的结果'
    # DryRun 不读集群:yaml 里消费端关着时 zone-up 本该读 infra 线上的白名单,DryRun 下只能写明跳过;开着时本来就不用读。
    $yamlConsumer = Get-EtcValue -RelativePath 'bin/etc/game_config.yaml' -KeyPath 'player_inbox.consumer_enabled'
    $expectedLive = if ($yamlConsumer -ceq 'false') { 'skipped\(dry-run\)' } else { 'not-needed' }
    Assert-Match -Text $devOut -Pattern "player-inbox consumer gate: [^\r\n]* live=$expectedLive OK" -Because "zone-up DryRun(consumer_enabled=${yamlConsumer})的线上核对必须是 ${expectedLive}:DryRun 不读集群"
}

# 收件箱写前门禁的判定按 AST 抽出直接调用(与上文 deadline 守卫同一做法):三份输入拷到临时目录再改,不碰仓库,也不执行脚本入口。
# 它们用到的 ConvertFrom-YamlToFlatMap / Get-YamlScalar 来自 deploy_capture.ps1 dot-source 的 release_common.ps1;$RepoRoot 由用例自己设。
# 线上交叉核对(Read-PlayerInboxGateLiveFacts)读集群只经 Invoke-ClientEntryKubectl,用例在自己的作用域里换成假函数,不碰真集群。
$inboxGateFunctionNames = @('Get-AuthoritativeScalar', 'Get-PlayerInboxConsumerEnabled', 'Get-PlayerInboxEnqueueTypes',
    'ConvertFrom-PlayerInboxEnqueueTypesText', 'Assert-PlayerInboxConsumerGate', 'Get-PlayerInboxGateSourceState',
    'Read-PlayerInboxGateLiveFacts', 'Test-GlobalGoSvcDeployed')
foreach ($inboxGateFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($inboxGateFunctionNames -contains $inboxGateFnAst.Name) {
        Set-Item -Path "Function:script:$($inboxGateFnAst.Name)" -Value $inboxGateFnAst.Body.GetScriptBlock()
    }
}
foreach ($inboxGateFnName in $inboxGateFunctionNames) {
    if (-not (Test-Path "Function:$inboxGateFnName")) { throw "k8s_deploy.ps1 缺少函数 $inboxGateFnName(收件箱写前门禁被删了?后续断言无意义)" }
}

# 门禁读的全部文件拷到临时目录,把消费开关那一行与 EnqueueTypes 那一行换成给定内容(空串 = 删掉这个键)。返回临时根目录,调用方负责删。
function New-PlayerInboxGateFixture {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$ConsumerLine,
        [Parameter(Mandatory = $true)][string]$EnqueueLine
    )
    $root = Join-Path ([System.IO.Path]::GetTempPath()) ('player-inbox-consumer-gate-' + [guid]::NewGuid().ToString('N'))
    foreach ($rel in @('bin/etc/game_config.yaml', 'go/player_inbox/etc/player_inbox.yaml', 'proto/player_inbox/player_inbox.proto')) {
        $dst = Join-Path $root $rel
        New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dst) | Out-Null
        Copy-Item -LiteralPath (Join-Path (Get-RepoRoot) $rel) -Destination $dst
    }
    # 只换顶格缩进下的真键行:注释行(# 开头)里的同名词不算。恰好一处才改,否则夹具前提不成立。
    foreach ($edit in @(
            @{ File = 'bin/etc/game_config.yaml'; Pattern = '(?m)^([ \t]+)consumer_enabled:[^\r\n]*'; Line = $ConsumerLine }
            @{ File = 'go/player_inbox/etc/player_inbox.yaml'; Pattern = '(?m)^([ \t]+)EnqueueTypes:[^\r\n]*'; Line = $EnqueueLine }
        )) {
        $path = Join-Path $root $edit.File
        $text = Get-Content -LiteralPath $path -Raw
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($text, $edit.Pattern).Count) -Because "夹具前提:$($edit.File) 里恰好一处 /$($edit.Pattern)/"
        $line = $edit.Line
        $mutated = [regex]::Replace($text, $edit.Pattern, { param($m) $m.Groups[1].Value + $line }.GetNewClosure())
        [System.IO.File]::WriteAllText($path, $mutated, [System.Text.UTF8Encoding]::new($false))
    }
    return $root
}

Test-Case '玩家收件箱写前门禁:消费端关 + 入箱白名单非空时拒绝部署(点名两个文件、白名单与豁免开关),-AllowPlayerInboxConsumerOff 才放行;其余组合放行(夹具是临时目录里的配置副本,不碰仓库)' {
    $nonEmpty = 'EnqueueTypes: [PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN, PLAYER_INBOX_MSG_GM_UNBLOCK_CURRENCY_GAIN]'
    $cases = @(
        @{ Consumer = 'false'; Enqueue = $nonEmpty;           Allow = $false; Rejects = $true;  Why = '消费端关、白名单非空、未豁免' }
        @{ Consumer = 'false'; Enqueue = $nonEmpty;           Allow = $true;  Rejects = $false; Why = '显式 -AllowPlayerInboxConsumerOff' }
        @{ Consumer = 'false'; Enqueue = 'EnqueueTypes: []';  Allow = $false; Rejects = $false; Why = '上线第 3–4 步:消费端关、白名单空(回滚下限)' }
        @{ Consumer = 'true';  Enqueue = 'EnqueueTypes: []';  Allow = $false; Rejects = $false; Why = '上线第 5 步:消费端已开、白名单还空' }
        @{ Consumer = 'true';  Enqueue = $nonEmpty;           Allow = $false; Rejects = $false; Why = '上线第 6 步之后的常态' }
    )
    foreach ($case in $cases) {
        $root = New-PlayerInboxGateFixture -ConsumerLine "consumer_enabled: $($case.Consumer)" -EnqueueLine $case.Enqueue
        try {
            $RepoRoot = $root
            $message = ''
            $printed = ''
            try { $printed = [string](Assert-PlayerInboxConsumerGate -AllowConsumerOff $case.Allow 6>&1 3>&1 | Out-String -Width 4096) } catch { $message = $_.Exception.Message }
            if ($case.Rejects) {
                Assert-Match -Text $message -Pattern '^拒绝部署' -Because "$($case.Why):必须拒绝部署,不能只打警告"
                Assert-Match -Text $message -Pattern 'bin/etc/game_config\.yaml has player_inbox\.consumer_enabled=false' -Because '错误必须点名消费开关所在的文件与值'
                Assert-Match -Text $message -Pattern 'PlayerInbox\.EnqueueTypes in go/player_inbox/etc/player_inbox\.yaml is not empty \(PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN, PLAYER_INBOX_MSG_GM_UNBLOCK_CURRENCY_GAIN\)' -Because '错误必须点名白名单所在的文件与内容'
                Assert-Match -Text $message -Pattern '-AllowPlayerInboxConsumerOff' -Because '错误必须写明豁免开关'
                continue
            }
            Assert-Equal -Expected '' -Actual $message -Because "$($case.Why) 必须放行"
            Assert-Match -Text $printed -Pattern "player-inbox consumer gate: consumer_enabled=$($case.Consumer) " -Because "$($case.Why):放行时打一行门禁结果"
            if ($case.Allow) {
                Assert-Match -Text $printed -Pattern 'AllowPlayerInboxConsumerOff let "consumer off, enqueue on" through' -Because '豁免放行必须留下警告,说明新入箱的处置不会执行'
            }
            else {
                Assert-Match -Text $printed -Pattern ' OK' -Because "$($case.Why):正常放行打 OK"
            }
        }
        finally {
            Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
        }
    }
}

Test-Case '负向:收件箱消费开关只认显式写出的小写 true / false;-PlayerInboxConsumer 与 yaml 不一致时门禁拒绝(夹具是临时目录里的配置副本,不碰仓库)' {
    foreach ($bad in @(
            @{ Line = 'consumer_enabled: yes'; Pattern = "consumer_enabled='yes' 只能写小写 true 或 false"; Why = 'yaml-cpp 认 yes,门禁不替你猜' }
            @{ Line = 'consumer_enabled: True'; Pattern = "consumer_enabled='True' 只能写小写 true 或 false"; Why = '大小写不同同样拒绝' }
            @{ Line = ''; Pattern = '查不到 player_inbox\.consumer_enabled'; Why = 'C++ 缺键取 false,部署侧要求显式写出' }
        )) {
        $root = New-PlayerInboxGateFixture -ConsumerLine $bad.Line -EnqueueLine 'EnqueueTypes: []'
        try {
            $RepoRoot = $root
            $message = ''
            try { Assert-PlayerInboxConsumerGate 6>&1 | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern $bad.Pattern -Because "$($bad.Why)(夹具行 '$($bad.Line)')"
        }
        finally {
            Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
        }
    }

    $root = New-PlayerInboxGateFixture -ConsumerLine 'consumer_enabled: true' -EnqueueLine 'EnqueueTypes: []'
    try {
        $RepoRoot = $root
        Assert-PlayerInboxConsumerGate -ExpectedConsumer 'on' 6>&1 | Out-Null
        $message = ''
        try { Assert-PlayerInboxConsumerGate -ExpectedConsumer 'off' 6>&1 | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '-PlayerInboxConsumer off 与 bin/etc/game_config\.yaml 的 player_inbox\.consumer_enabled=true 不一致,拒绝部署' -Because 'yaml 已开消费时,发布命令写 off 必须拒绝(防止以为关了、实际开着)'
        Assert-Match -Text $message -Pattern '改那份 yaml 并提交' -Because '错误必须告诉部署的人去改 yaml,而不是换个参数重跑'
    }
    finally {
        Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
    }
}

# 门禁的线上交叉核对与来源核对(交接 §6 H1 复核):zone 与 infra 分开部署、可以来自不同 commit,只比当前检出的两份 yaml 拦不住
# 「检出旧 commit 重跑 zone-up」与「同一提交里先跑 infra-up」。下面两条把 -LiveFacts / -SourceState 直接交给门禁,不依赖真集群与 git。
$inboxGateNonEmptyLine = 'EnqueueTypes: [PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN, PLAYER_INBOX_MSG_GM_UNBLOCK_CURRENCY_GAIN]'

Test-Case '玩家收件箱写前门禁:线上交叉核对 —— 本次渲染 false 而 infra 线上白名单非空、或本次渲染非空白名单而有 zone 线上没开消费,都在写操作之前拒绝(两份 yaml 本身不矛盾)' {
    # 场景一:开消费之后检出旧 commit 重跑 zone-up。那个 commit 里 consumer_enabled=false、EnqueueTypes=[],静态层放行;infra 线上白名单仍非空。
    $root = New-PlayerInboxGateFixture -ConsumerLine 'consumer_enabled: false' -EnqueueLine 'EnqueueTypes: []'
    try {
        $RepoRoot = $root
        $live = [pscustomobject]@{
            Note = 'infra_enqueue_types=1'; InfraSource = 'configmap/go-svc-player-inbox-config (namespace=contract-infra)'
            InfraEnqueueTypes = [string[]]@('PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN'); ZoneConsumers = $null
        }
        $message = ''
        try { Assert-PlayerInboxConsumerGate -LiveFacts $live 6>&1 3>&1 | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^拒绝部署:this run renders consumer_enabled=false into node-config while PlayerInbox\.EnqueueTypes in the live configmap/go-svc-player-inbox-config \(namespace=contract-infra\) is not empty \(PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN\)' -Because '两份 yaml 不矛盾也要拒绝:另一侧线上已经开了入箱'
        Assert-Match -Text $message -Pattern 'run the script at the current HEAD with an older -NodeImage, or kubectl rollout undo' -Because '拒绝时写明开消费之后该怎么回滚 zone'
        Assert-Match -Text $message -Pattern 'k8s_image\.ps1\)没有这个开关' -Because '包装入口没有豁免开关,拒绝文案必须写明'
        Assert-Match -Text $message -Pattern 'EnqueueTypes 改回 \[\] 并提交、重跑 infra-up\(正常关消费的顺序\),门禁随之放行' -Because '给出包装入口可执行的恢复路径'

        $printed = [string](Assert-PlayerInboxConsumerGate -LiveFacts $live -AllowConsumerOff $true 6>&1 3>&1 | Out-String -Width 4096)
        Assert-Match -Text $printed -Pattern 'AllowPlayerInboxConsumerOff let "consumer off, enqueue on" through' -Because '豁免同样覆盖线上这一层,放行时留下警告'

        $live.InfraEnqueueTypes = [string[]]@()
        $live.Note = 'infra_enqueue_types=0'
        $printed = [string](Assert-PlayerInboxConsumerGate -LiveFacts $live 6>&1 3>&1 | Out-String -Width 4096)
        Assert-Match -Text $printed -Pattern 'live=infra_enqueue_types=0 OK' -Because 'infra 线上白名单已清空(正常关消费的顺序)时放行,门禁行写明线上核对结果'
    }
    finally {
        Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
    }

    # 场景二:开消费与填白名单在同一次提交里,先跑了 infra-up(或 all-up)。静态层放行;有 zone 线上还没开。
    $root = New-PlayerInboxGateFixture -ConsumerLine 'consumer_enabled: true' -EnqueueLine $inboxGateNonEmptyLine
    try {
        $RepoRoot = $root
        $live = [pscustomobject]@{
            Note = 'zones_consumer_enabled=1/3'; InfraSource = ''; InfraEnqueueTypes = $null
            ZoneConsumers = @(
                [pscustomobject]@{ Namespace = 'mmorpg-zone-a'; Value = 'true' }
                [pscustomobject]@{ Namespace = 'mmorpg-zone-b'; Value = 'false' }
                [pscustomobject]@{ Namespace = 'mmorpg-zone-c'; Value = '' }
            )
        }
        $message = ''
        try { Assert-PlayerInboxConsumerGate -LiveFacts $live 6>&1 3>&1 | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^拒绝部署:this run renders a non-empty PlayerInbox\.EnqueueTypes \(PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN, PLAYER_INBOX_MSG_GM_UNBLOCK_CURRENCY_GAIN\) into the player-inbox ConfigMap' -Because '有 zone 线上没开消费时,不能先部署白名单'
        Assert-Match -Text $message -Pattern ': mmorpg-zone-b=false, mmorpg-zone-c=absent\. ' -Because '点名每个没开消费的 zone,缺键记 absent(C++ 缺键取 false)'
        Assert-NotMatch -Text $message -Pattern 'mmorpg-zone-a=' -Because '已开消费的 zone 不点名'
        Assert-Match -Text $message -Pattern 'all-up -SkipInfra' -Because 'all-up 先部署白名单、后部署 zone,拒绝文案写明不能一步完成'

        $live.ZoneConsumers = @([pscustomobject]@{ Namespace = 'mmorpg-zone-a'; Value = 'true' })
        $live.Note = 'zones_consumer_enabled=1/1'
        $printed = [string](Assert-PlayerInboxConsumerGate -LiveFacts $live 6>&1 3>&1 | Out-String -Width 4096)
        Assert-Match -Text $printed -Pattern 'live=zones_consumer_enabled=1/1 OK' -Because '全部 zone 线上都开了消费时放行'

        $live.ZoneConsumers = @()
        $live.Note = 'zones_consumer_enabled=0/0'
        $printed = [string](Assert-PlayerInboxConsumerGate -LiveFacts $live 6>&1 3>&1 | Out-String -Width 4096)
        Assert-Match -Text $printed -Pattern 'live=zones_consumer_enabled=0/0 OK' -Because '还没有任何 zone(新集群)时放行:之后的 zone-up 渲染 yaml 里的 true'
    }
    finally {
        Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
    }

    # 场景三:关消费的第一步(白名单改回 [])。本次不渲染非空白名单,zone 线上关着也不拒绝。
    $root = New-PlayerInboxGateFixture -ConsumerLine 'consumer_enabled: true' -EnqueueLine 'EnqueueTypes: []'
    try {
        $RepoRoot = $root
        $live = [pscustomobject]@{
            Note = 'not-needed'; InfraSource = ''; InfraEnqueueTypes = $null
            ZoneConsumers = @([pscustomobject]@{ Namespace = 'mmorpg-zone-b'; Value = 'false' })
        }
        $printed = [string](Assert-PlayerInboxConsumerGate -LiveFacts $live 6>&1 3>&1 | Out-String -Width 4096)
        Assert-Match -Text $printed -Pattern 'enqueue_types=0 [^\r\n]* OK' -Because '白名单为空时,zone 线上开没开都不影响放行'
    }
    finally {
        Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case '玩家收件箱写前门禁:两份 yaml 带未提交改动时,staging / prod 真部署拒绝、其余只告警;门禁行写明 HEAD 与工作区状态;-AllowPlayerInboxConsumerOff 不豁免这一条' {
    $root = New-PlayerInboxGateFixture -ConsumerLine 'consumer_enabled: true' -EnqueueLine 'EnqueueTypes: []'
    try {
        $RepoRoot = $root
        $dirty = [pscustomobject]@{ Ok = $true; Head = '0123456789ab'; DirtyFiles = [string[]]@('bin/etc/game_config.yaml'); Reason = '' }
        $message = ''
        try { Assert-PlayerInboxConsumerGate -SourceState $dirty -RequireCommittedSources $true -AllowConsumerOff $true 6>&1 3>&1 | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^拒绝部署:uncommitted changes against HEAD 0123456789ab in bin/etc/game_config\.yaml' -Because '本机联调改了 consumer_enabled 却没提交,staging / prod 的真部署必须拒绝,豁免开关也不放行'
        Assert-Match -Text $message -Pattern '先提交或还原这两份文件再部署' -Because '拒绝文案给出出路'

        $printed = [string](Assert-PlayerInboxConsumerGate -SourceState $dirty 6>&1 3>&1 | Out-String -Width 4096)
        Assert-Match -Text $printed -Pattern 'rendering with working-tree values this time' -Because 'dev 档与 DryRun 只告警'
        Assert-Match -Text $printed -Pattern 'head=0123456789ab worktree=dirty live=not-read OK' -Because '门禁行写明 HEAD 与工作区状态'

        $unknown = [pscustomobject]@{ Ok = $false; Head = ''; DirtyFiles = [string[]]@(); Reason = 'git is not on PATH' }
        $message = ''
        try { Assert-PlayerInboxConsumerGate -SourceState $unknown -RequireCommittedSources $true 6>&1 3>&1 | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^拒绝部署:cannot tell whether bin/etc/game_config\.yaml / go/player_inbox/etc/player_inbox\.yaml are committed \(git is not on PATH\)' -Because '判不出来源时 staging / prod fail-closed'

        $clean = [pscustomobject]@{ Ok = $true; Head = '0123456789ab'; DirtyFiles = [string[]]@(); Reason = '' }
        $printed = [string](Assert-PlayerInboxConsumerGate -SourceState $clean -RequireCommittedSources $true 6>&1 3>&1 | Out-String -Width 4096)
        Assert-Match -Text $printed -Pattern 'head=0123456789ab worktree=clean live=not-read OK' -Because '两份 yaml 都已提交时放行'

        $message = ''
        try { Assert-PlayerInboxConsumerGate -RequireCommittedSources $true 6>&1 3>&1 | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^内部错误' -Because '要求核对来源却没给 -SourceState,不能静默放行'
    }
    finally {
        Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
    }

    # Get-PlayerInboxGateSourceState 对仓库本身(只读 git):两份文件都被跟踪,HEAD 是 12 位短 sha;脏文件只可能是这两份之一。
    $RepoRoot = Get-RepoRoot
    $state = Get-PlayerInboxGateSourceState
    Assert-True -Condition ([bool]$state.Ok) -Because "仓库里两份 yaml 必须被 git 跟踪(Reason: $($state.Reason))"
    Assert-Match -Text $state.Head -Pattern '^[0-9a-f]{12,40}$' -Because 'Head 是至少 12 位的小写短 sha(--short=12 遇到前缀冲突会变长)'
    foreach ($file in @($state.DirtyFiles)) {
        Assert-True -Condition ($file -in @('bin/etc/game_config.yaml', 'go/player_inbox/etc/player_inbox.yaml')) -Because "DirtyFiles 只列这两份文件(实际 '$file')"
    }
}

# Read-PlayerInboxGateLiveFacts:在临时夹具上按给定命令 / 开关调用,读集群出口换成本函数作用域里的假 kubectl(按规则表第一条命中回应,
# 没命中即 throw —— DryRun 或「不需要读」时任何一次集群读都会让用例变红)。返回 { Facts; Calls; Error }。
function Invoke-PlayerInboxLiveFactsCase {
    param(
        [Parameter(Mandatory = $true)][string]$Root,
        [Parameter(Mandatory = $true)][string]$Command,
        [bool]$DryRun = $false,
        [bool]$SkipInfra = $false,
        [AllowEmptyString()][string]$GoSvcRegistry = 'registry.invalid/contract',
        [object[]]$Rules = @()
    )
    # 被测函数按动态作用域读这些脚本级参数(同名参数在 k8s_deploy.ps1 里的含义)。
    $RepoRoot = $Root
    $SkipGoSvc = $false
    $InfraNamespace = 'contract-infra'
    $NamespacePrefix = 'mmorpg-zone'
    $KubeContext = 'contract-inbox-ctx'
    $KubeConfig = ''
    $GoSvcCatalogue = @{ 'player-inbox' = @{ ConfigMap = 'go-svc-player-inbox-config'; ConfigFile = 'player_inbox.yaml' } }
    $calls = [System.Collections.Generic.List[string]]::new()
    function Invoke-ClientEntryKubectl {
        param(
            [Parameter(Mandatory = $true)][string[]]$KubectlArgs,
            [Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeContext,
            [Parameter(Mandatory = $true)][AllowEmptyString()][string]$KubeConfig,
            [switch]$AllowFailure,
            [switch]$CaptureOutput
        )
        $line = $KubectlArgs -join ' '
        $calls.Add($line)
        foreach ($rule in $Rules) {
            if ($line -match $rule.Pattern) {
                return [pscustomobject]@{ ExitCode = [int]$rule.ExitCode; Stdout = [string]$rule.Stdout; Stderr = [string]$rule.Stderr }
            }
        }
        throw "假 kubectl:没有规则命中这次调用(本不该读集群?):kubectl $line"
    }
    $facts = $null
    $message = ''
    try { $facts = Read-PlayerInboxGateLiveFacts } catch { $message = $_.Exception.Message }
    return [pscustomobject]@{ Facts = $facts; Calls = @($calls); Error = $message }
}

Test-Case '玩家收件箱写前门禁:Read-PlayerInboxGateLiveFacts 按本次渲染哪一侧只读另一侧(DryRun 与不需要时不读集群;读不到 fail-closed;只认 -NamespacePrefix 下的 zone)' {
    $infraPattern = '^get configmap go-svc-player-inbox-config -n contract-infra --ignore-not-found -o json$'
    $zonesPattern = '^get configmap --all-namespaces --field-selector metadata\.name=node-config -o json$'
    $infraJson = @{
        apiVersion = 'v1'; kind = 'ConfigMap'; metadata = @{ name = 'go-svc-player-inbox-config'; namespace = 'contract-infra' }
        data = @{ 'player_inbox.yaml' = "Name: player_inbox`nPlayerInbox:`n  AdminTokenEnv: PLAYER_INBOX_ADMIN_TOKEN`n  EnqueueTypes:`n    - PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN`n" }
    } | ConvertTo-Json -Depth 6
    $zonesJson = @{
        items = @(
            @{ metadata = @{ name = 'node-config'; namespace = 'mmorpg-zone-a' }; data = @{ 'game_config.yaml' = "ZoneId: 1`nplayer_inbox:`n  consumer_enabled: true`n  periodic_fetch_minutes: 30`n" } }
            @{ metadata = @{ name = 'node-config'; namespace = 'mmorpg-zone-b' }; data = @{ 'game_config.yaml' = "ZoneId: 2`n" } }
            @{ metadata = @{ name = 'node-config'; namespace = 'other-app' }; data = @{ 'settings.yaml' = 'x: 1' } }
        )
    } | ConvertTo-Json -Depth 8
    $brokenZonesJson = @{
        items = @(@{ metadata = @{ name = 'node-config'; namespace = 'mmorpg-zone-a' }; data = @{ 'base_deploy_config.yaml' = 'x: 1' } })
    } | ConvertTo-Json -Depth 8

    $offRoot = New-PlayerInboxGateFixture -ConsumerLine 'consumer_enabled: false' -EnqueueLine 'EnqueueTypes: []'
    $onRoot = New-PlayerInboxGateFixture -ConsumerLine 'consumer_enabled: true' -EnqueueLine $inboxGateNonEmptyLine
    try {
        $r = Invoke-PlayerInboxLiveFactsCase -Root $offRoot -Command 'zone-up' -DryRun $true
        Assert-Equal -Expected '' -Actual $r.Error -Because 'DryRun 不应失败'
        Assert-Equal -Expected 0 -Actual $r.Calls.Count -Because 'DryRun 不读集群'
        Assert-Equal -Expected 'skipped(dry-run)' -Actual $r.Facts.Note -Because 'DryRun 写明跳过了线上核对'
        Assert-True -Condition ($null -eq $r.Facts.InfraEnqueueTypes -and $null -eq $r.Facts.ZoneConsumers) -Because 'DryRun 两侧都没读'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $offRoot -Command 'zone-up' -Rules @(@{ Pattern = $infraPattern; ExitCode = 0; Stdout = $infraJson })
        Assert-Equal -Expected '' -Actual $r.Error -Because 'zone-up 渲染 false 时读 infra 线上的白名单'
        Assert-Equal -Expected 1 -Actual $r.Calls.Count -Because '只读 infra 那一份 ConfigMap'
        Assert-Equal -Expected 'PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN' -Actual (@($r.Facts.InfraEnqueueTypes) -join ',') -Because '线上白名单按块式列表解析'
        Assert-Equal -Expected 'infra_enqueue_types=1' -Actual $r.Facts.Note -Because 'Note 写明线上白名单项数'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $offRoot -Command 'zone-up' -Rules @(@{ Pattern = $infraPattern; ExitCode = 0; Stdout = '' })
        Assert-True -Condition ($null -ne $r.Facts.InfraEnqueueTypes -and @($r.Facts.InfraEnqueueTypes).Count -eq 0) -Because 'ConfigMap 不存在(收件箱没部署)按空白名单算,但要记成「读过」'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $offRoot -Command 'zone-up' -Rules @(@{ Pattern = $infraPattern; ExitCode = 1; Stdout = ''; Stderr = 'connection refused' })
        Assert-Match -Text $r.Error -Pattern '读取线上 configmap/go-svc-player-inbox-config \(namespace=contract-infra\) 失败\(kubectl 退出码 1\)' -Because '读不到不等于入箱关着:fail-closed'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $offRoot -Command 'all-up'
        Assert-Equal -Expected 0 -Actual $r.Calls.Count -Because 'all-up 先部署全局 Go 服务时不读 infra:Apply-Infra 先写 yaml 的白名单,zone 才滚动'
        Assert-Equal -Expected 'not-needed' -Actual $r.Facts.Note -Because 'all-up 带全局 Go 服务、白名单为空时两侧都不用读'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $offRoot -Command 'all-up' -SkipInfra $true -Rules @(@{ Pattern = $infraPattern; ExitCode = 0; Stdout = $infraJson })
        Assert-Equal -Expected 1 -Actual $r.Calls.Count -Because 'all-up -SkipInfra 不重写白名单,要读 infra 线上的值'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $onRoot -Command 'zone-up'
        Assert-Equal -Expected 0 -Actual $r.Calls.Count -Because 'zone-up 渲染 true 时不用读集群'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $onRoot -Command 'infra-up' -Rules @(@{ Pattern = $zonesPattern; ExitCode = 0; Stdout = $zonesJson })
        Assert-Equal -Expected '' -Actual $r.Error -Because 'infra-up 渲染非空白名单时读各 zone 线上的 node-config'
        Assert-Equal -Expected 'mmorpg-zone-a=true,mmorpg-zone-b=' -Actual ((@($r.Facts.ZoneConsumers) | ForEach-Object { "$($_.Namespace)=$($_.Value)" }) -join ',') -Because '只认 -NamespacePrefix 下的 namespace;缺键记空串'
        Assert-Equal -Expected 'zones_consumer_enabled=1/2' -Actual $r.Facts.Note -Because 'Note 写明开着的 zone 数'
        $RepoRoot = $onRoot
        $message = ''
        try { Assert-PlayerInboxConsumerGate -LiveFacts $r.Facts 6>&1 3>&1 | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern 'mmorpg-zone-b=absent' -Because '读到的事实交给门禁后,缺键的 zone 被拒绝并点名'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $onRoot -Command 'infra-up' -GoSvcRegistry ''
        Assert-Equal -Expected 0 -Actual $r.Calls.Count -Because '没给 -GoSvcRegistry 就不部署白名单,不用读 zone'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $onRoot -Command 'infra-up' -Rules @(@{ Pattern = $zonesPattern; ExitCode = 0; Stdout = $brokenZonesJson })
        Assert-Match -Text $r.Error -Pattern 'mmorpg-zone-a 的 ConfigMap node-config 没有 data\.game_config\.yaml' -Because 'zone 的 node-config 形状不对时 fail-closed'

        $r = Invoke-PlayerInboxLiveFactsCase -Root $onRoot -Command 'infra-up' -Rules @(@{ Pattern = $zonesPattern; ExitCode = 1; Stdout = ''; Stderr = 'forbidden' })
        Assert-Match -Text $r.Error -Pattern '读取各 zone 线上的 ConfigMap node-config 失败\(kubectl 退出码 1\)' -Because '列不出各 zone(例如没有跨 namespace 的读权限)时 fail-closed'
    }
    finally {
        Remove-Item -LiteralPath $offRoot -Recurse -Force -ErrorAction SilentlyContinue
        Remove-Item -LiteralPath $onRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case 'LogQL 契约:告警文件里 C++ 侧的固定查询只用 C++ 日志 sidecar 真会打的流标签,统一写 {job="cpp_nodes", service="<节点>"}' {
    # C++ 业务日志只落文件,由 sidecar(Get-CppLogSidecarConfigAlloy)读文件送 Loki;流标签只有 external_labels、stage.labels、
    # stage.static_labels 三处给出的那些。用了别的标签(以前是 app=~"scene.*"、app="battle")的选择器匹配不到任何流,查询恒为空,值班会误判「没有问题」。
    # 核对写了 C++ 侧固定查询的三份告警文件;asset-channel / data-service-audit 两份的 {app=...} 写法 2026-11-05 改正后纳入。
    $sidecar = Select-ManifestByName -Output $devOut -Name 'cpp-log-sidecar'
    Assert-True -Condition (-not [string]::IsNullOrWhiteSpace($sidecar)) -Because '前提:zone-up DryRun 输出里有 sidecar 的 Alloy 配置'
    $labels = New-Object System.Collections.Generic.HashSet[string]
    $blocks = @([regex]::Matches($sidecar, '(?s)external_labels\s*=\s*\{(?<b>[^}]*)\}')) +
        @([regex]::Matches($sidecar, '(?s)stage\.(?:static_)?labels\s*\{\s*values\s*=\s*\{(?<b>[^}]*)\}'))
    foreach ($block in $blocks) {
        foreach ($m in [regex]::Matches($block.Groups['b'].Value, '(?<k>[A-Za-z_][A-Za-z0-9_]*)\s*=')) { [void]$labels.Add($m.Groups['k'].Value) }
    }
    foreach ($expected in @('job', 'service', 'zone', 'level')) {
        Assert-True -Condition ($labels.Contains($expected)) -Because "前提:sidecar 的流标签里有 ${expected}(实际:$(@($labels) -join ', '))"
    }
    Assert-True -Condition (-not $labels.Contains('app')) -Because 'sidecar 不打 app 标签;以后真加了它,本用例的前提就要重看'

    # 固定查询一律带行过滤,所以选择器 = 后面紧跟 |= / |~ 的 {...}。PromQL 不用 |,文件头说明里举的反例后面也不跟 |,都不会被抽到。
    # MinSelectors 是各文件当前的条数:少了说明写法变了、本用例抽不到,先查是不是漏核。
    # 2026-11-27:asset-channel 的十条信号导出成指标、改成 PromQL 规则(battle-settlement-alerts.yaml / persist-version-skew-alerts.yaml),
    # 只剩停机时才打的 battle_sql_outcome_unflushed_at_shutdown 一条(进程随即退出,抓取等不到计数)。
    # player-inbox 的九条同日全部改成 PromQL(scene.player-inbox 组),文件头已没有 LogQL;条目留着,以后再写 LogQL 照样逐条核标签。
    $alertFiles = @(
        @{ Path = 'deploy/k8s/player-inbox-alerts.yaml'; MinSelectors = 0; Prefix = '^job="cpp_nodes", service="scene"' },
        @{ Path = 'deploy/k8s/asset-channel-alerts.yaml'; MinSelectors = 1; Prefix = '^job="cpp_nodes", service="(scene|battle)"' },
        @{ Path = 'deploy/k8s/data-service-audit-alerts.yaml'; MinSelectors = 1; Prefix = '^job="cpp_nodes", service="scene"' }
    )
    foreach ($file in $alertFiles) {
        $alerts = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) $file.Path) -Raw
        $selectors = @([regex]::Matches($alerts, '\{(?<sel>[^{}]*)\}\s*\|[=~]'))
        Assert-True -Condition ($selectors.Count -ge $file.MinSelectors) -Because "$($file.Path) 的 C++ 侧固定查询至少 $($file.MinSelectors) 条(实际 $($selectors.Count));少了说明写法变了、本用例抽不到"
        foreach ($selector in $selectors) {
            $text = $selector.Groups['sel'].Value
            foreach ($m in [regex]::Matches($text, '(?<k>[A-Za-z_][A-Za-z0-9_]*)\s*(?:=~|!~|!=|=)')) {
                Assert-True -Condition ($labels.Contains($m.Groups['k'].Value)) -Because "$($file.Path):LogQL 选择器 {$text} 用了 sidecar 不打的标签 $($m.Groups['k'].Value)(sidecar 只有:$(@($labels) -join ', '))"
            }
            Assert-Match -Text $text -Pattern $file.Prefix -Because "$($file.Path):C++ 侧选择器统一以 job=`"cpp_nodes`", service=`"<节点>`" 开头(实际 {$text})"
        }
    }
}

# 包装入口的透传:只从 AST 取出 dev_tools.ps1 / k8s_image.ps1 里的透传函数(照 dev_tools_merge_zone_contract.tests.ps1),
# 把 $ScriptDir 指到临时目录里的假下游脚本 —— 不起 kubectl、不 build 镜像,只看下游收没收到、收到什么。
function Get-ToolScriptFunctionText {
    param(
        [Parameter(Mandatory = $true)][string]$ScriptName,
        [Parameter(Mandatory = $true)][string]$FunctionName
    )
    $path = Join-Path (Get-ToolsScriptsDir) $ScriptName
    $parseErrors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseFile($path, [ref]$null, [ref]$parseErrors)
    if ($parseErrors.Count) { throw "$ScriptName 解析失败: $($parseErrors | Out-String)" }
    $definition = $ast.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $FunctionName }, $true)
    if ($null -eq $definition) { throw "$ScriptName 里找不到函数 $FunctionName(契约测试的前提被改掉了)" }
    return $definition.Extent.Text
}
function Invoke-GateRouterModePassthrough {
    param(
        [Parameter(Mandatory = $true)][string]$SourceScript,
        [Parameter(Mandatory = $true)][string]$WrapperFunction,
        [Parameter(Mandatory = $true)][hashtable]$WrapperArgs,
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Mode
    )
    $fakeDir = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-gate-router-passthrough-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $fakeDir | Out-Null
    try {
        # 假下游刻意写成**简单脚本**(无 CmdletBinding / [Parameter]):包装函数 splat 过来的其余具名参数
        # 落进 $args,不会报"找不到参数";只把 GateRouterMode 的实收值打出来,没收到就是 <unset>。
        $fakeBody = 'param($GateRouterMode = "<unset>") "GateRouterMode=$GateRouterMode"'
        foreach ($downstream in @('k8s_deploy.ps1', 'k8s_image.ps1')) {
            Set-Content -LiteralPath (Join-Path $fakeDir $downstream) -Value $fakeBody -Encoding utf8
        }
        # 被测函数按动态作用域读调用方的 $ScriptDir / $GateRouterMode 等脚本级参数,这里放进本函数作用域;
        # 其余参数未定义即 $null,假下游不关心。k8s_image.ps1 的 Invoke-K8sDeploy 还要调 Get-ImageRef,给个替身。
        $ScriptDir = $fakeDir
        $GateRouterMode = $Mode
        function Get-ImageRef { return 'registry.invalid/test/mmorpg-node:0123456789ab' }
        . ([scriptblock]::Create((Get-ToolScriptFunctionText -ScriptName $SourceScript -FunctionName $WrapperFunction)))
        return (& $WrapperFunction @WrapperArgs | Out-String)
    }
    finally {
        Remove-Item -LiteralPath $fakeDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
Test-Case 'dev_tools / k8s_image 的 -GateRouterMode:留空不透传(由 k8s_deploy.ps1 默认值接管),显式给值才透传' {
    $wrappers = @(
        @{ Source = 'dev_tools.ps1'; Function = 'Invoke-K8sDeploy'; Args = @{ K8sCommand = 'zone-up' } },
        @{ Source = 'dev_tools.ps1'; Function = 'Invoke-K8sImage'; Args = @{ ImageCommand = 'release-zone' } },
        @{ Source = 'k8s_image.ps1'; Function = 'Invoke-K8sDeploy'; Args = @{ DeployCommand = 'zone-up' } }
    )
    foreach ($w in $wrappers) {
        $label = "$($w.Source) $($w.Function)"
        $unset = Invoke-GateRouterModePassthrough -SourceScript $w.Source -WrapperFunction $w.Function -WrapperArgs $w.Args -Mode ''
        Assert-Match -Text $unset -Pattern 'GateRouterMode=<unset>' -Because "$label 留空时不得透传:默认值只允许存在于 k8s_deploy.ps1 一处,透传空串还会被下游 ValidateSet 拒掉"
        $rollback = Invoke-GateRouterModePassthrough -SourceScript $w.Source -WrapperFunction $w.Function -WrapperArgs $w.Args -Mode '0'
        Assert-Match -Text $rollback -Pattern 'GateRouterMode=0' -Because "$label 必须能把回退值 0 透传下去,否则从包装入口无法回退到直连模式"
    }
    foreach ($target in @(@{ Name = 'dev_tools.ps1'; Command = 'help' }, @{ Name = 'k8s_image.ps1'; Command = 'list-refs' })) {
        $run = Invoke-ToolScript -ScriptName $target.Name -Arguments @('-Command', $target.Command, '-GateRouterMode', '2')
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "$($target.Name) 的 -GateRouterMode 只收 空 / 0 / 1,拼错必须在入口被拒"
        Assert-Match -Text $run.Output -Pattern 'GateRouterMode' -Because '不能把其他执行错误误判为参数校验成功'
    }
}
Test-Case 'scene(Deployment)就绪探针探 gRPC 口 50000 并声明该端口;Agones Fleet 不加任何 K8s 探针' {
    $block = Select-ManifestByName -Output $devOut -Name 'scene'
    Assert-Match -Text $block -Pattern 'kind: Deployment' -Because '必须检查 Deployment 模式的 scene'
    Assert-Match -Text $block -Pattern 'containerPort: 50000\s+name: grpc' -Because 'gRPC=TCP+30000,探针端口必须有对应声明'
    Assert-Match -Text $block -Pattern 'readinessProbe:\s+tcpSocket:\s+port: 50000\s+periodSeconds: 5\s+failureThreshold: 3' -Because 'C++ 尚无 grpc.health.v1,用实际监听的 gRPC 口'
    Assert-NotMatch -Text $block -Pattern 'livenessProbe|startupProbe' -Because '会杀容器的探针在没有启动耗时实测前不加'
    $fleet = Select-ManifestByName -Output $agonesOut -Name 'scene'
    Assert-Match -Text $fleet -Pattern 'kind: Fleet' -Because '必须检查真正的 Fleet'
    Assert-NotMatch -Text $fleet -Pattern 'livenessProbe|startupProbe|readinessProbe' -Because 'GameServer Pod 是 restartPolicy: Never,杀容器 = 销毁 GameServer;就绪交给 Agones SDK'
}
Test-Case 'node-config 与 battle-node-config 原样镜像 battle_rewards.json，Deployment 与 Agones 均不依赖被遮蔽的镜像配置' {
    $expected = ((Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'bin/etc/battle_rewards.json') -Raw -Encoding utf8) -replace "`r`n", "`n").TrimEnd()
    foreach ($case in @(
        @{ Label = 'zone Deployment'; Output = $devOut; Name = 'node-config' }
        @{ Label = 'zone Agones'; Output = $agonesOut; Name = 'node-config' }
        @{ Label = 'battle Deployment'; Output = $battleInfraRun.Output; Name = 'battle-node-config' }
        @{ Label = 'battle Agones'; Output = $battleZoneRedisFleetRun.Output; Name = 'battle-node-config' }
    )) {
        $block = Select-ManifestByName -Output $case.Output -Name $case.Name
        Assert-True -Condition ($null -ne $block) -Because "$($case.Label) 必须生成 $($case.Name)"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, '(?m)^  battle_rewards\.json:\s*\|').Count) -Because "$($case.Label) 的奖励配置只能出现一次"
        $actual = (Get-ConfigMapEmbeddedText -Block $block -FileName 'battle_rewards.json').TrimEnd()
        Assert-True -Condition ($actual -ceq $expected) -Because "$($case.Label) 的奖励 JSON 必须逐字等于 bin/etc/battle_rewards.json（仅归一化换行与块尾空行），不能另写一份额度或丢失策略配置"
        $null = $actual | ConvertFrom-Json -ErrorAction Stop
    }
}

Test-Case 'battle 配置必须满足独立票据密钥与权威连接上限' {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $battleInfraRun.Output -Name 'battle-node-config')
    Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath 'data.base_deploy_config.yaml.BattleTokenSecret') -ceq '') -Because 'battle 票据密钥明文不进 ConfigMap(经 Secret battle-token 注入,config.cpp 用环境变量覆盖)'
    Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath 'data.base_deploy_config.yaml.GateTokenSecret') -ceq '') -Because 'gate 令牌明文同样不进 battle-node-config'
    Assert-True -Condition (-not ([string]$battleInfraRun.Output).Contains($BattleTestEnv.MMORPG_BATTLE_TOKEN_SECRET)) -Because 'battle 密钥必须来自独立环境注入,整份输出不得出现它的值'
    $battle = Select-WorkloadSecretDoc -Output $battleInfraRun.Output -Name 'battle' -Label 'battle'
    foreach ($secretName in @('battle-token', 'gate-token')) {
        Assert-WorkloadSecretEnvRef -Doc $battle -SecretName $secretName -Label 'battle'
        Assert-WorkloadSecretHash -Doc $battle -SecretName $secretName -Value $BattleTestEnv[$WorkloadSecretSpecs[$secretName].Env] -Label 'battle'
    }
    Assert-NoWorkloadSecret -Doc $battle -SecretName 'spectate-token' -Label 'battle'
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'BattleMaxConnections') -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.base_deploy_config.yaml.BattleMaxConnections') -Because '连接上限必须取权威配置'
    Assert-Match -Text (Select-ManifestByName -Output $battleInfraRun.Output -Name 'battle-node-config') -Pattern 'etcd.contract-battle-infra:2379' -Because 'battle 必须连接调用方指定的隔离 infra'
}
Test-Case 'battle-node-config 同样整块带 GrpcClient(battle 也是 C++ 节点,整目录挂载同样遮蔽镜像),且 infra-up 入口同样先过 deadline 预算门禁' {
    Assert-GrpcClientBlockMirrored -Output $battleInfraRun.Output -ConfigMapName 'battle-node-config'
    Assert-Match -Text $battleInfraRun.Output -Pattern 'GrpcClient deadline budget OK' -Because 'infra-up 与 zone-up 走同一个写路径门禁(Assert-GrpcClientDeadlineBudget)'
}
Test-Case 'BattleReplicas=0 不装配 battle，不删除现有池，也不要求 battle 密钥' {
    $env2 = @{} + $ProdEnv
    $env2['MMORPG_BATTLE_TOKEN_SECRET'] = ''
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-BattleReplicas','0','-ReleaseProfile','prod')) -Env $env2
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because '显式不装配时不能要求无关密钥'
    Assert-True -Condition ($null -eq (Select-ManifestByName -Output $run.Output -Name 'battle')) -Because '0 不生成 Deployment'
    Assert-True -Condition ($null -eq (Select-ManifestByName -Output $run.Output -Name 'battle-node-config')) -Because '0 不生成 battle 配置'
    Assert-NotMatch -Text $run.Output -Pattern 'delete (deployment|deploy) battle' -Because '不装配不等于销毁已运行战斗'
}

# 金丝雀 battle 池(-CanaryBattleReplicas,发布轨道设计 §2.6,批 3b)。
$canaryBattleImage = 'registry.invalid/test/mmorpg-node:fedcba987654'
$canaryBattleArgs = @('-CanaryBattleReplicas', '2', '-CanaryNodeImage', $canaryBattleImage)

Test-Case '发布轨道:infra-up -CanaryBattleReplicas 另起 battle-canary(Deployment 形态),换镜像、换 app 标签、写 canary,稳定版 battle 不变' {
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + $canaryBattleArgs) -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "带金丝雀 battle 池的 infra-up DryRun 必须成功。输出: $($run.Output)"
    $canary = Select-ReleaseTrackWorkload -Output $run.Output -Kind 'Deployment' -Name 'battle-canary'
    Assert-Match -Text $canary -Pattern ('image: ' + [regex]::Escape($canaryBattleImage)) -Because '金丝雀 battle 跑 -CanaryNodeImage'
    Assert-Match -Text $canary -Pattern '(?m)^  replicas: 2\s*$' -Because '副本数取 -CanaryBattleReplicas'
    Assert-Match -Text $canary -Pattern $releaseTrackCanaryEnv -Because '金丝雀 battle 必须写 MMORPG_RELEASE_TRACK=canary,注册进 etcd 的轨道才是 canary'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($canary, 'name: MMORPG_RELEASE_TRACK').Count) -Because '只写一份发布轨道 env'
    Assert-Match -Text $canary -Pattern $releaseTrackCanaryPodLabel -Because 'Pod 模板带轨道标签'
    Assert-True -Condition ([regex]::Matches($canary, '\bapp:[ \t]*battle-canary\b').Count -ge 2) -Because 'selector 与 Pod 模板都换成 app: battle-canary'
    Assert-NotMatch -Text $canary -Pattern '(?m)\bapp:[ \t]*battle[ \t]*(\r?$|[,}])' -Because '不能带稳定版 battle 的 app 标签,两个 Deployment 的 selector 不能重叠'
    foreach ($envName in @('GLOBAL_MATCH_ENABLED', 'PHYSICAL_REGION', 'MATCH_PROBE_SECRET', 'MMORPG_MATCH_OUTCOME_SECRET_BATTLE')) {
        Assert-Match -Text $canary -Pattern ('name: ' + $envName) -Because "金丝雀 battle 和稳定版走同一条注入路径,同样要 $envName"
    }
    $stable = Select-ReleaseTrackWorkload -Output $run.Output -Kind 'Deployment' -Name 'battle'
    Assert-NotMatch -Text $stable -Pattern 'MMORPG_RELEASE_TRACK|mmorpg\.io/release-track|battle-canary|fedcba987654' -Because '稳定版 battle 不写轨道,也不引用金丝雀'
    Assert-Match -Text $run.Output -Pattern 'rollout status deployment/battle-canary -n contract-battle-infra' -Because '-WaitReady 要等金丝雀 battle 就绪'
    Assert-NotMatch -Text $run.Output -Pattern 'kubectl delete deployment battle-canary' -Because '这次起了金丝雀池,不能删'
}

Test-Case '发布轨道:Agones 形态的金丝雀 battle 池是第二个 Fleet,GameServer 与 Pod 两层带轨道标签' {
    $agonesArgs = @('-BattleOrchestrator', 'agones', '-ClientEntryMode', 'external', '-ClientPublicHost', '127.0.0.1')
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + $agonesArgs + $canaryBattleArgs) -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "Agones 形态的金丝雀 battle 池必须成功。输出: $($run.Output)"
    $fleet = Select-ReleaseTrackWorkload -Output $run.Output -Kind 'Fleet' -Name 'battle-canary'
    Assert-Match -Text $fleet -Pattern ('image: ' + [regex]::Escape($canaryBattleImage)) -Because '金丝雀 Fleet 跑 -CanaryNodeImage'
    Assert-Match -Text $fleet -Pattern $releaseTrackCanaryEnv -Because '金丝雀 Fleet 经 PodCommon.ReleaseTrack 写 canary'
    Assert-Equal -Expected 2 -Actual ([regex]::Matches($fleet, '(?m)^[ \t]+mmorpg\.io/release-track: canary[ \t]*$').Count) -Because 'GameServer 模板与 Pod 模板各一处,Fleet 自己的 labels 不加'
    Assert-NotMatch -Text $fleet -Pattern '(?m)\bapp:[ \t]*battle[ \t]*$' -Because '全部 app 标签换成 battle-canary'
    $stableFleet = Select-ReleaseTrackWorkload -Output $run.Output -Kind 'Fleet' -Name 'battle'
    Assert-NotMatch -Text $stableFleet -Pattern 'MMORPG_RELEASE_TRACK|mmorpg\.io/release-track|battle-canary' -Because '稳定版 Fleet 不变'
    Assert-Match -Text $battleZoneRedisFleetRun.Output -Pattern 'kubectl delete fleet battle-canary -n contract-battle-infra --ignore-not-found' -Because '不粘滞:Agones 形态没起金丝雀池时删掉旧的 Fleet battle-canary'
}

Test-Case '发布轨道:没起金丝雀 battle 池时删掉以前留下的 battle-canary(不粘滞)' {
    Assert-Match -Text $battleInfraRun.Output -Pattern 'kubectl delete deployment battle-canary -n contract-battle-infra --ignore-not-found' -Because 'Deployment 形态删 Deployment battle-canary'
    Assert-NotMatch -Text $battleInfraRun.Output -Pattern 'kubectl delete fleet battle-canary' -Because '只删本次编排形态的那种 kind'
}

Test-Case '发布轨道:-CanaryBattleReplicas 只用于 infra-up,要 -CanaryNodeImage 与稳定版 battle 池,不支持 hostPort 形态' {
    $cases = @(
        @{ Args = ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc') + $canaryBattleArgs); Pattern = 'can only be used with infra-up'; Why = 'battle 池在 infra namespace' }
        @{ Args = ($BattleInfraArgs + @('-CanaryBattleReplicas', '1')); Pattern = 'needs -CanaryNodeImage'; Why = '金丝雀池要新镜像' }
        @{ Args = ($BattleInfraArgs + @('-BattleReplicas', '0') + $canaryBattleArgs); Pattern = 'needs the stable battle pool'; Why = '机房按稳定版 battle 节点选,也要能退回' }
        @{ Args = ($BattleInfraArgs + @('-ClientEntryMode', 'external', '-ClientPublicHost', '127.0.0.1') + $canaryBattleArgs); Pattern = 'does not support the hostPort battle Deployment'; Why = '两个池会抢 hostPort 20000' }
        @{ Args = ($BattleInfraArgs + @('-CanaryNodeImage', $canaryBattleImage)); Pattern = 'only used together with -CanaryBattleReplicas'; Why = '只给镜像不起池等于参数没生效' }
    )
    foreach ($case in $cases) {
        $run = Invoke-DeployDryRun -Arguments $case.Args -Env $BattleTestEnv
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "必须拒绝:$($case.Why)"
        Assert-Match -Text $run.Output -Pattern $case.Pattern -Because "拒绝原因要写明:$($case.Why)"
        Assert-Equal -Expected 0 -Actual @(Get-ManifestBlocks -Output $run.Output).Count -Because "参数错误要在任何写操作之前拒绝:$($case.Why)"
    }
}
Test-Case '负向：prod battle 缺密钥必须在任何 apply 之前失败' {
    $env2 = @{} + $ProdEnv
    $env2['MMORPG_BATTLE_TOKEN_SECRET'] = ''
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-ReleaseProfile','prod')) -Env $env2
    Assert-True -Condition ($run.ExitCode -ne 0) -Because '缺 battle 密钥必须拒绝部署'
    Assert-Match -Text $run.Output -Pattern 'MMORPG_BATTLE_TOKEN_SECRET' -Because '失败必须准确点名新密钥'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl apply' -Because '密钥错误必须先于任何资源变更'
}
Test-Case '负向：battle 拒绝短密钥和与 gate 相同的密钥，即使发布档位是 dev' {
    foreach ($value in @('short', $BattleTestEnv.MMORPG_GATE_TOKEN_SECRET)) {
        $env2 = @{} + $BattleTestEnv
        $env2.MMORPG_BATTLE_TOKEN_SECRET = $value
        $run = Invoke-DeployDryRun -Arguments $BattleInfraArgs -Env $env2
        Assert-True -Condition ($run.ExitCode -ne 0) -Because 'K8s battle 运行时默认 prod，不能产出必然拒启的配置'
        Assert-Match -Text $run.Output -Pattern 'MMORPG_BATTLE_TOKEN_SECRET' -Because '错误必须点名配置键且不回显密钥值'
        Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl apply' -Because '失败必须发生于 apply 之前'
    }
}
Test-Case '负向：BattleReplicas 不能是负数' {
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-BattleReplicas','-1')) -Env $BattleTestEnv
    Assert-True -Condition ($run.ExitCode -ne 0) -Because '负数必须由入口参数校验拒绝'
    Assert-Match -Text $run.Output -Pattern 'BattleReplicas' -Because '不能把其他执行错误误判为参数校验成功'
}
Test-Case 'all-up 多区只装配一次 battle 全局池，并尊重副本参数' {
    $run = Invoke-DeployDryRun -Arguments @('-Command','all-up','-DryRun','-SkipPreflight','-SkipGoSvc','-SkipJavaSvc','-ZonesConfigPath',(Join-Path (Get-RepoRoot) 'deploy/k8s/zones.sample.json'),'-InfraNamespace','contract-battle-infra','-BattleReplicas','2','-NodeImage','registry.invalid/test/mmorpg-node:0123456789ab') -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because '完整多区纯生成必须通过'
    $blocks = @(Get-ManifestBlocks -Output $run.Output | Where-Object { $_ -match '(?m)^\s*name:\s*battle\s*$' })
    Assert-Equal -Expected 1 -Actual $blocks.Count -Because 'battle 不按 zone 复制'
    $flat = ConvertTo-FlatManifest -Block $blocks[0]
    Assert-Equal -Expected 2 -Actual (Get-FlatValue -Flat $flat -KeyPath 'spec.replicas') -Because '显式副本数必须生效'
}

Test-Case 'Kafka 控制器必须经发布未就绪地址的 headless 自举，避免 Service readiness 死锁' {
    Assert-Match -Text $battleInfraRun.Output -Pattern 'name: KAFKA_CONTROLLER_QUORUM_VOTERS\s+value: "1@kafka-0\.kafka-headless\.contract-battle-infra\.svc\.cluster\.local:9093"' -Because '控制器地址不能使用只包含 Ready endpoint 的普通 Service'
    Assert-Match -Text $battleInfraRun.Output -Pattern '(?s)name: kafka-headless.*?publishNotReadyAddresses: true' -Because 'headless 必须在 broker 未 Ready 时发布 Pod 地址'
    Assert-NotMatch -Text $battleInfraRun.Output -Pattern 'value: "1@kafka:9093"' -Because '不得保留导致启动死锁的旧自举地址'
}
# ─────────────────────────────────────────────────────────────────
# Kafka 拓扑(docs/design/no-single-node-horizontal-scaling-20261001.md §2):broker 数决定的派生值
# (选举组成员表 / 副本数 / min.insync.replicas / PDB / podManagementPolicy)只在 k8s_deploy.ps1 的
# Get-KafkaTopologyFor 里算一次。纯函数按 AST 抽出来直接喂值(与上面 deadline 守卫同一做法),渲染结果用 DryRun 核对。
$kafkaTopologyFunctionNames = @('Get-KafkaTopologyFor', 'Get-KafkaTopology', 'Get-KafkaTopologyChangeVerdict')
foreach ($kafkaFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($kafkaTopologyFunctionNames -contains $kafkaFnAst.Name) {
        Set-Item -Path "Function:script:$($kafkaFnAst.Name)" -Value $kafkaFnAst.Body.GetScriptBlock()
    }
}
foreach ($kafkaFnName in $kafkaTopologyFunctionNames) {
    if (-not (Test-Path "Function:$kafkaFnName")) { throw "k8s_deploy.ps1 缺少函数 $kafkaFnName(Kafka 拓扑计算被删了?后续断言无意义)" }
}

Test-Case 'Kafka 拓扑:单 broker 与改造前逐字一致,≥3 个 broker 时选举组固定三票、副本数 3、min.insync 2' {
    $one = Get-KafkaTopologyFor -Brokers 1 -Namespace 'ns'
    Assert-Equal -Expected '1@kafka-0.kafka-headless.ns.svc.cluster.local:9093' -Actual $one.ControllerQuorumVoters -Because '单 broker 的成员表不能变:PVC 里的元数据日志是按它 format 的'
    Assert-Equal -Expected '1/1/1/1/OrderedReady' -Actual ('{0}/{1}/{2}/{3}/{4}' -f $one.ControllerCount, $one.ReplicationFactor, $one.MinInsyncReplicas, $one.PdbMinAvailable, $one.PodManagementPolicy) -Because 'OrderedReady 是缺省值,既有单 broker StatefulSet 的不可变字段不能被改到'

    $three = Get-KafkaTopologyFor -Brokers 3 -Namespace 'ns'
    Assert-Equal -Expected '1@kafka-0.kafka-headless.ns.svc.cluster.local:9093,2@kafka-1.kafka-headless.ns.svc.cluster.local:9093,3@kafka-2.kafka-headless.ns.svc.cluster.local:9093' -Actual $three.ControllerQuorumVoters -Because 'node.id = 序号 + 1,三票'
    Assert-Equal -Expected '3/3/2/2/Parallel' -Actual ('{0}/{1}/{2}/{3}/{4}' -f $three.ControllerCount, $three.ReplicationFactor, $three.MinInsyncReplicas, $three.PdbMinAvailable, $three.PodManagementPolicy) -Because '三份副本允许一份掉队;OrderedReady 会让选举组与 Pod 就绪互相等'

    $five = Get-KafkaTopologyFor -Brokers 5 -Namespace 'ns'
    Assert-Equal -Expected $three.ControllerQuorumVoters -Actual $five.ControllerQuorumVoters -Because '加 broker 不能改选举组:成员表变了就不是加副本,而是迁移选举组'
    Assert-Equal -Expected '3/3/2/4' -Actual ('{0}/{1}/{2}/{3}' -f $five.ControllerCount, $five.ReplicationFactor, $five.MinInsyncReplicas, $five.PdbMinAvailable) -Because '第 4 个起只当 broker;PDB 仍是一次最多驱逐一个'

    foreach ($bad in @(0, 2, -1)) {
        $thrown = ''
        try { Get-KafkaTopologyFor -Brokers $bad -Namespace 'ns' | Out-Null } catch { $thrown = $_.Exception.Message }
        Assert-Match -Text $thrown -Pattern '1 或 ≥3' -Because "broker 数 $bad 必须被拒:两票的选举组挂一个就没有多数派"
    }
}

Test-Case 'Kafka 拓扑:缺省 broker 数跟档位走(非 dev 发布档或非 custom 运维档 = 3),显式值优先' {
    $script:InfraNamespace = 'ns'
    foreach ($case in @(
        @{ Brokers = 0; Release = 'dev';     Ops = 'custom';        Want = 1 }
        @{ Brokers = 0; Release = 'staging'; Ops = 'custom';        Want = 3 }
        @{ Brokers = 0; Release = 'prod';    Ops = 'custom';        Want = 3 }
        @{ Brokers = 0; Release = 'dev';     Ops = 'managed-cloud'; Want = 3 }
        @{ Brokers = 0; Release = 'dev';     Ops = 'bare-metal';    Want = 3 }
        @{ Brokers = 1; Release = 'prod';    Ops = 'managed-cloud'; Want = 1 }
        @{ Brokers = 5; Release = 'dev';     Ops = 'custom';        Want = 5 }
    )) {
        $script:KafkaBrokers = $case.Brokers
        $script:ReleaseProfile = $case.Release
        $script:OpsProfile = $case.Ops
        Assert-Equal -Expected $case.Want -Actual (Get-KafkaTopology).Brokers -Because "KafkaBrokers=$($case.Brokers) release=$($case.Release) ops=$($case.Ops)"
    }
}

Test-Case 'Kafka broker 数变更:只放行「不变」与「已是多 broker 再加」,其余一律拒绝' {
    foreach ($case in @(
        @{ Live = $null; Want = 1; Verdict = 'absent' }
        @{ Live = $null; Want = 3; Verdict = 'absent' }
        @{ Live = 1; Want = 1; Verdict = 'unchanged' }
        @{ Live = 3; Want = 3; Verdict = 'unchanged' }
        @{ Live = 3; Want = 5; Verdict = 'scale-up' }
        @{ Live = 1; Want = 3; Verdict = 'refuse' }
        @{ Live = 3; Want = 1; Verdict = 'refuse' }
        @{ Live = 5; Want = 3; Verdict = 'refuse' }
        @{ Live = 0; Want = 1; Verdict = 'refuse' }
        @{ Live = 2; Want = 3; Verdict = 'refuse' }
    )) {
        $liveText = if ($null -eq $case.Live) { '<不存在>' } else { [string]$case.Live }
        Assert-Equal -Expected $case.Verdict -Actual (Get-KafkaTopologyChangeVerdict -LiveReplicas $case.Live -DesiredBrokers $case.Want) -Because "线上 $liveText → 目标 $($case.Want):1 ↔ ≥3 会改选举组成员表,缩容会摘掉仍持有副本的 broker"
    }
}

Test-Case 'dev 档 Kafka 清单仍是单 broker:副本数 1,占位全部替换' {
    $kafka = Select-ManifestByName -Output $battleInfraRun.Output -Name 'kafka'
    Assert-Match -Text $kafka -Pattern '(?m)^  replicas: 1\s*$' -Because 'dev 档默认单 broker'
    Assert-Match -Text $kafka -Pattern 'podManagementPolicy: OrderedReady' -Because '单 broker 必须渲染成缺省值,否则既有 StatefulSet apply 时不可变字段冲突'
    Assert-Match -Text $kafka -Pattern 'name: KAFKA_DEFAULT_REPLICATION_FACTOR\s+value: "1"' -Because '单 broker 只能有一份副本'
    Assert-Match -Text $kafka -Pattern 'name: KAFKA_MIN_INSYNC_REPLICAS\s+value: "1"' -Because '单 broker 的 min.insync 只能是 1'
    Assert-Match -Text $kafka -Pattern 'minAvailable: 1' -Because '单 broker 不允许自愿驱逐'
    Assert-NotMatch -Text $kafka -Pattern 'name: KAFKA_NODE_ID|name: KAFKA_ADVERTISED_LISTENERS' -Because '每个 Pod 不同的身份由启动脚本按序号导出,模板里写死就全体同号'
    $topicJob = Select-ManifestByName -Output $battleInfraRun.Output -Name 'kafka-topic-init'
    Assert-Match -Text $topicJob -Pattern 'name: REPLICATION_FACTOR\s+value: "1"' -Because '预建 topic 的副本数与 broker 数同源'
}

Test-Case '-KafkaBrokers 3:StatefulSet / 选举组 / 副本数 / PDB / 预建 Job 一起变' {
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-KafkaBrokers', '3')) -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because '三 broker 的 DryRun 必须成功'
    Assert-Match -Text $run.Output -Pattern 'Kafka topology: brokers=3 controllers=3 replication_factor=3 min_insync_replicas=2' -Because '解析出的拓扑必须打出来,zone-up 与 infra-up 档位不一致时靠这行发现'
    $kafka = Select-ManifestByName -Output $run.Output -Name 'kafka'
    Assert-Match -Text $kafka -Pattern '(?m)^  replicas: 3\s*$' -Because '三个 broker'
    Assert-Match -Text $kafka -Pattern 'podManagementPolicy: Parallel' -Because 'OrderedReady 下 kafka-0 等多数派、kafka-1 等 kafka-0 Ready,互相等'
    Assert-Match -Text $kafka -Pattern 'name: KAFKA_CONTROLLER_QUORUM_VOTERS\s+value: "1@kafka-0\.kafka-headless\.contract-battle-infra\.svc\.cluster\.local:9093,2@kafka-1\.kafka-headless\.contract-battle-infra\.svc\.cluster\.local:9093,3@kafka-2\.kafka-headless\.contract-battle-infra\.svc\.cluster\.local:9093"' -Because '三票选举组,地址走发布未就绪地址的 headless'
    Assert-Match -Text $kafka -Pattern 'name: KAFKA_CONTROLLER_COUNT\s+value: "3"' -Because '启动脚本靠它决定谁兼任 controller、广播哪种地址'
    foreach ($name in @('KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR', 'KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR', 'KAFKA_DEFAULT_REPLICATION_FACTOR')) {
        Assert-Match -Text $kafka -Pattern ("name: $name\s+value: `"3`"") -Because "${name}:消费位点等内部 topic 只有一份时,倒一个 broker 照样全体消费者停摆"
    }
    Assert-Match -Text $kafka -Pattern 'name: KAFKA_MIN_INSYNC_REPLICAS\s+value: "2"' -Because '三份副本允许一份掉队,不允许只剩一份还照常收写'
    Assert-Match -Text $kafka -Pattern 'minAvailable: 2' -Because '一次最多自愿驱逐一个 broker'
    Assert-Match -Text $kafka -Pattern 'PLAINTEXT://\$\{POD_NAME\}\.kafka-headless\.contract-battle-infra\.svc\.cluster\.local:9092' -Because '多 broker 必须每个 Pod 广播自己的 DNS'
    # (?-i):占位是全大写。断言助手默认不分大小写,而 DryRun 输出里日志 sidecar 的 Alloy 配置有内置标签 __path__,
    # 不关掉大小写无关就会把它误判成未替换的占位(2026-10-08 实跑发现)。
    Assert-NotMatch -Text $run.Output -Pattern '(?-i)__[A-Z][A-Z0-9_]*__' -Because '占位必须全部替换'
    $topicJob = Select-ManifestByName -Output $run.Output -Name 'kafka-topic-init'
    Assert-Match -Text $topicJob -Pattern 'name: REPLICATION_FACTOR\s+value: "3"' -Because '命令 topic 与审计 topic 必须按三份建'
}

Test-Case '负向:-KafkaBrokers 2 在任何清单生成之前被拒' {
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-KafkaBrokers', '2')) -Env $BattleTestEnv
    Assert-True -Condition ($run.ExitCode -ne 0) -Because '两个 broker 的选举组没有容错,不能部署'
    Assert-Match -Text $run.Output -Pattern '1 或 ≥3' -Because '错误必须说明原因,而不是别的执行错误'
    Assert-NotMatch -Text $run.Output -Pattern 'BEGIN MANIFEST' -Because '参数非法时不能已经开始输出清单'
}

# etcd MVCC 压缩(P0-C 阶段 2,docs/ops/etcd-maintenance-runbook.md §4):压缩只靠 etcd.yaml 里 etcd 内置的自动压缩,阶段 1 的 CronJob etcd-compact
# 2026-11-05 退役。infra-up 不能再下发它,还要删掉以前 apply 过的残留。清单自身的形态与取值在 etcd_maintenance_contract.tests.ps1(静态,不跑部署脚本)。
Test-Case 'quorum 成员反亲和(Get-QuorumMemberAntiAffinityYaml):staging / prod 是 required,dev 是 preferred;infra-up 渲染 etcd 与 kafka 两处占位' {
    $fnAst = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Get-QuorumMemberAntiAffinityYaml' }, $false)
    Assert-True -Condition ($null -ne $fnAst) -Because 'k8s_deploy.ps1 里要有 Get-QuorumMemberAntiAffinityYaml'
    Set-Item -Path "Function:script:$($fnAst.Name)" -Value $fnAst.Body.GetScriptBlock()
    $indent = ' ' * 10
    $dev = Get-QuorumMemberAntiAffinityYaml -App 'etcd' -ReleaseProfileName 'dev' -Indent $indent
    $devExpected = "preferredDuringSchedulingIgnoredDuringExecution:`n            - weight: 100`n              podAffinityTerm:`n                topologyKey: kubernetes.io/hostname`n                labelSelector:`n                  matchLabels:`n                    app: etcd"
    Assert-True -Condition ($dev -ceq $devExpected) -Because 'dev 档与改成占位之前的软约束逐字相同(Pod 模板不变,不触发滚动)'
    foreach ($profileName in @('staging', 'prod')) {
        $hard = Get-QuorumMemberAntiAffinityYaml -App 'kafka' -ReleaseProfileName $profileName -Indent $indent
        $hardExpected = "requiredDuringSchedulingIgnoredDuringExecution:`n            - topologyKey: kubernetes.io/hostname`n              labelSelector:`n                matchLabels:`n                  app: kafka"
        Assert-True -Condition ($hard -ceq $hardExpected) -Because "${profileName}:任意两个成员不在同一节点,一个节点挂了 quorum 还在"
    }

    Assert-Equal -Expected 0 -Actual $battleInfraRun.ExitCode -Because "infra-up DryRun 必须成功。输出: $($battleInfraRun.Output)"
    Assert-NotMatch -Text $battleInfraRun.Output -Pattern '__(ETCD|KAFKA)_MEMBER_ANTI_AFFINITY__' -Because '两处占位必须替换'
    foreach ($app in @('etcd', 'kafka')) {
        $softPattern = '(?m)^        podAntiAffinity:\r?\n          preferredDuringSchedulingIgnoredDuringExecution:\r?\n            - weight: 100\r?\n              podAffinityTerm:\r?\n                topologyKey: kubernetes\.io/hostname\r?\n                labelSelector:\r?\n                  matchLabels:\r?\n                    app: ' + $app + '\r?$'
        Assert-Match -Text $battleInfraRun.Output -Pattern $softPattern -Because "dev 档的 $app 是软约束,单节点 kind 也能起全部成员"
    }
}

Test-Case 'infra-up 不再下发 etcd-compact,并在 apply etcd.yaml 之前删掉残留的 CronJob 与脚本 ConfigMap;etcd 用钉死的官方镜像' {
    Assert-Equal -Expected 0 -Actual $battleInfraRun.ExitCode -Because "infra-up DryRun 必须成功。输出: $($battleInfraRun.Output)"
    Assert-True -Condition ($null -eq (Select-ManifestByName -Output $battleInfraRun.Output -Name 'etcd-compact')) -Because '退役的 CronJob 不能再出现在 apply 的产物里'
    Assert-NotMatch -Text $battleInfraRun.Output -Pattern '(?m)^kind:\s*CronJob\s*$' -Because 'infra-up 不下发任何 CronJob(etcd-compact 是唯一的一个)'
    $out = $battleInfraRun.Output
    $cleanupAt = @(
        $out.IndexOf('[dry-run] kubectl delete cronjob etcd-compact -n contract-battle-infra --ignore-not-found'),
        $out.IndexOf('[dry-run] kubectl delete configmap etcd-maintenance-scripts -n contract-battle-infra --ignore-not-found')
    )
    Assert-True -Condition ($cleanupAt[0] -ge 0 -and $cleanupAt[1] -ge 0) -Because '以前 apply 过的 CronJob 与它的脚本 ConfigMap 要删掉(--ignore-not-found,没有就是空操作)'
    $etcdStsAt = [regex]::Match($out, '(?m)^kind: StatefulSet[ ]*\r?\nmetadata:[ ]*\r?\n  name: etcd[ ]*\r?$')
    Assert-True -Condition ($etcdStsAt.Success -and $cleanupAt[0] -lt $etcdStsAt.Index -and $cleanupAt[1] -lt $etcdStsAt.Index) -Because '残留在 apply etcd.yaml 之前就删掉(在 etcd.yaml 那一支里)'
    # Select-ManifestByName 按名字取第一块会拿到 Service etcd;这里从 StatefulSet 的头截到下一份文档。
    $etcdStsEnd = $out.IndexOf("`n---", $etcdStsAt.Index)
    $etcdSts = if ($etcdStsEnd -gt $etcdStsAt.Index) { $out.Substring($etcdStsAt.Index, $etcdStsEnd - $etcdStsAt.Index) } else { $out.Substring($etcdStsAt.Index) }
    Assert-Match -Text $etcdSts -Pattern '(?m)^\s*image:\s*quay\.io/coreos/etcd:v3\.\d+\.\d+@sha256:[0-9a-f]{64}\s*$' -Because 'etcd 用官方镜像并按 tag@摘要钉死(取值与五处一致由 etcd_maintenance_contract.tests.ps1 守住)'
}

# ─────────────────────────────────────────────────────────────────
# MySQL 连接总账(G2b:docs/handoff/launch-readiness-20261013/spec_G2b.md §2、§6.1)
# ─────────────────────────────────────────────────────────────────
# 所有 zone 的 go/db、data_service、Java gateway 与全局的 friend、trade 共用同一台 MySQL(deploy/k8s/manifests/infra/mysql.yaml)。
# 这笔账只有一份,在 k8s_deploy.ps1:Get-MysqlConnectionPlan(规划档)、Get-MysqlConnectionLedgerInputs(从权威文件读池上限 /
# 副本数 / max_connections)、Get-MysqlConnectionLedger(纯函数:稳态 / 滚动余量 / 峰值 / 余量)。这里按 AST 把它们连同依赖抽出来
# 直接调用(与上面 deadline 守卫、Kafka 拓扑同一做法),不另抄一份公式。读文件的那几个经 $RepoRoot 定位仓库,由调用方设好。
# 写路径入口的 Write-MysqlConnectionLedger 不在名单里:它依赖脚本参数(-Command / -ZoneId / -ZonesConfigPath),用 DryRun 输出核对。
# 连接池镜像门禁 Get-MysqlPoolMirror / Assert-MysqlPoolMirror 也在名单里:它们只经 Get-AuthoritativeScalar 与 $RepoRoot 读三份服务配置,
# 负向用例把 $RepoRoot 指向临时目录里的配置副本。
$mysqlLedgerFunctionNames = @(
    'Get-AuthoritativeScalar', 'Get-MysqlConnectionPlan', 'Get-MysqlMaxConnectionsFromManifest',
    'Get-ManifestDeploymentReplicas', 'Get-MysqlConnectionLedgerInputs', 'Get-MysqlConnectionLedger',
    'Get-MysqlPoolMirror', 'Assert-MysqlPoolMirror', 'Get-AccountDirectoryPoolMaxOpen'
)
foreach ($mysqlLedgerFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($mysqlLedgerFunctionNames -contains $mysqlLedgerFnAst.Name) {
        Set-Item -Path "Function:script:$($mysqlLedgerFnAst.Name)" -Value $mysqlLedgerFnAst.Body.GetScriptBlock()
    }
}
foreach ($mysqlLedgerFnName in $mysqlLedgerFunctionNames) {
    if (-not (Test-Path "Function:$mysqlLedgerFnName")) { throw "k8s_deploy.ps1 缺少函数 $mysqlLedgerFnName(MySQL 连接总账被删了?后续断言无意义)" }
}

# 用仓库权威文件的输入算一份总账。Z 和存档库数 E 由调用方给,其余形态参数(滚动余量 / 运维余量)取规划档。
# E:对照规划档传 $Plan.PlayerStoreShards;对照写路径打印的那一行传本次部署的 -PlayerStoreShards(dev 缺省 1),
# Write-MysqlConnectionLedger 的本次部署与规划档两份都按本次部署的 K 算(设计 player-data-tidb-scaling-plan.md §7.2)。
function Get-RepoMysqlConnectionLedger {
    param(
        [Parameter(Mandatory = $true)][System.Collections.IDictionary]$Plan,
        [Parameter(Mandatory = $true)][int]$ZoneCount,
        [Parameter(Mandatory = $true)][int]$PlayerStoreShards,
        # 给了就换掉 mysql.yaml 的 max_connections:tidb 档的部署一律对照 TiDB 规划预算(Write-MysqlConnectionLedger)。
        [int]$MaxConnections = 0
    )
    # Get-MysqlConnectionLedgerInputs 及其依赖按动态作用域读这个变量(在 k8s_deploy.ps1 里它是脚本级变量)。
    $RepoRoot = Get-RepoRoot
    $inputs = Get-MysqlConnectionLedgerInputs
    if ($MaxConnections -gt 0) { $inputs['MaxConnections'] = $MaxConnections }
    return Get-MysqlConnectionLedger -Inputs $inputs -ZoneCount $ZoneCount -PlayerStoreShards $PlayerStoreShards `
        -RolloutExtraPodsPerDeployment $Plan.RolloutExtraPodsPerDeployment -OpsReserve $Plan.OpsReserve
}

# 把一份总账拍成一行 "键=值 键=值 …",断言失败时看分项用。
function Format-MysqlConnectionLedger {
    param([Parameter(Mandatory = $true)][System.Collections.IDictionary]$Ledger)
    return (@($Ledger.Keys | ForEach-Object { "$_=$($Ledger[$_])" }) -join ' ')
}

# DryRun 输出里「连这台 MySQL 的 ConfigMap」的名字(去重、排序)。一个 manifest 块可能是多文档(--- 分隔),逐文档看;
# 只看非注释行:模板注释里提到 MySQL 地址不算连它。地址认两种形状:Go 服务的 Host / Hosts "mysql.<ns>:3306"(与 MySQL 同
# namespace 时可以省掉 .<ns>,一并认)与 JDBC url。命中的文档读不出 metadata.name 就 throw(fail-closed:不能因为名字没读到而漏算一个)。
function Get-MysqlClientConfigMapNames {
    param([Parameter(Mandatory = $true)][string]$Output)

    $names = New-Object System.Collections.Generic.List[string]
    foreach ($block in (Get-ManifestBlocks -Output $Output)) {
        foreach ($doc in ($block -split '(?m)^---[ \t]*\r?$')) {
            if ($doc -notmatch '(?m)^kind:[ \t]*ConfigMap\s*$') { continue }
            $effective = @($doc -split "`n" | Where-Object { $_ -notmatch '^\s*#' }) -join "`n"
            if ($effective -notmatch 'mysql(?:\.[^\s:/]+)?:3306|tidb\.invalid:4000|jdbc:mysql://|DSNEnv: MMORPG_(MAIL|RANK|PAYMENT)_SQL_DSN|DSNEnv: CHAT_AUTHORITY_DSN|DataSourceEnv: MMORPG_GUILD_SQL_DSN') { continue }
            # name 紧跟在 metadata: 之下(中间只允许注释行);生成器的 ConfigMap 都是这个形状。
            $name = [regex]::Match($doc, '(?m)^metadata:[ \t]*\r?\n(?:[ \t]*#[^\n]*\n)*[ ]{2}name:[ \t]*"?(?<name>[^\s"]+)"?\s*$')
            if (-not $name.Success) { throw "DryRun 输出里有一份连 MySQL 的 ConfigMap 读不出 metadata.name(形状变了?),无法核对它是否在连接总账里" }
            $names.Add($name.Groups['name'].Value)
        }
    }
    return @($names | Sort-Object -Unique)
}

Test-Case 'MySQL 连接总账:规划档峰值 ≤ mysql.yaml 的 max_connections' {
    # max_connections 是按规划档的峰值取的(mysql.yaml「连接上限」注释)。调大任何一个池、加副本、改规划档而不同步上限,
    # 都在这里点名失败,而不是等集群里出 1040。
    $plan = Get-MysqlConnectionPlan
    $ledger = Get-RepoMysqlConnectionLedger -Plan $plan -ZoneCount $plan.ZoneCount -PlayerStoreShards $plan.PlayerStoreShards
    Assert-True -Condition ($ledger.Peak -le $ledger.MaxConnections) -Because ("规划档(zones={0},每个 go/db、data_service 实例打开本地域全部 {1} 个存档库)的峰值 {2} 超过 max_connections={3}:要么收紧池 / 规划档,要么同步抬高 deploy/k8s/manifests/infra/mysql.yaml 的 max_connections 与内存 limits。分项:{4}" -f $plan.ZoneCount, $plan.PlayerStoreShards, $ledger.Peak, $ledger.MaxConnections, (Format-MysqlConnectionLedger -Ledger $ledger))
}

Test-Case 'MySQL 连接总账:deploy/k8s/zones.json 的 zone 数峰值 ≤ max_connections(存档库按规划档)' {
    # 仓库自带的 zones 配置(all-up 的默认输入)也必须装得下:Z 取 zones.json 的 zone 数,存档库数取规划档的 MySQL 档,
    # 其余形态参数取规划档。zone 库已退役(A17c),连接随 zone 数线性增长。往 zones.json 加 zone 加到超限时,这里先于部署失败。
    $zoneCount = @((Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/zones.json') -Raw | ConvertFrom-Json).zones).Count
    Assert-True -Condition ($zoneCount -gt 0) -Because "deploy/k8s/zones.json 里应当至少有一个 zone(本断言的前提),实际 $zoneCount 个"
    $plan = Get-MysqlConnectionPlan
    $ledger = Get-RepoMysqlConnectionLedger -Plan $plan -ZoneCount $zoneCount -PlayerStoreShards $plan.PlayerStoreShards
    Assert-True -Condition ($ledger.Peak -le $ledger.MaxConnections) -Because ("deploy/k8s/zones.json 的 {0} 个 zone(每个实例打开 {1} 个存档库)峰值 {2} 超过 max_connections={3}。分项:{4}" -f $zoneCount, $plan.PlayerStoreShards, $ledger.Peak, $ledger.MaxConnections, (Format-MysqlConnectionLedger -Ledger $ledger))
}

Test-Case '自检:总账公式逐项可复算(E=1 的名义值、滚动余量、互不相同的输入),对旧 max_connections=500 判超限,输入或形态非法即 throw' {
    $RepoRoot = Get-RepoRoot
    $directoryPool = Get-AccountDirectoryPoolMaxOpen
    # 合成输入,不读仓库文件:本用例验的是公式本身,不该随服务配置的调整变红。每次取一份新的,下面有几处会改它。
    # 2026-11-11 A17c 起 go/db 没有本区库(DbHomeMaxOpen 和两个额外库旋钮一并删掉),2026-10-12 那份按「本区库 60 条」手算的
    # 历史核算(Z=4 → 920、Z=2 → 500)不能再用现行公式复现,这里改成按公式逐项复算;max_connections 仍取当时的 500。
    $newLegacyInputs = {
        [ordered]@{
            MaxConnections = 500
            DbReplicas = 2; DbStoreMaxOpen = 60
            DsReplicas = 2; DsAuditStorePools = 3; DsAuditMaxOpen = 5; DsPlayerNameMaxOpen = 20; DsDirectoryMaxOpen = $directoryPool; DsRouteMaxOpen = 20
            DsStoragePoolMaxOpen = 8
            GatewayReplicas = 2; GatewayMaxPool = 10
            FriendReplicas = 2; FriendMaxOpen = 20; TradeReplicas = 2; TradeMaxOpen = 20
            PlayerInboxReplicas = 2; PlayerInboxMaxOpen = 20
            GuildReplicas = 2; GuildMaxOpen = 20
            MailReplicas = 2; MailMaxOpen = 20
            RankReplicas = 2; RankMaxOpen = 20
            ChatReplicas = 2; ChatMaxOpen = 16
            MatchReplicas = 2; MatchMaxOpen = 16
            PaymentReplicas = 2; PaymentMaxOpen = 16
            MallReplicas = 2; MallMaxPool = 16
        }
    }

    # E = 1(地域只有一个存档库,池就是 K=1 的预算)、不含滚动余量与运维余量时:
    #   db 每实例 = 1 × 60;ds 每实例 = 审计 3 × 5 + 名字 20 + 目录 + 路由 20 + 存档库 8;gateway 每实例 10
    #   每 zone = 2 × (db + ds + gateway);全局 = friend / trade / 收件箱 / 帮会 / 邮件 / 排行 各 2 × 20 + chat / match / payment / mall 各 2 × 16 = 368
    $dsPerInstance = 3 * 5 + 20 + $directoryPool + 20 + 8
    $perZone = 2 * (60 + $dsPerInstance + 10)
    $globalPools = 6 * 2 * 20 + 4 * 2 * 16
    $nominalShape = @{ PlayerStoreShards = 1; RolloutExtraPodsPerDeployment = 0; OpsReserve = 0 }
    foreach ($zones in @(4, 2)) {
        $ledger = Get-MysqlConnectionLedger -Inputs (& $newLegacyInputs) -ZoneCount $zones @nominalShape
        Assert-Equal -Expected ('60/{0}/10/{1}/{2}' -f $dsPerInstance, $perZone, $globalPools) -Actual ('{0}/{1}/{2}/{3}/{4}' -f $ledger.DbPerInstance, $ledger.DsPerInstance, $ledger.GatewayPerInstance, $ledger.PerZone, $ledger.Global) -Because "Z=${zones}:db / ds / gateway 每实例、每 zone、全局 五项"
        Assert-Equal -Expected ($zones * $perZone + $globalPools) -Actual $ledger.Steady -Because "Z=$zones 的稳态 = Z × 每 zone + 全局"
        Assert-Equal -Expected $ledger.Steady -Actual $ledger.Peak -Because '不含滚动余量与运维余量时,峰值 = 稳态'
        Assert-Equal -Expected (500 - $ledger.Peak) -Actual $ledger.Headroom -Because '余量 = max_connections − 峰值'
        Assert-True -Condition (-not $ledger.PerLogicalDb.Contains('zone_store')) -Because 'zone 库已退役(A17c),按逻辑库的账里没有 zone 主库这一项'
    }

    # 旧上限 500 对规划档必须判超限(峰值 > max_connections,余量为负)—— 这就是上限要跟着规划档走的原因。
    $plan = Get-MysqlConnectionPlan
    $planShape = @{
        ZoneCount = $plan.ZoneCount; PlayerStoreShards = $plan.PlayerStoreShards
        RolloutExtraPodsPerDeployment = $plan.RolloutExtraPodsPerDeployment; OpsReserve = $plan.OpsReserve
    }
    $overLimit = Get-MysqlConnectionLedger -Inputs (& $newLegacyInputs) @planShape
    Assert-True -Condition ($overLimit.Peak -gt 500 -and $overLimit.Headroom -lt 0) -Because ("规划档对旧上限 500 必须判超限,实际:{0}" -f (Format-MysqlConnectionLedger -Ledger $overLimit))

    # 滚动口径:R=2 比 R=0 多 2 × 所有 Deployment 每实例池之和。
    # 多出来的是「实例」(maxSurge 的新 Pod + 仍在优雅退出、连接还没释放的旧 Pod),不乘副本数,也不乘 zone 数。
    $rolloutShape = @{ ZoneCount = 4; PlayerStoreShards = 1; OpsReserve = 0 }
    $withoutRollout = Get-MysqlConnectionLedger -Inputs (& $newLegacyInputs) -RolloutExtraPodsPerDeployment 0 @rolloutShape
    $withRollout = Get-MysqlConnectionLedger -Inputs (& $newLegacyInputs) -RolloutExtraPodsPerDeployment 2 @rolloutShape
    # 每实例之和 = db 60 + ds + gateway 10 + friend / trade / 收件箱 / 帮会 / 邮件 / 排行 各 20 + chat、match、payment、mall 各 16。
    $perInstanceSum = 60 + $dsPerInstance + 10 + 6 * 20 + 4 * 16
    Assert-Equal -Expected (2 * $perInstanceSum) -Actual ($withRollout.Peak - $withoutRollout.Peak) -Because 'R=2 与 R=0 的峰值之差必须是 2 × (db + ds + gateway + friend + trade + 收件箱 + 帮会 + 邮件 + 排行 + chat + match + payment + mall 每实例之和)'
    Assert-Equal -Expected (2 * $perInstanceSum) -Actual $withRollout.RolloutSurge -Because '这个差值就是分项里的 RolloutSurge'
    Assert-Equal -Expected $withoutRollout.Steady -Actual $withRollout.Steady -Because '滚动余量不进稳态'

    # 逐项钉公式:副本数、池上限、形态参数各取互不相同的值,任何一项漏算、副本数错配、存档库池没摊开,结果都对不上。
    #   每库存档池(E = 3,Get-PlayerStorePoolLimit):go/db max(2, ceil(11 / 3)) = 4,data_service max(2, ceil(3 / 3)) = 2(每库至少 2 条)
    #   db 每实例 = 3 × 4 = 12
    #   ds 每实例 = 3 × 5 + 20 + 13(独立目录池)+ 30(route store)+ 3 × 2(地域存档库)= 84
    #   每 zone = 2 × 12 + 3 × 84 + 4 × 10 = 316;全局 840(含 rank / chat / match,以及 payment 13 × 8、mall 14 × 9);稳态 3 × 316 + 840 = 1788。
    #   滚动 12 + 84 + 10 + 20 + 40 + 3 + 2 + 4 + 6 + 7 + 5 + 8 + 9 = 210;峰值 1788 + 210 + 7 = 2005;余量 5000 − 2005 = 2995。
    #   按逻辑库:地域存档库 = (3×2+1) × 4 + (3×3+1) × 2 = 48。
    $distinctInputs = [ordered]@{
        MaxConnections = 5000
        DbReplicas = 2; DbStoreMaxOpen = 11
        DsReplicas = 3; DsAuditStorePools = 3; DsAuditMaxOpen = 5; DsPlayerNameMaxOpen = 20; DsDirectoryMaxOpen = 13; DsRouteMaxOpen = 30
        DsStoragePoolMaxOpen = 3
        GatewayReplicas = 4; GatewayMaxPool = 10
        FriendReplicas = 5; FriendMaxOpen = 20; TradeReplicas = 6; TradeMaxOpen = 40
        PlayerInboxReplicas = 7; PlayerInboxMaxOpen = 3
        GuildReplicas = 8; GuildMaxOpen = 2
        MailReplicas = 9; MailMaxOpen = 4
        RankReplicas = 10; RankMaxOpen = 6
        ChatReplicas = 11; ChatMaxOpen = 7
        MatchReplicas = 12; MatchMaxOpen = 5
        PaymentReplicas = 13; PaymentMaxOpen = 8
        MallReplicas = 14; MallMaxPool = 9
    }
    $distinct = Get-MysqlConnectionLedger -Inputs $distinctInputs -ZoneCount 3 -PlayerStoreShards 3 -RolloutExtraPodsPerDeployment 1 -OpsReserve 7
    Assert-Equal -Expected '12/84/10/316/840/1788/210/7/2005/5000/2995' -Actual ('{0}/{1}/{2}/{3}/{4}/{5}/{6}/{7}/{8}/{9}/{10}' -f $distinct.DbPerInstance, $distinct.DsPerInstance, $distinct.GatewayPerInstance, $distinct.PerZone, $distinct.Global, $distinct.Steady, $distinct.RolloutSurge, $distinct.OpsReserve, $distinct.Peak, $distinct.MaxConnections, $distinct.Headroom) -Because '分项依次是 db / ds / gateway 每实例、每 zone、全局、稳态、滚动余量、运维余量、峰值、上限、余量'
    Assert-Equal -Expected '4/2/48' -Actual ('{0}/{1}/{2}' -f $distinct.DbStorePool, $distinct.DsStorePool, $distinct.PerLogicalDb['player_store']) -Because '每库存档池按 E 摊开(go/db、data_service 各一条规则),按逻辑库的账分得出地域存档库'

    # 输入非法一律 throw 并点名是哪个键(fail-closed:不能拿一个猜出来的连接数去和上限比)。
    $missingKey = & $newLegacyInputs
    $missingKey.Remove('GatewayMaxPool')
    $zeroValue = & $newLegacyInputs
    $zeroValue['DbStoreMaxOpen'] = 0
    $notNumber = & $newLegacyInputs
    $notNumber['DsAuditMaxOpen'] = '5x'
    $zeroDirectory = & $newLegacyInputs
    $zeroDirectory['DsDirectoryMaxOpen'] = 0
    foreach ($bad in @(
        @{ Why = '缺键'; Key = 'GatewayMaxPool'; Inputs = $missingKey }
        @{ Why = '值为 0'; Key = 'DbStoreMaxOpen'; Inputs = $zeroValue }
        @{ Why = '值不是数字'; Key = 'DsAuditMaxOpen'; Inputs = $notNumber }
        @{ Why = '新增独立目录池不能为0'; Key = 'DsDirectoryMaxOpen'; Inputs = $zeroDirectory }
    )) {
        $message = ''
        try { Get-MysqlConnectionLedger -Inputs $bad.Inputs -ZoneCount 4 @nominalShape | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern ('MySQL connection ledger: input {0}=' -f $bad.Key) -Because "$($bad.Why) 必须 throw 并点名 $($bad.Key),不能当成 0 条或某个默认值算下去"
    }

    # 形态参数越界同样 throw:滚动期间多出来的实例数不能是负数;存档库数不能是 0(go/db 的连接全在存档库池里,E = 0 等于 go/db 不连任何库)。
    $negativeRollout = @{} + $nominalShape
    $negativeRollout['RolloutExtraPodsPerDeployment'] = -1
    $message = ''
    try { Get-MysqlConnectionLedger -Inputs (& $newLegacyInputs) -ZoneCount 4 @negativeRollout | Out-Null } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern 'RolloutExtraPodsPerDeployment=-1\b.*must not be negative' -Because 'R 传 -1 必须 throw 并点名参数与值,不能把滚动余量算成负数去抵稳态'
    $noStore = @{} + $nominalShape
    $noStore['PlayerStoreShards'] = 0
    $message = ''
    try { Get-MysqlConnectionLedger -Inputs (& $newLegacyInputs) -ZoneCount 4 @noStore | Out-Null } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern 'PlayerStoreShards=0\b.*must be positive' -Because 'E 传 0 必须 throw 并点名参数与值'
}

Test-Case '连 MySQL 的 ConfigMap 只有总账认识的那些(zone-up 三个、infra-up 五个:friend / trade / player-inbox / guild / mail)' {
    # 总账(Get-MysqlConnectionLedgerInputs)按服务逐个登记池上限。新增一个连这台 MySQL 的服务而不登记,它占的连接就不在账上,
    # 上面「峰值 ≤ max_connections」照样通过。这里把「谁在连」钉成名单:名单变了,先去总账加一项,再来改这里。
    $zoneExpected = @('go-svc-db-config', 'go-svc-data-service-config', 'java-svc-gateway-config' | Sort-Object) -join ','
    Assert-Equal -Expected $zoneExpected -Actual (@(Get-MysqlClientConfigMapNames -Output $devOut) -join ',') -Because 'zone-up 产物里连 MySQL 的 ConfigMap 必须恰好是 db / data-service / gateway 三个(总账的每 zone 部分只算了它们)'

    # 全局服务(friend / trade)只在 infra-up / all-up 的基础设施阶段生成(Apply-GlobalGoSvcManifests),zone-up 的产物里没有:
    # 只扫 zone-up 的话,新增一个连 MySQL 的全局服务能绕过总账而无人察觉。本文件其余 infra-up DryRun 都带 -SkipGoSvc,所以单独起一次:
    # 去掉 -SkipGoSvc、补上 -GoSvcRegistry;同时去掉 -WaitReady,免得 dev 档在 DryRun 里去走「等 trade-migrate / friend-migrate」那一段。
    $infraArgs = @($BattleInfraArgs | Where-Object { $_ -notin @('-SkipGoSvc', '-WaitReady') }) + @('-GoSvcRegistry', 'registry.invalid/test', '-KafkaBrokers', '3')
    Assert-True -Condition (($infraArgs -contains '-DryRun') -and -not ($infraArgs -contains '-SkipGoSvc')) -Because '夹具前提:这次 infra-up 必须仍是 DryRun(不碰任何集群),且不再跳过 Go 服务'
    $infraRun = Invoke-DeployDryRun -Arguments $infraArgs -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $infraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($infraRun.Output)"
    foreach ($authorityService in @('friend', 'guild', 'mail', 'chat')) {
        $authorityBlock = Select-ManifestByName -Output $infraRun.Output -Name "go-svc-$authorityService-config"
        $authorityFlat = ConvertTo-FlatManifest -Block $authorityBlock
        $authorityPrefix = "data.$authorityService.yaml."
        Assert-Equal -Expected 0 -Actual @(Get-FlatSubtreeKeys -Flat $authorityFlat -Path ($authorityPrefix + 'AccountRoleSchema')).Count -Because "$authorityService 不再跨库读角色目录,角色状态走本库 role_fence 或目录 RPC"
        foreach ($removed in @('GlobalLoginSessions', 'LoginRedis')) {
            Assert-Equal -Expected 0 -Actual @(Get-FlatSubtreeKeys -Flat $authorityFlat -Path ($authorityPrefix + $removed)).Count -Because "$authorityService 只认 gate 签名的会话身份原件,不读 login 的 Redis,ConfigMap 不再渲染 $removed"
        }
    }
    $infraExpected = @('go-svc-friend-config', 'go-svc-trade-config', 'go-svc-player-inbox-config', 'go-svc-guild-config', 'go-svc-mail-config', 'go-svc-rank-config', 'go-svc-payment-config', 'go-svc-chat-config', 'go-svc-match-config' | Sort-Object) -join ','
    Assert-Equal -Expected $infraExpected -Actual (@(Get-MysqlClientConfigMapNames -Output $infraRun.Output) -join ',') -Because 'infra-up 产物里连 MySQL 的 ConfigMap 必须恰好是 friend / trade / player-inbox / guild / mail 五个(总账的全局部分只算了它们)'
    $friendConfig = Select-ManifestByName -Output $infraRun.Output -Name 'go-svc-friend-config'
    Assert-Match -Text $friendConfig -Pattern '(?m)^\s*Backend: tidb\s*$' -Because '显式入口缺省 tidb 档，dev 也不回落区域 MySQL'

    # 玩家收件箱的 ConfigMap 形状(docs/design/player-inbox-service.md §1.4、§1.6):运维口令只写**变量名**,口令值不进 ConfigMap;
    # 端口 / 指标端口与 manifest 一致;自己的 Etcd.Key 留空(D-13);入箱白名单显式写出(上线顺序 §11.7)。
    $inboxConfig = Select-ManifestByName -Output $infraRun.Output -Name 'go-svc-player-inbox-config'
    Assert-Match -Text $inboxConfig -Pattern 'AdminTokenEnv: PLAYER_INBOX_ADMIN_TOKEN' -Because 'ConfigMap 只写口令所在的环境变量名,值经 Secret player-inbox-admin-token 注入'
    Assert-NotMatch -Text $inboxConfig -Pattern '(?m)^\s+AdminToken\s*:' -Because '口令值绝不能写进 ConfigMap(dev 档同样不带口令)'
    Assert-Match -Text $inboxConfig -Pattern 'ListenOn: 0\.0\.0\.0:50950' -Because '端口 50950 与 manifests/go-svc/player-inbox.yaml、go_services.ps1 一致(D14)'
    Assert-Match -Text $inboxConfig -Pattern 'MetricsListenAddr: ":9270"' -Because '指标端口 9270 与 manifest 的 prometheus.io/port 一致(D14)'
    Assert-Match -Text $inboxConfig -Pattern 'Key: ""' -Because '全局服务自己的 go-zero 注册 Key 必须留空(D-13)'
    Assert-Match -Text $inboxConfig -Pattern 'Key: dataservice\.rpc' -Because '作为调用方经 dataservice.rpc 发现 data_service(玩家存在校验 / 对账读账本)'
    Assert-Match -Text $inboxConfig -Pattern 'EnqueueTypes:' -Because '入箱白名单必须显式写出(空也写 [])'
    Assert-Match -Text $inboxConfig -Pattern 'AutoMigrate: ' -Because '建表策略显式写出,staging/prod 固定 false'

    # 顶层 Middlewares 段(评审 L12):go-zero 的 Middlewares.Stat 缺省 true(整段缺席也回填),Go 侧 config.Validate 在 Stat 开着时
    # 要求 StatConf.IgnoreContentMethods 同时列出 FetchItems 与 AckItems,缺了 player-inbox 与 player-inbox-migrate Job 都拒启。
    # ConfigMap 里整段复制自服务 yaml:键集合与值逐项相同,两个方法名必须在顶层段(ConfigMap 内缩进 4 格)下出现。
    Assert-Match -Text $inboxConfig -Pattern '(?m)^    Middlewares:\s*$' -Because '必须有顶层 Middlewares 段(DataServiceRpc.Middlewares 是客户端的,不算)'
    foreach ($method in @('/player_inbox.PlayerInbox/FetchItems', '/player_inbox.PlayerInbox/AckItems')) {
        Assert-Match -Text $inboxConfig -Pattern ('(?m)^\s+-\s+' + [regex]::Escape($method) + '\s*$') -Because "IgnoreContentMethods 必须含 $method(否则 config.Validate 拒启)"
    }
    $authoritativeInbox = (ConvertFrom-YamlToFlatMap -Text (Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'go/player_inbox/etc/player_inbox.yaml') -Raw)).Scalars
    $expectedMiddlewareKeys = @($authoritativeInbox.Keys | Where-Object { $_ -like 'Middlewares.*' })
    Assert-True -Condition ($expectedMiddlewareKeys -contains 'Middlewares.StatConf.IgnoreContentMethods[0]') -Because 'go/player_inbox/etc/player_inbox.yaml 必须写出 Middlewares.StatConf.IgnoreContentMethods(本断言的前提)'
    $renderedInbox = ConvertTo-UnprefixedScalars -Scalars (ConvertTo-FlatManifest -Block $inboxConfig).Scalars -Prefix 'data.player_inbox.yaml.'
    $renderedMiddlewareKeys = @($renderedInbox.Keys | Where-Object { $_ -like 'Middlewares.*' })
    Assert-Equal -Expected ($expectedMiddlewareKeys -join ',') -Actual ($renderedMiddlewareKeys -join ',') -Because 'go-svc-player-inbox-config 的 Middlewares 键集合必须与服务 yaml 逐项相同(整段复制,不增不减)'
    foreach ($key in $expectedMiddlewareKeys) {
        Assert-Equal -Expected $authoritativeInbox[$key] -Actual $renderedInbox[$key] -Because "go-svc-player-inbox-config 的 $key 必须与 go/player_inbox/etc/player_inbox.yaml 一致"
    }
    # 迁移 Job 读的是同一份 ConfigMap(conf.MustLoad 同样跑 Validate),漏了它就是「服务起得来、Job 拒启」或反过来。
    $migrateManifest = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/player-inbox-migrate.yaml') -Raw
    Assert-Match -Text $migrateManifest -Pattern 'configMap:\s+name: go-svc-player-inbox-config' -Because 'player-inbox-migrate Job 必须挂同一份 ConfigMap,Middlewares 段对它同样生效'
    # M2/M3 使用唯一的服务 YAML 配置源，不恢复旧 M1 的 token / Redis / MySQL 字段。
    $mailConfig = Select-ManifestByName -Output $infraRun.Output -Name 'go-svc-mail-config'
    Assert-True -Condition ($null -ne $mailConfig) -Because '全局池必须包含邮件服务'
    $mailFlat = ConvertTo-UnprefixedScalars -Scalars (ConvertTo-FlatManifest -Block $mailConfig).Scalars -Prefix 'data.mail.yaml.'
    foreach ($key in @('Name','Timeout','DSNEnv','Backend','MaxOpenConns','AutoMigrate','AssetSecretEnv',
        'Mail.MaxPersonalMailsPerPlayer','Mail.MaxActiveSystemMails','Mail.MaxPersonalMailTtlDays','Mail.MaxSystemMailTtlDays','Mail.MaxActiveGuildMailsPerGuild',
        'Sweep.Mode','Sweep.Interval','Sweep.RetentionDays','Sweep.BatchLimit')) {
        Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/mail/etc/mail.yaml' -KeyPath $key) -Actual ([string]$mailFlat[$key]).Trim('"') -Because "现役 mail 配置镜像同一事实源: $key"
    }
    Assert-Match -Text $mailConfig -Pattern 'DSNEnv: MMORPG_MAIL_SQL_DSN' -Because 'SQL 凭证只通过环境变量引用'
    Assert-NotMatch -Text $mailConfig -Pattern '(?m)^\s+AdminToken:' -Because '不恢复 M1 单一管理令牌'
}

Test-Case '部署写路径打印 MySQL connection ledger(zone-up DryRun)' {
    # 部署的人靠这一行看「这次部署之后连接预算还剩多少」。行里的数字用 AST 抽出的同一组函数重算后比对,不抄数字:
    # 调池 / 调规划档不需要来改本用例;打印的那份与契约测试钉住的那份分了家,才会在这里失败。
    $plan = Get-MysqlConnectionPlan
    # 基线 DryRun 是 dev 档、没给 -PlayerStoreShards:存档库数 K = 1,本次部署与规划档两份都按它算。
    # 基线是 tidb 档(缺省):上限是 TiDB 规划预算,不是 mysql.yaml(这一档的部署里没有 MySQL)。
    $planLedger = Get-RepoMysqlConnectionLedger -Plan $plan -ZoneCount $plan.ZoneCount -PlayerStoreShards 1 -MaxConnections $plan.TidbConnectionBudget
    # 基线 DryRun($BaseArgs)不带 -ZonesConfigPath,读的是 deploy/k8s/zones.json;Z = 其中的全部 zone ∪ 本次 -ZoneId(基线是 101)。
    # 现状:zones.json 是 101、102 两个 zone,101 已在其中,所以 Z = 2。其余形态参数取规划档。
    $zoneIds = @(@((Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/zones.json') -Raw | ConvertFrom-Json).zones | ForEach-Object { [int]$_.zoneId }) + @(101) | Sort-Object -Unique)
    $deployLedger = Get-RepoMysqlConnectionLedger -Plan $plan -ZoneCount $zoneIds.Count -PlayerStoreShards 1 -MaxConnections $plan.TidbConnectionBudget

    $ledgerLines = @($devOut -split "`r?`n" | Where-Object { $_ -match '^\s*MySQL connection ledger: zones=' })
    Assert-Equal -Expected 1 -Actual $ledgerLines.Count -Because 'zone-up 写路径入口必须恰好打印一行 MySQL connection ledger(Write-MysqlConnectionLedger)'
    $ledgerLine = [string]$ledgerLines[0]
    $deployPart = 'MySQL connection ledger: zones={0} steady={1} peak={2} max_connections={3} headroom={4};' -f $zoneIds.Count, $deployLedger.Steady, $deployLedger.Peak, $deployLedger.MaxConnections, $deployLedger.Headroom
    $planPart = '; plan zones={0} peak={1} headroom={2}' -f $plan.ZoneCount, $planLedger.Peak, $planLedger.Headroom
    Assert-Match -Text $ledgerLine -Pattern ('^\s*' + [regex]::Escape($deployPart)) -Because '本次部署那一份(zone 数 / 稳态 / 峰值 / 上限 / 余量)必须与总账函数按同一组输入算出的值一致'
    # 行尾锚定:zones 配置在场时不该带 zones_config=missing 的尾巴。
    Assert-Match -Text $ledgerLine -Pattern ([regex]::Escape($planPart) + '\s*$') -Because '规划档那一份(zone 数 / 峰值 / 余量)必须与 Get-MysqlConnectionPlan 算出的值一致,且行尾没有 zones_config=missing'

    $firstKubectlAt = $devOut.IndexOf('[dry-run] kubectl')
    Assert-True -Condition ($firstKubectlAt -lt 0 -or $devOut.IndexOf('MySQL connection ledger:') -lt $firstKubectlAt) -Because '总账在写路径入口打印,先于任何 kubectl 写操作'
}

Test-Case '负向:zones.10zones.yaml 时打 [MySQLConnectionLedger]OverLimit 警告且不阻断' {
    # 10 个 zone 的样例配置在单台 MySQL 上装不下(每个 zone 两组 go/db、data_service 实例的池随 zone 数线性增长)。超限只告警、不拒绝部署
    # (是否升级为部署门禁待拍板,见 Write-MysqlConnectionLedger 注释)。
    # -ZonesConfigPath 给绝对路径:子进程的工作目录不保证是仓库根(与上面 all-up 用例同一写法)。
    # 这几例测的是 mysql.yaml 的容量,只有 mysql 档对照它(tidb 档对照 TiDB 规划预算),所以都带 -DatabaseBackend mysql。
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-ZonesConfigPath', (Join-Path (Get-RepoRoot) 'deploy/k8s/zones.10zones.yaml'), '-SkipGoSvc', '-SkipJavaSvc', '-DatabaseBackend', 'mysql'))
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "连接总账超限只告警、不阻断部署。输出: $($run.Output)"
    # 只断警告开头不含空格的那一段:Write-Warning 若被 ConsoleHost 按窗口宽度折行,折点在空格处(先例见下面 gateway 管理面口令的占位警告)。
    Assert-Match -Text $run.Output -Pattern '\[MySQLConnectionLedger\]OverLimit:' -Because '峰值超过 max_connections 时必须明说,不能只留一个负的 headroom 让人自己看'
    # $BaseArgs 是 zone-up:Z = 配置里的 10 个 zone ∪ 本次 -ZoneId 101(不在配置里也并入:这个 zone 确实要部署)= 11。
    Assert-Match -Text $run.Output -Pattern 'MySQL connection ledger: zones=11 steady=\d+ peak=\d+ max_connections=\d+ headroom=-\d+;' -Because '本次部署那一份按 11 个 zone 算,余量为负'
    Assert-Match -Text $run.Output -Pattern '--- BEGIN MANIFEST ---' -Because '不阻断:告警之后清单照常生成'
    Assert-NotMatch -Text $devOut -Pattern '\[MySQLConnectionLedger\]OverLimit:' -Because '对照:仓库 zones.json 与规划档都在上限内,基线 DryRun 不该打这条警告(否则本条区分不出「超限才告警」)'
}

# 下面三例共用 zones.10zones.yaml 及其 zoneId。本套测试不带 YAML 解析器:按 Get-ZonesFromJson 的 YAML 回退解析的写法
# (键独占一行、行尾不带注释)读 zone 级 zoneId 行。-ZonesConfigPath 给绝对路径,理由同上。
# 文件读不到时得到空列表,由各例的夹具前提点名失败,不在脚本顶层 throw 掉整套测试。
$tenZonesConfigPath = Join-Path (Get-RepoRoot) 'deploy/k8s/zones.10zones.yaml'
$tenZonesRaw = [string](Get-Content -LiteralPath $tenZonesConfigPath -Raw -ErrorAction SilentlyContinue)
$tenZoneIds = @([regex]::Matches($tenZonesRaw, '(?m)^[ \t]+zoneId:[ \t]*(\d+)[ \t]*\r?$') | ForEach-Object { [int]$_.Groups[1].Value } | Sort-Object -Unique)

Test-Case 'all-up(zones.10zones.yaml):总账只数 zones 配置,zones=10 不并入 -ZoneId,峰值仍超限并打 [MySQLConnectionLedger]OverLimit' {
    # all-up / infra-up 不为 -ZoneId 部署 zone 级工作负载(db / data-service / gateway):-ZoneId 在这两条命令里用作全局 Go 服务与
    # battle 的 ZoneId,本身不产生每 zone 的 MySQL 连接,不论缺省值 101 还是显式传入都不并入。
    # 以前把它并进来过,zones 配置不含它时 Z 凭空多 1,可能打出虚假的 OverLimit
    # (见 Write-MysqlConnectionLedger 注释)。这里显式传一个不在配置里的 -ZoneId(取缺省值 101):
    # all-up 不论缺省还是显式都不并入它;显式传是为了不依赖脚本缺省值 —— 缺省值哪天改成配置里已有的 zone,不传就区分不出新旧口径。
    # 只部署 C++ 节点:-SkipInfra(不装配 battle 全局池,免得还要 battle 密钥)、-SkipGoSvc、-SkipJavaSvc;dev 档不走发布预检。
    Assert-Equal -Expected 10 -Actual $tenZoneIds.Count -Because "夹具前提:zones.10zones.yaml 应当有 10 个互不相同的 zoneId(实际 $($tenZoneIds -join ','))"
    Assert-True -Condition ($tenZoneIds -notcontains 101) -Because '夹具前提:zones.10zones.yaml 不含 101,否则并不并入 -ZoneId 结果相同,本例区分不出新旧口径'
    $plan = Get-MysqlConnectionPlan
    # dev 档、没给 -PlayerStoreShards:存档库数 K = 1。
    $deployLedger = Get-RepoMysqlConnectionLedger -Plan $plan -ZoneCount $tenZoneIds.Count -PlayerStoreShards 1
    Assert-True -Condition ($deployLedger.Peak -gt $deployLedger.MaxConnections) -Because ("夹具前提:10 个 zone 的峰值必须超过 max_connections,否则「仍打 OverLimit」无从谈起。分项:{0}" -f (Format-MysqlConnectionLedger -Ledger $deployLedger))

    $allUpArgs = @('-Command', 'all-up', '-DryRun', '-SkipInfra', '-SkipGoSvc', '-SkipJavaSvc', '-ZonesConfigPath', $tenZonesConfigPath, '-ZoneId', '101', '-DatabaseBackend', 'mysql')
    Assert-True -Condition ($allUpArgs -contains '-DryRun') -Because '夹具前提:all-up 必须是 DryRun(不带它会对本机当前 kubectl context 真执行 apply)'
    $run = Invoke-DeployDryRun -Arguments $allUpArgs
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "连接总账超限只告警、不阻断 all-up。输出: $($run.Output)"
    $ledgerLines = @($run.Output -split "`r?`n" | Where-Object { $_ -match '^\s*MySQL connection ledger: zones=' })
    Assert-Equal -Expected 1 -Actual $ledgerLines.Count -Because 'all-up 写路径入口必须恰好打印一行 MySQL connection ledger'
    $deployPart = 'MySQL connection ledger: zones={0} steady={1} peak={2} max_connections={3} headroom={4};' -f $tenZoneIds.Count, $deployLedger.Steady, $deployLedger.Peak, $deployLedger.MaxConnections, $deployLedger.Headroom
    Assert-Match -Text ([string]$ledgerLines[0]) -Pattern ('^\s*' + [regex]::Escape($deployPart)) -Because 'all-up 本次部署那一份只数 zones 配置的 10 个 zone,不是并入 -ZoneId 101 之后的 11 个'
    Assert-NotMatch -Text ([string]$ledgerLines[0]) -Pattern 'zones_config=missing' -Because 'zones 配置在场,行尾不该带缺席标记'
    # 只断警告开头不含空格的那一段(理由同上例)。
    Assert-Match -Text $run.Output -Pattern '\[MySQLConnectionLedger\]OverLimit:' -Because '10 个 zone 的峰值仍超过 max_connections,修口径不能顺手把真实超限的告警也去掉'
    Assert-Match -Text $run.Output -Pattern '--- BEGIN MANIFEST ---' -Because '不阻断:告警之后清单照常生成'
}

Test-Case '对照 zone-up(zones.10zones.yaml):-ZoneId 不在配置里也并入总账,zones=11' {
    # 与上例同一份 zones 配置,只换命令:zone-up 部署的就是 -ZoneId 那个 zone,不在配置里(例如新开的区还没登记)也要算进去。
    # 取 11 而不是缺省值 101:上面「负向:zones.10zones.yaml…」那例用的是 $BaseArgs 的 101(同样 zones=11),
    # 两例合起来说明并入的是本次 -ZoneId,不是认 101 这个值。
    $outsideZoneId = 11
    Assert-True -Condition ($tenZoneIds.Count -gt 0 -and $tenZoneIds -notcontains $outsideZoneId) -Because "夹具前提:zones.10zones.yaml 读得出 zoneId,且不含 $outsideZoneId(实际 $($tenZoneIds -join ','))"
    $plan = Get-MysqlConnectionPlan
    $zoneCount = $tenZoneIds.Count + 1
    $deployLedger = Get-RepoMysqlConnectionLedger -Plan $plan -ZoneCount $zoneCount -PlayerStoreShards 1

    $zoneUpArgs = @('-Command', 'zone-up', '-ZoneName', 'contract-test', '-ZoneId', [string]$outsideZoneId, '-DryRun', '-SkipGoSvc', '-SkipJavaSvc', '-ZonesConfigPath', $tenZonesConfigPath, '-DatabaseBackend', 'mysql')
    $run = Invoke-DeployDryRun -Arguments $zoneUpArgs
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "连接总账超限只告警、不阻断 zone-up。输出: $($run.Output)"
    $ledgerLines = @($run.Output -split "`r?`n" | Where-Object { $_ -match '^\s*MySQL connection ledger: zones=' })
    Assert-Equal -Expected 1 -Actual $ledgerLines.Count -Because 'zone-up 写路径入口必须恰好打印一行 MySQL connection ledger'
    $deployPart = 'MySQL connection ledger: zones={0} steady={1} peak={2} max_connections={3} headroom={4};' -f $zoneCount, $deployLedger.Steady, $deployLedger.Peak, $deployLedger.MaxConnections, $deployLedger.Headroom
    Assert-Match -Text ([string]$ledgerLines[0]) -Pattern ('^\s*' + [regex]::Escape($deployPart)) -Because "zone-up 本次部署那一份 = zones 配置的 $($tenZoneIds.Count) 个 zone ∪ -ZoneId $outsideZoneId = $zoneCount 个"
}

Test-Case 'infra-up(zones.10zones.yaml):总账只数 zones 配置,zones=10 不并入 -ZoneId;mysql-init-sql 不按 zone 建库' {
    # 与 all-up 例同一口径,但走 infra-up 那一支(all-up 例带 -SkipInfra,覆盖不到这里)。现有的 $battleInfraRun 读默认 zones.json(101、102),
    # 而 -ZoneId 缺省也是 101,并不并入结果都是 zones=2,区分不出新旧口径;所以换成不含 101 的 zones.10zones.yaml,并显式传 -ZoneId 101
    # (理由同 all-up 例)。复用 $BattleInfraArgs / $BattleTestEnv:infra-up 要装配 battle 全局池,需要 battle / gate 票据密钥。
    Assert-Equal -Expected 10 -Actual $tenZoneIds.Count -Because "夹具前提:zones.10zones.yaml 应当有 10 个互不相同的 zoneId(实际 $($tenZoneIds -join ','))"
    Assert-True -Condition ($tenZoneIds -notcontains 101) -Because '夹具前提:zones.10zones.yaml 不含 101,否则并不并入 -ZoneId 结果相同,本例区分不出新旧口径'
    Assert-True -Condition (($BattleInfraArgs -contains '-DryRun') -and -not ($BattleInfraArgs -contains '-ZoneId') -and -not ($BattleInfraArgs -contains '-ZonesConfigPath')) -Because '夹具前提:infra-up 必须是 DryRun(不带它会对本机当前 kubectl context 真执行 apply),且 $BattleInfraArgs 自己不带 -ZoneId / -ZonesConfigPath(重复传参会让子进程直接失败)'
    $plan = Get-MysqlConnectionPlan
    # dev 档、没给 -PlayerStoreShards:存档库数 K = 1。
    $deployLedger = Get-RepoMysqlConnectionLedger -Plan $plan -ZoneCount $tenZoneIds.Count -PlayerStoreShards 1
    Assert-True -Condition ($deployLedger.Peak -gt $deployLedger.MaxConnections) -Because ("夹具前提:10 个 zone 的峰值必须超过 max_connections,否则「仍打 OverLimit」无从谈起。分项:{0}" -f (Format-MysqlConnectionLedger -Ledger $deployLedger))

    # 预建库要看 mysql-init-sql:集群内 MySQL 只在 dev 的 mysql 档、入口就是它时部署(Test-InfraMysqlInUse)。
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-ZonesConfigPath', $tenZonesConfigPath, '-ZoneId', '101', '-DatabaseBackend', 'mysql', '-GlobalAuthorityTiDBHost', 'mysql.contract-battle-infra:3306')) -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "连接总账超限只告警、不阻断 infra-up。输出: $($run.Output)"
    $ledgerLines = @($run.Output -split "`r?`n" | Where-Object { $_ -match '^\s*MySQL connection ledger: zones=' })
    Assert-Equal -Expected 1 -Actual $ledgerLines.Count -Because 'infra-up 写路径入口必须恰好打印一行 MySQL connection ledger'
    $deployPart = 'MySQL connection ledger: zones={0} steady={1} peak={2} max_connections={3} headroom={4};' -f $tenZoneIds.Count, $deployLedger.Steady, $deployLedger.Peak, $deployLedger.MaxConnections, $deployLedger.Headroom
    Assert-Match -Text ([string]$ledgerLines[0]) -Pattern ('^\s*' + [regex]::Escape($deployPart)) -Because 'infra-up 本次部署那一份只数 zones 配置的 10 个 zone,不是并入 -ZoneId 101 之后的 11 个'
    Assert-NotMatch -Text ([string]$ledgerLines[0]) -Pattern 'zones_config=missing' -Because 'zones 配置在场,行尾不该带缺席标记'
    # 只断警告开头不含空格的那一段(理由同上面「负向:zones.10zones.yaml…」例)。
    Assert-Match -Text $run.Output -Pattern '\[MySQLConnectionLedger\]OverLimit:' -Because '10 个 zone 的峰值仍超过 max_connections,修口径不能顺手把真实超限的告警也去掉'
    # 对照:mysql-init-sql 不再按 zone 建库(zone 库已退役,docs/design/player-data-tidb-scaling-plan.md §7.2 A17c):
    # zones 配置的 10 个 zone 和 -ZoneId 101 一个 zone 库都不建,只建 dev 地域 0、K=1 的存档库。
    $initSql = Select-ManifestByName -Output $run.Output -Name 'mysql-init-sql'
    Assert-NotMatch -Text $initSql -Pattern 'CREATE DATABASE IF NOT EXISTS `?zone_' -Because 'zone 库已退役,mysql-init-sql 一个 zone 库都不建'
    Assert-Match -Text $initSql -Pattern ([regex]::Escape('CREATE DATABASE IF NOT EXISTS `player_store_1000000_db`;')) -Because 'dev 地域 0、K=1 的存档库照旧预建'
}

Test-Case 'zones 配置缺席(zone-up DryRun):总账按 zones=1 算、行尾标 zones_config=missing' {
    # Write-MysqlConnectionLedger 的缺席分支(spec_G2b §5):Z 取 1(只有 -ZoneId),行尾带 zones_config=missing。
    # -ZonesConfigPath 给临时目录下一个不存在的绝对路径(只造路径、不建文件);zone-up 另外只在取赠礼开关时读它,缺席按关。
    $missingZonesPath = Join-Path ([System.IO.Path]::GetTempPath()) ('zones-config-missing-' + [guid]::NewGuid().ToString('N') + '.json')
    Assert-True -Condition (-not (Test-Path -LiteralPath $missingZonesPath)) -Because '夹具前提:zones 配置路径必须不存在'
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-ZonesConfigPath', $missingZonesPath))
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "zones 配置缺席不该阻断 zone-up。输出: $($run.Output)"
    $ledgerLines = @($run.Output -split "`r?`n" | Where-Object { $_ -match '^\s*MySQL connection ledger: zones=' })
    Assert-Equal -Expected 1 -Actual $ledgerLines.Count -Because '写路径入口必须恰好打印一行 MySQL connection ledger'
    Assert-Match -Text ([string]$ledgerLines[0]) -Pattern 'MySQL connection ledger: zones=1 ' -Because 'zones 配置缺席时本次部署那一份只算 -ZoneId 一个 zone'
    Assert-Match -Text ([string]$ledgerLines[0]) -Pattern 'zones_config=missing\s*$' -Because '缺席要在行尾标出来,部署的人才知道这份账没算其它 zone'
}

# 连接池镜像门禁(Assert-MysqlPoolMirror)读的全部文件。夹具用例把它们拷到临时目录再逐项改坏,不碰仓库。
$mysqlPoolMirrorFixtureFiles = @(
    'go/db/etc/db.yaml'
    'go/data_service/etc/data_service.yaml'
    'java/gateway_node/src/main/resources/application.yaml'
)

# 夹具:把临时副本里某个键路径(与 release_common.ps1 ConvertFrom-YamlToFlatMap 同一套点分路径)的值改成 $Value,只改那一行。
# 路径按同一套缩进栈规则解析,改的就是 Get-AuthoritativeScalar 会读到的那一行;恰好一处才改,改完再用 Get-YamlScalar 读回核对。
# 任一步不成立就 throw:没改成的负向断言是空转。被改那一行的行尾注释随之丢掉,不影响判定。
function Set-FixtureYamlScalar {
    param(
        [Parameter(Mandatory = $true)][string]$Path,
        [Parameter(Mandatory = $true)][string]$KeyPath,
        [Parameter(Mandatory = $true)][string]$Value
    )
    $lines = @([System.IO.File]::ReadAllText($Path) -split "`r?`n")
    $stack = New-Object System.Collections.Generic.List[object]
    $hits = New-Object System.Collections.Generic.List[int]
    for ($i = 0; $i -lt $lines.Count; $i++) {
        if ([string]::IsNullOrWhiteSpace($lines[$i])) { continue }
        $stripped = Remove-YamlInlineComment -Value ($lines[$i] -replace "`t", '    ')
        if ([string]::IsNullOrWhiteSpace($stripped)) { continue }
        $indent = $stripped.Length - $stripped.TrimStart(' ').Length
        $content = $stripped.Trim()
        if ($content.StartsWith('---') -or $content.StartsWith('...')) { continue }
        # 与解析器同序:序列元素只弹栈不入栈;既不是元素也不是「键:」的行不动栈。
        $isSequenceItem = $content.StartsWith('- ') -or $content -eq '-'
        if (-not $isSequenceItem -and -not [regex]::IsMatch($content, '^[^:]+:')) { continue }
        while ($stack.Count -gt 0 -and $stack[$stack.Count - 1].Indent -ge $indent) { $stack.RemoveAt($stack.Count - 1) }
        if ($isSequenceItem) { continue }
        $key = ConvertFrom-YamlScalarLiteral -Value ([regex]::Match($content, '^(?<k>[^:]+):').Groups['k'].Value)
        $stack.Add(@{ Indent = $indent; Key = $key })
        if ((@($stack | ForEach-Object { $_.Key }) -join '.') -ceq $KeyPath) { $hits.Add($i) }
    }
    if ($hits.Count -ne 1) { throw "夹具:$Path 里键路径 $KeyPath 应恰好 1 处,实际 $($hits.Count) 处" }
    $lines[$hits[0]] = [regex]::Replace($lines[$hits[0]], '^(?<head>[^:]+:).*$', ('${head} ' + $Value))
    [System.IO.File]::WriteAllText($Path, ($lines -join "`n"), [System.Text.UTF8Encoding]::new($false))
    $readBack = Get-YamlScalar -Path $Path -KeyPath $KeyPath
    if (-not $readBack.Found -or $readBack.Value -cne $Value) { throw "夹具:$Path 的 $KeyPath 没有改成 '$Value'(读回 '$($readBack.Value)')" }
}

Test-Case '负向:ConfigMap 要镜像的 MySQL 池参数不合格时,入口门禁 Assert-MysqlPoolMirror throw 并点名文件与键路径(夹具是临时目录里的配置副本,不碰仓库)' {
    # spec_G2b §5:池参数不合格要在任何 apply 之前 throw,不留半截部署。Go 服务的空闲数下限是 1(0 在 Go 侧 = 没配、取默认),
    # Hikari minimum-idle 的下限是 0;Placement.StoreConnMaxIdleSeconds 必须为正(Go 侧把 ≤0 当成没写)。每次只改一个键,其余保持仓库原值。
    # 两个「超过上限」的值按仓库当前上限 + 1 取:调池上限不需要来改本用例。
    $routeStoreMaxOpen = [int](Get-EtcValue -RelativePath 'go/data_service/etc/data_service.yaml' -KeyPath 'RouteStore.MaxOpenConn')
    $hikariMaxPool = [int](Get-EtcValue -RelativePath 'java/gateway_node/src/main/resources/application.yaml' -KeyPath 'spring.datasource.hikari.maximum-pool-size')
    $tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('mysql-pool-mirror-' + [guid]::NewGuid().ToString('N'))
    $resetFixture = {
        foreach ($rel in $mysqlPoolMirrorFixtureFiles) {
            $dst = Join-Path $tempRoot $rel
            New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dst) | Out-Null
            Copy-Item -LiteralPath (Join-Path (Get-RepoRoot) $rel) -Destination $dst -Force
        }
    }
    try {
        # Get-AuthoritativeScalar 按动态作用域读 $RepoRoot(在 k8s_deploy.ps1 里是脚本级变量)。
        $RepoRoot = $tempRoot
        # 前提:副本不改就该放行。否则下面几条负向断言分不清是谁造成的失败。
        & $resetFixture
        Assert-MysqlPoolMirror

        foreach ($bad in @(
            @{ Why = 'RouteStore 空闲数超过上限'; File = 'go/data_service/etc/data_service.yaml'; KeyPath = 'RouteStore.MaxIdleConn'; Value = [string]($routeStoreMaxOpen + 1) }
            @{ Why = 'PlayerName 上限为 0'; File = 'go/data_service/etc/data_service.yaml'; KeyPath = 'PlayerName.MaxOpenConn'; Value = '0' }
            @{ Why = '存档库池上限为 0'; File = 'go/data_service/etc/data_service.yaml'; KeyPath = 'Directory.StoragePools.MaxOpenConn'; Value = '0' }
            @{ Why = '存档库池空闲连接回收秒数为 0(冷库的池回不到 0 条,总账就不是这个账了)'; File = 'go/data_service/etc/data_service.yaml'; KeyPath = 'Directory.StoragePools.ConnMaxIdleSeconds'; Value = '0' }
            @{ Why = 'go/db 存档库池空闲数为 0(Go 侧下限 1)'; File = 'go/db/etc/db.yaml'; KeyPath = 'Placement.StoreMaxIdleConn'; Value = '0' }
            @{ Why = 'go/db 存档库池上限为 0'; File = 'go/db/etc/db.yaml'; KeyPath = 'Placement.StoreMaxOpenConn'; Value = '0' }
            @{ Why = 'go/db 存档库池空闲连接回收秒数为 0'; File = 'go/db/etc/db.yaml'; KeyPath = 'Placement.StoreConnMaxIdleSeconds'; Value = '0' }
            @{ Why = 'Hikari minimum-idle 为负(下限 0)'; File = 'java/gateway_node/src/main/resources/application.yaml'; KeyPath = 'spring.datasource.hikari.minimum-idle'; Value = '-1' }
            @{ Why = 'Hikari minimum-idle 超过 maximum-pool-size'; File = 'java/gateway_node/src/main/resources/application.yaml'; KeyPath = 'spring.datasource.hikari.minimum-idle'; Value = [string]($hikariMaxPool + 1) }
            # 2026-10-15:Hikari connection-timeout 下限 250(0 = 无限等,低于 250 拒启)。
            @{ Why = 'Hikari connection-timeout 为 0(Hikari 当成无限等)'; File = 'java/gateway_node/src/main/resources/application.yaml'; KeyPath = 'spring.datasource.hikari.connection-timeout'; Value = '0' }
            @{ Why = 'Hikari connection-timeout 低于 250'; File = 'java/gateway_node/src/main/resources/application.yaml'; KeyPath = 'spring.datasource.hikari.connection-timeout'; Value = '249' }
        )) {
            & $resetFixture
            Set-FixtureYamlScalar -Path (Join-Path $tempRoot $bad.File) -KeyPath $bad.KeyPath -Value $bad.Value
            $message = ''
            try { Assert-MysqlPoolMirror } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern 'MySQL 连接池镜像' -Because "$($bad.Why):入口门禁必须 throw(fail-closed),不能把非法池值镜像进 ConfigMap"
            Assert-Match -Text $message -Pattern ([regex]::Escape("$($bad.File) 的 $($bad.KeyPath)='$($bad.Value)'")) -Because "$($bad.Why):错误必须点名文件、键路径与值"
        }

        # 对照:Hikari minimum-idle=0 是合法值(不保留空闲连接),门禁放行并原样镜像 0。与上面 Go 服务的下限 1 一起,两个下限都钉住。
        & $resetFixture
        Set-FixtureYamlScalar -Path (Join-Path $tempRoot 'java/gateway_node/src/main/resources/application.yaml') -KeyPath 'spring.datasource.hikari.minimum-idle' -Value '0'
        Assert-MysqlPoolMirror
        $gatewayMirror = Get-MysqlPoolMirror -Target 'gateway'
        Assert-Equal -Expected 0 -Actual $gatewayMirror['spring.datasource.hikari.minimum-idle'] -Because 'Hikari minimum-idle=0 必须放行,并原样镜像 0'
    }
    finally {
        Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case '写路径入口:Assert-MysqlPoolMirror 挂在 zone-up / all-up / infra-up 门禁块里,先于 switch ($Command)' {
    # 生成器取值时会再核一次,但那已经在 Apply-Zone 中途(node-config / gate / scene 都 apply 完了)。上面的负向用例只证明门禁函数会 throw,
    # 这里钉住它确实挂在写路径入口、且先于任何集群写操作(写操作都在 switch ($Command) 的分支里)。与 Write-MysqlConnectionLedger 的先后无关。
    $writeGates = @($deadlineDeployAst.EndBlock.Statements | Where-Object {
        $_ -is [System.Management.Automation.Language.IfStatementAst] -and
        $_.Clauses[0].Item1.Extent.Text -match '^\$Command\s+-in\s+@\(\s*"zone-up"\s*,\s*"all-up"\s*,\s*"infra-up"\s*\)$'
    })
    Assert-Equal -Expected 1 -Actual $writeGates.Count -Because 'k8s_deploy.ps1 顶层应当恰好有一个 if ($Command -in @("zone-up", "all-up", "infra-up")) 写路径门禁块'
    $mirrorCalls = @($writeGates[0].Clauses[0].Item2.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Assert-MysqlPoolMirror' }, $true))
    Assert-Equal -Expected 1 -Actual $mirrorCalls.Count -Because '写路径门禁块里必须调用一次 Assert-MysqlPoolMirror'
    $commandSwitches = @($deadlineDeployAst.EndBlock.Statements | Where-Object {
        $_ -is [System.Management.Automation.Language.SwitchStatementAst] -and $_.Condition.Extent.Text -match '^\(?\s*\$Command\s*\)?$'
    })
    Assert-Equal -Expected 1 -Actual $commandSwitches.Count -Because 'k8s_deploy.ps1 顶层应当恰好有一个 switch ($Command)'
    Assert-True -Condition ($mirrorCalls[0].Extent.StartOffset -lt $commandSwitches[0].Extent.StartOffset) -Because 'Assert-MysqlPoolMirror 必须先于 switch ($Command)(Apply-Infra / Apply-Zone 的集群写操作都在它的分支里)'
}

Test-Case 'mysql-connection-alerts.yaml:PrometheusRule 形状,额外库数阈值与 Get-MysqlConnectionPlan 同源' {
    $alertsRelativePath = 'deploy/k8s/mysql-connection-alerts.yaml'
    $alertsPath = Join-Path (Get-RepoRoot) $alertsRelativePath
    Assert-True -Condition (Test-Path -LiteralPath $alertsPath) -Because "$alertsRelativePath 应当存在(MySQL 连接预算与连接池的告警规则)"
    # 只看非注释行,统一成 LF 后按行锚定:文件头与各条规则上方的注释里也会提到规则名、severity 与阈值,不能让注释把断言喂饱。
    $effective = @((Get-Content -LiteralPath $alertsPath -Raw) -split "`r?`n" | Where-Object { $_ -notmatch '^\s*#' }) -join "`n"
    Assert-Match -Text $effective -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule(与 owner-epoch-alerts.yaml 同一安装方式)'
    Assert-Match -Text $effective -Pattern '(?m)^metadata:[ ]*\n[ ]+name:[ ]*mysql-connection-alerts[ ]*$' -Because 'metadata.name 必须是 mysql-connection-alerts'

    $alerts = [regex]::Matches($effective, '(?m)^[ ]*- alert:[ ]*(?<name>\S+)')
    $expectedAlerts = @('MysqlConnectionsRefused', 'MysqlConnectionsNearMax', 'SqlPoolSlowAcquire', 'SqlPoolSaturated',
        'DbStorePoolsBeyondPlan', 'GatewayHikariAcquireTimeout', 'GatewayHikariSaturated', 'MallHikariAcquireTimeout', 'MallHikariSaturated')
    $actualAlerts = @($alerts | ForEach-Object { $_.Groups['name'].Value })
    Assert-Equal -Expected ($expectedAlerts | Sort-Object -CaseSensitive | Join-String -Separator ',') `
        -Actual ($actualAlerts | Sort-Object -CaseSensitive | Join-String -Separator ',') `
        -Because '规则名单必须完整且不重复:MySQL 服务端 2 条、Go 连接池 3 条、gateway Hikari 连接池 2 条、mall Hikari 连接池 2 条'
    for ($i = 0; $i -lt $alerts.Count; $i++) {
        $bodyEnd = if ($i + 1 -lt $alerts.Count) { $alerts[$i + 1].Index } else { $effective.Length }
        $body = $effective.Substring($alerts[$i].Index, $bodyEnd - $alerts[$i].Index)
        Assert-Match -Text $body -Pattern '(?m)^[ ]+severity:[ ]*\S+' -Because "规则 $($alerts[$i].Groups['name'].Value) 必须带 labels.severity(严重级约定见文件头)"
    }

    # zone 库已退役(A17c),go/db 的池类别只剩 store,阈值按生产 TiDB 规划档核对;不能拿 MySQL 小 K 档误报合法的生产存档库。
    # 提取依赖告警文件「阈值单独占一行,形如 pool="store"}) > 64」的写法(文件里该规则上方的注释写明了这条约定)。
    # 把表达式改写成别的形状会让本条变红 —— 有意为之:要么保持这个形状,要么同步改这里的提取方式。
    $plan = Get-MysqlConnectionPlan
    foreach ($threshold in @(
        @{ Pool = 'store'; PlanKey = 'TidbPlayerStoreShards' }
    )) {
        $thresholdPattern = 'pool="' + [regex]::Escape($threshold.Pool) + '"\}\) > (?<n>\d+)'
        $found = [regex]::Matches($effective, $thresholdPattern)
        Assert-Equal -Expected 1 -Actual $found.Count -Because "$alertsRelativePath 里 pool=`"$($threshold.Pool)`" 的阈值应当恰好出现 1 处(形如 pool=`"$($threshold.Pool)`"}) > N,单独占一行),实际 $($found.Count) 处"
        Assert-Equal -Expected $plan[$threshold.PlanKey] -Actual $found[0].Groups['n'].Value -Because "pool=`"$($threshold.Pool)`" 的阈值必须等于 Get-MysqlConnectionPlan 的 $($threshold.PlanKey):改规划档必须同改告警阈值(反之亦然),并重算 max_connections"
    }
    Assert-NotMatch -Text $effective -Pattern 'pool="(home|extra_zone|extra_non_zone)"' -Because 'go/db 的 home / extra_zone / extra_non_zone 池类别已随 zone 库退役(go/db/internal/metrics 只剩 PoolStore),按旧类别写的表达式永远不响'
}

# ─────────────────────────────────────────────────────────────────
# Redis 连接总账与重启闸(P0-E 第 2 批:docs/handoff/global-singletons-p0-findings-20261014.md「## P0-E」修复设计五)
# ─────────────────────────────────────────────────────────────────
# 全服共连一个共享 Redis(deploy/k8s/manifests/infra/redis.yaml)。MAXCLIENTS 本身的静态契约(恰好定义一次、两条 exec 都带、
# compose 同值、启动时打印 fd 限值)在 redis_maxclients_contract.tests.ps1;这里钉 k8s_deploy.ps1 里的那笔账与重启闸。
# 纯函数按 AST 抽出来直接调用(它们依赖的 Get-MysqlConnectionPlan / Get-ManifestDeploymentReplicas 已由上面 MySQL 一节抽出),
# Assert-RedisCoreRestartConfirmed 读集群的那一步(Get-LiveRedisCoreTemplateDigest)在用例里给替身;写路径打印与 DryRun 产物用
# $devOut(zone-up)/ $battleInfraRun(infra-up)核对;包装入口的透传照上面 GateRouterMode 的做法。全部不碰任何集群。
$redisLedgerFunctionNames = @(
    'Get-RedisConnectionPlan', 'Get-RedisMaxClientsFromManifest', 'Get-RedisPoolMirror', 'Get-RedisConnectionLedgerInputs', 'Get-RedisConnectionLedger',
    'Get-RedisPlayerPoolMirror',
    # 核心那份 = 控制域行(控制端点是核心时)+ 玩家域行(没开玩家域集群时),两张表各自的生成函数(缺口第 34 条第 6b 批)。
    'Get-RedisPoolMirrorSource', 'Get-RedisControlClientRows', 'Get-RedisClusterConnectionLedgerInputs', 'Get-RedisCluster',
    # match 私有集群自己的一份总账(2026-11-11);它的池上限读服务 yaml(Get-RedisMatchPoolMirror),漏抽这个依赖时
    # 两条总账用例都报「The term 'Get-RedisMatchPoolMirror' is not recognized」(2026-12-10 CI)。
    'Get-RedisMatchConnectionLedgerInputs', 'Get-RedisMatchPoolMirror',
    'Get-RedisPodTemplateDigest', 'Get-RedisCoreRestartVerdict', 'Assert-RedisCoreRestartConfirmed', 'Get-LiveRedisCoreTemplateDigest',
    # 没有 sts 与旧 Deployment 时再查孤儿 redis-<n> Pod(2026-10-19,半截的 1 → 3 切换不再被当成全新集群)。
    'Get-LiveRedisOrphanPodOrdinals',
    # 重启闸按服务端预演判定(2026-11-05):取 sts 文档、预演、规范化比较 spec.template。
    'Get-RedisStatefulSetDocument', 'ConvertTo-CanonicalJsonText', 'Get-RedisStatefulSetTemplateElement', 'Compare-RedisPodTemplateJson',
    'Invoke-RedisStatefulSetServerDryRun'
)
foreach ($redisLedgerFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($redisLedgerFunctionNames -contains $redisLedgerFnAst.Name) {
        Set-Item -Path "Function:script:$($redisLedgerFnAst.Name)" -Value $redisLedgerFnAst.Body.GetScriptBlock()
    }
}
foreach ($redisLedgerFnName in $redisLedgerFunctionNames) {
    if (-not (Test-Path "Function:$redisLedgerFnName")) { throw "k8s_deploy.ps1 缺少函数 $redisLedgerFnName(Redis 连接总账 / 重启闸被删了?后续断言无意义)" }
}

# k8s_deploy.ps1 参数块里某个 [int] 参数的缺省值(按 AST 读,不抄数字)。找不到或没有缺省值即 throw。
function Get-K8sDeployIntParamDefault {
    param([Parameter(Mandatory = $true)][string]$Name)
    $found = @($deadlineDeployAst.ParamBlock.Parameters | Where-Object { $_.Name.VariablePath.UserPath -eq $Name })
    if ($found.Count -ne 1 -or $null -eq $found[0].DefaultValue) { throw "k8s_deploy.ps1 的参数块里找不到带缺省值的 -$Name" }
    return [int]$found[0].DefaultValue.Extent.Text
}

# 用仓库权威文件的输入按规划档算一份 Redis 总账(Z、scene 台数、滚动余量、运维余量、告警比例全部取 Get-RedisConnectionPlan),
# 口径同 Write-RedisConnectionLedger:只有 scene 连 Redis,battle 0,滚动余量按一个 C++ 工作负载。缺省输入是两个域都在核心上(dev 缺省),最重的一份。
function Get-RepoRedisPlanLedger {
    # Get-RedisConnectionLedgerInputs 及其依赖按动态作用域读这个变量(在 k8s_deploy.ps1 里它是脚本级变量)。
    $RepoRoot = Get-RepoRoot
    $plan = Get-RedisConnectionPlan
    return Get-RedisConnectionLedger -Inputs (Get-RedisConnectionLedgerInputs) -ZoneCount $plan.ZoneCount `
        -CppZoneProcesses ($plan.ZoneCount * $plan.ScenePerZone) -BattleProcesses 0 -CppSurgeWorkloads 1 `
        -RolloutExtraPodsPerDeployment $plan.RolloutExtraPodsPerDeployment -OpsReserve $plan.OpsReserve -WarnRatio $plan.WarnRatio
}

# DryRun 输出里 kind: StatefulSet、metadata.name 为 redis 的那一份文档(redis.yaml 是多文档,Select-ManifestByName 只按名字取第一块)。
function Select-RedisStatefulSetDocument {
    param([Parameter(Mandatory = $true)][string]$Output)
    $docs = @(foreach ($block in (Get-ManifestBlocks -Output $Output)) {
            foreach ($doc in (($block -replace "`r`n", "`n") -split '(?m)^---[ \t]*$')) {
                if ($doc -cmatch '(?m)^kind:[ \t]*StatefulSet[ \t]*$' -and $doc -cmatch '(?m)^  name:[ \t]*redis[ \t]*$') { $doc }
            }
        })
    if ($docs.Count -ne 1) { throw "DryRun 输出里 StatefulSet redis 应当恰好 1 份,实际 $($docs.Count) 份" }
    return $docs[0]
}

# 各分项拍成一行,断言失败时看分项用。
function Format-RedisConnectionLedger {
    param([Parameter(Mandatory = $true)][System.Collections.IDictionary]$Ledger)
    return (@($Ledger.Keys | ForEach-Object { "$_=$($Ledger[$_])" }) -join ' ')
}

Test-Case 'Redis 连接总账:规划档峰值 ≤ 80% × redis.yaml 的 MAXCLIENTS;规划 zone 数与滚动余量与 MySQL 总账同源,scene 台数等于参数缺省值' {
    $plan = Get-RedisConnectionPlan
    $mysqlPlan = Get-MysqlConnectionPlan
    Assert-Equal -Expected $mysqlPlan.ZoneCount -Actual $plan.ZoneCount -Because '规划 zone 数只有一个来源(Get-MysqlConnectionPlan),不写第二个 4'
    Assert-Equal -Expected $mysqlPlan.RolloutExtraPodsPerDeployment -Actual $plan.RolloutExtraPodsPerDeployment -Because '滚动余量与 MySQL 总账同一来源'
    Assert-Equal -Expected (Get-K8sDeployIntParamDefault -Name 'SceneReplicas') -Actual $plan.ScenePerZone -Because '规划档每 zone scene 台数取 -SceneReplicas 的缺省值'
    foreach ($retired in @('GatePerZone', 'BattleProcesses')) {
        Assert-True -Condition (-not $plan.Contains($retired)) -Because "gate、battle 不连 Redis(缺口第 34 条第 3 批),规划档不该再有 $retired"
    }
    Assert-Equal -Expected 0.8 -Actual $plan.WarnRatio -Because '告警水位是 80%(与负责人定的口径一致;改它要同改 README 与告警文案)'

    $ledger = Get-RepoRedisPlanLedger
    $line80 = [Math]::Floor($ledger.MaxClients * 0.8)
    Assert-Equal -Expected $line80 -Actual $ledger.WarnAt -Because '总账的告警水位必须就是 ⌊0.8 × maxclients⌋'
    Assert-True -Condition ($ledger.Peak -le $line80) -Because ("规划档(zones={0})峰值 {1} 超过 80% × maxclients = {2}:要么收紧连接(显式 PoolSize、减副本),要么在维护窗口抬高 redis.yaml 的 MAXCLIENTS(先在线 CONFIG SET)。分项:{3}" -f $plan.ZoneCount, $ledger.Peak, $line80, (Format-RedisConnectionLedger -Ledger $ledger))
}

Test-Case 'Redis 总账输入(两个域都在核心上,dev 缺省):客户端表 = 控制域行 + 玩家域行;副本数读 manifest;池上限读服务 yaml;核心上没有缺省大小的池;有缺省池的 manifest CPU limit ≤ GOMAXPROCS' {
    $RepoRoot = Get-RepoRoot
    $inputs = Get-RedisConnectionLedgerInputs
    Assert-Equal -Expected 10 -Actual $inputs.GoPoolSizePerProc -Because 'go-redis v9 的 PoolSize 缺省 = 10 × GOMAXPROCS(只用于缺省大小的池;核心上已经没有,match 私有集群那份还有)'
    # scene 每进程:控制域 1 条(tlsControlRedis)+ 玩家域 1 条(tlsPlayerRedis,没开玩家域集群时沿用 control_redis 的地址,仍是独立客户端);gate、battle 不连 Redis。
    Assert-Equal -Expected 2 -Actual $inputs.CppConnectionsPerProcess -Because '两个域都在核心上,scene 每进程 2 条'
    Assert-Equal -Expected 1 -Actual (Get-RedisConnectionLedgerInputs -PlayerOnCore $false).CppConnectionsPerProcess -Because '玩家域搬到集群,核心上只剩控制域那 1 条'
    Assert-Equal -Expected 1 -Actual (Get-RedisConnectionLedgerInputs -ControlOnCore $false).CppConnectionsPerProcess -Because '控制域搬到集群,核心上只剩玩家域那 1 条'

    $controlRows = @(Get-RedisControlClientRows -Cluster $false)
    $playerRows = @((Get-RedisClusterConnectionLedgerInputs -Cluster (Get-RedisCluster -Kind 'player')).Clients)
    Assert-Equal -Expected (@(@($controlRows) + @($playerRows) | ForEach-Object { $_.Name }) -join ',') -Actual (@($inputs.Clients | ForEach-Object { $_.Name }) -join ',') `
        -Because '核心那份就是两张表直接拼:不合并、不丢行(同一个服务两行,总账按行求和)'
    Assert-Equal -Expected (@($controlRows | ForEach-Object { $_.Name }) -join ',') -Actual (@((Get-RedisConnectionLedgerInputs -PlayerOnCore $false).Clients | ForEach-Object { $_.Name }) -join ',') `
        -Because '玩家域搬走后核心上只剩控制域那张表'
    $names = @($inputs.Clients | ForEach-Object { $_.Name })
    foreach ($absent in @('db', 'chat', 'rank', 'client-rpc-router')) {
        Assert-True -Condition ($names -notcontains $absent) -Because "$absent 不连 Redis,总账里不该有它"
    }

    # 控制域每副本 = ControlPools × 池上限 + 唤醒订阅 + 固定连接。池上限在这里独立读服务 yaml(不经被测函数),写死的池上限从源码读。
    # 换键名、多建一个句柄、或删掉显式值时这里先变红,逼着同改总账那一行。
    $quotaSource = [IO.File]::ReadAllText((Join-Path $RepoRoot 'go/guild/internal/logic/application_quota.go'))
    $quotaPool = [int][regex]::Match($quotaSource, '(?m)^\s*(?:const\s+)?ApplicationQuotaRedisPoolSize\s*=\s*(\d+)\s*$').Groups[1].Value
    $loginSvcSource = [IO.File]::ReadAllText((Join-Path $RepoRoot 'go/login/internal/svc/servicecontext.go'))
    $admitPool = [regex]::Match($loginSvcSource, 'func mustNewQueueAdmitRedis\([^)]*\)[^{]*\{\s*c\.PoolSizePerNode\s*=\s*(\d+)')
    Assert-True -Condition ($quotaPool -gt 0 -and $admitPool.Success) -Because '写死的池上限要从源码读到(guild 的 ApplicationQuotaRedisPoolSize、login 的 mustNewQueueAdmitRedis),写法变了同步本用例'
    $controlPool = {
        param([string]$Path, [string]$KeyPath = 'ControlRedis.PoolSizePerNode')
        $raw = Get-EtcValue -RelativePath $Path -KeyPath $KeyPath
        $value = 0
        Assert-True -Condition ([int]::TryParse([string]$raw, [ref]$value) -and $value -gt 0) -Because "$Path 的 $KeyPath='$raw' 必须显式写正整数(0 / 不写 = 客户端缺省值,ConfigMap 镜像不出来)"
        $value
    }
    $expectedControl = [ordered]@{
        # login 本机回落 Node.RedisClient,K8s 上它的 ControlRedis 段原样写 Node.RedisClient.PoolSize;排队放行流水线另有专用的 1 条(按打开计)。
        'login'          = @{ Scope = 'zone'; Pools = (& $controlPool 'go/login/etc/login.yaml' 'Node.RedisClient.PoolSize'); PubSub = 0; Fixed = [int]$admitPool.Groups[1].Value }
        # 名字读缓存与 GM 回收的落地唤醒各一个同配置的客户端;唤醒订阅单实例每副本 1 条(都按打开计)。
        'data-service'   = @{ Scope = 'zone'; Pools = 2 * (& $controlPool 'go/data_service/etc/data_service.yaml'); PubSub = 1; Fixed = 0 }
        'player-locator' = @{ Scope = 'zone'; Pools = (& $controlPool 'go/player_locator/etc/player_locator.yaml'); PubSub = 0; Fixed = 0 }
        'scene-manager'  = @{ Scope = 'zone'; Pools = (& $controlPool 'go/scene_manager/etc/scene_manager_service.yaml'); PubSub = 0; Fixed = 0 }
        # Java 网关的 Lettuce:Spring 自动装配的共享连接 + 限流专用,按 2 记。
        'gateway'        = @{ Scope = 'zone'; Pools = 0; PubSub = 0; Fixed = 2 }
        'friend'         = @{ Scope = 'global'; Pools = (& $controlPool 'go/friend/etc/friend.yaml'); PubSub = 0; Fixed = 0 }
        'trade'          = @{ Scope = 'global'; Pools = (& $controlPool 'go/trade/etc/trade.yaml'); PubSub = 1; Fixed = 0 }
        'guild'          = @{ Scope = 'global'; Pools = (& $controlPool 'go/guild/etc/guild.yaml'); PubSub = 1; Fixed = $quotaPool }
        'player-inbox'   = @{ Scope = 'global'; Pools = (& $controlPool 'go/player_inbox/etc/player_inbox.yaml'); PubSub = 0; Fixed = 0 }
    }
    Assert-Equal -Expected (@($expectedControl.Keys) -join ',') -Actual (@($controlRows | ForEach-Object { $_.Name }) -join ',') `
        -Because '连控制域的服务名单(match 的私有 Redis 在 redis-match-cluster,mail 只有玩家域句柄);新增一个连控制域的服务 = 总账加一行'
    foreach ($row in $controlRows) {
        $want = $expectedControl[[string]$row.Name]
        Assert-Equal -Expected ('{0}/{1}/0/{2}/{3}' -f $want.Scope, $want.Pools, $want.PubSub, $want.Fixed) `
            -Actual ('{0}/{1}/{2}/{3}/{4}' -f $row.Scope, $row.ConfiguredPoolConns, $row.DefaultPools, $row.PubSub, $row.Fixed) `
            -Because "$($row.Name) 的控制域行(Scope / 显式池 / 缺省池 / 订阅 / 固定)"
    }
    # 控制集群口径只有唤醒订阅不同:按 slot 分组每副本 64 条,按全落在一个主节点上记。
    foreach ($row in @(Get-RedisControlClientRows -Cluster $true)) {
        $wantPubSub = if ($expectedControl[[string]$row.Name].PubSub -gt 0) { 64 } else { 0 }
        Assert-Equal -Expected $wantPubSub -Actual $row.PubSub -Because "$($row.Name) 在控制集群上的唤醒订阅条数"
    }
    foreach ($client in $playerRows) {
        Assert-Equal -Expected 0 -Actual ([int]$client.DefaultPools + [int]$client.PubSub) -Because "$($client.Name) 在玩家域没有缺省池和 Pub/Sub(各行的池上限见 redis_player_cluster_contract)"
    }

    # match 私有集群那份总账(Get-RedisMatchConnectionLedgerInputs)一并核副本数。它也是显式池(shared/clusterredis,缺口第 34 条),
    # 没有缺省池,下面的 CPU limit 核对对它不生效;有缺省池的行才核。
    foreach ($client in @($inputs.Clients) + @((Get-RedisMatchConnectionLedgerInputs).Clients)) {
        $manifestText = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) $client.Manifest)) -replace "`r`n", "`n"
        $replicas = [regex]::Matches($manifestText, '(?m)^  replicas:[ \t]*(\d+)[ \t]*$')
        Assert-Equal -Expected 1 -Actual $replicas.Count -Because "$($client.Manifest) 里两格缩进的 replicas 行应恰好 1 处"
        Assert-Equal -Expected $replicas[0].Groups[1].Value -Actual $client.Replicas -Because "$($client.Name) 的副本数必须读自 $($client.Manifest)"
        if ($client.DefaultPools -le 0) { continue }

        # G(GOMAXPROCS)按 2 记的前提:Go 1.25+ 容器感知按 CPU limit 向上取整、下限 2(外部常识,待 S6 实测)。limit 超过 G 核,
        # 缺省池这一列就低估了池上限 —— 在这里变红,逼着重算总账(或给该服务显式 PoolSize,见上面的 $explicitPools)。
        # 显式 PoolSize 的池不随 CPU limit 变,不在这里核。
        $lines = $manifestText -split "`n"
        $cpuLimits = New-Object System.Collections.Generic.List[double]
        for ($i = 0; $i -lt $lines.Count; $i++) {
            $limitsLine = [regex]::Match($lines[$i], '^(?<indent>[ ]+)limits:[ \t]*$')
            if (-not $limitsLine.Success) { continue }
            for ($j = $i + 1; $j -lt $lines.Count; $j++) {
                if ($lines[$j].Trim().Length -eq 0) { continue }
                if (($lines[$j].Length - $lines[$j].TrimStart().Length) -le $limitsLine.Groups['indent'].Value.Length) { break }
                $cpu = [regex]::Match($lines[$j], '^[ ]+cpu:[ \t]*"?(?<v>[0-9]+(?:\.[0-9]+)?)(?<m>m?)"?[ \t]*$')
                if ($cpu.Success) {
                    $cores = [double]::Parse($cpu.Groups['v'].Value, [Globalization.CultureInfo]::InvariantCulture)
                    if ($cpu.Groups['m'].Value -eq 'm') { $cores = $cores / 1000 }
                    $cpuLimits.Add($cores)
                }
            }
        }
        Assert-Equal -Expected 1 -Actual $cpuLimits.Count -Because "$($client.Manifest) 应当恰好有 1 个 CPU limit(没有 limit 时 GOMAXPROCS = 节点核数,总账无从谈起)"
        Assert-True -Condition ($cpuLimits[0] -le $client.GoMaxProcs) -Because ("{0} 的 CPU limit {1} 核超过了总账里记的 GOMAXPROCS={2}:池上限 = 10 × GOMAXPROCS 会跟着变大,重算 Get-RedisConnectionLedgerInputs 的这一行" -f $client.Name, $cpuLimits[0], $client.GoMaxProcs)
    }
}

Test-Case '自检:Redis 总账公式逐项可复现,滚动余量只按「每副本之和」计,输入非法即 throw 并点名' {
    # 合成输入:每一项取互不相同的值,任何一项漏算、zone / global 接反、显式池 / PubSub / Fixed 漏加,结果都对不上。不读仓库文件。
    #   zoneA(只有显式池,GOMAXPROCS 写 0 也合法)每副本 = 20 + 1 = 21;zoneB = 2 × 10 × 3 = 60;zoneJ(非 Go)= 2;
    #   globalA = 1 × 10 × 1 = 10;globalB(显式池 + 缺省池混合)= 10 + 1 × 10 × 1 + 1 = 21
    #   每 zone = 2 × 21 + 3 × 60 + 4 × 2 = 230;全局 = 5 × 10 + 2 × 21 + battle 3 × 1 = 95
    #   稳态 = 3 × 230 + C++ 20 × 1 + 95 = 805;滚动余量 = 2 × (21 + 60 + 2 + 10 + 21 + 3 × 1) = 234
    #   峰值 = 805 + 234 + 运维 7 = 1046;告警水位 = ⌊1000 × 0.8⌋ = 800;余量 = 1000 − 1046 = −46
    $newInputs = {
        [ordered]@{
            MaxClients = 1000; GoPoolSizePerProc = 10; CppConnectionsPerProcess = 1
            Clients = @(
                [ordered]@{ Name = 'zoneA'; Scope = 'zone'; Replicas = 2; ConfiguredPoolConns = 20; DefaultPools = 0; GoMaxProcs = 0; PubSub = 1; Fixed = 0 }
                [ordered]@{ Name = 'zoneB'; Scope = 'zone'; Replicas = 3; ConfiguredPoolConns = 0; DefaultPools = 2; GoMaxProcs = 3; PubSub = 0; Fixed = 0 }
                [ordered]@{ Name = 'zoneJ'; Scope = 'zone'; Replicas = 4; ConfiguredPoolConns = 0; DefaultPools = 0; GoMaxProcs = 0; PubSub = 0; Fixed = 2 }
                [ordered]@{ Name = 'globalA'; Scope = 'global'; Replicas = 5; ConfiguredPoolConns = 0; DefaultPools = 1; GoMaxProcs = 1; PubSub = 0; Fixed = 0 }
                [ordered]@{ Name = 'globalB'; Scope = 'global'; Replicas = 2; ConfiguredPoolConns = 10; DefaultPools = 1; GoMaxProcs = 1; PubSub = 1; Fixed = 0 }
            )
        }
    }
    $shape = @{ ZoneCount = 3; CppZoneProcesses = 20; BattleProcesses = 3; RolloutExtraPodsPerDeployment = 2; OpsReserve = 7; WarnRatio = 0.8 }
    $ledger = Get-RedisConnectionLedger -Inputs (& $newInputs) @shape
    Assert-Equal -Expected '230/95/805/234/7/1046/1000/800/-46' -Actual ('{0}/{1}/{2}/{3}/{4}/{5}/{6}/{7}/{8}' -f $ledger.PerZone, $ledger.Global, $ledger.Steady, $ledger.RolloutSurge, $ledger.OpsReserve, $ledger.Peak, $ledger.MaxClients, $ledger.WarnAt, $ledger.Headroom) -Because '分项依次是 每 zone、全局、稳态、滚动余量、运维余量、峰值、上限、告警水位、余量'

    $noRollout = @{} + $shape
    $noRollout['RolloutExtraPodsPerDeployment'] = 0
    $withoutRollout = Get-RedisConnectionLedger -Inputs (& $newInputs) @noRollout
    Assert-Equal -Expected 234 -Actual ($ledger.Peak - $withoutRollout.Peak) -Because 'R=2 与 R=0 的峰值之差 = 2 × (每副本之和 + 3 个 C++ 工作负载);不乘副本数,也不乘 zone 数'
    Assert-Equal -Expected $withoutRollout.Steady -Actual $ledger.Steady -Because '滚动余量不进稳态'

    $missingKey = & $newInputs
    $missingKey.Remove('MaxClients')
    $negativeReplicas = & $newInputs
    $negativeReplicas.Clients[0]['Replicas'] = -1
    $badScope = & $newInputs
    $badScope.Clients[1]['Scope'] = 'Zone'
    $zeroConnections = & $newInputs
    $zeroConnections.Clients[2]['Fixed'] = 0
    $poolWithoutProcs = & $newInputs
    $poolWithoutProcs.Clients[3]['GoMaxProcs'] = 0
    $negativeConfiguredPool = & $newInputs
    $negativeConfiguredPool.Clients[0]['ConfiguredPoolConns'] = -1
    $missingConfiguredPool = & $newInputs
    $missingConfiguredPool.Clients[4].Remove('ConfiguredPoolConns')
    $noClients = & $newInputs
    $noClients['Clients'] = @()
    foreach ($bad in @(
        @{ Why = '缺 MaxClients'; Inputs = $missingKey; Pattern = 'Redis 连接总账.*输入 MaxClients=' }
        @{ Why = '副本数为负'; Inputs = $negativeReplicas; Pattern = 'Redis 连接总账.*客户端 zoneA 的 Replicas=' }
        @{ Why = 'Scope 大小写不对'; Inputs = $badScope; Pattern = "Redis 连接总账.*客户端 zoneB 的 Scope='Zone'" }
        @{ Why = '每副本 0 条'; Inputs = $zeroConnections; Pattern = 'Redis 连接总账.*客户端 zoneJ 每副本 0 条连接' }
        @{ Why = '有缺省大小的 Go 池却没有 GOMAXPROCS'; Inputs = $poolWithoutProcs; Pattern = 'Redis 连接总账.*客户端 globalA .*GoMaxProcs 必须为正' }
        @{ Why = '显式池上限为负'; Inputs = $negativeConfiguredPool; Pattern = 'Redis 连接总账.*客户端 zoneA 的 ConfiguredPoolConns=' }
        @{ Why = '缺 ConfiguredPoolConns(不能当成 0)'; Inputs = $missingConfiguredPool; Pattern = 'Redis 连接总账.*客户端 globalB 的 ConfiguredPoolConns=' }
        @{ Why = '客户端表为空'; Inputs = $noClients; Pattern = 'Redis 连接总账.*Clients 为空' }
    )) {
        $message = ''
        try { Get-RedisConnectionLedger -Inputs $bad.Inputs @shape | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern $bad.Pattern -Because "$($bad.Why) 必须 throw 并点名,不能当成 0 条或某个默认值算下去"
    }
    $badRatio = @{} + $shape
    $badRatio['WarnRatio'] = 1.5
    $message = ''
    try { Get-RedisConnectionLedger -Inputs (& $newInputs) @badRatio | Out-Null } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern 'WarnRatio=1\.5 必须在 \(0, 1\] 内' -Because '告警比例越界必须 throw'
}

Test-Case 'ConfigMap 镜像控制域池上限 ControlRedis.PoolSizePerNode == 服务 yaml(zone-up:login / player-locator / scene-manager / data-service;infra-up:friend / trade / guild / player-inbox),Redis 连接总账读同一个键' {
    # 控制域句柄都是 shared/clusterredis(缺口第 34 条第 2b、4、5 批)。ControlRedis 写了地址就不再继承别处的池与超时(clusterredis.Config.OrDefault),
    # 镜像漏写时按 0 加载 = 回到客户端缺省池,集群跑的就不是账上的数,而且没有任何报错。login 本机没有 ControlRedis 段(回落 Node.RedisClient),
    # K8s 上它的 ControlRedis 段写 Node.RedisClient.PoolSize。
    # 全局服务只在 infra-up / all-up 的基础设施阶段生成:做法同上面「连 MySQL 的 ConfigMap 只有总账认识的那些」那次 infra-up
    # (去掉 -SkipGoSvc / -WaitReady、补 -GoSvcRegistry,仍是 DryRun)。
    $infraArgs = @($BattleInfraArgs | Where-Object { $_ -notin @('-SkipGoSvc', '-WaitReady') }) + @('-GoSvcRegistry', 'registry.invalid/test', '-KafkaBrokers', '3')
    Assert-True -Condition (($infraArgs -contains '-DryRun') -and -not ($infraArgs -contains '-SkipGoSvc')) -Because '夹具前提:这次 infra-up 必须仍是 DryRun(不碰任何集群),且不再跳过 Go 服务'
    $infraRun = Invoke-DeployDryRun -Arguments $infraArgs -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $infraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($infraRun.Output)"
    foreach ($mirror in @(
            @{ Output = $devOut; Svc = 'login'; File = 'login.yaml'; Source = 'go/login/etc/login.yaml'; SourceKey = 'Node.RedisClient.PoolSize' }
            @{ Output = $devOut; Svc = 'player-locator'; File = 'player_locator.yaml'; Source = 'go/player_locator/etc/player_locator.yaml'; SourceKey = 'ControlRedis.PoolSizePerNode' }
            @{ Output = $devOut; Svc = 'scene-manager'; File = 'scene_manager_service.yaml'; Source = 'go/scene_manager/etc/scene_manager_service.yaml'; SourceKey = 'ControlRedis.PoolSizePerNode' }
            @{ Output = $devOut; Svc = 'data-service'; File = 'data_service.yaml'; Source = 'go/data_service/etc/data_service.yaml'; SourceKey = 'ControlRedis.PoolSizePerNode' }
            @{ Output = $infraRun.Output; Svc = 'friend'; File = 'friend.yaml'; Source = 'go/friend/etc/friend.yaml'; SourceKey = 'ControlRedis.PoolSizePerNode' }
            @{ Output = $infraRun.Output; Svc = 'trade'; File = 'trade.yaml'; Source = 'go/trade/etc/trade.yaml'; SourceKey = 'ControlRedis.PoolSizePerNode' }
            @{ Output = $infraRun.Output; Svc = 'guild'; File = 'guild.yaml'; Source = 'go/guild/etc/guild.yaml'; SourceKey = 'ControlRedis.PoolSizePerNode' }
            @{ Output = $infraRun.Output; Svc = 'player-inbox'; File = 'player_inbox.yaml'; Source = 'go/player_inbox/etc/player_inbox.yaml'; SourceKey = 'ControlRedis.PoolSizePerNode' }
        )) {
        $configMap = "go-svc-$($mirror.Svc)-config"
        $block = Select-ManifestByName -Output $mirror.Output -Name $configMap
        Assert-True -Condition ($null -ne $block) -Because "DryRun 输出里应当有 $configMap"
        $flat = ConvertTo-FlatManifest -Block $block
        $expected = Get-EtcValue -RelativePath $mirror.Source -KeyPath $mirror.SourceKey
        Assert-Equal -Expected $expected -Actual (Get-FlatValue -Flat $flat -KeyPath "data.$($mirror.File).ControlRedis.PoolSizePerNode") `
            -Because "$configMap 的 ControlRedis.PoolSizePerNode 必须与 $($mirror.Source) 的 $($mirror.SourceKey) 一致(生成器不得自带常数;Redis 连接总账读的是同一个键)"
    }
    # login 的 Node.RedisClient 段(本机回落;dev 没开玩家域集群时玩家域与登录域落在它上面)照样镜像池上限。
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-login-config')
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/login/etc/login.yaml' -KeyPath 'Node.RedisClient.PoolSize') `
        -Actual (Get-FlatValue -Flat $loginFlat -KeyPath 'data.login.yaml.Node.RedisClient.PoolSize') -Because 'go-svc-login-config 的 Node.RedisClient.PoolSize 必须与 go/login/etc/login.yaml 一致'
}

# go-redis 池上限镜像(Get-RedisPoolMirror)读的服务配置。夹具用例把它们拷到临时目录再逐项改坏,不碰仓库。
$redisPoolMirrorFixtureFiles = @(
    'go/match/etc/match_service.yaml'
    'go/login/etc/login.yaml'
    'go/db/etc/db.yaml'
    'go/data_service/etc/data_service.yaml'
    'go/player_locator/etc/player_locator.yaml'
    'go/trade/etc/trade.yaml'
    'go/guild/etc/guild.yaml'
    'go/friend/etc/friend.yaml'
    'go/player_inbox/etc/player_inbox.yaml'
    'go/scene_manager/etc/scene_manager_service.yaml'
    'go/mail/etc/mail.yaml'
)

Test-Case '负向:服务 yaml 的控制域池上限不是正整数时 Get-RedisPoolMirror throw 并点名文件与键路径,总账输入同样 throw(夹具是临时目录里的副本,不碰仓库)' {
    # 0 在 Go 侧 = 客户端缺省池(负数拒启):镜像一个 0 进 ConfigMap,集群里生效的就不是写出来的值,总账也不是集群的账。
    # 总账输入(Get-RedisConnectionLedgerInputs)由写路径入口的 Write-RedisConnectionLedger 先于任何集群写操作调用,它 throw 就不留半截部署。
    $tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('redis-pool-mirror-' + [guid]::NewGuid().ToString('N'))
    $resetFixture = {
        foreach ($rel in $redisPoolMirrorFixtureFiles) {
            $dst = Join-Path $tempRoot $rel
            New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dst) | Out-Null
            Copy-Item -LiteralPath (Join-Path (Get-RepoRoot) $rel) -Destination $dst -Force
        }
    }
    try {
        # 总账输入还要读各 manifest 的副本数与 redis.yaml 的 MAXCLIENTS:整棵 deploy/k8s/manifests 拷一次(夹具只改服务 yaml)。
        $k8sDir = Join-Path $tempRoot 'deploy/k8s'
        New-Item -ItemType Directory -Force -Path $k8sDir | Out-Null
        Copy-Item -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests') -Destination $k8sDir -Recurse -Force
        # Get-AuthoritativeScalar / Get-ManifestDeploymentReplicas 按动态作用域读 $RepoRoot(在 k8s_deploy.ps1 里是脚本级变量)。
        $RepoRoot = $tempRoot
        # 前提:副本不改就该放行,且每个目标恰好一个正整数池上限。否则下面几条负向断言分不清是谁造成的失败。
        & $resetFixture
        # 每个控制域客户端恰好一个池键:login 是 Node.RedisClient.PoolSize(K8s 上原样写进它的 ControlRedis 段),其余是 ControlRedis.PoolSizePerNode。
        # match 的私有 Redis 在 redis-match-cluster、mail 只有玩家域句柄、chat 不连 Redis,都不是这里的目标。
        foreach ($target in @('login', 'player-locator', 'scene-manager', 'data-service', 'friend', 'trade', 'guild', 'player-inbox')) {
            $values = Get-RedisPoolMirror -Target $target
            $expectedKey = if ($target -eq 'login') { 'Node.RedisClient.PoolSize' } else { 'ControlRedis.PoolSizePerNode' }
            Assert-Equal -Expected $expectedKey -Actual (@($values.Keys) -join ',') -Because "前提:$target 的控制域池键"
            foreach ($poolSize in $values.Values) { Assert-True -Condition ($poolSize -gt 0) -Because "前提:仓库里 $target 的池上限是正整数" }
        }
        [void](Get-RedisConnectionLedgerInputs)

        foreach ($bad in @(
            @{ Why = 'login 写 0(= 客户端缺省池)'; Target = 'login'; File = 'go/login/etc/login.yaml'; KeyPath = 'Node.RedisClient.PoolSize'; Value = '0' }
            @{ Why = 'player-locator 写小数'; Target = 'player-locator'; File = 'go/player_locator/etc/player_locator.yaml'; KeyPath = 'ControlRedis.PoolSizePerNode'; Value = '20.5' }
            @{ Why = 'scene-manager 写 0'; Target = 'scene-manager'; File = 'go/scene_manager/etc/scene_manager_service.yaml'; KeyPath = 'ControlRedis.PoolSizePerNode'; Value = '0' }
            @{ Why = 'data-service 写负数'; Target = 'data-service'; File = 'go/data_service/etc/data_service.yaml'; KeyPath = 'ControlRedis.PoolSizePerNode'; Value = '-1' }
            @{ Why = 'friend 写 0'; Target = 'friend'; File = 'go/friend/etc/friend.yaml'; KeyPath = 'ControlRedis.PoolSizePerNode'; Value = '0' }
            @{ Why = 'trade 写 0'; Target = 'trade'; File = 'go/trade/etc/trade.yaml'; KeyPath = 'ControlRedis.PoolSizePerNode'; Value = '0' }
            @{ Why = 'guild 写负数'; Target = 'guild'; File = 'go/guild/etc/guild.yaml'; KeyPath = 'ControlRedis.PoolSizePerNode'; Value = '-1' }
            @{ Why = 'player-inbox 写 0'; Target = 'player-inbox'; File = 'go/player_inbox/etc/player_inbox.yaml'; KeyPath = 'ControlRedis.PoolSizePerNode'; Value = '0' }
        )) {
            & $resetFixture
            Set-FixtureYamlScalar -Path (Join-Path $tempRoot $bad.File) -KeyPath $bad.KeyPath -Value $bad.Value
            $message = ''
            try { Get-RedisPoolMirror -Target $bad.Target | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern 'Redis 连接池镜像' -Because "$($bad.Why):必须 throw(fail-closed),不能把非法池值镜像进 ConfigMap"
            Assert-Match -Text $message -Pattern ([regex]::Escape("$($bad.File) 的 $($bad.KeyPath)='$($bad.Value)'")) -Because "$($bad.Why):错误必须点名文件、键路径与值"
            $message = ''
            try { Get-RedisConnectionLedgerInputs | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern 'Redis 连接池镜像' -Because "$($bad.Why):总账输入同样必须 throw(写路径入口先于任何集群写操作读它)"
        }
    }
    finally {
        Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case '部署写路径打印 Redis connection ledger:zone-up 的数字可按同一组函数重算,zones= 与 MySQL 那一行相同,先于任何 kubectl 写操作;infra-up 同样打印一行' {
    $zones = @((Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/zones.json') -Raw | ConvertFrom-Json).zones)
    $sceneDefault = Get-K8sDeployIntParamDefault -Name 'SceneReplicas'
    # 基线 DryRun($BaseArgs)是 zone-up -ZoneId 101、读 deploy/k8s/zones.json:Z = 其中全部 zone ∪ 101;101 按命令行(缺省)台数,
    # 其余 zone 按 zones.json 的 replicas(没写的键落回缺省)。zones.json 只用 legacy 单池,拆分池的键出现时本例要跟着改。
    # C++ 只有 scene 连 Redis(缺口第 34 条第 3 批),只数 scene;基线 DryRun 没开两套集群,两个域都在核心上(总账输入的缺省)。
    $sceneByZone = @{}
    foreach ($zone in $zones) {
        $replicaKeys = if ($null -ne $zone.replicas) { @($zone.replicas.PSObject.Properties.Name) } else { @() }
        Assert-True -Condition (-not ($replicaKeys -contains 'scene_world' -or $replicaKeys -contains 'scene_instance')) -Because '夹具前提:deploy/k8s/zones.json 不用 scene 拆分池'
        $sceneByZone[[int]$zone.zoneId] = if ($replicaKeys -contains 'scene') { [int]$zone.replicas.scene } else { $sceneDefault }
    }
    $sceneByZone[101] = $sceneDefault
    $sceneTotal = 0
    foreach ($processes in $sceneByZone.Values) { $sceneTotal += $processes }

    $RepoRoot = Get-RepoRoot
    $plan = Get-RedisConnectionPlan
    $deployLedger = Get-RedisConnectionLedger -Inputs (Get-RedisConnectionLedgerInputs) -ZoneCount $sceneByZone.Count -CppZoneProcesses $sceneTotal `
        -BattleProcesses 0 -CppSurgeWorkloads 1 -RolloutExtraPodsPerDeployment $plan.RolloutExtraPodsPerDeployment -OpsReserve $plan.OpsReserve -WarnRatio $plan.WarnRatio
    $planLedger = Get-RepoRedisPlanLedger

    $ledgerLines = @($devOut -split "`r?`n" | Where-Object { $_ -match '^\s*Redis connection ledger: zones=' })
    Assert-Equal -Expected 1 -Actual $ledgerLines.Count -Because 'zone-up 写路径入口必须恰好打印一行 Redis connection ledger(Write-RedisConnectionLedger)'
    $ledgerLine = [string]$ledgerLines[0]
    $deployPart = 'Redis connection ledger: zones={0} steady={1} peak={2} maxclients={3} warn_at={4} headroom={5};' -f $sceneByZone.Count, $deployLedger.Steady, $deployLedger.Peak, $deployLedger.MaxClients, $deployLedger.WarnAt, $deployLedger.Headroom
    Assert-Match -Text $ledgerLine -Pattern ('^\s*' + [regex]::Escape($deployPart)) -Because ("本次部署那一份必须与总账函数按同一组输入算出的值一致。分项:{0}" -f (Format-RedisConnectionLedger -Ledger $deployLedger))
    $planPart = '; plan zones={0} peak={1} headroom={2}' -f $plan.ZoneCount, $planLedger.Peak, $planLedger.Headroom
    Assert-Match -Text $ledgerLine -Pattern ([regex]::Escape($planPart) + '\s*$') -Because '规划档那一份必须与 Get-RedisConnectionPlan 算出的值一致,且 zones 配置在场时行尾没有 zones_config=missing'
    Assert-NotMatch -Text $devOut -Pattern '\[RedisConnectionLedger\]OverWarnRatio:' -Because '仓库 zones.json 与规划档都在 80% 水位以内,基线 DryRun 不该打这条警告'

    $firstKubectlAt = $devOut.IndexOf('[dry-run] kubectl')
    Assert-True -Condition ($firstKubectlAt -lt 0 -or $devOut.IndexOf('Redis connection ledger:') -lt $firstKubectlAt) -Because '总账在写路径入口打印,先于任何 kubectl 写操作'

    # zone 集合与 MySQL 那一份同一口径(Write-RedisConnectionLedger 的注释写明两处一起改):两行的 zones= 必须相等,zone-up 与 infra-up 都核。
    foreach ($run in @(@{ Label = 'zone-up'; Output = $devOut }, @{ Label = 'infra-up'; Output = $battleInfraRun.Output })) {
        $redisLines = @($run.Output -split "`r?`n" | Where-Object { $_ -match '^\s*Redis connection ledger: zones=' })
        $mysqlLines = @($run.Output -split "`r?`n" | Where-Object { $_ -match '^\s*MySQL connection ledger: zones=' })
        Assert-Equal -Expected 1 -Actual $redisLines.Count -Because "$($run.Label) 写路径入口必须恰好打印一行 Redis connection ledger"
        Assert-Equal -Expected 1 -Actual $mysqlLines.Count -Because "$($run.Label) 写路径入口必须恰好打印一行 MySQL connection ledger(对照前提)"
        $redisZones = [regex]::Match([string]$redisLines[0], 'zones=(\d+) ').Groups[1].Value
        $mysqlZones = [regex]::Match([string]$mysqlLines[0], 'zones=(\d+) ').Groups[1].Value
        Assert-Equal -Expected $mysqlZones -Actual $redisZones -Because "$($run.Label):Redis 与 MySQL 两份总账数的是同一批 zone"
    }
}

Test-Case '重启闸纯判定:线上不存在 → absent(放行),只剩旧 Deployment → legacy-deployment(要确认),摘要相同 → unchanged(放行),摘要不同或线上没有注解 → restart(要确认)' {
    foreach ($case in @(
        @{ Exists = $false; Live = ''; Desired = 'abcdef0123456789'; Verdict = 'absent' }
        @{ Exists = $false; Live = '0000000000000000'; Desired = 'abcdef0123456789'; Verdict = 'absent' }
        @{ Exists = $false; Legacy = $false; Live = ''; Desired = 'abcdef0123456789'; Verdict = 'absent' }
        @{ Exists = $false; Legacy = $true; Live = ''; Desired = 'abcdef0123456789'; Verdict = 'legacy-deployment' }
        # 有 sts 时旧 Deployment 那一项不参与判定(不该同时出现;出现了也按 sts 的摘要判)。
        @{ Exists = $true; Legacy = $true; Live = 'abcdef0123456789'; Desired = 'abcdef0123456789'; Verdict = 'unchanged' }
        @{ Exists = $true; Live = 'abcdef0123456789'; Desired = 'abcdef0123456789'; Verdict = 'unchanged' }
        @{ Exists = $true; Live = ' abcdef0123456789 '; Desired = 'abcdef0123456789'; Verdict = 'unchanged' }
        @{ Exists = $true; Live = '0000000000000000'; Desired = 'abcdef0123456789'; Verdict = 'restart' }
        @{ Exists = $true; Live = 'ABCDEF0123456789'; Desired = 'abcdef0123456789'; Verdict = 'restart' }
        @{ Exists = $true; Live = ''; Desired = 'abcdef0123456789'; Verdict = 'restart' }
        @{ Exists = $true; Live = $null; Desired = 'abcdef0123456789'; Verdict = 'restart' }
    )) {
        $liveText = if ($null -eq $case.Live) { '<null>' } else { "'$($case.Live)'" }
        # 不带 Legacy 键的行:不传 -LegacyDeployment,同时钉住它的缺省值(旧调用方不受影响)。
        $verdict = if ($case.ContainsKey('Legacy')) {
            Get-RedisCoreRestartVerdict -LiveExists $case.Exists -LiveDigest $case.Live -DesiredDigest $case.Desired -LegacyDeployment $case.Legacy
        }
        else {
            Get-RedisCoreRestartVerdict -LiveExists $case.Exists -LiveDigest $case.Live -DesiredDigest $case.Desired
        }
        Assert-Equal -Expected $case.Verdict -Actual $verdict -Because "线上存在=$($case.Exists) 旧 Deployment=$($case.Legacy) 注解=$liveText → 本次 $($case.Desired):没有注解按「要确认」处理(P0-E 之前部署的实例,第一次 apply 一定重启);只剩旧 Deployment 时 apply 会删它(停机、数据不迁移),同样要确认"
    }
    # 孤儿 Pod(2026-10-19):没有 sts、没有旧 Deployment,但 redis-<n> Pod 仍在服务 → orphan-pods(要确认);旧 Deployment 优先;有 sts 时不看。
    Assert-Equal -Expected 'orphan-pods' -Actual (Get-RedisCoreRestartVerdict -LiveExists $false -LiveDigest '' -DesiredDigest 'abcdef0123456789' -OrphanPodCount 1) -Because '1 → 3 切换在 orphan 删除之后失败、重跑时不能当成全新集群放行'
    Assert-Equal -Expected 'legacy-deployment' -Actual (Get-RedisCoreRestartVerdict -LiveExists $false -LiveDigest '' -DesiredDigest 'abcdef0123456789' -LegacyDeployment $true -OrphanPodCount 1) -Because '旧 Deployment 的切换走它自己的分支'
    Assert-Equal -Expected 'absent' -Actual (Get-RedisCoreRestartVerdict -LiveExists $false -LiveDigest '' -DesiredDigest 'abcdef0123456789' -OrphanPodCount 0) -Because '三样都没有才是全新集群'
    Assert-Equal -Expected 'unchanged' -Actual (Get-RedisCoreRestartVerdict -LiveExists $true -LiveDigest 'abcdef0123456789' -DesiredDigest 'abcdef0123456789' -OrphanPodCount 3) -Because '有 sts 时孤儿计数不参与判定'
}

# 假的 StatefulSet redis JSON(kubectl get / apply --dry-run=server -o json 的形状,只留比较用得到的字段)。
# -Image 决定 Pod 模板;-StsAnnotation 是 sts 自己 metadata 上的文本摘要注解(不在 Pod 模板里);-TemplateAnnotations 进 Pod 模板;
# -Shuffle 产出同一个对象的另一种写法:键顺序全反、带缩进(kubectl 两次输出的排版不必逐字相同,比较不能依赖它)。
function New-RedisStsJson {
    param(
        [string]$Image = 'redis:7.2',
        [string]$StsAnnotation = 'abcdef0123456789',
        [System.Collections.IDictionary]$TemplateAnnotations = $null,
        [switch]$Shuffle
    )
    if ($Shuffle) {
        $templateMetadata = [ordered]@{ labels = [ordered]@{ app = 'redis' } }
        if ($null -ne $TemplateAnnotations) { $templateMetadata = [ordered]@{ labels = [ordered]@{ app = 'redis' }; annotations = $TemplateAnnotations } }
        $container = [ordered]@{ ports = @([ordered]@{ protocol = 'TCP'; containerPort = 6379 }); image = $Image; name = 'redis' }
        $template = [ordered]@{ spec = [ordered]@{ terminationGracePeriodSeconds = 30; containers = @($container) }; metadata = $templateMetadata }
        $object = [ordered]@{ spec = [ordered]@{ template = $template; replicas = 1 }; metadata = [ordered]@{ annotations = [ordered]@{ 'mmorpg.io/redis-pod-template-digest' = $StsAnnotation }; name = 'redis' }; kind = 'StatefulSet'; apiVersion = 'apps/v1' }
        return ($object | ConvertTo-Json -Depth 20)
    }
    $templateMetadata = [ordered]@{ labels = [ordered]@{ app = 'redis' } }
    if ($null -ne $TemplateAnnotations) { $templateMetadata = [ordered]@{ annotations = $TemplateAnnotations; labels = [ordered]@{ app = 'redis' } } }
    $container = [ordered]@{ name = 'redis'; image = $Image; ports = @([ordered]@{ containerPort = 6379; protocol = 'TCP' }) }
    $template = [ordered]@{ metadata = $templateMetadata; spec = [ordered]@{ containers = @($container); terminationGracePeriodSeconds = 30 } }
    $object = [ordered]@{ apiVersion = 'apps/v1'; kind = 'StatefulSet'; metadata = [ordered]@{ name = 'redis'; annotations = [ordered]@{ 'mmorpg.io/redis-pod-template-digest' = $StsAnnotation } }; spec = [ordered]@{ replicas = 1; template = $template } }
    return ($object | ConvertTo-Json -Depth 20 -Compress)
}

Test-Case '重启闸比较(Compare-RedisPodTemplateJson,纯函数):键顺序与排版不同算相同;改镜像 / 改模板注解算不同并点出键;sts 自己的注解不参与;两边都有 restartedAt 算相同;前提不成立一律 throw' {
    $base = New-RedisStsJson
    $same = Compare-RedisPodTemplateJson -LiveJson $base -DesiredJson (New-RedisStsJson -Shuffle)
    Assert-True -Condition (-not $same.Changed) -Because '同一个对象换个键顺序、换个缩进,Pod 模板没变'
    Assert-Equal -Expected $same.LiveDigest -Actual $same.DesiredDigest -Because '规范化之后两边的摘要相同'
    Assert-Match -Text $same.LiveDigest -Pattern '^[0-9a-f]{16}$' -Because '模板摘要是 16 位小写十六进制'
    Assert-Equal -Expected 0 -Actual @($same.ChangedPaths).Count -Because '没变就没有变化的键'

    $image = Compare-RedisPodTemplateJson -LiveJson $base -DesiredJson (New-RedisStsJson -Image 'redis:7.4' -Shuffle)
    Assert-True -Condition $image.Changed -Because '改镜像就是改 Pod 模板(会滚动)'
    Assert-Equal -Expected 'spec.containers' -Actual (@($image.ChangedPaths) -join ',') -Because '变化点到 spec 下的键'
    Assert-True -Condition ($image.LiveDigest -ne $image.DesiredDigest) -Because '变了摘要就不同'

    $annotated = Compare-RedisPodTemplateJson -LiveJson $base -DesiredJson (New-RedisStsJson -TemplateAnnotations ([ordered]@{ 'example.io/x' = '1' }))
    Assert-Equal -Expected 'metadata.annotations' -Actual (@($annotated.ChangedPaths) -join ',') -Because 'Pod 模板上的注解也是模板的一部分(改了会滚动)'

    $stsOnly = Compare-RedisPodTemplateJson -LiveJson $base -DesiredJson (New-RedisStsJson -StsAnnotation '0000000000000000')
    Assert-True -Condition (-not $stsOnly.Changed) -Because 'sts 自己 metadata 上的注解(文本摘要)不在 Pod 模板里,改它不滚动'

    $restarted = [ordered]@{ 'kubectl.kubernetes.io/restartedAt' = '2026-11-05T10:00:00+08:00' }
    $both = Compare-RedisPodTemplateJson -LiveJson (New-RedisStsJson -TemplateAnnotations $restarted) -DesiredJson (New-RedisStsJson -TemplateAnnotations $restarted -Shuffle)
    Assert-True -Condition (-not $both.Changed) -Because 'rollout restart 写的 restartedAt 不在清单里,三方合并保留它,预演结果与线上都有,不算变化'

    foreach ($bad in @(
        @{ Why = '不是 JSON'; Live = 'not json'; Pattern = '不是合法的 JSON' }
        @{ Why = '不是 StatefulSet'; Live = '{"kind":"Deployment","metadata":{"name":"redis"},"spec":{"template":{}}}'; Pattern = '不是 StatefulSet redis' }
        @{ Why = '名字不对'; Live = '{"kind":"StatefulSet","metadata":{"name":"redis-queue-g0"},"spec":{"template":{}}}'; Pattern = '不是 StatefulSet redis' }
        @{ Why = '没有 spec.template'; Live = '{"kind":"StatefulSet","metadata":{"name":"redis"},"spec":{"replicas":1}}'; Pattern = '没有 spec\.template' }
    )) {
        $message = ''
        try { Compare-RedisPodTemplateJson -LiveJson $bad.Live -DesiredJson $base | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern $bad.Pattern -Because "$($bad.Why):比较的前提不成立就不能判「没变」"
        $message = ''
        try { Compare-RedisPodTemplateJson -LiveJson $base -DesiredJson $bad.Live | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern $bad.Pattern -Because "$($bad.Why)(预演结果一侧):同样 throw"
    }
}

Test-Case '重启闸预演(Invoke-RedisStatefulSetServerDryRun):与真 apply 同一种客户端 apply,加 --dry-run=server -o json;kubectl 失败或无输出一律 throw;临时文件用完即删' {
    function Build-KubectlBaseArgs { return , @('--context', 'contract-ctx') }
    $kubectlCalls = [System.Collections.Generic.List[string]]::new()
    $seen = @{ File = ''; Content = '' }
    function kubectl {
        $kubectlCalls.Add($args -join ' ')
        $fileAt = [array]::IndexOf([string[]]$args, '-f')
        if ($fileAt -ge 0) { $seen.File = [string]$args[$fileAt + 1]; $seen.Content = Get-Content -LiteralPath $seen.File -Raw }
        $global:LASTEXITCODE = [int]$fake.Exit
        return $fake.Out
    }
    try {
        $yaml = "apiVersion: apps/v1`nkind: StatefulSet`nmetadata:`n`tname: redis`n"
        $fake = @{ Exit = 0; Out = (New-RedisStsJson) }
        $text = Invoke-RedisStatefulSetServerDryRun -Namespace 'contract-ns' -StatefulSetYaml $yaml
        Assert-Equal -Expected (New-RedisStsJson) -Actual $text -Because '返回预演结果的 JSON 原文'
        Assert-Equal -Expected 1 -Actual $kubectlCalls.Count -Because '只调用一次 kubectl'
        Assert-Match -Text $kubectlCalls[0] -Pattern '^--context contract-ctx apply -n contract-ns --dry-run=server -o json -f .+$' -Because '与真 apply 同一种客户端 apply(同 namespace、同 kubeconfig 参数),只多 --dry-run=server -o json'
        Assert-True -Condition ($seen.Content -ceq ($yaml -replace "`t", '    ')) -Because '提交的就是调用方给的那份 sts(制表符换成 4 个空格,同 Invoke-KubectlWithInputFile)'
        Assert-True -Condition (-not (Test-Path -LiteralPath $seen.File)) -Because '临时文件用完即删'

        foreach ($fail in @(@{ Why = 'kubectl 失败'; Exit = 1; Out = '' }, @{ Why = '退出码 0 但没有输出'; Exit = 0; Out = '' })) {
            $fake = @{ Exit = $fail.Exit; Out = $fail.Out }
            $message = ''
            try { Invoke-RedisStatefulSetServerDryRun -Namespace 'contract-ns' -StatefulSetYaml $yaml | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern '服务端预演\(kubectl apply --dry-run=server\)失败' -Because "$($fail.Why):不知道会不会重启就不放行(fail-closed)"
            Assert-Match -Text $message -Pattern '本次未做任何写操作' -Because "$($fail.Why):预演在 Apply-Infra 的任何写操作之前"
            Assert-True -Condition (-not (Test-Path -LiteralPath $seen.File)) -Because "$($fail.Why):失败时临时文件同样删掉"
        }
    }
    finally {
        $global:LASTEXITCODE = 0
    }
}

Test-Case '负向:重启闸按服务端预演判定:Pod 模板与线上不同就 throw(两边摘要、变化的键、「apply 会重启 redis-0,全服登录中断并重放 AOF」、-ConfirmRedisCoreRestart);相同放行(线上没有摘要注解也一样);给了开关只告警放行;DryRun 不查集群' {
    # Assert-RedisCoreRestartConfirmed 按动态作用域读 $DryRun / $InfraNamespace / $ConfirmRedisCoreRestart。读集群的两步在这里给替身:
    # Get-LiveRedisCoreTemplateDigest 返回 $stubLive,Invoke-RedisStatefulSetServerDryRun 返回 $stubDesired,各记调用次数。不起 kubectl。
    $InfraNamespace = 'contract-redis-gate'
    $desired = 'abcdef0123456789'
    $stsYaml = "apiVersion: apps/v1`nkind: StatefulSet`nmetadata:`n  name: redis`n"
    $queries = [ref]0
    $dryRuns = [ref]0
    function Get-LiveRedisCoreTemplateDigest {
        param([string]$Namespace)
        if ($DryRun) { throw 'DryRun 下不该查集群' }
        $queries.Value = $queries.Value + 1
        return $stubLive
    }
    function Invoke-RedisStatefulSetServerDryRun {
        param([string]$Namespace, [string]$StatefulSetYaml)
        if ($DryRun) { throw 'DryRun 下不该预演' }
        if ($StatefulSetYaml -cne $stsYaml -or $Namespace -cne $InfraNamespace) { throw '预演提交的必须是调用方给的那份 sts、infra namespace' }
        $dryRuns.Value = $dryRuns.Value + 1
        return $stubDesired
    }

    $DryRun = $false
    $ConfirmRedisCoreRestart = $false
    $liveJson = New-RedisStsJson -Image 'redis:7.2'
    foreach ($case in @(
        @{ Why = '清单改了镜像'; Live = $liveJson; Desired = (New-RedisStsJson -Image 'redis:7.4') }
        # 线上被 kubectl set image 带外改过、清单没动:注解仍等于本次文本摘要(以前判 unchanged 放行),预演结果已被改回清单值。
        @{ Why = '带外改过镜像'; Live = (New-RedisStsJson -Image 'redis:7.2-hotfix'); Desired = $liveJson }
    )) {
        $stubLive = [pscustomobject]@{ Exists = $true; Digest = $desired; Json = $case.Live; LegacyDeployment = $false }
        $stubDesired = $case.Desired
        $message = ''
        try { Assert-RedisCoreRestartConfirmed -DesiredDigest $desired -StatefulSetYaml $stsYaml } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern 'apply 会重启 redis-0,全服登录中断并重放 AOF' -Because "$($case.Why):拒绝文本必须说清后果"
        Assert-Match -Text $message -Pattern '-ConfirmRedisCoreRestart' -Because "$($case.Why):拒绝文本必须点名确认开关"
        Assert-Match -Text $message -Pattern '本次未做任何写操作' -Because "$($case.Why):闸在 Apply-Infra 的任何写操作之前"
        Assert-Match -Text $message -Pattern ([regex]::Escape("namespace=$InfraNamespace")) -Because "$($case.Why):拒绝文本必须点名 namespace"
        Assert-Match -Text $message -Pattern '变化在 spec\.containers' -Because "$($case.Why):拒绝文本要点出变化落在哪些键上"
        $comparison = Compare-RedisPodTemplateJson -LiveJson $case.Live -DesiredJson $case.Desired
        Assert-Match -Text $message -Pattern ([regex]::Escape($comparison.DesiredDigest) + '[^\n]*' + [regex]::Escape($comparison.LiveDigest)) -Because "$($case.Why):拒绝文本给出预演与线上两边的模板摘要(服务端算的,不是注解)"
    }

    # 不需要确认的两种:预演后模板与线上相同(线上没有摘要注解、键顺序不同也一样),以及全新集群(不预演)。
    $stubLive = [pscustomobject]@{ Exists = $true; Digest = ''; Json = $liveJson; LegacyDeployment = $false }
    $stubDesired = New-RedisStsJson -Image 'redis:7.2' -StsAnnotation $desired -Shuffle
    $passed = (Assert-RedisCoreRestartConfirmed -DesiredDigest $desired -StatefulSetYaml $stsYaml 6>&1 | Out-String)
    Assert-Match -Text $passed -Pattern 'Redis restart gate: server-side dry-run shows the redis pod template unchanged' -Because '模板真没变就放行;线上没有摘要注解(P0-E 之前部署的)不再一律要求确认'
    $stubLive = [pscustomobject]@{ Exists = $false; Digest = ''; Json = ''; LegacyDeployment = $false; OrphanPods = @() }
    $passed = (Assert-RedisCoreRestartConfirmed -DesiredDigest $desired -StatefulSetYaml $stsYaml 6>&1 | Out-String)
    Assert-Match -Text $passed -Pattern '\(first deployment\)' -Because '全新集群(未上线前的首次部署)放行,不需要 -ConfirmRedisCoreRestart'

    # 给了开关:放行,只打 [RedisCoreRestart]Confirmed 告警(带变化的键)。
    $ConfirmRedisCoreRestart = $true
    $stubLive = [pscustomobject]@{ Exists = $true; Digest = $desired; Json = $liveJson; LegacyDeployment = $false }
    $stubDesired = New-RedisStsJson -Image 'redis:7.4'
    $warning = (Assert-RedisCoreRestartConfirmed -DesiredDigest $desired -StatefulSetYaml $stsYaml 3>&1 | Out-String)
    Assert-Match -Text $warning -Pattern '\[RedisCoreRestart\]Confirmed:[^\n]*spec\.containers' -Because '给了 -ConfirmRedisCoreRestart 时放行,但要留一条告警说明这次会重启 redis-0、变化在哪'
    Assert-Equal -Expected 5 -Actual $queries.Value -Because '非 DryRun 下每次过闸都读一次线上现状(两次拒绝 + 一次相同 + 一次全新集群 + 一次带开关放行)'
    Assert-Equal -Expected 4 -Actual $dryRuns.Value -Because '只有线上 sts 在时才预演(全新集群那一次不预演)'

    # DryRun 不查集群也不预演:替身在 DryRun 下被调用就 throw,这里必须平安返回、次数不变。
    $DryRun = $true
    Assert-RedisCoreRestartConfirmed -DesiredDigest $desired -StatefulSetYaml $stsYaml
    Assert-Equal -Expected 5 -Actual $queries.Value -Because 'DryRun 不连集群,重启闸只打一行说明'
    Assert-Equal -Expected 4 -Actual $dryRuns.Value -Because 'DryRun 不做服务端预演'
}

Test-Case '负向:线上只剩旧 Deployment redis(2026-09-19 之前的形态)时重启闸拒绝,写明停机切换、数据不迁移并点名 -ConfirmRedisCoreRestart;给了开关只告警放行' {
    # 以前这种集群被判成「全新集群」放行,随后 Apply-Infra 无确认地 delete deployment redis(emptyDir,数据清空)。
    $InfraNamespace = 'contract-redis-gate'
    $desired = 'abcdef0123456789'
    $DryRun = $false
    function Get-LiveRedisCoreTemplateDigest {
        param([string]$Namespace)
        return [pscustomobject]@{ Exists = $false; Digest = ''; Json = ''; LegacyDeployment = $true }
    }
    function Invoke-RedisStatefulSetServerDryRun { throw '线上没有 sts/redis 时没有可比的对象,不该预演' }

    $ConfirmRedisCoreRestart = $false
    $message = ''
    try { Assert-RedisCoreRestartConfirmed -DesiredDigest $desired -StatefulSetYaml 'kind: StatefulSet' } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern '还有旧的 deployment/redis' -Because '拒绝文本必须点明线上是旧 Deployment,不是「摘要不同」'
    Assert-Match -Text $message -Pattern '不迁移' -Because '切 StatefulSet 时 emptyDir 里的数据不迁移,拒绝文本必须说清'
    Assert-Match -Text $message -Pattern '本次未做任何写操作' -Because '闸在 Apply-Infra 的任何写操作(含 delete deployment redis)之前'
    Assert-Match -Text $message -Pattern '-ConfirmRedisCoreRestart' -Because '拒绝文本必须点名确认开关'
    Assert-Match -Text $message -Pattern ([regex]::Escape("namespace=$InfraNamespace")) -Because '拒绝文本必须点名 namespace'

    $ConfirmRedisCoreRestart = $true
    $warning = (Assert-RedisCoreRestartConfirmed -DesiredDigest $desired -StatefulSetYaml 'kind: StatefulSet' 3>&1 | Out-String)
    Assert-Match -Text $warning -Pattern '\[RedisCoreRestart\]Confirmed:[^\n]*legacy deployment/redis' -Because '给了开关放行,但要留一条告警说明这次会删旧 Deployment'
}

Test-Case '重启闸读线上(Get-LiveRedisCoreTemplateDigest):kubectl 失败一律 throw(fail-closed);没有 sts 时再查旧 Deployment;有 sts 时读出摘要注解、不查 Deployment' {
    # 被测函数按 AST 抽出(见本节开头),它读 $script:RedisPodTemplateDigestAnnotation:键名同样按 AST 取,不抄字面量。
    $annotationAssign = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$script:RedisPodTemplateDigestAnnotation' }, $true)
    Assert-True -Condition ($null -ne $annotationAssign) -Because 'k8s_deploy.ps1 里应当有 $script:RedisPodTemplateDigestAnnotation'
    $script:RedisPodTemplateDigestAnnotation = $annotationAssign.Right.Extent.Text.Trim().Trim("'", '"')
    $digest = 'abcdef0123456789'
    $stsJson = '{"metadata":{"name":"redis","annotations":{"' + $script:RedisPodTemplateDigestAnnotation + '":"' + $digest + '"}}}'

    # 假 kubectl:函数优先于外部程序,被测函数里的 `& kubectl` 解析到这里(按动态作用域)。按资源种类回应 $fake 里的
    # { Exit; Out },退出码经 $global:LASTEXITCODE 交回(被测函数读它)。每次调用记一行参数。
    function Build-KubectlBaseArgs { return , @() }
    $kubectlCalls = [System.Collections.Generic.List[string]]::new()
    function kubectl {
        $line = $args -join ' '
        $kubectlCalls.Add($line)
        $reply = if ($line -match '\bstatefulset\b') { $fake.Sts } elseif ($line -match '\bdeployment\b') { $fake.Deploy } elseif ($line -match '\bget pods\b') { $fake.Pods } else { throw "假 kubectl:意料之外的调用 kubectl $line" }
        $global:LASTEXITCODE = [int]$reply.Exit
        return $reply.Out
    }
    try {
        # 查 sts 失败:throw,不再往下查(查不到不等于不存在)。
        $fake = @{ Sts = @{ Exit = 1; Out = '' }; Deploy = @{ Exit = 0; Out = '' } }
        $kubectlCalls.Clear(); $message = ''
        try { Get-LiveRedisCoreTemplateDigest -Namespace 'contract-ns' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '查询线上 StatefulSet redis 失败' -Because 'kubectl 失败按 fail-closed 处理;当成「不存在」会把要重启误判成全新集群放行'
        Assert-Equal -Expected 1 -Actual $kubectlCalls.Count -Because '查 sts 失败就停,不再查 Deployment'
        Assert-Match -Text $kubectlCalls[0] -Pattern 'get statefulset redis -n contract-ns --ignore-not-found -o json' -Because '读的是指定 namespace 的 sts/redis,不存在时输出为空而不是报错'

        # 没有 sts,查 Deployment 失败:同样 throw。
        $fake = @{ Sts = @{ Exit = 0; Out = '' }; Deploy = @{ Exit = 1; Out = '' } }
        $kubectlCalls.Clear(); $message = ''
        try { Get-LiveRedisCoreTemplateDigest -Namespace 'contract-ns' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '查询线上 Deployment redis 失败' -Because '查旧 Deployment 失败同样 fail-closed'
        Assert-Match -Text ($kubectlCalls -join "`n") -Pattern 'get deployment redis -n contract-ns --ignore-not-found' -Because '没有 sts 时要再查旧 Deployment'

        # 没有 sts,有旧 Deployment → LegacyDeployment。
        $fake = @{ Sts = @{ Exit = 0; Out = '' }; Deploy = @{ Exit = 0; Out = 'deployment.apps/redis' } }
        $live = Get-LiveRedisCoreTemplateDigest -Namespace 'contract-ns'
        Assert-True -Condition (-not $live.Exists -and $live.LegacyDeployment) -Because '线上只剩旧 Deployment redis 时必须报 LegacyDeployment,不能当成全新集群'

        Assert-NotMatch -Text ($kubectlCalls -join "`n") -Pattern 'get pods' -Because '只剩旧 Deployment 时不查孤儿 Pod(它的 Pod 名字不是 redis-<n>,切换走 legacy 分支)'

        # 三样都没有 → 全新集群。
        $fake = @{ Sts = @{ Exit = 0; Out = '' }; Deploy = @{ Exit = 0; Out = '' }; Pods = @{ Exit = 0; Out = '' } }
        $kubectlCalls.Clear()
        $live = Get-LiveRedisCoreTemplateDigest -Namespace 'contract-ns'
        Assert-True -Condition (-not $live.Exists -and -not $live.LegacyDeployment -and @($live.OrphanPods).Count -eq 0) -Because '三样都没有才是全新集群'
        Assert-Match -Text ($kubectlCalls -join "`n") -Pattern 'get pods -n contract-ns -l app=redis --ignore-not-found -o name' -Because '没有 sts 与旧 Deployment 时要再查孤儿 redis Pod'

        # 没有 sts 与旧 Deployment,但有孤儿 redis-0(1 → 3 切换在 orphan 删除之后失败):报出孤儿序号;代理 Pod 与旧 Deployment 形态的名字不计。
        $fake = @{ Sts = @{ Exit = 0; Out = '' }; Deploy = @{ Exit = 0; Out = '' }; Pods = @{ Exit = 0; Out = "pod/redis-0`npod/redis-7d9f8c-abcde" } }
        $live = Get-LiveRedisCoreTemplateDigest -Namespace 'contract-ns'
        Assert-Equal -Expected '0' -Actual (@($live.OrphanPods) -join ',') -Because '只认 StatefulSet 形态的 redis-<n>'

        # 查孤儿 Pod 失败:同样 throw。
        $fake = @{ Sts = @{ Exit = 0; Out = '' }; Deploy = @{ Exit = 0; Out = '' }; Pods = @{ Exit = 1; Out = '' } }
        $message = ''
        try { Get-LiveRedisCoreTemplateDigest -Namespace 'contract-ns' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '查询线上 redis Pod 失败' -Because '查不到不等于没有孤儿 Pod(fail-closed)'

        # 有 sts:读出注解里的摘要,不查 Deployment。
        $fake = @{ Sts = @{ Exit = 0; Out = $stsJson }; Deploy = @{ Exit = 1; Out = '' } }
        $kubectlCalls.Clear()
        $live = Get-LiveRedisCoreTemplateDigest -Namespace 'contract-ns'
        Assert-True -Condition ($live.Exists -and -not $live.LegacyDeployment) -Because '有 sts/redis 时存在、不是旧形态'
        Assert-Equal -Expected $digest -Actual $live.Digest -Because '摘要取自 sts 自己 metadata 上的注解'
        Assert-True -Condition ($live.Json -ceq $stsJson) -Because '线上 sts 的完整 JSON 原样交给重启闸,与服务端预演结果比较 spec.template'
        Assert-Equal -Expected 1 -Actual $kubectlCalls.Count -Because '有 sts 时不必再查 Deployment'
    }
    finally {
        # 假 kubectl 改过全局退出码;复位,免得影响后面按 $LASTEXITCODE 判断的用例。
        $global:LASTEXITCODE = 0
    }
}

Test-Case 'Redis Pod 模板摘要只跟 Pod 模板走:改 YAML 注释、模板外的对象、换行风格都不变;改 MAXCLIENTS 或启动薄壳里的一行 shell 注释就变;没有 StatefulSet redis 即 throw' {
    $base = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/infra/redis.yaml')) -replace "`r`n", "`n"
    $baseDigest = Get-RedisPodTemplateDigest -ManifestContent $base
    Assert-Match -Text $baseDigest -Pattern '^[0-9a-f]{16}$' -Because '摘要是 16 位小写十六进制'

    # 不该变:Pod 模板里加一行 YAML 注释(apply 不会重启,不该要求确认)。
    $withYamlComment = $base.Replace("`n          env:`n", "`n          # contract test: yaml comment only`n          env:`n")
    Assert-True -Condition ($withYamlComment -ne $base) -Because '夹具前提:redis.yaml 里有一行 10 格缩进的 env:(容器的 env 段)'
    Assert-Equal -Expected $baseDigest -Actual (Get-RedisPodTemplateDigest -ManifestContent $withYamlComment) -Because '只改 YAML 注释不改 Pod 模板'
    # 不该变:模板外的对象(PDB)与 StatefulSet 自己的注解。
    $outside = $base.Replace('minAvailable: 1', 'minAvailable: 0').Replace('"__REDIS_POD_TEMPLATE_DIGEST__"', '"0123456789abcdef"')
    Assert-True -Condition ($outside -ne $base) -Because '夹具前提:redis.yaml 里有 PDB 的 minAvailable: 1 与摘要注解占位'
    Assert-Equal -Expected $baseDigest -Actual (Get-RedisPodTemplateDigest -ManifestContent $outside) -Because 'PDB 与 StatefulSet 自己的 metadata 不在 Pod 模板里,改它们不重启 redis-0'
    # 不该变:CRLF 与 LF。
    Assert-Equal -Expected $baseDigest -Actual (Get-RedisPodTemplateDigest -ManifestContent ($base -replace "`n", "`r`n")) -Because '工作树的换行风格不该让摘要变'

    # 该变:启动薄壳里加一行 shell 注释(它在字面块里,是 Pod 模板的一部分,改了照样滚动)、MAXCLIENTS 改值。
    $maxLine = [regex]::Match($base, '(?m)^(?<indent>[ ]+)MAXCLIENTS=(?<n>\d+)$')
    Assert-True -Condition $maxLine.Success -Because '夹具前提:redis.yaml 的启动薄壳里有 MAXCLIENTS=<数字> 一行'
    $withShellComment = $base.Insert($maxLine.Index + $maxLine.Length, "`n" + $maxLine.Groups['indent'].Value + '# contract test: shell comment')
    Assert-True -Condition ((Get-RedisPodTemplateDigest -ManifestContent $withShellComment) -ne $baseDigest) -Because '字面块里的 shell 注释是 Pod 模板的一部分:改了 apply 会重启 redis-0,摘要必须变'
    $bumped = $base.Substring(0, $maxLine.Index) + $maxLine.Groups['indent'].Value + 'MAXCLIENTS=' + ([long]$maxLine.Groups['n'].Value + 1) + $base.Substring($maxLine.Index + $maxLine.Length)
    Assert-True -Condition ((Get-RedisPodTemplateDigest -ManifestContent $bumped) -ne $baseDigest) -Because '改 MAXCLIENTS 就是改 Pod 模板,摘要必须变'

    # throw:清单里没有 StatefulSet redis。
    $noStatefulSet = @(($base -split '(?m)^---[ \t]*$') | Where-Object { $_ -notmatch '(?m)^kind:[ \t]*StatefulSet[ \t]*$' }) -join "---`n"
    $message = ''
    try { Get-RedisPodTemplateDigest -ManifestContent $noStatefulSet | Out-Null } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern 'Redis Pod 模板摘要.*实际 0 份' -Because '找不到 StatefulSet redis 必须 throw,不能拿一个空摘要去比'
}

Test-Case 'infra-up DryRun:sts/redis 自己的 metadata 带 16 位模板摘要注解(不在 Pod 模板里),值 == 按产物与按仓库文件重算;重启闸与 maxclients 核对在 DryRun 下只打说明' {
    Assert-Equal -Expected 0 -Actual $battleInfraRun.ExitCode -Because "infra-up DryRun 必须成功。输出: $($battleInfraRun.Output)"
    $annotationAssign = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$script:RedisPodTemplateDigestAnnotation' }, $true)
    Assert-True -Condition ($null -ne $annotationAssign) -Because 'k8s_deploy.ps1 里应当有 $script:RedisPodTemplateDigestAnnotation(重启闸读线上注解用的键)'
    $annotationKey = $annotationAssign.Right.Extent.Text.Trim().Trim("'", '"')

    $doc = Select-RedisStatefulSetDocument -Output $battleInfraRun.Output
    Assert-NotMatch -Text $doc -Pattern '(?-i)__[A-Z][A-Z0-9_]*__' -Because '占位必须全部替换(摘要注解占位由 Apply-Infra 填)'
    $annotation = [regex]::Match($doc, '(?m)^  annotations:[ \t]*\n    ' + [regex]::Escape($annotationKey) + ':[ \t]*"(?<digest>[0-9a-f]{16})"[ \t]*$')
    Assert-True -Condition $annotation.Success -Because "StatefulSet redis 自己的 metadata(两格缩进的 annotations:)下必须有 ${annotationKey}: `"<16 位十六进制>`""
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($doc, [regex]::Escape($annotationKey)).Count) -Because '摘要注解只能在 StatefulSet 自己的 metadata 上;写进 Pod 模板会让每次改摘要都滚动 redis-0'
    $digest = $annotation.Groups['digest'].Value
    Assert-Equal -Expected (Get-RedisPodTemplateDigest -ManifestContent $doc) -Actual $digest -Because '注解里的摘要必须等于对 apply 出去的那份 Pod 模板重算的结果'
    $fileText = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/infra/redis.yaml')).Replace('__INFRA_NAMESPACE__', 'contract-battle-infra')
    Assert-Equal -Expected (Get-RedisPodTemplateDigest -ManifestContent $fileText) -Actual $digest -Because 'Apply-Infra 开头的重启闸与写进注解的摘要出自同一个文件、同一种渲染'

    Assert-Match -Text $battleInfraRun.Output -Pattern ('Redis restart gate: skipped in DryRun \(cluster not queried\); rendered pod template digest=' + $digest + ' confirm_redis_core_restart=False') -Because 'DryRun 不查集群,重启闸只打一行说明(带本次摘要与收到的开关值;这次没给开关)'
    $RepoRoot = Get-RepoRoot
    Assert-Match -Text $battleInfraRun.Output -Pattern ('\[dry-run\] redis maxclients check skipped \(manifest MAXCLIENTS=' + (Get-RedisMaxClientsFromManifest) + '\)') -Because '-WaitReady 的部署后核对在 DryRun 下只打说明,不 exec 进 Pod'
    $gateAt = $battleInfraRun.Output.IndexOf('Redis restart gate:')
    $firstWrite = [regex]::Match($battleInfraRun.Output, '\[dry-run\] kubectl [^\r\n]*\b(?:apply|delete|create|patch|replace)\b')
    Assert-True -Condition ($gateAt -ge 0 -and (-not $firstWrite.Success -or $gateAt -lt $firstWrite.Index)) -Because '重启闸必须先于 Apply-Infra 的任何写操作(Ensure-Namespace、删旧 Deployment、建 Secret、apply)'
}

Test-Case 'Apply-Infra 只读一次 redis.yaml:过闸算摘要、循环里 apply、-WaitReady 部署后核对的 MAXCLIENTS 都用同一份内容(AST 契约)' {
    # DryRun 产物测不出「读了两次」:跑测期间文件不变,两次读的结果相同。这里按代码形状钉住修复(2026-10-16 审查 P0-E E3):
    # 以前过闸读一次、循环里又 Get-Content 一次,两次之间文件被改时闸按旧内容放行而实际 apply 新模板。
    $applyInfra = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Apply-Infra' }, $true)
    Assert-True -Condition ($null -ne $applyInfra) -Because 'k8s_deploy.ps1 里应当有 Apply-Infra'
    $commands = @($applyInfra.Body.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] }, $true))
    $redisReads = @($commands | Where-Object { $_.GetCommandName() -eq 'Get-Content' -and $_.Extent.Text -match '\$redisManifestPath\b' })
    Assert-Equal -Expected 1 -Actual $redisReads.Count -Because 'Apply-Infra 里只能有一处 Get-Content 读 redis.yaml($redisManifestPath)'
    $loopUsesRendered = $applyInfra.Body.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$manifestContent' -and $a.Right.Extent.Text.Trim() -eq '$redisManifestRendered' }, $true)
    Assert-True -Condition ($null -ne $loopUsesRendered) -Because '循环里 redis.yaml 分支必须直接用过闸那一份($manifestContent = $redisManifestRendered),不重读文件'
    # 修复前的第二次读就是循环里的 `Get-Content -Path $path`。只数 $redisManifestPath 看不见它,所以再钉住:循环里每一处读 $path 的
    # Get-Content 都必须落在「是 redis.yaml」那个 if 的 else 分支里,redis.yaml 走不到它(redis.yaml 只在部署核心时进列表,那时一定已读过)。
    $loopReads = @($commands | Where-Object { $_.GetCommandName() -eq 'Get-Content' -and $_.Extent.Text -match '\$path\b' })
    Assert-True -Condition ($loopReads.Count -ge 1) -Because '夹具前提:循环里其余 infra 清单仍按 $path 读文件'
    foreach ($read in $loopReads) {
        $guarded = $false
        for ($node = $read.Parent; $null -ne $node -and -not [object]::ReferenceEquals($node, $applyInfra); $node = $node.Parent) {
            if ($node -isnot [System.Management.Automation.Language.IfStatementAst] -or $null -eq $node.ElseClause) { continue }
            $condition = $node.Clauses[0].Item1.Extent.Text
            $inElse = $read.Extent.StartOffset -ge $node.ElseClause.Extent.StartOffset -and $read.Extent.EndOffset -le $node.ElseClause.Extent.EndOffset
            if ($inElse -and $condition -match '^\$manifest -eq ''redis\.yaml''$') { $guarded = $true; break }
        }
        Assert-True -Condition $guarded -Because "循环里的 $($read.Extent.Text) 必须只在「不是 redis.yaml」的 else 分支里执行,否则 redis.yaml 会被重读"
    }
    $digestFromRendered = @($commands | Where-Object { $_.GetCommandName() -eq 'Get-RedisPodTemplateDigest' -and $_.Extent.Text -match '-ManifestContent\s+\$redisManifestRendered\b' })
    Assert-Equal -Expected 1 -Actual $digestFromRendered.Count -Because '重启闸的摘要必须对同一份 $redisManifestRendered 计算'
    $maxFromRendered = @($commands | Where-Object { $_.GetCommandName() -eq 'Get-RedisMaxClientsFromManifest' -and $_.Extent.Text -match '-ManifestContent\s+\$redisManifestRendered\b' })
    Assert-True -Condition ($maxFromRendered.Count -ge 1) -Because '-WaitReady 部署后核对的期望 MAXCLIENTS 必须取自同一份内容,不重新读盘'
}

# 包装入口透传 -ConfirmRedisCoreRestart:照上面 Invoke-GateRouterModePassthrough 的做法,只从 AST 取出透传函数,
# 把 $ScriptDir 指到临时目录里的假下游脚本 —— 不起 kubectl、不 build 镜像,只看下游收没收到这个开关。
function Invoke-ConfirmRedisCoreRestartPassthrough {
    param(
        [Parameter(Mandatory = $true)][string]$SourceScript,
        [Parameter(Mandatory = $true)][string]$WrapperFunction,
        [Parameter(Mandatory = $true)][hashtable]$WrapperArgs,
        [Parameter(Mandatory = $true)][bool]$Confirm
    )
    $fakeDir = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-redis-restart-passthrough-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $fakeDir | Out-Null
    try {
        # 简单脚本(无 CmdletBinding / [Parameter]):包装函数 splat 过来的其余具名参数落进 $args,只把开关收没收到打出来。
        $fakeBody = 'param([switch]$ConfirmRedisCoreRestart) "ConfirmRedisCoreRestart=$($ConfirmRedisCoreRestart.IsPresent)"'
        foreach ($downstream in @('k8s_deploy.ps1', 'k8s_image.ps1')) {
            Set-Content -LiteralPath (Join-Path $fakeDir $downstream) -Value $fakeBody -Encoding utf8
        }
        # 被测函数按动态作用域读 $ScriptDir / $ConfirmRedisCoreRestart 等脚本级参数,这里放进本函数作用域;其余参数未定义即 $null。
        $ScriptDir = $fakeDir
        $ConfirmRedisCoreRestart = $Confirm
        function Get-ImageRef { return 'registry.invalid/test/mmorpg-node:0123456789ab' }
        . ([scriptblock]::Create((Get-ToolScriptFunctionText -ScriptName $SourceScript -FunctionName $WrapperFunction)))
        return (& $WrapperFunction @WrapperArgs | Out-String)
    }
    finally {
        Remove-Item -LiteralPath $fakeDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Test-Case 'dev_tools / k8s_image 的 -ConfirmRedisCoreRestart:不给不透传,给了才透传(经包装入口的 infra-up / release-all 也能确认重启 redis-0)' {
    $wrappers = @(
        @{ Source = 'dev_tools.ps1'; Function = 'Invoke-K8sDeploy'; Args = @{ K8sCommand = 'infra-up' } },
        @{ Source = 'dev_tools.ps1'; Function = 'Invoke-K8sImage'; Args = @{ ImageCommand = 'release-all' } },
        @{ Source = 'k8s_image.ps1'; Function = 'Invoke-K8sDeploy'; Args = @{ DeployCommand = 'all-up' } }
    )
    foreach ($w in $wrappers) {
        $label = "$($w.Source) $($w.Function)"
        $absent = Invoke-ConfirmRedisCoreRestartPassthrough -SourceScript $w.Source -WrapperFunction $w.Function -WrapperArgs $w.Args -Confirm $false
        Assert-Match -Text $absent -Pattern 'ConfirmRedisCoreRestart=False' -Because "$label 没给开关时不得替运维确认重启"
        $present = Invoke-ConfirmRedisCoreRestartPassthrough -SourceScript $w.Source -WrapperFunction $w.Function -WrapperArgs $w.Args -Confirm $true
        Assert-Match -Text $present -Pattern 'ConfirmRedisCoreRestart=True' -Because "$label 必须把开关透传下去,否则从文档入口无法确认重启,模板一变 infra-up 就只能被拒"
    }
}

# ─────────────────────────────────────────────────────────────────
# 核心单实例只在 dev 部署(缺口第 34 条第 6b-2 批;docs/design/redis-cluster-all-domains-20261110.md §10.8)
# ─────────────────────────────────────────────────────────────────
# 核心 redis.yaml 只在控制端点是它时部署(Test-CoreRedisDeployed:dev 没开控制集群);staging / prod 两个域都在 Redis Cluster 上,不部署核心,
# 也不要求 MMORPG_REDIS_PASSWORD。高可用形态 redis-ha.yaml 与 -RedisReplicas 同批退役(它只给 staging / prod 用)。重启闸仍守 dev 的核心。

Test-Case '重启闸 orphan-pods:没有 sts 与旧 Deployment 但孤儿 redis Pod 仍在服务时拒绝、点名 Pod 与 -ConfirmRedisCoreRestart;给了开关只告警放行' {
    $InfraNamespace = 'contract-redis-gate-orphan'
    $stubLive = [pscustomobject]@{ Exists = $false; Digest = ''; Json = ''; LegacyDeployment = $false; OrphanPods = @(0) }
    function Get-LiveRedisCoreTemplateDigest {
        param([string]$Namespace)
        return $stubLive
    }
    function Invoke-RedisStatefulSetServerDryRun { throw '线上没有 sts/redis 时没有可比的对象,不该预演' }
    $DryRun = $false
    $ConfirmRedisCoreRestart = $false
    $message = ''
    try { Assert-RedisCoreRestartConfirmed -DesiredDigest 'abcdef0123456789' -StatefulSetYaml 'kind: StatefulSet' } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern 'Pod redis-0 仍在服务' -Because '拒绝文本要点名孤儿 Pod'
    Assert-Match -Text $message -Pattern '-ConfirmRedisCoreRestart' -Because '拒绝文本必须点名确认开关'
    Assert-Match -Text $message -Pattern '本次未做任何写操作' -Because '闸在 Apply-Infra 的任何写操作之前'
    $ConfirmRedisCoreRestart = $true
    $warning = (Assert-RedisCoreRestartConfirmed -DesiredDigest 'abcdef0123456789' -StatefulSetYaml 'kind: StatefulSet' 3>&1 | Out-String)
    Assert-Match -Text $warning -Pattern '\[RedisCoreRestart\]Confirmed:[^\n]*orphan pods redis-0' -Because '给了开关放行,告警写明收养孤儿 Pod'
}

Test-Case 'Apply-Infra 的核心 Redis(AST):部不部署只由 Test-CoreRedisDeployed 定;重启闸、redis.yaml 的 apply、就绪等待与 maxclients 核对都只在部署时做;重启闸先于第一个写操作' {
    $applyInfra = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Apply-Infra' }, $true)
    $body = $applyInfra.Body.Extent.Text
    Assert-Match -Text $body -Pattern '\$coreRedisDeployed\s*=\s*Test-CoreRedisDeployed\b' -Because '部不部署核心只有一个判据'
    $commands = @($applyInfra.Body.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] }, $true))
    $ifOf = {
        param($Node)
        for ($n = $Node.Parent; $null -ne $n; $n = $n.Parent) {
            if ($n -is [System.Management.Automation.Language.IfStatementAst]) { return $n.Clauses[0].Item1.Extent.Text }
        }
        return ''
    }
    foreach ($name in @('Assert-RedisCoreRestartConfirmed', 'Test-RedisLiveMaxClients')) {
        $found = @($commands | Where-Object { $_.GetCommandName() -eq $name })
        Assert-Equal -Expected 1 -Actual $found.Count -Because "Apply-Infra 里 $name 恰好一处"
        Assert-Match -Text (& $ifOf $found[0]) -Pattern '^\$coreRedisDeployed$' -Because "$name 只在部署核心时做"
    }
    $statefulSetWait = @($commands | Where-Object { $_.GetCommandName() -eq 'Wait-ForStatefulSetReady' -and $_.Extent.Text -match '-StatefulSetName "redis"' })
    Assert-Equal -Expected 1 -Actual $statefulSetWait.Count -Because '等 sts/redis 就绪恰好一处'
    Assert-Match -Text (& $ifOf $statefulSetWait[0]) -Pattern '^\$coreRedisDeployed$' -Because '不部署核心就不等它'
    Assert-Match -Text $body -Pattern 'if \(\$coreRedisDeployed\) \{ \$infraManifests \+= "redis\.yaml" \}' -Because 'redis.yaml 只在部署核心时进 infra 清单列表'
    $restartGate = @($commands | Where-Object { $_.GetCommandName() -eq 'Assert-RedisCoreRestartConfirmed' })[0]
    $ensureNs = @($commands | Where-Object { $_.GetCommandName() -eq 'Ensure-Namespace' } | Sort-Object { $_.Extent.StartOffset })[0]
    Assert-True -Condition ($restartGate.Extent.StartOffset -lt $ensureNs.Extent.StartOffset) -Because '重启闸先于第一个写操作(Ensure-Namespace)'
    Assert-Match -Text $restartGate.Extent.Text -Pattern '-StatefulSetYaml \$redisStatefulSetForGate\b' -Because '预演提交的 sts 是专门取出的那一份'
    $gateDoc = @($applyInfra.Body.FindAll({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$redisStatefulSetForGate' }, $true))
    Assert-Equal -Expected 1 -Actual $gateDoc.Count -Because '预演用的 sts 只取一次'
    Assert-Match -Text $gateDoc[0].Right.Extent.Text -Pattern '^Get-RedisStatefulSetDocument -ManifestContent \$redisManifestRendered\.Replace\(\$script:RedisPodTemplateDigestPlaceholder, \$redisPodTemplateDigest\)$' -Because '预演的是循环里真正 apply 的同一份内容(同一次读盘,摘要占位已换成同一个值)'
    Assert-Equal -Expected 0 -Actual @($commands | Where-Object { $_.Extent.Text -match '--cascade=orphan' }).Count -Because '不再有 1 → 3 切换,Apply-Infra 不 orphan 删除 sts/redis'
    $sync = @($commands | Where-Object { $_.GetCommandName() -eq 'Sync-RedisAuthSecret' })
    Assert-Equal -Expected 2 -Actual $sync.Count -Because 'Secret redis-auth 两处同步:部署核心时在 redis.yaml 那一支(先于 apply),不部署时在循环之前(删掉残留)'
}

$coreProdInfraRun = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-ReleaseProfile', 'prod', '-BattleReplicas', '0')) -Env $ProdEnv
$coreProdNoPasswordEnv = @{} + $ProdEnv
$coreProdNoPasswordEnv.Remove('MMORPG_REDIS_PASSWORD')
$coreProdNoPasswordRun = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-ReleaseProfile', 'prod', '-BattleReplicas', '0')) -Env $coreProdNoPasswordEnv

Test-Case 'staging / prod 不部署核心单实例:infra-up DryRun 不 apply redis.yaml、不过重启闸、删掉残留的 Secret redis-auth,不要求 MMORPG_REDIS_PASSWORD;dev 缺省照常部署' {
    foreach ($case in @(@{ Label = 'prod(给了 MMORPG_REDIS_PASSWORD)'; Run = $coreProdInfraRun }, @{ Label = 'prod(没给 MMORPG_REDIS_PASSWORD)'; Run = $coreProdNoPasswordRun })) {
        Assert-Equal -Expected 0 -Actual $case.Run.ExitCode -Because "$($case.Label):infra-up DryRun 必须成功(prod 不读核心口令)。输出: $($case.Run.Output)"
        $out = [string]$case.Run.Output
        Assert-Match -Text $out -Pattern 'Redis core: not deployed \(the control and player domains are on their Redis Clusters\)' -Because "$($case.Label):入口一行说明不部署核心"
        $coreDocs = @(foreach ($block in (Get-ManifestBlocks -Output $out)) {
                foreach ($doc in (($block -replace "`r`n", "`n") -split '(?m)^---[ \t]*$')) {
                    if ($doc -cmatch '(?m)^kind:[ \t]*StatefulSet[ \t]*$' -and $doc -cmatch '(?m)^  name:[ \t]*redis[ \t]*$') { $doc }
                }
            })
        Assert-Equal -Expected 0 -Actual $coreDocs.Count -Because "$($case.Label):不渲染 sts/redis"
        Assert-NotMatch -Text $out -Pattern 'Redis restart gate:' -Because "$($case.Label):不部署核心就不过重启闸"
        Assert-Match -Text $out -Pattern '\[dry-run\] kubectl (?:\S+ )*delete secret redis-auth -n contract-battle-infra --ignore-not-found' -Because "$($case.Label):口令是空串,删掉残留的 Secret redis-auth"
        Assert-NotMatch -Text $out -Pattern '# Secret redis-auth \(key password' -Because "$($case.Label):不建 Secret redis-auth"
        Assert-True -Condition (-not $out.Contains([string]$ProdEnv.MMORPG_REDIS_PASSWORD)) -Because "$($case.Label):输出里不得出现口令明文"
    }
    Assert-Match -Text $battleInfraRun.Output -Pattern 'Redis core: deployed \(manifests/infra/redis\.yaml, single instance' -Because 'dev 缺省没开控制集群,部署核心'
    $null = Select-RedisStatefulSetDocument -Output $battleInfraRun.Output
    Assert-Match -Text $battleInfraRun.Output -Pattern 'Redis restart gate: skipped in DryRun' -Because 'dev 部署核心时照常过重启闸(DryRun 只打一行)'
}

Test-Case '核心高可用形态退役:-RedisReplicas 在三个入口脚本里都没有,给了就在参数绑定处失败;redis-ha.yaml 与拓扑 / 代理函数都删了' {
    foreach ($scriptName in @('k8s_deploy.ps1', 'k8s_image.ps1', 'dev_tools.ps1')) {
        $ast = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path (Get-ToolsScriptsDir) $scriptName), [ref]$null, [ref]$null)
        $params = @($ast.ParamBlock.Parameters | ForEach-Object { $_.Name.VariablePath.UserPath })
        Assert-True -Condition ($params -notcontains 'RedisReplicas') -Because "$scriptName 的参数块不该再有 -RedisReplicas"
        $reads = @($ast.FindAll({ param($a) $a -is [System.Management.Automation.Language.VariableExpressionAst] -and $a.VariablePath.UnqualifiedPath -eq 'RedisReplicas' }, $true))
        Assert-Equal -Expected 0 -Actual $reads.Count -Because "$scriptName 不再读、不再透传 -RedisReplicas"
    }
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-RedisReplicas', '3')) -Env $BattleTestEnv
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "已删的参数不能被静默接受。输出: $($run.Output)"
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '参数绑定失败先于任何写操作'
    Assert-True -Condition (-not (Test-Path -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/infra/redis-ha.yaml'))) -Because 'redis-ha.yaml 已删'
    $functionNames = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $true) | ForEach-Object { $_.Name })
    foreach ($retired in @('Get-RedisTopologyFor', 'Get-RedisTopology', 'Get-OwnerEpochMintWaitAOFNumReplicas', 'Get-RedisReplicasFromOrphanOrdinals', 'Get-LiveRedisReplicas',
            'Get-RedisTopologyChangeVerdict', 'Assert-RedisTopologyChangeIsSafe', 'Get-RedisZoneTopologyDecision', 'Resolve-RedisTopologyFromLive',
            'Assert-RedisPasswordSentinelSafe', 'Get-RedisHaLimits', 'Get-RedisHaScriptsDigest', 'Format-RedisLiveShape', 'Get-RedisLiveShapeManualFix')) {
        Assert-True -Condition ($functionNames -notcontains $retired) -Because "$retired 随高可用形态退役"
    }
    Assert-NotMatch -Text $deadlineDeployAst.Extent.Text -Pattern 'Redis proxy ledger|OverProxyWarnRatio|redis-proxy' -Because '总账不再有代理那一行'
}

# ─────────────────────────────────────────────────────────────────
# 帮会 guild 上 K8s(K8s 上线批 BK8s = docs/design/guild-phase2/90-consistency.md G-05,2026-10-16)
# ─────────────────────────────────────────────────────────────────
# guild 是全局池(infra namespace 一份),ConfigMap 按 go/guild/etc/guild.yaml 生成,AssetOp / Activity 两大块原样搬运。
# 带全局 Go 服务的 infra-up DryRun 单独起一次(本文件其余 infra-up 都带 -SkipGoSvc)。
# 全局服务要求耐久 Kafka 提交：显式虚构 3 broker 拓扑，正式脚本据此生成 RF=3、minISR=2。
$guildInfraArgs = @($BattleInfraArgs | Where-Object { $_ -notin @('-SkipGoSvc', '-WaitReady') }) + @('-GoSvcRegistry', 'registry.invalid/test', '-KafkaBrokers', '3')
$guildInfraRun = Invoke-DeployDryRun -Arguments $guildInfraArgs -Env $BattleTestEnv

Test-Case '全局服务负向:单 broker 不能声明耐久提交,dev DryRun 同样拒绝' {
    $singleBrokerArgs = @($guildInfraArgs)
    $brokerArgument = [Array]::IndexOf($singleBrokerArgs, '-KafkaBrokers')
    Assert-True -Condition ($brokerArgument -ge 0) -Because '正向夹具必须显式指定 Kafka 拓扑，负例只改该项'
    $singleBrokerArgs[$brokerArgument + 1] = '1'
    $singleBrokerRun = Invoke-DeployDryRun -Arguments $singleBrokerArgs -Env $BattleTestEnv
    Assert-True -Condition ($singleBrokerRun.ExitCode -ne 0) -Because '启用全局服务时单 broker 必须拒绝'
    Assert-Match -Text $singleBrokerRun.Output -Pattern 'Kafka至少3副本、min.insync.replicas至少2' -Because '拒绝原因必须是全局服务的耐久拓扑要求，不能靠无关失败变绿'
}

$guildYamlText = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/guild/etc/guild.yaml')) -replace "`r`n", "`n"

# 文本里某个顶层键的整块(键行 + 其后所有缩进行,去掉块尾空行)。找不到即 throw。
function Get-TopLevelYamlBlockText {
    param([Parameter(Mandatory = $true)][string]$Text, [Parameter(Mandatory = $true)][string]$Key)
    $lines = ($Text -replace "`r`n", "`n") -split "`n"
    $start = -1
    for ($i = 0; $i -lt $lines.Count; $i++) { if ($lines[$i] -match ('^' + [regex]::Escape($Key) + '\s*:')) { $start = $i; break } }
    if ($start -lt 0) { throw "找不到顶层块 ${Key}:" }
    $out = New-Object System.Collections.Generic.List[string]
    $out.Add($lines[$start].TrimEnd())
    for ($i = $start + 1; $i -lt $lines.Count; $i++) {
        $line = $lines[$i]
        if ([string]::IsNullOrWhiteSpace($line)) { $out.Add(''); continue }
        if ($line -notmatch '^\s') { break }
        $out.Add($line.TrimEnd())
    }
    while ($out.Count -gt 0 -and [string]::IsNullOrWhiteSpace($out[$out.Count - 1])) { $out.RemoveAt($out.Count - 1) }
    return ($out -join "`n")
}

Test-Case '每个常驻 Go 服务的清单都注入 POD_IP' {
    # 背景(docs/design/infra-reconnect-overview.md R25):集群里 ListenOn 是 0.0.0.0,服务写进 etcd 的对外地址取自 POD_IP。
    # 2026-12-24 查出 scene-manager 与 player-locator 漏了,登记的是 0.0.0.0,别的 Pod 拨到的是自己,而且没有任何报错。
    # 逐份看文件、不逐个服务点名:以后新加的服务漏了,这里也会红。
    $manifests = @(Get-ChildItem -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc') -Filter '*.yaml' |
        Where-Object { [IO.File]::ReadAllText($_.FullName) -cmatch 'name: grpc\b' })
    Assert-True -Condition ($manifests.Count -ge 16) -Because "常驻 Go 服务有 16 个,只认出 $($manifests.Count) 份清单,是识别方法失效了"
    $missing = @($manifests | Where-Object {
        [IO.File]::ReadAllText($_.FullName) -cnotmatch 'name: POD_IP\s+valueFrom:\s+fieldRef:\s+(?:fieldPath: status\.podIP|\{fieldPath: status\.podIP\})'
    } | ForEach-Object { $_.Name })
    Assert-Equal -Expected '' -Actual ($missing -join ',') -Because '这些服务会把别人拨不通的地址写进 etcd'
}

Test-Case 'guild 部署形态:全局池 2 副本滚动 + PDB + 反亲和 + POD_IP;资产密钥默认不注入;迁移 Job 先于 Deployment' {
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    $block = @(Get-ManifestBlocks -Output $guildInfraRun.Output | Where-Object {
        $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch '(?m)^  name: guild\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $block) -Because 'infra-up 产物里应当有 guild 的 StatefulSet'
    Assert-Match -Text $block -Pattern '(?m)^  replicas: 2\s*$' -Because '单副本 = 全服帮会功能是单点'
    Assert-Match -Text $block -Pattern '(?m)^  serviceName: guild\s*$' -Because 'StatefulSet 要 serviceName,用同名 Service'
    Assert-Match -Text $block -Pattern '(?m)^  podManagementPolicy: Parallel\s*$' -Because '起副本不按序号排队,一个副本卡住不挡别的'
    Assert-Match -Text $block -Pattern 'updateStrategy:\s+(?:type: RollingUpdate|\{type: RollingUpdate\})' -Because '模板变了自动滚动,一次换一个副本,块式与内联映射同一策略'
    Assert-NotMatch -Text $block -Pattern $WriterMaxSurgeKeyPattern -Because 'StatefulSet 没有 maxSurge;写了说明还按 Deployment 理解'
    Assert-Match -Text $block -Pattern 'podAntiAffinity' -Because '两个副本不该落在同一个节点上'
    Assert-Match -Text $block -Pattern '(?s)kind: PodDisruptionBudget.*?name: guild-pdb.*?minAvailable: 1' -Because 'PDB 必须写在主 manifest 里'
    Assert-Match -Text $block -Pattern 'name: POD_IP\s+valueFrom:\s+fieldRef:\s+(?:fieldPath: status\.podIP|\{fieldPath: status\.podIP\})' -Because 'ListenOn 是 0.0.0.0,注册进 etcd 的必须是 Pod IP(go/guild/guild.go nodeAdvertiseHost)'
    Assert-NotMatch -Text $block -Pattern '(?m)^\s*- name: MMORPG_ASSET_OP_SECRET_GUILD' -Because '资产密钥只在 -AssetOps on 时由脚本注入(Add-GoSvcSecretEnv),manifest 不手写,默认关着不引用 Secret'
    Assert-Match -Text $block -Pattern '(?:containerPort: 9220\s+name: metrics|\{name: metrics,\s*containerPort: 9220\})' -Because 'metrics 端口与 ConfigMap 的 Prometheus.Port 一致'
    $jobIndex = $guildInfraRun.Output.IndexOf('name: guild-migrate')
    $deployIndex = $guildInfraRun.Output.IndexOf('name: guild-pdb')
    Assert-True -Condition ($jobIndex -ge 0 -and $deployIndex -gt $jobIndex) -Because '建表 Job 必须先于 StatefulSet apply'
    $job = Select-ManifestByName -Output $guildInfraRun.Output -Name 'guild-migrate'
    Assert-Match -Text $job -Pattern 'args: \["-f", "/app/etc/guild\.yaml", "-migrate"\]' -Because 'Job 必须用与服务同一份配置跑 -migrate'
    Assert-Match -Text $job -Pattern '- name: svc-config\s+secret:\s+(?:secretName: fixture-schema-config\b|\{secretName: fixture-schema-config(?:, optional: false)?\})' -Because '迁移Job使用本次正规schema配置Secret，与常驻NORMAL配置分离'
    Assert-Match -Text $job -Pattern 'name: MMORPG_GUILD_SQL_DSN\s+valueFrom:\s+secretKeyRef: \{name: fixture-schema-permission, key: dsn, optional: false\}' -Because '迁移DSN和schema主体必须来自同一个受审权限Secret'
    Assert-Match -Text $job -Pattern 'name: MMORPG_SQL_SCHEMA_PRINCIPAL\s+valueFrom: \{secretKeyRef: \{name: fixture-schema-permission, key: principal, optional: false\}\}' -Because '迁移身份不能借常驻NORMAL账号'
    Assert-NotMatch -Text $job -Pattern '(?-i)__[A-Z][A-Z0-9_]*__|PLACEHOLDER_' -Because '占位必须全部替换'
}

Test-Case 'guild ConfigMap 镜像 go/guild/etc/guild.yaml;AssetOp / Activity 整块原样(只 AssetOp.Enabled 改成 false);不写 go-zero Etcd 段' {
    $cm = Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-guild-config'
    Assert-True -Condition ($null -ne $cm) -Because 'infra-up 产物里应当有 go-svc-guild-config'
    $embedded = Get-ConfigMapEmbeddedText -Block $cm -FileName 'guild.yaml'
    $flat = ConvertTo-UnprefixedScalars -Scalars (ConvertTo-FlatManifest -Block $cm).Scalars -Prefix 'data.guild.yaml.'
    foreach ($key in @('Name', 'Timeout', 'ApplicationQuotaPerMinute', 'ControlRedis.PoolSizePerNode', 'MySQL.MaxOpenConn', 'MySQL.MaxIdleConn', 'Node.LeaseTTL',
            'Cache.DefaultTTL', 'Cache.MaxMembers', 'DataServiceRpc.Timeout', 'MatchRpc.Timeout', 'FriendRpc.Timeout', 'FriendRpc.NonBlock', 'IdSegment.Step', 'IdSegment.MinStep', 'IdSegment.MaxStep')) {
        Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/guild/etc/guild.yaml' -KeyPath $key) -Actual ([string]$flat[$key]).Trim('"') -Because "ConfigMap 的 $key 必须等于服务 yaml(单一真相)"
    }
    $expectedAssetOp = (Get-TopLevelYamlBlockText -Text $guildYamlText -Key 'AssetOp') -replace '(?m)^  Enabled:.*$', '  Enabled: false'
    Assert-Equal -Expected $expectedAssetOp -Actual (Get-TopLevelYamlBlockText -Text $embedded -Key 'AssetOp') -Because 'AssetOp 整块原样搬运,只改第一层 Enabled(资产通道打开要先过 08 §8.3 的六条门禁)'
    Assert-Equal -Expected (Get-TopLevelYamlBlockText -Text $guildYamlText -Key 'Activity') -Actual (Get-TopLevelYamlBlockText -Text $embedded -Key 'Activity') -Because 'Activity 整块原样搬运'
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/match/etc/match_service.yaml' -KeyPath 'ResultTopicPartitions') -Actual (Get-EtcValue -RelativePath 'go/guild/etc/guild.yaml' -KeyPath 'Activity.TrialResult.Partitions') -Because '历练结果分区数必须等于 match 的结果 topic 分区数,否则结算漏读分区'
    Assert-Equal -Expected '[friend.contract-battle-infra:50400]' -Actual ([string]$flat['FriendRpc.Endpoints']) -Because '发追杀令前要查好友关系:friend 不写 Etcd.Key(D-13),直连 infra 的 Service;不能把本机 127.0.0.1 搬上集群'
    Assert-NotMatch -Text $embedded -Pattern '(?m)^Etcd\s*:' -Because 'guild 刻意不写 go-zero 的 Etcd 段(D-13),写了会被当成按 zone 切片的发现键'
    # 控制域(缺口第 34 条第 6b 批):dev 没开控制集群,ControlRedis 指向核心 redis.<infra>,与 scene 发布唤醒的是同一套 Redis。
    Assert-Equal -Expected 'redis.contract-battle-infra:6379' -Actual ([string]$flat['ControlRedis.Addrs[0]']).Trim('"') -Because 'ControlRedis 取控制端点(Get-ControlRedisEndpoint)'
    Assert-True -Condition (-not $flat.Contains('ControlRedis.Addrs[1]') -and -not $flat.Contains('ControlRedis.Cluster')) -Because '核心是单实例:一个地址、不写 Cluster'
    Assert-Equal -Expected '' -Actual ([string]$flat['ControlRedis.Password']).Trim('"') -Because '口令由 SharedRedisPasswordEnv 指名的变量填,ConfigMap 只写空串'
    foreach ($retired in @('RedisClient', 'PlayerLocatorRedis')) {
        Assert-NotMatch -Text $embedded -Pattern "(?m)^$retired\s*:" -Because "guild 的控制域句柄只剩 ControlRedis(第 5 批),$retired 不再渲染"
    }
    Assert-NotMatch -Text $embedded -Pattern '(?m)^MergeMarkerRedis\s*:' -Because 'go/guild 已删合服标记段,ConfigMap 不该再写'
    Assert-Match -Text $embedded -Pattern '(?m)^  DataSource: ""\s*$' -Because '公开ConfigMap不携带常驻DSN，实例使用正规NORMAL启动配置'
    Assert-Match -Text $embedded -Pattern '(?m)^  DataSourceEnv: MMORPG_GUILD_SQL_DSN\s*$' -Because '本库DSN只从实例选中的独立授权环境读取'
    # 配置注释会解释为何禁用此参数;约束只作用于实际连接串。
    Assert-NotMatch -Text (Get-FlatValue -Flat (ConvertTo-FlatManifest -Block $cm) -KeyPath 'data.guild.yaml.MySQL.DataSource') -Pattern 'clientFoundRows' -Because 'guild config.Validate 拒绝 DSN 中的 clientFoundRows'
    Assert-Match -Text $embedded -Pattern '(?m)^Prometheus:\s*\n\s+Host: 0\.0\.0\.0\s*\n\s+Port: 9220\s*$' -Because 'metrics 绑 0.0.0.0、端口与清单一致'
    Assert-Equal -Expected '9220' -Actual (Get-EtcValue -RelativePath 'go/guild/etc/guild.yaml' -KeyPath 'Prometheus.Port') -Because '服务 yaml 的 Prometheus.Port 与清单的 9220 一致'
    Assert-NotMatch -Text $embedded -Pattern '(?m)^(ClusterId|SnowflakeCacheDir)\s*:' -Because 'guild_id 与 op_id 只由号段发,guild 不再申领 snowflake 槽位,ConfigMap 不写集群号与槽位缓存目录'
    $schemaDev = Get-EtcValue -RelativePath 'go/guild/etc/guild.yaml' -KeyPath 'Schema.AutoMigrate'
    Assert-Equal -Expected $schemaDev -Actual ([string]$flat['Schema.AutoMigrate']) -Because 'dev 档镜像服务 yaml 的建表策略'
}

Test-Case 'data-service ConfigMap 只写 config.go 认的键:Regions / DevRedis / PlayerLockTTLSec / GuildInternalRpc / PlayerStorePath 都不再写;MethodTimeouts 和服务 yaml 一致' {
    $cm = Select-ManifestByName -Output $devOut -Name 'go-svc-data-service-config'
    $embedded = Get-ConfigMapEmbeddedText -Block $cm -FileName 'data_service.yaml'
    foreach ($key in @('Regions', 'DevRedis', 'PlayerLockTTLSec', 'GuildInternalRpc', 'GuildClockSkewMarginMs', 'GuildCheckBudgetSeconds', 'PlayerStorePath', 'LoginAdminRpc')) {
        Assert-NotMatch -Text $embedded -Pattern ('(?m)^' + [regex]::Escape($key) + '\s*:') -Because "$key 已从 go/data_service 的配置里删掉"
    }
    # GM 回收的方法级超时在模板里手写了一份。和服务 yaml 分家的话,集群退回默认 2 秒,冻结一批就超时。
    $methodTimeoutsOf = { param([string]$Text) return (@(Get-ZrpcMethodTimeouts -Text $Text | ForEach-Object { "$($_.FullMethod)=$($_.Timeout)" }) -join ',') }
    $expectedTimeouts = & $methodTimeoutsOf (Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'go/data_service/etc/data_service.yaml') -Raw)
    Assert-Match -Text $expectedTimeouts -Pattern 'BatchRecallItems=' -Because '服务 yaml 要给冻结计划放宽预算'
    Assert-Equal -Expected $expectedTimeouts -Actual (& $methodTimeoutsOf $embedded) -Because 'ConfigMap 的 MethodTimeouts 要和服务 yaml 一样'
}

Test-Case 'scene-manager 的 go-zero 发现键按 zone 加后缀:服务端 Etcd.Key 与 login / player-locator 的 SceneManagerRpc.Etcd.Key 都是 scenemanagerservice.rpc.z<zone>' {
    # docs/design/control-plane-zone-scoping-20261105.md §3.6:客户端只连本 zone 的 scene-manager。两边差一个字,本 zone 的 login 就发现不到服务端。
    foreach ($case in @(
            @{ ConfigMap = 'go-svc-scene-manager-config'; KeyPath = 'data.scene_manager_service.yaml.Etcd.Key' }
            @{ ConfigMap = 'go-svc-login-config'; KeyPath = 'data.login.yaml.SceneManagerRpc.Etcd.Key' }
            @{ ConfigMap = 'go-svc-player-locator-config'; KeyPath = 'data.player_locator.yaml.SceneManagerRpc.Etcd.Key' }
        )) {
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name $case.ConfigMap)
        Assert-Equal -Expected 'scenemanagerservice.rpc.z101' -Actual (Get-FlatValue -Flat $flat -KeyPath $case.KeyPath) -Because "$($case.ConfigMap) 的 $($case.KeyPath)(基线 DryRun 是 zone 101)"
    }
}

Test-Case 'go_svc_image.ps1 与 k8s_deploy.ps1 的 guild 镜像名一致(否则发布的镜像与部署拉的镜像对不上)' {
    $imageScript = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'go_svc_image.ps1'))
    $deployScript = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1'))
    $imageName = [regex]::Match($imageScript, '(?m)^\s*guild\s*=\s*@\{[^}]*ImageName\s*=\s*"(?<n>[^"]+)"')
    $deployName = [regex]::Match($deployScript, '(?m)^\s*guild\s*=\s*@\{[^}]*ImageName\s*=\s*"(?<n>[^"]+)"')
    Assert-True -Condition ($imageName.Success -and $deployName.Success) -Because '两个脚本的服务表里都应当有 guild 条目'
    Assert-Equal -Expected $deployName.Groups['n'].Value -Actual $imageName.Groups['n'].Value -Because 'ImageName 必须一致'
}

# 群仙问道赛领奖(match 以 match 身份发个人邮件;docs/planning/season-team-tournament-v1.md 第七节,数据覆写审计 r2 第 4 轮)。
# 带附件的奖励只经邮件发:K8s 上 match 要带 MailRpc 与发件密钥(非 dev 档缺了拒启),mail 的 Producers 要认 match。
Test-Case 'match 发件接线:MailRpc 直连 infra 的 mail Service,发件密钥只写变量名、只经 Secret 注入,mail 的 Producers 认同名变量' {
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-match-config')
    Assert-Equal -Expected '[mail.contract-battle-infra:50900]' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.match_service.yaml.MailRpc.Endpoints') -Because 'mail 不写 Etcd.Key(D-13),直连 infra 的 Service;不能把本机 127.0.0.1 搬上集群'
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/match/etc/match_service.yaml' -KeyPath 'MailRpc.Timeout') -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.match_service.yaml.MailRpc.Timeout') -Because '超时镜像服务 yaml'
    $envName = Get-EtcValue -RelativePath 'go/match/etc/match_service.yaml' -KeyPath 'MailSecretEnv'
    Assert-Equal -Expected 'MAIL_PRODUCER_SECRET_MATCH' -Actual $envName -Because '与 go/mail/etc/mail.yaml 的 Producers.match 同名'
    Assert-Equal -Expected $envName -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.match_service.yaml.MailSecretEnv') -Because 'ConfigMap 只写变量名'
    $matchWorkload = @(Get-ManifestBlocks -Output $guildInfraRun.Output | Where-Object {
        $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch '(?m)^  name: match\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $matchWorkload) -Because 'infra-up 产物里应当有 match 的 StatefulSet'
    Assert-Match -Text $matchWorkload -Pattern "name: $envName\s+valueFrom:\s+secretKeyRef:\s+name: domain-service-secrets\s+key: mail-producer-match" -Because '发件密钥只经运维预置的 Secret 进容器,缺键时 Pod 起不来'
    $mailFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-mail-config')
    Assert-Equal -Expected $envName -Actual (Get-FlatValue -Flat $mailFlat -KeyPath 'data.mail.yaml.Producers.match') -Because 'mail 认 match 这个调用方,验签取同名变量'
}

# 江湖生死状一期:match 下战书前查拉黑与好友(friend)、全服系统播报(chat)、纯帮会对阵的帮派归属(guild)。
# 集群上没有这三个客户端时下战书一律被拒(friend 缺失按 fail-closed),2026-11-26 补。
Test-Case 'match 的江湖生死状接线:FriendRpc / ChatRpc / GuildRpc 直连 infra 的 Service,超时镜像服务 yaml' {
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-match-config')
    foreach ($client in @(@{ Key = 'FriendRpc'; Endpoint = '[friend.contract-battle-infra:50400]' }, @{ Key = 'ChatRpc'; Endpoint = '[chat.contract-battle-infra:50700]' }, @{ Key = 'GuildRpc'; Endpoint = '[guild.contract-battle-infra:50300]' })) {
        Assert-Equal -Expected $client.Endpoint -Actual (Get-FlatValue -Flat $flat -KeyPath "data.match_service.yaml.$($client.Key).Endpoints") -Because "$($client.Key) 不写 Etcd.Key(D-13),直连 infra 的 Service;不能把本机 127.0.0.1 搬上集群"
        Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/match/etc/match_service.yaml' -KeyPath "$($client.Key).Timeout") -Actual (Get-FlatValue -Flat $flat -KeyPath "data.match_service.yaml.$($client.Key).Timeout") -Because "$($client.Key) 的超时镜像服务 yaml"
        Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $flat -KeyPath "data.match_service.yaml.$($client.Key).NonBlock") -Because '依赖没起不挡 match 启动'
    }
}

# ─────────────────────────────────────────────────────────────────
# 邮件 mail 上 K8s(M1d,docs/design/mail-system.md §7.2 / §12.3,2026-10-16)
# ─────────────────────────────────────────────────────────────────
# mail 是全局池(infra namespace 一份),带 mail-migrate Job 与运维令牌 Secret 注入(照 player-inbox)。
# 复用上面带全局 Go 服务的 infra-up DryRun:$BattleTestEnv 不带 MMORPG_MAIL_ADMIN_TOKEN,但子进程会继承父进程环境,
# 跑测试的 shell 若恰好 export 了它,「停用」分支就不成立 —— 所以停用断言单独起一次、显式把变量置空。
Test-Case 'mail 现役部署:全局双副本、滚动冗余、PDB及跨节点偏好' {
    $manifest = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/mail.yaml') -Raw
    foreach ($pattern in @('replicas: 2','(?m)^kind: StatefulSet\s*$','(?m)^  serviceName: mail\s*$','(?m)^  podManagementPolicy: Parallel\s*$','updateStrategy:\s+type: RollingUpdate','podAntiAffinity:','minAvailable: 1','name: POD_IP','path: /healthz')) {
        Assert-Match -Text $manifest -Pattern $pattern -Because "现役邮件部署必须保留冗余及存活契约: $pattern"
    }
    Assert-NotMatch -Text $manifest -Pattern $WriterMaxSurgeKeyPattern -Because 'mail 是 SQL 写者 StatefulSet,没有 maxSurge;写了说明还按 Deployment 理解'
    Assert-NotMatch -Text $manifest -Pattern 'MMORPG_MAIL_ADMIN_TOKEN|PLACEHOLDER_MAIL_ADMIN_TOKEN_HASH' -Because '已由生产者分用途签名替代M1 token'
}

Test-Case 'mail 现役签名:各生产者与资产密钥只引用必需Secret' {
    $manifest = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/mail.yaml') -Raw
    foreach ($name in @('MAIL_PRODUCER_SECRET_ADMIN','MAIL_PRODUCER_SECRET_RANK','MAIL_PRODUCER_SECRET_GUILD','MAIL_PRODUCER_SECRET_BATTLE','MAIL_PRODUCER_SECRET_MATCH','MMORPG_ASSET_OP_SECRET_MAIL')) {
        Assert-Match -Text $manifest -Pattern ('name: '+$name+'\s+valueFrom:\s+secretKeyRef: \{name: domain-service-secrets, key: [^,]+, optional: false\}') -Because '缺密钥时容器拒绝启动，不能静默降级或把值写入ConfigMap'
    }
}

# 非 dev 档:上面三条都跑 dev($guildInfraArgs 不带 -ReleaseProfile),其余非 dev 的 infra-up 都带 -SkipGoSvc,mail 段一次都不执行。
# 这里单独起 staging 的带全局 Go 服务 infra-up,钉住三条只在非 dev 档成立的安全属性:
#   - 未设令牌**不挡** infra-up(先判空再调 Resolve-InjectedSecret;后者在非 dev 档对未设置的变量直接 throw —— §12.3 偏差 2 修掉的缺陷);
#   - ConfigMap 固定 Mode: pro、Schema.AutoMigrate: false(pro 才拒 ROBOT 发件方与附件,M-9;建表只走 mail-migrate Job,D-14);
#   - 令牌与其它密钥同值、或是占位串:在任何写操作之前拒绝。
$mailStagingArgs = $guildInfraArgs + @('-ReleaseProfile', 'staging', '-BattleReplicas', '0', '-FriendTiDBHost', 'tidb.invalid:4000')
$mailStagingEnv = @{} + $ProdEnv
$mailStagingEnv['MMORPG_BATTLE_TOKEN_SECRET'] = $BattleTestEnv['MMORPG_BATTLE_TOKEN_SECRET']

Test-Case '-DatabaseBackend 一个参数切全部服务的 ConfigMap;不传就是 tidb;非法值被参数校验拒绝(方案 §9)' {
    $mysqlInfra = Invoke-DeployDryRun -Arguments ($guildInfraArgs + @('-DatabaseBackend', 'mysql')) -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $mysqlInfra.ExitCode -Because 'mysql 档的 infra-up DryRun 要能生成'
    foreach ($check in @(
            @{ ConfigMap = 'go-svc-friend-config'; Key = 'data.friend.yaml.Backend' }
            @{ ConfigMap = 'go-svc-trade-config'; Key = 'data.trade.yaml.MySQL.Backend' }
            @{ ConfigMap = 'go-svc-player-inbox-config'; Key = 'data.player_inbox.yaml.MySQL.Backend' }
            @{ ConfigMap = 'go-svc-guild-config'; Key = 'data.guild.yaml.MySQL.Backend' }
            @{ ConfigMap = 'go-svc-mail-config'; Key = 'data.mail.yaml.Backend' }
            @{ ConfigMap = 'go-svc-rank-config'; Key = 'data.rank.yaml.Backend' }
            @{ ConfigMap = 'go-svc-chat-config'; Key = 'data.chat.yaml.Backend' }
        )) {
        Assert-Equal -Expected 'tidb' -Actual (Get-FlatValue -Flat (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $guildInfraRun.Output -Name $check.ConfigMap)) -KeyPath $check.Key) -Because "$($check.ConfigMap):不传参数就是 tidb"
        Assert-Equal -Expected 'mysql' -Actual (Get-FlatValue -Flat (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $mysqlInfra.Output -Name $check.ConfigMap)) -KeyPath $check.Key) -Because "$($check.ConfigMap):跟 -DatabaseBackend mysql 走"
    }
    $inboxHost = Get-FlatValue -Flat (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-player-inbox-config')) -KeyPath 'data.player_inbox.yaml.MySQL.Host'
    Assert-Equal -Expected 'tidb.invalid:4000' -Actual $inboxHost -Because 'player-inbox 和角色目录同事务,必须连全球权威同一个入口,不能写区域 MySQL'
    $mysqlZone = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-DatabaseBackend', 'mysql'))
    Assert-Equal -Expected 0 -Actual $mysqlZone.ExitCode -Because 'mysql 档的 zone-up DryRun 要能生成'
    foreach ($check in @(
            @{ ConfigMap = 'go-svc-db-config'; Key = 'data.db.yaml.ServerConfig.Database.Backend' }
            @{ ConfigMap = 'go-svc-data-service-config'; Key = 'data.data_service.yaml.SnapshotMySQL.Backend' }
        )) {
        Assert-Equal -Expected 'tidb' -Actual (Get-FlatValue -Flat (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name $check.ConfigMap)) -KeyPath $check.Key) -Because "$($check.ConfigMap):不传参数就是 tidb"
        Assert-Equal -Expected 'mysql' -Actual (Get-FlatValue -Flat (ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $mysqlZone.Output -Name $check.ConfigMap)) -KeyPath $check.Key) -Because "$($check.ConfigMap):跟 -DatabaseBackend mysql 走"
    }
    $invalid = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-DatabaseBackend', 'oracle'))
    Assert-True -Condition ($invalid.ExitCode -ne 0) -Because '档位只有 tidb 和 mysql'
}

Test-Case 'mail 非dev运行门禁:生产模式、后端档位和禁止自动迁移由部署统一覆写' {
    $scriptText = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'tools/scripts/k8s_deploy.ps1') -Raw
    Assert-Match -Text $scriptText -Pattern 'AutoMigrate:\.\*\$.*AutoMigrate: false' -Because '非dev不能由源码dev配置打开自动DDL'
    Assert-Match -Text $scriptText -Pattern '\^Backend:\.\*\$.*Backend: \$DatabaseBackend' -Because '后端档位由 -DatabaseBackend 统一决定'
}

Test-Case 'mail 迁移作业只读取结构迁移DSN，不加载producer或资产密钥' {
    $manifest = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/mail-migrate.yaml') -Raw
    Assert-Match -Text $manifest -Pattern 'name: MMORPG_MAIL_SQL_DSN\s+valueFrom:\s+secretKeyRef: \{name: PLACEHOLDER_SCHEMA_PERMISSION_SECRET, key: dsn, optional: false\}' -Because 'Job 的账号是 schema 主体,和注入的 principal 出自同一个 Secret'
    Assert-Match -Text $manifest -Pattern '"-migrate"' -Because '仅运行迁移入口'
    Assert-Match -Text $manifest -Pattern 'values: \[1, 4\]' -Because '不可重试迁移错误立即FailJob'
    Assert-NotMatch -Text $manifest -Pattern 'name: MAIL_PRODUCER|name: MMORPG_ASSET_OP' -Because '迁移不需要发件或资产权限'
}

Test-Case 'go_svc_image.ps1 与 k8s_deploy.ps1 的 mail 镜像名一致(否则发布的镜像与部署拉的镜像对不上)' {
    $imageScript = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'go_svc_image.ps1'))
    $deployScript = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1'))
    $imageName = [regex]::Match($imageScript, '(?m)^\s*mail\s*=\s*@\{[^}]*ImageName\s*=\s*"(?<n>[^"]+)"')
    $deployName = [regex]::Match($deployScript, '(?m)^\s*mail\s*=\s*@\{[^}]*ImageName\s*=\s*"(?<n>[^"]+)"')
    Assert-True -Condition ($imageName.Success -and $deployName.Success) -Because '两个脚本的服务表里都应当有 mail 条目'
    Assert-Equal -Expected 'mmorpg-mail' -Actual $deployName.Groups['n'].Value -Because 'k8s_deploy.ps1 的 mail 镜像名'
    Assert-Equal -Expected $deployName.Groups['n'].Value -Actual $imageName.Groups['n'].Value -Because 'ImageName 必须一致'
}

Test-Case 'mail-alerts.yaml:MailSweepStalled 阈值 = 3 × go/mail/etc/mail.yaml 的 Sweep.Interval;规则引用的 mail_* 指标都由 go/mail/internal/metrics 注册' {
    $repo = Get-RepoRoot
    $alerts = [IO.File]::ReadAllText((Join-Path $repo 'deploy/k8s/mail-alerts.yaml')) -replace "`r`n", "`n"
    $svcYaml = [IO.File]::ReadAllText((Join-Path $repo 'go/mail/etc/mail.yaml')) -replace "`r`n", "`n"
    $metricsGo = [IO.File]::ReadAllText((Join-Path $repo 'go/mail/internal/metrics/metrics.go'))

    # 阈值与 sweep 周期只靠注释联动:Interval 调大(比如 30m)告警会常亮,调小会变迟钝。ConfigMap 的 Sweep.Interval 镜像服务 yaml,所以以服务 yaml 为准。
    $interval = [regex]::Match((Get-TopLevelYamlBlockText -Text $svcYaml -Key 'Sweep'), '(?m)^\s+Interval:\s*(?<n>\d+)(?<u>[smh])\s*$')
    Assert-True -Condition $interval.Success -Because 'go/mail/etc/mail.yaml 的 Sweep.Interval 应当写成 <整数><s|m|h>(换了写法要同步本用例)'
    $intervalSeconds = [int]$interval.Groups['n'].Value * (@{ s = 1; m = 60; h = 3600 }[$interval.Groups['u'].Value])
    # 2026-11-11 起按副本判、不聚合(sweep 按 mail_id 分片,一个副本卡住时别的副本照常推进,max() 看不出来;
    # docs/design/assetop-redelivery-sharding-20261110.md §14.3)。
    $threshold = [regex]::Match($alerts, 'time\(\) - mail_sweep_last_run_unixtime > (?<t>\d+)')
    Assert-True -Condition $threshold.Success -Because 'MailSweepStalled 的表达式形状变了,要同步本用例'
    Assert-Equal -Expected (3 * $intervalSeconds) -Actual ([int]$threshold.Groups['t'].Value) -Because 'MailSweepStalled 阈值必须等于 3 × Sweep.Interval(秒)'

    # 指标名只靠人工核对:改名后告警永远不触发、也不报错。从 metrics.go 拼出全名(subsystem + "_" + Name),逐个核对规则里引用的 mail_* 名字。
    $subsystem = [regex]::Match($metricsGo, '(?m)^const subsystem = "(?<s>[a-z_]+)"')
    Assert-True -Condition $subsystem.Success -Because 'go/mail/internal/metrics/metrics.go 应当有 const subsystem = "..."(换了写法要同步本用例)'
    $registered = @([regex]::Matches($metricsGo, '(?m)^\s*Name:\s*"(?<n>[a-z0-9_]+)"') | ForEach-Object { $subsystem.Groups['s'].Value + '_' + $_.Groups['n'].Value })
    $referenced = @([regex]::Matches($alerts, '\bmail_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    # 列表截断计数器 mail_list_truncated_total 与告警 MailSystemListTruncated 在 2026-11-11 删掉(缺口清单第 35 条:ListMails 没有截断路径)。
    Assert-True -Condition ($referenced.Count -ge 2) -Because '夹具前提:告警文件至少引用 sweep 的活性 gauge 与无效行计数器'
    Assert-True -Condition (-not ($referenced -contains 'mail_list_truncated_total')) -Because '截断计数已删,告警文件不能再引用它'
    foreach ($name in $referenced) {
        Assert-True -Condition ($registered -contains $name) -Because "告警引用的指标 $name 必须由 go/mail/internal/metrics 注册(改名后告警会静默失效)"
    }
}

# ─────────────────────────────────────────────────────────────────
# 排行榜的写入走全球权威库,match-rating-snapshot topic 与它的开关都已退役
# ─────────────────────────────────────────────────────────────────
Test-Case 'match 不再发评分快照:ConfigMap 没有 RatingSnapshot* 键,Pod 模板没有 rating-snapshot-publish 注解,参数 -MatchRatingSnapshotPublish 已删' {
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    $cm = Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-match-config'
    Assert-True -Condition ($null -ne $cm) -Because 'infra-up 产物里应当有 go-svc-match-config'
    Assert-NotMatch -Text $cm -Pattern 'RatingSnapshot' -Because 'RatingSnapshot* 已从 go/match 的配置里删掉'
    $matchDeploy = @(Get-ManifestBlocks -Output $guildInfraRun.Output | Where-Object {
        $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch '(?m)^  name: match\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $matchDeploy) -Because 'infra-up 产物里应当有 match 的 Deployment'
    Assert-NotMatch -Text $matchDeploy -Pattern 'rating-snapshot-publish' -Because '开关没了,注解也不该留'
    Assert-NotMatch -Text $matchDeploy -Pattern 'PLACEHOLDER_' -Because '占位必须全部替换'
    Assert-NotMatch -Text $guildInfraRun.Output -Pattern 'MatchRatingSnapshotPublish' -Because '部署输出不再打这个开关'
    $paramNames = @($deadlineDeployAst.ParamBlock.Parameters | ForEach-Object { $_.Name.VariablePath.UserPath })
    Assert-True -Condition ($paramNames -notcontains 'MatchRatingSnapshotPublish') -Because '参数已删,传它要在参数绑定时报错'
}

Test-Case 'Redis 连接总账:match 私有键不落核心的前提 —— match ConfigMap 恒写 MatchRedis,种子是 redis-match-cluster 的每个 Pod,Cluster: true,池上限镜像服务 yaml' {
    $RepoRoot = Get-RepoRoot
    # go/match 的 NewMatchRedis 在 MatchRedis.Addrs 没写时落到 Redis 段(核心库),核心上就多一个 match 私有键的池(config.EffectiveMatchRedis)。
    # 核心总账的 match 行不记这个池,只在这一段恒写时成立;这一段没了或指错地方,这里先变红,逼着同改总账那一行。
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-match-config')
    Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.match_service.yaml.MatchRedis.Cluster') -Because 'MatchRedis 是 Redis Cluster(shared/clusterredis 的 Cluster: true)'
    # 种子地址独立从集群清单的副本数推出来,不抄生成器里的常数:清单改了副本数而生成器没跟,这里同样变红。
    $clusterManifest = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/infra/redis-match-cluster.yaml'))
    $replicas = [regex]::Matches($clusterManifest, '(?m)^  replicas:[ \t]*(\d+)[ \t]*\r?$')
    Assert-Equal -Expected 1 -Actual $replicas.Count -Because 'redis-match-cluster.yaml 里两格缩进的 replicas 行应恰好 1 处'
    $seedCount = [int]$replicas[0].Groups[1].Value
    foreach ($index in 0..($seedCount - 1)) {
        Assert-Equal -Expected "redis-match-cluster-$index.redis-match-cluster.contract-battle-infra.svc.cluster.local:6379" `
            -Actual (Get-FlatValue -Flat $flat -KeyPath "data.match_service.yaml.MatchRedis.Addrs[$index]") `
            -Because 'MatchRedis.Addrs 必须是 redis-match-cluster 每个 Pod 的 headless DNS:不能为空,也不能指向核心 redis'
    }
    Assert-True -Condition (-not $flat.Scalars.Contains("data.match_service.yaml.MatchRedis.Addrs[$seedCount]")) -Because '种子个数等于集群清单的副本数,不多写'
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/match/etc/match_service.yaml' -KeyPath 'MatchRedis.PoolSizePerNode') `
        -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.match_service.yaml.MatchRedis.PoolSizePerNode') -Because '池上限镜像服务 yaml(连接总账读同一个键)'
    # 旧的 go-zero 形状(Host 逗号串 / Type / Key)与口令都不再渲染:clusterredis.Config 没有这些键,写了也没人读;这套集群不设口令。
    foreach ($key in @('Host', 'Type', 'Key', 'Pass', 'Password', 'PasswordEnv')) {
        Assert-True -Condition (-not $flat.Scalars.Contains("data.match_service.yaml.MatchRedis.$key")) -Because "match ConfigMap 的 MatchRedis 段不该有 $key"
    }
    $matchRow = @((Get-RedisConnectionLedgerInputs).Clients | Where-Object { $_.Name -eq 'match' })
    Assert-Equal -Expected 1 -Actual $matchRow.Count -Because 'Redis 连接总账里 match 只能有一行'
    Assert-Equal -Expected '0/0' -Actual ('{0}/{1}' -f $matchRow[0].DefaultPools, $matchRow[0].GoMaxProcs) -Because '前提成立时 match 在核心 Redis 上没有缺省池'
}

Test-Case 'Redis 连接总账:redis-match-cluster 单独一份 —— 只有 match 的 clusterredis 句柄,每副本对每个主节点一个显式上限的池;写路径打一行,-WaitReady 等建群 Job 后逐节点核对 maxclients' {
    $RepoRoot = Get-RepoRoot
    $inputs = Get-RedisMatchConnectionLedgerInputs
    Assert-Equal -Expected (Get-RedisMaxClientsFromManifest -RelativePath 'deploy/k8s/manifests/infra/redis-match-cluster.yaml') -Actual $inputs.MaxClients -Because 'maxclients 读 redis-match-cluster.yaml 的 MAXCLIENTS'
    Assert-Equal -Expected 'match' -Actual (@($inputs.Clients | ForEach-Object { $_.Name }) -join ',') -Because '连这套集群的只有 match(chat 已不连 Redis);新增一个连它的服务 = 这份总账加一行'
    $row = @($inputs.Clients)[0]
    $matchPool = Get-EtcValue -RelativePath 'go/match/etc/match_service.yaml' -KeyPath 'MatchRedis.PoolSizePerNode'
    Assert-Equal -Expected "global/$matchPool/0/0/0/0" -Actual ('{0}/{1}/{2}/{3}/{4}/{5}' -f $row.Scope, $row.ConfiguredPoolConns, $row.DefaultPools, $row.GoMaxProcs, $row.PubSub, $row.Fixed) `
        -Because 'shared/clusterredis 的句柄:每副本对每个主节点一个显式上限的池(服务 yaml 的 MatchRedis.PoolSizePerNode),没有缺省池、没有订阅、没有固定连接'
    # 写路径(这里是 -WaitReady 的 infra-up DryRun)打的那一行,数值与纯函数同源:滚动余量、运维余量、告警比例取规划档,只有全局客户端,zone 数传 1。
    $plan = Get-RedisConnectionPlan
    $ledger = Get-RedisConnectionLedger -Inputs $inputs -ZoneCount 1 -CppZoneProcesses 0 -BattleProcesses 0 `
        -RolloutExtraPodsPerDeployment $plan.RolloutExtraPodsPerDeployment -OpsReserve $plan.OpsReserve -WarnRatio $plan.WarnRatio -CppSurgeWorkloads 0
    Assert-Equal -Expected 0 -Actual $battleInfraRun.ExitCode -Because "infra-up DryRun 必须成功。输出: $($battleInfraRun.Output)"
    $expectedLine = 'Redis match connection ledger: per_master match_replicas={0} steady={1} peak={2} maxclients={3} warn_at={4} headroom={5} ' -f
        $row.Replicas, $ledger.Steady, $ledger.Peak, $ledger.MaxClients, $ledger.WarnAt, $ledger.Headroom
    Assert-Match -Text $battleInfraRun.Output -Pattern ([regex]::Escape($expectedLine)) -Because '写路径打一行 match 集群的每主节点连接数,数值就是纯函数算出的那一份'
    Assert-True -Condition ($ledger.Peak -le $ledger.WarnAt) -Because ("规划档 match 集群每主节点峰值 {0} 超过告警水位 {1}" -f $ledger.Peak, $ledger.WarnAt)
    # -WaitReady:先等建群 Job,再逐节点核对 maxclients(DryRun 只打计划;节点数读清单的 replicas)。
    Assert-Match -Text $battleInfraRun.Output -Pattern '\[dry-run\] kubectl wait --for=condition=complete job/redis-match-cluster-init -n contract-battle-infra ' -Because '-WaitReady 要等 match 集群建好,match 起来就能用它'
    Assert-Match -Text $battleInfraRun.Output -Pattern ('\[dry-run\] redis maxclients check skipped \(manifest MAXCLIENTS={0}\) statefulset=redis-match-cluster' -f $inputs.MaxClients) -Because '-WaitReady 逐节点核对 match 集群生效的 maxclients'
}

# ─────────────────────────────────────────────────────────────────
# 观战中继 / 广播的部署契约(docs/design/battle-spectate-tiered-fanout.md §15.3、§15.7)
# ─────────────────────────────────────────────────────────────────
# 两条观战帧 topic 的预建有四处(K8s Job、compose、start_game、docker 调试栈),寻址常量在 C++(node_command_topic.h):名字或分区数差一点,
# 帧就落到没人消费的地方,Kafka 不报错,观众只会等到 gate 的空闲超时。密钥 MMORPG_SPECTATE_TOKEN_SECRET 注入 gate 与 match,校验口径同 battle 令牌。
# 纯函数按 AST 抽出来直接喂值(同下文 Resolve-LoginWeChatAppSecret);端到端另起 7 个 DryRun 子进程。
$SpectateFunctionNames = @('Get-AuthoritativeScalar', 'Assert-SpectateSecretShape', 'Resolve-SpectateTokenSecret', 'Resolve-MatchOpsCallerSecret', 'New-MatchSpectateYaml')
foreach ($spectateFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($SpectateFunctionNames -contains $spectateFnAst.Name) {
        Set-Item -Path "Function:script:$($spectateFnAst.Name)" -Value $spectateFnAst.Body.GetScriptBlock()
    }
}
foreach ($spectateFnName in $SpectateFunctionNames) {
    if (-not (Test-Path "Function:$spectateFnName")) { throw "k8s_deploy.ps1 缺少函数 $spectateFnName(观战密钥校验 / 渲染被删了?后续断言无意义)" }
}
$SpectateTopicHeader = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'cpp/libs/engine/core/node/system/node/node_command_topic.h'))
$SpectateBroadcastPartitions = [regex]::Match($SpectateTopicHeader, 'kSpectateBroadcastTopicPartitions\s*=\s*(\d+)\s*;').Groups[1].Value
# 都 ≥32 字节、不含空白,与 $BattleTestEnv 的 gate / battle 令牌不同;断言一律不回显它们。
$SpectateTestSecret = 'contract-spectate-ticket-0123456789abcdef012345'
$SpectateOpsTestSecret = 'contract-spectate-ops-caller-0123456789abcdef'
$spectateEnv = @{} + $BattleTestEnv
$spectateEnv['MMORPG_SPECTATE_TOKEN_SECRET'] = $SpectateTestSecret
$spectateEnv['MMORPG_MATCH_OPS_CALLER_SECRET'] = $SpectateOpsTestSecret
$spectateZoneRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc')) -Env $spectateEnv
# match ConfigMap 的机房号与 Kafka 副本数按生产形态给:staging/prod 缺了在生成期拒绝(Get-GlobalMatchDeploymentSettings / Assert-GlobalMatchKafkaTopology)。
$spectateInfraRun = Invoke-DeployDryRun -Arguments ($guildInfraArgs + @('-PhysicalRegion', '7')) -Env $spectateEnv

Test-Case '观战 topic 的基名与广播分区数以 C++ 常量为准(node_command_topic.h,gate 与 battle 按它寻址)' {
    Assert-Match -Text $SpectateTopicHeader -Pattern 'kSpectateRelayTopicBase\s*=\s*"gate-spectate"' -Because '部署侧预建的是 gate-spectate_g<N>,基名改了要同步全部预建清单'
    Assert-Match -Text $SpectateTopicHeader -Pattern 'kSpectateBroadcastTopicBase\s*=\s*"spectate-bcast"' -Because '部署侧预建的是 spectate-bcast_g<N>,基名改了要同步全部预建清单'
    Assert-Equal -Expected '16' -Actual $SpectateBroadcastPartitions -Because '广播分区数是不可变契约,改数走换代号,并同步 Apply-KafkaTopicInitJob、compose、start_game、docker 调试栈'
}

Test-Case 'kafka-topic-init Job 预建两条观战 topic:代号与命令 topic 同源,gate-spectate 分区 = 命令 topic 分区数,spectate-bcast 分区 = C++ 常量,保留期显式声明' {
    $generation = Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Kafka.CommandTopicGeneration'
    $partitions = Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Kafka.CommandTopicPartitions'
    $job = Select-ManifestByName -Output $battleInfraRun.Output -Name 'kafka-topic-init'
    Assert-True -Condition ($null -ne $job) -Because 'infra-up 产物里应当有 kafka-topic-init'
    Assert-Match -Text $job -Pattern "name: GATE_SPECTATE_TOPIC\s+value: `"gate-spectate_g$generation`"" -Because '中继 topic 的代号必须等于 Kafka.CommandTopicGeneration,否则 battle 写进没人消费的 topic'
    Assert-Match -Text $job -Pattern "name: SPECTATE_BROADCAST_TOPIC\s+value: `"spectate-bcast_g$generation`"" -Because '广播 topic 的代号同样与命令 topic 同源'
    Assert-Match -Text $job -Pattern "name: COMMAND_PARTITIONS\s+value: `"$partitions`"" -Because '中继 topic 复用命令 topic 的分区契约(partition = gate node_id % P)'
    Assert-Match -Text $job -Pattern "name: SPECTATE_BROADCAST_PARTITIONS\s+value: `"$SpectateBroadcastPartitions`"" -Because '广播分区数必须等于 C++ 的 kSpectateBroadcastTopicPartitions'
    Assert-Match -Text $job -Pattern 'ensure_topic "\$GATE_SPECTATE_TOPIC" "\$COMMAND_PARTITIONS" 600000' -Because '中继 topic 保留 10 分钟(帧过期无用,下一帧自愈);ensure_topic 负责分区核对与保留期声明'
    Assert-Match -Text $job -Pattern 'ensure_topic "\$SPECTATE_BROADCAST_TOPIC" "\$SPECTATE_BROADCAST_PARTITIONS" 600000' -Because '广播 topic 保留 10 分钟'
    # (?-i):占位是全大写,理由同上面 -KafkaBrokers 3 用例。
    Assert-NotMatch -Text $job -Pattern '(?-i)__[A-Z][A-Z0-9_]*__' -Because '占位必须全部替换'
}

Test-Case '本地预建清单与 K8s 同一份观战 topic 契约:deploy/docker-compose.yml、start_game.ps1、prepare_docker_debug.py' {
    $repo = Get-RepoRoot
    $compose = [IO.File]::ReadAllText((Join-Path $repo 'deploy/docker-compose.yml'))
    foreach ($line in @(
        'create_topic "gate-spectate_g$$cg" "$$cparts" "retention.ms=600000"'
        'assert_partitions "gate-spectate_g$$cg" "$$cparts"'
        'ensure_retention "gate-spectate_g$$cg" 600000'
        ('create_topic "spectate-bcast_g$$cg" {0} "retention.ms=600000"' -f $SpectateBroadcastPartitions)
        ('assert_partitions "spectate-bcast_g$$cg" {0}' -f $SpectateBroadcastPartitions)
        'ensure_retention "spectate-bcast_g$$cg" 600000'
    )) {
        Assert-True -Condition $compose.Contains($line) -Because "deploy/docker-compose.yml 的 kafka-topic-init 应当有这一行(同 gate-cmd 的三步写法):$line"
    }
    $startGame = [IO.File]::ReadAllText((Join-Path $repo 'tools/scripts/start_game.ps1'))
    foreach ($spec in @(
        '@{Name="gate-spectate_g$generation";Partitions=$partitions;RetentionMs=600000}'
        ('@{{Name="spectate-bcast_g$generation";Partitions={0};RetentionMs=600000}}' -f $SpectateBroadcastPartitions)
    )) {
        Assert-True -Condition $startGame.Contains($spec) -Because "start_game.ps1 启动前核对的主题清单应当有:$spec"
    }
    $dockerDebug = [IO.File]::ReadAllText((Join-Path $repo 'tools/scripts/prepare_docker_debug.py'))
    foreach ($text in @(
        '(f"gate-spectate_g{commands[''CommandTopicGeneration'']}", commands["CommandTopicPartitions"], 600000)'
        '(f"spectate-bcast_g{commands[''CommandTopicGeneration'']}", SPECTATE_BROADCAST_PARTITIONS, 600000)'
        "SPECTATE_BROADCAST_PARTITIONS = $SpectateBroadcastPartitions"
        'SpectateTokenSecret=environment["SPECTATE_TOKEN_SECRET"]'
        'TicketSecret=environment["SPECTATE_TOKEN_SECRET"]'
    )) {
        Assert-True -Condition $dockerDebug.Contains($text) -Because "prepare_docker_debug.py 应当有:$text"
    }
}

# 世界频道广播 topic(docs/design/chat-world-channel-fanout.md §4):chat 写、每台 gate assign 全部分区读。
# 基名与分区数的真源是 C++ 常量(go/shared/kafkacmd 的对拍用例另守 Go 那一份),部署侧四处预建必须同一契约,
# 少建或分区数不对时 gate 起不来或推送静默全丢。
$ChatWorldBroadcastPartitions = [regex]::Match($SpectateTopicHeader, 'kChatWorldBroadcastTopicPartitions\s*=\s*(\d+)\s*;').Groups[1].Value

Test-Case '世界频道广播 topic:基名与分区数以 C++ 常量为准,kafka-topic-init 与本地三份预建清单同一契约' {
    Assert-Match -Text $SpectateTopicHeader -Pattern 'kChatWorldBroadcastTopicBase\s*=\s*"chat-world-bcast"' -Because 'gate 按它拼 topic 名,部署侧预建的是 chat-world-bcast_g<N>'
    Assert-Equal -Expected '4' -Actual $ChatWorldBroadcastPartitions -Because '分区数是不可变契约,改数走换代号,并同步 Apply-KafkaTopicInitJob、compose、start_game、docker 调试栈与 go/shared/kafkacmd'
    $generation = Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Kafka.CommandTopicGeneration'
    $job = Select-ManifestByName -Output $battleInfraRun.Output -Name 'kafka-topic-init'
    Assert-True -Condition ($null -ne $job) -Because 'infra-up 产物里应当有 kafka-topic-init'
    Assert-Match -Text $job -Pattern "name: CHAT_WORLD_BROADCAST_TOPIC\s+value: `"chat-world-bcast_g$generation`"" -Because '代号与命令 topic 同源,否则 chat 写进 gate 不读的 topic'
    Assert-Match -Text $job -Pattern "name: CHAT_WORLD_BROADCAST_PARTITIONS\s+value: `"$ChatWorldBroadcastPartitions`"" -Because '预建分区数必须等于 C++ 常量:gate 按它 assign 全部分区'
    Assert-Match -Text $job -Pattern 'ensure_topic "\$CHAT_WORLD_BROADCAST_TOPIC" "\$CHAT_WORLD_BROADCAST_PARTITIONS" 600000' -Because '保留 10 分钟:gate 从分区末尾读,漏掉的推送由客户端拉历史补'
    $repo = Get-RepoRoot
    $compose = [IO.File]::ReadAllText((Join-Path $repo 'deploy/docker-compose.yml'))
    foreach ($line in @(
        ('create_topic "chat-world-bcast_g$$cg" {0} "retention.ms=600000"' -f $ChatWorldBroadcastPartitions)
        ('assert_partitions "chat-world-bcast_g$$cg" {0}' -f $ChatWorldBroadcastPartitions)
        'ensure_retention "chat-world-bcast_g$$cg" 600000'
    )) {
        Assert-True -Condition $compose.Contains($line) -Because "deploy/docker-compose.yml 的 kafka-topic-init 应当有这一行:$line"
    }
    $startGame = [IO.File]::ReadAllText((Join-Path $repo 'tools/scripts/start_game.ps1'))
    $spec = '@{{Name="chat-world-bcast_g$generation";Partitions={0};RetentionMs=600000}}' -f $ChatWorldBroadcastPartitions
    Assert-True -Condition $startGame.Contains($spec) -Because "start_game.ps1 启动前核对的主题清单应当有:$spec"
    $dockerDebug = [IO.File]::ReadAllText((Join-Path $repo 'tools/scripts/prepare_docker_debug.py'))
    foreach ($text in @(
        '(f"chat-world-bcast_g{commands[''CommandTopicGeneration'']}", CHAT_WORLD_BROADCAST_PARTITIONS, 600000)'
        "CHAT_WORLD_BROADCAST_PARTITIONS = $ChatWorldBroadcastPartitions"
    )) {
        Assert-True -Condition $dockerDebug.Contains($text) -Because "prepare_docker_debug.py 应当有:$text"
    }
}

Test-Case 'chat ConfigMap:带世界频道推送的 Kafka brokers,WorldHistoryCacheMs 逐字镜像服务 yaml' {
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    $chatConfig = Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-chat-config'
    Assert-True -Condition ($null -ne $chatConfig) -Because 'infra-up 产物里应当有 go-svc-chat-config'
    Assert-Match -Text $chatConfig -Pattern 'Kafka:\s+Brokers:\s+- "kafka\.[a-z0-9-]+:9092"' -Because '没有 brokers 时 chat 不推,玩家只能靠拉历史看到世界频道的新消息'
    $cacheMs = Get-EtcValue -RelativePath 'go/chat/etc/chat.yaml' -KeyPath 'WorldHistoryCacheMs'
    Assert-Match -Text $chatConfig -Pattern ("(?m)^\s*WorldHistoryCacheMs: {0}\s*$" -f [regex]::Escape($cacheMs)) -Because '世界频道快照时长与服务 yaml 同一个值'
    $cooldownMs = Get-EtcValue -RelativePath 'go/chat/etc/chat.yaml' -KeyPath 'WorldChannelCooldownMs'
    Assert-Match -Text $chatConfig -Pattern ("(?m)^\s*WorldChannelCooldownMs: {0}\s*$" -f [regex]::Escape($cooldownMs)) -Because '世界频道发言间隔与服务 yaml 同一个值,K8s 上不能悄悄退回 Go 侧 default'
    $worldMinLevel = Get-EtcValue -RelativePath 'go/chat/etc/chat.yaml' -KeyPath 'WorldMinLevel'
    Assert-Match -Text $chatConfig -Pattern ("(?m)^\s*WorldMinLevel: {0}\s*$" -f [regex]::Escape($worldMinLevel)) -Because '世界频道等级门槛与服务 yaml 同一个值'
    Assert-Match -Text $chatConfig -Pattern '(?m)^\s+- /chatpb\.ClientPlayerChat/ReportChat\s*$' -Because '举报附言同样不得进 Stat 日志'
    # chat 不连 Redis(2026-11-11 删掉了两个从不发命令的句柄):段写回来就等于给它恢复一条没记账的连接路径。
    Assert-NotMatch -Text $chatConfig -Pattern '(?m)^\s*(?:Redis|ChatRedis):\s*$' -Because 'chat 不连 Redis,ConfigMap 不写 Redis / ChatRedis 段'
}

Test-Case 'client-rpc-router ConfigMap:GlobalTargetSubsetSize 逐字镜像服务 yaml(全服池子集大小,本地与 K8s 同一个值)' {
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    $routerConfig = Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-client-rpc-router-config'
    Assert-True -Condition ($null -ne $routerConfig) -Because 'infra-up 产物里应当有 go-svc-client-rpc-router-config'
    $subsetSize = Get-EtcValue -RelativePath 'go/client_rpc_router/etc/client_rpc_router.yaml' -KeyPath 'GlobalTargetSubsetSize'
    Assert-Match -Text $routerConfig -Pattern ("(?m)^\s*GlobalTargetSubsetSize: {0}\s*$" -f [regex]::Escape($subsetSize)) -Because '服务 yaml 写了子集大小,K8s 上不能悄悄退回 Go 侧 default'
}

Test-Case '本机 dev 值:bin/etc 的 SpectateTokenSecret == match 的 Spectate.TicketSecret,形状合格,与 gate / battle 令牌的 dev 值都不同;OpsCallerSecret 形状合格且不复用' {
    $cppYaml = 'bin/etc/base_deploy_config.yaml'
    $matchYaml = 'go/match/etc/match_service.yaml'
    $ticketSecret = Get-EtcValue -RelativePath $cppYaml -KeyPath 'SpectateTokenSecret'
    Assert-True -Condition ($ticketSecret -ceq (Get-EtcValue -RelativePath $matchYaml -KeyPath 'Spectate.TicketSecret')) -Because '两边不同值时本机 L1 / L2 观众的订阅全部被 gate 拒绝,且没有启动错误'
    Assert-SpectateSecretShape -EnvName 'SpectateTokenSecret' -Value $ticketSecret
    foreach ($key in @('GateTokenSecret', 'BattleTokenSecret')) {
        Assert-True -Condition ($ticketSecret -cne (Get-EtcValue -RelativePath $cppYaml -KeyPath $key)) -Because "观战凭证密钥必须与 $key 分域"
    }
    $opsCallerSecret = Get-EtcValue -RelativePath $matchYaml -KeyPath 'Spectate.OpsCallerSecret'
    Assert-SpectateSecretShape -EnvName 'Spectate.OpsCallerSecret' -Value $opsCallerSecret
    Assert-True -Condition ($opsCallerSecret -cne $ticketSecret) -Because '运营入口密钥不得复用观战凭证密钥'
}

Test-Case 'node-config 的 SpectateTokenSecret 写空串,gate 经 Secret spectate-token 拿 MMORPG_SPECTATE_TOKEN_SECRET(指纹只由注入值决定);battle-node-config 不写,battle 不注入' {
    Assert-Equal -Expected 0 -Actual $spectateZoneRun.ExitCode -Because "注入观战密钥的 zone-up DryRun 必须成功。输出: $($spectateZoneRun.Output)"
    $key = 'data.base_deploy_config.yaml.SpectateTokenSecret'
    foreach ($case in @(
            @{ Label = 'dev 注入'; Output = [string]$spectateZoneRun.Output; Value = $SpectateTestSecret }
            @{ Label = 'prod'; Output = [string]$prodRun.Output; Value = $ProdEnv.MMORPG_SPECTATE_TOKEN_SECRET }
        )) {
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $case.Output -Name 'node-config')
        Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath $key) -ceq '') -Because "$($case.Label):观战凭证密钥明文不进 node-config"
        Assert-True -Condition (-not $case.Output.Contains($case.Value)) -Because "$($case.Label):整份输出不得出现观战凭证密钥的值"
        $gate = Select-WorkloadSecretDoc -Output $case.Output -Name 'gate' -Label "$($case.Label) gate"
        Assert-WorkloadSecretEnvRef -Doc $gate -SecretName 'spectate-token' -Label "$($case.Label) gate"
        Assert-WorkloadSecretHash -Doc $gate -SecretName 'spectate-token' -Value $case.Value -Label "$($case.Label) gate"
    }
    $battle = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $battleInfraRun.Output -Name 'battle-node-config')
    Assert-True -Condition (-not $battle.Scalars.Contains($key)) -Because 'battle 不验观战凭证,不该拿到这把密钥'
}

Test-Case '纯函数 Resolve-SpectateTokenSecret:dev 未注入时的回落值过 gate 的启动门禁,且与 gate 令牌不同(K8s 不注入 GATE_RUN_MODE,gate 按 prod 跑)' {
    $ReleaseProfile = 'dev'
    $saved = [System.Environment]::GetEnvironmentVariable('MMORPG_SPECTATE_TOKEN_SECRET')
    try {
        [System.Environment]::SetEnvironmentVariable('MMORPG_SPECTATE_TOKEN_SECRET', '')
        $fallback = Resolve-SpectateTokenSecret -ReleaseProfile 'dev' -GateTokenSecret $BattleTestEnv.MMORPG_GATE_TOKEN_SECRET
        Assert-SpectateSecretShape -EnvName 'dev 回落值' -Value $fallback
        Assert-True -Condition ($fallback -cne $BattleTestEnv.MMORPG_GATE_TOKEN_SECRET) -Because 'dev 回落值也必须与 gate 令牌不同'
    }
    finally { [System.Environment]::SetEnvironmentVariable('MMORPG_SPECTATE_TOKEN_SECRET', $saved) }
}

Test-Case 'match ConfigMap 的 Spectate 段:RelayEnabled 按单 Kafka 集群写 true,三项镜像服务 yaml,两把密钥只写变量名并经 Secret 注入' {
    Assert-Equal -Expected 0 -Actual $spectateInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($spectateInfraRun.Output)"
    $cm = Select-ManifestByName -Output $spectateInfraRun.Output -Name 'go-svc-match-config'
    Assert-True -Condition ($null -ne $cm) -Because 'infra-up 产物里应当有 go-svc-match-config'
    $flat = ConvertTo-UnprefixedScalars -Scalars (ConvertTo-FlatManifest -Block $cm).Scalars -Prefix 'data.match_service.yaml.'
    Assert-Equal -Expected 'true' -Actual ([string]$flat['Spectate.RelayEnabled']) -Because 'K8s 是单 Kafka 集群形态(Q6)'
    Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/match/etc/match_service.yaml' -KeyPath 'BattleReport.Enabled') -Actual ([string]$flat['BattleReport.Enabled']) -Because 'BattleReport.Enabled 必须从服务 yaml 镜像进 ConfigMap,保证回滚开关可生效'
    foreach ($key in @('Spectate.BroadcastMaxConcurrent', 'Spectate.BroadcastAutoGateThreshold', 'Spectate.TicketTTLSeconds')) {
        Assert-Equal -Expected (Get-EtcValue -RelativePath 'go/match/etc/match_service.yaml' -KeyPath $key) -Actual ([string]$flat[$key]) -Because "ConfigMap 的 $key 必须等于服务 yaml(生成器不得自带常数)"
    }
    Assert-Equal -Expected 'MMORPG_SPECTATE_TOKEN_SECRET' -Actual ([string]$flat['Spectate.TicketSecretEnv']) -Because 'match 签发用的密钥与 gate 验签的是同一个变量(同一个 Secret spectate-token)'
    Assert-Equal -Expected 'MMORPG_MATCH_OPS_CALLER_SECRET' -Actual ([string]$flat['Spectate.OpsCallerSecretEnv']) -Because '注入了运营入口密钥就指名它的变量'
    foreach ($key in @('Spectate.TicketSecret', 'Spectate.OpsCallerSecret')) {
        Assert-True -Condition (-not $flat.Contains($key)) -Because "$key 的明文不进 ConfigMap"
    }
    $out = [string]$spectateInfraRun.Output
    Assert-True -Condition (-not $out.Contains($SpectateTestSecret) -and -not $out.Contains($SpectateOpsTestSecret)) -Because '整份 infra-up 输出不得出现两把观战密钥的值'
    $match = Select-WorkloadSecretDoc -Output $out -Name 'match' -Label 'infra-up match'
    Assert-WorkloadSecretEnvRef -Doc $match -SecretName 'spectate-token' -Label 'infra-up match'
    Assert-WorkloadSecretHash -Doc $match -SecretName 'spectate-token' -Value $SpectateTestSecret -Label 'infra-up match'
    Assert-WorkloadSecretEnvRef -Doc $match -SecretName 'match-ops-caller' -Label 'infra-up match'
    Assert-WorkloadSecretHash -Doc $match -SecretName 'match-ops-caller' -Value $SpectateOpsTestSecret -Label 'infra-up match'
    Assert-NotMatch -Text $spectateInfraRun.Output -Pattern 'MMORPG_MATCH_OPS_CALLER_SECRET unset' -Because '注入了就不打「入口关闭」的说明'
    Assert-Match -Text $spectateInfraRun.Output -Pattern 'Kafka spectate topic bootstrap: gate-spectate_g\d+\(partitions=\d+\) spectate-bcast_g\d+\(partitions=\d+\)' -Because '部署输出要打一行观战 topic 的预建值'
}

Test-Case '纯函数 New-MatchSpectateYaml:只写 TicketSecretEnv、不写任何密钥值;dev 未注入运营入口密钥时不写 OpsCallerSecretEnv(入口关闭);服务 yaml 缺键即 throw' {
    $RepoRoot = Get-RepoRoot
    $ReleaseProfile = 'dev'
    $saved = @{}
    foreach ($name in @('MMORPG_SPECTATE_TOKEN_SECRET', 'MMORPG_MATCH_OPS_CALLER_SECRET', 'MMORPG_BATTLE_TOKEN_SECRET')) {
        $saved[$name] = [System.Environment]::GetEnvironmentVariable($name)
        [System.Environment]::SetEnvironmentVariable($name, '')
    }
    try {
        $script:GateTokenSecret = $BattleTestEnv.MMORPG_GATE_TOKEN_SECRET
        $yaml = New-MatchSpectateYaml
        $flat = (ConvertFrom-YamlToFlatMap -Text $yaml).Scalars
        Assert-Equal -Expected 'MMORPG_SPECTATE_TOKEN_SECRET' -Actual ([string]$flat['Spectate.TicketSecretEnv']) -Because '凭证密钥只写变量名'
        Assert-True -Condition (-not $flat.Contains('Spectate.TicketSecret') -and -not $flat.Contains('Spectate.OpsCallerSecret')) -Because '密钥值不进 ConfigMap'
        Assert-True -Condition (-not $yaml.Contains((Get-EtcValue -RelativePath 'go/match/etc/match_service.yaml' -KeyPath 'Spectate.TicketSecret'))) -Because 'K8s 不用服务 yaml 里的本机 dev 值'
        Assert-True -Condition (-not $flat.Contains('Spectate.OpsCallerSecretEnv')) -Because '未注入运营入口密钥 = 不指名变量,运营入口关闭'
        Assert-Equal -Expected 'true' -Actual ([string]$flat['Spectate.RelayEnabled']) -Because '与部署拓扑一致,不跟随服务 yaml'
        $RepoRoot = Join-Path (Get-RepoRoot) 'no-such-dir'
        $message = ''
        try { New-MatchSpectateYaml | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern 'Spectate\.BroadcastMaxConcurrent' -Because '服务 yaml 查不到键必须 throw 并点名,不替运维猜一个常数'
    }
    finally {
        Remove-Variable -Name GateTokenSecret -Scope Script -ErrorAction SilentlyContinue
        foreach ($name in $saved.Keys) { [System.Environment]::SetEnvironmentVariable($name, $saved[$name]) }
    }
}

Test-Case '纯函数 Assert-SpectateSecretShape:按字节数不按字符数,去除首尾空白后至少 32 字节,空白 / 双引号 / 反斜杠 / 控制字符都拒绝且不回显值' {
    Assert-SpectateSecretShape -EnvName 'X' -Value ('a' * 32)
    Assert-SpectateSecretShape -EnvName 'X' -Value ('观' * 11)
    foreach ($case in @(
        @{ Why = '空串'; Value = ''; Pattern = '去除首尾空白后必须至少 32 字节' }
        @{ Why = '差 1 字节'; Value = ('a' * 31); Pattern = '去除首尾空白后必须至少 32 字节' }
        @{ Why = '10 个汉字只有 30 字节'; Value = ('观' * 10); Pattern = '去除首尾空白后必须至少 32 字节' }
        @{ Why = '靠首尾空白凑够长度'; Value = ('a' * 10) + (' ' * 40); Pattern = '去除首尾空白后必须至少 32 字节' }
        @{ Why = '行尾换行'; Value = ('a' * 40) + "`n"; Pattern = '含空白、双引号、反斜杠或控制字符' }
        @{ Why = '中间空格'; Value = ('a' * 20) + ' ' + ('a' * 20); Pattern = '含空白、双引号、反斜杠或控制字符' }
        @{ Why = '不换行空格(Go 与 C++ 去空白口径不同的典型字符)'; Value = ('a' * 20) + [char]0xA0 + ('a' * 20); Pattern = '含空白、双引号、反斜杠或控制字符' }
        @{ Why = '双引号'; Value = ('a' * 20) + '"' + ('a' * 20); Pattern = '含空白、双引号、反斜杠或控制字符' }
        @{ Why = '反斜杠'; Value = ('a' * 20) + '\' + ('a' * 20); Pattern = '含空白、双引号、反斜杠或控制字符' }
        @{ Why = '控制字符'; Value = ('a' * 20) + [char]0x07 + ('a' * 20); Pattern = '含空白、双引号、反斜杠或控制字符' }
    )) {
        $message = ''
        try { Assert-SpectateSecretShape -EnvName 'MMORPG_FIXTURE' -Value $case.Value } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern $case.Pattern -Because "$($case.Why):必须拒绝并说明原因"
        Assert-Match -Text $message -Pattern 'MMORPG_FIXTURE' -Because "$($case.Why):报错要点名变量"
        Assert-NotMatch -Text $message -Pattern 'aaaa' -Because "$($case.Why):报错不回显值"
    }
}

Test-Case '纯函数 Resolve-SpectateTokenSecret:非 dev 未设置 / 占位 / 短于 32 位拒绝,任何档位与 gate / battle 令牌相同拒绝,battle 未注入不阻断,合法值原样返回' {
    $gateSecret = $BattleTestEnv.MMORPG_GATE_TOKEN_SECRET
    $battleSecret = $BattleTestEnv.MMORPG_BATTLE_TOKEN_SECRET
    $saved = @{}
    foreach ($name in @('MMORPG_SPECTATE_TOKEN_SECRET', 'MMORPG_BATTLE_TOKEN_SECRET')) { $saved[$name] = [System.Environment]::GetEnvironmentVariable($name) }
    try {
        [System.Environment]::SetEnvironmentVariable('MMORPG_BATTLE_TOKEN_SECRET', $battleSecret)
        foreach ($case in @(
            @{ Why = 'prod 未设置'; Profile = 'prod'; Value = ''; Pattern = 'ReleaseProfile=prod 要求从环境变量 MMORPG_SPECTATE_TOKEN_SECRET' }
            @{ Why = 'staging 公共占位串'; Profile = 'staging'; Value = 'change-me-in-production'; Pattern = 'MMORPG_SPECTATE_TOKEN_SECRET.*仍是占位串' }
            @{ Why = 'prod 显式注入 dev 回落值(git 里的公开常量)'; Profile = 'prod'; Value = 'change-me-in-production-spectate-ticket-shared-key'; Pattern = 'MMORPG_SPECTATE_TOKEN_SECRET.*仍是占位串' }
            @{ Why = 'staging 短于 32 位'; Profile = 'staging'; Value = 'contract-short'; Pattern = 'MMORPG_SPECTATE_TOKEN_SECRET.*长度 14 < 要求的 32'; NoEcho = $true }
            @{ Why = 'dev 档同样查长度(K8s gate 按 prod 跑)'; Profile = 'dev'; Value = 'contract-short'; Pattern = 'MMORPG_SPECTATE_TOKEN_SECRET 去除首尾空白后必须至少 32 字节'; NoEcho = $true }
            @{ Why = 'dev 档与 gate 令牌相同'; Profile = 'dev'; Value = $gateSecret; Pattern = 'MMORPG_SPECTATE_TOKEN_SECRET 必须与 MMORPG_GATE_TOKEN_SECRET 不同'; NoEcho = $true }
            @{ Why = 'prod 档与 battle 令牌相同'; Profile = 'prod'; Value = $battleSecret; Pattern = 'MMORPG_SPECTATE_TOKEN_SECRET 必须与 MMORPG_BATTLE_TOKEN_SECRET 不同'; NoEcho = $true }
        )) {
            [System.Environment]::SetEnvironmentVariable('MMORPG_SPECTATE_TOKEN_SECRET', $case.Value)
            $message = ''
            try { Resolve-SpectateTokenSecret -ReleaseProfile $case.Profile -GateTokenSecret $gateSecret | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern $case.Pattern -Because "$($case.Why):必须在写操作之前 throw 并点名环境变量"
            if ($case.NoEcho) {
                Assert-NotMatch -Text $message -Pattern ([regex]::Escape($case.Value)) -Because "$($case.Why):报错不回显密钥"
            }
        }
        foreach ($profileName in @('dev', 'staging', 'prod')) {
            [System.Environment]::SetEnvironmentVariable('MMORPG_SPECTATE_TOKEN_SECRET', $SpectateTestSecret)
            $got = Resolve-SpectateTokenSecret -ReleaseProfile $profileName -GateTokenSecret $gateSecret
            Assert-True -Condition ($got -ceq $SpectateTestSecret) -Because "$profileName 档合法密钥必须原样返回(不 trim、不改写)"
        }
        # zone-up 的 shell 里可以没有 battle 令牌:没有可比的值,不因无关密钥阻断(battle 那把只在部署 battle 时解析)。
        [System.Environment]::SetEnvironmentVariable('MMORPG_BATTLE_TOKEN_SECRET', '')
        $got = Resolve-SpectateTokenSecret -ReleaseProfile 'prod' -GateTokenSecret $gateSecret
        Assert-True -Condition ($got -ceq $SpectateTestSecret) -Because 'battle 令牌未注入时 prod 档也必须放行'
    }
    finally {
        foreach ($name in $saved.Keys) { [System.Environment]::SetEnvironmentVariable($name, $saved[$name]) }
    }
}

Test-Case '纯函数 Resolve-MatchOpsCallerSecret:未注入任何档位都返回空串(入口关闭、不阻断部署);注入了短于 32 字节 / 占位 / 与凭证密钥相同一律拒绝且不回显值' {
    $envName = 'MMORPG_MATCH_OPS_CALLER_SECRET'
    $saved = [System.Environment]::GetEnvironmentVariable($envName)
    try {
        foreach ($profileName in @('dev', 'staging', 'prod')) {
            foreach ($unset in @('', '   ')) {
                [System.Environment]::SetEnvironmentVariable($envName, $unset)
                Assert-Equal -Expected '' -Actual (Resolve-MatchOpsCallerSecret -ReleaseProfile $profileName -SpectateTokenSecret $SpectateTestSecret) -Because "$profileName 档未注入必须返回空串:没有回落值,不替运维猜口令"
            }
            [System.Environment]::SetEnvironmentVariable($envName, $SpectateOpsTestSecret)
            $got = Resolve-MatchOpsCallerSecret -ReleaseProfile $profileName -SpectateTokenSecret $SpectateTestSecret
            Assert-True -Condition ($got -ceq $SpectateOpsTestSecret) -Because "$profileName 档合法密钥必须原样返回"
        }
        foreach ($case in @(
            @{ Why = 'dev 短于 32 字节(serviceauth 拒绝构造)'; Profile = 'dev'; Value = 'contract-short-ops'; Pattern = 'MMORPG_MATCH_OPS_CALLER_SECRET 去除首尾空白后必须至少 32 字节'; NoEcho = $true }
            @{ Why = 'prod 短于 32 位'; Profile = 'prod'; Value = 'contract-short-ops'; Pattern = 'MMORPG_MATCH_OPS_CALLER_SECRET.*长度 18 < 要求的 32'; NoEcho = $true }
            @{ Why = 'prod 占位串'; Profile = 'prod'; Value = 'change-me-in-production'; Pattern = 'MMORPG_MATCH_OPS_CALLER_SECRET.*仍是占位串' }
            @{ Why = 'dev 与观战凭证密钥相同'; Profile = 'dev'; Value = $SpectateTestSecret; Pattern = 'MMORPG_MATCH_OPS_CALLER_SECRET 必须与 MMORPG_SPECTATE_TOKEN_SECRET 不同'; NoEcho = $true }
        )) {
            [System.Environment]::SetEnvironmentVariable($envName, $case.Value)
            $message = ''
            try { Resolve-MatchOpsCallerSecret -ReleaseProfile $case.Profile -SpectateTokenSecret $SpectateTestSecret | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern $case.Pattern -Because "$($case.Why):必须拒绝并点名环境变量"
            if ($case.NoEcho) {
                Assert-NotMatch -Text $message -Pattern ([regex]::Escape($case.Value)) -Because "$($case.Why):报错不回显密钥"
            }
        }
    }
    finally {
        [System.Environment]::SetEnvironmentVariable($envName, $saved)
    }
}

Test-Case '负向:prod 部署 gate 却缺 MMORPG_SPECTATE_TOKEN_SECRET 在任何写操作之前拒绝并点名变量(不部署 Go 服务也一样:gate 没有它拒绝启动)' {
    $env2 = @{} + $ProdEnv
    $env2['MMORPG_SPECTATE_TOKEN_SECRET'] = ''
    $run = Invoke-DeployDryRun -Arguments ($ProdArgs + @('-SkipGoSvc', '-SkipJavaSvc')) -Env $env2
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "缺观战密钥必须阻断。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern 'ReleaseProfile=prod 要求从环境变量 MMORPG_SPECTATE_TOKEN_SECRET' -Because '错误必须点名缺哪个环境变量,且说清是注入缺失'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
}

Test-Case '负向:观战密钥与 gate / battle 令牌相同,即使发布档位是 dev 也在任何写操作之前拒绝,只点变量名不回显值' {
    foreach ($reused in @('MMORPG_GATE_TOKEN_SECRET', 'MMORPG_BATTLE_TOKEN_SECRET')) {
        $env2 = @{ MMORPG_SPECTATE_TOKEN_SECRET = $SpectateTestSecret }
        $env2[$reused] = $SpectateTestSecret
        $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc')) -Env $env2
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "复用 $reused 必须阻断。输出: $($run.Output)"
        Assert-Match -Text $run.Output -Pattern "MMORPG_SPECTATE_TOKEN_SECRET 必须与 $reused 不同" -Because '错误必须点名与哪一把重复'
        Assert-True -Condition (-not ([string]$run.Output).Contains($SpectateTestSecret)) -Because '拒绝路径不回显密钥值'
        Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '复用检查先于任何写操作'
    }
}

Test-Case '只部署基础设施与 battle 的 infra-up 不要求观战密钥:prod 档没注入也放行,也不解析运营入口密钥' {
    $env2 = @{} + $ProdEnv
    $env2['MMORPG_SPECTATE_TOKEN_SECRET'] = ''
    $env2['MMORPG_MATCH_OPS_CALLER_SECRET'] = 'contract-short-ops'
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-ReleaseProfile', 'prod', '-BattleReplicas', '0')) -Env $env2
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "没有 gate 也没有 match 的 infra-up 不该被观战密钥阻断。输出: $($run.Output)"
    Assert-NotMatch -Text $run.Output -Pattern 'MMORPG_SPECTATE_TOKEN_SECRET|MMORPG_MATCH_OPS_CALLER_SECRET' -Because '不部署就不解析'
}

Test-Case '负向:部署 match 时 MMORPG_MATCH_OPS_CALLER_SECRET 短于 32 字节,在任何写操作之前拒绝且不回显值' {
    $env2 = @{} + $BattleTestEnv
    $env2['MMORPG_MATCH_OPS_CALLER_SECRET'] = 'contract-short-ops'
    $run = Invoke-DeployDryRun -Arguments $guildInfraArgs -Env $env2
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "过短的运营入口密钥必须阻断:match 的 serviceauth 构造不出来。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern 'MMORPG_MATCH_OPS_CALLER_SECRET 去除首尾空白后必须至少 32 字节' -Because '错误必须点名变量与原因'
    Assert-True -Condition (-not ([string]$run.Output).Contains('contract-short-ops')) -Because '拒绝路径不回显密钥值'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析先于任何写操作'
}

# ─────────────────────────────────────────────────────────────────
# 排行榜 rank 上 K8s(R2b,docs/design/leaderboard-system.md §5.4 / §12.6)
# ─────────────────────────────────────────────────────────────────
# rank 是全局 SQL 池，正规迁移 Job 先于服务；历史 redis-rank 不再自动部署。
# 本节断言不写端口字面量:gRPC / metrics 端口一律从 go/rank/etc/rank.yaml 取,与 manifest、ConfigMap 三处互相核对(契约 §7)。
$rankYamlPath = 'go/rank/etc/rank.yaml'
$rankGrpcPort = [regex]::Match([string](Get-EtcValue -RelativePath $rankYamlPath -KeyPath 'ListenOn'), ':(?<p>\d+)\s*$').Groups['p'].Value
$rankMetricsPort = [regex]::Match([string](Get-EtcValue -RelativePath $rankYamlPath -KeyPath 'MetricsListenAddr'), ':(?<p>\d+)"?\s*$').Groups['p'].Value

# DryRun 把一个 manifest 文件整份打成一个块(rank.yaml = Service + Deployment + PDB,redis-rank.yaml = 两个 Service + StatefulSet)。
# 按 --- 切成单份文档,再按 kind + 顶层 metadata.name 精确取(照 Select-RedisStatefulSetDocument):只按块筛选时,
# 块里别的文档带着同一个名字就能把断言带过去(删掉 ClusterIP Service redis-rank,headless 那份照样让"有 Service"成立)。
# 恰好 1 份才返回;-AllowMissing 时 0 份返回 $null;其余一律 throw。
function Select-RankManifestDocument {
    param(
        [Parameter(Mandatory = $true)][string]$Output,
        [Parameter(Mandatory = $true)][string]$Kind,
        [Parameter(Mandatory = $true)][string]$Name,
        [switch]$AllowMissing
    )
    $kindPattern = '(?m)^kind:[ \t]*{0}[ \t]*$' -f [regex]::Escape($Kind)
    $namePattern = '(?m)^  name:[ \t]*{0}[ \t]*$' -f [regex]::Escape($Name)
    $docs = @(foreach ($block in (Get-ManifestBlocks -Output $Output)) {
            foreach ($doc in (($block -replace "`r`n", "`n") -split '(?m)^---[ \t]*$')) {
                if ($doc -cmatch $kindPattern -and $doc -cmatch $namePattern) { $doc }
            }
        })
    if ($docs.Count -eq 0 -and $AllowMissing) { return $null }
    if ($docs.Count -ne 1) { throw "DryRun 输出里 $Kind $Name 应当恰好 1 份,实际 $($docs.Count) 份" }
    return $docs[0]
}

# 同一种切分,返回某个 kind 的全部单份文档(用来断言"不存在"时按内容筛,不靠名字)。
function Get-RankManifestDocumentsOfKind {
    param(
        [Parameter(Mandatory = $true)][string]$Output,
        [Parameter(Mandatory = $true)][string]$Kind
    )
    $kindPattern = '(?m)^kind:[ \t]*{0}[ \t]*$' -f [regex]::Escape($Kind)
    return @(foreach ($block in (Get-ManifestBlocks -Output $Output)) {
            foreach ($doc in (($block -replace "`r`n", "`n") -split '(?m)^---[ \t]*$')) {
                if ($doc -cmatch $kindPattern) { $doc }
            }
        })
}

Test-Case 'rank 部署形态:全局池 2 副本滚动 + PDB + 反亲和 + POD_IP;正规SQL迁移且gRPC / metrics端口同源' {
    Assert-True -Condition ($rankGrpcPort -match '^\d+$' -and $rankMetricsPort -match '^\d+$') -Because "夹具前提:$rankYamlPath 的 ListenOn / MetricsListenAddr 能解析出端口"
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    # rank 是 SQL 写者,是 StatefulSet:Pod 序号就是写者名册的槽位(docs/design/writer-roster-exhaustion-20261106.md §5.5)。
    $deploy = Select-RankManifestDocument -Output $guildInfraRun.Output -Kind 'StatefulSet' -Name 'rank'
    $svc = Select-RankManifestDocument -Output $guildInfraRun.Output -Kind 'Service' -Name 'rank'
    $pdb = Select-RankManifestDocument -Output $guildInfraRun.Output -Kind 'PodDisruptionBudget' -Name 'rank-pdb'
    Assert-Match -Text $deploy -Pattern '(?m)^  replicas: 2\s*$' -Because '单副本 = 全服排行榜是单点'
    # 同一序号同时只能有一个 Pod(两个会互相换代),所以不能先起新的:滚动一次换一个副本,另一个副本和 PDB 保住服务。
    Assert-Match -Text $deploy -Pattern '(?m)^  serviceName: rank\s*$' -Because 'StatefulSet 要 serviceName,用同名 Service'
    Assert-Match -Text $deploy -Pattern '(?m)^  podManagementPolicy: Parallel\s*$' -Because '起副本不按序号排队,一个副本卡住不挡别的'
    Assert-Match -Text $deploy -Pattern 'updateStrategy:\s+(?:type: RollingUpdate|\{type: RollingUpdate\})' -Because '模板变了自动滚动,不留 OnDelete'
    Assert-NotMatch -Text $deploy -Pattern $WriterMaxSurgeKeyPattern -Because 'StatefulSet 没有 maxSurge;写了说明还按 Deployment 理解'
    Assert-Match -Text $deploy -Pattern 'podAntiAffinity' -Because '两个副本不该落在同一个节点上'
    Assert-Match -Text $pdb -Pattern '(?m)^  minAvailable: 1\s*$' -Because 'PDB 必须写在主 manifest 里,至少留一个副本'
    Assert-Match -Text $deploy -Pattern 'name: POD_IP\s+valueFrom:\s+fieldRef:\s+(?:fieldPath: status\.podIP|\{fieldPath: status\.podIP\})' -Because 'ListenOn 是 0.0.0.0,注册进 etcd 的必须是 Pod IP(go/shared/domainhost)'
    Assert-Match -Text $deploy -Pattern ('(?:containerPort: {0}\s+name: grpc|\{{name: grpc,\s*containerPort: {0}\}})' -f $rankGrpcPort) -Because 'gRPC 容器端口 == 服务 yaml 的 ListenOn'
    # 现役 domainhost 在 metrics HTTP 端口注册 /healthz，SQL/资源尚未就绪时不启动该入口。
    Assert-Match -Text $deploy -Pattern 'readinessProbe:\s+httpGet: \{path: /healthz, port: metrics\}' -Because 'readiness 必须检查现役服务的健康入口'
    Assert-Match -Text $deploy -Pattern 'livenessProbe:\s+httpGet: \{path: /healthz, port: metrics\}' -Because 'liveness 必须检查现役服务的健康入口'
    Assert-Match -Text $svc -Pattern ('(?:port: {0}\s+targetPort: {0}|\{{name: grpc,\s*port: {0},\s*targetPort: {0}\}})' -f $rankGrpcPort) -Because 'Service rank 的 port / targetPort == 服务 yaml 的 ListenOn'
    Assert-Match -Text $deploy -Pattern ('(?:containerPort: {0}\s+name: metrics|\{{name: metrics,\s*containerPort: {0}\}})' -f $rankMetricsPort) -Because 'metrics 容器端口 == 服务 yaml 的 MetricsListenAddr'
    Assert-Match -Text $deploy -Pattern ('prometheus\.io/port: "{0}"' -f $rankMetricsPort) -Because '抓取注解 == 服务 yaml 的 MetricsListenAddr'
    Assert-Match -Text $deploy -Pattern 'image: registry\.invalid/test/mmorpg-rank:' -Because '镜像名 mmorpg-rank(与 go_svc_image.ps1 一致)'
    Assert-Match -Text $deploy -Pattern '- name: KAFKA_TOPIC_REPLICATION_FACTOR' -Because 'rank 可能先于 match 建出快照 topic,副本数必须拿部署级契约(脚本注入)'
    foreach ($doc in @($deploy, $svc, $pdb)) {
        Assert-NotMatch -Text $doc -Pattern '(?-i)__[A-Z][A-Z0-9_]*__|PLACEHOLDER_' -Because '占位必须全部替换'
    }
    $migration = Select-RankManifestDocument -Output $guildInfraRun.Output -Kind 'Job' -Name 'rank-migrate'
    Assert-Match -Text $migration -Pattern '"-migrate"' -Because 'SQL正规Job必须实际渲染'
    Assert-Match -Text $migration -Pattern 'name: MMORPG_RANK_SQL_DSN\s+valueFrom:\s+secretKeyRef: \{name: fixture-schema-permission, key: dsn, optional: false\}' -Because 'Job 的 DSN 和 MMORPG_SQL_SCHEMA_PRINCIPAL 出自同一个 schemaPermissionSecret'
    Assert-Match -Text $migration -Pattern 'name: MMORPG_SQL_SCHEMA_PRINCIPAL\s+valueFrom: \{secretKeyRef: \{name: fixture-schema-permission, key: principal, optional: false\}\}' -Because '主体和账号来自同一个 Secret'
    Assert-NotMatch -Text $migration -Pattern 'key: rank-sql-dsn|MMORPG_SQL_SCHEMA_DSN' -Because '不再用常驻账号,也不留没人读的变量'
}

Test-Case 'rank ConfigMap现役源:SQL权威、邮件奖励及分用途producer' {
    $source = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'go/rank/etc/rank.yaml') -Raw
    foreach ($pattern in @('DSNEnv: MMORPG_RANK_SQL_DSN','MaxOpenConns:','Backend:','MailRpc:','Producers:')) {
        Assert-Match -Text $source -Pattern $pattern -Because "SQL通用榜必须提供现役配置: $pattern"
    }
    Assert-NotMatch -Text $source -Pattern '(?m)^RankRedis:|(?m)^RatingConsumerGroup:' -Because '不能同时启动R2b旧评分写者'
}

Test-Case 'rank 迁移的DSN取schema主体，目录登记迁移门禁' {
    $manifest = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/rank-migrate.yaml') -Raw
    Assert-Match -Text $manifest -Pattern 'name: MMORPG_RANK_SQL_DSN\s+valueFrom:\s+secretKeyRef: \{name: PLACEHOLDER_SCHEMA_PERMISSION_SECRET, key: dsn, optional: false\}' -Because '迁移用 schema 账号,不用常驻账号'
    Assert-Match -Text $manifest -Pattern '"-migrate"' -Because '部署先迁结构再启动'
    $scriptText = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'tools/scripts/k8s_deploy.ps1') -Raw
    Assert-Match -Text $scriptText -Pattern 'rank = .*MigrateJob = "rank-migrate.yaml"' -Because 'rank必须经过统一迁移完成门禁'
}

Test-Case 'R2b 的 redis-rank 清单已删除,现役 SQL 排行不部署旧写榜存储' {
    # 2026-11-12 删除(docs/design/redis-cluster-all-domains-20261110.md §7「退役」):部署脚本早已不 apply 它,旧运维设计留在 leaderboard-system.md 的历史记录里。
    Assert-True -Condition (-not (Test-Path -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/infra/redis-rank.yaml'))) -Because 'legacy manifest is gone; rank only talks to SQL and RPC'
    $scriptText = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'tools/scripts/k8s_deploy.ps1') -Raw
    $manifestLine = [regex]::Match($scriptText,'(?m)^\s*\$infraManifests = @\([^\n]+').Value
    Assert-NotMatch -Text $manifestLine -Pattern 'redis-rank.yaml' -Because '现役SQL链不再启动第二套运行时'
}

Test-Case 'go_svc_image.ps1 与 k8s_deploy.ps1 的 rank 镜像名一致(否则发布的镜像与部署拉的镜像对不上)' {
    $imageScript = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'go_svc_image.ps1'))
    $deployScript = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1'))
    $imageName = [regex]::Match($imageScript, '(?m)^\s*rank\s*=\s*@\{[^}]*ImageName\s*=\s*"(?<n>[^"]+)"')
    $deployName = [regex]::Match($deployScript, '(?m)^\s*rank\s*=\s*@\{[^}]*ImageName\s*=\s*"(?<n>[^"]+)"')
    Assert-True -Condition ($imageName.Success -and $deployName.Success) -Because '两个脚本的服务表里都应当有 rank 条目'
    Assert-Equal -Expected 'mmorpg-rank' -Actual $deployName.Groups['n'].Value -Because 'k8s_deploy.ps1 的 rank 镜像名'
    Assert-Equal -Expected $deployName.Groups['n'].Value -Actual $imageName.Groups['n'].Value -Because 'ImageName 必须一致'
    $deployPort = [regex]::Match($deployScript, '(?m)^\s*rank\s*=\s*@\{[^}]*Port\s*=\s*(?<p>\d+)')
    $localScript = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'go_services.ps1'))
    $localPort = [regex]::Match($localScript, '(?m)^\s*rank\s*=\s*@\{[^}]*Port\s*=\s*(?<p>\d+)')
    Assert-Equal -Expected $rankGrpcPort -Actual $deployPort.Groups['p'].Value -Because 'k8s_deploy.ps1 目录里的 rank 端口 == 服务 yaml 的 ListenOn'
    Assert-Equal -Expected $rankGrpcPort -Actual $localPort.Groups['p'].Value -Because 'go_services.ps1 目录里的 rank 端口 == 服务 yaml 的 ListenOn'
}

Test-Case 'match-alerts.yaml:PrometheusRule 形状;规则引用的 match_* 指标都由 go/match/internal/metrics 注册;outcome 只用 pool.go 的成局结果常量' {
    $repo = Get-RepoRoot
    $alerts = [IO.File]::ReadAllText((Join-Path $repo 'deploy/k8s/match-alerts.yaml')) -replace "`r`n", "`n"
    Assert-Match -Text $alerts -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule(与 rank / mail 同一安装方式)'
    $metricsDir = Join-Path $repo 'go/match/internal/metrics'
    $sources = @(Get-ChildItem -LiteralPath $metricsDir -Filter '*.go' | Where-Object { $_.Name -notlike '*_test.go' } | ForEach-Object { [IO.File]::ReadAllText($_.FullName) }) -join "`n"
    $subsystem = [regex]::Match($sources, '(?m)^const subsystem = "(?<s>[a-z_]+)"')
    Assert-True -Condition ($subsystem.Success -and $subsystem.Groups['s'].Value -ceq 'match') -Because '指标前缀必须与实际注册源一致'
    $registered = @([regex]::Matches($sources, 'Name:\s*"(?<n>[a-z0-9_]+)"') | ForEach-Object { 'match_' + $_.Groups['n'].Value })
    $ruleCount = [regex]::Matches($alerts, '(?m)^\s+- alert: ').Count
    Assert-Equal -Expected 12 -Actual $ruleCount -Because '规则名单:MatchPoolsUnowned / MatchPoolRoundSlow / MatchPoolNoBattleNode / MatchPoolGatherSlotsFull / MatchBackgroundLoopStalled / MatchRankedSeasonNotOpened / MatchRankedSeasonNotFinished / MatchTransactionDeadlock / MatchFormationsStranded / MatchDeadlineAbortOverdue / MatchRetentionPurgeFailing / MatchRetentionBehind(后台循环活性、排位换季、保留期清理的形状与阈值在 loop_liveness_alerts_contract.tests.ps1)'
    # 只扫每条规则的 expr 段,不把 description 里的 SQL 表名(如 match_authority_ticket)误当成指标名;直方图在规则里以 _bucket / _sum / _count 出现,注册名不带后缀。
    $exprBlocks = @([regex]::Matches($alerts, '(?ms)^          expr: \|\n(?<e>.*?)(?=^          for:)') | ForEach-Object { $_.Groups['e'].Value })
    Assert-Equal -Expected $ruleCount -Actual $exprBlocks.Count -Because '每条规则都要能抽出 expr: | 段(否则说明缩进或字段顺序变了)'
    $referenced = @($exprBlocks | ForEach-Object { [regex]::Matches($_, '\bmatch_[a-z0-9_]+') } | ForEach-Object { $_.Value -replace '_(bucket|sum|count)$', '' } | Sort-Object -Unique)
    Assert-True -Condition ($referenced.Count -ge 1) -Because '告警必须实际引用 match 指标'
    foreach ($name in $referenced) {
        Assert-True -Condition ($registered -contains $name) -Because "告警指标 $name 必须由 go/match/internal/metrics 注册"
    }
    $poolGo = [IO.File]::ReadAllText((Join-Path $metricsDir 'pool.go'))
    foreach ($outcome in @([regex]::Matches($alerts, 'outcome="(?<o>[a-z_]+)"') | ForEach-Object { $_.Groups['o'].Value } | Sort-Object -Unique)) {
        Assert-Match -Text $poolGo -Pattern ('(?m)^\s*PoolClaim\w+\s*=\s*"{0}"' -f [regex]::Escape($outcome)) -Because "outcome=$outcome 必须是 pool.go 的成局结果常量"
    }
    foreach ($field in @('for:', 'severity:', 'summary:', 'description:')) {
        Assert-Equal -Expected $ruleCount -Actual ([regex]::Matches($alerts, ('(?m)^\s+{0}' -f [regex]::Escape($field))).Count) -Because "每条规则都要有 $field"
    }
}

Test-Case 'match-result-consumer-alerts.yaml:PrometheusRule 形状;规则名单钉死;引用的 match_* 指标都由 go/match/internal/metrics 注册;丢结果为 critical(r2-kc#1)' {
    $repo = Get-RepoRoot
    $alerts = [IO.File]::ReadAllText((Join-Path $repo 'deploy/k8s/match-result-consumer-alerts.yaml')) -replace "`r`n", "`n"
    Assert-Match -Text $alerts -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule(与 match-alerts.yaml 同一安装方式)'
    $metricsDir = Join-Path $repo 'go/match/internal/metrics'
    $sources = @(Get-ChildItem -LiteralPath $metricsDir -Filter '*.go' | Where-Object { $_.Name -notlike '*_test.go' } | ForEach-Object { [IO.File]::ReadAllText($_.FullName) }) -join "`n"
    $registered = @([regex]::Matches($sources, 'Name:\s*"(?<n>[a-z0-9_]+)"') | ForEach-Object { 'match_' + $_.Groups['n'].Value })
    $referenced = @([regex]::Matches($alerts, '\bmatch_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-True -Condition ($referenced.Count -ge 1) -Because '告警必须实际引用 match 指标'
    foreach ($name in $referenced) {
        Assert-True -Condition ($registered -contains $name) -Because "告警指标 $name 必须由 go/match/internal/metrics 注册"
    }
    $names = @([regex]::Matches($alerts, '(?m)^\s+- alert: (?<n>\S+)\s*$') | ForEach-Object { $_.Groups['n'].Value })
    Assert-Equal -Expected 'MatchResultConsumerLagging,MatchResultConsumerRetentionGap,MatchResultLagProbeBlind' -Actual ($names -join ',') -Because '规则名单钉死(积压不归零 / 保留期删掉未消费结果 / 探针失明)'
    foreach ($field in @('for:', 'severity:', 'summary:', 'description:')) {
        Assert-Equal -Expected $names.Count -Actual ([regex]::Matches($alerts, ('(?m)^\s+{0}' -f [regex]::Escape($field))).Count) -Because "每条规则都要有 $field"
    }
    $gap = [regex]::Match($alerts, '(?ms)^\s+- alert: MatchResultConsumerRetentionGap\s*\n(?<body>.*?)(?=^\s+- alert: |\z)')
    Assert-True -Condition $gap.Success -Because '丢结果规则必须存在'
    Assert-Match -Text $gap.Groups['body'].Value -Pattern '(?m)^\s+severity:\s*critical\s*$' -Because '保留期删掉未消费的对局结果 = 结果已丢,必须呼叫'
    # 积压不前进(2026-11-06 评审跟进):按「有积压的分区上已提交位点多久没动」判,不再按积压条数。
    $lagging = [regex]::Match($alerts, '(?ms)^\s+- alert: MatchResultConsumerLagging\s*\n(?<body>.*?)(?=^\s+- alert: |\z)')
    Assert-True -Condition $lagging.Success -Because '积压不前进规则必须存在'
    $laggingExpr = [regex]::Match($lagging.Groups['body'].Value, '(?ms)^\s+expr: \|\s*\n(?<e>.*?)^\s+for:').Groups['e'].Value
    Assert-Match -Text $laggingExpr -Pattern 'max\(match_result_consumer_commit_stall_seconds\) >= 900' -Because '高负载下逐条提交的消费者积压几乎从不为 0 而位点一直在前进,只能按位点停了多久判;按分区算,单个分区卡住也报'
    Assert-NotMatch -Text $laggingExpr -Pattern 'lag_messages' -Because '「合计积压 > 0 持续 15m」在高负载下误报,已废弃'
    $consumerGo = [IO.File]::ReadAllText((Join-Path $repo 'go/match/internal/kafka/result_consumer.go'))
    Assert-Match -Text $consumerGo -Pattern 'metrics\.SetResultConsumerCommitStall\(lag\.CommitStall\)' -Because '探针每轮成功都要把停滞时长写进告警引用的 gauge'
    Assert-Match -Text $consumerGo -Pattern 'cfg\.BindLagProbe\(done\)' -Because '探针 goroutine 要纳入关停 join(StopAndReport 等它退出)'
}

Test-Case 'data-service-audit-alerts.yaml:消费组卡住按「有积压的分区上已提交位点 15 分钟没动」判,不依赖新消息到达;停滞时长 gauge 由 go/data_service/internal/metrics 注册(排空框架残余第 7 条,2026-11-12)' {
    $repo = Get-RepoRoot
    $alerts = [IO.File]::ReadAllText((Join-Path $repo 'deploy/k8s/data-service-audit-alerts.yaml')) -replace "`r`n", "`n"
    $stalled = [regex]::Match($alerts, '(?ms)^\s+- alert: DataServiceAuditConsumerStalled\s*\n(?<body>.*?)(?=^\s+- alert: |\z)')
    Assert-True -Condition $stalled.Success -Because '消费组卡住规则必须存在'
    $expr = [regex]::Match($stalled.Groups['body'].Value, '(?ms)^\s+expr: \|\s*\n(?<e>.*?)^\s+for:').Groups['e'].Value
    Assert-Match -Text $expr -Pattern 'max by \(consumer\) \(data_service_kafka_consumer_commit_stall_seconds\) >= 900' -Because '按有积压的分区上已提交位点多久没动判'
    Assert-Match -Text $expr -Pattern 'max by \(consumer\) \(data_service_kafka_consumer_up\) == 1' -Because '只抓活着但不前进;反复停机由 DataServiceAuditConsumerStopped 报'
    Assert-NotMatch -Text $expr -Pattern 'messages_total|lag_messages' -Because '按积压条数或处理计数判,高负载下误报、低流量下漏报'
    $metricsGo = [IO.File]::ReadAllText((Join-Path $repo 'go/data_service/internal/metrics/metrics.go'))
    Assert-Match -Text $metricsGo -Pattern 'Name:\s*"kafka_consumer_commit_stall_seconds"' -Because '告警引用的停滞时长 gauge 必须由 data_service 注册'
    $probeGo = [IO.File]::ReadAllText((Join-Path $repo 'go/data_service/internal/kafka/lag_probe.go'))
    Assert-Match -Text $probeGo -Pattern 'kafkautil\.CommitStall\{\}' -Because '探针按有积压就计时的口径写,收不到新消息的分区卡住也要看得见'
    Assert-NotMatch -Text $probeGo -Pattern 'RequireArrivals' -Because '「只认位点停下之后新到的消息」的口径已去掉:安静分区卡住会看不见'
    # 去掉这个口径的前提:reader 模式提交失败交还已落库的记录时结束本代次、由下一代次立即重投,安静分区上不再挂着积压。
    $ownerGo = [IO.File]::ReadAllText((Join-Path $repo 'go/shared/kafkautil/group_lag.go'))
    $release = [regex]::Match($ownerGo, '(?ms)^func \(c \*BoundConsumerGroup\) releaseUncommitted\(.*?^}')
    Assert-True -Condition $release.Success -Because '交还逻辑必须存在'
    Assert-Match -Text $release.Value -Pattern 'restart = c\.generationCancel' -Because '交还已落库的记录要结束本代次,否则安静分区会一直挂着积压、提交停滞告警误报'
}

Test-Case 'guild-trial-result-consumer-alerts.yaml:PrometheusRule 形状;规则名单钉死;引用的 guild_trial_* 指标都由 go/guild/internal/logic 注册;按提交停滞判、丢结果为 critical;探针纳入关停 join(排空框架残余第 4 条)' {
    $repo = Get-RepoRoot
    $alerts = [IO.File]::ReadAllText((Join-Path $repo 'deploy/k8s/guild-trial-result-consumer-alerts.yaml')) -replace "`r`n", "`n"
    Assert-Match -Text $alerts -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule(与 match-result-consumer-alerts.yaml 同一安装方式)'
    $metricsGo = [IO.File]::ReadAllText((Join-Path $repo 'go/guild/internal/logic/trial_result_consumer_metrics.go'))
    Assert-Match -Text $metricsGo -Pattern 'Namespace:\s*"guild"' -Because '指标前缀 guild'
    Assert-Match -Text $metricsGo -Pattern 'Subsystem:\s*"trial"' -Because '指标前缀 guild_trial'
    $registered = @([regex]::Matches($metricsGo, 'Name:\s*"(?<n>[a-z0-9_]+)"') | ForEach-Object { 'guild_trial_' + $_.Groups['n'].Value })
    $referenced = @([regex]::Matches($alerts, '\bguild_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-True -Condition ($referenced.Count -ge 1) -Because '告警必须实际引用 guild 指标'
    foreach ($name in $referenced) {
        Assert-True -Condition ($registered -contains $name) -Because "告警指标 $name 必须由 go/guild/internal/logic/trial_result_consumer_metrics.go 注册"
    }
    $names = @([regex]::Matches($alerts, '(?m)^\s+- alert: (?<n>\S+)\s*$') | ForEach-Object { $_.Groups['n'].Value })
    Assert-Equal -Expected 'GuildTrialResultConsumerLagging,GuildTrialResultConsumerRetentionGap,GuildTrialResultLagProbeBlind' -Actual ($names -join ',') -Because '规则名单钉死(积压不前进 / 保留期删掉未消费结果 / 探针失明)'
    foreach ($field in @('for:', 'severity:', 'summary:', 'description:')) {
        Assert-Equal -Expected $names.Count -Actual ([regex]::Matches($alerts, ('(?m)^\s+{0}' -f [regex]::Escape($field))).Count) -Because "每条规则都要有 $field"
    }
    $gap = [regex]::Match($alerts, '(?ms)^\s+- alert: GuildTrialResultConsumerRetentionGap\s*\n(?<body>.*?)(?=^\s+- alert: |\z)')
    Assert-Match -Text $gap.Groups['body'].Value -Pattern '(?m)^\s+severity:\s*critical\s*$' -Because '保留期删掉未消费的历练结果 = 结果已丢,必须呼叫'
    $lagging = [regex]::Match($alerts, '(?ms)^\s+- alert: GuildTrialResultConsumerLagging\s*\n(?<body>.*?)(?=^\s+- alert: |\z)')
    $laggingExpr = [regex]::Match($lagging.Groups['body'].Value, '(?ms)^\s+expr: \|\s*\n(?<e>.*?)^\s+for:').Groups['e'].Value
    Assert-Match -Text $laggingExpr -Pattern 'max\(guild_trial_result_consumer_commit_stall_seconds\) >= 900' -Because '与 MatchResultConsumerLagging 同一判据:按有积压的分区上位点停了多久'
    Assert-NotMatch -Text $laggingExpr -Pattern 'lag_messages' -Because '「合计积压 > 0 持续 15m」在高负载下误报'
    Assert-Match -Text $metricsGo -Pattern 'guildTrialResultConsumerCommitStall\.Set\(lag\.CommitStall\.Seconds\(\)\)' -Because '探针每轮成功都要把停滞时长写进告警引用的 gauge'
    $consumerGo = [IO.File]::ReadAllText((Join-Path $repo 'go/guild/internal/kafka/trial_result_consumer.go'))
    Assert-Match -Text $consumerGo -Pattern 'kafkautil\.RunGroupLagProbe\(ctx, c\.cfg\.Brokers, trialResultLagProbeInterval' -Because '探针用共享的组 lag 探针(与 match 相同口径)'
    Assert-Match -Text $consumerGo -Pattern 'defer func\(\) \{ <-probeDone \}\(\)' -Because '探针 goroutine 要纳入关停 join(Run 返回前等它退出)'
    $guildGo = [IO.File]::ReadAllText((Join-Path $repo 'go/guild/guild.go'))
    Assert-Match -Text $guildGo -Pattern 'LagObserver:\s*logic\.TrialResultLagObserver\(\)' -Because '生产装配必须接上探针观察者,否则告警引用的指标没有序列(和一切正常长得一样)'
}

Test-Case 'kafka-bound-consumer-alerts.yaml:PrometheusRule 形状;规则名单钉死;引用的 kafka_bound_consumer_* 指标与 stage 取值都由 go/shared/kafkautil 定义;保留期丢失为 critical(排空框架残余第 3、8 条)' {
    $repo = Get-RepoRoot
    $alerts = [IO.File]::ReadAllText((Join-Path $repo 'deploy/k8s/kafka-bound-consumer-alerts.yaml')) -replace "`r`n", "`n"
    Assert-Match -Text $alerts -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule'
    $metricsGo = [IO.File]::ReadAllText((Join-Path $repo 'go/shared/kafkautil/bound_consumer_metrics.go'))
    $registered = @([regex]::Matches($metricsGo, 'Name:\s*"(?<n>kafka_bound_consumer_[a-z0-9_]+)"') | ForEach-Object { $_.Groups['n'].Value })
    $referenced = @([regex]::Matches($alerts, '\bkafka_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-True -Condition ($referenced.Count -ge 4) -Because '告警必须实际引用死信、重试、保留期丢失与 HOLD 指标'
    foreach ($name in $referenced) {
        Assert-True -Condition ($registered -contains $name) -Because "告警指标 $name 必须由 go/shared/kafkautil/bound_consumer_metrics.go 注册"
    }
    foreach ($stage in @([regex]::Matches($alerts, 'stage="(?<s>[a-z_]+)"') | ForEach-Object { $_.Groups['s'].Value } | Sort-Object -Unique)) {
        Assert-Match -Text $metricsGo -Pattern ('(?m)^\s*boundStage\w+\s*=\s*"{0}"' -f [regex]::Escape($stage)) -Because "stage=$stage 必须是 bound_consumer_metrics.go 的阶段常量"
    }
    $names = @([regex]::Matches($alerts, '(?m)^\s+- alert: (?<n>\S+)\s*$') | ForEach-Object { $_.Groups['n'].Value })
    Assert-Equal -Expected 'KafkaBoundConsumerDeadLettered,KafkaBoundConsumerDeadLetterWriteFailing,KafkaBoundConsumerRetentionLoss,KafkaBoundConsumerHold' -Actual ($names -join ',') -Because '规则名单钉死(转死信 / 死信写不进 / 保留期丢失 / HOLD)'
    foreach ($field in @('for:', 'severity:', 'summary:', 'description:')) {
        Assert-Equal -Expected $names.Count -Actual ([regex]::Matches($alerts, ('(?m)^\s+{0}' -f [regex]::Escape($field))).Count) -Because "每条规则都要有 $field"
    }
    $loss = [regex]::Match($alerts, '(?ms)^\s+- alert: KafkaBoundConsumerRetentionLoss\s*\n(?<body>.*?)(?=^\s+- alert: |\z)')
    Assert-Match -Text $loss.Groups['body'].Value -Pattern '(?m)^\s+severity:\s*critical\s*$' -Because '保留期删掉了本组还没处理的记录 = 数据已丢,必须呼叫'
    $writeFailing = [regex]::Match($alerts, '(?ms)^\s+- alert: KafkaBoundConsumerDeadLetterWriteFailing\s*\n(?<body>.*?)(?=^\s+- alert: |\z)')
    Assert-Match -Text $writeFailing.Groups['body'].Value -Pattern 'increase\(kafka_bound_consumer_retry_total\{stage="dead_letter"\}\[2m\]\)\) > 0\s*\n\s+for: 5m' -Because '死信写不进要连续失败才响:统计窗口(2 分钟)必须短于 for(5 分钟),否则一次瞬时失败会在窗口里留够久而触发'
    $deadLetterGo = [IO.File]::ReadAllText((Join-Path $repo 'go/shared/kafkautil/bound_consumer_dead_letter.go'))
    foreach ($cause in @('unprocessable', 'exhausted')) {
        Assert-Match -Text $deadLetterGo -Pattern ('DeadLetterCause\w+\s*=\s*"{0}"' -f $cause) -Because "死信原因 $cause 是告警 cause label 的取值"
    }
    $guildConsumerGo = [IO.File]::ReadAllText((Join-Path $repo 'go/guild/internal/kafka/trial_result_consumer.go'))
    Assert-Match -Text $guildConsumerGo -Pattern 'DeadLetter:\s*&kafkautil\.DeadLetterConfig\{Sink: sink, MaxAttempts: trialResultDeadLetterAttempts\}' -Because 'guild-trial 生产路径打开有界重试后转死信'
    $matchConsumerGo = [IO.File]::ReadAllText((Join-Path $repo 'go/match/internal/kafka/result_consumer.go'))
    Assert-NotMatch -Text $matchConsumerGo -Pattern 'DeadLetter:' -Because 'match 结果消费按负责人 2026-11-06 决定保留位点、人工处置,不开死信(cross-zone-matchmaking.md §13.4)'
}

Test-Case 'match-outcome-outbox-alerts.yaml:PrometheusRule 形状;规则名单钉死;只看个人结算首投(kind=first)最老一行的年龄;阈值与 scene 冻结常量同源(r2-v1#1 残余窗口)' {
    $repo = Get-RepoRoot
    $alerts = [IO.File]::ReadAllText((Join-Path $repo 'deploy/k8s/match-outcome-outbox-alerts.yaml')) -replace "`r`n", "`n"
    Assert-Match -Text $alerts -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule(与 match-alerts.yaml 同一安装方式)'
    $metricsDir = Join-Path $repo 'go/match/internal/metrics'
    $sources = @(Get-ChildItem -LiteralPath $metricsDir -Filter '*.go' | Where-Object { $_.Name -notlike '*_test.go' } | ForEach-Object { [IO.File]::ReadAllText($_.FullName) }) -join "`n"
    $registered = @([regex]::Matches($sources, 'Name:\s*"(?<n>[a-z0-9_]+)"') | ForEach-Object { 'match_' + $_.Groups['n'].Value })
    $referenced = @([regex]::Matches($alerts, '\bmatch_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-True -Condition ($referenced -contains 'match_outcome_outbox_oldest_pending_age_seconds') -Because '告警按最老待投年龄判'
    foreach ($name in $referenced) {
        Assert-True -Condition ($registered -contains $name) -Because "告警指标 $name 必须由 go/match/internal/metrics 注册"
    }
    # kind 只认首投:waiting 里有长期离线的玩家,年龄不代表积压。取值必须是 outcome_outbox.go 的封闭集合。
    $kinds = @([regex]::Matches($alerts, '\bkind="(?<k>[a-z_]+)"') | ForEach-Object { $_.Groups['k'].Value } | Sort-Object -Unique)
    Assert-Equal -Expected 'first' -Actual ($kinds -join ',') -Because '两条规则都只看还没进收件箱的个人结算(kind=first)'
    $outboxGo = [IO.File]::ReadAllText((Join-Path $repo 'go/match/internal/authority/outcome_outbox.go'))
    Assert-Match -Text $outboxGo -Pattern '(?m)^\s*OutboxKindFirst\s*=\s*"first"' -Because 'kind=first 必须是 authority.OutboxKindFirst(改名后告警静默失效)'
    $names = @([regex]::Matches($alerts, '(?m)^\s+- alert: (?<n>\S+)\s*$') | ForEach-Object { $_.Groups['n'].Value })
    Assert-Equal -Expected 'MatchSettlementInboxLagging,MatchSettlementInboxStalled,MatchOutcomeOutboxLoopStalled' -Actual ($names -join ',') -Because '规则名单钉死(首投落后于投递余量 / 逼近续冻上限 / 投递循环卡住;最后一条的式子由 loop_liveness_alerts_contract.tests.ps1 核对)'
    foreach ($field in @('for:', 'severity:', 'summary:', 'description:')) {
        Assert-Equal -Expected $names.Count -Actual ([regex]::Matches($alerts, ('(?m)^\s+{0}' -f [regex]::Escape($field))).Count) -Because "每条规则都要有 $field"
    }
    # 阈值与 scene 的冻结常量同源(turn-battle-gap-closure.md §11.2):冻结到期 = 截止 + 终局宽限 + 投递余量,
    # 续冻上限 = 到期后 kFreezeHoldCapMs。改了 scene 的常量,这里会逼着同步改告警阈值。
    $header = [IO.File]::ReadAllText((Join-Path $repo 'cpp/libs/services/scene/battle/system/player_battle.h'))
    $constantSeconds = {
        param([string]$Name)
        $m = [regex]::Match($header, ('static constexpr uint64_t {0} = (?<e>\d+ULL(?:\s*\*\s*\d+ULL)*);' -f [regex]::Escape($Name)))
        Assert-True -Condition $m.Success -Because "夹具前提:能从 player_battle.h 读到 $Name(形如 15ULL * 60ULL * 1000ULL)"
        $ms = [uint64]1
        foreach ($factor in ($m.Groups['e'].Value -split '\*')) { $ms = [uint64]($ms * [uint64]($factor.Trim() -replace 'ULL$', '')) }
        [uint64]($ms / 1000)
    }
    $deliveryMarginSec = & $constantSeconds 'kInboxSettlementDeliveryMarginMs'
    $holdCapSec = & $constantSeconds 'kFreezeHoldCapMs'
    $ruleOf = {
        param([string]$Name)
        $rule = [regex]::Match($alerts, ('(?ms)^\s+- alert: {0}\s*\n(?<body>.*?)(?=^\s+- alert: |\z)' -f [regex]::Escape($Name)))
        Assert-True -Condition $rule.Success -Because "$Name 必须存在"
        $rule.Groups['body'].Value
    }
    $thresholdOf = {
        param([string]$Body, [string]$Name)
        $m = [regex]::Match($Body, '(?m)^\s+max\(match_outcome_outbox_oldest_pending_age_seconds\{kind="first"\}\) > (?<t>\d+)\s*$')
        Assert-True -Condition $m.Success -Because "$Name 的表达式必须是 max(最老首投年龄) > 秒数:所有副本读同一份 SQL,某副本读失败留下的陈值只会让 max 偏保守"
        [uint64]$m.Groups['t'].Value
    }
    $lagging = & $ruleOf 'MatchSettlementInboxLagging'
    Assert-Match -Text $lagging -Pattern '(?m)^\s+severity:\s*warning\s*$' -Because '首投落后、玩家开始续冻是 warning(结算一到自动解冻)'
    $laggingSec = & $thresholdOf $lagging 'MatchSettlementInboxLagging'
    Assert-True -Condition ($laggingSec -le $deliveryMarginSec) -Because "warning 阈值 $laggingSec 秒不能超过收件箱投递余量 $deliveryMarginSec 秒:再晚,打满时限的局到期时结算还没到,scene 已经开始续冻"
    $stalled = & $ruleOf 'MatchSettlementInboxStalled'
    Assert-Match -Text $stalled -Pattern '(?m)^\s+severity:\s*critical\s*$' -Because '逼近续冻上限必须呼叫:到上限之后才到的结算按持有量夹紧消耗'
    $stalledSec = & $thresholdOf $stalled 'MatchSettlementInboxStalled'
    Assert-True -Condition ($stalledSec -gt $laggingSec) -Because 'critical 阈值必须高于 warning'
    Assert-True -Condition (($stalledSec + 600) -le $holdCapSec) -Because "critical 阈值 $stalledSec 秒离续冻上限 $holdCapSec 秒至少要留 10 分钟(告警链路约 3 分钟 + 改参数滚动或扩副本约 5 分钟 + 排空)"
}

Test-Case 'rank SQL指标与告警同源:确认提交与回放分开，奖励真实延迟及失败保旧，无Redis消费者真相' {
    $repo = Get-RepoRoot
    $alerts = [IO.File]::ReadAllText((Join-Path $repo 'deploy/k8s/rank-alerts.yaml')) -replace "`r`n", "`n"
    foreach ($svc in @(@{ Prefix = 'rank'; Path = 'go/rank/internal/metrics/metrics.go' })) {
        $metricsGo = [IO.File]::ReadAllText((Join-Path $repo $svc.Path))
        $subsystem = [regex]::Match($metricsGo, '(?m)^const subsystem = "(?<s>[a-z_]+)"')
        Assert-True -Condition ($subsystem.Success -and $subsystem.Groups['s'].Value -ceq $svc.Prefix) -Because '指标前缀必须与实际注册源一致'
        $registered = @([regex]::Matches($metricsGo, '(?m)^\s*Name:\s*"(?<n>[a-z0-9_]+)"') | ForEach-Object { $svc.Prefix + '_' + $_.Groups['n'].Value })
        $referenced = @([regex]::Matches($alerts, ('\b{0}_[a-z0-9_]+' -f $svc.Prefix)) | ForEach-Object { $_.Value } | Sort-Object -Unique)
        Assert-True -Condition ($referenced.Count -ge 1) -Because "告警必须实际引用 $($svc.Prefix) 指标"
        foreach ($name in $referenced) {
            Assert-True -Condition ($registered -contains $name) -Because "告警指标$name必须有实际注册者"
        }
    }
    Assert-NotMatch -Text $alerts -Pattern 'rank_last_consume_unixtime|rank_board_size|rank_read_total|out_of_range|malformed_version|gen_reset|RankConsumerStalled|RankBoardShrunk' -Because '现役SQL链不能告警已删除Redis消费者/版本表'
    $rankMetricsGo = [IO.File]::ReadAllText((Join-Path $repo 'go/rank/internal/metrics/metrics.go'))
    $outcomeOf = {
        param([string]$Const)
        $value = [regex]::Match($rankMetricsGo, ('(?m)^\s*{0}\s*=\s*"(?<v>[a-z_]+)"' -f $Const))
        Assert-True -Condition $value.Success -Because "实际指标必须定义$Const"
        return $value.Groups['v'].Value
    }
    $rule = {
        param([string]$Name)
        $m = [regex]::Match($alerts, ('(?m)^\s+- alert: {0}\s*\n(?<body>(?:^\s{{10,}}.*\n?)+)' -f [regex]::Escape($Name)))
        Assert-True -Condition $m.Success -Because "告警规则$Name必须存在"
        $body = $m.Groups['body'].Value
        $expr = [regex]::Match($body, '(?m)^\s+expr: \|\s*\n(?<e>(?:^\s{12,}\S.*\n?)+)').Groups['e'].Value
        $for = [regex]::Match($body, '(?m)^\s+for:\s*(?<f>\S+)\s*$').Groups['f'].Value
        Assert-True -Condition ($expr.Trim().Length -gt 0 -and $for.Length -gt 0) -Because "规则$Name必须有真实表达式和持续时间"
        return [pscustomobject]@{ Expr = $expr; For = $for }
    }
    $failing = & $rule 'RankWriteFailing'
    $errorOutcome = & $outcomeOf 'WriteError'
    Assert-Match -Text $failing.Expr -Pattern ('rank_write_total\{{outcome="{0}"\}}' -f [regex]::Escape($errorOutcome)) -Because '写失败只看最终error'
    Assert-Equal -Expected '10m' -Actual $failing.For -Because '持续失败才报，不把一次抖动当事故'
    Assert-NotMatch -Text $failing.Expr -Pattern 'replay|rejected|outcome=~' -Because '幂等回放和业务拒绝不能进入SQL故障告警'
    foreach ($name in @('RankRewardScanFailing', 'RankRewardDispatchFailing')) {
        $item = & $rule $name
        Assert-Equal -Expected '10m' -Actual $item.For -Because "${name}必须持续失败才报"
    }
    $scan = & $rule 'RankRewardScanFailing'
    Assert-Match -Text $scan.Expr -Pattern 'rank_reward_scan_total\{outcome="error"\}' -Because '查询错误独立告警，不能依赖旧Gauge判断可用'
    $dispatch = & $rule 'RankRewardDispatchFailing'
    foreach ($const in @('RewardError', 'RewardUnknown', 'RewardRejected')) {
        Assert-Match -Text $dispatch.Expr -Pattern ('outcome=~"[^"]*\b{0}\b[^"]*"' -f [regex]::Escape((& $outcomeOf $const))) -Because "投递失败必须包括$const"
    }
    Assert-NotMatch -Text $dispatch.Expr -Pattern 'delivered|busy' -Because '成功及被其它副本抢走不是投递故障'
    $delay = & $rule 'RankRewardOverdue'
    Assert-Match -Text $delay.Expr -Pattern 'max\(rank_reward_due_delay_seconds\) > 900' -Because '多副本真实到期延迟按max聚合'
    Assert-Equal -Expected '5m' -Actual $delay.For -Because '到期15分钟并持续5分钟才报'
    $invalid = & $rule 'RankRewardInvalidPayload'
    Assert-Equal -Expected '0m' -Actual $invalid.For -Because '坏持久原件出现一次即需人工调查'
    $parts = @($invalid.Expr -split '(?m)^[ \t]+or[ \t]*$' | ForEach-Object { $_.Trim() } | Where-Object { $_ })
    Assert-Equal -Expected 2 -Actual $parts.Count -Because '坏原件覆盖increase与首次抓取前增长两个窗口'
    foreach ($part in $parts) {
        Assert-Match -Text $part -Pattern ('rank_reward_dispatch_total\{{outcome="{0}"\}}' -f [regex]::Escape((& $outcomeOf 'RewardInvalid'))) -Because '两个窗口均只能选择invalid，不得告警所有成功请求'
    }
    Assert-Match -Text $invalid.Expr -Pattern 'and on\(instance\) \(time\(\) - process_start_time_seconds\) < 900' -Because '覆盖进程首次抓取前已增长'
    Assert-Match -Text $rankMetricsGo -Pattern 'dueDelay: prometheus.NewGaugeVec' -Because '首次成功扫描前不能发布伪造的0'
    # 放弃终态(2026-11-05):明确拒收且已过期或次数到顶,工作器不再投,出现一次就要人工核对重投。
    $abandoned = & $rule 'RankRewardAbandoned'
    Assert-Equal -Expected '0m' -Actual $abandoned.For -Because '奖励转放弃终态一次即需人工处理'
    $abandonedParts = @($abandoned.Expr -split '(?m)^[ \t]+or[ \t]*$' | ForEach-Object { $_.Trim() } | Where-Object { $_ })
    Assert-Equal -Expected 2 -Actual $abandonedParts.Count -Because '放弃同样覆盖increase与首次抓取前增长两个窗口'
    foreach ($part in $abandonedParts) {
        Assert-Match -Text $part -Pattern ('rank_reward_dispatch_total\{{outcome="{0}"\}}' -f [regex]::Escape((& $outcomeOf 'RewardAbandoned'))) -Because '两个窗口均只能选择abandoned'
    }
    Assert-Match -Text $abandoned.Expr -Pattern 'and on\(instance\) \(time\(\) - process_start_time_seconds\) < 900' -Because '覆盖进程首次抓取前已增长'
    Assert-NotMatch -Text $dispatch.Expr -Pattern 'abandoned' -Because '终态单独告警,不混进持续投递失败'
    Assert-NotMatch -Text $alerts -Pattern 'rating_snapshot|RatingSnapshot' -Because '评分快照已退役,榜的写入走全球权威库'
}

# ─────────────────────────────────────────────────────────────────
# 资产通道开关 + gRPC 口准入(BK8s 第二块:-AssetOps / -NetworkPolicies;docs/design/guild-phase2/90-consistency.md G-05,2026-10-16)
# ─────────────────────────────────────────────────────────────────
# 默认两个开关都关,产物与开关引入之前相同(只多「不粘滞」的删除行);打开时 guild / trade / scene 拿签名密钥、三份 NetworkPolicy 落地。
# 纯函数按 AST 抽出直接调用;DryRun 产物各起一次 zone-up(Deployment / Agones)与带全局 Go 服务的 infra-up,两个开关一起打开。
$assetOpFunctionNames = @('Assert-AssetOpSecretShape', 'Get-AssetOpConsistencyVerdict', 'Get-ManifestContainerPorts', 'New-GrpcAllowListNetworkPolicyYaml', 'Get-InjectedSecretFingerprint')
foreach ($assetOpFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($assetOpFunctionNames -contains $assetOpFnAst.Name) {
        Set-Item -Path "Function:script:$($assetOpFnAst.Name)" -Value $assetOpFnAst.Body.GetScriptBlock()
    }
}
foreach ($assetOpFnName in $assetOpFunctionNames) {
    if (-not (Test-Path "Function:$assetOpFnName")) { throw "k8s_deploy.ps1 缺少函数 $assetOpFnName(资产通道开关被删了?后续断言无意义)" }
}
$assetOpGuildSecret = 'contract-asset-op-guild-0123456789abcdef0123'
$assetOpTradeSecret = 'contract-asset-op-trade-0123456789abcdef0123'
$assetOpEnv = @{ MMORPG_ASSET_OP_SECRET_GUILD = $assetOpGuildSecret; MMORPG_ASSET_OP_SECRET_TRADE = $assetOpTradeSecret }
$assetOpBoth = @('-AssetOps', 'on', '-NetworkPolicies', 'on')
$assetZoneRun = Invoke-DeployDryRun -Arguments ($BaseArgs + $assetOpBoth) -Env $assetOpEnv
$assetAgonesRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SceneOrchestrator', 'agones', '-SkipGoSvc', '-SkipJavaSvc') + $assetOpBoth) -Env $assetOpEnv
$assetInfraEnv = @{}
foreach ($k in $BattleTestEnv.Keys) { $assetInfraEnv[$k] = $BattleTestEnv[$k] }
foreach ($k in $assetOpEnv.Keys) { $assetInfraEnv[$k] = $assetOpEnv[$k] }
$assetInfraRun = Invoke-DeployDryRun -Arguments ($guildInfraArgs + $assetOpBoth) -Env $assetInfraEnv
$tradeYamlTextForAssetOp = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/trade/etc/trade.yaml')) -replace "`r`n", "`n"

# 工作负载清单在 DryRun 输出里的位置(kind 行 + metadata.name 行唯一定位;找不到返回 -1)。按块开头的前几十个字符找不行:各 Deployment 开头相同。
function Get-WorkloadOffset {
    param([Parameter(Mandatory = $true)][string]$Output, [Parameter(Mandatory = $true)][string]$Kind, [Parameter(Mandatory = $true)][string]$Name)
    $m = [regex]::Match(($Output -replace "`r`n", "`n"), ('(?m)^kind: ' + $Kind + '[ \t]*\nmetadata:[ \t]*\n  name: ' + [regex]::Escape($Name) + '[ \t]*$'))
    if ($m.Success) { return $m.Index }
    return -1
}

# 去掉空行后比较(DryRun 采集里 CRLF here-string 的行间可能多出空行,与内容无关)。
function ConvertTo-NonBlankLines {
    param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$Text)
    return (@(($Text -replace "`r`n", "`n") -split "`n" | Where-Object { $_.Trim().Length -gt 0 } | ForEach-Object { $_.TrimEnd() }) -join "`n")
}

# NetworkPolicy 块 → 目标 app、对所有来源开放的端口、gRPC 口与放行名单(只认本脚本生成的两条 ingress 形状)。
function Get-GrpcAllowListShape {
    param([Parameter(Mandatory = $true)][string]$Block)
    $text = $Block -replace "`r`n", "`n"
    $target = [regex]::Match($text, '(?s)podSelector:\s*\n\s+matchExpressions:\s*\n\s+- key: app\s*\n\s+operator: In\s*\n\s+values: \[(?<v>[^\]]*)\]')
    $fromIndex = $text.IndexOf('    - from:')
    $ingressIndex = $text.IndexOf('  ingress:')
    $openText = if ($fromIndex -gt $ingressIndex -and $ingressIndex -ge 0) { $text.Substring($ingressIndex, $fromIndex - $ingressIndex) } else { '' }
    $open = @([regex]::Matches($openText, 'port: (\d+)') | ForEach-Object { [int]$_.Groups[1].Value } | Sort-Object)
    $grpc = [regex]::Match($text.Substring([Math]::Max(0, $fromIndex)), '(?s)values: \[(?<v>[^\]]*)\]\s*\n\s+ports:\s*\n\s+- protocol: TCP\s*\n\s+port: (?<p>\d+)')
    return [pscustomobject]@{
        TargetApps  = if ($target.Success) { @($target.Groups['v'].Value -split ',\s*') } else { @() }
        OpenPorts   = $open
        GrpcPort    = if ($grpc.Success) { [int]$grpc.Groups['p'].Value } else { 0 }
        AllowedApps = if ($grpc.Success) { @($grpc.Groups['v'].Value -split ',\s*') } else { @() }
    }
}

Test-Case '资产通道默认关:scene / guild / trade 不带签名密钥与指纹,不生成 NetworkPolicy,只删以前留下的同名 Secret 与策略;trade 的 AssetOp 仍是两行' {
    foreach ($out in @($devOut, $agonesOut, $guildInfraRun.Output)) {
        Assert-Match -Text $out -Pattern 'AssetOps: off NetworkPolicies: off' -Because '入口要打出两个开关的取值'
        Assert-NotMatch -Text $out -Pattern '(?m)^kind: NetworkPolicy' -Because '默认不生成准入策略'
        # DryRun 的 Secret 创建只有 apply 记录(不打印密钥 manifest);注释和删除旧 Secret 的记录不算创建。
        Assert-NotMatch -Text $out -Pattern '(?m)^\[dry-run\] kubectl apply\b[^\r\n]*# Secret asset-op-secret-' -Because '默认不建签名密钥 Secret'
    }
    $scene = Select-ManifestByName -Output $devOut -Name 'scene'
    $fleet = Select-ManifestByName -Output $agonesOut -Name 'scene'
    foreach ($block in @($scene, $fleet)) {
        Assert-NotMatch -Text $block -Pattern 'MMORPG_ASSET_OP_SECRET_(?:GUILD|TRADE)\b|asset-op-secret-(?:guild|trade)\b' -Because 'AssetOps off 只禁用 Guild/Trade 两条可选资产通道；必需的 MAIL、目录和SQL签名不受此开关控制'
    }
    Assert-Match -Text $devOut -Pattern 'kubectl delete networkpolicy scene-grpc-allowlist -n mmorpg-zone-contract-test --ignore-not-found' -Because '开关不粘滞:以前开过留下的策略要删'
    foreach ($secretName in @('asset-op-secret-guild', 'asset-op-secret-trade')) {
        Assert-Match -Text $devOut -Pattern ('kubectl delete secret ' + $secretName + ' -n mmorpg-zone-contract-test --ignore-not-found') -Because 'zone 里的验签密钥同样不粘滞'
        Assert-Match -Text $guildInfraRun.Output -Pattern ('kubectl delete secret ' + $secretName + ' -n contract-battle-infra --ignore-not-found') -Because 'infra 里的签名密钥同样不粘滞'
    }
    foreach ($policy in @('guild-grpc-allowlist', 'match-grpc-allowlist', 'chat-grpc-allowlist', 'friend-grpc-allowlist', 'trade-grpc-allowlist', 'mail-grpc-allowlist', 'rank-grpc-allowlist', 'payment-grpc-allowlist')) {
        Assert-Match -Text $guildInfraRun.Output -Pattern ('kubectl delete networkpolicy ' + $policy + ' -n contract-battle-infra --ignore-not-found') -Because 'infra 的准入策略同样不粘滞'
    }
    Assert-Match -Text $devOut -Pattern 'kubectl delete networkpolicy login-grpc-allowlist -n mmorpg-zone-contract-test --ignore-not-found' -Because 'zone 里 login 的准入策略同样不粘滞'
    foreach ($svc in @('guild', 'trade')) {
        # guild、trade 是 SQL 写者,是 StatefulSet。
        $deploy = @(Get-ManifestBlocks -Output $guildInfraRun.Output | Where-Object { $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch ('(?m)^  name: ' + $svc + '\s*$') }) | Select-Object -First 1
        Assert-True -Condition ($null -ne $deploy) -Because "infra-up 产物里应当有 $svc 的 StatefulSet"
        Assert-NotMatch -Text $deploy -Pattern '(?m)^\s*- name: MMORPG_ASSET_OP_SECRET_' -Because "$svc 关着时不注入签名密钥(manifest 也不许手写,Add-GoSvcSecretEnv 会拒)"
        Assert-NotMatch -Text $deploy -Pattern '(?m)^\s+mmorpg\.io/asset-op-secret-\w+-hash:|PLACEHOLDER_' -Because "$svc 关着时指纹占位整行删掉,Pod 模板与开关引入之前相同"
    }
    $tradeCm = Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-trade-config'
    $tradeEmbedded = Get-ConfigMapEmbeddedText -Block $tradeCm -FileName 'trade.yaml'
    Assert-Equal -Expected "AssetOp:`n  Enabled: false`n  SecretEnv: MMORPG_ASSET_OP_SECRET_TRADE" -Actual (ConvertTo-NonBlankLines -Text (Get-TopLevelYamlBlockText -Text $tradeEmbedded -Key 'AssetOp')) -Because 'trade 关着时只写 Enabled 与 SecretEnv 两行'
    Assert-Match -Text $tradeEmbedded -Pattern '(?m)^  WantedSkillBook:\r?\n    Enabled: false\s*$' -Because '资产通道关着时求购单也关着(求购单要求资产通道,开着会让 trade 拒启)'
    Assert-Match -Text $tradeEmbedded -Pattern '(?m)^TableDir: /generated/tables\s*$' -Because 'trade 的 TableDir 指镜像里的表目录'
}

Test-Case 'Assert-AssetOpSecretShape:未设置 / 含空白 / 短于 32 字节一律拒绝,报错点名变量、不回显值' {
    $cases = @(
        @{ Value = ''; Pattern = '未设置' }
        @{ Value = 'contract asset op 0123456789abcdef0123456'; Pattern = '空白' }
        @{ Value = "contract-asset-op-0123456789abcdef0123456`t"; Pattern = '空白' }
        @{ Value = ('x' * 31); Pattern = '< 32' }
    )
    foreach ($case in $cases) {
        $message = ''
        try { Assert-AssetOpSecretShape -EnvName 'MMORPG_ASSET_OP_SECRET_GUILD' -Value $case.Value } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern $case.Pattern -Because "形状不对必须拒绝:$($case.Pattern)"
        Assert-Match -Text $message -Pattern 'MMORPG_ASSET_OP_SECRET_GUILD' -Because '报错要点名变量'
        if ($case.Value.Length -gt 0) { Assert-True -Condition (-not $message.Contains($case.Value.Trim())) -Because '报错不得回显密钥' }
    }
    Assert-AssetOpSecretShape -EnvName 'MMORPG_ASSET_OP_SECRET_GUILD' -Value ('x' * 32)
}

Test-Case 'Get-AssetOpConsistencyVerdict:调用方没开恒放行;开着时 scene 必须拿同一把' {
    Assert-Equal -Expected 'ok' -Actual (Get-AssetOpConsistencyVerdict -CallerHash $null -SceneHash $null) -Because '两边都没开'
    Assert-Equal -Expected 'ok' -Actual (Get-AssetOpConsistencyVerdict -CallerHash '' -SceneHash 'abcdef012345') -Because '打开顺序:先给 scene 密钥,调用方再开'
    Assert-Equal -Expected 'scene-off-while-caller-on' -Actual (Get-AssetOpConsistencyVerdict -CallerHash 'abcdef012345' -SceneHash '') -Because '调用方开着而 scene 关:该 zone 的资产 RPC 全部被拒'
    Assert-Equal -Expected 'key-mismatch' -Actual (Get-AssetOpConsistencyVerdict -CallerHash 'abcdef012345' -SceneHash 'abcdef012346') -Because '密钥不是同一把'
    Assert-Equal -Expected 'ok' -Actual (Get-AssetOpConsistencyVerdict -CallerHash 'abcdef012345' -SceneHash 'abcdef012345') -Because '同一把密钥'
}

Test-Case 'New-GrpcAllowListNetworkPolicyYaml:逐个列端口(不用 endPort);gRPC 口不得同时对所有来源开放' {
    $yaml = New-GrpcAllowListNetworkPolicyYaml -PolicyName 'p' -TargetApps @('a') -GrpcPort 50300 -OpenTcpPorts @(9220, 9220) -AllowedApps @('x', 'y')
    Assert-NotMatch -Text $yaml -Pattern 'endPort' -Because '不支持 endPort 的网络插件只认起始端口,会把其余端口全拦掉'
    $shape = Get-GrpcAllowListShape -Block $yaml
    Assert-Equal -Expected '9220' -Actual ($shape.OpenPorts -join ',') -Because '开放端口去重'
    Assert-Equal -Expected 50300 -Actual $shape.GrpcPort -Because 'gRPC 口单独一条'
    Assert-Equal -Expected 'x,y' -Actual ($shape.AllowedApps -join ',') -Because '放行名单原样写出'
    Assert-Match -Text $yaml -Pattern '- namespaceSelector: \{\}\s*\n\s+podSelector:' -Because '调用方分布在 infra 与各 zone namespace,两个选择器写在同一项里 = 任意 namespace 的这些 Pod'
    $message = ''
    try { $null = New-GrpcAllowListNetworkPolicyYaml -PolicyName 'p' -TargetApps @('a') -GrpcPort 50300 -OpenTcpPorts @(50300) -AllowedApps @('x') } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern '形同虚设' -Because 'gRPC 口出现在开放端口里必须拒绝'
    $ports = Get-ManifestContainerPorts -ManifestContent "ports:`n  - containerPort: 50300`n    name: grpc`n  - name: rpc`n    containerPort: 20000`n`t`t- containerPort: 9220`r`n"
    Assert-Equal -Expected '9220,20000,50300' -Actual ($ports -join ',') -Because 'containerPort 不论写在列表项首行还是第二行、制表符缩进或 CRLF 都要认出来'
}

Test-Case 'Get-ManifestContainerPorts:内联映射顺序不影响端口，离开ports后不读取env载荷' {
    $yaml = @'
containers:
  - name: guild
    ports:
      - {name: grpc, containerPort: 50300}
      - {containerPort: 9220, name: metrics}
    env:
      - name: NOTE
        value: "containerPort: 12345"
  - name: sidecar
    ports:
    - containerPort: 20000
      name: rpc
    - containerPort: 50300
      name: repeated
'@
    Assert-Equal -Expected '9220,20000,50300' -Actual ((Get-ManifestContainerPorts -ManifestContent $yaml) -join ',') -Because '实际模板的flow/block端口均须进入准入策略，env文字不能放开额外端口'
}

Test-Case 'Get-ManifestContainerPorts:越界、重复内联键与不支持形状必须明确拒绝' {
    foreach ($item in @('  - {name: grpc, containerPort: 0}', '  - {containerPort: 65536}', '  - {containerPort: 50300, containerPort: 9220}', '  - {containerPort: 50300, containerPort: bad}', '  - {"containerPort": 50300}', '  - {containerPort: "50300"}', '  - {containerPort: 50300,', '  - containerPort: invalid')) {
        $message = ''
        try { $null = Get-ManifestContainerPorts -ManifestContent ("ports:`n" + $item) } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern 'containerPort' -Because '不能静默遗漏端口后继续生成准入策略'
    }
    $message = ''
    try { $null = Get-ManifestContainerPorts -ManifestContent 'ports: [{name: grpc, containerPort: 50300}]' } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern 'containerPort' -Because '不支持整行内联列表时必须明确拒绝'
}

Test-Case '-AssetOps on 的组合与密钥校验都在任何写操作之前拒绝,报错不回显密钥' {
    $noPolicy = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-AssetOps', 'on')) -Env $assetOpEnv
    Assert-True -Condition ($noPolicy.ExitCode -ne 0) -Because '资产通道打开而 scene 的 gRPC 口不设防必须拒绝'
    Assert-Match -Text $noPolicy.Output -Pattern '-NetworkPolicies on' -Because '报错要说明缺哪个开关'
    $missing = Invoke-DeployDryRun -Arguments ($BaseArgs + $assetOpBoth)
    Assert-True -Condition ($missing.ExitCode -ne 0) -Because '没注入签名密钥必须拒绝(各档位都没有回落值)'
    Assert-Match -Text $missing.Output -Pattern 'MMORPG_ASSET_OP_SECRET_GUILD' -Because '报错要点名变量'
    $sameValue = 'contract-asset-op-same-0123456789abcdef01234'
    $same = Invoke-DeployDryRun -Arguments ($BaseArgs + $assetOpBoth) -Env @{ MMORPG_ASSET_OP_SECRET_GUILD = $sameValue; MMORPG_ASSET_OP_SECRET_TRADE = $sameValue }
    Assert-True -Condition ($same.ExitCode -ne 0) -Because '两个调用方共用一把密钥必须拒绝'
    Assert-Match -Text $same.Output -Pattern 'MMORPG_ASSET_OP_SECRET_TRADE' -Because '报错点名两个变量'
    $reuse = Invoke-DeployDryRun -Arguments ($BaseArgs + $assetOpBoth) -Env @{ MMORPG_GATE_TOKEN_SECRET = $assetOpGuildSecret; MMORPG_ASSET_OP_SECRET_GUILD = $assetOpGuildSecret; MMORPG_ASSET_OP_SECRET_TRADE = $assetOpTradeSecret }
    Assert-True -Condition ($reuse.ExitCode -ne 0) -Because '与其它口令复用必须拒绝'
    Assert-Match -Text $reuse.Output -Pattern 'MMORPG_GATE_TOKEN_SECRET' -Because '报错点名被复用的那一把'
    foreach ($run in @($noPolicy, $missing, $same, $reuse)) {
        Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '组合校验与密钥解析先于任何写操作,不留半截部署'
    }
    foreach ($run in @($same, $reuse)) {
        Assert-True -Condition (-not $run.Output.Contains('0123456789abcdef0123')) -Because '报错不得回显密钥'
    }
}

Test-Case 'zone-up -AssetOps on:scene(Deployment 与 Fleet)经 secretKeyRef 拿两把验签密钥、带指纹;Secret 与准入策略先于 scene;gate 不带' {
    Assert-Equal -Expected 0 -Actual $assetZoneRun.ExitCode -Because "zone-up 打开两个开关必须成功。输出: $($assetZoneRun.Output)"
    Assert-Equal -Expected 0 -Actual $assetAgonesRun.ExitCode -Because "Agones 形态打开两个开关必须成功。输出: $($assetAgonesRun.Output)"
    $guildHash = Get-InjectedSecretFingerprint -SecretName 'asset-op-secret-guild' -Value $assetOpGuildSecret
    $tradeHash = Get-InjectedSecretFingerprint -SecretName 'asset-op-secret-trade' -Value $assetOpTradeSecret
    foreach ($pair in @(@{ Run = $assetZoneRun; Kind = 'Deployment' }, @{ Run = $assetAgonesRun; Kind = 'Fleet' })) {
        $out = $pair.Run.Output -replace "`r`n", "`n"
        $scene = Select-ManifestByName -Output $out -Name 'scene'
        $sceneAt = Get-WorkloadOffset -Output $out -Kind $pair.Kind -Name 'scene'
        Assert-True -Condition ($sceneAt -ge 0) -Because '夹具前提:找得到 scene 工作负载'
        Assert-Match -Text $scene -Pattern ('(?m)^kind: ' + $pair.Kind) -Because "要核对的是 scene 的 $($pair.Kind)"
        foreach ($caller in @(@{ Env = 'MMORPG_ASSET_OP_SECRET_GUILD'; Secret = 'asset-op-secret-guild'; Hash = $guildHash }, @{ Env = 'MMORPG_ASSET_OP_SECRET_TRADE'; Secret = 'asset-op-secret-trade'; Hash = $tradeHash })) {
            Assert-Match -Text $scene -Pattern ('- name: ' + $caller.Env + '\s+valueFrom:\s+secretKeyRef:\s+name: ' + $caller.Secret + '\s+key: secret\s*\r?\n') -Because "scene 验签要 $($caller.Env),只经 Secret 注入、不写 optional"
            Assert-Match -Text $scene -Pattern ('mmorpg\.io/' + $caller.Secret + '-hash: "' + $caller.Hash + '"') -Because '指纹与调用方同一算法、同一域分隔,换密钥即滚动、跨命令可核对'
            $secretAt = $out.IndexOf("# Secret $($caller.Secret) (key secret; value hidden)")
            Assert-True -Condition ($secretAt -ge 0 -and $secretAt -lt $sceneAt) -Because 'secretKeyRef 不是 optional,Secret 必须先于 scene 落地'
        }
        $policyAt = $out.IndexOf('name: scene-grpc-allowlist')
        Assert-True -Condition ($policyAt -ge 0 -and $policyAt -lt $sceneAt) -Because '准入策略先到,新 scene Pod 从第一秒起受保护'
        Assert-True -Condition (-not $out.Contains($assetOpGuildSecret) -and -not $out.Contains($assetOpTradeSecret)) -Because '密钥值绝不进产物'
        Assert-NotMatch -Text $out -Pattern 'kubectl delete (secret asset-op-secret-|networkpolicy scene-grpc-allowlist)' -Because '开着时不删自己要用的 Secret 与策略'
    }
    $gate = Select-ManifestByName -Output $assetZoneRun.Output -Name 'gate'
    Assert-NotMatch -Text $gate -Pattern 'MMORPG_ASSET_OP_SECRET_|asset-op-secret' -Because '只有 scene 验签,gate 不该拿资产密钥'
}

Test-Case 'scene 的 gRPC 口准入:目标 = 三种 scene 池,放行名单逐字钉住,开放端口覆盖 scene 清单(Deployment 与 Fleet)声明的其它全部端口' {
    $policy = Select-ManifestByName -Output $assetZoneRun.Output -Name 'scene-grpc-allowlist'
    Assert-True -Condition ($null -ne $policy) -Because '打开时 zone 里要有 scene-grpc-allowlist'
    $shape = Get-GrpcAllowListShape -Block $policy
    Assert-Equal -Expected 'scene,scene-world,scene-instance' -Actual ($shape.TargetApps -join ',') -Because 'legacy 单池与拆分两池都要被选中'
    Assert-Equal -Expected 'scene-manager,match,player-inbox,guild,trade,mail,data-service,match-canary,guild-canary,trade-canary,mail-canary' -Actual ($shape.AllowedApps -join ',') -Because '调用方名单(k8s_deploy.ps1 $script:GrpcAllowLists 注释里的调用点),后面固定补上能起金丝雀的调用方的 <app>-canary(Get-ReleaseTrackAppLabels);增删要同时改这里'
    $scene = Select-ManifestByName -Output $devOut -Name 'scene'
    $grpcDeclared = [regex]::Match($scene, 'containerPort: (?<p>\d+)\s+name: grpc')
    Assert-True -Condition $grpcDeclared.Success -Because '夹具前提:scene Deployment 声明了 grpc 口'
    Assert-Equal -Expected ([int]$grpcDeclared.Groups['p'].Value) -Actual $shape.GrpcPort -Because '受保护的必须是 scene 真正监听的 gRPC 口'
    $fleet = Select-ManifestByName -Output $agonesOut -Name 'scene'
    $declared = @(Get-ManifestContainerPorts -ManifestContent ($scene + "`n" + $fleet) | Where-Object { $_ -ne $shape.GrpcPort })
    Assert-Equal -Expected ($declared -join ',') -Actual ($shape.OpenPorts -join ',') -Because '清单里声明的其它端口(节点口、日志 sidecar)都得对所有来源开放,漏一个就断(gate ↔ scene 走节点口)'
}

Test-Case 'infra-up -AssetOps on:guild / trade 各自只拿自己那把密钥、带指纹、ConfigMap 打开通道(trade 整块搬运);guild / match 的准入策略名单逐字钉住、开放端口覆盖清单' {
    Assert-Equal -Expected 0 -Actual $assetInfraRun.ExitCode -Because "infra-up 打开两个开关必须成功。输出: $($assetInfraRun.Output)"
    $out = $assetInfraRun.Output -replace "`r`n", "`n"
    $specs = @(
        @{ Svc = 'guild'; Env = 'MMORPG_ASSET_OP_SECRET_GUILD'; Other = 'MMORPG_ASSET_OP_SECRET_TRADE'; Secret = 'asset-op-secret-guild'; Value = $assetOpGuildSecret }
        @{ Svc = 'trade'; Env = 'MMORPG_ASSET_OP_SECRET_TRADE'; Other = 'MMORPG_ASSET_OP_SECRET_GUILD'; Secret = 'asset-op-secret-trade'; Value = $assetOpTradeSecret }
    )
    foreach ($spec in $specs) {
        # guild、trade 是 SQL 写者,是 StatefulSet。
        $deploy = @(Get-ManifestBlocks -Output $out | Where-Object { $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch ('(?m)^  name: ' + $spec.Svc + '\s*$') }) | Select-Object -First 1
        Assert-True -Condition ($null -ne $deploy) -Because "infra-up 产物里应当有 $($spec.Svc) 的 StatefulSet"
        $envPattern = if ($spec.Svc -eq 'guild') {
            '- name: ' + $spec.Env + '\s+valueFrom:\s+secretKeyRef: \{name: ' + $spec.Secret + ', key: secret, optional: false\}'
        } else {
            '- name: ' + $spec.Env + '\s+valueFrom:\s+secretKeyRef:\s+name: ' + $spec.Secret + '\s+key: secret\s*\r?\n'
        }
        Assert-Match -Text $deploy -Pattern $envPattern -Because "$($spec.Svc) 签名密钥只经本域Secret注入，inline显式optional:false与block缺省同样必须存在"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($deploy, 'name: ' + $spec.Env).Count) -Because '只能注入一份'
        Assert-NotMatch -Text $deploy -Pattern ('(?m)^\s*- name: ' + $spec.Other) -Because '每个调用方只拿自己那把(不变量 I6)'
        $hash = Get-InjectedSecretFingerprint -SecretName $spec.Secret -Value $spec.Value
        Assert-Match -Text $deploy -Pattern ('mmorpg\.io/' + $spec.Secret + '-hash: "' + $hash + '"') -Because '指纹与 scene 一侧同一算法,跨命令核对靠它'
        Assert-NotMatch -Text $deploy -Pattern 'PLACEHOLDER_' -Because '占位必须全部替换'
        $secretAt = $out.IndexOf("# Secret $($spec.Secret) (key secret; value hidden)")
        $workloadAt = Get-WorkloadOffset -Output $out -Kind 'StatefulSet' -Name $spec.Svc
        Assert-True -Condition ($secretAt -ge 0 -and $workloadAt -ge 0 -and $secretAt -lt $workloadAt) -Because 'Secret 必须先于引用它的 StatefulSet'
    }
    Assert-True -Condition (-not $out.Contains($assetOpGuildSecret) -and -not $out.Contains($assetOpTradeSecret)) -Because '密钥值绝不进产物'
    $guildEmbedded = Get-ConfigMapEmbeddedText -Block (Select-ManifestByName -Output $out -Name 'go-svc-guild-config') -FileName 'guild.yaml'
    $expectedGuild = (Get-TopLevelYamlBlockText -Text $guildYamlText -Key 'AssetOp') -replace '(?m)^  Enabled:.*$', '  Enabled: true'
    Assert-Equal -Expected (ConvertTo-NonBlankLines -Text $expectedGuild) -Actual (ConvertTo-NonBlankLines -Text (Get-TopLevelYamlBlockText -Text $guildEmbedded -Key 'AssetOp')) -Because 'guild 打开:整块原样,第一层 Enabled 改 true(Wake 子块的 Enabled 不动)'
    $tradeEmbedded = Get-ConfigMapEmbeddedText -Block (Select-ManifestByName -Output $out -Name 'go-svc-trade-config') -FileName 'trade.yaml'
    $expectedTrade = (Get-TopLevelYamlBlockText -Text $tradeYamlTextForAssetOp -Key 'AssetOp') -replace '(?m)^  Enabled:.*$', '  Enabled: true'
    Assert-Equal -Expected (ConvertTo-NonBlankLines -Text $expectedTrade) -Actual (ConvertTo-NonBlankLines -Text (Get-TopLevelYamlBlockText -Text $tradeEmbedded -Key 'AssetOp')) -Because 'trade 打开:落地恢复与 Cleanup* 键连同 Enabled=true 一起进 ConfigMap(go/trade/etc/trade.yaml 注释)'
    Assert-Match -Text $tradeEmbedded -Pattern '(?m)^  SecretEnv: MMORPG_ASSET_OP_SECRET_TRADE\s*$' -Because 'SecretEnv 必须是部署侧注入的变量名'
    Assert-Match -Text $tradeEmbedded -Pattern '(?m)^  Scope: global\s*$' -Because '资产通道打开时 Market.Scope 只能是 global,镜像出 zone 的话 trade 的 config.Validate 拒启'
    Assert-Match -Text $tradeEmbedded -Pattern '(?m)^  WantedSkillBook:\r?\n    Enabled: true\s*$' -Because '负责人 2026-11-27 定:资产通道打开时悬赏求书求购单一起打开(skill-book-wanted-order-trade-escrow.md §11.2 批 C)'
    Assert-Match -Text $tradeEmbedded -Pattern '(?m)^TableDir: /generated/tables\s*$' -Because '求购单读 Skill / SkillScrollCraft,TableDir 指镜像里的表目录'
    $policies = @(
        # data-service 是协调者(PrepareRoleFreeze、ApplyRoleFence),mail 读玩家所在的帮(GuildRpc)。
        # 名单后面固定补上能起金丝雀的调用方的 <app>-canary(发布轨道设计 §5.3,Get-ReleaseTrackAppLabels)。
        @{ Name = 'guild-grpc-allowlist'; Svc = 'guild'; Allowed = 'client-rpc-router,data-service,mail,match,client-rpc-router-canary,mail-canary,match-canary'; Port = 50300 }
        # battle 提交战斗结果(MatchInternal.CommitBattleOutcome);金丝雀 battle 池是 app: battle-canary。
        @{ Name = 'match-grpc-allowlist'; Svc = 'match'; Allowed = 'client-rpc-router,guild,gate,data-service,scene,scene-world,scene-instance,battle,gm-admin,client-rpc-router-canary,guild-canary,battle-canary'; Port = 50500 }
        # 其余收玩家会话身份的全局服务(docs/design/gate-online-identity.md §10.2)。friend / trade / mail 是角色护栏参与者,协调者 data-service 要进得来;
        # rank 给 mail 发榜单奖励,match 给 mail 投群仙问道赛领奖邮件,scene 在战斗掉落放不下时改投邮件;match 结算后向 rank 上报评分。
        # match 拨 friend(下战书前查拉黑与好友)、chat(全服系统播报)、guild(纯帮会对阵的帮派归属):江湖生死状一期,2026-11-26 补。
        # guild 拨 friend:发追杀令之前查双方是不是好友(2026-12-25 补)。
        # scene 拨 friend:送好友外观赠礼之前查 7 天互为好友与拉黑(fair-monetization-v2-asset-seams.md §2.5;2026-12-21 补)。
        @{ Name = 'chat-grpc-allowlist'; Svc = 'chat'; Allowed = 'client-rpc-router,match,client-rpc-router-canary,match-canary'; Port = 50700 }
        @{ Name = 'friend-grpc-allowlist'; Svc = 'friend'; Allowed = 'client-rpc-router,data-service,match,guild,scene,scene-world,scene-instance,client-rpc-router-canary,match-canary,guild-canary'; Port = 50400 }
        @{ Name = 'trade-grpc-allowlist'; Svc = 'trade'; Allowed = 'client-rpc-router,data-service,gm-admin,client-rpc-router-canary'; Port = 50800 }
        @{ Name = 'mail-grpc-allowlist'; Svc = 'mail'; Allowed = 'client-rpc-router,data-service,rank,match,scene,scene-world,scene-instance,gm-admin,client-rpc-router-canary,rank-canary,match-canary'; Port = 50900 }
        @{ Name = 'rank-grpc-allowlist'; Svc = 'rank'; Allowed = 'client-rpc-router,match,gm-admin,client-rpc-router-canary,match-canary'; Port = 51100 }
        # payment 只收客户端请求(gate → 路由服)。渠道回调口与指标口算「清单里声明的其它端口」,对所有来源开放:回调来自集群外的负载均衡。
        # 它不提供金丝雀副本(不在 $script:CanaryReadyGoSvcs 里),策略只选中它自己。
        @{ Name = 'payment-grpc-allowlist'; Svc = 'payment'; Allowed = 'client-rpc-router,client-rpc-router-canary'; Port = 51200; NoCanary = $true }
    )
    foreach ($p in $policies) {
        $policy = Select-ManifestByName -Output $out -Name $p.Name
        Assert-True -Condition ($null -ne $policy) -Because "打开时 infra 里要有 $($p.Name)"
        $shape = Get-GrpcAllowListShape -Block $policy
        $expectedTargets = if ($p.NoCanary) { $p.Svc } else { "$($p.Svc),$($p.Svc)-canary" }
        Assert-Equal -Expected $expectedTargets -Actual ($shape.TargetApps -join ',') -Because '策略只选中本服务和它的金丝雀副本(能起金丝雀的才有)'
        Assert-Equal -Expected $p.Allowed -Actual ($shape.AllowedApps -join ',') -Because "$($p.Svc) 的 gRPC 调用方名单;增删要同时改这里"
        Assert-Equal -Expected $p.Port -Actual $shape.GrpcPort -Because 'gRPC 口取 $GoSvcCatalogue 的 Port'
        $manifest = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) "deploy/k8s/manifests/go-svc/$($p.Svc).yaml"))
        $declared = @(Get-ManifestContainerPorts -ManifestContent $manifest | Where-Object { $_ -ne $p.Port })
        Assert-Equal -Expected ($declared -join ',') -Actual ($shape.OpenPorts -join ',') -Because '清单里声明的其它端口(metrics)要对所有来源开放'
        $policyAt = $out.IndexOf("name: $($p.Name)")
        # 这几个服务都是 SQL 写者,是 StatefulSet。
        $deployAt = Get-WorkloadOffset -Output $out -Kind 'StatefulSet' -Name $p.Svc
        Assert-True -Condition ($policyAt -ge 0 -and $deployAt -ge 0 -and $policyAt -lt $deployAt) -Because '策略先于 StatefulSet'
    }
}

# ── 内容安全 content-guard(docs/design/rename-and-content-safety.md §6)──
Test-Case 'content-guard:目录、镜像名、清单端口对得上;dev 档 ConfigMap 镜像服务 yaml、不要求词库;非 dev 档缺省要求词库' {
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    $deployScript = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'tools/scripts/k8s_deploy.ps1'))
    $imageScript = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'tools/scripts/go_svc_image.ps1'))
    $entryPattern = '(?m)^\s*"content-guard"\s*=\s*@\{[^}]*ImageName\s*=\s*"(?<n>[^"]+)"'
    $deployName = [regex]::Match($deployScript, $entryPattern)
    $imageName = [regex]::Match($imageScript, $entryPattern)
    Assert-True -Condition ($deployName.Success -and $imageName.Success) -Because '部署目录与镜像目录都要有 content-guard 条目'
    Assert-Equal -Expected $deployName.Groups['n'].Value -Actual $imageName.Groups['n'].Value -Because 'ImageName 必须一致,否则 infra-up 拉不到镜像'

    $config = Select-ManifestByName -Output $guildInfraRun.Output -Name 'go-svc-content-guard-config'
    Assert-True -Condition ($null -ne $config) -Because 'infra-up 产物里应当有 go-svc-content-guard-config'
    $embedded = Get-ConfigMapEmbeddedText -Block $config -FileName 'content_guard.yaml'
    $serviceYaml = 'go/content_guard/etc/content_guard.yaml'
    foreach ($key in @('Name', 'Timeout', 'LeaseTTL', 'MaxTextBytes', 'Mode', 'RequireLexicon')) {
        $value = Get-EtcValue -RelativePath $serviceYaml -KeyPath $key
        Assert-Match -Text $embedded -Pattern ("(?m)^{0}: {1}\s*$" -f $key, [regex]::Escape($value)) -Because "dev 档的 $key 只从服务 yaml 取,不在部署脚本里另写一份"
    }
    Assert-Match -Text $embedded -Pattern ("(?m)^  Key: {0}\s*$" -f [regex]::Escape((Get-EtcValue -RelativePath $serviceYaml -KeyPath 'Etcd.Key'))) -Because 'Go 调用方按这个发现键找它,K8s 上不能留空'
    Assert-Match -Text $embedded -Pattern '(?m)^ListenOn: 0\.0\.0\.0:50250\s*$' -Because '端口与目录、清单、服务 yaml 一致'
    Assert-Match -Text $embedded -Pattern '(?m)^MetricsListenAddr: ":9290"\s*$' -Because '指标口与清单的 metrics 端口、就绪探针一致'
    Assert-Match -Text $embedded -Pattern '(?m)^      - /content_guard\.ContentGuard/CheckText\s*$' -Because 'Stat 内容屏蔽必带:缺了服务拒启,带错了玩家的聊天原文会进日志'
    Assert-Match -Text $embedded -Pattern '(?m)^      - /content_guard\.ContentGuard/CheckPlatformText\s*$' -Because '异步平台复检接口同样携带原文,必须加入 IgnoreContentMethods'

    $manifest = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/content-guard.yaml'))
    Assert-Equal -Expected '9290,50250' -Actual ((Get-ManifestContainerPorts -ManifestContent $manifest | Sort-Object) -join ',') -Because '清单声明的端口 = gRPC 口 + 指标口'
    Assert-Match -Text $manifest -Pattern 'readinessProbe:\s+httpGet:\s+path: /healthz\s+port: 9290' -Because '就绪看 /healthz:没加载到必需的词库的副本不接流量'
    Assert-Match -Text $manifest -Pattern 'name: go-svc-content-guard-config' -Because '挂的是脚本生成的那份 ConfigMap'

    # 非 dev 档:Mode 固定 pro、必须有词库。两个变量的缺省值就是非 dev 档的值,只有 dev 档才改成服务 yaml 的值。
    Assert-Match -Text $deployScript -Pattern "(?m)^\s*\`$contentGuardMode\s*=\s*'pro'\s*$" -Because '非 dev 档 Mode 固定 pro'
    Assert-Match -Text $deployScript -Pattern "(?m)^\s*\`$contentGuardRequireLexicon\s*=\s*'true'\s*$" -Because '非 dev 档必须要求词库:只凭内置的几个词对外判定等于没有屏蔽字'
}

Test-Case '内容安全调用端:login / guild / chat / trade / match 的 ConfigMap 都带 ContentGuard 段,发现键等于服务端注册的键;本机的 Optional 不上集群' {
    Assert-Equal -Expected 0 -Actual $guildInfraRun.ExitCode -Because "带全局 Go 服务的 infra-up DryRun 必须成功。输出: $($guildInfraRun.Output)"
    $serverKey = Get-EtcValue -RelativePath 'go/content_guard/etc/content_guard.yaml' -KeyPath 'Etcd.Key'
    foreach ($case in @(
            @{ Output = $devOut;               ConfigMap = 'go-svc-login-config'; File = 'login.yaml'; Source = 'go/login/etc/login.yaml' }
            @{ Output = $guildInfraRun.Output; ConfigMap = 'go-svc-guild-config'; File = 'guild.yaml'; Source = 'go/guild/etc/guild.yaml' }
            @{ Output = $guildInfraRun.Output; ConfigMap = 'go-svc-chat-config';  File = 'chat.yaml';  Source = 'go/chat/etc/chat.yaml' }
            @{ Output = $guildInfraRun.Output; ConfigMap = 'go-svc-trade-config'; File = 'trade.yaml'; Source = 'go/trade/etc/trade.yaml' }
            @{ Output = $guildInfraRun.Output; ConfigMap = 'go-svc-match-config'; File = 'match_service.yaml'; Source = 'go/match/etc/match_service.yaml' }
        )) {
        $block = Select-ManifestByName -Output $case.Output -Name $case.ConfigMap
        Assert-True -Condition ($null -ne $block) -Because "DryRun 产物里应当有 $($case.ConfigMap)"
        $embedded = Get-ConfigMapEmbeddedText -Block $block -FileName $case.File
        $section = [regex]::Match($embedded, '(?m)^ContentGuard:\s*\r?\n(?:[ \t]+\S.*\r?\n?)+')
        Assert-True -Condition $section.Success -Because "$($case.ConfigMap) 必须带 ContentGuard 段:缺了这个服务就不送检"
        Assert-Match -Text $section.Value -Pattern '(?m)^        - "etcd\.[^"]+:2379"\s*$' -Because 'etcd 地址要改成集群内的,不能把服务 yaml 的 127.0.0.1 搬上集群'
        Assert-Match -Text $section.Value -Pattern ("(?m)^      Key: {0}\s*$" -f [regex]::Escape($serverKey)) -Because '调用端的发现键必须等于内容安全服务端注册的键,否则永远找不到实例'
        Assert-Equal -Expected $serverKey -Actual (Get-EtcValue -RelativePath $case.Source -KeyPath 'ContentGuard.Rpc.Etcd.Key') -Because '服务 yaml 里的发现键同样要对得上(本机路径)'
        Assert-Equal -Expected 'true' -Actual (Get-EtcValue -RelativePath $case.Source -KeyPath 'ContentGuard.Optional') -Because '本机 yaml 显式写 Optional: true:内容安全没起时本机照样能建角、聊天'
        Assert-True -Condition ($section.Value -notmatch 'Optional') -Because '调用端缺省严格;本机的 Optional 一旦上了集群,内容安全不可达时文字就不检直接放行'
        Assert-Match -Text $section.Value -Pattern '(?m)^  TimeoutMs: \d+\s*$' -Because '删 Optional 那一行不能连带删掉后面的键'
    }
    # prod 档同样带这一段、同样没有 Optional。
    $prodLogin = Get-ConfigMapEmbeddedText -Block (Select-ManifestByName -Output $prodRun.Output -Name 'go-svc-login-config') -FileName 'login.yaml'
    $prodSection = [regex]::Match($prodLogin, '(?m)^ContentGuard:\s*\r?\n(?:[ \t]+\S.*\r?\n?)+')
    Assert-True -Condition $prodSection.Success -Because 'prod 档的 login ConfigMap 必须带 ContentGuard 段'
    Assert-True -Condition ($prodSection.Value -notmatch 'Optional') -Because 'prod 档不许带 Optional'
}

Test-Case 'content-guard 的 gRPC 口准入(infra namespace):只放行收玩家文字的服务,开放端口覆盖清单声明的其它端口' {
    # login(建角名)、guild(帮会名与公告)、chat(聊天)、trade(人民币寄售标题)、scene(角色改名、宠物名)。它没有调用方签名,来源只靠这张名单限制。
    $policy = Select-ManifestByName -Output $assetInfraRun.Output -Name 'content-guard-grpc-allowlist'
    Assert-True -Condition ($null -ne $policy) -Because '打开时 infra 里要有 content-guard-grpc-allowlist'
    $shape = Get-GrpcAllowListShape -Block $policy
    Assert-Equal -Expected 'content-guard' -Actual ($shape.TargetApps -join ',') -Because '它不提供金丝雀副本,策略只选中它自己'
    Assert-Equal -Expected 'login,guild,chat,trade,match,scene,scene-world,scene-instance,guild-canary,chat-canary,trade-canary,match-canary' -Actual ($shape.AllowedApps -join ',') -Because 'content-guard 的 gRPC 调用方名单;增删要同时改这里。客户端经路由服到不了它,名单里没有 client-rpc-router'
    Assert-Equal -Expected 50250 -Actual $shape.GrpcPort -Because 'gRPC 口取 $GoSvcCatalogue 的 Port'
    $manifest = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/content-guard.yaml'))
    $declared = @(Get-ManifestContainerPorts -ManifestContent $manifest | Where-Object { $_ -ne 50250 })
    Assert-Equal -Expected ($declared -join ',') -Actual ($shape.OpenPorts -join ',') -Because '清单里声明的其它端口(metrics / healthz)要对所有来源开放:kubelet 的就绪探针与 Prometheus 都连它'
    $out = $assetInfraRun.Output -replace "`r`n", "`n"
    $policyAt = $out.IndexOf('name: content-guard-grpc-allowlist')
    $deployAt = Get-WorkloadOffset -Output $out -Kind 'Deployment' -Name 'content-guard'
    Assert-True -Condition ($policyAt -ge 0 -and $deployAt -ge 0 -and $policyAt -lt $deployAt) -Because '策略先于 Deployment'
}

Test-Case 'login 的 gRPC 口准入(zone namespace):只放行 gate、路由服与 Java 网关,开放端口覆盖清单声明的其它端口' {
    # gate:直连模式的客户端请求,以及 gate 合成的断线通知、迁移要票、登录态续租;gateway:LoginRpcClient(分配 gate、查排队、运维接口)。
    $policy = Select-ManifestByName -Output $assetZoneRun.Output -Name 'login-grpc-allowlist'
    Assert-True -Condition ($null -ne $policy) -Because '打开时 zone 里要有 login-grpc-allowlist'
    $shape = Get-GrpcAllowListShape -Block $policy
    Assert-Equal -Expected 'login' -Actual ($shape.TargetApps -join ',') -Because 'login 按 zone 部署,没有金丝雀副本'
    Assert-Equal -Expected 'gate,client-rpc-router,gateway,gm-admin,client-rpc-router-canary' -Actual ($shape.AllowedApps -join ',') -Because 'login 的 gRPC 调用方名单;增删要同时改这里'
    Assert-Equal -Expected 50000 -Actual $shape.GrpcPort -Because 'gRPC 口取 $GoSvcCatalogue 的 Port'
    $manifest = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/login.yaml'))
    $declared = @(Get-ManifestContainerPorts -ManifestContent $manifest | Where-Object { $_ -ne 50000 })
    Assert-Equal -Expected ($declared -join ',') -Actual ($shape.OpenPorts -join ',') -Because '清单里声明的其它端口(metrics)要对所有来源开放'
    Assert-NotMatch -Text $assetZoneRun.Output -Pattern 'kubectl delete networkpolicy login-grpc-allowlist' -Because '开着时不删自己要用的策略'
}

Test-Case 'gRPC 口准入的部署前检(gate-online-identity.md §10.2):prod DryRun 没开只告警,开了或经环境变量开了都不告警;dev 不要求' {
    Assert-Match -Text $prodRun.Output -Pattern 'WARNING: ReleaseProfile=prod requires gRPC allowlists' -Because 'DryRun 没开只告警,真部署会被拒'
    Assert-NotMatch -Text $devOut -Pattern 'requires gRPC allowlists' -Because 'dev 档不要求'
    $on = Invoke-DeployDryRun -Arguments ($ProdArgs + @('-NetworkPolicies', 'on')) -Env $ProdEnv
    Assert-Equal -Expected 0 -Actual $on.ExitCode -Because "prod 开着准入策略照常出产物。输出: $($on.Output)"
    Assert-NotMatch -Text $on.Output -Pattern 'requires gRPC allowlists' -Because '开了就不告警'
    Assert-Match -Text $on.Output -Pattern '(?m)^kind: NetworkPolicy' -Because '开了就生成策略'
    $viaEnv = Invoke-DeployDryRun -Arguments $ProdArgs -Env ($ProdEnv + @{ MMORPG_NETWORK_POLICIES = 'on' })
    Assert-Equal -Expected 0 -Actual $viaEnv.ExitCode -Because "经环境变量开同样有效(包装入口不透传参数)。输出: $($viaEnv.Output)"
    Assert-Match -Text $viaEnv.Output -Pattern 'AssetOps: off NetworkPolicies: on' -Because '入口打出的是生效的取值'
    Assert-NotMatch -Text $viaEnv.Output -Pattern 'requires gRPC allowlists' -Because '经环境变量开了也不告警'
}

Test-Case '发布轨道:-NetworkPolicies on 时也能起全局服务的金丝雀副本,准入策略选中并放行 <svc>-canary' {
    $run = Invoke-DeployDryRun -Arguments ($guildInfraArgs + $assetOpBoth + @('-CanaryServices', 'client-rpc-router', '-CanaryGoSvcTag', 'fedcba987654')) -Env $assetInfraEnv
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "开着准入策略起金丝雀副本必须成功。输出: $($run.Output)"
    $canary = @(Get-ManifestBlocks -Output $run.Output | Where-Object { $_ -cmatch '(?m)^kind: Deployment\s*$' -and $_ -cmatch '(?m)^  name: client-rpc-router-canary\s*$' })
    Assert-Equal -Expected 1 -Actual $canary.Count -Because '应当恰好渲染一份 client-rpc-router-canary'
    foreach ($name in @('guild-grpc-allowlist', 'match-grpc-allowlist')) {
        $shape = Get-GrpcAllowListShape -Block (Select-ManifestByName -Output $run.Output -Name $name)
        Assert-True -Condition ($shape.AllowedApps -ccontains 'client-rpc-router-canary') -Because "$name 要放行路由服的金丝雀副本,金丝雀会话的请求才进得来"
    }
}

function Get-TestPodTemplateAppLabel([string]$ManifestText) {
    $text = $ManifestText -replace "`r`n", "`n"
    $metadata = [regex]::Matches($text, '(?m)^  template:[ \t]*\n    metadata:[ \t]*\n(?<body>(?:^[ ]{6,}.*\n?)+)')
    if ($metadata.Count -ne 1) { throw '夹具必须恰有一份 spec.template.metadata，不能拿 Service 或顶层标签证明 Pod' }
    $labels = [regex]::Matches($metadata[0].Groups['body'].Value, '(?m)^      labels:[ \t]*(?<inline>\{[^\r\n]*\})?[ \t]*\n(?<block>(?:^[ ]{8,}.*\n?)*)')
    if ($labels.Count -ne 1) { throw 'Pod 模板 labels 块缺失、重复或格式未知' }
    if ($labels[0].Groups['inline'].Success) {
        $map = $labels[0].Groups['inline'].Value.Trim('{}')
        $apps = [regex]::Matches($map, '(?:^|,)[ \t]*app:[ \t]*(?<value>[a-z][a-z0-9-]*)[ \t]*(?=,|$)')
    } else {
        $apps = [regex]::Matches($labels[0].Groups['block'].Value, '(?m)^        app:[ \t]*(?<value>[a-z][a-z0-9-]*)[ \t]*$')
    }
    if ($apps.Count -ne 1) { throw 'Pod labels.app 必须恰有一个明确标量，缺失或重复均拒绝' }
    return $apps[0].Groups['value'].Value
}

Test-Case 'gRPC 准入名单里的每个 app 标签都对应一个真实工作负载(写错一个字母 = 那个调用方被拦)' {
    $blockLabels = "spec:`n  template:`n    metadata:`n      labels:`n        app: guild`n        tier: go-svc`n    spec:`n      containers: []`n"
    $inlineLabels = $blockLabels.Replace("labels:`n        app: guild`n        tier: go-svc", 'labels: {app: guild, tier: go-svc}')
    foreach ($fixture in @($blockLabels, $inlineLabels)) {
        Assert-Equal -Expected 'guild' -Actual (Get-TestPodTemplateAppLabel $fixture) -Because 'block 与 inline 两种正式 YAML 标签写法同义'
        Assert-True -Condition ((Get-TestPodTemplateAppLabel ($fixture.Replace('app: guild', 'app: other'))) -cne 'guild') -Because '错误 app 不能被别处 guild 文本冒充'
    }
    foreach ($badFixture in @(
        "metadata:`n  labels: {app: guild}`nspec:`n  ports: []`n",
        $inlineLabels.Replace('app: guild, tier:', 'app: guild, app: other, tier:'),
        $blockLabels.Replace("        app: guild", "        app: guild`n        app: other"),
        $blockLabels.Replace('        app: guild', '        # app: guild')
    )) {
        $rejected = $false
        try { $null = Get-TestPodTemplateAppLabel $badFixture } catch { $rejected = $true }
        Assert-True -Condition $rejected -Because '顶层标签、重复键或注释中的 app 都不能充当 Pod 准入标签'
    }
    # C++ 节点的清单由生成器渲染,没有静态 manifest;battle 的 Pod 标签在 lib/k8s_client_entry.ps1 的模板里,下面单独核对。
    $knownCpp = @('gate', 'battle', 'scene', 'scene-world', 'scene-instance')
    # Java 网关的清单在 java-svc 目录。
    $javaSvc = @('gateway', 'mall', 'gm-admin')
    $deployScript = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1'))
    $tableText = [regex]::Match($deployScript, '(?s)\$script:GrpcAllowLists = \[ordered\]@\{(?<t>.*?)\r?\n\}').Groups['t'].Value
    Assert-True -Condition ($tableText.Length -gt 0) -Because '夹具前提:找得到 $script:GrpcAllowLists'
    $apps = @([regex]::Matches($tableText, "'([a-z][a-z-]*)'") | ForEach-Object { $_.Groups[1].Value } | Where-Object { $_ -notmatch 'allowlist$' } | Sort-Object -Unique)
    Assert-True -Condition ($apps.Count -ge 8) -Because '夹具前提:名单解析出来了'
    foreach ($app in $apps) {
        if ($knownCpp -contains $app) { continue }
        $tier = if ($javaSvc -contains $app) { 'java-svc' } else { 'go-svc' }
        $manifestPath = Join-Path (Get-RepoRoot) "deploy/k8s/manifests/$tier/$app.yaml"
        Assert-True -Condition (Test-Path $manifestPath) -Because "名单里的 $app 没有对应的 $tier manifest"
        Assert-Equal -Expected $app -Actual (Get-TestPodTemplateAppLabel ([IO.File]::ReadAllText($manifestPath))) -Because "$app 的 Pod 模板 labels.app 必须精确一致，支持 block / inline YAML"
    }
    foreach ($required in @('battle', 'gateway', 'gate', 'login', 'chat', 'friend', 'trade', 'mail', 'rank')) {
        Assert-True -Condition ($apps -ccontains $required) -Because "夹具前提:名单表里出现了 $required(2026-11-12 补齐的调用方与被保护服务)"
    }
    $battleTemplate = [IO.File]::ReadAllText((Join-Path (Get-ToolsScriptsDir) 'lib/k8s_client_entry.ps1'))
    Assert-Match -Text $battleTemplate -Pattern '(?m)^\s+app: battle\s*$' -Because 'battle 的 Pod 标签必须是 app: battle,match 的准入名单按它放行 battle 提交战斗结果'
}

Test-Case '普通 gate/scene Deployment 必须先创建被 emptyDir 遮蔽的日志父目录' {
    foreach ($name in @('gate','scene')) {
        $block = Select-ManifestByName -Output $devOut -Name $name
        Assert-Match -Text $block -Pattern ('args: \["mkdir -p /app/bin/logs/cpp_nodes && .*&& \./' + $name + '"\]') -Because 'Node 构造器在初始化前就打开 logs/cpp_nodes/<role>，父目录必须已经存在'
    }
}
Test-Case 'Agones Scene Fleet 同样必须在进程启动前建立日志父目录' {
    $fleet = Select-ManifestByName -Output $agonesOut -Name 'scene'
    Assert-Match -Text $fleet -Pattern 'kind: Fleet' -Because '必须检查真正的 Fleet 而非普通 Deployment'
    Assert-Match -Text $fleet -Pattern 'args: \["mkdir -p /app/bin/logs/cpp_nodes && .*&& \./scene"\]' -Because 'Fleet 的 emptyDir 与 Deployment 同样遮蔽镜像目录'
}

# ─────────────────────────────────────────────────────────────────
# C++ 日志 sidecar(见 docs/ops/grafana-loki-local-logs.md §6)
# ─────────────────────────────────────────────────────────────────

Test-Case '日志保留:业务容器必须自带清理循环,且 node-logs 有 sizeLimit 兜底' {
    foreach ($name in @('gate','scene')) {
        $block = Select-ManifestByName -Output $devOut -Name $name
        # muduo 每 8MiB 滚一个新文件且从不删旧文件;没有这两道闸,长跑节点会把节点盘写满,
        # 而本机 kind 的 evictionHard 全是 0%,盘满的表现是 MySQL/Kafka/etcd 一起 ENOSPC。
        Assert-Match -Text $block -Pattern 'ls -1t /app/bin/logs/cpp_nodes/\*\.log .*tail -n \+9 .*rm -f' -Because '业务容器里必须有"只留最近若干个日志文件"的清理循环'
        Assert-Match -Text $block -Pattern 'name: node-logs\s+emptyDir: \{ sizeLimit: \S+ \}' -Because 'emptyDir 不封顶 = 一个 Pod 能把整个节点盘写满'
    }
}

Test-Case 'sidecar 必须是 initContainers 里的原生 sidecar(restartPolicy: Always)' {
    # 普通容器形态下:Agones 给 GameServer Pod 写死 restartPolicy: Never,sidecar OOM 后永不重启
    # 且 Agones 只看游戏容器不会报错;Pod 终止时它又与业务容器同时收 SIGTERM,drain 期日志整段丢。
    foreach ($pair in @(@{ Out = $devOut; Name = 'gate' }, @{ Out = $agonesOut; Name = 'scene' })) {
        $block = Select-ManifestByName -Output $pair.Out -Name $pair.Name
        Assert-Match -Text $block -Pattern '(?s)initContainers:\s+- name: log-sidecar.*?restartPolicy: Always' -Because 'sidecar 必须放 initContainers 并显式声明 restartPolicy: Always'
        # 只能有一份:普通容器带 restartPolicy 要 API server 开了 ContainerRestartRules 门控才收,
        # 1.28~1.33 会报 containers[N].restartPolicy: Forbidden,整份清单 apply 不上去。
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($block, '- name: log-sidecar').Count) -Because 'sidecar 容器片段只应出现在 initContainers 一处'
        Assert-Match -Text $block -Pattern 'runAsNonRoot: true' -Because '观测容器没有理由把 root 塞回业务 Pod'
        # 值带引号(全数字哈希不加引号会被 YAML 解析成数字、API server 拒收),两种写法都认。
        Assert-Match -Text $block -Pattern 'mmorpg\.io/cpp-log-sidecar-config-hash: "?[0-9a-f]{12}"?' -Because '配置只改 ConfigMap 不会让 Alloy 重读,必须靠 pod 模板注解触发滚动'
    }
}

Test-Case 'k8s label value 契约:生成的标签值不能是裸 - (YAML 非法 + label 校验器拒)' {
    # 真实事故:battle 路径曾用 "-" 当 zone 占位,渲染出 `mmorpg.io/zone: -`,
    # YAML 把行尾裸 - 当块序列项,infra-up / all-up 在这里整体中断。
    # 注意 kubectl apply --dry-run=client 查不出 label value 非法(它只按 schema 校验),
    # 所以这条必须在生成期断。
    foreach ($out in @($devOut, $agonesOut, $battleInfraRun.Output)) {
        Assert-NotMatch -Text $out -Pattern '(?m)^\s+[A-Za-z0-9][-A-Za-z0-9_./]*:\s+-\s*$' -Because '标签/字段值为裸 - 既是非法 YAML 也是非法 label value'
    }
}

Test-Case 'battle 是全局池:它的 sidecar ConfigMap 不能带 zone 标签,zone 的必须带且加引号' {
    $zoneCm = Select-ManifestByName -Output $devOut -Name 'cpp-log-sidecar'
    Assert-Match -Text $zoneCm -Pattern 'mmorpg\.io/zone: "contract-test"' -Because 'zone 标签值要加引号,否则将来纯数字 zone 名会被 kubectl 当数字拒掉'
    $battleCm = Select-ManifestByName -Output $battleInfraRun.Output -Name 'cpp-log-sidecar'
    Assert-NotMatch -Text $battleCm -Pattern 'mmorpg\.io/zone' -Because 'battle 不属于任何 zone;写个占位值会被 {mmorpg.io/zone=<真 zone>} 的选择器误选'
}

Test-Case '-NoCppLogSidecar 必须产出与加这个功能之前一致的清单' {
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-NoCppLogSidecar','-SkipGoSvc','-SkipJavaSvc'))
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because '关掉 sidecar 的路径必须照样能生成'
    Assert-NotMatch -Text $run.Output -Pattern 'log-sidecar' -Because '关掉后不能残留任何 sidecar 容器/卷'
    Assert-NotMatch -Text $run.Output -Pattern 'initContainers' -Because '关掉后不能留下空的 initContainers 键(空列表 = null,API server 拒)'
    Assert-NotMatch -Text $run.Output -Pattern 'cpp-log-sidecar-config-hash' -Because '关掉后 pod 模板不该带 sidecar 配置注解'
}

Test-Case 'Java gateway 冷启动必须有独立 startupProbe 预算并保留就绪与存活探针' {
    $block = Select-ManifestByName -Output $devOut -Name 'gateway'
    # 2026-10-15:三个探针改打独立管理端口 8082(端口与 ConfigMap 的一致性见下一个用例)。
    Assert-Match -Text $block -Pattern 'startupProbe:\s+httpGet:\s+path: /actuator/health/readiness\s+port: 8082\s+periodSeconds: 10\s+timeoutSeconds: 5\s+failureThreshold: 60' -Because 'Spring/JPA 初始化期间不能被 liveness 的短失败预算反复杀死'
    Assert-Match -Text $block -Pattern 'readinessProbe:\s+httpGet:\s+path: /actuator/health/readiness\s+port: 8082\s+initialDelaySeconds: 15\s+periodSeconds: 10' -Because '冷启动后仍必须保留 HTTP readiness 门禁'
    Assert-Match -Text $block -Pattern 'livenessProbe:\s+httpGet:\s+path: /actuator/health/liveness\s+port: 8082\s+initialDelaySeconds: 30\s+periodSeconds: 20' -Because 'startupProbe 不能取代运行期存活检查'
    # liveness 不能落到聚合的 /actuator/health:那会把 DB / Redis 等外部依赖的抖动算进存活,依赖一抖就重启全部副本。
    Assert-NotMatch -Text $block -Pattern 'path: /actuator/health\s' -Because '探针必须走 readiness / liveness 分组,不能用聚合健康端点'
}
Test-Case 'Java gateway 探针走独立管理端口:ConfigMap 的 management.server.port == 三个探针的端口,且不等于业务端口 server.port' {
    # 2026-10-15:探针原先与业务共用 8081 的 Tomcat 线程池,MySQL 慢 / 不可达、Redis 卡住或被不限流的端点刷时,业务线程
    # 耗尽,liveness 跟着超时,两个副本被一起杀。管理端口让 actuator 用独立的连接器与线程池。两边任一处漂移,探针打到
    # 没有 actuator 的端口上全部失败(startupProbe 600s 后杀容器),所以按 DryRun 产物比对,不各自写死。
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'java-svc-gateway-config')
    $managementPort = Get-FlatValue -Flat $flat -KeyPath 'data.application.yaml.management.server.port'
    $serverPort = Get-FlatValue -Flat $flat -KeyPath 'data.application.yaml.server.port'
    Assert-Equal -Expected '8082' -Actual $managementPort -Because 'gateway ConfigMap 必须把 actuator 放到独立管理端口 8082'
    Assert-True -Condition ($managementPort -cne $serverPort) -Because "管理端口不能等于业务端口 server.port=$serverPort(相等就退回共用业务线程池)"
    $block = Select-ManifestByName -Output $devOut -Name 'gateway'
    $probePorts = @([regex]::Matches($block, '(?<probe>startupProbe|readinessProbe|livenessProbe):\s+httpGet:\s+path: \S+\s+port: (?<port>\d+)') | ForEach-Object { "$($_.Groups['probe'].Value)=$($_.Groups['port'].Value)" })
    Assert-Equal -Expected 'startupProbe,readinessProbe,livenessProbe' -Actual (@($probePorts | ForEach-Object { ($_ -split '=')[0] }) -join ',') -Because 'gateway Deployment 应当恰好有 startup / readiness / liveness 三个 httpGet 探针'
    foreach ($probePort in $probePorts) {
        Assert-Equal -Expected $managementPort -Actual (($probePort -split '=')[1]) -Because "gateway 的 $(($probePort -split '=')[0]) 必须打 ConfigMap 的 management.server.port"
    }
    Assert-Match -Text $block -Pattern ('containerPort: {0}\s+name: management' -f $managementPort) -Because '管理端口要在容器 ports 里声明(名 management),与探针端口一致'
}
Test-Case 'Java gateway JDBC 连接级超时:jar 内 URL 带正整数 connectTimeout / socketTimeout,ConfigMap 的 URL 原样镜像' {
    # 2026-10-16:Hikari connection-timeout 只限取连接;没有 socketTimeout 时,已取到连接后的查询在半开 TCP / MDL 排队上
    # 可以挂到内核重传放弃(约 15 分钟)。ServerListService / AssignGateService 的合并查询只有查库方自己能摘在途 future,
    # 查库方挂住期间该副本上同类请求全部 3s 后回 5xx。修复前红:两份 URL 都不带这两个参数。
    $paramsOf = {
        param([string]$Url)
        $params = @{}
        $query = ($Url -split '\?', 2) | Select-Object -Skip 1 -First 1
        foreach ($pair in @("$query" -split '&')) {
            $kv = $pair -split '=', 2
            if ($kv.Count -eq 2) { $params[$kv[0]] = $kv[1] }
        }
        return $params
    }
    $jarParams = & $paramsOf (Get-EtcValue -RelativePath 'java/gateway_node/src/main/resources/application.yaml' -KeyPath 'spring.datasource.url')
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'java-svc-gateway-config')
    $cmParams = & $paramsOf (Get-FlatValue -Flat $flat -KeyPath 'data.application.yaml.spring.datasource.url')
    foreach ($key in @('connectTimeout', 'socketTimeout')) {
        Assert-Match -Text "$($jarParams[$key])" -Pattern '^[1-9][0-9]*$' -Because "jar 内 spring.datasource.url 必须带正整数的 $key(单一真相)"
        Assert-Equal -Expected $jarParams[$key] -Actual $cmParams[$key] -Because "gateway ConfigMap 的 JDBC URL 的 $key 必须与 jar 内一致(生成器不得自带常数)"
    }
}
Test-Case 'Java gateway ConfigMap 写 gateway.home-zone-ids = [本 zone] 与 zone-probe.interval-ms(服务器缺口清单第 29 条)' {
    # 2026-11-11(docs/design/gateway-zone-health-publish-20261111.md §4.5):每个 zone 的网关只发布本 zone 的健康汇总。
    # ConfigMap 不写这个列表时 jar 内的本机缺省 [1, 2, 3] 生效:每个 zone 的网关都去发布 1、2、3 区,本区反而没人发布。
    # 探测周期原来写成 zone.probe.interval-ms,代码读的是 zone-probe.interval-ms,那一行从没生效过。基线 DryRun 是 zone-up -ZoneId 101。
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'java-svc-gateway-config')
    Assert-Equal -Expected 1 -Actual ([int]$flat.ListCounts['data.application.yaml.gateway.home-zone-ids']) -Because 'gateway.home-zone-ids 恰好一项:本 zone'
    Assert-Equal -Expected '101' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.application.yaml.gateway.home-zone-ids[0]') -Because 'gateway.home-zone-ids 必须是本次部署的 -ZoneId'
    Assert-Equal -Expected '5000' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.application.yaml.zone-probe.interval-ms') -Because '探测周期要写在代码读的键 zone-probe.interval-ms 下'
    $staleKeys = @($flat.Scalars.Keys | Where-Object { $_ -like 'data.application.yaml.zone.*' })
    Assert-True -Condition ($staleKeys.Count -eq 0) -Because "不得再写没人读的 zone.probe.*(实际出现:$($staleKeys -join ', '))"
}
Test-Case 'Java gateway 必须显式限制 JVM 堆并为 native 内存保留容器预算' {
    $block = Select-ManifestByName -Output $devOut -Name 'gateway'
    Assert-Match -Text $block -Pattern 'name: JAVA_TOOL_OPTIONS\s+value: "-Xms64m -Xmx384m"' -Because '不能依赖本机 JRE 对 cgroup 内存限制的自动识别'
    Assert-Match -Text $block -Pattern 'requests:\s+cpu: 200m\s+memory: 512Mi' -Because '调度请求必须覆盖已观测的启动期常驻内存'
    Assert-Match -Text $block -Pattern 'limits:\s+cpu: "1"\s+memory: 1Gi' -Because '堆外内存包括 metaspace、线程栈与直接缓冲区，不能把最大堆等同容器内存'
}

# ─────────────────────────────────────────────────────────────────
# gateway 管理面口令(admin.api-key)只经 Secret 进容器(k8s-client-entry D91 纵深防御)
# ─────────────────────────────────────────────────────────────────
# 链路:环境变量 MMORPG_GATEWAY_ADMIN_API_KEY → zone namespace 的 Secret gateway-admin-api-key(key api-key)→ gateway 容器
# env ADMIN_APIKEY(secretKeyRef)→ 挂载的 application.yaml 里 admin.api-key: "${ADMIN_APIKEY}"。实现在 k8s_deploy.ps1 的
# Initialize-InjectedSecrets / New-JavaSvcConfigMapYaml / Apply-JavaSvcManifests / Apply-InjectedSecret / Add-PodTemplateAnnotation /
# Get-InjectedSecretFingerprint;这里只断 DryRun 的可观察输出。非 DryRun(假 kubectl)下缺失 / 占位 / 过短的整句报错与"零写操作"
# 由 k8s_client_entry_contract.tests.ps1 钉住,本节补 DryRun 路径与产物形状。
# 两次 dev 运行都显式给出该变量(空串 = 未设置,回落占位值),结论不受跑测机器上残留的同名环境变量影响;
# 都带 -SkipGoSvc:本节只看 Java 服务的产物。
$AdminKeyDevArgs = $BaseArgs + @('-SkipGoSvc')
$adminDevPlaceholderRun = Invoke-DeployDryRun -Arguments $AdminKeyDevArgs -Env @{ MMORPG_GATEWAY_ADMIN_API_KEY = '' }
$adminDevSameKeyRun = Invoke-DeployDryRun -Arguments $AdminKeyDevArgs -Env @{ MMORPG_GATEWAY_ADMIN_API_KEY = $ProdEnv.MMORPG_GATEWAY_ADMIN_API_KEY }

# 取 gateway Deployment Pod 模板上的口令指纹注解值。形状不对(缺失 / 多于一处 / 不在 template.metadata.annotations 下 /
# 没加双引号 / 不是 12 位小写十六进制)一律 throw,不返回半截结果。
function Get-GatewayAdminApiKeyHash {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Output,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $block = Select-ManifestByName -Output $Output -Name 'gateway'
    if ($null -eq $block) { throw "${Label}:DryRun 输出里没有 gateway 的 manifest" }
    $count = [regex]::Matches($block, 'mmorpg\.io/gateway-admin-api-key-hash').Count
    if ($count -ne 1) { throw "${Label}:gateway manifest 里口令指纹注解应恰好 1 处,实际 $count 处" }
    # Add-PodTemplateAnnotation 紧跟 template: 下的 metadata: 插入(前面可有一行生成说明注释)。值必须带双引号:
    # 12 位十六进制可能全是数字或形如 1e5…,不加引号会被 YAML 当成数字,而注解值只能是字符串,kubectl 拒收。
    # Get-ManifestBlocks 已把块内换行统一成 LF,所以这里按 \n 逐行锚定。
    $m = [regex]::Match($block, '(?m)^[ ]+template:[ ]*\n[ ]+metadata:[ ]*\n(?:[ ]*#[^\n]*\n)*[ ]+annotations:[ ]*\n[ ]+mmorpg\.io/gateway-admin-api-key-hash: "(?<hash>[0-9a-f]{12})"[ ]*$')
    if (-not $m.Success) { throw "${Label}:口令指纹注解必须在 Pod 模板 metadata.annotations 下,值为加双引号的 12 位小写十六进制" }
    return $m.Groups['hash'].Value
}

Test-Case '负向:prod 档位部署 gateway 却缺 MMORPG_GATEWAY_ADMIN_API_KEY 必须在任何写操作之前拒绝并点名该变量' {
    $env2 = @{} + $ProdEnv
    $env2['MMORPG_GATEWAY_ADMIN_API_KEY'] = ''
    $run = Invoke-DeployDryRun -Arguments $ProdArgs -Env $env2

    Assert-True -Condition ($run.ExitCode -ne 0) -Because "缺管理面口令必须阻断:否则 /admin/** 用 git 里公开的 change-me-in-production 鉴权。输出: $($run.Output)"
    # 其余生产密钥都已给齐($ProdEnv 基线能出产物),拒绝只能来自这一把;断 Resolve-InjectedSecret"未设置"分支的原文开头。
    Assert-Match -Text $run.Output -Pattern 'ReleaseProfile=prod 要求从环境变量 MMORPG_GATEWAY_ADMIN_API_KEY' -Because '错误必须点名缺哪个环境变量,且说清是注入缺失而不是别的失败'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '口令解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
    Assert-NotMatch -Text $run.Output -Pattern '# Secret gateway-admin-api-key' -Because '拒绝之后不得再写管理面口令 Secret'
}

Test-Case 'dev 档未设 MMORPG_GATEWAY_ADMIN_API_KEY:回落占位值并打警告,Secret gateway-admin-api-key 只打隐值的 dry-run 行,gateway 经 secretKeyRef 注入 ADMIN_APIKEY' {
    $run = $adminDevPlaceholderRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档允许回落占位值,不能拒绝(本地栈要能一键起)。输出: $($run.Output)"
    # 只断警告里不含空格的一段:Write-Warning 若被 ConsoleHost 按窗口宽度折行(重定向下是否折行未实测),折点在空格处;这一段连同前缀
    # "WARNING: gateway " 止于第 64 显示列(中文按 2 列),≥ 约 65 列的控制台不会把它拆开。旧写法连到"未设置或仍是占位串",
    # 而其后直到 "/admin/**" 是一整段无空格 token(止于约第 113 列),窗口不足约 114 列就会在"未设置"前折断。
    Assert-Match -Text $run.Output -Pattern 'admin password is a placeholder \(MMORPG_GATEWAY_ADMIN_API_KEY' -Because '回落占位值必须明说:此时 /admin/** 用公开常量鉴权,只允许本地 dev'
    # DryRun 下 Apply-InjectedSecret 只打一行隐去值的意图,不走会把整份 YAML(含明文 stringData)打出来的 Invoke-KubectlWithInputFile。
    Assert-Match -Text $run.Output -Pattern '(?m)^\[dry-run\] kubectl apply -n \S+ -f -\s+# Secret gateway-admin-api-key \(key api-key; value hidden\)\s*$' -Because 'Secret 的 dry-run 行要点名 Secret 名与 key,且声明值已隐去'

    $gateway = Select-ManifestByName -Output $run.Output -Name 'gateway'
    Assert-True -Condition ($null -ne $gateway) -Because 'DryRun 输出里应当有 gateway 的 manifest'
    # 不写 optional(= false):Secret 缺失时 Pod 卡在 CreateContainerConfigError,而不是带着空口令起来。
    Assert-Match -Text $gateway -Pattern '- name: ADMIN_APIKEY\s+valueFrom:\s+secretKeyRef:\s+name: gateway-admin-api-key\s+key: api-key[ ]*\n(?![ ]+optional:)' -Because 'ADMIN_APIKEY 必须经 secretKeyRef 取 Secret gateway-admin-api-key 的 api-key,且不得 optional'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($gateway, 'name: ADMIN_APIKEY').Count) -Because 'ADMIN_APIKEY 只能注入一份,重复的 env 键以哪条为准不该交给 kubelet 决定'
    Assert-NotMatch -Text $gateway -Pattern 'name: ADMIN_APIKEY\s+value:' -Because '口令不得以明文 value 写进 Deployment'
}

Test-Case 'gateway ConfigMap 的 admin.api-key 只写 ${ADMIN_APIKEY} 引用(dev / prod 同形),DryRun 输出里没有口令明文' {
    # 显式写引用而不靠 Spring 宽松绑定,设计意图是:env 注入一旦被删 / 改名,占位符解析不了 gateway 直接拒启(fail-closed),
    # 而不是静默回落到 jar 内公开的 change-me-in-production。
    # (Spring 运行期行为未验证:外部 ./config 覆盖 jar 内配置、嵌套占位符解析不了即拒启,都只按 Spring Boot 文档核对过,
    # 见 ingress2d 批 fix:deploy-hardening 的 RISKS;待部署后对 /admin 实测。本用例只断 ConfigMap 文本。)
    foreach ($case in @(@{ Label = 'dev'; Output = $devOut }, @{ Label = 'prod'; Output = $prodRun.Output })) {
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $case.Output -Name 'java-svc-gateway-config')
        # 用 -ceq 而不是 Assert-Equal:后者按 -ne 比较、不区分大小写,生成器模板漂成 ${admin_apikey} 也会放过;
        # 这里钉的是生成器写出的字面量,与 manifest 注入的 env 名 ADMIN_APIKEY 逐字一致。
        $apiKeyRef = Get-FlatValue -Flat $flat -KeyPath 'data.application.yaml.admin.api-key'
        Assert-True -Condition ($apiKeyRef -ceq '${ADMIN_APIKEY}') -Because "$($case.Label) 档 java-svc-gateway-config 的 admin.api-key 必须逐字(区分大小写)是对容器 env ADMIN_APIKEY 的引用,不得写口令值(实际 '$apiKeyRef')"
    }
    $plain = [regex]::Escape($ProdEnv.MMORPG_GATEWAY_ADMIN_API_KEY)
    foreach ($case in @(@{ Label = 'prod 基线'; Output = $prodRun.Output }, @{ Label = 'dev 注入同一口令'; Output = $adminDevSameKeyRun.Output })) {
        Assert-NotMatch -Text $case.Output -Pattern $plain -Because "$($case.Label):口令只经 Secret 进容器,ConfigMap / Secret 意图行 / 指纹注解都不得带明文"
    }
}

Test-Case 'gateway Pod 模板带口令指纹注解(加引号的 12 位十六进制):同一口令两次独立运行指纹相同,换口令指纹必变(轮换自动滚动 gateway)' {
    foreach ($run in @($adminDevPlaceholderRun, $adminDevSameKeyRun)) {
        Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档 DryRun 应当成功。输出: $($run.Output)"
    }
    $placeholderHash = Get-GatewayAdminApiKeyHash -Output $adminDevPlaceholderRun.Output -Label 'dev 占位口令'
    $devHash = Get-GatewayAdminApiKeyHash -Output $adminDevSameKeyRun.Output -Label 'dev 注入与 prod 基线相同的口令'
    $prodHash = Get-GatewayAdminApiKeyHash -Output $prodRun.Output -Label 'prod 基线'
    # 指纹只由口令(加 Secret 名做域分隔)决定:两次独立子进程、不同档位,同一口令必须得到同一指纹 ——
    # 否则每次重跑 zone-up 都无故滚动 gateway。
    Assert-Equal -Expected $prodHash -Actual $devHash -Because '同一口令的指纹必须稳定'
    # secretKeyRef 只在容器启动时读:只改 Secret 时 Pod 模板逐字节不变,apply 是 no-op,旧口令一直有效、新口令被拒。
    Assert-True -Condition ($placeholderHash -ne $devHash) -Because "换口令指纹必须变,否则轮换不会触发滚动(两者都是 $devHash)"
    Assert-NotMatch -Text $adminDevSameKeyRun.Output -Pattern 'admin password is a placeholder' -Because '对照:非占位口令不该打占位警告'
}

Test-Case 'gateway 写入顺序 ConfigMap → Secret → Deployment,Secret 与 Deployment 同 namespace(secretKeyRef 非 optional,Secret 必须先落地)' {
    $out = $adminDevPlaceholderRun.Output
    $cm = [regex]::Match($out, '(?m)^  name: java-svc-gateway-config\s*$')
    $secrets = [regex]::Matches($out, '(?m)^\[dry-run\] kubectl apply -n (?<ns>\S+) -f -\s+# Secret gateway-admin-api-key \(')
    $deployEnv = [regex]::Match($out, '(?m)^[ ]+- name: ADMIN_APIKEY\s*$')
    Assert-True -Condition $cm.Success -Because 'DryRun 输出里应当有 java-svc-gateway-config 的 metadata.name'
    Assert-Equal -Expected 1 -Actual $secrets.Count -Because '单 zone 的 zone-up 只写一次管理面口令 Secret'
    Assert-True -Condition $deployEnv.Success -Because 'DryRun 输出里应当有注入 ADMIN_APIKEY 的 gateway Deployment'
    Assert-True -Condition ($cm.Index -lt $secrets[0].Index) -Because 'ConfigMap 先于 Secret(Apply-JavaSvcManifests 注释约定的写序 ConfigMap → Secret → Deployment;Apply-OneGoSvc 的 login 口令 Secret 反而先于 ConfigMap,两者只共享"Secret 先于 Deployment")'
    Assert-True -Condition ($secrets[0].Index -lt $deployEnv.Index) -Because 'Secret 必须先于引用它的 Deployment:反过来新 Pod 会卡在 CreateContainerConfigError'

    # Deployment 所在的 apply 行 = 它之前最近的一条带 manifest 的 dry-run apply 行(Secret 意图行以注释结尾,不会被这条模式选中)。
    $deployApply = @([regex]::Matches($out, '(?m)^\[dry-run\] kubectl [^\r\n]*apply -n (?<ns>\S+) -f -\s*$') | Where-Object { $_.Index -lt $deployEnv.Index }) | Select-Object -Last 1
    Assert-True -Condition ($null -ne $deployApply) -Because 'gateway Deployment 之前应当有它自己的 dry-run apply 行'
    Assert-Equal -Expected $deployApply.Groups['ns'].Value -Actual $secrets[0].Groups['ns'].Value -Because 'secretKeyRef 只能引用同 namespace 的 Secret'
}

Test-Case 'Java 服务缺 manifest(目录里的 auth)时连 ConfigMap 也不 apply:DryRun 不含 java-svc-auth-config' {
    $authManifest = Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/java-svc/auth.yaml'
    Assert-True -Condition (-not (Test-Path -LiteralPath $authManifest)) -Because '本条前提:auth 在 Java 服务目录里但没有 manifest。有人补上 auth.yaml 后,本条应改为断言它的 ConfigMap 与 Deployment 成对出现'
    Assert-True -Condition ($null -ne (Select-ManifestByName -Output $devOut -Name 'java-svc-gateway-config')) -Because '对照:Java 服务路径确实走到了(gateway 的 ConfigMap 在),auth 的缺席才有意义'
    foreach ($case in @(@{ Label = 'dev'; Output = $devOut }, @{ Label = 'prod'; Output = $prodRun.Output })) {
        Assert-NotMatch -Text $case.Output -Pattern 'java-svc-auth-config' -Because "$($case.Label):没有 Deployment 消费的孤儿 ConfigMap 不该 apply(与 Apply-OneGoSvc 同口径)"
    }
}

# ─────────────────────────────────────────────────────────────────
# Go 服务与 gateway 的共享 Redis 口令(2026-11-06 起经 Secret 下发,与 3a 节 C++ 节点同一条标准)
# ─────────────────────────────────────────────────────────────────
# 设计:docs/handoff/handoff-global-singletons-p0-20261015.md §9。Go 服务 ConfigMap 里共享 Redis 段(核心 / queue / ctl 实例,同一个口令)
# 的 Pass / Password 恒写空串;口令非空时末尾多一行顶层 SharedRedisPasswordEnv: SHARED_REDIS_PASSWORD,服务启动时 go/shared/redisauth
# 据此填各段。容器经 secretKeyRef 从本 namespace 的 Secret redis-auth 拿 SHARED_REDIS_PASSWORD(不写 optional),Pod 模板带只哈希口令的
# 指纹注解 mmorpg.io/shared-redis-auth-hash(换口令即滚动)。gateway 的 spring.data.redis.password 只写 "${SHARED_REDIS_PASSWORD}";
# mail 早已走 Secret,只补指纹。dev 不注入口令时这些都不写,产物与改动前逐字相同。
# 复用 $prodRun(zone 级服务与 gateway,prod 带口令)、$devOut 与 $guildInfraRun(dev 无口令);另起 1 个 DryRun:dev 档带口令的 infra-up
# (参数同 $guildInfraArgs),覆盖全局服务 —— infra-up 的 DryRun 按「已有 zone」把它们的 Deployment 一并渲染。换口令后 gateway 的滚动在 3b 节
# 「gateway 削峰指纹随 Redis 口令变化」里断言。注入与注解的函数按 AST 抽出来直接调(同 3a)。断言一律不回显口令值(比较用 -ceq / Contains)。
$sharedRedisFunctionNames = @('Add-PodTemplateAnnotation', 'Add-PodTemplateAnnotationEntry', 'Get-SharedRedisClientPassword',
    'Add-SharedRedisAuthToManifest', 'Add-GoSvcSecretEnv', 'Get-SqlRuntimeManifestRange',
    # 口令来源按服务分(缺口第 34 条第 6b 批):控制域客户端取控制端点,其余取核心。
    'Get-SharedRedisClientSource', 'Get-ControlRedisPasswordSource', 'Get-ControlRedisEndpoint')
foreach ($sharedRedisFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($sharedRedisFunctionNames -contains $sharedRedisFnAst.Name) {
        Set-Item -Path "Function:script:$($sharedRedisFnAst.Name)" -Value $sharedRedisFnAst.Body.GetScriptBlock()
    }
}
foreach ($sharedRedisFnName in $sharedRedisFunctionNames) {
    if (-not (Test-Path "Function:$sharedRedisFnName")) { throw "k8s_deploy.ps1 缺少函数 $sharedRedisFnName(共享 Redis 口令的注入 / 指纹被删了?后续断言无意义)" }
}
# 被抽出来的函数按 $script: 读这两个常量(Secret 名 / 键与 Get-InjectedSecretFingerprint、Assert-RedisPasswordYamlSafe 已由 3a 装好)。
$SharedRedisVars = [ordered]@{}
foreach ($sharedRedisVarName in @('SharedRedisPasswordEnv', 'SharedRedisAuthHashAnnotation')) {
    $SharedRedisVars[$sharedRedisVarName] = Get-ZoneRedisScriptVar -Name $sharedRedisVarName
    Set-Variable -Name $sharedRedisVarName -Value $SharedRedisVars[$sharedRedisVarName] -Scope Script
}
$SharedRedisEnvName = $SharedRedisVars.SharedRedisPasswordEnv
$SharedRedisHashKey = $SharedRedisVars.SharedRedisAuthHashAnnotation

# k8s_deploy.ps1 里 `$script:<名字> = @('a', 'b')` 的元素(按 AST 读,不在测试里抄一遍)。找不到或右边没有字符串字面量即 throw。
function Get-SharedRedisScriptList {
    param([Parameter(Mandatory = $true)][string]$Name)
    $assigns = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq "`$script:$Name" }, $true))
    if ($assigns.Count -ne 1) { throw "k8s_deploy.ps1 里 `$script:$Name 应恰好赋值 1 次,实际 $($assigns.Count) 次" }
    $items = @($assigns[0].Right.FindAll({ param($a) $a -is [System.Management.Automation.Language.StringConstantExpressionAst] }, $true) | ForEach-Object { $_.Value })
    if ($items.Count -eq 0) { throw "`$script:$Name 的右边不是字符串数组" }
    return $items
}

# 有共享 Redis 段的 Go 服务,与各段在 ConfigMap(data.<文件名>. 之下)里的口令键。这张表是契约:与 k8s_deploy.ps1 的 $script:SharedRedisAuthGoServices
# 逐项一致(下面第一条用例核);新增连共享 Redis 的服务要两边同加,并在 go/<服务> 里接 shared/redisauth。Zone = $true 的在 zone-up($prodRun)里渲染,
# 其余是全局服务,在 infra-up 里渲染。Control = $true 的是控制域客户端(与 $script:ControlRedisClientServices 去掉 gateway 逐项一致):
# 口令取控制端点,开了控制集群(staging / prod)是 Secret redis-control-auth;match 的 Redis 段仍指向核心,取 redis-auth。
# login 的 Node.RedisClient 是本机回落段,同样写空口令(dev 没开玩家域集群时玩家域与登录域落在它上面)。
$SharedRedisServices = [ordered]@{
    'login'          = [pscustomobject]@{ Zone = $true;  Control = $true;  File = 'login.yaml';                 PasswordKeys = @('Node.RedisClient.Password', 'ControlRedis.Password') }
    'data-service'   = [pscustomobject]@{ Zone = $true;  Control = $true;  File = 'data_service.yaml';          PasswordKeys = @('ControlRedis.Password') }
    'player-locator' = [pscustomobject]@{ Zone = $true;  Control = $true;  File = 'player_locator.yaml';        PasswordKeys = @('ControlRedis.Password') }
    'scene-manager'  = [pscustomobject]@{ Zone = $true;  Control = $true;  File = 'scene_manager_service.yaml'; PasswordKeys = @('ControlRedis.Password') }
    'match'          = [pscustomobject]@{ Zone = $false; Control = $false; File = 'match_service.yaml';         PasswordKeys = @('Redis.Pass') }
    'trade'          = [pscustomobject]@{ Zone = $false; Control = $true;  File = 'trade.yaml';                 PasswordKeys = @('ControlRedis.Password') }
    'friend'         = [pscustomobject]@{ Zone = $false; Control = $true;  File = 'friend.yaml';                PasswordKeys = @('ControlRedis.Password') }
    'player-inbox'   = [pscustomobject]@{ Zone = $false; Control = $true;  File = 'player_inbox.yaml';          PasswordKeys = @('ControlRedis.Password') }
    'guild'          = [pscustomobject]@{ Zone = $false; Control = $true;  File = 'guild.yaml';                 PasswordKeys = @('ControlRedis.Password') }
}
# 控制集群的口令 Secret(集群描述里的名字,只有一处定义)与 Go 服务 / gateway 指纹的用途串(Add-SharedRedisAuthToManifest:来源是控制集群时换用途串,
# 换到控制集群那次指纹必变,Pod 滚动换上新口令)。
$ControlRedisAuthSecretName = (Get-RedisCluster -Kind 'control').AuthSecretName
$ControlRedisClientHashPurpose = 'control-redis/client'

# 取某个服务的工作负载文档用文件开头的 Select-WorkloadSecretDoc,不另写一份只认 Deployment 的:连共享 Redis 的服务里 SQL 写者
# (含 Java gateway)是 StatefulSet(k8s_deploy.ps1 的 Get-WorkloadKind),其余是 Deployment,两种都要能取到。
#
# Pod 模板上的共享 Redis 口令指纹。没有该注解返回 $null;有则必须恰好 1 处,在 Pod 模板 metadata 下唯一的 annotations: 段里(Deployment 与
# StatefulSet 的 Pod 模板 metadata 子键都在第 6 列,注解在第 8 列;段内其余行可以是别的注解或生成说明注释),值为加双引号的 12 位小写十六进制,否则 throw。
function Get-SharedRedisAuthHash {
    param(
        [Parameter(Mandatory = $true)][string]$Doc,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $text = $Doc -replace "`r`n", "`n"
    $count = [regex]::Matches($text, [regex]::Escape($SharedRedisHashKey)).Count
    if ($count -eq 0) { return $null }
    if ($count -ne 1) { throw "${Label}:共享 Redis 口令指纹注解应恰好 1 处,实际 $count 处" }
    if ([regex]::Matches($text, '(?m)^      annotations:[ ]*$').Count -ne 1) { throw "${Label}:Pod 模板只能有一个 annotations: 段(重复的键各解析器行为不一)" }
    $m = [regex]::Match($text, '(?m)^      annotations:[ ]*\n(?:        [^\n]*\n)*?        ' + [regex]::Escape($SharedRedisHashKey) + ': "(?<hash>[0-9a-f]{12})"[ ]*$')
    if (-not $m.Success) { throw "${Label}:共享 Redis 口令指纹必须在 Pod 模板的 annotations: 段里,值为加双引号的 12 位小写十六进制" }
    return $m.Groups['hash'].Value
}

# Deployment 里 SHARED_REDIS_PASSWORD 的注入:恰好一条,经 secretKeyRef 引用本 namespace 的 Secret(缺省 redis-auth;控制域客户端在开了控制集群时
# 是 redis-control-auth)的 password 键,不写 optional(缺 Secret 要卡在 CreateContainerConfigError,不能带着空口令起来),也不写明文 value。
function Assert-SharedRedisEnvRef {
    param(
        [Parameter(Mandatory = $true)][string]$Doc,
        [Parameter(Mandatory = $true)][string]$Label,
        [string]$SecretName = $ZoneRedisSecretVars.RedisAuthSecretName
    )
    $text = $Doc -replace "`r`n", "`n"
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($text, '(?m)^[ ]*- name: ' + $SharedRedisEnvName + '[ ]*$').Count) -Because "${Label}:$SharedRedisEnvName 只能注入一份"
    $pattern = '(?m)^[ ]*- name: ' + $SharedRedisEnvName + '[ ]*\n[ ]+valueFrom:[ ]*\n[ ]+secretKeyRef:[ ]*\n[ ]+name: ' +
        [regex]::Escape($SecretName) + '[ ]*\n[ ]+key: ' + [regex]::Escape($ZoneRedisSecretVars.RedisAuthSecretKey) + '[ ]*\n(?![ ]+optional:)'
    Assert-True -Condition ($text -cmatch $pattern) -Because "${Label}:$SharedRedisEnvName 必须 secretKeyRef 到本 namespace 的 Secret $SecretName 的 $($ZoneRedisSecretVars.RedisAuthSecretKey) 键,且不写 optional"
}

# 一个服务 ConfigMap 里的共享 Redis 段:口令键全是空串;-EnvName 为空 = 不该有顶层 SharedRedisPasswordEnv,否则必须逐字等于它。
function Assert-SharedRedisConfigMap {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Output,
        [Parameter(Mandatory = $true)][string]$SvcName,
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$EnvName,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $spec = $SharedRedisServices[$SvcName]
    $prefix = "data.$($spec.File)."
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $Output -Name "go-svc-$SvcName-config")
    foreach ($key in @($spec.PasswordKeys)) {
        Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath ($prefix + $key)) -ceq '') -Because "${Label}:$SvcName 的 $key 必须是空串,口令不进 ConfigMap"
    }
    $envKey = $prefix + 'SharedRedisPasswordEnv'
    if ([string]::IsNullOrEmpty($EnvName)) {
        Assert-True -Condition (-not $flat.Scalars.Contains($envKey)) -Because "${Label}:$SvcName 口令为空时不写 SharedRedisPasswordEnv(产物与改动前逐字相同)"
    }
    else {
        Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath $envKey) -ceq $EnvName) -Because "${Label}:$SvcName 的 SharedRedisPasswordEnv 必须指名 Deployment 注入的 $EnvName"
    }
}

# 一份最小 manifest(Pod 模板手写了注解段,同 data-service / match 等):给 Add-SharedRedisAuthToManifest 的单测与期望指纹用。
# 期望指纹在它上面算,DryRun 里各服务与 gateway 的指纹都等于它,就说明指纹只由口令决定、与真实 manifest 的其余内容无关。
$SharedRedisSampleManifest = (@(
        'apiVersion: apps/v1'
        'kind: Deployment'
        'metadata:'
        '  name: sample'
        'spec:'
        '  template:'
        '    metadata:'
        '      labels:'
        '        app: sample'
        '      annotations:'
        '        prometheus.io/scrape: "true"'
        '        prometheus.io/path: /metrics'
        '    spec:'
        '      containers:'
        '        - name: sample'
        '          image: registry.invalid/sample:1'
        '          env:'
        '            - name: POD_IP'
        '              valueFrom:'
        '                fieldRef: {fieldPath: status.podIP}'
    ) -join "`n") + "`n"

# 在 -ReleaseProfileValue 档、口令 -Password 下调抽出来的 Add-SharedRedisAuthToManifest。脚本级口令用完即删(同 3a 的 Get-ExpectedZoneRedisAuthHash);
# $ReleaseProfile 按动态作用域给。
function Invoke-SharedRedisAuthRender {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Password,
        [Parameter(Mandatory = $true)][string]$ReleaseProfileValue,
        [Parameter(Mandatory = $true)][string]$Manifest,
        [switch]$HashOnly
    )
    try {
        $script:RedisPassword = $Password
        $ReleaseProfile = $ReleaseProfileValue
        return Add-SharedRedisAuthToManifest -SvcName 'sample' -ManifestContent $Manifest -HashOnly:$HashOnly
    }
    finally {
        Remove-Variable -Name RedisPassword -Scope Script -ErrorAction SilentlyContinue
    }
}

# dev 档带口令的 infra-up(参数同 $guildInfraArgs):全局服务的 ConfigMap 与 Deployment 都在里面。
$SharedRedisInfraPassword = 'contract-shared-redis-pw-11'
$sharedRedisInfraRun = Invoke-DeployDryRun -Arguments $guildInfraArgs -Env ($BattleTestEnv + @{ MMORPG_REDIS_PASSWORD = $SharedRedisInfraPassword })

Test-Case '共享 Redis 口令:契约表与 k8s_deploy.ps1 的两份服务名单一致(新增连共享 Redis 的服务要两边同加)' {
    Assert-Equal -Expected (@($SharedRedisServices.Keys | Sort-Object) -join ',') -Actual (@(Get-SharedRedisScriptList -Name 'SharedRedisAuthGoServices' | Sort-Object) -join ',') -Because '注入名单与本节的口令键契约表必须是同一批服务:漏一个,它的 ConfigMap 写了空口令却没人给它注入'
    Assert-Equal -Expected 'mail' -Actual (@(Get-SharedRedisScriptList -Name 'SharedRedisAuthHashOnlyGoServices') -join ',') -Because '只补指纹的只有 mail:它的 manifest 自带对 redis-auth 的可选引用'
    $expectedControl = @(@($SharedRedisServices.Keys | Where-Object { $SharedRedisServices[$_].Control }) + @('gateway') | Sort-Object) -join ','
    Assert-Equal -Expected $expectedControl -Actual (@(Get-SharedRedisScriptList -Name 'ControlRedisClientServices' | Sort-Object) -join ',') `
        -Because '控制域客户端名单(口令取控制端点)= 契约表里 Control 的 Go 服务 + gateway;漏一个,它会拿核心的口令去连控制集群,全线 WRONGPASS'
}

Test-Case 'Add-PodTemplateAnnotationEntry:已有 annotations: 段就追加到段末,没有就新建;同名键、流式写法拒绝;CRLF 保持' {
    $lf = $SharedRedisSampleManifest
    $out = Add-PodTemplateAnnotationEntry -SvcName 'sample' -ManifestContent $lf -Key 'mmorpg.io/sample-hash' -Value 'abc123abc123'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($out, '(?m)^      annotations:[ ]*$').Count) -Because '追加不能另起第二个 annotations: 段'
    Assert-True -Condition ($out -cmatch '(?m)^        prometheus\.io/path: /metrics\n        #[^\n]*\n        mmorpg\.io/sample-hash: "abc123abc123"\n    spec:') -Because '新键追加在段内最后一行之后(前面一行生成说明),与段内已有的键同缩进,值加双引号'
    $stripped = (@($out -split "`n") | Where-Object { $_ -notmatch 'mmorpg\.io/sample-hash|Add-PodTemplateAnnotationEntry' }) -join "`n"
    Assert-True -Condition ($stripped -ceq $lf) -Because '除新增的说明行与注解行外,原文逐字不变'

    $noBlock = $lf -replace '(?m)^      annotations:\n(?:        [^\n]*\n)+', ''
    Assert-True -Condition ($noBlock -notmatch 'annotations:') -Because '夹具前提:这一份没有 annotations: 段'
    $created = Add-PodTemplateAnnotationEntry -SvcName 'sample' -ManifestContent $noBlock -Key 'mmorpg.io/sample-hash' -Value 'abc123abc123'
    Assert-True -Condition ($created -cmatch '(?m)^      annotations:\n        mmorpg\.io/sample-hash: "abc123abc123"$') -Because '没有段时交给 Add-PodTemplateAnnotation 新建一段,新键在 annotations: 的下一行'

    $message = $null
    try { Add-PodTemplateAnnotationEntry -SvcName 'sample' -ManifestContent $out -Key 'mmorpg.io/sample-hash' -Value 'def456def456' | Out-Null } catch { $message = $_.Exception.Message }
    Assert-True -Condition ($null -ne $message -and $message.Contains('mmorpg.io/sample-hash')) -Because '段里已有同名键必须拒绝并点名(一处真相),不能写出重复键'
    $flow = $lf -replace '(?m)^      annotations:\n(?:        [^\n]*\n)+', "      annotations: {prometheus.io/scrape: `"true`"}`n"
    $message = $null
    try { Add-PodTemplateAnnotationEntry -SvcName 'sample' -ManifestContent $flow -Key 'mmorpg.io/sample-hash' -Value 'abc123abc123' | Out-Null } catch { $message = $_.Exception.Message }
    Assert-True -Condition ($null -ne $message -and $message.Contains('块式')) -Because '流式写法的 annotations 不猜怎么合并,直接拒绝'

    $crlfOut = Add-PodTemplateAnnotationEntry -SvcName 'sample' -ManifestContent ($lf -replace "`n", "`r`n") -Key 'mmorpg.io/sample-hash' -Value 'abc123abc123'
    Assert-True -Condition (-not ($crlfOut -replace "`r`n", '').Contains("`n")) -Because 'CRLF 的 manifest 里新增的行同样用 CRLF'
}

Test-Case 'Add-SharedRedisAuthToManifest:口令为空原样返回;有口令注入 secretKeyRef 与指纹,-HashOnly 只写指纹;指纹只由口令决定;生成期保护 fail-closed' {
    $lf = $SharedRedisSampleManifest
    Assert-True -Condition ((Invoke-SharedRedisAuthRender -Password '' -ReleaseProfileValue 'dev' -Manifest $lf) -ceq $lf) -Because 'dev 未注入:manifest 逐字不变(不注入、不写指纹)'
    $password = 'contract-shared-redis-unit-01'
    $out = Invoke-SharedRedisAuthRender -Password $password -ReleaseProfileValue 'prod' -Manifest $lf
    Assert-SharedRedisEnvRef -Doc $out -Label '最小 manifest'
    $hash = Get-SharedRedisAuthHash -Doc $out -Label '最小 manifest'
    Assert-True -Condition ($null -ne $hash) -Because '有口令必须写指纹'
    Assert-True -Condition (-not $out.Contains($password)) -Because 'manifest 里只有 Secret 引用与指纹,不出现口令明文'
    $otherManifest = $lf.Replace('prometheus.io/path: /metrics', 'prometheus.io/path: /other')
    Assert-Equal -Expected $hash -Actual (Get-SharedRedisAuthHash -Doc (Invoke-SharedRedisAuthRender -Password $password -ReleaseProfileValue 'dev' -Manifest $otherManifest) -Label '同口令另一份 manifest') -Because '指纹只由口令决定:与档位、manifest 其余内容无关(否则无关改动也会滚动)'
    $rotated = Get-SharedRedisAuthHash -Doc (Invoke-SharedRedisAuthRender -Password 'contract-shared-redis-unit-02' -ReleaseProfileValue 'prod' -Manifest $lf) -Label '换口令'
    Assert-True -Condition ($rotated -ne $hash) -Because "换口令指纹必须变(两者都是 $hash),否则只改 Secret 不会滚动"
    $hashOnly = Invoke-SharedRedisAuthRender -Password $password -ReleaseProfileValue 'prod' -Manifest $lf -HashOnly
    Assert-True -Condition (-not $hashOnly.Contains("name: $SharedRedisEnvName")) -Because '-HashOnly(mail)不注入 SHARED_REDIS_PASSWORD'
    Assert-Equal -Expected $hash -Actual (Get-SharedRedisAuthHash -Doc $hashOnly -Label '-HashOnly') -Because '-HashOnly 写同一个指纹'
    # 生成期保护(纵深防御,写路径入口的 Resolve-InjectedSecret 已先拒):未解析、非 dev 档的集群来源为空、字符集不合格一律 throw,报错点名、不回显值。
    # 核心来源(缺省 -SvcName 不在控制域名单里)在 prod 为空是合法的:核心单实例在非 dev 档不部署,口令恒为空串,空串 = 不注入。
    $controlSource = { param($Value) [pscustomobject]@{ SecretName = 'redis-control-auth'; SecretKey = 'password'; Password = $Value; InputEnv = 'MMORPG_CONTROL_REDIS_PASSWORD'; Cluster = $true } }
    foreach ($bad in @(
            @{ Why = '未解析'; Value = $null; Profile = 'dev'; Control = $false; Pattern = '未解析' }
            @{ Why = 'prod 控制集群空口令'; Value = ''; Profile = 'prod'; Control = $true; Pattern = 'MMORPG_CONTROL_REDIS_PASSWORD' }
            @{ Why = '核心口令含双引号'; Value = 'contract"shared-redis-03'; Profile = 'prod'; Control = $false; Pattern = 'MMORPG_REDIS_PASSWORD' }
            @{ Why = '控制集群口令含双引号'; Value = 'contract"shared-redis-03'; Profile = 'prod'; Control = $true; Pattern = 'MMORPG_CONTROL_REDIS_PASSWORD' }
        )) {
        $message = $null
        try {
            $script:RedisPassword = $bad.Value
            $ReleaseProfile = $bad.Profile
            if ($bad.Control) { Get-SharedRedisClientPassword -Source (& $controlSource $bad.Value) | Out-Null } else { Get-SharedRedisClientPassword | Out-Null }
        }
        catch { $message = $_.Exception.Message }
        finally { Remove-Variable -Name RedisPassword -Scope Script -ErrorAction SilentlyContinue }
        Assert-True -Condition ($null -ne $message -and $message.Contains($bad.Pattern)) -Because "$($bad.Why):必须 throw 并点名($($bad.Pattern))"
        Assert-True -Condition ($null -eq $message -or -not $message.Contains('shared-redis-03')) -Because "$($bad.Why):报错不回显口令"
    }
    try {
        $script:RedisPassword = ''
        $ReleaseProfile = 'prod'
        Assert-Equal -Expected '' -Actual (Get-SharedRedisClientPassword) -Because 'prod 的核心来源为空串放行(核心不部署;match、mail 的回落段不注入)'
    }
    finally { Remove-Variable -Name RedisPassword -Scope Script -ErrorAction SilentlyContinue }
}

Test-Case '共享 Redis 口令(prod zone-up):整份 DryRun 输出不含口令;zone 级 Go 服务 ConfigMap 口令为空串并指名变量,Deployment 经控制集群的 Secret 注入、带只哈希口令的指纹;gateway 只写引用;db 不连' {
    Assert-Equal -Expected 0 -Actual $prodRun.ExitCode -Because "prod DryRun 应当成功。输出: $($prodRun.Output)"
    foreach ($value in @($ProdEnv.MMORPG_REDIS_PASSWORD, $ProdControlRedisPassword)) {
        Assert-True -Condition (-not ([string]$prodRun.Output).Contains($value)) -Because 'prod DryRun 整份输出(ConfigMap、Deployment、Secret 意图行、计划行)里不得出现 Redis 口令明文'
    }
    # prod 开着控制集群(lib/deploy_capture.ps1 的 Add-PlayerRedisDeployFixture,口令 = $ProdControlRedisPassword):zone 级服务全是控制域客户端。
    $expected = Get-InjectedSecretFingerprint -SecretName $ControlRedisClientHashPurpose -Value $ProdControlRedisPassword
    foreach ($svc in @($SharedRedisServices.Keys | Where-Object { $SharedRedisServices[$_].Zone })) {
        Assert-True -Condition $SharedRedisServices[$svc].Control -Because "前提:zone 级的 $svc 是控制域客户端"
        Assert-SharedRedisConfigMap -Output $prodRun.Output -SvcName $svc -EnvName $SharedRedisEnvName -Label 'prod'
        $doc = Select-WorkloadSecretDoc -Output $prodRun.Output -Name $svc -Label "prod $svc"
        Assert-SharedRedisEnvRef -Doc $doc -Label "prod $svc" -SecretName $ControlRedisAuthSecretName
        Assert-Equal -Expected $expected -Actual (Get-SharedRedisAuthHash -Doc $doc -Label "prod $svc") -Because "prod ${svc}:Pod 模板的口令指纹只由控制集群的口令决定(用途串 $ControlRedisClientHashPurpose)"
    }
    # gateway:ConfigMap 只写对容器环境变量的引用(-ceq 区分大小写,钉的是生成器写出的字面量,与注入的 env 名逐字一致),Deployment 同样注入、带同一个指纹。
    $gatewayFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $prodRun.Output -Name 'java-svc-gateway-config')
    $gatewayRef = Get-FlatValue -Flat $gatewayFlat -KeyPath 'data.application.yaml.spring.data.redis.password'
    Assert-True -Condition ($gatewayRef -ceq ('${' + $SharedRedisEnvName + '}')) -Because "gateway 的 spring.data.redis.password 只能是对 $SharedRedisEnvName 的引用(不带缺省值:变量缺失时 @Value 解析失败,gateway 拒启)"
    $gatewayDoc = Select-WorkloadSecretDoc -Output $prodRun.Output -Name 'gateway' -Label 'prod gateway'
    Assert-SharedRedisEnvRef -Doc $gatewayDoc -Label 'prod gateway' -SecretName $ControlRedisAuthSecretName
    Assert-Equal -Expected $expected -Actual (Get-SharedRedisAuthHash -Doc $gatewayDoc -Label 'prod gateway') -Because 'gateway 的限流在控制域:与 Go 服务是同一个口令、同一个指纹'
    # db 不连共享 Redis:ConfigMap 不指名变量,Deployment 不注入、不带指纹。
    $dbFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $prodRun.Output -Name 'go-svc-db-config')
    Assert-True -Condition (-not $dbFlat.Scalars.Contains('data.db.yaml.SharedRedisPasswordEnv')) -Because 'db 不连共享 Redis,不写 SharedRedisPasswordEnv'
    $dbDoc = Select-WorkloadSecretDoc -Output $prodRun.Output -Name 'db' -Label 'prod db'
    Assert-True -Condition (-not $dbDoc.Contains($SharedRedisEnvName) -and -not $dbDoc.Contains($SharedRedisHashKey)) -Because 'db 的工作负载不注入共享 Redis 口令、不带它的指纹'
    # zone namespace 的 Secret redis-control-auth 副本(Apply-Zone 开头)先于第一个引用它的工作负载。
    $secretLine = [regex]::Match($prodRun.Output, '(?m)^\[dry-run\] kubectl apply -n mmorpg-zone-contract-test -f -   # Secret ' + [regex]::Escape($ControlRedisAuthSecretName) + ' \(key ' + [regex]::Escape($ZoneRedisSecretVars.RedisAuthSecretKey) + '; value hidden\)')
    $firstRef = ([string]$prodRun.Output).IndexOf("- name: $SharedRedisEnvName")
    Assert-True -Condition ($secretLine.Success -and $firstRef -gt $secretLine.Index) -Because "zone namespace 的 Secret $ControlRedisAuthSecretName 必须先于引用它的 Go 服务 / gateway 落地(secretKeyRef 不是 optional)"
}

Test-Case '共享 Redis 口令(dev 基线,不注入):ConfigMap 各段口令为空串、不写 SharedRedisPasswordEnv,Deployment 不注入、不带指纹(产物与改动前逐字相同)' {
    # 跑测进程不设 MMORPG_REDIS_PASSWORD(同 3a 的 dev 基线约定);设了的话下面会红,而不是静默放过。
    foreach ($case in @(@{ Label = 'dev zone-up'; Output = [string]$devOut; Zone = $true }, @{ Label = 'dev infra-up'; Output = [string]$guildInfraRun.Output; Zone = $false })) {
        Assert-True -Condition (-not $case.Output.Contains($SharedRedisHashKey)) -Because "$($case.Label):口令为空不写共享 Redis 口令指纹"
        Assert-NotMatch -Text $case.Output -Pattern ('(?m)^[ ]*- name: ' + $SharedRedisEnvName + '[ ]*\r?$') -Because "$($case.Label):口令为空不注入 $SharedRedisEnvName(Secret redis-auth 已被删,引用它的 Pod 会起不来)"
        Assert-NotMatch -Text $case.Output -Pattern ('SharedRedisPasswordEnv: ' + $SharedRedisEnvName) -Because "$($case.Label):口令为空不写 SharedRedisPasswordEnv"
        foreach ($svc in @($SharedRedisServices.Keys | Where-Object { [bool]$SharedRedisServices[$_].Zone -eq $case.Zone })) {
            Assert-SharedRedisConfigMap -Output $case.Output -SvcName $svc -EnvName '' -Label $case.Label
        }
    }
}

Test-Case '共享 Redis 口令(带口令的 infra-up):全局服务只写变量名、经 Secret 注入并带指纹;mail 只补指纹;chat / rank / 路由服不连共享 Redis;整份输出不含口令' {
    Assert-Equal -Expected 0 -Actual $sharedRedisInfraRun.ExitCode -Because "带口令的 infra-up DryRun 应当成功。输出: $($sharedRedisInfraRun.Output)"
    $out = [string]$sharedRedisInfraRun.Output
    Assert-True -Condition (-not $out.Contains($SharedRedisInfraPassword)) -Because 'infra-up DryRun 整份输出里不得出现共享 Redis 口令明文'
    $expected = Get-SharedRedisAuthHash -Doc (Invoke-SharedRedisAuthRender -Password $SharedRedisInfraPassword -ReleaseProfileValue 'dev' -Manifest $SharedRedisSampleManifest) -Label '期望指纹(infra 口令)'
    foreach ($svc in @($SharedRedisServices.Keys | Where-Object { -not $SharedRedisServices[$_].Zone })) {
        Assert-SharedRedisConfigMap -Output $out -SvcName $svc -EnvName $SharedRedisEnvName -Label 'infra-up'
        $doc = Select-WorkloadSecretDoc -Output $out -Name $svc -Label "infra-up $svc"
        Assert-SharedRedisEnvRef -Doc $doc -Label "infra-up $svc"
        Assert-Equal -Expected $expected -Actual (Get-SharedRedisAuthHash -Doc $doc -Label "infra-up $svc") -Because "infra-up ${svc}:Pod 模板的口令指纹只由口令决定"
    }
    # mail:ConfigMap 仍写它自己的 SharedRedisPasswordEnv: MMORPG_MAIL_REDIS_PASSWORD,manifest 里对 redis-auth 的可选引用不变,只多一条指纹。
    $mailFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'go-svc-mail-config')
    Assert-Equal -Expected 'MMORPG_MAIL_REDIS_PASSWORD' -Actual (Get-FlatValue -Flat $mailFlat -KeyPath 'data.mail.yaml.SharedRedisPasswordEnv') -Because 'mail 的口令来源不变'
    $mailDoc = Select-WorkloadSecretDoc -Output $out -Name 'mail' -Label 'infra-up mail'
    Assert-True -Condition (-not $mailDoc.Contains("name: $SharedRedisEnvName")) -Because 'mail 不再多注入一份 SHARED_REDIS_PASSWORD'
    $mailRef = '(?m)^[ ]*- name: MMORPG_MAIL_REDIS_PASSWORD[ ]*\n[ ]+valueFrom:[ ]*\n[ ]+secretKeyRef: \{name: ' + [regex]::Escape($ZoneRedisSecretVars.RedisAuthSecretName) + ', key: ' + [regex]::Escape($ZoneRedisSecretVars.RedisAuthSecretKey) + ', optional: true\}'
    Assert-True -Condition ($mailDoc -cmatch $mailRef) -Because 'mail 仍经 manifest 自带的可选引用拿口令'
    Assert-Equal -Expected $expected -Actual (Get-SharedRedisAuthHash -Doc $mailDoc -Label 'infra-up mail') -Because 'mail 补上同一个口令指纹,换口令时一起滚动'
    # 不连共享 Redis 的全局服务:ConfigMap 不指名变量,Deployment 不注入、不带指纹。
    foreach ($svc in @('chat', 'rank', 'client-rpc-router')) {
        $doc = Select-WorkloadSecretDoc -Output $out -Name $svc -Label "infra-up $svc"
        Assert-True -Condition (-not $doc.Contains($SharedRedisEnvName) -and -not $doc.Contains($SharedRedisHashKey)) -Because "${svc} 不连共享 Redis,工作负载不注入口令、不带指纹"
        $cm = Select-ManifestByName -Output $out -Name "go-svc-$svc-config"
        Assert-True -Condition ($null -ne $cm -and -not $cm.Contains('SharedRedisPasswordEnv')) -Because "${svc} 的 ConfigMap 不写 SharedRedisPasswordEnv"
    }
    # infra namespace 的 Secret redis-auth(Apply-Infra 的 Redis 分支)先于第一个引用它的全局服务。
    $secretLine = [regex]::Match($out, '(?m)^\[dry-run\] kubectl apply -n contract-battle-infra -f -   # Secret ' + [regex]::Escape($ZoneRedisSecretVars.RedisAuthSecretName) + ' \(key ' + [regex]::Escape($ZoneRedisSecretVars.RedisAuthSecretKey) + '; value hidden\)')
    $firstRef = $out.IndexOf("- name: $SharedRedisEnvName")
    Assert-True -Condition ($secretLine.Success -and $firstRef -gt $secretLine.Index) -Because 'infra 的 Secret redis-auth 必须先于引用它的全局 Go 服务落地(secretKeyRef 不是 optional)'
}

# ─────────────────────────────────────────────────────────────────
# 工作负载密钥只放 K8s Secret(2026-11-10,docs/design/workload-secrets-via-k8s-secret.md)
# ─────────────────────────────────────────────────────────────────
# gate / battle / 观战令牌、login 的 HMAC 密钥、match 运营入口密钥:ConfigMap 只写空串或变量名,工作负载经 secretKeyRef 注入、Pod 模板带
# 只哈希这把密钥的指纹。数据库口令不走这条路:写者常驻进程与迁移 Job 读运维预置 Secret 里的配置(每个槽位一个专用账号),route-tool 的
# Job 用 data-service 的 schema 身份(k8s_route_tool.tests.ps1 钉住),部署脚本不解析、不注入任何共享数据库口令。断言工具与契约表
# $WorkloadSecretSpecs 在文件开头($devOut 之后),前面改写过的几条单项用例也用它们。复用 $prodRun(prod zone-up,ProdEnv 每把一个独特值);
# 另起 1 个 DryRun:dev 档 infra-up(参数同 $guildInfraArgs),环境里留一个独特值的旧变量 MMORPG_MYSQL_PASSWORD,核它不进输出。断言一律不回显值。

Test-Case '工作负载密钥:k8s_deploy.ps1 的目录表与契约表逐项一致;目录里没有共享数据库口令,部署脚本不解析 MMORPG_MYSQL_PASSWORD、不给任何 ConfigMap 追加 MySQLPasswordEnv' {
    $assign = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$script:WorkloadSecretCatalog' }, $true)
    Assert-True -Condition ($null -ne $assign) -Because 'k8s_deploy.ps1 里必须有 $script:WorkloadSecretCatalog'
    # 只求值右边的字面量:取值脚本块在部署写路径上才调用,这里只读形状。
    $catalog = & ([scriptblock]::Create($assign.Right.Extent.Text))
    Assert-Equal -Expected (@($WorkloadSecretSpecs.Keys) -join ',') -Actual (@($catalog.Keys) -join ',') -Because '两边的 Secret 名与顺序必须一致'
    foreach ($name in $WorkloadSecretSpecs.Keys) {
        Assert-Equal -Expected $WorkloadSecretSpecs[$name].Env -Actual $catalog[$name].Env -Because "$name 的变量名"
        Assert-Equal -Expected $WorkloadSecretSpecs[$name].Key -Actual $catalog[$name].SecretKey -Because "$name 的键"
        Assert-Equal -Expected (@($WorkloadSecretSpecs[$name].Consumers) -join ',') -Actual (@($catalog[$name].Consumers) -join ',') -Because "$name 的消费者"
    }
    # 写者常驻进程与迁移 Job 都不挂部署脚本渲染的 ConfigMap(Add-SqlWriterBootManifest、Add-SchemaPermissionManifest 换成运维预置的 Secret);
    # 直接挂 data-service ConfigMap 的 route-tool Job 用 schema 身份的连接串。所以目录里没有数据库口令,部署脚本也不解析、不指名它。
    $deployText = $deadlineDeployAst.Extent.Text
    foreach ($envName in @('MMORPG_MYSQL_PASSWORD', 'MMORPG_GATEWAY_DB_PASSWORD')) {
        Assert-True -Condition (-not (@($catalog.Keys | ForEach-Object { $catalog[$_].Env }) -ccontains $envName)) -Because "目录里不得有共享数据库口令 $envName"
        Assert-NotMatch -Text $deployText -Pattern ('-EnvName\s+["'']' + $envName + '["'']') -Because "部署脚本不解析 $envName(它没有读者)"
    }
    Assert-True -Condition (-not $deployText.Contains('MySQLPasswordEnv') -and -not $deployText.Contains("'mysql-auth'")) -Because '不给任何 ConfigMap 追加 MySQLPasswordEnv,不建 Secret mysql-auth'
}

Test-Case '工作负载密钥:迁移 Job 与 route-tool Job 的清单都不引用共享数据库口令;route-tool 的连库身份是 data-service 的 schema 身份(dsn 与 principal 出自同一份 Secret,不是 optional)' {
    foreach ($file in @('db-migrate.yaml', 'data-service-migrate.yaml', 'trade-migrate.yaml', 'friend-migrate.yaml', 'player-inbox-migrate.yaml', 'data-service-route-tool.yaml')) {
        $text = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) "deploy/k8s/manifests/go-svc/$file"))
        Assert-True -Condition (-not $text.Contains('MMORPG_MYSQL_PASSWORD') -and -not $text.Contains('mysql-auth')) -Because "${file}:不注入共享数据库口令(迁移 Job 的配置来自 schemaConfigSecret,route-tool 用 schema 身份的连接串)"
    }
    $text = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/data-service-route-tool.yaml')) -replace "`r`n", "`n"
    foreach ($pair in @(@('MMORPG_SQL_SCHEMA_DSN', 'dsn'), @('MMORPG_SQL_SCHEMA_PRINCIPAL', 'principal'))) {
        $pattern = '(?m)^[ ]+- name: ' + $pair[0] + '\n[ ]+valueFrom:\n[ ]+secretKeyRef: \{name: PLACEHOLDER_SCHEMA_PERMISSION_SECRET, key: ' + $pair[1] + ', optional: false\}$'
        Assert-Match -Text $text -Pattern $pattern -Because "route-tool 的 $($pair[0]) 来自 schema 身份 Secret 的键 $($pair[1])(k8s_route_tool.ps1 按 SQL boot 目录替换占位)"
    }
    # 只看 env 条目:模板文件头的注释为了说明跑法会提到这几个变量名。
    Assert-NotMatch -Text $text -Pattern '(?m)^[ ]+- name: (MMORPG_SQL_MAINTENANCE_DSN|MMORPG_SQL_OPERATOR_PRINCIPAL|MMORPG_SQL_PHYSICAL_AUTHORITY_SHA256)[ ]*$' -Because '维护身份不进集群:freeze / unfreeze 在运维机上跑'
}

Test-Case '工作负载密钥(prod zone-up):整份 DryRun 输出不含任何一把的值;ConfigMap 只写空串或变量名;每个消费者经 Secret 注入并带指纹,不读的不注入,写者不拿共享数据库口令;Secret 先于引用、每把只写一次' {
    $out = [string]$prodRun.Output
    foreach ($envName in @('MMORPG_GATE_TOKEN_SECRET', 'MMORPG_SPECTATE_TOKEN_SECRET', 'MMORPG_LOGIN_QUEUE_TOKEN_SECRET',
            'MMORPG_INTERNAL_AUTH_SIGNING_KEY', 'MMORPG_GATEWAY_ADMIN_API_KEY')) {
        Assert-True -Condition (-not $out.Contains([string]$ProdEnv[$envName])) -Because "prod DryRun 整份输出(ConfigMap、工作负载、Secret 意图行)里不得出现 $envName 的值"
    }
    $dsFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'go-svc-data-service-config')
    Assert-True -Condition ((Get-FlatValue -Flat $dsFlat -KeyPath 'data.data_service.yaml.SnapshotMySQL.Password') -ceq '') -Because 'data-service 的口令写显式空串(不写会落回缺省值 apppass123,被当成字面量而拒绝)'
    Assert-True -Condition (-not $dsFlat.Scalars.Contains('data.data_service.yaml.MySQLPasswordEnv')) -Because 'data-service 的 ConfigMap 不指名口令变量:挂它的 route-tool Job 用 schema 身份的连接串'
    $gwFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'java-svc-gateway-config')
    Assert-True -Condition ((Get-FlatValue -Flat $gwFlat -KeyPath 'data.application.yaml.spring.datasource.password') -ceq '') -Because 'gateway 数据源口令不进模板:gateway 是写者,运行配置在 runtimeConfigSecret 里,口令填它这个槽位的'
    # 写者(db、data-service、gateway)一把数据库口令都不拿;它们各自要的别的密钥照常注入。
    $expectations = [ordered]@{
        'gate'          = @('gate-token', 'spectate-token')
        'login'         = @('gate-token', 'login-queue-token')
        'scene-manager' = @('gate-token')
        'db'            = @()
        'data-service'  = @()
        'gateway'       = @('gate-token')
    }
    foreach ($workload in $expectations.Keys) {
        $doc = Select-WorkloadSecretDoc -Output $out -Name $workload -Label "prod $workload"
        foreach ($secretName in $WorkloadSecretSpecs.Keys) {
            if ($expectations[$workload] -contains $secretName) {
                Assert-WorkloadSecretEnvRef -Doc $doc -SecretName $secretName -Label "prod $workload"
                Assert-WorkloadSecretHash -Doc $doc -SecretName $secretName -Value ([string]$ProdEnv[$WorkloadSecretSpecs[$secretName].Env]) -Label "prod $workload"
            }
            else {
                Assert-NoWorkloadSecret -Doc $doc -SecretName $secretName -Label "prod $workload"
            }
        }
    }
    foreach ($secretName in @('gate-token', 'spectate-token', 'login-queue-token')) {
        $pattern = '(?m)^\[dry-run\] kubectl apply -n mmorpg-zone-contract-test -f -   # Secret ' + [regex]::Escape($secretName) + ' \(key ' + [regex]::Escape($WorkloadSecretSpecs[$secretName].Key) + '; value hidden\)'
        $line = [regex]::Match($out, $pattern)
        $firstRef = $out.IndexOf("- name: $($WorkloadSecretSpecs[$secretName].Env)")
        Assert-True -Condition ($line.Success -and $firstRef -gt $line.Index) -Because "zone namespace 的 Secret $secretName 必须先于引用它的工作负载落地(secretKeyRef 不是 optional)"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($out, $pattern).Count) -Because "同一次运行里 Secret $secretName 只写一次"
    }
    # prod 的 ProdEnv 不给 MMORPG_MYSQL_PASSWORD 也照常出产物($prodRun 成功):部署脚本不再要它。
    Assert-NotMatch -Text $out -Pattern '# Secret mysql-auth ' -Because '不建 Secret mysql-auth:route-tool 的 Job 用 schema 身份,写者与迁移 Job 用运维预置 Secret 里的槽位账号'
    Assert-NotMatch -Text $out -Pattern '(?m)^[ ]*- name: MMORPG_MYSQL_PASSWORD[ ]*\r?$' -Because 'zone-up 的工作负载(写者与迁移 Job)都不引用共享数据库口令'
    Assert-True -Condition (-not $out.Contains('gateway-db-auth')) -Because 'gateway 数据源口令不再有 Secret:写者的数据源账号在 runtimeConfigSecret 里'
}

# 旧的部署输入 MMORPG_MYSQL_PASSWORD 已没有读者;运维机上残留这个变量时,它的值也不得进任何产物。
$WorkloadSecretInfraMysqlPassword = 'contract-workload-mysql-pw-0123'
$workloadSecretInfraRun = Invoke-DeployDryRun -Arguments $guildInfraArgs -Env ($BattleTestEnv + @{ MMORPG_MYSQL_PASSWORD = $WorkloadSecretInfraMysqlPassword })

Test-Case '工作负载密钥(dev infra-up):battle 经 infra namespace 的 Secret 注入并带指纹,整份输出不含值;全局写者的 ConfigMap 口令写空串、不指名变量,工作负载不拿共享数据库口令,残留的 MMORPG_MYSQL_PASSWORD 不进产物;Secret 先于引用' {
    Assert-Equal -Expected 0 -Actual $workloadSecretInfraRun.ExitCode -Because "infra-up DryRun 应当成功。输出: $($workloadSecretInfraRun.Output)"
    $out = [string]$workloadSecretInfraRun.Output
    foreach ($value in @($WorkloadSecretInfraMysqlPassword, $BattleTestEnv.MMORPG_BATTLE_TOKEN_SECRET, $BattleTestEnv.MMORPG_GATE_TOKEN_SECRET)) {
        Assert-True -Condition (-not $out.Contains($value)) -Because 'infra-up 整份输出不得出现任何工作负载密钥的值'
    }
    foreach ($svc in @('trade', 'friend', 'player-inbox')) {
        $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name "go-svc-$svc-config")
        $file = ($svc -replace '-', '_') + '.yaml'
        Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath "data.$file.MySQL.Password") -ceq '') -Because "$svc 的 MySQL 口令明文不进 ConfigMap(它只是运维抄进 runtimeConfigSecret / schemaConfigSecret 的模板)"
        Assert-True -Condition (-not $flat.Scalars.Contains("data.$file.MySQLPasswordEnv")) -Because "$svc 的 ConfigMap 不指名口令变量:写者用槽位账号,部署脚本不注入数据库口令"
        $doc = Select-WorkloadSecretDoc -Output $out -Name $svc -Label "infra-up $svc"
        Assert-NotMatch -Text $doc -Pattern 'MMORPG_MYSQL_PASSWORD|mysql-auth' -Because "infra-up ${svc}:工作负载不拿共享数据库口令"
    }
    $battle = Select-WorkloadSecretDoc -Output $out -Name 'battle' -Label 'infra-up battle'
    foreach ($secretName in @('battle-token', 'gate-token')) { Assert-WorkloadSecretEnvRef -Doc $battle -SecretName $secretName -Label 'infra-up battle' }
    Assert-NotMatch -Text $battle -Pattern 'MMORPG_MYSQL_PASSWORD|mysql-auth' -Because 'infra-up battle 不拿共享数据库口令'
    foreach ($secretName in @('battle-token', 'gate-token')) {
        $pattern = '(?m)^\[dry-run\] kubectl apply -n contract-battle-infra -f -   # Secret ' + [regex]::Escape($secretName) + ' \(key '
        $line = [regex]::Match($out, $pattern)
        $firstRef = $out.IndexOf("- name: $($WorkloadSecretSpecs[$secretName].Env)")
        Assert-True -Condition ($line.Success -and $firstRef -gt $line.Index) -Because "infra namespace 的 Secret $secretName 必须先于引用它的工作负载落地"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($out, $pattern).Count) -Because "同一次运行里 Secret $secretName 只写一次"
    }
    Assert-NotMatch -Text $out -Pattern '# Secret mysql-auth ' -Because '部署脚本不建 Secret mysql-auth'
    Assert-NotMatch -Text $out -Pattern '(?m)^[ ]*- name: MMORPG_MYSQL_PASSWORD[ ]*\r?$' -Because '全局写者与它们的迁移 Job 都不引用共享数据库口令'
}

Test-Case '玩家域 Redis 口令(prod,开集群):注入了 PLAYER_REDIS_PASSWORD 的 Go 服务都带 mmorpg.io/player-redis-auth-hash 指纹,值只由玩家域口令决定' {
    $docs = @(foreach ($block in (Get-ManifestBlocks -Output $prodRun.Output)) {
            foreach ($doc in (($block -replace "`r`n", "`n") -split '(?m)^---[ \t]*$')) {
                # C++ scene 另有自己的配置指纹(mmorpg.io/player-redis-config-hash),这里只看 Go 服务(不挂 /app/bin/etc)。
                if ($doc -cmatch '(?m)^kind:[ \t]*(Deployment|StatefulSet)[ \t]*$' -and $doc -cmatch '(?m)^[ ]*- name: PLAYER_REDIS_PASSWORD[ ]*$' -and $doc -notmatch 'mountPath: /app/bin/etc') { $doc }
            }
        })
    Assert-True -Condition ($docs.Count -gt 0) -Because 'prod 档开了玩家域集群(Add-PlayerRedisDeployFixture),应当有 Go 服务注入 PLAYER_REDIS_PASSWORD(夹具前提)'
    # 口令:ProdEnv 给了就用它,没给时是 Add-PlayerRedisDeployFixture 补的夹具值。
    $playerRedisPassword = if ($ProdEnv.ContainsKey('MMORPG_PLAYER_REDIS_PASSWORD')) { [string]$ProdEnv.MMORPG_PLAYER_REDIS_PASSWORD } else { 'contract-player-redis-pw-01' }
    $sha256 = [System.Security.Cryptography.SHA256]::Create()
    try { $bytes = $sha256.ComputeHash([System.Text.Encoding]::UTF8.GetBytes("player-redis/go`n$playerRedisPassword")) } finally { $sha256.Dispose() }
    $expected = (($bytes | ForEach-Object { $_.ToString('x2') }) -join '').Substring(0, 12)
    foreach ($doc in $docs) {
        $name = [regex]::Match($doc, '(?m)^  name:[ \t]*(\S+)').Groups[1].Value
        $found = [regex]::Matches($doc, '(?m)^[ ]+mmorpg\.io/player-redis-auth-hash: "(?<hash>[0-9a-f]{12})"[ ]*$')
        Assert-True -Condition ($found.Count -eq 1 -and $found[0].Groups['hash'].Value -ceq $expected) -Because "prod ${name}:注入了玩家域口令就要恰好带一条它的指纹(只哈希口令,夹具口令见 Add-PlayerRedisDeployFixture)"
    }
}

Test-Case '部署输出先后固定:Get-GlobalGoSvcNames 按名字排序,$JavaSvcCatalogue.Keys 的每一处遍历都排序(哈希表的先后每个进程都可能不同)' {
    $fn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Get-GlobalGoSvcNames' }, $true)
    Assert-True -Condition ($null -ne $fn) -Because 'k8s_deploy.ps1 必须有 Get-GlobalGoSvcNames'
    $GoSvcCatalogue = @{}
    foreach ($name in @('zeta', 'alpha', 'mike', 'echo', 'kilo', 'bravo', 'yankee', 'delta')) { $GoSvcCatalogue[$name] = @{ Global = $true } }
    $GoSvcCatalogue['zone-only'] = @{ Global = $false }
    Assert-Equal -Expected 'alpha,bravo,delta,echo,kilo,mike,yankee,zeta' -Actual (@(& $fn.Body.GetScriptBlock()) -join ',') -Because '全局服务按名字排序,apply 先后与 DryRun 输出才稳定'
    $text = $deadlineDeployAst.Extent.Text
    $all = [regex]::Matches($text, '\$JavaSvcCatalogue\.Keys').Count
    $sorted = [regex]::Matches($text, '\$JavaSvcCatalogue\.Keys \| Sort-Object').Count
    Assert-True -Condition ($all -gt 0 -and $all -eq $sorted) -Because "遍历 `$JavaSvcCatalogue.Keys 的地方都要排序(共 $all 处,排了序的 $sorted 处)"
}

Test-Case '纯函数 Assert-SpringPlaceholderSafe:经 Spring 占位交给 gateway 的密钥含 "${" 一律拒绝且只点变量名、不回显值;单独的 "$" 与空值放行;部署 gateway 时三把密钥都过它' {
    $fn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Assert-SpringPlaceholderSafe' }, $true)
    Assert-True -Condition ($null -ne $fn) -Because 'k8s_deploy.ps1 必须有 Assert-SpringPlaceholderSafe'
    $assert = $fn.Body.GetScriptBlock()
    foreach ($value in @('', 'plain-value-with-$dollar-0123456789abcdef', 'p@ss$word{not-a-placeholder}0123456789')) {
        $message = ''
        try { & $assert -EnvName 'MMORPG_GATE_TOKEN_SECRET' -Value $value } catch { $message = $_.Exception.Message }
        Assert-Equal -Expected '' -Actual $message -Because '不含 "${" 的值必须放行(单独的 "$" 不触发 Spring 递归解析)'
    }
    $secret = 'abc${HOME}def-0123456789abcdef0123'
    $message = ''
    try { & $assert -EnvName 'MMORPG_GATEWAY_ADMIN_API_KEY' -Value $secret } catch { $message = $_.Exception.Message }
    Assert-True -Condition ($message.Contains('MMORPG_GATEWAY_ADMIN_API_KEY')) -Because '含 "${" 必须拒绝并点名变量'
    Assert-True -Condition (-not $message.Contains($secret) -and -not $message.Contains('HOME')) -Because '报错不得回显值'
    # Initialize-InjectedSecrets 在部署 gateway 时对 gate 令牌、共享 Redis 口令、管理面口令都调了它(gateway 的 ConfigMap 以 ${...} 引用这三把)。
    $init = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Initialize-InjectedSecrets' }, $true)
    $loop = [regex]::Match($init.Extent.Text, 'foreach \(\$springSecret in @\((?<list>[\s\S]*?)\)\) \{\s*Assert-SpringPlaceholderSafe')
    Assert-True -Condition $loop.Success -Because 'Initialize-InjectedSecrets 里要有对 gateway 密钥逐个调用 Assert-SpringPlaceholderSafe 的循环'
    foreach ($envName in @('MMORPG_GATE_TOKEN_SECRET', 'MMORPG_GATEWAY_ADMIN_API_KEY')) {
        Assert-True -Condition ($loop.Groups['list'].Value.Contains("'$envName'")) -Because "$envName 经 Spring 占位交给 gateway,必须在检查清单里"
    }
    # Redis 口令按 gateway 实际的来源查(控制端点:staging / prod 是控制集群的口令),不写死核心的变量名。
    Assert-True -Condition ($loop.Groups['list'].Value.Contains('@{ Env = $gatewayRedisSource.InputEnv; Value = [string]$gatewayRedisSource.Password }')) -Because 'gateway 的 Redis 口令经 Spring 占位交给 gateway,必须在检查清单里'
    Assert-True -Condition ($init.Extent.Text.Contains('$gatewayRedisSource = Get-SharedRedisClientSource -SvcName ''gateway''')) -Because 'Redis 口令的来源与注入同一处(Get-SharedRedisClientSource)'
    # 数据源口令不经 Spring 占位:gateway 是写者,口令写在 runtimeConfigSecret 的配置里,部署脚本既不解析也不注入它。
    Assert-True -Condition (-not $init.Extent.Text.Contains('MMORPG_GATEWAY_DB_PASSWORD')) -Because 'Initialize-InjectedSecrets 不再解析 gateway 数据源口令(它没有读者)'
}

# ─────────────────────────────────────────────────────────────────
# login 第三方登录(微信 / QQ):AuthProviders 渲染与微信 AppSecret 注入
# ─────────────────────────────────────────────────────────────────
# 链路:-LoginWeChatAppId → login ConfigMap 的 AuthProviders.WeChat(AppId + AppSecretEnv: LOGIN_WECHAT_APP_SECRET);环境变量
# MMORPG_LOGIN_WECHAT_APP_SECRET → zone namespace 的 Secret login-oauth(key wechat-app-secret)→ login 容器 env LOGIN_WECHAT_APP_SECRET
# (secretKeyRef)+ Pod 模板指纹注解 mmorpg.io/login-oauth-secret-hash。-LoginQQAppId 只写 AuthProviders.QQ.AppId,不建 Secret。
# Go 侧契约见 go/login/internal/config/config.go WeChatAuthConf / QQAuthConf 与 auth_providers.go(不展开 ${VAR}、生产只认 AppSecretEnv、
# Endpoint 生产只认 https)。实现在 k8s_deploy.ps1 的 Get-LoginAuthProviderParamErrors / New-LoginAuthProvidersYaml / Assert-LoginAuthProviderParams /
# Resolve-LoginWeChatAppSecret / Apply-OneGoSvc。纯函数按 AST 抽出来直接调(与上文 New-LoginQueueYaml 同一做法);
# Get-InjectedSecretFingerprint 一并抽出,用来核对注解值就是 login-oauth 这把密钥的指纹。
# 端到端另起 4 个 DryRun 子进程,都带 -SkipJavaSvc(本节只看 login);基线不配第三方登录的断言复用 $devOut。
$LoginAuthFunctionNames = @('Get-LoginAuthProviderParamErrors', 'New-LoginAuthProvidersYaml', 'Resolve-LoginWeChatAppSecret', 'Get-InjectedSecretFingerprint')
foreach ($loginAuthFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($LoginAuthFunctionNames -contains $loginAuthFnAst.Name) {
        Set-Item -Path "Function:script:$($loginAuthFnAst.Name)" -Value $loginAuthFnAst.Body.GetScriptBlock()
    }
}
foreach ($loginAuthFnName in $LoginAuthFunctionNames) {
    if (-not (Test-Path "Function:$loginAuthFnName")) { throw "k8s_deploy.ps1 缺少函数 $loginAuthFnName(第三方登录的渲染 / 校验 / 密钥解析被删了?后续断言无意义)" }
}

$LoginWeChatTestAppId = 'wx0123456789abcdef'
$LoginQQTestAppId = '101234567'
# ≥16 位、非占位、不含首尾空白与 ${,与 $ProdEnv 里的各密钥都不同;用来断言它不出现在任何输出里。
$LoginWeChatTestSecret = 'contract-wechat-app-secret-0123456789ab'
$LoginWeChatSandbox = 'http://login-oauth-mock.contract:18090'
$LoginAuthStagingImage = 'ghcr.io/luyuancpp/mmorpg-node:0123456789ab'
$LoginAuthDevArgs = $BaseArgs + @('-SkipJavaSvc')
# dev:微信(含 AllowOpenId 与沙箱 http Endpoint)+ QQ。
$loginAuthDevRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @(
        '-LoginWeChatAppId', $LoginWeChatTestAppId, '-LoginWeChatEndpoint', $LoginWeChatSandbox, '-LoginWeChatAllowOpenId',
        '-LoginQQAppId', $LoginQQTestAppId)) -Env @{ MMORPG_LOGIN_WECHAT_APP_SECRET = $LoginWeChatTestSecret }
# dev:只配 QQ。微信密钥变量照样给值,证明不配微信时它既不被读进 Secret、也不出现在输出里。
$loginAuthQQOnlyRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @('-LoginQQAppId', $LoginQQTestAppId)) -Env @{ MMORPG_LOGIN_WECHAT_APP_SECRET = $LoginWeChatTestSecret }
# 负向:dev 档给了微信 AppId 却没设密钥(dev 也没有回落值)。
$loginAuthNoSecretRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @('-LoginWeChatAppId', $LoginWeChatTestAppId)) -Env @{ MMORPG_LOGIN_WECHAT_APP_SECRET = '' }
# 负向:staging 档给了 http Endpoint。密钥都给齐,拒绝只能来自参数门禁。
$loginAuthStagingEnv = @{} + $ProdEnv
$loginAuthStagingEnv['MMORPG_LOGIN_WECHAT_APP_SECRET'] = $LoginWeChatTestSecret
$loginAuthStagingHttpRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @(
        '-ReleaseProfile', 'staging', '-SkipPreflight', '-NodeImage', $LoginAuthStagingImage,
        '-LoginWeChatAppId', $LoginWeChatTestAppId, '-LoginWeChatEndpoint', $LoginWeChatSandbox)) -Env $loginAuthStagingEnv

# 按 kind + metadata.name 取 login 的 manifest 块(login.yaml 是 Service + Deployment 的多文档,整份是一个块)。找不到 / 多于一份即 throw。
function Select-LoginDeploymentBlock {
    param(
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Output,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $found = @(Get-ManifestBlocks -Output $Output | Where-Object { $_ -cmatch '(?m)^kind: StatefulSet[ ]*$' -and $_ -cmatch '(?m)^  name: login[ ]*$' })
    if ($found.Count -ne 1) { throw "${Label}:DryRun 输出里 login Deployment 的 manifest 应恰好 1 份,实际 $($found.Count) 份" }
    return $found[0]
}

Test-Case 'login 第三方登录不配(基线):ConfigMap 没有 AuthProviders 段,Deployment 不引用 login-oauth、没有指纹注解,残留的 login-oauth Secret 照删' {
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-login-config')
    $authKeys = @(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.AuthProviders')
    Assert-True -Condition ($authKeys.Count -eq 0) -Because "两个 AppId 都不给 = 不写 AuthProviders,产物与接入前逐字相同(实际出现:$($authKeys -join ', '))"
    Assert-NotMatch -Text $devOut -Pattern 'LOGIN_WECHAT_APP_SECRET|login-oauth-secret-hash|# Secret login-oauth ' -Because '不配微信:不注入 env、不带指纹注解、不建 Secret'
    Assert-Match -Text $devOut -Pattern '(?m)^\[dry-run\] kubectl delete secret login-oauth -n \S+ --ignore-not-found\s*$' -Because '不粘滞:上次开过微信登录、这次没给,要删掉残留 Secret'
    Assert-Match -Text $devOut -Pattern 'login_wechat=False login_qq=False' -Because '写路径入口的摘要行要写明两个 provider 都没开(只展示是否启用)'
}

Test-Case '纯函数 New-LoginAuthProvidersYaml:都不配返回空串;只配微信只写 AppId + AppSecretEnv(不写 AppSecret / RequireUnionId / Endpoint);AllowOpenId 写 RequireUnionId: false;QQ 只写 AppId,没有任何密钥键' {
    foreach ($profileName in @('dev', 'staging', 'prod')) {
        Assert-Equal -Expected '' -Actual (New-LoginAuthProvidersYaml -ReleaseProfile $profileName -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET') -Because "$profileName 档两个 AppId 都为空必须返回空串(login 模板不写 AuthProviders)"
    }

    $wechatOnly = ConvertFrom-YamlToFlatMap -Text (New-LoginAuthProvidersYaml -WeChatAppId $LoginWeChatTestAppId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET')
    Assert-Equal -Expected 'AuthProviders,AuthProviders.WeChat,AuthProviders.WeChat.AppId,AuthProviders.WeChat.AppSecretEnv' `
        -Actual ((Get-FlatSubtreeKeys -Flat $wechatOnly -Path 'AuthProviders') -join ',') -Because '只配微信:只写 AppId 与 AppSecretEnv;从不写内联 AppSecret(生产拒启),RequireUnionId / Endpoint 不写 = login 缺省值'
    Assert-True -Condition ($wechatOnly.Scalars['AuthProviders.WeChat.AppId'] -ceq $LoginWeChatTestAppId) -Because 'AppId 原样写出'
    Assert-True -Condition ($wechatOnly.Scalars['AuthProviders.WeChat.AppSecretEnv'] -ceq 'LOGIN_WECHAT_APP_SECRET') -Because 'AppSecretEnv 写的是容器环境变量名,不是密钥'

    $openId = ConvertFrom-YamlToFlatMap -Text (New-LoginAuthProvidersYaml -WeChatAppId $LoginWeChatTestAppId -WeChatAllowOpenId $true `
            -QQAppId $LoginQQTestAppId -QQAllowOpenId $true -ReleaseProfile 'staging' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET')
    Assert-Equal -Expected 'false' -Actual $openId.Scalars['AuthProviders.WeChat.RequireUnionId'] -Because '-LoginWeChatAllowOpenId 写 RequireUnionId: false'
    Assert-Equal -Expected 'false' -Actual $openId.Scalars['AuthProviders.QQ.RequireUnionId'] -Because '-LoginQQAllowOpenId 写 RequireUnionId: false'

    $qqOnlyText = New-LoginAuthProvidersYaml -QQAppId $LoginQQTestAppId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET'
    $qqOnly = ConvertFrom-YamlToFlatMap -Text $qqOnlyText
    Assert-Equal -Expected 'AuthProviders,AuthProviders.QQ,AuthProviders.QQ.AppId' -Actual ((Get-FlatSubtreeKeys -Flat $qqOnly -Path 'AuthProviders') -join ',') `
        -Because 'QQ 只写 AppId:provider 只用 access_token 调 /oauth2.0/me,不需要 AppKey,也不写 RequestUnionId(缺省 true)'
    # 只看非注释行:片段开头的说明注释会提到微信 AppSecret,那不是键。
    $qqOnlyKeyLines = (@($qqOnlyText -split "`n" | Where-Object { $_ -notmatch '^\s*#' }) -join "`n")
    Assert-NotMatch -Text $qqOnlyKeyLines -Pattern 'AppSecret|AppKey|WeChat' -Because '只配 QQ 时不出现任何密钥键,也不出现微信段'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($qqOnlyText, '(?m)^AuthProviders:[ ]*$').Count) -Because '片段里顶层 AuthProviders: 恰好一个'
}

Test-Case '纯函数 Get-LoginAuthProviderParamErrors:非法 AppId、staging / prod 的 http Endpoint、带查询串 / 用户信息 / 片段 / ${ / 换行的 Endpoint、有 Endpoint 无 AppId 都报错并点名参数;合法组合放行;New-LoginAuthProvidersYaml 对同样输入 throw' {
    $rejects = @(
        @{ Why = 'AppId 含空格'; Args = @{ WeChatAppId = 'wx 0123'; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatAppId 只允许 \[A-Za-z0-9_\.-\]' }
        @{ Why = 'AppId 含双引号'; Args = @{ WeChatAppId = 'wx"0123'; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatAppId 只允许' }
        @{ Why = 'AppId 结尾带换行($ 会放过,必须 \z)'; Args = @{ WeChatAppId = "wx0123`n"; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatAppId 只允许' }
        @{ Why = 'QQ AppId 含 ${'; Args = @{ QQAppId = '1012${QQ_APP_ID}'; ReleaseProfile = 'dev' }; Pattern = '-LoginQQAppId 只允许' }
        @{ Why = 'staging 档微信 http Endpoint'; Args = @{ WeChatAppId = 'wx0123'; WeChatEndpoint = 'http://mock.contract:18090'; ReleaseProfile = 'staging' }; Pattern = '-LoginWeChatEndpoint 在 -ReleaseProfile staging 只接受 https://' }
        @{ Why = 'prod 档 QQ http Endpoint'; Args = @{ QQAppId = '101234567'; QQEndpoint = 'http://mock.contract:18091'; ReleaseProfile = 'prod' }; Pattern = '-LoginQQEndpoint 在 -ReleaseProfile prod 只接受 https://' }
        @{ Why = 'Endpoint 带查询串'; Args = @{ WeChatAppId = 'wx0123'; WeChatEndpoint = 'https://mock.contract/sns?appid=1'; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatEndpoint 须是 https://主机' }
        @{ Why = 'Endpoint 带用户信息'; Args = @{ WeChatAppId = 'wx0123'; WeChatEndpoint = 'https://ops:hunter2pw@mock.contract'; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatEndpoint 须是 https://主机'; NoEcho = 'hunter2pw' }
        @{ Why = 'Endpoint 带片段'; Args = @{ WeChatAppId = 'wx0123'; WeChatEndpoint = 'https://mock.contract/path#frag'; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatEndpoint 须是 https://主机' }
        @{ Why = 'Endpoint 端口越界'; Args = @{ WeChatAppId = 'wx0123'; WeChatEndpoint = 'https://mock.contract:70000'; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatEndpoint 须是 https://主机' }
        @{ Why = 'Endpoint scheme 大写'; Args = @{ WeChatAppId = 'wx0123'; WeChatEndpoint = 'HTTPS://mock.contract'; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatEndpoint 须是 https://主机' }
        @{ Why = 'Endpoint 结尾带换行'; Args = @{ WeChatAppId = 'wx0123'; WeChatEndpoint = "https://mock.contract`n"; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatEndpoint 须是 https://主机' }
        @{ Why = 'Endpoint 含 ${'; Args = @{ WeChatAppId = 'wx0123'; WeChatEndpoint = 'https://${WECHAT_MOCK_HOST}'; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatEndpoint 含未展开的 \$\{\.\.\.\}' }
        @{ Why = '有微信 Endpoint 无 AppId'; Args = @{ WeChatEndpoint = 'https://mock.contract'; ReleaseProfile = 'dev' }; Pattern = '给了 -LoginWeChatEndpoint 却没给 -LoginWeChatAppId' }
        @{ Why = '有 QQ Endpoint 无 AppId'; Args = @{ QQEndpoint = 'https://mock.contract'; ReleaseProfile = 'prod' }; Pattern = '给了 -LoginQQEndpoint 却没给 -LoginQQAppId' }
    )
    foreach ($case in $rejects) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-True -Condition ($errors.Count -ge 1) -Because "$($case.Why):必须报错(fail-closed),不能放行"
        Assert-Match -Text ($errors -join "`n") -Pattern $case.Pattern -Because "$($case.Why):错误文本必须点名参数与原因"
        $message = ''
        try { New-LoginAuthProvidersYaml @fnArgs -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^生成 login ConfigMap 的 AuthProviders 段失败:' -Because "$($case.Why):生成器用同一份规则纵深防御,必须 throw"
        if ($case.NoEcho) {
            Assert-NotMatch -Text (($errors -join "`n") + "`n" + $message) -Pattern ([regex]::Escape($case.NoEcho)) -Because "$($case.Why):报错不回显 Endpoint 的值(用户信息里可能有口令)"
        }
    }

    $passes = @(
        @{ Why = '全空(不配第三方登录)'; Args = @{ ReleaseProfile = 'prod' } }
        @{ Why = 'dev 档 http 沙箱'; Args = @{ WeChatAppId = 'wx0123'; WeChatEndpoint = 'http://127.0.0.1:18090'; QQAppId = '101234567'; QQEndpoint = 'http://login-oauth-mock.contract:18091'; ReleaseProfile = 'dev' } }
        @{ Why = 'staging 档 https 带端口与路径'; Args = @{ WeChatAppId = 'wx_App.01-a'; WeChatEndpoint = 'https://oauth-mock.example.com:8443/sandbox/v1'; ReleaseProfile = 'staging' } }
        @{ Why = 'prod 档只配 AppId'; Args = @{ WeChatAppId = 'wx0123'; QQAppId = '101234567'; ReleaseProfile = 'prod' } }
    )
    foreach ($case in $passes) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-Equal -Expected 0 -Actual $errors.Count -Because "$($case.Why):合法组合必须放行(实际报错:$($errors -join ' | '))"
    }
}

Test-Case '纯函数 Resolve-LoginWeChatAppSecret:任何档位缺失即 throw(dev 也没有回落值);staging 短于 16 位、prod 占位串、首尾空白、${ 都拒绝且不回显值;合法值原样返回' {
    $envName = 'MMORPG_LOGIN_WECHAT_APP_SECRET'
    $saved = [System.Environment]::GetEnvironmentVariable($envName)
    try {
        $cases = @(
            @{ Why = 'dev 未设置'; Profile = 'dev'; Value = ''; Pattern = '-LoginWeChatAppId 需要环境变量 MMORPG_LOGIN_WECHAT_APP_SECRET' }
            @{ Why = 'staging 未设置'; Profile = 'staging'; Value = ''; Pattern = 'ReleaseProfile=staging 要求从环境变量 MMORPG_LOGIN_WECHAT_APP_SECRET' }
            @{ Why = 'staging 短于 16 位'; Profile = 'staging'; Value = 'wechat-short-01'; Pattern = 'MMORPG_LOGIN_WECHAT_APP_SECRET.*长度 15 < 要求的 16'; NoEcho = $true }
            @{ Why = 'prod 占位串'; Profile = 'prod'; Value = 'change-me-in-production'; Pattern = 'MMORPG_LOGIN_WECHAT_APP_SECRET.*仍是占位串' }
            @{ Why = 'dev 首尾空白'; Profile = 'dev'; Value = "$LoginWeChatTestSecret "; Pattern = 'MMORPG_LOGIN_WECHAT_APP_SECRET 的值含首尾空白'; NoEcho = $true }
            @{ Why = 'prod 首尾空白'; Profile = 'prod'; Value = " $LoginWeChatTestSecret"; Pattern = 'MMORPG_LOGIN_WECHAT_APP_SECRET 的值含首尾空白'; NoEcho = $true }
            @{ Why = 'dev 含 ${'; Profile = 'dev'; Value = 'contract-${WECHAT_APP_SECRET}-0123'; Pattern = 'MMORPG_LOGIN_WECHAT_APP_SECRET 的值含未展开的' }
        )
        foreach ($case in $cases) {
            [System.Environment]::SetEnvironmentVariable($envName, $case.Value)
            $message = ''
            try { Resolve-LoginWeChatAppSecret -ReleaseProfile $case.Profile | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern $case.Pattern -Because "$($case.Why):必须在写操作之前 throw 并点名环境变量"
            if ($case.NoEcho) {
                Assert-NotMatch -Text $message -Pattern ([regex]::Escape($case.Value.Trim())) -Because "$($case.Why):报错不回显密钥"
            }
        }
        foreach ($profileName in @('dev', 'staging', 'prod')) {
            [System.Environment]::SetEnvironmentVariable($envName, $LoginWeChatTestSecret)
            $got = Resolve-LoginWeChatAppSecret -ReleaseProfile $profileName
            Assert-True -Condition ($got -ceq $LoginWeChatTestSecret) -Because "$profileName 档合法密钥必须原样返回(不 trim、不改写)"
        }
    }
    finally {
        [System.Environment]::SetEnvironmentVariable($envName, $saved)
    }
}

Test-Case '端到端 dev 档配微信 + QQ:ConfigMap 写 AuthProviders(微信 AppId / AppSecretEnv / RequireUnionId false / 沙箱 Endpoint,QQ 只写 AppId),AppSecret 原文不进输出,经 Secret login-oauth 的 secretKeyRef 注入,Pod 模板带它的指纹' {
    $run = $loginAuthDevRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档配微信 + QQ 并给了密钥必须成功。输出: $($run.Output)"
    $out = $run.Output

    $cmBlock = Select-ManifestByName -Output $out -Name 'go-svc-login-config'
    $flat = ConvertTo-FlatManifest -Block $cmBlock
    $expected = [ordered]@{
        'data.login.yaml.AuthProviders.WeChat.AppId'          = $LoginWeChatTestAppId
        'data.login.yaml.AuthProviders.WeChat.AppSecretEnv'   = 'LOGIN_WECHAT_APP_SECRET'
        'data.login.yaml.AuthProviders.WeChat.RequireUnionId' = 'false'
        'data.login.yaml.AuthProviders.WeChat.Endpoint'       = $LoginWeChatSandbox
        'data.login.yaml.AuthProviders.QQ.AppId'              = $LoginQQTestAppId
    }
    foreach ($key in $expected.Keys) {
        $actual = Get-FlatValue -Flat $flat -KeyPath $key
        Assert-True -Condition ($actual -ceq $expected[$key]) -Because "$key 期望 '$($expected[$key])',实际 '$actual'"
    }
    $leafKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.login.yaml.AuthProviders' | Where-Object { $flat.Scalars[$_] -ne '' })
    Assert-Equal -Expected ($expected.Keys -join ',') -Actual ($leafKeys -join ',') -Because 'AuthProviders 下只有这五个值:不写 AppSecret / AppKey(密钥不进 ConfigMap),QQ 不写 RequireUnionId(没给 -LoginQQAllowOpenId)'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($cmBlock, '(?m)^ {4}AuthProviders:[ ]*\r?$').Count) -Because 'login.yaml 里顶层 AuthProviders: 只能有一个(重复的顶层键各解析器行为不一)'
    # http Endpoint 只在 login 的 Mode=dev / test 放行:同一份 ConfigMap 必须写着 Mode: dev。
    Assert-Equal -Expected 'dev' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.login.yaml.Mode') -Because 'dev 档 http 沙箱 Endpoint 依赖 login 的 Mode=dev'
    Assert-NotMatch -Text $out -Pattern ([regex]::Escape($LoginWeChatTestSecret)) -Because 'AppSecret 只经 Secret 进容器:ConfigMap、Secret 意图行、指纹注解、日志里都不得有原文'

    Assert-Match -Text $out -Pattern '(?m)^\[dry-run\] kubectl apply -n \S+ -f -\s+# Secret login-oauth \(key wechat-app-secret; value hidden\)\s*$' -Because 'Secret 的 dry-run 行要点名 Secret 名与 key,且声明值已隐去'
    Assert-NotMatch -Text $out -Pattern 'kubectl delete secret login-oauth' -Because '开着微信登录时不删自己要用的 Secret'

    $deployment = Select-LoginDeploymentBlock -Output $out -Label 'dev 微信 + QQ'
    Assert-Match -Text $deployment -Pattern '- name: LOGIN_WECHAT_APP_SECRET\s+valueFrom:\s+secretKeyRef:\s+name: login-oauth\s+key: wechat-app-secret[ ]*\n(?![ ]+optional:)' -Because 'LOGIN_WECHAT_APP_SECRET 必须经 secretKeyRef 取 Secret login-oauth 的 wechat-app-secret,且不得 optional'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($deployment, 'name: LOGIN_WECHAT_APP_SECRET').Count) -Because 'LOGIN_WECHAT_APP_SECRET 只能注入一份'
    Assert-NotMatch -Text $deployment -Pattern 'name: LOGIN_WECHAT_APP_SECRET\s+value:' -Because 'AppSecret 不得以明文 value 写进 Deployment'
    # dev 档排队关:微信指纹自己排在 annotations: 的下一行。值必须是 login-oauth 这把密钥的指纹,只轮换密钥时模板才会变、login 才会滚动。
    $hash = [regex]::Match($deployment, '(?m)^[ ]+template:[ ]*\n[ ]+metadata:[ ]*\n(?:[ ]*#[^\n]*\n)*[ ]+annotations:[ ]*\n[ ]+mmorpg\.io/login-oauth-secret-hash: "(?<hash>[0-9a-f]{12})"[ ]*$')
    Assert-True -Condition $hash.Success -Because '密钥指纹注解必须在 Pod 模板 metadata.annotations 下,值为加双引号的 12 位小写十六进制'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($deployment, 'mmorpg\.io/login-oauth-secret-hash').Count) -Because '密钥指纹注解只能有一处'
    Assert-Equal -Expected (Get-InjectedSecretFingerprint -SecretName 'login-oauth' -Value $LoginWeChatTestSecret) -Actual $hash.Groups['hash'].Value -Because '指纹输入只有 login-oauth 这把密钥(带 Secret 名做域分隔):换密钥指纹必变,同一密钥重跑不变'

    # 写序:Secret 先于引用它的 Deployment,且同 namespace(secretKeyRef 只能引用同 namespace 的 Secret)。
    $secretLine = [regex]::Match($out, '(?m)^\[dry-run\] kubectl apply -n (?<ns>\S+) -f -\s+# Secret login-oauth \(')
    $envLine = [regex]::Match($out, '(?m)^[ ]+- name: LOGIN_WECHAT_APP_SECRET\s*$')
    Assert-True -Condition ($secretLine.Success -and $envLine.Success -and $secretLine.Index -lt $envLine.Index) -Because 'Secret login-oauth 必须先于引用它的 login Deployment 落地,反过来新 Pod 会卡在 CreateContainerConfigError'
    $deployApply = @([regex]::Matches($out, '(?m)^\[dry-run\] kubectl [^\r\n]*apply -n (?<ns>\S+) -f -\s*$') | Where-Object { $_.Index -lt $envLine.Index }) | Select-Object -Last 1
    Assert-True -Condition ($null -ne $deployApply) -Because 'login Deployment 之前应当有它自己的 dry-run apply 行'
    Assert-Equal -Expected $deployApply.Groups['ns'].Value -Actual $secretLine.Groups['ns'].Value -Because 'Secret 与 login Deployment 必须同 namespace'

    Assert-Match -Text $out -Pattern 'login_wechat=True login_qq=True' -Because '写路径入口的摘要行要写明两个 provider 都开了(只展示是否启用,不展示密钥)'
    Assert-NotMatch -Text $out -Pattern 'LoginWeChatAllowOpenId \(ReleaseProfile=' -Because 'dev 档给 -LoginWeChatAllowOpenId 不打 openid 分裂警告(只对非 dev 档)'
}

Test-Case '端到端 dev 档只配 QQ:只写 AuthProviders.QQ.AppId,不建 Secret、不注入 env、不带指纹注解;微信密钥变量即使有值也不被读取,残留的 login-oauth 照删' {
    $run = $loginAuthQQOnlyRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "只配 QQ 必须成功(QQ 不需要任何密钥)。输出: $($run.Output)"
    $out = $run.Output
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'go-svc-login-config')
    Assert-Equal -Expected 'data.login.yaml.AuthProviders,data.login.yaml.AuthProviders.QQ,data.login.yaml.AuthProviders.QQ.AppId' `
        -Actual ((Get-FlatSubtreeKeys -Flat $flat -Path 'data.login.yaml.AuthProviders') -join ',') -Because '只配 QQ:AuthProviders 下只有 QQ.AppId,没有微信段、没有任何密钥键'
    Assert-True -Condition ((Get-FlatValue -Flat $flat -KeyPath 'data.login.yaml.AuthProviders.QQ.AppId') -ceq $LoginQQTestAppId) -Because 'QQ AppId 原样写出'
    Assert-NotMatch -Text $out -Pattern '# Secret login-oauth |LOGIN_WECHAT_APP_SECRET|login-oauth-secret-hash' -Because 'QQ 不建 Secret、不注入 env、不带指纹注解'
    Assert-NotMatch -Text $out -Pattern ([regex]::Escape($LoginWeChatTestSecret)) -Because '不配微信时不读微信密钥变量,原文更不能出现'
    Assert-Match -Text $out -Pattern '(?m)^\[dry-run\] kubectl delete secret login-oauth -n \S+ --ignore-not-found\s*$' -Because '没给 -LoginWeChatAppId:删掉上次留下的 login-oauth Secret'
    Assert-Match -Text $out -Pattern 'login_wechat=False login_qq=True' -Because '摘要行只展示 QQ 开了'
}

Test-Case '端到端负向:dev 档给了 -LoginWeChatAppId 却没设 MMORPG_LOGIN_WECHAT_APP_SECRET,在任何 kubectl 写操作之前拒绝(没有回落值)' {
    $run = $loginAuthNoSecretRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "缺微信 AppSecret 必须阻断:login 对缺失的 AppSecretEnv 拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern '-LoginWeChatAppId 需要环境变量 MMORPG_LOGIN_WECHAT_APP_SECRET' -Because '错误必须点名缺哪个环境变量'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
}

Test-Case '端到端负向:staging 档 -LoginWeChatEndpoint 给 http://,在密钥解析与任何 kubectl 写操作之前拒绝,报的是参数原因' {
    $run = $loginAuthStagingHttpRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "staging 档 http Endpoint 必须拒绝:login 生产模式只认 https,部署出来只会拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern 'login 第三方登录参数校验失败' -Because '拒绝来自写路径入口的参数门禁(Assert-LoginAuthProviderParams)'
    Assert-Match -Text $run.Output -Pattern '-LoginWeChatEndpoint 在 -ReleaseProfile staging 只接受 https://' -Because '错误必须点名参数、档位与原因'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '参数门禁先于任何写操作'
    Assert-NotMatch -Text $run.Output -Pattern 'Client entry: mode=' -Because '参数门禁排在入口摘要行之前,拒绝后不再往下走'
}

Test-Case '第三方登录源码形状:写路径入口经 Assert-ClientEntryDeployPreflight 调一次参数门禁,密钥解析只在 Initialize-InjectedSecrets、只在部署 login 且给了 -LoginWeChatAppId 时' {
    $preflightFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Assert-ClientEntryDeployPreflight' }, $false)
    Assert-True -Condition ($null -ne $preflightFn) -Because '要有 Assert-ClientEntryDeployPreflight'
    $gateCalls = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Assert-LoginAuthProviderParams' }, $true))
    Assert-Equal -Expected 1 -Actual $gateCalls.Count -Because '整个脚本只调一次 Assert-LoginAuthProviderParams'
    Assert-True -Condition ($gateCalls[0].Extent.StartOffset -gt $preflightFn.Extent.StartOffset -and $gateCalls[0].Extent.EndOffset -lt $preflightFn.Extent.EndOffset) -Because '参数门禁在 Assert-ClientEntryDeployPreflight 里(写路径入口、密钥解析之前,与 -LoginDevPasswordAuth 同处)'

    $resolveCalls = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Resolve-LoginWeChatAppSecret' }, $true))
    Assert-Equal -Expected 1 -Actual $resolveCalls.Count -Because '微信 AppSecret 只在一处解析'
    $initFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Initialize-InjectedSecrets' }, $false)
    Assert-True -Condition ($resolveCalls[0].Extent.StartOffset -gt $initFn.Extent.StartOffset -and $resolveCalls[0].Extent.EndOffset -lt $initFn.Extent.EndOffset) -Because '解析在 Initialize-InjectedSecrets 里(写路径入口懒解析,*-down / *-status 不被它挡住)'
    $guard = $resolveCalls[0].Parent
    while ($null -ne $guard -and $guard -isnot [System.Management.Automation.Language.IfStatementAst]) { $guard = $guard.Parent }
    Assert-True -Condition ($null -ne $guard) -Because '解析必须包在 if 里'
    $condition = $guard.Clauses[0].Item1.Extent.Text
    Assert-True -Condition ($condition.Contains('$LoginWeChatAppId') -and $condition.Contains('Test-ZoneLoginDeployed')) -Because "只在部署 login 且给了 -LoginWeChatAppId 时解析(实际条件:$condition)"
}

# ─────────────────────────────────────────────────────────────────
# login 小游戏登录(微信小游戏 / 抖音小游戏):AuthProviders 渲染与 AppSecret 注入
# ─────────────────────────────────────────────────────────────────
# 链路:-LoginWeChatMiniGameAppId / -LoginDouyinMiniGameAppId → login ConfigMap 的 AuthProviders.WeChatMiniGame / DouyinMiniGame
# (AppId + AppSecretEnv);环境变量 MMORPG_LOGIN_WECHAT_MINIGAME_APP_SECRET / MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET → zone namespace 的
# 单键 Secret login-wechat-minigame / login-douyin-minigame → login 容器的同名变量(secretKeyRef)+ 各自的指纹注解。
# 与上一节微信 App 那把不同,这两把走工作负载密钥目录,断言复用文件开头的 $WorkloadSecretSpecs 与 Assert-WorkloadSecret*。
# Go 侧契约见 go/login/internal/config/config.go MiniGameAuthConf 与 auth_providers.go(微信小游戏与微信 App 的 AppId 相同即拒启)。
# 纯函数沿用上一节抽出的那几个,另抽 Resolve-LoginMiniGameAppSecret;端到端另起 3 个 DryRun 子进程(都带 -SkipJavaSvc)。
$loginMiniGameResolverAst = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Resolve-LoginMiniGameAppSecret' }, $false)
if ($null -eq $loginMiniGameResolverAst) { throw 'k8s_deploy.ps1 缺少函数 Resolve-LoginMiniGameAppSecret(小游戏登录的密钥解析被删了?后续断言无意义)' }
Set-Item -Path 'Function:script:Resolve-LoginMiniGameAppSecret' -Value $loginMiniGameResolverAst.Body.GetScriptBlock()

$LoginWeChatMiniGameTestAppId = 'wxfedcba9876543210'
$LoginDouyinMiniGameTestAppId = 'tt0123456789abcdef'
# ≥16 位、非占位、不含首尾空白与 ${,互不相同,也与 $LoginWeChatTestSecret、$ProdEnv 里的各密钥不同;用来断言它们不出现在任何输出里。
$LoginWeChatMiniGameTestSecret = 'contract-wx-minigame-secret-0123456789'
$LoginDouyinMiniGameTestSecret = 'contract-dy-minigame-secret-9876543210'
$LoginMiniGameChannels = @(
    @{ Section = 'WeChatMiniGame'; SecretName = 'login-wechat-minigame'; Env = 'MMORPG_LOGIN_WECHAT_MINIGAME_APP_SECRET'; Param = '-LoginWeChatMiniGameAppId'; Secret = $LoginWeChatMiniGameTestSecret }
    @{ Section = 'DouyinMiniGame'; SecretName = 'login-douyin-minigame'; Env = 'MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET'; Param = '-LoginDouyinMiniGameAppId'; Secret = $LoginDouyinMiniGameTestSecret }
)
$loginMiniGameEnv = @{
    MMORPG_LOGIN_WECHAT_APP_SECRET          = $LoginWeChatTestSecret
    MMORPG_LOGIN_WECHAT_MINIGAME_APP_SECRET = $LoginWeChatMiniGameTestSecret
    MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET = $LoginDouyinMiniGameTestSecret
}
# dev:微信 App + 微信小游戏(含 AllowOpenId 与沙箱 http Endpoint)+ 抖音小游戏。
$loginMiniGameDevRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @(
        '-LoginWeChatAppId', $LoginWeChatTestAppId,
        '-LoginWeChatMiniGameAppId', $LoginWeChatMiniGameTestAppId, '-LoginWeChatMiniGameEndpoint', $LoginWeChatSandbox, '-LoginWeChatMiniGameAllowOpenId',
        '-LoginDouyinMiniGameAppId', $LoginDouyinMiniGameTestAppId)) -Env $loginMiniGameEnv
# 负向:dev 档给了抖音小游戏的 AppId 却没设它的密钥(dev 也没有回落值)。
$loginMiniGameNoSecretRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @('-LoginDouyinMiniGameAppId', $LoginDouyinMiniGameTestAppId)) `
    -Env @{ MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET = '' }
# 负向:微信小游戏与微信 App 写了同一个 AppId。密钥都给齐,拒绝只能来自参数门禁。
$loginMiniGameSameAppIdRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @(
        '-LoginWeChatAppId', $LoginWeChatTestAppId, '-LoginWeChatMiniGameAppId', $LoginWeChatTestAppId)) -Env $loginMiniGameEnv

Test-Case '纯函数 New-LoginAuthProvidersYaml(小游戏):只配小游戏各写 AppId + AppSecretEnv;AllowOpenId / Endpoint 只在给了时写;四段齐全时先后固定、顶层键只有一个;AppSecretEnv 与工作负载密钥目录的变量名一致' {
    $wechatMini = ConvertFrom-YamlToFlatMap -Text (New-LoginAuthProvidersYaml -WeChatMiniGameAppId $LoginWeChatMiniGameTestAppId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET')
    Assert-Equal -Expected 'AuthProviders,AuthProviders.WeChatMiniGame,AuthProviders.WeChatMiniGame.AppId,AuthProviders.WeChatMiniGame.AppSecretEnv' `
        -Actual ((Get-FlatSubtreeKeys -Flat $wechatMini -Path 'AuthProviders') -join ',') -Because '只配微信小游戏:只写 AppId 与 AppSecretEnv;从不写内联 AppSecret,RequireUnionId / Endpoint 不写 = login 缺省值'
    Assert-True -Condition ($wechatMini.Scalars['AuthProviders.WeChatMiniGame.AppId'] -ceq $LoginWeChatMiniGameTestAppId) -Because 'AppId 原样写出'

    $douyinMini = ConvertFrom-YamlToFlatMap -Text (New-LoginAuthProvidersYaml -DouyinMiniGameAppId $LoginDouyinMiniGameTestAppId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET')
    Assert-Equal -Expected 'AuthProviders,AuthProviders.DouyinMiniGame,AuthProviders.DouyinMiniGame.AppId,AuthProviders.DouyinMiniGame.AppSecretEnv' `
        -Actual ((Get-FlatSubtreeKeys -Flat $douyinMini -Path 'AuthProviders') -join ',') -Because '只配抖音小游戏:只写 AppId 与 AppSecretEnv'
    Assert-True -Condition ($douyinMini.Scalars['AuthProviders.DouyinMiniGame.AppId'] -ceq $LoginDouyinMiniGameTestAppId) -Because 'AppId 原样写出'

    $allText = New-LoginAuthProvidersYaml -WeChatAppId $LoginWeChatTestAppId -QQAppId $LoginQQTestAppId `
        -WeChatMiniGameAppId $LoginWeChatMiniGameTestAppId -WeChatMiniGameAllowOpenId $true -WeChatMiniGameEndpoint 'https://wx-mini-mock.contract' `
        -DouyinMiniGameAppId $LoginDouyinMiniGameTestAppId -DouyinMiniGameAllowOpenId $true -DouyinMiniGameEndpoint 'https://dy-mini-mock.contract' `
        -ReleaseProfile 'staging' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET'
    $all = ConvertFrom-YamlToFlatMap -Text $allText
    Assert-Equal -Expected 'false' -Actual $all.Scalars['AuthProviders.WeChatMiniGame.RequireUnionId'] -Because '-LoginWeChatMiniGameAllowOpenId 写 RequireUnionId: false'
    Assert-Equal -Expected 'false' -Actual $all.Scalars['AuthProviders.DouyinMiniGame.RequireUnionId'] -Because '-LoginDouyinMiniGameAllowOpenId 写 RequireUnionId: false'
    Assert-Equal -Expected 'https://wx-mini-mock.contract' -Actual $all.Scalars['AuthProviders.WeChatMiniGame.Endpoint'] -Because '微信小游戏的沙箱 Endpoint 原样写出'
    Assert-Equal -Expected 'https://dy-mini-mock.contract' -Actual $all.Scalars['AuthProviders.DouyinMiniGame.Endpoint'] -Because '抖音小游戏的沙箱 Endpoint 原样写出'
    Assert-True -Condition (-not $all.Scalars.Contains('AuthProviders.WeChat.RequireUnionId') -and -not $all.Scalars.Contains('AuthProviders.QQ.RequireUnionId')) -Because '小游戏的 AllowOpenId 不影响微信 App 与 QQ 两段'
    $sectionOrder = (@([regex]::Matches($allText, '(?m)^  (?<name>[A-Za-z]+):[ ]*$') | ForEach-Object { $_.Groups['name'].Value }) -join ',')
    Assert-Equal -Expected 'WeChat,QQ,WeChatMiniGame,DouyinMiniGame' -Actual $sectionOrder -Because '四段的先后固定(防误关的照传串按这个顺序拼)'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($allText, '(?m)^AuthProviders:[ ]*$').Count) -Because '片段里顶层 AuthProviders: 恰好一个'

    # 生成器里的 AppSecretEnv 是字面量(它会被按 AST 单独抽出来跑,不读目录表):这里核对它与目录表的变量名逐字相同,否则 login 读的变量没人注入。
    $catalogAssign = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$script:WorkloadSecretCatalog' }, $true)
    Assert-True -Condition ($null -ne $catalogAssign) -Because 'k8s_deploy.ps1 里必须有 $script:WorkloadSecretCatalog'
    $catalog = & ([scriptblock]::Create($catalogAssign.Right.Extent.Text))
    foreach ($channel in $LoginMiniGameChannels) {
        Assert-True -Condition ($catalog.Contains($channel.SecretName)) -Because "工作负载密钥目录里要有 $($channel.SecretName)"
        Assert-Equal -Expected ([string]$catalog[$channel.SecretName].Env) -Actual $all.Scalars["AuthProviders.$($channel.Section).AppSecretEnv"] -Because "AuthProviders.$($channel.Section).AppSecretEnv 必须是目录表给 $($channel.SecretName) 注入的那个变量"
        Assert-Equal -Expected $channel.Env -Actual ([string]$catalog[$channel.SecretName].Env) -Because "$($channel.SecretName) 的变量名与部署输入同名"
    }

    $qqOnlyText = New-LoginAuthProvidersYaml -QQAppId $LoginQQTestAppId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET'
    Assert-NotMatch -Text $qqOnlyText -Pattern 'MiniGame|MINIGAME' -Because '没配小游戏时片段里不出现小游戏的段与变量名(与接入小游戏之前逐字相同)'
}

Test-Case '纯函数 Get-LoginAuthProviderParamErrors(小游戏):非法 AppId、非 dev 档的 http Endpoint、带用户信息的 Endpoint、有 Endpoint 无 AppId 都报错并点名参数;微信小游戏与微信 App 的 AppId 相同即拒绝;合法组合放行' {
    $rejects = @(
        @{ Why = '微信小游戏 AppId 含空格'; Args = @{ WeChatMiniGameAppId = 'wx 0123'; ReleaseProfile = 'dev' }; Pattern = '-LoginWeChatMiniGameAppId 只允许 \[A-Za-z0-9_\.-\]' }
        @{ Why = '抖音小游戏 AppId 含 ${'; Args = @{ DouyinMiniGameAppId = 'tt01${APP_ID}'; ReleaseProfile = 'dev' }; Pattern = '-LoginDouyinMiniGameAppId 只允许' }
        @{ Why = 'staging 档微信小游戏 http Endpoint'; Args = @{ WeChatMiniGameAppId = 'wxmini01'; WeChatMiniGameEndpoint = 'http://mock.contract:18090'; ReleaseProfile = 'staging' }; Pattern = '-LoginWeChatMiniGameEndpoint 在 -ReleaseProfile staging 只接受 https://' }
        @{ Why = 'prod 档抖音小游戏 http Endpoint'; Args = @{ DouyinMiniGameAppId = 'ttmini01'; DouyinMiniGameEndpoint = 'http://mock.contract:18091'; ReleaseProfile = 'prod' }; Pattern = '-LoginDouyinMiniGameEndpoint 在 -ReleaseProfile prod 只接受 https://' }
        @{ Why = '抖音小游戏 Endpoint 带用户信息'; Args = @{ DouyinMiniGameAppId = 'ttmini01'; DouyinMiniGameEndpoint = 'https://ops:hunter2pw@mock.contract'; ReleaseProfile = 'dev' }; Pattern = '-LoginDouyinMiniGameEndpoint 须是 https://主机'; NoEcho = 'hunter2pw' }
        @{ Why = '有微信小游戏 Endpoint 无 AppId'; Args = @{ WeChatMiniGameEndpoint = 'https://mock.contract'; ReleaseProfile = 'dev' }; Pattern = '给了 -LoginWeChatMiniGameEndpoint 却没给 -LoginWeChatMiniGameAppId' }
        @{ Why = '有抖音小游戏 Endpoint 无 AppId'; Args = @{ DouyinMiniGameEndpoint = 'https://mock.contract'; ReleaseProfile = 'prod' }; Pattern = '给了 -LoginDouyinMiniGameEndpoint 却没给 -LoginDouyinMiniGameAppId' }
        @{ Why = '微信小游戏与微信 App 的 AppId 相同'; Args = @{ WeChatAppId = 'wx0123'; WeChatMiniGameAppId = 'wx0123'; ReleaseProfile = 'prod' }; Pattern = '-LoginWeChatMiniGameAppId 与 -LoginWeChatAppId 相同' }
    )
    foreach ($case in $rejects) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-True -Condition ($errors.Count -ge 1) -Because "$($case.Why):必须报错(fail-closed),不能放行"
        Assert-Match -Text ($errors -join "`n") -Pattern $case.Pattern -Because "$($case.Why):错误文本必须点名参数与原因"
        $message = ''
        try { New-LoginAuthProvidersYaml @fnArgs -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^生成 login ConfigMap 的 AuthProviders 段失败:' -Because "$($case.Why):生成器用同一份规则纵深防御,必须 throw"
        if ($case.NoEcho) {
            Assert-NotMatch -Text (($errors -join "`n") + "`n" + $message) -Pattern ([regex]::Escape($case.NoEcho)) -Because "$($case.Why):报错不回显 Endpoint 的值(用户信息里可能有口令)"
        }
    }

    $passes = @(
        @{ Why = 'dev 档 http 沙箱'; Args = @{ WeChatMiniGameAppId = 'wxmini01'; WeChatMiniGameEndpoint = 'http://127.0.0.1:18090'; DouyinMiniGameAppId = 'ttmini01'; DouyinMiniGameEndpoint = 'http://login-oauth-mock.contract:18090'; ReleaseProfile = 'dev' } }
        @{ Why = '微信 App 与小游戏的 AppId 不同'; Args = @{ WeChatAppId = 'wx0123'; WeChatMiniGameAppId = 'wxmini01'; ReleaseProfile = 'prod' } }
        @{ Why = '只配微信小游戏(没有微信 App,不查重)'; Args = @{ WeChatMiniGameAppId = 'wx0123'; ReleaseProfile = 'prod' } }
        @{ Why = '只差大小写不算相同(login 按字节比)'; Args = @{ WeChatAppId = 'wxABC'; WeChatMiniGameAppId = 'wxabc'; ReleaseProfile = 'prod' } }
    )
    foreach ($case in $passes) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-Equal -Expected 0 -Actual $errors.Count -Because "$($case.Why):合法组合必须放行(实际报错:$($errors -join ' | '))"
    }
}

Test-Case '纯函数 Resolve-LoginMiniGameAppSecret:任何档位缺失即 throw(dev 也没有回落值)并点名参数与环境变量;staging 短于 16 位、prod 占位串、首尾空白、${ 都拒绝且不回显值;合法值原样返回' {
    foreach ($channel in $LoginMiniGameChannels) {
        $envName = $channel.Env
        $saved = [System.Environment]::GetEnvironmentVariable($envName)
        try {
            $cases = @(
                @{ Why = 'dev 未设置'; Profile = 'dev'; Value = ''; Pattern = ([regex]::Escape($channel.Param) + ' 需要环境变量 ' + $envName) }
                @{ Why = 'staging 未设置'; Profile = 'staging'; Value = ''; Pattern = ('ReleaseProfile=staging 要求从环境变量 ' + $envName) }
                @{ Why = 'staging 短于 16 位'; Profile = 'staging'; Value = 'minigame-short1'; Pattern = ($envName + '.*长度 15 < 要求的 16'); NoEcho = $true }
                @{ Why = 'prod 占位串'; Profile = 'prod'; Value = 'change-me-in-production'; Pattern = ($envName + '.*仍是占位串') }
                @{ Why = 'dev 首尾空白'; Profile = 'dev'; Value = "$($channel.Secret) "; Pattern = ($envName + ' 的值含首尾空白'); NoEcho = $true }
                @{ Why = 'prod 首尾空白'; Profile = 'prod'; Value = " $($channel.Secret)"; Pattern = ($envName + ' 的值含首尾空白'); NoEcho = $true }
                @{ Why = 'dev 含 ${'; Profile = 'dev'; Value = 'contract-${MINIGAME_APP_SECRET}-0123'; Pattern = ($envName + ' 的值含未展开的') }
            )
            foreach ($case in $cases) {
                [System.Environment]::SetEnvironmentVariable($envName, $case.Value)
                $message = ''
                try { Resolve-LoginMiniGameAppSecret -EnvName $envName -ParamName $channel.Param -Section $channel.Section -ReleaseProfile $case.Profile | Out-Null } catch { $message = $_.Exception.Message }
                Assert-Match -Text $message -Pattern $case.Pattern -Because "$($channel.Section) $($case.Why):必须在写操作之前 throw 并点名环境变量"
                if ($case.NoEcho) {
                    Assert-NotMatch -Text $message -Pattern ([regex]::Escape($case.Value.Trim())) -Because "$($channel.Section) $($case.Why):报错不回显密钥"
                }
            }
            foreach ($profileName in @('dev', 'staging', 'prod')) {
                [System.Environment]::SetEnvironmentVariable($envName, $channel.Secret)
                $got = Resolve-LoginMiniGameAppSecret -EnvName $envName -ParamName $channel.Param -Section $channel.Section -ReleaseProfile $profileName
                Assert-True -Condition ($got -ceq $channel.Secret) -Because "$($channel.Section) $profileName 档合法密钥必须原样返回(不 trim、不改写)"
            }
        }
        finally {
            [System.Environment]::SetEnvironmentVariable($envName, $saved)
        }
    }
}

Test-Case 'login 小游戏登录不配(基线):ConfigMap 没有这两段,login 不注入这两把密钥、不带它们的指纹、不建 Secret,残留的 Secret 照删' {
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-login-config')
    $doc = Select-WorkloadSecretDoc -Output $devOut -Name 'login' -Label 'dev 基线 login'
    foreach ($channel in $LoginMiniGameChannels) {
        $sectionKeys = @(Get-FlatSubtreeKeys -Flat $loginFlat -Path "data.login.yaml.AuthProviders.$($channel.Section)")
        Assert-True -Condition ($sectionKeys.Count -eq 0) -Because "没给 $($channel.Param) = 不写 AuthProviders.$($channel.Section)(实际出现:$($sectionKeys -join ', '))"
        Assert-NoWorkloadSecret -Doc $doc -SecretName $channel.SecretName -Label 'dev 基线 login'
        Assert-NotMatch -Text $devOut -Pattern ('# Secret ' + [regex]::Escape($channel.SecretName) + ' ') -Because "没开这个渠道就不建 Secret $($channel.SecretName)"
        Assert-Match -Text $devOut -Pattern ('(?m)^\[dry-run\] kubectl delete secret ' + [regex]::Escape($channel.SecretName) + ' -n \S+ --ignore-not-found\s*$') -Because "不粘滞:上次开过、这次没给,要删掉残留的 Secret $($channel.SecretName)"
    }
    Assert-Match -Text $devOut -Pattern 'login_wechat_minigame=False login_douyin_minigame=False' -Because '写路径入口的摘要行要写明两个小游戏渠道都没开(只展示是否启用)'
}

Test-Case '端到端 dev 档配微信 App + 微信小游戏 + 抖音小游戏:ConfigMap 写两段(微信小游戏另有 RequireUnionId false 与沙箱 Endpoint),两把 AppSecret 原文不进输出,各经自己的单键 Secret 注入并带指纹,开着的渠道不删 Secret' {
    $run = $loginMiniGameDevRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档配小游戏并给了密钥必须成功。输出: $($run.Output)"
    $out = $run.Output

    $cmBlock = Select-ManifestByName -Output $out -Name 'go-svc-login-config'
    $flat = ConvertTo-FlatManifest -Block $cmBlock
    $expected = [ordered]@{
        'data.login.yaml.AuthProviders.WeChat.AppId'                  = $LoginWeChatTestAppId
        'data.login.yaml.AuthProviders.WeChat.AppSecretEnv'           = 'LOGIN_WECHAT_APP_SECRET'
        'data.login.yaml.AuthProviders.WeChatMiniGame.AppId'          = $LoginWeChatMiniGameTestAppId
        'data.login.yaml.AuthProviders.WeChatMiniGame.AppSecretEnv'   = 'MMORPG_LOGIN_WECHAT_MINIGAME_APP_SECRET'
        'data.login.yaml.AuthProviders.WeChatMiniGame.RequireUnionId' = 'false'
        'data.login.yaml.AuthProviders.WeChatMiniGame.Endpoint'       = $LoginWeChatSandbox
        'data.login.yaml.AuthProviders.DouyinMiniGame.AppId'          = $LoginDouyinMiniGameTestAppId
        'data.login.yaml.AuthProviders.DouyinMiniGame.AppSecretEnv'   = 'MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET'
    }
    foreach ($key in $expected.Keys) {
        $actual = Get-FlatValue -Flat $flat -KeyPath $key
        Assert-True -Condition ($actual -ceq $expected[$key]) -Because "$key 期望 '$($expected[$key])',实际 '$actual'"
    }
    $leafKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.login.yaml.AuthProviders' | Where-Object { $flat.Scalars[$_] -ne '' })
    Assert-Equal -Expected ($expected.Keys -join ',') -Actual ($leafKeys -join ',') -Because 'AuthProviders 下只有这八个值:不写内联 AppSecret(密钥不进 ConfigMap),抖音小游戏没给 AllowOpenId / Endpoint 就不写'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($cmBlock, '(?m)^ {4}AuthProviders:[ ]*\r?$').Count) -Because 'login.yaml 里顶层 AuthProviders: 只能有一个'
    foreach ($channel in $LoginMiniGameChannels) {
        Assert-NotMatch -Text $out -Pattern ([regex]::Escape($channel.Secret)) -Because "$($channel.Section) 的 AppSecret 只经 Secret 进容器:ConfigMap、Secret 意图行、指纹注解、日志里都不得有原文"
    }

    $doc = Select-WorkloadSecretDoc -Output $out -Name 'login' -Label 'dev 小游戏 login'
    foreach ($channel in $LoginMiniGameChannels) {
        $secretName = $channel.SecretName
        Assert-WorkloadSecretEnvRef -Doc $doc -SecretName $secretName -Label 'dev 小游戏 login'
        Assert-WorkloadSecretHash -Doc $doc -SecretName $secretName -Value $channel.Secret -Label 'dev 小游戏 login'
        $pattern = '(?m)^\[dry-run\] kubectl apply -n \S+ -f -   # Secret ' + [regex]::Escape($secretName) + ' \(key ' + [regex]::Escape($WorkloadSecretSpecs[$secretName].Key) + '; value hidden\)'
        $line = [regex]::Match($out, $pattern)
        $firstRef = $out.IndexOf("- name: $($WorkloadSecretSpecs[$secretName].Env)")
        Assert-True -Condition ($line.Success -and $firstRef -gt $line.Index) -Because "Secret $secretName 必须先于引用它的 login 落地(secretKeyRef 不是 optional)"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($out, $pattern).Count) -Because "同一次运行里 Secret $secretName 只写一次"
        Assert-NotMatch -Text $out -Pattern ('kubectl delete secret ' + [regex]::Escape($secretName) + ' ') -Because "开着的渠道不删自己要用的 Secret $secretName"
    }

    Assert-Match -Text $out -Pattern 'login_wechat_minigame=True login_douyin_minigame=True' -Because '写路径入口的摘要行要写明两个小游戏渠道都开了(只展示是否启用,不展示密钥)'
    Assert-NotMatch -Text $out -Pattern 'LoginWeChatMiniGameAllowOpenId \(ReleaseProfile=' -Because 'dev 档给 -LoginWeChatMiniGameAllowOpenId 不打 openid 分裂警告(只对非 dev 档)'
}

Test-Case '端到端负向:dev 档给了 -LoginDouyinMiniGameAppId 却没设 MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET,在任何 kubectl 写操作之前拒绝(没有回落值)' {
    $run = $loginMiniGameNoSecretRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "缺抖音小游戏 AppSecret 必须阻断:login 对缺失的 AppSecretEnv 拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern '-LoginDouyinMiniGameAppId 需要环境变量 MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET' -Because '错误必须点名参数与缺哪个环境变量'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
}

Test-Case '端到端负向:-LoginWeChatMiniGameAppId 与 -LoginWeChatAppId 相同,在密钥解析与任何 kubectl 写操作之前拒绝,报的是参数原因' {
    $run = $loginMiniGameSameAppIdRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "小游戏与 App 的 AppId 相同必须拒绝:login 对这种配置拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern 'login 第三方登录参数校验失败' -Because '拒绝来自写路径入口的参数门禁(Assert-LoginAuthProviderParams)'
    Assert-Match -Text $run.Output -Pattern '-LoginWeChatMiniGameAppId 与 -LoginWeChatAppId 相同' -Because '错误必须点名两个参数与原因'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '参数门禁先于任何写操作'
    Assert-NotMatch -Text $run.Output -Pattern 'Client entry: mode=' -Because '参数门禁排在入口摘要行之前,拒绝后不再往下走'
}

Test-Case '小游戏登录源码形状:两把 AppSecret 只在 Initialize-InjectedSecrets 解析,各自只在部署 login 且给了对应 AppId 时;删残留用的 Secret 名就是工作负载密钥目录的键' {
    $initFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Initialize-InjectedSecrets' }, $false)
    Assert-True -Condition ($null -ne $initFn) -Because '要有 Initialize-InjectedSecrets'
    $resolveCalls = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Resolve-LoginMiniGameAppSecret' }, $true))
    Assert-Equal -Expected 2 -Actual $resolveCalls.Count -Because '两个小游戏渠道各解析一次,没有第三处'
    $guardedBy = @()
    foreach ($call in $resolveCalls) {
        Assert-True -Condition ($call.Extent.StartOffset -gt $initFn.Extent.StartOffset -and $call.Extent.EndOffset -lt $initFn.Extent.EndOffset) -Because '解析在 Initialize-InjectedSecrets 里(写路径入口懒解析,*-down / *-status 不被它挡住)'
        $guard = $call.Parent
        while ($null -ne $guard -and $guard -isnot [System.Management.Automation.Language.IfStatementAst]) { $guard = $guard.Parent }
        Assert-True -Condition ($null -ne $guard) -Because '解析必须包在 if 里'
        $condition = $guard.Clauses[0].Item1.Extent.Text
        $channel = @($LoginMiniGameChannels | Where-Object { $call.Extent.Text.Contains($_.Env) })
        Assert-Equal -Expected 1 -Actual $channel.Count -Because "每次解析读的是两个环境变量里的一个(实际调用:$($call.Extent.Text))"
        $appIdVariable = '$Login' + $channel[0].Section + 'AppId'
        Assert-True -Condition ($condition.Contains($appIdVariable) -and $condition.Contains('Test-ZoneLoginDeployed')) -Because "只在部署 login 且给了 $($channel[0].Param) 时解析(实际条件:$condition)"
        Assert-True -Condition ($call.Extent.Text.Contains('"' + $channel[0].Param + '"')) -Because "报错里点名的参数必须是 $($channel[0].Param)"
        $guardedBy += $channel[0].Section
    }
    Assert-Equal -Expected 'DouyinMiniGame,WeChatMiniGame' -Actual ((@($guardedBy | Sort-Object)) -join ',') -Because '两个渠道各一处'

    $applyOne = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Apply-OneGoSvc' }, $false)
    Assert-True -Condition ($null -ne $applyOne) -Because '要有 Apply-OneGoSvc'
    $deleted = @([regex]::Matches($applyOne.Extent.Text, '"delete", "secret", "(?<name>login-[a-z]+-minigame)"') | ForEach-Object { $_.Groups['name'].Value })
    $catalogAssign = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$script:WorkloadSecretCatalog' }, $true)
    $catalog = & ([scriptblock]::Create($catalogAssign.Right.Extent.Text))
    foreach ($channel in $LoginMiniGameChannels) {
        Assert-True -Condition ($catalog.Contains($channel.SecretName)) -Because "工作负载密钥目录里要有 $($channel.SecretName)"
        Assert-Equal -Expected 1 -Actual @($deleted | Where-Object { $_ -ceq $channel.SecretName }).Count -Because "Apply-OneGoSvc 删残留的 Secret 名必须是目录表的键 $($channel.SecretName)(名字不一致就删不到)"
    }
    Assert-Equal -Expected 2 -Actual $deleted.Count -Because '只删这两个小游戏 Secret'
}

# ─────────────────────────────────────────────────────────────────
# 链路:-LoginAppleClientId / -LoginGoogleClientId(+ 各自的 Endpoint)→ login ConfigMap 的 AuthProviders.Apple / Google(只有 ClientId 与 Endpoint)。
# 两个渠道没有密钥:login 去渠道取公钥验签名,部署侧不建 Secret、不注入变量、没有指纹注解。
# Go 侧契约见 go/login/internal/config/config.go IdTokenAuthConf 与 auth_providers.go checkIdTokenProvider(Google 的 ClientId 要求固定后缀)。
# 纯函数沿用前两节抽出的那几个;端到端另起 1 个 DryRun 子进程(带 -SkipJavaSvc)。
$LoginAppleTestClientId = 'com.example.mmorpg'
$LoginGoogleTestClientId = '123456789012-contract0123456789abcdef.apps.googleusercontent.com'
$LoginIdTokenSandbox = 'http://login-idtoken-mock.contract:18090'
# dev:Apple(沙箱 http Endpoint)+ Google(生产地址)。没有密钥要给。
$loginIdTokenDevRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @(
        '-LoginAppleClientId', $LoginAppleTestClientId, '-LoginAppleEndpoint', $LoginIdTokenSandbox,
        '-LoginGoogleClientId', $LoginGoogleTestClientId)) -Env @{}

Test-Case '纯函数 New-LoginAuthProvidersYaml(Apple / Google):只写 ClientId,Endpoint 只在给了时写;没有密钥键与 RequireUnionId;六段齐全时先后固定、顶层键只有一个;没开时片段里不出现这两段' {
    $apple = ConvertFrom-YamlToFlatMap -Text (New-LoginAuthProvidersYaml -AppleClientId $LoginAppleTestClientId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET')
    Assert-Equal -Expected 'AuthProviders,AuthProviders.Apple,AuthProviders.Apple.ClientId' `
        -Actual ((Get-FlatSubtreeKeys -Flat $apple -Path 'AuthProviders') -join ',') -Because '只配 Apple:只写 ClientId(没有密钥,没有 RequireUnionId,Endpoint 不写 = 生产地址)'
    Assert-True -Condition ($apple.Scalars['AuthProviders.Apple.ClientId'] -ceq $LoginAppleTestClientId) -Because 'ClientId 原样写出'

    $google = ConvertFrom-YamlToFlatMap -Text (New-LoginAuthProvidersYaml -GoogleClientId $LoginGoogleTestClientId -GoogleEndpoint 'https://google-mock.contract' `
            -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET')
    Assert-Equal -Expected 'AuthProviders,AuthProviders.Google,AuthProviders.Google.ClientId,AuthProviders.Google.Endpoint' `
        -Actual ((Get-FlatSubtreeKeys -Flat $google -Path 'AuthProviders') -join ',') -Because '只配 Google 并给了 Endpoint:写 ClientId 与 Endpoint'
    Assert-Equal -Expected 'https://google-mock.contract' -Actual $google.Scalars['AuthProviders.Google.Endpoint'] -Because 'Endpoint 原样写出'

    $allText = New-LoginAuthProvidersYaml -WeChatAppId $LoginWeChatTestAppId -QQAppId $LoginQQTestAppId `
        -WeChatMiniGameAppId $LoginWeChatMiniGameTestAppId -DouyinMiniGameAppId $LoginDouyinMiniGameTestAppId `
        -AppleClientId $LoginAppleTestClientId -GoogleClientId $LoginGoogleTestClientId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET'
    $sectionOrder = (@([regex]::Matches($allText, '(?m)^  (?<name>[A-Za-z]+):[ ]*$') | ForEach-Object { $_.Groups['name'].Value }) -join ',')
    Assert-Equal -Expected 'WeChat,QQ,WeChatMiniGame,DouyinMiniGame,Apple,Google' -Actual $sectionOrder -Because '六段的先后固定(防误关的照传串按这个顺序拼)'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($allText, '(?m)^AuthProviders:[ ]*$').Count) -Because '片段里顶层 AuthProviders: 恰好一个'
    $all = ConvertFrom-YamlToFlatMap -Text $allText
    Assert-True -Condition (-not $all.Scalars.Contains('AuthProviders.Apple.AppSecretEnv') -and -not $all.Scalars.Contains('AuthProviders.Google.RequireUnionId')) -Because '身份令牌两段没有密钥变量,也没有 unionid 策略'

    $qqOnlyText = New-LoginAuthProvidersYaml -QQAppId $LoginQQTestAppId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET'
    Assert-NotMatch -Text $qqOnlyText -Pattern 'Apple|Google|ClientId' -Because '没配 Apple / Google 时片段里不出现这两段(与接入之前逐字相同)'
}

Test-Case '纯函数 Get-LoginAuthProviderParamErrors(Apple / Google):非法 ClientId、Google 的 ClientId 不是 OAuth 客户端 ID、非 dev 档的 http Endpoint、带用户信息的 Endpoint、有 Endpoint 无 ClientId 都报错并点名参数;合法组合放行' {
    $rejects = @(
        @{ Why = 'Apple ClientId 含空格'; Args = @{ AppleClientId = 'com.example mmorpg'; ReleaseProfile = 'dev' }; Pattern = '-LoginAppleClientId 只允许 \[A-Za-z0-9_\.-\]' }
        @{ Why = 'Google ClientId 含 ${'; Args = @{ GoogleClientId = '1-${CLIENT}.apps.googleusercontent.com'; ReleaseProfile = 'dev' }; Pattern = '-LoginGoogleClientId 只允许' }
        @{ Why = 'Google ClientId 是项目编号'; Args = @{ GoogleClientId = '123456789012'; ReleaseProfile = 'dev' }; Pattern = '-LoginGoogleClientId 须是 Google 的 OAuth 客户端 ID' }
        @{ Why = 'Google ClientId 只有后缀'; Args = @{ GoogleClientId = '.apps.googleusercontent.com'; ReleaseProfile = 'prod' }; Pattern = '-LoginGoogleClientId 须是 Google 的 OAuth 客户端 ID' }
        @{ Why = 'Google ClientId 后缀后面还有东西'; Args = @{ GoogleClientId = '1-abc.apps.googleusercontent.com.evil'; ReleaseProfile = 'prod' }; Pattern = '-LoginGoogleClientId 须是 Google 的 OAuth 客户端 ID' }
        @{ Why = 'prod 档 Apple http Endpoint'; Args = @{ AppleClientId = 'com.example.mmorpg'; AppleEndpoint = 'http://mock.contract:18090'; ReleaseProfile = 'prod' }; Pattern = '-LoginAppleEndpoint 在 -ReleaseProfile prod 只接受 https://.*验签公钥' }
        @{ Why = 'Google Endpoint 带用户信息'; Args = @{ GoogleClientId = $LoginGoogleTestClientId; GoogleEndpoint = 'https://ops:hunter2pw@mock.contract'; ReleaseProfile = 'dev' }; Pattern = '-LoginGoogleEndpoint 须是 https://主机'; NoEcho = 'hunter2pw' }
        @{ Why = '有 Apple Endpoint 无 ClientId'; Args = @{ AppleEndpoint = 'https://mock.contract'; ReleaseProfile = 'dev' }; Pattern = '给了 -LoginAppleEndpoint 却没给 -LoginAppleClientId' }
        @{ Why = '有 Google Endpoint 无 ClientId'; Args = @{ GoogleEndpoint = 'https://mock.contract'; ReleaseProfile = 'prod' }; Pattern = '给了 -LoginGoogleEndpoint 却没给 -LoginGoogleClientId' }
    )
    foreach ($case in $rejects) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-True -Condition ($errors.Count -ge 1) -Because "$($case.Why):必须报错(fail-closed),不能放行"
        Assert-Match -Text ($errors -join "`n") -Pattern $case.Pattern -Because "$($case.Why):错误文本必须点名参数与原因"
        $message = ''
        try { New-LoginAuthProvidersYaml @fnArgs -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^生成 login ConfigMap 的 AuthProviders 段失败:' -Because "$($case.Why):生成器用同一份规则纵深防御,必须 throw"
        if ($case.NoEcho) {
            Assert-NotMatch -Text (($errors -join "`n") + "`n" + $message) -Pattern ([regex]::Escape($case.NoEcho)) -Because "$($case.Why):报错不回显 Endpoint 的值(用户信息里可能有口令)"
        }
    }
    # 字符集不对时只报字符集一条,不再叠一条后缀错误。
    $doubled = @(Get-LoginAuthProviderParamErrors -GoogleClientId '1 2' -ReleaseProfile 'dev')
    Assert-Equal -Expected 1 -Actual $doubled.Count -Because "非法字符的 Google ClientId 只报一条(实际:$($doubled -join ' | '))"

    $passes = @(
        @{ Why = 'dev 档 http 沙箱'; Args = @{ AppleClientId = 'com.example.sandbox'; AppleEndpoint = 'http://127.0.0.1:18090'; GoogleClientId = 'sandbox-client.apps.googleusercontent.com'; GoogleEndpoint = 'http://login-oauth-mock.contract:18090'; ReleaseProfile = 'dev' } }
        @{ Why = 'prod 档生产地址'; Args = @{ AppleClientId = $LoginAppleTestClientId; GoogleClientId = $LoginGoogleTestClientId; ReleaseProfile = 'prod' } }
        @{ Why = 'Apple 的 Services ID 不受 Google 后缀限制'; Args = @{ AppleClientId = 'com.example.mmorpg.signin'; ReleaseProfile = 'staging' } }
    )
    foreach ($case in $passes) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-Equal -Expected 0 -Actual $errors.Count -Because "$($case.Why):合法组合必须放行(实际报错:$($errors -join ' | '))"
    }
}

Test-Case '端到端 dev 档配 Apple(沙箱 Endpoint)+ Google:ConfigMap 只写 ClientId 与给了的 Endpoint,不建任何 Secret、不注入变量;摘要行写明两个渠道都开了' {
    $run = $loginIdTokenDevRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档配 Apple / Google 不需要任何密钥,必须成功。输出: $($run.Output)"
    $out = $run.Output

    $cmBlock = Select-ManifestByName -Output $out -Name 'go-svc-login-config'
    $flat = ConvertTo-FlatManifest -Block $cmBlock
    $expected = [ordered]@{
        'data.login.yaml.AuthProviders.Apple.ClientId'  = $LoginAppleTestClientId
        'data.login.yaml.AuthProviders.Apple.Endpoint'  = $LoginIdTokenSandbox
        'data.login.yaml.AuthProviders.Google.ClientId' = $LoginGoogleTestClientId
    }
    foreach ($key in $expected.Keys) {
        $actual = Get-FlatValue -Flat $flat -KeyPath $key
        Assert-True -Condition ($actual -ceq $expected[$key]) -Because "$key 期望 '$($expected[$key])',实际 '$actual'"
    }
    $leafKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.login.yaml.AuthProviders' | Where-Object { $flat.Scalars[$_] -ne '' })
    Assert-Equal -Expected ($expected.Keys -join ',') -Actual ($leafKeys -join ',') -Because 'AuthProviders 下只有这三个值:没开的渠道不写,Google 没给 Endpoint 就不写'
    Assert-NotMatch -Text $out -Pattern '# Secret login-(apple|google)' -Because '身份令牌渠道没有密钥,不建 Secret'
    Assert-Match -Text $out -Pattern 'login_apple=True login_google=True' -Because '写路径入口的摘要行要写明两个渠道都开了'
}

# ─────────────────────────────────────────────────────────────────
# login 注销账号时撤销 Apple 令牌(docs/design/account-deletion.md §8.2):TeamId / KeyId 渲染与私钥注入
# ─────────────────────────────────────────────────────────────────
# 链路:-LoginAppleTeamId / -LoginAppleKeyId(只能与 -LoginAppleClientId 一起给)→ AuthProviders.Apple 的 TeamId、KeyId 与
# PrivateKeyEnv(只写变量名);环境变量 MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY(.p8 文件原文)→ zone namespace 的单键 Secret
# login-apple-signin(键 private-key)→ login 容器的同名变量(secretKeyRef)+ 指纹注解。走工作负载密钥目录,断言复用文件开头的工具。
# Go 侧契约见 go/login/internal/config/config.go IdTokenAuthConf 与 auth_providers.go resolveAppleRevokeKey(三项都写或都不写)。
# 纯函数沿用前几节抽出的那几个,另抽 Resolve-LoginAppleSignInPrivateKey;端到端另起 3 个 DryRun 子进程(都带 -SkipJavaSvc)。
$loginAppleRevokeResolverAst = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Resolve-LoginAppleSignInPrivateKey' }, $false)
if ($null -eq $loginAppleRevokeResolverAst) { throw 'k8s_deploy.ps1 缺少函数 Resolve-LoginAppleSignInPrivateKey(撤销 Apple 令牌的私钥解析被删了?后续断言无意义)' }
Set-Item -Path 'Function:script:Resolve-LoginAppleSignInPrivateKey' -Value $loginAppleRevokeResolverAst.Body.GetScriptBlock()

$LoginAppleTestTeamId = 'ABCDE12345'
$LoginAppleTestKeyId = 'KEY0123456'
# 外形同 .p8 文件(BEGIN / END PRIVATE KEY 之间只有 base64,结尾带换行),不是能用的私钥;用来断言它不出现在任何输出里。
$LoginAppleTestPrivateKeyBody = 'MIGTAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBHkwdwIBAQQgContractFixture0123456789abcdefghij'
$LoginAppleTestPrivateKey = "-----BEGIN PRIVATE KEY-----`n$LoginAppleTestPrivateKeyBody`n-----END PRIVATE KEY-----`n"
$LoginAppleRevokeArgs = @('-LoginAppleClientId', $LoginAppleTestClientId, '-LoginAppleTeamId', $LoginAppleTestTeamId, '-LoginAppleKeyId', $LoginAppleTestKeyId)
# dev:Apple 登录 + 撤销令牌。
$loginAppleRevokeDevRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + $LoginAppleRevokeArgs) -Env @{ MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY = $LoginAppleTestPrivateKey }
# 负向:给了两项却没设私钥(dev 也没有回落值)。
$loginAppleRevokeNoKeyRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + $LoginAppleRevokeArgs) -Env @{ MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY = '' }
# 负向:只给 -LoginAppleTeamId。私钥给齐,拒绝只能来自参数门禁。
$loginAppleRevokeHalfRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @('-LoginAppleClientId', $LoginAppleTestClientId, '-LoginAppleTeamId', $LoginAppleTestTeamId)) `
    -Env @{ MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY = $LoginAppleTestPrivateKey }

Test-Case '纯函数 Get-LoginAuthProviderParamErrors(Apple 撤销令牌):TeamId / KeyId 不是 10 位大写字母或数字、只给一个、没给 -LoginAppleClientId 都报错并点名参数,不回显值;两个都给且带 ClientId 放行' {
    $rejects = @(
        @{ Why = 'TeamId 小写'; Args = @{ AppleClientId = $LoginAppleTestClientId; AppleTeamId = 'abcde12345'; AppleKeyId = $LoginAppleTestKeyId; ReleaseProfile = 'prod' }; Pattern = '-LoginAppleTeamId 须是 Apple 开发者账号里的 Team ID'; NoEcho = 'abcde12345' }
        @{ Why = 'TeamId 只有 9 位'; Args = @{ AppleClientId = $LoginAppleTestClientId; AppleTeamId = 'ABCDE1234'; AppleKeyId = $LoginAppleTestKeyId; ReleaseProfile = 'dev' }; Pattern = '-LoginAppleTeamId 须是' }
        @{ Why = 'KeyId 结尾带换行($ 会放过,必须 \z)'; Args = @{ AppleClientId = $LoginAppleTestClientId; AppleTeamId = $LoginAppleTestTeamId; AppleKeyId = "$LoginAppleTestKeyId`n"; ReleaseProfile = 'dev' }; Pattern = '-LoginAppleKeyId 须是 Apple 开发者账号里的私钥的 Key ID' }
        @{ Why = 'KeyId 填成了文件名'; Args = @{ AppleClientId = $LoginAppleTestClientId; AppleTeamId = $LoginAppleTestTeamId; AppleKeyId = "AuthKey_$LoginAppleTestKeyId.p8"; ReleaseProfile = 'staging' }; Pattern = '-LoginAppleKeyId 须是'; NoEcho = 'AuthKey_' }
        @{ Why = '只给 TeamId'; Args = @{ AppleClientId = $LoginAppleTestClientId; AppleTeamId = $LoginAppleTestTeamId; ReleaseProfile = 'prod' }; Pattern = '-LoginAppleTeamId 与 -LoginAppleKeyId 要么都给要么都不给' }
        @{ Why = '只给 KeyId'; Args = @{ AppleClientId = $LoginAppleTestClientId; AppleKeyId = $LoginAppleTestKeyId; ReleaseProfile = 'dev' }; Pattern = '-LoginAppleTeamId 与 -LoginAppleKeyId 要么都给要么都不给' }
        @{ Why = '两个都给却没给 ClientId'; Args = @{ AppleTeamId = $LoginAppleTestTeamId; AppleKeyId = $LoginAppleTestKeyId; ReleaseProfile = 'prod' }; Pattern = '给了 -LoginAppleTeamId / -LoginAppleKeyId 却没给 -LoginAppleClientId' }
    )
    foreach ($case in $rejects) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-True -Condition ($errors.Count -ge 1) -Because "$($case.Why):必须报错(fail-closed),不能放行"
        Assert-Match -Text ($errors -join "`n") -Pattern $case.Pattern -Because "$($case.Why):错误文本必须点名参数与原因"
        $message = ''
        try { New-LoginAuthProvidersYaml @fnArgs -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^生成 login ConfigMap 的 AuthProviders 段失败:' -Because "$($case.Why):生成器用同一份规则纵深防御,必须 throw"
        if ($case.NoEcho) {
            Assert-NotMatch -Text (($errors -join "`n") + "`n" + $message) -Pattern ([regex]::Escape($case.NoEcho)) -Because "$($case.Why):报错只点参数名,不回显值"
        }
    }
    $passes = @(
        @{ Why = '两个都给且带 ClientId'; Args = @{ AppleClientId = $LoginAppleTestClientId; AppleTeamId = $LoginAppleTestTeamId; AppleKeyId = $LoginAppleTestKeyId; ReleaseProfile = 'prod' } }
        @{ Why = '两个都不给(不开撤销)'; Args = @{ AppleClientId = $LoginAppleTestClientId; ReleaseProfile = 'prod' } }
    )
    foreach ($case in $passes) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-Equal -Expected 0 -Actual $errors.Count -Because "$($case.Why):合法组合必须放行(实际报错:$($errors -join ' | '))"
    }
}

Test-Case '纯函数 New-LoginAuthProvidersYaml(Apple 撤销令牌):给了两项才写 TeamId / KeyId / PrivateKeyEnv,PrivateKeyEnv 是目录表 login-apple-signin 的变量名;没给时 Apple 段与之前逐字相同' {
    $flat = ConvertFrom-YamlToFlatMap -Text (New-LoginAuthProvidersYaml -AppleClientId $LoginAppleTestClientId -AppleTeamId $LoginAppleTestTeamId -AppleKeyId $LoginAppleTestKeyId `
            -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET')
    Assert-Equal -Expected 'AuthProviders,AuthProviders.Apple,AuthProviders.Apple.ClientId,AuthProviders.Apple.TeamId,AuthProviders.Apple.KeyId,AuthProviders.Apple.PrivateKeyEnv' `
        -Actual ((Get-FlatSubtreeKeys -Flat $flat -Path 'AuthProviders') -join ',') -Because '开撤销:Apple 段多 TeamId、KeyId、PrivateKeyEnv 三项,私钥本身不进配置'
    Assert-True -Condition ($flat.Scalars['AuthProviders.Apple.TeamId'] -ceq $LoginAppleTestTeamId -and $flat.Scalars['AuthProviders.Apple.KeyId'] -ceq $LoginAppleTestKeyId) -Because 'TeamId / KeyId 原样写出'
    # 生成器里的 PrivateKeyEnv 是字面量(它会被按 AST 单独抽出来跑,不读目录表):核对它与目录表的变量名逐字相同,否则 login 读的变量没人注入。
    $catalogAssign = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$script:WorkloadSecretCatalog' }, $true)
    $catalog = & ([scriptblock]::Create($catalogAssign.Right.Extent.Text))
    Assert-True -Condition ($catalog.Contains('login-apple-signin')) -Because '工作负载密钥目录里要有 login-apple-signin'
    Assert-Equal -Expected ([string]$catalog['login-apple-signin'].Env) -Actual $flat.Scalars['AuthProviders.Apple.PrivateKeyEnv'] -Because 'AuthProviders.Apple.PrivateKeyEnv 必须是目录表给 login-apple-signin 注入的那个变量'

    $plain = New-LoginAuthProvidersYaml -AppleClientId $LoginAppleTestClientId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET'
    Assert-NotMatch -Text $plain -Pattern 'TeamId|KeyId|PrivateKeyEnv|APPLE_SIGNIN' -Because '不开撤销时 Apple 段只有 ClientId(与接入撤销之前逐字相同)'
}

Test-Case '纯函数 Resolve-LoginAppleSignInPrivateKey:任何档位缺失即 throw(dev 也没有回落值)并点名参数与环境变量;prod 占位串、不是 .p8 的 PEM 原文(文件路径、Key ID、${)都拒绝且不回显值;结尾带换行(LF / CRLF)的合法 PEM 原样返回' {
    $envName = 'MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY'
    $saved = [System.Environment]::GetEnvironmentVariable($envName)
    try {
        $cases = @(
            @{ Why = 'dev 未设置'; Profile = 'dev'; Value = ''; Pattern = '-LoginAppleTeamId / -LoginAppleKeyId 需要环境变量 MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY' }
            @{ Why = 'staging 未设置'; Profile = 'staging'; Value = ''; Pattern = 'ReleaseProfile=staging 要求从环境变量 MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY' }
            @{ Why = 'prod 占位串'; Profile = 'prod'; Value = 'change-me-in-production'; Pattern = 'MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY.*仍是占位串' }
            @{ Why = 'dev 填成文件路径'; Profile = 'dev'; Value = "C:/secrets/AuthKey_$LoginAppleTestKeyId.p8"; Pattern = 'MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY 不是 \.p8 私钥的 PEM 原文'; NoEcho = $true }
            @{ Why = 'prod 填成 Key ID'; Profile = 'prod'; Value = "$LoginAppleTestKeyId-$LoginAppleTestTeamId"; Pattern = 'MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY 不是 \.p8 私钥的 PEM 原文'; NoEcho = $true }
            @{ Why = 'dev PEM 中间是 ${'; Profile = 'dev'; Value = "-----BEGIN PRIVATE KEY-----`n`${APPLE_SIGNIN_KEY}`n-----END PRIVATE KEY-----`n"; Pattern = 'MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY 不是 \.p8 私钥的 PEM 原文' }
        )
        foreach ($case in $cases) {
            [System.Environment]::SetEnvironmentVariable($envName, $case.Value)
            $message = ''
            try { Resolve-LoginAppleSignInPrivateKey -ReleaseProfile $case.Profile | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern $case.Pattern -Because "$($case.Why):必须在写操作之前 throw 并点名环境变量"
            if ($case.NoEcho) {
                Assert-NotMatch -Text $message -Pattern ([regex]::Escape($case.Value.Trim())) -Because "$($case.Why):报错不回显值"
            }
        }
        foreach ($profileName in @('dev', 'staging', 'prod')) {
            foreach ($pem in @($LoginAppleTestPrivateKey, ($LoginAppleTestPrivateKey -replace "`n", "`r`n"), $LoginAppleTestPrivateKey.TrimEnd("`n"))) {
                [System.Environment]::SetEnvironmentVariable($envName, $pem)
                $got = Resolve-LoginAppleSignInPrivateKey -ReleaseProfile $profileName
                Assert-True -Condition ($got -ceq $pem) -Because "$profileName 档合法 PEM 必须原样返回(结尾的换行照收,不 trim、不改写)"
            }
        }
    }
    finally {
        [System.Environment]::SetEnvironmentVariable($envName, $saved)
    }
}

Test-Case 'login Apple 撤销令牌不配(基线):login 不注入私钥、不带它的指纹、不建 Secret login-apple-signin,残留的 Secret 照删;摘要行写明没开' {
    $doc = Select-WorkloadSecretDoc -Output $devOut -Name 'login' -Label 'dev 基线 login'
    Assert-NoWorkloadSecret -Doc $doc -SecretName 'login-apple-signin' -Label 'dev 基线 login'
    Assert-NotMatch -Text $devOut -Pattern '# Secret login-apple-signin ' -Because '没给 -LoginAppleTeamId 就不建 Secret'
    Assert-Match -Text $devOut -Pattern '(?m)^\[dry-run\] kubectl delete secret login-apple-signin -n \S+ --ignore-not-found\s*$' -Because '不粘滞:上次开过、这次没给,要删掉残留的私钥 Secret'
    Assert-Match -Text $devOut -Pattern 'login_apple_revoke=False' -Because '写路径入口的摘要行要写明撤销没开'
}

Test-Case '端到端 dev 档配 Apple 与撤销令牌:Apple 段多 TeamId / KeyId / PrivateKeyEnv,私钥原文不进输出,经单键 Secret login-apple-signin 注入并带指纹,Secret 先于引用、开着时不删;摘要行写明开了' {
    $run = $loginAppleRevokeDevRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档配 Apple 撤销并给了私钥必须成功。输出: $($run.Output)"
    $out = $run.Output
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'go-svc-login-config')
    $expected = [ordered]@{
        'data.login.yaml.AuthProviders.Apple.ClientId'      = $LoginAppleTestClientId
        'data.login.yaml.AuthProviders.Apple.TeamId'        = $LoginAppleTestTeamId
        'data.login.yaml.AuthProviders.Apple.KeyId'         = $LoginAppleTestKeyId
        'data.login.yaml.AuthProviders.Apple.PrivateKeyEnv' = $WorkloadSecretSpecs['login-apple-signin'].Env
    }
    foreach ($key in $expected.Keys) {
        $actual = Get-FlatValue -Flat $flat -KeyPath $key
        Assert-True -Condition ($actual -ceq $expected[$key]) -Because "$key 期望 '$($expected[$key])',实际 '$actual'"
    }
    $leafKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.login.yaml.AuthProviders' | Where-Object { $flat.Scalars[$_] -ne '' })
    Assert-Equal -Expected ($expected.Keys -join ',') -Actual ($leafKeys -join ',') -Because 'AuthProviders 下只有这四个值:私钥不进 ConfigMap,只写变量名'
    Assert-True -Condition (-not $out.Contains($LoginAppleTestPrivateKeyBody)) -Because '私钥只经 Secret 进容器:ConfigMap、Secret 意图行、指纹注解、日志里都不得有原文'

    $doc = Select-WorkloadSecretDoc -Output $out -Name 'login' -Label 'dev Apple 撤销 login'
    Assert-WorkloadSecretEnvRef -Doc $doc -SecretName 'login-apple-signin' -Label 'dev Apple 撤销 login'
    Assert-WorkloadSecretHash -Doc $doc -SecretName 'login-apple-signin' -Value $LoginAppleTestPrivateKey -Label 'dev Apple 撤销 login'
    $pattern = '(?m)^\[dry-run\] kubectl apply -n \S+ -f -   # Secret login-apple-signin \(key private-key; value hidden\)'
    $line = [regex]::Match($out, $pattern)
    $firstRef = $out.IndexOf("- name: $($WorkloadSecretSpecs['login-apple-signin'].Env)")
    Assert-True -Condition ($line.Success -and $firstRef -gt $line.Index) -Because 'Secret login-apple-signin 必须先于引用它的 login 落地(secretKeyRef 不是 optional)'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($out, $pattern).Count) -Because '同一次运行里 Secret login-apple-signin 只写一次'
    Assert-NotMatch -Text $out -Pattern 'kubectl delete secret login-apple-signin ' -Because '开着撤销时不删自己要用的 Secret'
    Assert-Match -Text $out -Pattern 'login_apple=True login_google=False login_apple_revoke=True' -Because '写路径入口的摘要行要写明 Apple 登录与撤销都开了(只展示是否启用,不展示密钥)'
}

Test-Case '端到端负向:dev 档给了 -LoginAppleTeamId / -LoginAppleKeyId 却没设 MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY,在任何 kubectl 写操作之前拒绝(没有回落值)' {
    $run = $loginAppleRevokeNoKeyRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "缺私钥必须阻断:login 对缺失的 PrivateKeyEnv 拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern '-LoginAppleTeamId / -LoginAppleKeyId 需要环境变量 MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY' -Because '错误必须点名参数与缺哪个环境变量'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
}

Test-Case '端到端负向:只给 -LoginAppleTeamId,在密钥解析与任何 kubectl 写操作之前拒绝,报的是参数原因(两个参数都传进了参数门禁)' {
    $run = $loginAppleRevokeHalfRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "只给一项必须拒绝:login 对只写一项的配置拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern 'login 第三方登录参数校验失败' -Because '拒绝来自写路径入口的参数门禁(Assert-LoginAuthProviderParams)'
    Assert-Match -Text $run.Output -Pattern '-LoginAppleTeamId 与 -LoginAppleKeyId 要么都给要么都不给' -Because '错误必须点名两个参数与原因'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '参数门禁先于任何写操作'
    Assert-NotMatch -Text $run.Output -Pattern 'Client entry: mode=' -Because '参数门禁排在入口摘要行之前,拒绝后不再往下走'
}

Test-Case 'Apple 撤销令牌源码形状:私钥只在 Initialize-InjectedSecrets 解析、只在部署 login 且给了 -LoginAppleTeamId 时;删残留用的 Secret 名就是工作负载密钥目录的键' {
    $initFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Initialize-InjectedSecrets' }, $false)
    Assert-True -Condition ($null -ne $initFn) -Because '要有 Initialize-InjectedSecrets'
    $resolveCalls = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Resolve-LoginAppleSignInPrivateKey' }, $true))
    Assert-Equal -Expected 1 -Actual $resolveCalls.Count -Because '私钥只在一处解析'
    Assert-True -Condition ($resolveCalls[0].Extent.StartOffset -gt $initFn.Extent.StartOffset -and $resolveCalls[0].Extent.EndOffset -lt $initFn.Extent.EndOffset) -Because '解析在 Initialize-InjectedSecrets 里(写路径入口懒解析,*-down / *-status 不被它挡住)'
    $guard = $resolveCalls[0].Parent
    while ($null -ne $guard -and $guard -isnot [System.Management.Automation.Language.IfStatementAst]) { $guard = $guard.Parent }
    Assert-True -Condition ($null -ne $guard) -Because '解析必须包在 if 里'
    $condition = $guard.Clauses[0].Item1.Extent.Text
    Assert-True -Condition ($condition.Contains('$LoginAppleTeamId') -and $condition.Contains('Test-ZoneLoginDeployed')) -Because "只在部署 login 且给了 -LoginAppleTeamId 时解析(实际条件:$condition)"
    $applyOne = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Apply-OneGoSvc' }, $false)
    Assert-True -Condition ($null -ne $applyOne) -Because '要有 Apply-OneGoSvc'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($applyOne.Extent.Text, '"delete", "secret", "login-apple-signin"').Count) -Because 'Apply-OneGoSvc 删残留的 Secret 名必须是目录表的键 login-apple-signin(名字不一致就删不到)'
}

# ─────────────────────────────────────────────────────────────────
# login 官方通行证(自托管 Casdoor OIDC,docs/design/official-passport-registration.md):AuthProviders.Passport 渲染与管理凭据注入
# ─────────────────────────────────────────────────────────────────
# 链路:-LoginPassportIssuer / -LoginPassportClientId / -LoginPassportAdminClientId(要么都给要么都不给)+ 可选的 -LoginPassportEndpoint →
# login ConfigMap 的 AuthProviders.Passport(Issuer、ClientId、给了的 Endpoint、AdminClientId 与只写变量名的 AdminClientSecretEnv);
# 环境变量 MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET(通行证里机密应用的 ClientSecret)→ zone namespace 的单键 Secret login-passport-admin
# (键 client-secret)→ login 容器的同名变量(secretKeyRef)+ 指纹注解。走工作负载密钥目录,断言复用文件开头的工具。
# Go 侧契约见 go/login/internal/config/passport_auth.go(PassportAuthConf / resolvePassportProvider:生产模式缺管理凭据即拒启,
# AdminClientId 不能等于 ClientId,Issuer 生产只认 https 且不带末尾的 /)。
# 纯函数沿用前几节抽出的那几个,另抽 Resolve-LoginPassportAdminClientSecret;端到端另起 3 个 DryRun 子进程(都带 -SkipJavaSvc)。
$loginPassportResolverAst = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Resolve-LoginPassportAdminClientSecret' }, $false)
if ($null -eq $loginPassportResolverAst) { throw 'k8s_deploy.ps1 缺少函数 Resolve-LoginPassportAdminClientSecret(官方通行证管理凭据的解析被删了?后续断言无意义)' }
Set-Item -Path 'Function:script:Resolve-LoginPassportAdminClientSecret' -Value $loginPassportResolverAst.Body.GetScriptBlock()

$LoginPassportTestIssuer = 'https://passport.contract.test'
$LoginPassportTestClientId = 'contract-game-client'
$LoginPassportTestAdminClientId = 'contract-game-server'
$LoginPassportTestEndpoint = 'http://casdoor.contract-infra:8000'
# 不短于 16 位、非占位、不含首尾空白,与别的测试密钥都不同;用来断言它不出现在任何输出里。
$LoginPassportTestSecret = 'contract-passport-admin-secret-0123456789'
$LoginPassportArgs = @('-LoginPassportIssuer', $LoginPassportTestIssuer, '-LoginPassportClientId', $LoginPassportTestClientId, '-LoginPassportAdminClientId', $LoginPassportTestAdminClientId)
# dev:官方通行证,带内网的 http Endpoint。
$loginPassportDevRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + $LoginPassportArgs + @('-LoginPassportEndpoint', $LoginPassportTestEndpoint)) -Env @{ MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET = $LoginPassportTestSecret }
# 负向:三项给齐却没设管理凭据(dev 也没有回落值)。
$loginPassportNoSecretRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + $LoginPassportArgs) -Env @{ MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET = '' }
# 负向:没给 -LoginPassportAdminClientId。管理凭据给齐,拒绝只能来自参数门禁。
$loginPassportHalfRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @('-LoginPassportIssuer', $LoginPassportTestIssuer, '-LoginPassportClientId', $LoginPassportTestClientId)) `
    -Env @{ MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET = $LoginPassportTestSecret }

Test-Case '纯函数 Get-LoginAuthProviderParamErrors(官方通行证):三项不齐、AdminClientId 等于 ClientId、非 dev 档的 http Issuer、带末尾 / 或用户信息或查询串或片段的 Issuer、非法的应用标识、单给 Endpoint 都报错并点名参数,不回显值;一处错只报一条;合法组合放行' {
    # 在合法的三项上改几项(给空串 = 不给这一项),带上档位。
    $with = {
        param([hashtable]$Set, [string]$ReleaseProfile = 'prod')
        $fnArgs = @{ PassportIssuer = $LoginPassportTestIssuer; PassportClientId = $LoginPassportTestClientId; PassportAdminClientId = $LoginPassportTestAdminClientId; ReleaseProfile = $ReleaseProfile }
        foreach ($key in $Set.Keys) { $fnArgs[$key] = $Set[$key] }
        return $fnArgs
    }
    $rejects = @(
        @{ Why = '缺管理应用'; Args = (& $with @{ PassportAdminClientId = '' }); Pattern = '-LoginPassportIssuer、-LoginPassportClientId 与 -LoginPassportAdminClientId 要么都给要么都不给' }
        @{ Why = '缺签发方'; Args = (& $with @{ PassportIssuer = '' } 'dev'); Pattern = '-LoginPassportIssuer、-LoginPassportClientId 与 -LoginPassportAdminClientId 要么都给要么都不给' }
        @{ Why = '缺客户端应用'; Args = (& $with @{ PassportClientId = '' } 'staging'); Pattern = '-LoginPassportIssuer、-LoginPassportClientId 与 -LoginPassportAdminClientId 要么都给要么都不给' }
        @{ Why = '只给签发方'; Args = (& $with @{ PassportClientId = ''; PassportAdminClientId = '' } 'dev'); Pattern = '-LoginPassportIssuer、-LoginPassportClientId 与 -LoginPassportAdminClientId 要么都给要么都不给' }
        @{ Why = 'AdminClientId 等于 ClientId'; Args = (& $with @{ PassportAdminClientId = $LoginPassportTestClientId }); Pattern = '-LoginPassportAdminClientId 与 -LoginPassportClientId 相同' }
        @{ Why = 'prod 档 http Issuer'; Args = (& $with @{ PassportIssuer = 'http://passport.contract.test' }); Pattern = '-LoginPassportIssuer 在 -ReleaseProfile prod 只接受 https://' }
        @{ Why = 'staging 档 http Issuer'; Args = (& $with @{ PassportIssuer = 'http://passport.contract.test:8000' } 'staging'); Pattern = '-LoginPassportIssuer 在 -ReleaseProfile staging 只接受 https://' }
        @{ Why = 'Issuer 带末尾的 /'; Args = (& $with @{ PassportIssuer = 'https://passport.contract.test/' } 'dev'); Pattern = '-LoginPassportIssuer 须是 https://主机' }
        @{ Why = 'Issuer 的路径带末尾的 /'; Args = (& $with @{ PassportIssuer = 'https://passport.contract.test/auth/' }); Pattern = '-LoginPassportIssuer 须是 https://主机' }
        @{ Why = 'Issuer 带用户信息'; Args = (& $with @{ PassportIssuer = 'https://ops:hunter2pw@passport.contract.test' }); Pattern = '-LoginPassportIssuer 须是 https://主机'; NoEcho = 'hunter2pw' }
        @{ Why = 'Issuer 带查询串'; Args = (& $with @{ PassportIssuer = 'https://passport.contract.test?tenant=1' }); Pattern = '-LoginPassportIssuer 须是 https://主机' }
        @{ Why = 'Issuer 带片段'; Args = (& $with @{ PassportIssuer = 'https://passport.contract.test#top' }); Pattern = '-LoginPassportIssuer 须是 https://主机' }
        @{ Why = 'Issuer 没有 scheme'; Args = (& $with @{ PassportIssuer = 'passport.contract.test' } 'dev'); Pattern = '-LoginPassportIssuer 须是 https://主机' }
        @{ Why = 'Issuer 结尾带换行($ 会放过,必须 \z)'; Args = (& $with @{ PassportIssuer = "https://passport.contract.test`n" }); Pattern = '-LoginPassportIssuer 须是 https://主机' }
        @{ Why = 'Issuer 含 ${'; Args = (& $with @{ PassportIssuer = 'https://${PASSPORT_HOST}' } 'dev'); Pattern = '-LoginPassportIssuer 含未展开的' }
        @{ Why = 'ClientId 含空格'; Args = (& $with @{ PassportClientId = 'contract game client' } 'dev'); Pattern = '-LoginPassportClientId 只允许 \[A-Za-z0-9_\.-\]' }
        @{ Why = 'AdminClientId 结尾带换行'; Args = (& $with @{ PassportAdminClientId = "$LoginPassportTestAdminClientId`n" }); Pattern = '-LoginPassportAdminClientId 只允许 \[A-Za-z0-9_\.-\]' }
        @{ Why = '单给 Endpoint'; Args = @{ PassportEndpoint = 'https://casdoor.contract.test'; ReleaseProfile = 'prod' }; Pattern = '给了 -LoginPassportEndpoint 却没给 -LoginPassportClientId' }
        @{ Why = 'prod 档 http Endpoint'; Args = (& $with @{ PassportEndpoint = $LoginPassportTestEndpoint }); Pattern = '-LoginPassportEndpoint 在 -ReleaseProfile prod 只接受 https://.*验签公钥' }
    )
    foreach ($case in $rejects) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-True -Condition ($errors.Count -ge 1) -Because "$($case.Why):必须报错(fail-closed),不能放行"
        Assert-Match -Text ($errors -join "`n") -Pattern $case.Pattern -Because "$($case.Why):错误文本必须点名参数与原因"
        $message = ''
        try { New-LoginAuthProvidersYaml @fnArgs -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET' | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^生成 login ConfigMap 的 AuthProviders 段失败:' -Because "$($case.Why):生成器用同一份规则纵深防御,必须 throw"
        if ($case.NoEcho) {
            Assert-NotMatch -Text (($errors -join "`n") + "`n" + $message) -Pattern ([regex]::Escape($case.NoEcho)) -Because "$($case.Why):报错不回显 Issuer 的值(用户信息里可能有口令)"
        }
    }
    # 一处错只报一条:http 的 Issuer 不再叠一条形状错误,三项不齐不再叠一条「相同」。
    foreach ($single in @((& $with @{ PassportIssuer = 'http://passport.contract.test' }), (& $with @{ PassportAdminClientId = '' }))) {
        $errors = @(Get-LoginAuthProviderParamErrors @single)
        Assert-Equal -Expected 1 -Actual $errors.Count -Because "一处错只报一条(实际:$($errors -join ' | '))"
    }

    $passes = @(
        @{ Why = 'prod 档三项给齐'; Args = (& $with @{}) }
        @{ Why = 'prod 档带 https Endpoint,Issuer 带端口与路径'; Args = (& $with @{ PassportIssuer = 'https://passport.contract.test:8443/auth'; PassportEndpoint = 'https://casdoor.contract.test:8000' }) }
        @{ Why = 'dev 档 http 的 Issuer 与内网 Endpoint'; Args = (& $with @{ PassportIssuer = 'http://passport.contract.test:8000'; PassportEndpoint = $LoginPassportTestEndpoint } 'dev') }
        @{ Why = '都不给(不开通行证)'; Args = @{ ReleaseProfile = 'prod' } }
    )
    foreach ($case in $passes) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAuthProviderParamErrors @fnArgs)
        Assert-Equal -Expected 0 -Actual $errors.Count -Because "$($case.Why):合法组合必须放行(实际报错:$($errors -join ' | '))"
    }
}

Test-Case '纯函数 New-LoginAuthProvidersYaml(官方通行证):给了三项才写 Passport 段,键是 Issuer / ClientId / AdminClientId / AdminClientSecretEnv,Endpoint 只在给了时写;AdminClientSecretEnv 是目录表 login-passport-admin 的变量名,从不写内联密钥;七段齐全时通行证排在最后;没开时片段里不出现这一段' {
    $flat = ConvertFrom-YamlToFlatMap -Text (New-LoginAuthProvidersYaml -PassportIssuer $LoginPassportTestIssuer -PassportClientId $LoginPassportTestClientId `
            -PassportAdminClientId $LoginPassportTestAdminClientId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET')
    Assert-Equal -Expected 'AuthProviders,AuthProviders.Passport,AuthProviders.Passport.Issuer,AuthProviders.Passport.ClientId,AuthProviders.Passport.AdminClientId,AuthProviders.Passport.AdminClientSecretEnv' `
        -Actual ((Get-FlatSubtreeKeys -Flat $flat -Path 'AuthProviders') -join ',') -Because '只配通行证且不给 Endpoint:四个键,管理凭据本身不进配置(Endpoint 不写 = login 直接用 Issuer)'
    Assert-True -Condition ($flat.Scalars['AuthProviders.Passport.Issuer'] -ceq $LoginPassportTestIssuer -and $flat.Scalars['AuthProviders.Passport.ClientId'] -ceq $LoginPassportTestClientId -and
        $flat.Scalars['AuthProviders.Passport.AdminClientId'] -ceq $LoginPassportTestAdminClientId) -Because 'Issuer / ClientId / AdminClientId 原样写出'
    # 生成器里的 AdminClientSecretEnv 是字面量(它会被按 AST 单独抽出来跑,不读目录表):核对它与目录表的变量名逐字相同,否则 login 读的变量没人注入。
    $catalogAssign = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$script:WorkloadSecretCatalog' }, $true)
    $catalog = & ([scriptblock]::Create($catalogAssign.Right.Extent.Text))
    Assert-True -Condition ($catalog.Contains('login-passport-admin')) -Because '工作负载密钥目录里要有 login-passport-admin'
    Assert-Equal -Expected ([string]$catalog['login-passport-admin'].Env) -Actual $flat.Scalars['AuthProviders.Passport.AdminClientSecretEnv'] -Because 'AuthProviders.Passport.AdminClientSecretEnv 必须是目录表给 login-passport-admin 注入的那个变量'
    Assert-True -Condition (-not $flat.Scalars.Contains('AuthProviders.Passport.AdminClientSecret')) -Because '从不写内联的 AdminClientSecret(login 生产模式拒绝内联密钥)'

    $withEndpoint = ConvertFrom-YamlToFlatMap -Text (New-LoginAuthProvidersYaml -PassportIssuer $LoginPassportTestIssuer -PassportClientId $LoginPassportTestClientId `
            -PassportEndpoint 'https://casdoor.contract.test:8000' -PassportAdminClientId $LoginPassportTestAdminClientId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET')
    Assert-Equal -Expected 'AuthProviders,AuthProviders.Passport,AuthProviders.Passport.Issuer,AuthProviders.Passport.ClientId,AuthProviders.Passport.Endpoint,AuthProviders.Passport.AdminClientId,AuthProviders.Passport.AdminClientSecretEnv' `
        -Actual ((Get-FlatSubtreeKeys -Flat $withEndpoint -Path 'AuthProviders') -join ',') -Because '给了 Endpoint 才多这一个键'
    Assert-Equal -Expected 'https://casdoor.contract.test:8000' -Actual $withEndpoint.Scalars['AuthProviders.Passport.Endpoint'] -Because 'Endpoint 原样写出'

    $allText = New-LoginAuthProvidersYaml -WeChatAppId $LoginWeChatTestAppId -QQAppId $LoginQQTestAppId `
        -WeChatMiniGameAppId $LoginWeChatMiniGameTestAppId -DouyinMiniGameAppId $LoginDouyinMiniGameTestAppId `
        -AppleClientId $LoginAppleTestClientId -GoogleClientId $LoginGoogleTestClientId `
        -PassportIssuer $LoginPassportTestIssuer -PassportClientId $LoginPassportTestClientId -PassportAdminClientId $LoginPassportTestAdminClientId `
        -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET'
    $sectionOrder = (@([regex]::Matches($allText, '(?m)^  (?<name>[A-Za-z]+):[ ]*$') | ForEach-Object { $_.Groups['name'].Value }) -join ',')
    Assert-Equal -Expected 'WeChat,QQ,WeChatMiniGame,DouyinMiniGame,Apple,Google,Passport' -Actual $sectionOrder -Because '七段的先后固定(防误关的照传串按这个顺序拼),通行证排在最后'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($allText, '(?m)^AuthProviders:[ ]*$').Count) -Because '片段里顶层 AuthProviders: 恰好一个'

    $appleOnlyText = New-LoginAuthProvidersYaml -AppleClientId $LoginAppleTestClientId -ReleaseProfile 'prod' -WeChatAppSecretEnv 'LOGIN_WECHAT_APP_SECRET'
    Assert-NotMatch -Text $appleOnlyText -Pattern 'Passport|Issuer|AdminClient|通行证' -Because '没配通行证时片段里不出现这一段(与接入之前逐字相同)'
}

Test-Case '纯函数 Resolve-LoginPassportAdminClientSecret:任何档位缺失即 throw(dev 也没有回落值)并点名参数与环境变量;prod 占位串与过短、各档的首尾空白与 ${ 都拒绝且不回显值;合法值原样返回' {
    $envName = 'MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET'
    $saved = [System.Environment]::GetEnvironmentVariable($envName)
    try {
        $cases = @(
            @{ Why = 'dev 未设置'; Profile = 'dev'; Value = ''; Pattern = '-LoginPassportIssuer / -LoginPassportAdminClientId 需要环境变量 MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET' }
            @{ Why = 'staging 未设置'; Profile = 'staging'; Value = ''; Pattern = 'ReleaseProfile=staging 要求从环境变量 MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET' }
            @{ Why = 'prod 占位串'; Profile = 'prod'; Value = 'change-me-in-production'; Pattern = 'MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET.*仍是占位串' }
            @{ Why = 'prod 短于 16 位'; Profile = 'prod'; Value = 'short-secret-01'; Pattern = 'MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET.*长度 15 < 要求的 16'; NoEcho = $true }
            @{ Why = 'dev 结尾带换行'; Profile = 'dev'; Value = "$LoginPassportTestSecret`n"; Pattern = 'MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET 的值含首尾空白'; NoEcho = $true }
            @{ Why = 'prod 开头带空格'; Profile = 'prod'; Value = " $LoginPassportTestSecret"; Pattern = 'MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET 的值含首尾空白'; NoEcho = $true }
            @{ Why = 'staging 含 ${'; Profile = 'staging'; Value = 'contract-${PASSPORT_ADMIN_SECRET}-0123'; Pattern = 'MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET 的值含未展开的'; NoEcho = $true }
        )
        foreach ($case in $cases) {
            [System.Environment]::SetEnvironmentVariable($envName, $case.Value)
            $message = ''
            try { Resolve-LoginPassportAdminClientSecret -ReleaseProfile $case.Profile | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern $case.Pattern -Because "$($case.Why):必须在写操作之前 throw 并点名环境变量"
            if ($case.NoEcho) {
                Assert-NotMatch -Text $message -Pattern ([regex]::Escape($case.Value.Trim())) -Because "$($case.Why):报错不回显值"
            }
        }
        foreach ($profileName in @('dev', 'staging', 'prod')) {
            [System.Environment]::SetEnvironmentVariable($envName, $LoginPassportTestSecret)
            $got = Resolve-LoginPassportAdminClientSecret -ReleaseProfile $profileName
            Assert-True -Condition ($got -ceq $LoginPassportTestSecret) -Because "$profileName 档合法值必须原样返回"
        }
    }
    finally {
        [System.Environment]::SetEnvironmentVariable($envName, $saved)
    }
}

Test-Case 'login 官方通行证不配(基线):login 不注入管理凭据、不带它的指纹、不建 Secret login-passport-admin,残留的 Secret 照删;摘要行写明没开' {
    $doc = Select-WorkloadSecretDoc -Output $devOut -Name 'login' -Label 'dev 基线 login'
    Assert-NoWorkloadSecret -Doc $doc -SecretName 'login-passport-admin' -Label 'dev 基线 login'
    Assert-NotMatch -Text $devOut -Pattern '# Secret login-passport-admin ' -Because '没给 -LoginPassportIssuer 就不建 Secret'
    Assert-Match -Text $devOut -Pattern '(?m)^\[dry-run\] kubectl delete secret login-passport-admin -n \S+ --ignore-not-found\s*$' -Because '不粘滞:上次开过、这次没给,要删掉残留的管理凭据 Secret'
    Assert-Match -Text $devOut -Pattern 'login_passport=False' -Because '写路径入口的摘要行要写明通行证没开'
}

Test-Case '端到端 dev 档配官方通行证:ConfigMap 写 Issuer / ClientId / Endpoint / AdminClientId 与变量名,管理凭据原文不进输出,经单键 Secret login-passport-admin 注入并带指纹,Secret 先于引用、开着时不删;摘要行写明开了' {
    $run = $loginPassportDevRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档配官方通行证并给了管理凭据必须成功。输出: $($run.Output)"
    $out = $run.Output
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'go-svc-login-config')
    $expected = [ordered]@{
        'data.login.yaml.AuthProviders.Passport.Issuer'               = $LoginPassportTestIssuer
        'data.login.yaml.AuthProviders.Passport.ClientId'             = $LoginPassportTestClientId
        'data.login.yaml.AuthProviders.Passport.Endpoint'             = $LoginPassportTestEndpoint
        'data.login.yaml.AuthProviders.Passport.AdminClientId'        = $LoginPassportTestAdminClientId
        'data.login.yaml.AuthProviders.Passport.AdminClientSecretEnv' = $WorkloadSecretSpecs['login-passport-admin'].Env
    }
    foreach ($key in $expected.Keys) {
        $actual = Get-FlatValue -Flat $flat -KeyPath $key
        Assert-True -Condition ($actual -ceq $expected[$key]) -Because "$key 期望 '$($expected[$key])',实际 '$actual'"
    }
    $leafKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.login.yaml.AuthProviders' | Where-Object { $flat.Scalars[$_] -ne '' })
    Assert-Equal -Expected ($expected.Keys -join ',') -Actual ($leafKeys -join ',') -Because 'AuthProviders 下只有这五个值:管理凭据不进 ConfigMap,只写变量名'
    Assert-True -Condition (-not $out.Contains($LoginPassportTestSecret)) -Because '管理凭据只经 Secret 进容器:ConfigMap、Secret 意图行、指纹注解、日志里都不得有原文'

    $doc = Select-WorkloadSecretDoc -Output $out -Name 'login' -Label 'dev 官方通行证 login'
    Assert-WorkloadSecretEnvRef -Doc $doc -SecretName 'login-passport-admin' -Label 'dev 官方通行证 login'
    Assert-WorkloadSecretHash -Doc $doc -SecretName 'login-passport-admin' -Value $LoginPassportTestSecret -Label 'dev 官方通行证 login'
    $pattern = '(?m)^\[dry-run\] kubectl apply -n \S+ -f -   # Secret login-passport-admin \(key client-secret; value hidden\)'
    $line = [regex]::Match($out, $pattern)
    $firstRef = $out.IndexOf("- name: $($WorkloadSecretSpecs['login-passport-admin'].Env)")
    Assert-True -Condition ($line.Success -and $firstRef -gt $line.Index) -Because 'Secret login-passport-admin 必须先于引用它的 login 落地(secretKeyRef 不是 optional)'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($out, $pattern).Count) -Because '同一次运行里 Secret login-passport-admin 只写一次'
    Assert-NotMatch -Text $out -Pattern 'kubectl delete secret login-passport-admin ' -Because '开着通行证时不删自己要用的 Secret'
    Assert-Match -Text $out -Pattern 'login_anti_addiction=False login_passport=True' -Because '写路径入口的摘要行要写明通行证开了(只展示是否启用,不展示密钥)'
}

Test-Case '端到端负向:dev 档给了官方通行证三项却没设 MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET,在任何 kubectl 写操作之前拒绝(没有回落值)' {
    $run = $loginPassportNoSecretRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "缺管理凭据必须阻断:login 对缺失的 AdminClientSecretEnv 拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern '-LoginPassportIssuer / -LoginPassportAdminClientId 需要环境变量 MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET' -Because '错误必须点名参数与缺哪个环境变量'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
}

Test-Case '端到端负向:没给 -LoginPassportAdminClientId,在密钥解析与任何 kubectl 写操作之前拒绝,报的是参数原因(参数传进了参数门禁)' {
    $run = $loginPassportHalfRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "三项不齐必须拒绝:login 生产模式对缺管理凭据的配置拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern 'login 第三方登录参数校验失败' -Because '拒绝来自写路径入口的参数门禁(Assert-LoginAuthProviderParams)'
    Assert-Match -Text $run.Output -Pattern '-LoginPassportIssuer、-LoginPassportClientId 与 -LoginPassportAdminClientId 要么都给要么都不给' -Because '错误必须点名三个参数与原因'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '参数门禁先于任何写操作'
    Assert-NotMatch -Text $run.Output -Pattern 'Client entry: mode=' -Because '参数门禁排在入口摘要行之前,拒绝后不再往下走'
}

Test-Case '官方通行证源码形状:管理凭据只在 Initialize-InjectedSecrets 解析、只在部署 login 且给了 -LoginPassportIssuer 时;删残留用的 Secret 名就是工作负载密钥目录的键' {
    $initFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Initialize-InjectedSecrets' }, $false)
    Assert-True -Condition ($null -ne $initFn) -Because '要有 Initialize-InjectedSecrets'
    $resolveCalls = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Resolve-LoginPassportAdminClientSecret' }, $true))
    Assert-Equal -Expected 1 -Actual $resolveCalls.Count -Because '管理凭据只在一处解析'
    Assert-True -Condition ($resolveCalls[0].Extent.StartOffset -gt $initFn.Extent.StartOffset -and $resolveCalls[0].Extent.EndOffset -lt $initFn.Extent.EndOffset) -Because '解析在 Initialize-InjectedSecrets 里(写路径入口懒解析,*-down / *-status 不被它挡住)'
    $guard = $resolveCalls[0].Parent
    while ($null -ne $guard -and $guard -isnot [System.Management.Automation.Language.IfStatementAst]) { $guard = $guard.Parent }
    Assert-True -Condition ($null -ne $guard) -Because '解析必须包在 if 里'
    $condition = $guard.Clauses[0].Item1.Extent.Text
    Assert-True -Condition ($condition.Contains('$LoginPassportIssuer') -and $condition.Contains('Test-ZoneLoginDeployed')) -Because "只在部署 login 且给了 -LoginPassportIssuer 时解析(实际条件:$condition)"
    $applyOne = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Apply-OneGoSvc' }, $false)
    Assert-True -Condition ($null -ne $applyOne) -Because '要有 Apply-OneGoSvc'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($applyOne.Extent.Text, '"delete", "secret", "login-passport-admin"').Count) -Because 'Apply-OneGoSvc 删残留的 Secret 名必须是目录表的键 login-passport-admin(名字不一致就删不到)'
}

# ─────────────────────────────────────────────────────────────────
# login 实名与未成年人防沉迷(docs/design/real-name-anti-addiction.md §5.8):AntiAddiction 段渲染与国家系统 secretKey 注入
# ─────────────────────────────────────────────────────────────────
# 链路:-LoginNppaAppId / -LoginNppaBizId(要么都给要么都不给)+ 可选的 -LoginAntiAddictionExtraPlayDays 与三个地址 → login ConfigMap 顶层的
# AntiAddiction 段(Enabled: true、两个小游戏渠道、Nppa.SecretKeyEnv 只写变量名);环境变量 MMORPG_LOGIN_NPPA_SECRET_KEY(32 位十六进制)→
# zone namespace 的单键 Secret login-nppa(键 secret)→ login 容器的同名变量(secretKeyRef)+ 指纹注解。走工作负载密钥目录,断言复用文件开头的工具。
# Go 侧契约见 go/login/internal/config/anti_addiction.go(AntiAddictionConf / NppaConf / resolveAntiAddiction)。
# 另核 data-service 与 payment 两份清单都注入账号目录查实名的调用密钥(变量名取自 go/shared/accountdirectory/real_name.go)。
# 防误关闸(线上现状 vs 本次参数)的用例在 k8s_login_auth_provider_guard.tests.ps1。
# 纯函数按 AST 抽出来直接调;端到端另起 3 个 DryRun 子进程(都带 -SkipJavaSvc)。
$LoginAntiAddictionFunctionNames = @('Get-LoginAntiAddictionParamErrors', 'New-LoginAntiAddictionYaml', 'Resolve-LoginNppaSecretKey')
foreach ($loginAntiAddictionFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($LoginAntiAddictionFunctionNames -contains $loginAntiAddictionFnAst.Name) {
        Set-Item -Path "Function:script:$($loginAntiAddictionFnAst.Name)" -Value $loginAntiAddictionFnAst.Body.GetScriptBlock()
    }
}
foreach ($loginAntiAddictionFnName in $LoginAntiAddictionFunctionNames) {
    if (-not (Test-Path "Function:$loginAntiAddictionFnName")) { throw "k8s_deploy.ps1 缺少函数 $loginAntiAddictionFnName(实名与防沉迷的渲染 / 校验 / 密钥解析被删了?后续断言无意义)" }
}

$LoginNppaTestAppId = 'nppa-contract-app-0123456789abcd'
$LoginNppaTestBizId = '1101999999'
# 32 位十六进制,大小写混写(login 的 hex.DecodeString 两种都认);与其它测试密钥都不同,用来断言它不出现在任何输出里。
$LoginNppaTestSecretKey = '0f1e2d3c4b5a69788796a5b4c3d2e1F0'
$LoginNppaTestCheckUrl = 'https://nppa-mock.contract:18443/idcard/authentication/check'
$LoginNppaArgs = @('-LoginNppaAppId', $LoginNppaTestAppId, '-LoginNppaBizId', $LoginNppaTestBizId)
# dev:开防沉迷,带两个可玩日与接口测试用的 CheckUrl(另两个地址不给 = 官方地址)。
$loginAntiAddictionDevRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + $LoginNppaArgs + @(
        '-LoginAntiAddictionExtraPlayDays', '2026-10-01,2026-10-08', '-LoginNppaCheckUrl', $LoginNppaTestCheckUrl)) -Env @{ MMORPG_LOGIN_NPPA_SECRET_KEY = $LoginNppaTestSecretKey }
# 负向:给了 AppId / BizId 却没设 secretKey(dev 也没有回落值)。
$loginAntiAddictionNoKeyRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + $LoginNppaArgs) -Env @{ MMORPG_LOGIN_NPPA_SECRET_KEY = '' }
# 负向:只给 -LoginNppaAppId。secretKey 给齐,拒绝只能来自参数门禁。
$loginAntiAddictionHalfRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @('-LoginNppaAppId', $LoginNppaTestAppId)) -Env @{ MMORPG_LOGIN_NPPA_SECRET_KEY = $LoginNppaTestSecretKey }

Test-Case '纯函数 New-LoginAntiAddictionYaml:不给 AppId 返回空串;给了写 Enabled / 两个小游戏渠道 / Nppa 三项,SecretKeyEnv 是目录表 login-nppa 的变量名;可玩日与地址只在给了时写;不写 DailySubmitLimit' {
    Assert-Equal -Expected '' -Actual (New-LoginAntiAddictionYaml) -Because '不开防沉迷:login 模板不写 AntiAddiction(与接入前逐字相同)'

    $plainText = New-LoginAntiAddictionYaml -AppId $LoginNppaTestAppId -BizId $LoginNppaTestBizId
    $plain = ConvertFrom-YamlToFlatMap -Text $plainText
    Assert-Equal -Expected 'AntiAddiction,AntiAddiction.Enabled,AntiAddiction.PlatformManagedAuthTypes,AntiAddiction.Nppa,AntiAddiction.Nppa.AppId,AntiAddiction.Nppa.BizId,AntiAddiction.Nppa.SecretKeyEnv' `
        -Actual ((Get-FlatSubtreeKeys -Flat $plain -Path 'AntiAddiction') -join ',') -Because '只给 AppId / BizId:不写可玩日、地址与 DailySubmitLimit(login 的缺省是不加可玩日、官方地址、每日 5 次)'
    Assert-Equal -Expected 'true' -Actual $plain.Scalars['AntiAddiction.Enabled'] -Because '开着'
    Assert-Equal -Expected '[wechat_minigame, douyin_minigame]' -Actual $plain.Scalars['AntiAddiction.PlatformManagedAuthTypes'] -Because '两个小游戏渠道由平台实名并执行限制(login 没有缺省值,必须显式写)'
    Assert-True -Condition ($plain.Scalars['AntiAddiction.Nppa.AppId'] -ceq $LoginNppaTestAppId -and $plain.Scalars['AntiAddiction.Nppa.BizId'] -ceq $LoginNppaTestBizId) -Because 'AppId / BizId 原样写出'
    # 生成器里的 SecretKeyEnv 是字面量(它会被按 AST 单独抽出来跑,不读目录表):核对它与目录表的变量名逐字相同,否则 login 读的变量没人注入。
    $catalogAssign = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$script:WorkloadSecretCatalog' }, $true)
    $catalog = & ([scriptblock]::Create($catalogAssign.Right.Extent.Text))
    Assert-True -Condition ($catalog.Contains('login-nppa')) -Because '工作负载密钥目录里要有 login-nppa'
    Assert-Equal -Expected ([string]$catalog['login-nppa'].Env) -Actual $plain.Scalars['AntiAddiction.Nppa.SecretKeyEnv'] -Because 'AntiAddiction.Nppa.SecretKeyEnv 必须是目录表给 login-nppa 注入的那个变量'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($plainText, '(?m)^AntiAddiction:[ ]*$').Count) -Because '片段里顶层 AntiAddiction: 恰好一个'

    $full = ConvertFrom-YamlToFlatMap -Text (New-LoginAntiAddictionYaml -AppId $LoginNppaTestAppId -BizId $LoginNppaTestBizId -ExtraPlayDays ' 2026-10-01 ,2026-10-08' `
            -CheckUrl $LoginNppaTestCheckUrl -QueryUrl 'http://nppa-mock.contract:18080/idcard/authentication/query' -LoginoutUrl 'http://nppa-mock.contract:18080/behavior/collection/loginout')
    Assert-Equal -Expected '["2026-10-01", "2026-10-08"]' -Actual $full.Scalars['AntiAddiction.ExtraPlayDays'] -Because '可玩日去掉两边空白,写成双引号的流式序列'
    Assert-Equal -Expected $LoginNppaTestCheckUrl -Actual $full.Scalars['AntiAddiction.Nppa.CheckUrl'] -Because 'CheckUrl 原样写出'
    Assert-Equal -Expected 'http://nppa-mock.contract:18080/idcard/authentication/query' -Actual $full.Scalars['AntiAddiction.Nppa.QueryUrl'] -Because 'QueryUrl 原样写出(http 也收:官方查询地址就是 http)'
    Assert-Equal -Expected 'http://nppa-mock.contract:18080/behavior/collection/loginout' -Actual $full.Scalars['AntiAddiction.Nppa.LoginoutUrl'] -Because 'LoginoutUrl 原样写出'
    Assert-True -Condition (-not $full.Scalars.Contains('AntiAddiction.DailySubmitLimit')) -Because '每日提交上限不写 = login 缺省 5'
}

Test-Case '纯函数 Get-LoginAntiAddictionParamErrors:AppId / BizId 只给一个、非法字符、不存在或写法不对的可玩日、带用户信息 / 查询串 / ${ / 越界端口的地址、没给 AppId 却给了可玩日或地址都报错并点名参数,不回显值;合法组合放行;New-LoginAntiAddictionYaml 对同样输入 throw' {
    $ids = @{ AppId = $LoginNppaTestAppId; BizId = $LoginNppaTestBizId }
    $rejects = @(
        @{ Why = '只给 AppId'; Args = @{ AppId = $LoginNppaTestAppId }; Pattern = '-LoginNppaAppId and -LoginNppaBizId go together' }
        @{ Why = '只给 BizId'; Args = @{ BizId = $LoginNppaTestBizId }; Pattern = '-LoginNppaAppId and -LoginNppaBizId go together' }
        @{ Why = 'AppId 含双引号'; Args = @{ AppId = 'nppa"app'; BizId = $LoginNppaTestBizId }; Pattern = '-LoginNppaAppId only allows'; NoEcho = 'nppa"app' }
        @{ Why = 'BizId 结尾带换行($ 会放过,必须 \z)'; Args = @{ AppId = $LoginNppaTestAppId; BizId = "$LoginNppaTestBizId`n" }; Pattern = '-LoginNppaBizId only allows' }
        @{ Why = '可玩日不存在(2 月 30 日)'; Args = ($ids + @{ ExtraPlayDays = '2026-02-30' }); Pattern = '-LoginAntiAddictionExtraPlayDays must be' }
        @{ Why = '可玩日月日没补零'; Args = ($ids + @{ ExtraPlayDays = '2026-10-01,2026-1-5' }); Pattern = '-LoginAntiAddictionExtraPlayDays must be' }
        @{ Why = '可玩日多写了逗号(空项)'; Args = ($ids + @{ ExtraPlayDays = '2026-10-01,' }); Pattern = '-LoginAntiAddictionExtraPlayDays must be' }
        @{ Why = '可玩日用了斜杠'; Args = ($ids + @{ ExtraPlayDays = '2026/10/01' }); Pattern = '-LoginAntiAddictionExtraPlayDays must be' }
        @{ Why = '地址带用户信息'; Args = ($ids + @{ CheckUrl = 'https://ops:hunter2pw@nppa-mock.contract/check' }); Pattern = '-LoginNppaCheckUrl must be http\(s\)://host'; NoEcho = 'hunter2pw' }
        @{ Why = '地址带查询串'; Args = ($ids + @{ QueryUrl = 'http://nppa-mock.contract/query?debug=1' }); Pattern = '-LoginNppaQueryUrl must be http\(s\)://host' }
        @{ Why = '地址含 ${'; Args = ($ids + @{ LoginoutUrl = 'http://${NPPA_HOST}/loginout' }); Pattern = '-LoginNppaLoginoutUrl must be http\(s\)://host' }
        @{ Why = '地址 scheme 大写'; Args = ($ids + @{ CheckUrl = 'HTTPS://nppa-mock.contract/check' }); Pattern = '-LoginNppaCheckUrl must be http\(s\)://host' }
        @{ Why = '地址端口越界'; Args = ($ids + @{ QueryUrl = 'http://nppa-mock.contract:70000/query' }); Pattern = '-LoginNppaQueryUrl must be http\(s\)://host' }
        @{ Why = '地址结尾带换行'; Args = ($ids + @{ LoginoutUrl = "http://nppa-mock.contract/loginout`n" }); Pattern = '-LoginNppaLoginoutUrl must be http\(s\)://host' }
        @{ Why = '没给 AppId 却给了可玩日'; Args = @{ ExtraPlayDays = '2026-10-01' }; Pattern = '-LoginAntiAddictionExtraPlayDays was given without -LoginNppaAppId' }
        @{ Why = '没给 AppId 却给了地址'; Args = @{ LoginoutUrl = 'http://nppa-mock.contract/loginout' }; Pattern = '-LoginNppaLoginoutUrl was given without -LoginNppaAppId' }
    )
    foreach ($case in $rejects) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAntiAddictionParamErrors @fnArgs)
        Assert-True -Condition ($errors.Count -ge 1) -Because "$($case.Why):必须报错(fail-closed),不能放行"
        Assert-Match -Text ($errors -join "`n") -Pattern $case.Pattern -Because "$($case.Why):错误文本必须点名参数与原因"
        $message = ''
        try { New-LoginAntiAddictionYaml @fnArgs | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^Cannot render the AntiAddiction section of the login ConfigMap: ' -Because "$($case.Why):生成器用同一份规则纵深防御,必须 throw"
        if ($case.NoEcho) {
            Assert-NotMatch -Text (($errors -join "`n") + "`n" + $message) -Pattern ([regex]::Escape($case.NoEcho)) -Because "$($case.Why):报错只点参数名,不回显值"
        }
    }
    $passes = @(
        @{ Why = '全空(不开防沉迷)'; Args = @{} }
        @{ Why = '只给 AppId / BizId'; Args = $ids }
        @{ Why = '可玩日带空白、含闰日;官方的三个地址(查询与上报是 http)'; Args = ($ids + @{ ExtraPlayDays = '2028-02-29, 2026-10-01'
                    CheckUrl = 'https://api.wlc.nppa.gov.cn/idcard/authentication/check'; QueryUrl = 'http://api2.wlc.nppa.gov.cn/idcard/authentication/query'
                    LoginoutUrl = 'http://api2.wlc.nppa.gov.cn/behavior/collection/loginout' }) }
        @{ Why = '测试地址带端口'; Args = ($ids + @{ QueryUrl = 'http://127.0.0.1:18080/idcard/authentication/query' }) }
    )
    foreach ($case in $passes) {
        $fnArgs = $case.Args
        $errors = @(Get-LoginAntiAddictionParamErrors @fnArgs)
        Assert-Equal -Expected 0 -Actual $errors.Count -Because "$($case.Why):合法组合必须放行(实际报错:$($errors -join ' | '))"
    }
}

Test-Case '纯函数 Resolve-LoginNppaSecretKey:任何档位缺失即 throw(dev 也没有回落值)并点名参数与环境变量;prod 占位串、长度不是 32、不是十六进制、带结尾换行都拒绝且不回显值;合法值(大小写都认)原样返回' {
    $envName = 'MMORPG_LOGIN_NPPA_SECRET_KEY'
    $saved = [System.Environment]::GetEnvironmentVariable($envName)
    try {
        $cases = @(
            @{ Why = 'dev 未设置'; Profile = 'dev'; Value = ''; Pattern = '-LoginNppaAppId needs the environment variable MMORPG_LOGIN_NPPA_SECRET_KEY' }
            @{ Why = 'staging 未设置'; Profile = 'staging'; Value = ''; Pattern = 'ReleaseProfile=staging 要求从环境变量 MMORPG_LOGIN_NPPA_SECRET_KEY' }
            @{ Why = 'prod 占位串'; Profile = 'prod'; Value = 'change-me-in-production'; Pattern = 'MMORPG_LOGIN_NPPA_SECRET_KEY.*仍是占位串' }
            @{ Why = 'prod 只有 31 位'; Profile = 'prod'; Value = $LoginNppaTestSecretKey.Substring(1); Pattern = 'MMORPG_LOGIN_NPPA_SECRET_KEY.*长度 31 < 要求的 32'; NoEcho = $true }
            @{ Why = 'dev 只有 31 位'; Profile = 'dev'; Value = $LoginNppaTestSecretKey.Substring(1); Pattern = 'MMORPG_LOGIN_NPPA_SECRET_KEY must be the 32-hex-character NPPA secretKey'; NoEcho = $true }
            @{ Why = 'prod 33 位'; Profile = 'prod'; Value = "${LoginNppaTestSecretKey}0"; Pattern = 'MMORPG_LOGIN_NPPA_SECRET_KEY must be the 32-hex-character NPPA secretKey'; NoEcho = $true }
            @{ Why = 'dev 不是十六进制'; Profile = 'dev'; Value = ('g' * 32); Pattern = 'MMORPG_LOGIN_NPPA_SECRET_KEY must be the 32-hex-character NPPA secretKey'; NoEcho = $true }
            @{ Why = 'staging 结尾带换行(常见于从文件带进来)'; Profile = 'staging'; Value = "$LoginNppaTestSecretKey`n"; Pattern = 'MMORPG_LOGIN_NPPA_SECRET_KEY must be the 32-hex-character NPPA secretKey'; NoEcho = $true }
        )
        foreach ($case in $cases) {
            [System.Environment]::SetEnvironmentVariable($envName, $case.Value)
            $message = ''
            try { Resolve-LoginNppaSecretKey -ReleaseProfile $case.Profile | Out-Null } catch { $message = $_.Exception.Message }
            Assert-Match -Text $message -Pattern $case.Pattern -Because "$($case.Why):必须在写操作之前 throw 并点名环境变量"
            if ($case.NoEcho) {
                Assert-NotMatch -Text $message -Pattern ([regex]::Escape($case.Value.Trim())) -Because "$($case.Why):报错不回显值"
            }
        }
        foreach ($profileName in @('dev', 'staging', 'prod')) {
            foreach ($key in @($LoginNppaTestSecretKey, $LoginNppaTestSecretKey.ToLowerInvariant(), $LoginNppaTestSecretKey.ToUpperInvariant())) {
                [System.Environment]::SetEnvironmentVariable($envName, $key)
                Assert-True -Condition ((Resolve-LoginNppaSecretKey -ReleaseProfile $profileName) -ceq $key) -Because "$profileName 档合法的 secretKey 必须原样返回(不 trim、不改大小写)"
            }
        }
    }
    finally {
        [System.Environment]::SetEnvironmentVariable($envName, $saved)
    }
}

Test-Case 'login 实名与防沉迷不配(基线):ConfigMap 没有 AntiAddiction 段,login 不注入 secretKey、不带它的指纹、不建 Secret login-nppa,残留的照删;摘要行写明没开' {
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-login-config')
    $keys = @(Get-FlatSubtreeKeys -Flat $loginFlat -Path 'data.login.yaml.AntiAddiction')
    Assert-Equal -Expected 0 -Actual $keys.Count -Because "不给 -LoginNppaAppId = 不写 AntiAddiction,产物与接入前逐字相同(实际出现:$($keys -join ', '))"
    $doc = Select-WorkloadSecretDoc -Output $devOut -Name 'login' -Label 'dev 基线 login'
    Assert-NoWorkloadSecret -Doc $doc -SecretName 'login-nppa' -Label 'dev 基线 login'
    Assert-NotMatch -Text $doc -Pattern 'MMORPG_LOGIN_NPPA_EXPECTED_' -Because '不开防沉迷就不注入期望值:login 不比,本机与没开的部署照旧'
    Assert-NotMatch -Text $devOut -Pattern '# Secret login-nppa ' -Because '没给 -LoginNppaAppId 就不建 Secret'
    Assert-Match -Text $devOut -Pattern '(?m)^\[dry-run\] kubectl delete secret login-nppa -n \S+ --ignore-not-found\s*$' -Because '不粘滞:上次开过、这次没给,要删掉残留的 secretKey Secret'
    Assert-Match -Text $devOut -Pattern 'login_anti_addiction=False' -Because '写路径入口的摘要行要写明没开'
    Assert-NotMatch -Text $devOut -Pattern 'Login anti-addiction: on' -Because '没开时不打「要把 AntiAddiction 段抄进运行配置」的提示'
}

Test-Case '端到端 dev 档开实名与防沉迷:ConfigMap 写 AntiAddiction 段(可玩日、给了的地址),secretKey 不进输出,经单键 Secret login-nppa 注入并带指纹,Secret 先于引用、开着时不删;主容器明文注入期望的 AppId / BizId;摘要行与提示行写明开了' {
    $run = $loginAntiAddictionDevRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档开防沉迷并给了 secretKey 必须成功。输出: $($run.Output)"
    $out = $run.Output
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'go-svc-login-config')
    $expected = [ordered]@{
        'data.login.yaml.AntiAddiction.Enabled'                  = 'true'
        'data.login.yaml.AntiAddiction.PlatformManagedAuthTypes' = '[wechat_minigame, douyin_minigame]'
        'data.login.yaml.AntiAddiction.ExtraPlayDays'            = '["2026-10-01", "2026-10-08"]'
        'data.login.yaml.AntiAddiction.Nppa.AppId'               = $LoginNppaTestAppId
        'data.login.yaml.AntiAddiction.Nppa.BizId'               = $LoginNppaTestBizId
        'data.login.yaml.AntiAddiction.Nppa.SecretKeyEnv'        = $WorkloadSecretSpecs['login-nppa'].Env
        'data.login.yaml.AntiAddiction.Nppa.CheckUrl'            = $LoginNppaTestCheckUrl
    }
    foreach ($key in $expected.Keys) {
        $actual = Get-FlatValue -Flat $flat -KeyPath $key
        Assert-True -Condition ($actual -ceq $expected[$key]) -Because "$key 期望 '$($expected[$key])',实际 '$actual'"
    }
    $leafKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.login.yaml.AntiAddiction' | Where-Object { $flat.Scalars[$_] -ne '' })
    Assert-Equal -Expected ($expected.Keys -join ',') -Actual ($leafKeys -join ',') -Because 'AntiAddiction 下只有这些值:secretKey 不进 ConfigMap,只写变量名;没给的两个地址不写'
    Assert-True -Condition (-not $out.Contains($LoginNppaTestSecretKey)) -Because 'secretKey 只经 Secret 进容器:ConfigMap、Secret 意图行、指纹注解、日志里都不得有原文'

    $doc = Select-WorkloadSecretDoc -Output $out -Name 'login' -Label 'dev 防沉迷 login'
    Assert-WorkloadSecretEnvRef -Doc $doc -SecretName 'login-nppa' -Label 'dev 防沉迷 login'
    Assert-WorkloadSecretHash -Doc $doc -SecretName 'login-nppa' -Value $LoginNppaTestSecretKey -Label 'dev 防沉迷 login'
    $docText = $doc -replace "`r`n", "`n"
    foreach ($expected in @(@('MMORPG_LOGIN_NPPA_EXPECTED_APP_ID', $LoginNppaTestAppId), @('MMORPG_LOGIN_NPPA_EXPECTED_BIZ_ID', $LoginNppaTestBizId))) {
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($docText, '(?m)^[ ]+- name: ' + $expected[0] + '[ ]*\n[ ]+value: "' + [regex]::Escape($expected[1]) + '"[ ]*$').Count) `
            -Because "login 主容器明文注入一份 $($expected[0]):运行配置漏抄或抄错 AntiAddiction 时 login 拒启,而不是带着关掉的防沉迷起来"
    }
    $pattern = '(?m)^\[dry-run\] kubectl apply -n \S+ -f -   # Secret login-nppa \(key secret; value hidden\)'
    $line = [regex]::Match($out, $pattern)
    $firstRef = $out.IndexOf("- name: $($WorkloadSecretSpecs['login-nppa'].Env)")
    Assert-True -Condition ($line.Success -and $firstRef -gt $line.Index) -Because 'Secret login-nppa 必须先于引用它的 login 落地(secretKeyRef 不是 optional)'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($out, $pattern).Count) -Because '同一次运行里 Secret login-nppa 只写一次'
    Assert-NotMatch -Text $out -Pattern 'kubectl delete secret login-nppa ' -Because '开着时不删自己要用的 Secret'
    Assert-Match -Text $out -Pattern 'login_apple_revoke=False login_anti_addiction=True' -Because '写路径入口的摘要行要写明防沉迷开了(只展示是否启用,不展示密钥)'
    Assert-Match -Text $out -Pattern 'Login anti-addiction: on \([^\r\n]*copy the AntiAddiction section of go-svc-login-config into it' -Because 'login 读 runtimeConfigSecret:开着时提醒运维把这一段抄进去,否则防沉迷是关的'
    Assert-Match -Text $out -Pattern '\[dry-run\] Skipping login anti-addiction \(AntiAddiction\) cluster-state preflight' -Because 'DryRun 要写明跳过了防误关闸'
}

Test-Case '端到端负向:dev 档给了 -LoginNppaAppId / -LoginNppaBizId 却没设 MMORPG_LOGIN_NPPA_SECRET_KEY,在任何 kubectl 写操作之前拒绝(没有回落值)' {
    $run = $loginAntiAddictionNoKeyRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "缺 secretKey 必须阻断:login 对缺失的 SecretKeyEnv 拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern '-LoginNppaAppId needs the environment variable MMORPG_LOGIN_NPPA_SECRET_KEY' -Because '错误必须点名参数与缺哪个环境变量'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
}

Test-Case '端到端负向:只给 -LoginNppaAppId,在密钥解析与任何 kubectl 写操作之前拒绝,报的是参数原因' {
    $run = $loginAntiAddictionHalfRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "只给 AppId 必须拒绝:login 对只写一项的配置拒启。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern 'login anti-addiction parameter check failed' -Because '拒绝来自写路径入口的参数门禁'
    Assert-Match -Text $run.Output -Pattern '-LoginNppaAppId and -LoginNppaBizId go together' -Because '错误必须点名两个参数与原因'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '参数门禁先于任何写操作'
    Assert-NotMatch -Text $run.Output -Pattern 'Client entry: mode=' -Because '参数门禁排在入口摘要行之前,拒绝后不再往下走'
}

Test-Case '实名与防沉迷源码形状:secretKey 只在 Initialize-InjectedSecrets 解析、只在部署 login 且给了 -LoginNppaAppId 时;删残留用的 Secret 名就是工作负载密钥目录的键;期望值的变量名与 login 读的 Go 常量逐字相同' {
    $initFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Initialize-InjectedSecrets' }, $false)
    Assert-True -Condition ($null -ne $initFn) -Because '要有 Initialize-InjectedSecrets'
    $resolveCalls = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Resolve-LoginNppaSecretKey' }, $true))
    Assert-Equal -Expected 1 -Actual $resolveCalls.Count -Because 'secretKey 只在一处解析'
    Assert-True -Condition ($resolveCalls[0].Extent.StartOffset -gt $initFn.Extent.StartOffset -and $resolveCalls[0].Extent.EndOffset -lt $initFn.Extent.EndOffset) -Because '解析在 Initialize-InjectedSecrets 里(写路径入口懒解析,*-down / *-status 不被它挡住)'
    $guard = $resolveCalls[0].Parent
    while ($null -ne $guard -and $guard -isnot [System.Management.Automation.Language.IfStatementAst]) { $guard = $guard.Parent }
    Assert-True -Condition ($null -ne $guard) -Because '解析必须包在 if 里'
    $condition = $guard.Clauses[0].Item1.Extent.Text
    Assert-True -Condition ($condition.Contains('$LoginNppaAppId') -and $condition.Contains('Test-ZoneLoginDeployed')) -Because "只在部署 login 且给了 -LoginNppaAppId 时解析(实际条件:$condition)"
    $applyOne = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Apply-OneGoSvc' }, $false)
    Assert-True -Condition ($null -ne $applyOne) -Because '要有 Apply-OneGoSvc'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($applyOne.Extent.Text, '"delete", "secret", "login-nppa"').Count) -Because 'Apply-OneGoSvc 删残留的 Secret 名必须是目录表的键 login-nppa(名字不一致就删不到)'
    # 期望值的变量名两边各写一份字面量:login 读的(Go 常量)与 Apply-OneGoSvc 注入的必须逐字相同,否则 login 一直不比。
    $goText = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/login/internal/config/anti_addiction.go'))
    foreach ($pair in @(@('ExpectedNppaAppIdEnv', 'MMORPG_LOGIN_NPPA_EXPECTED_APP_ID'), @('ExpectedNppaBizIdEnv', 'MMORPG_LOGIN_NPPA_EXPECTED_BIZ_ID'))) {
        Assert-Match -Text $goText -Pattern ('(?m)^\s*' + $pair[0] + '\s*=\s*"' + $pair[1] + '"') -Because "login 读的变量 $($pair[0]) 必须是部署注入的 $($pair[1])"
        Assert-True -Condition ($applyOne.Extent.Text.Contains($pair[1] + ' = ')) -Because "Apply-OneGoSvc 要注入 $($pair[1])"
    }
}

Test-Case '账号目录查实名的调用密钥:data-service 与 payment 两份清单都从 domain-service-secrets 的 account-directory-payment 注入(不是 optional),变量名与 Go 的 accountdirectory.PaymentSecretEnv 一致' {
    $goText = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/shared/accountdirectory/real_name.go'))
    $goEnv = [regex]::Match($goText, '(?m)^\s*PaymentSecretEnv\s*=\s*"(?<v>[A-Z0-9_]+)"')
    Assert-True -Condition $goEnv.Success -Because 'go/shared/accountdirectory/real_name.go 里要有 PaymentSecretEnv 常量'
    foreach ($file in @('data-service.yaml', 'payment.yaml')) {
        $text = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) "deploy/k8s/manifests/go-svc/$file")) -replace "`r`n", "`n"
        $pattern = '(?m)^[ ]+- name: ' + [regex]::Escape($goEnv.Groups['v'].Value) + '\n[ ]+valueFrom:\n[ ]+secretKeyRef: \{name: domain-service-secrets, key: account-directory-payment, optional: false\}$'
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($text, $pattern).Count) -Because "${file}:与 trade 那把同一写法、只注入一次;缺键时 Pod 起不来,而不是带着空密钥把查实名停掉"
    }
}
# ─────────────────────────────────────────────────────────────────
# 路由服预算链(docs/design/client-request-ordering.md §5.2 不变式 I1)
# ─────────────────────────────────────────────────────────────────
# 路由目标 Go 服务的 zrpc Timeout + 1000 ≤ 路由服 ForwardTimeoutMs。判定只有一份:k8s_deploy.ps1 的
# Get-RouterForwardBudgetViolations(纯函数)+ Assert-RouterForwardBudget(读文件、写路径入口调用)。
# 照上面 deadline 预算的做法按 AST 抽出来直接调用,不另抄一份判定,也不执行脚本入口。
$routerBudgetFunctionNames = @('Get-RouterForwardBudgetViolations', 'Assert-RouterForwardBudget')
foreach ($routerBudgetFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($routerBudgetFunctionNames -contains $routerBudgetFnAst.Name) {
        Set-Item -Path "Function:script:$($routerBudgetFnAst.Name)" -Value $routerBudgetFnAst.Body.GetScriptBlock()
    }
}
foreach ($routerBudgetFnName in $routerBudgetFunctionNames) {
    if (-not (Test-Path "Function:$routerBudgetFnName")) { throw "k8s_deploy.ps1 缺少函数 $routerBudgetFnName(路由服预算守卫被删了?后续断言无意义)" }
}

Test-Case "路由服预算链:仓库配置满足 目标 Go 服务 zrpc Timeout + 1000 ≤ 路由服 ForwardTimeoutMs(部署门禁对当前配置放行)" {
    # 不满足时 Assert 抛出的文本就是失败原因,逐项点名是哪个目标、差多少。
    $RepoRoot = Get-RepoRoot
    Assert-RouterForwardBudget | Out-Null
}

Test-Case "zone-up 写路径入口先过路由服预算门禁,之后才有任何 kubectl 写操作" {
    $okAt = $devOut.IndexOf('Router forward budget OK')
    $firstKubectlAt = $devOut.IndexOf('[dry-run] kubectl')
    Assert-True -Condition ($okAt -ge 0) -Because 'zone-up DryRun 必须经过 Assert-RouterForwardBudget(写路径入口门禁),否则守卫等于没挂'
    Assert-True -Condition ($firstKubectlAt -lt 0 -or $okAt -lt $firstKubectlAt) -Because '预算核对必须先于任何 kubectl 写操作,不留半截部署'
}

Test-Case "自检:路由服预算判定对 修复前 login 的 10000 / 差 1ms / Timeout 0 / 非数字 / MethodTimeouts / ForwardTimeoutMs 缺席或 0 报违例,对等号边界与未写 Timeout 通过(守卫不得静默放行)" {
    $check = {
        param([string]$ForwardRaw, [string]$ServiceText)
        $targets = [ordered]@{
            LoginNodeService = @{ Source = 'fixture/login.yaml'; Scalars = (ConvertFrom-YamlToFlatMap -Text $ServiceText).Scalars }
        }
        return @(Get-RouterForwardBudgetViolations -ForwardTimeoutMsRaw $ForwardRaw -Targets $targets)
    }

    $passes = @(
        @{ Why = 'ForwardTimeoutMs 5000 + Timeout 4000(等号边界)'; Forward = '5000'; Service = "Timeout: 4000" }
        @{ Why = 'ForwardTimeoutMs 5000 + 未写 Timeout(go-zero 默认 2000)'; Forward = '5000'; Service = "Name: login.rpc" }
    )
    foreach ($c in $passes) {
        $got = @(& $check $c.Forward $c.Service)
        Assert-True -Condition ($got.Count -eq 0) -Because ("{0} 应通过,实际报:{1}" -f $c.Why, ($got -join ';'))
    }

    $targetViolations = @(
        @{ Why = '修复前的 login 值 10000(路由服 5000 先回超时,handler 继续提交)'; Forward = '5000'; Service = "Timeout: 10000" }
        @{ Why = '修复前的 match 值 5000(与 ForwardTimeoutMs 相等,没有余量)'; Forward = '5000'; Service = "Timeout: 5000" }
        @{ Why = '差 1ms(余量是 1000)'; Forward = '5000'; Service = "Timeout: 4001" }
        @{ Why = '服务端 Timeout 0(go-zero 不装超时拦截器)'; Forward = '5000'; Service = "Timeout: 0" }
        @{ Why = '服务端 Timeout 非数字'; Forward = '5000'; Service = "Timeout: 4s" }
        @{ Why = '出现 MethodTimeouts(不逐方法核对,宁拒不放)'; Forward = '5000'; Service = "Timeout: 3000`nMethodTimeouts:`n  - FullMethod: /loginpb.ClientPlayerLogin/CreatePlayer`n    Timeout: 9s" }
    )
    foreach ($c in $targetViolations) {
        $got = @(& $check $c.Forward $c.Service)
        Assert-True -Condition ($got.Count -gt 0) -Because "$($c.Why) 必须报违例"
        Assert-Match -Text $got[0] -Pattern '^LoginNodeService:' -Because "$($c.Why) 的违例必须点名是哪个目标"
    }

    $forwardViolations = @(
        @{ Why = 'ForwardTimeoutMs 缺席'; Forward = '' }
        @{ Why = 'ForwardTimeoutMs 0'; Forward = '0' }
        @{ Why = 'ForwardTimeoutMs 非数字'; Forward = '5s' }
    )
    foreach ($c in $forwardViolations) {
        $got = @(& $check $c.Forward "Timeout: 1000")
        Assert-True -Condition ($got.Count -gt 0) -Because "$($c.Why) 必须报违例"
        Assert-Match -Text $got[0] -Pattern 'ForwardTimeoutMs' -Because "$($c.Why) 的违例必须点名 ForwardTimeoutMs"
    }
}

$friendSqlAst = $deadlineDeployAst.Find({ param($a)
    $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Get-FriendSqlSettings'
}, $false)
if ($null -eq $friendSqlAst) { throw '好友权威 SQL 配置门禁缺失' }
Set-Item -Path Function:script:Get-FriendSqlSettings -Value $friendSqlAst.Body.GetScriptBlock()

Test-Case '全服好友开发可用 MySQL，显式 TiDB 入口始终启用后端验证' {
    $local = Get-FriendSqlSettings -Profile 'dev' -TiDBHost '' -DevelopmentHost 'mysql.test:3306'
    Assert-Equal -Expected 'mysql.test:3306' -Actual $local.Host -Because '开发默认沿用独立测试 MySQL'
    Assert-Equal -Expected 'mysql' -Actual $local.Backend -Because '开发不得误称已使用 TiDB'
    foreach ($profile in @('dev', 'staging', 'prod')) {
        $settings = Get-FriendSqlSettings -Profile $profile -TiDBHost 'tidb.global.test:4000' -DevelopmentHost 'mysql.test:3306'
        Assert-Equal -Expected 'tidb.global.test:4000' -Actual $settings.Host -Because '所有副本的显式权威入口必须原样保留'
        Assert-Equal -Expected 'tidb' -Actual $settings.Backend -Because '显式入口缺省 tidb 档,服务启动核对真实引擎'
        Assert-Equal -Expected 'mysql' -Actual (Get-FriendSqlSettings -Profile $profile -TiDBHost 'mysql.global.test:3306' -DevelopmentHost 'mysql.test:3306' -Backend 'mysql').Backend -Because '省钱档走同一个入口,只换档位(方案 §9)'
    }
}

Test-Case '全服好友生产缺 TiDB 入口或入口非法时拒绝生成' {
    foreach ($profile in @('staging', 'prod')) {
        $rejected = $false
        try { $null = Get-FriendSqlSettings -Profile $profile -TiDBHost '' -DevelopmentHost 'mysql.test:3306' }
        catch { $rejected = $_.Exception.Message -match 'FriendTiDBHost' }
        Assert-True -Condition $rejected -Because '生产不得悄悄落回 MySQL'
    }
    foreach ($hostValue in @('tidb', 'tidb:0', 'tidb:65536', 'user:pass@tidb:4000', 'tidb:4000/db', "tidb:4000`nMode: dev")) {
        $rejected = $false
        try { $null = Get-FriendSqlSettings -Profile 'prod' -TiDBHost $hostValue -DevelopmentHost 'mysql.test:3306' }
        catch { $rejected = $_.Exception.Message -match 'FriendTiDBHost' }
        Assert-True -Condition $rejected -Because '不能把非法地址、凭据或额外配置写入 ConfigMap'
    }
}

# ─────────────────────────────────────────────────────────────────
# Kafka 盘预算(deploy/k8s/README.md「Kafka 磁盘预算」)
# ─────────────────────────────────────────────────────────────────
# 每个 broker 的 PVC 只算审计 topic 与命令 topic,外加其余 topic 的预留,与 zone 数无关(k8s_deploy.ps1 的 Get-KafkaDiskPlan):
# 新集群按公式建盘,已有集群沿用线上 PVC、盘小于公式值只告警,连每分区一个 segment 加预留都放不下才 throw;
# 显式 -KafkaStorageGi 与线上不同即拒绝(volumeClaimTemplates 不可变)。只有本次会 apply kafka.yaml 才算。
# 纯函数与胶水函数按 AST 抽出来直接调用(与上文 Kafka 拓扑同一做法);读集群的唯一出口是 & kubectl,由本节的同名假函数顶替
# (函数先于外部命令解析),只在测 Get-LiveKafkaStorageGi / Get-LiveKafkaPvcMinGi / Resolve-KafkaDiskPlan 的非 DryRun 路径时用到;
# 假函数按「get pvc」与其余(StatefulSet)分两路回应。
# 缺省值表(其它预留 4 / 2 / 1 GiB)以审计 6 + 3 个分区、命令 topic 2 × 256 个分区为前提,下面第一条用例先核对这个前提。
$S5bFunctionNames = @(
    'Get-KafkaDiskBudgetConstants', 'Get-KafkaDiskPlan', 'Get-KafkaStorageChangeVerdict',
    'Get-LiveKafkaStorageGi', 'Get-LiveKafkaPvcMinGi', 'Resolve-KafkaDiskPlan', 'Write-KafkaDiskLedger', 'Assert-KafkaStorageChangeIsSafe',
    # Resolve-KafkaDiskPlan 的依赖(与 k8s_deploy.ps1 里同一份函数体)。
    'Build-KubectlBaseArgs', 'Get-KafkaTopologyFor', 'Get-KafkaTopology', 'Get-AuthoritativeScalar'
)
foreach ($s5bFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($S5bFunctionNames -contains $s5bFnAst.Name) {
        Set-Item -Path "Function:script:$($s5bFnAst.Name)" -Value $s5bFnAst.Body.GetScriptBlock()
    }
}
foreach ($s5bFnName in $S5bFunctionNames) {
    if (-not (Test-Path "Function:$s5bFnName")) { throw "k8s_deploy.ps1 缺少函数 ${s5bFnName}(Kafka 盘预算被删了?后续断言无意义)" }
}

$S5bAuditPartitions = [int](Get-EtcValue -RelativePath 'go/data_service/etc/data_service.yaml' -KeyPath 'Kafka.TransactionLogPartitions') +
    [int](Get-EtcValue -RelativePath 'go/data_service/etc/data_service.yaml' -KeyPath 'Kafka.SnapshotPartitions')
$S5bCommandPartitions = 2 * [int](Get-EtcValue -RelativePath 'bin/etc/base_deploy_config.yaml' -KeyPath 'Kafka.CommandTopicPartitions')
# 三个档位的缺省输入(与 Apply-KafkaProfileDefaults 同值;改档位缺省值时这张表、README 与本节的期望值一起改)。
$S5bProfiles = @{
    'prod'      = @{ SegmentBytes = 33554432; BrokerRetentionBytes = 536870912; ReserveGi = 4 }
    'prod-like' = @{ SegmentBytes = 33554432; BrokerRetentionBytes = 536870912; ReserveGi = 2 }
    'dev'       = @{ SegmentBytes = 16777216; BrokerRetentionBytes = 134217728; ReserveGi = 1 }
}

# 按档位缺省值调 Get-KafkaDiskPlan;-Overrides 覆盖任意一个参数(例如 LiveStorageGi / ExplicitStorageGi)。
function New-S5bDiskPlan {
    param(
        # 不叫 -Profile:$PROFILE 是自动变量。
        [ValidateSet('prod', 'prod-like', 'dev')][string]$Tier = 'prod',
        [hashtable]$Overrides = @{}
    )
    $d = $S5bProfiles[$Tier]
    $p = @{
        Brokers = 3; ReplicationFactor = 3; SegmentBytes = $d.SegmentBytes; BrokerRetentionBytes = $d.BrokerRetentionBytes
        AuditPartitions = $S5bAuditPartitions; CommandPartitions = $S5bCommandPartitions; OtherTopicsReserveGi = $d.ReserveGi
        LiveStorageGi = $null; LivePvcGi = $null; ExplicitStorageGi = 0
    }
    foreach ($k in $Overrides.Keys) { $p[$k] = $Overrides[$k] }
    return Get-KafkaDiskPlan @p
}

# DryRun 输出里的账本行(Write-Host 折行时 token 里没有空格,仍能断言)。
function Get-S5bLedgerText {
    param([Parameter(Mandatory = $true)][string]$Output)
    $m = [regex]::Match($Output, '(?s)Kafka disk ledger: brokers=.*?live_pvc_min_gib=\S+')
    if (-not $m.Success) { throw "DryRun 输出里没有「Kafka disk ledger: brokers=…」一行(写路径入口没打盘预算?)" }
    return $m.Value
}

# 读集群出口的假 kubectl:「get pvc」回应 $script:S5bKubectlPvcReply,其余(StatefulSet 模板)回应 $script:S5bKubectlReply;记下每次调用的参数。
$script:S5bKubectlReply = @{ ExitCode = 0; Stdout = '' }
$script:S5bKubectlPvcReply = @{ ExitCode = 0; Stdout = '' }
$script:S5bKubectlCalls = [System.Collections.Generic.List[string]]::new()
function kubectl {
    $joined = ($args -join ' ')
    $script:S5bKubectlCalls.Add($joined)
    $reply = $script:S5bKubectlReply
    if ($joined -match '(^| )get pvc( |$)') { $reply = $script:S5bKubectlPvcReply }
    $global:LASTEXITCODE = [int]$reply.ExitCode
    return [string]$reply.Stdout
}

# 被抽函数读的脚本级变量一次给全(取值 = prod 档缺省、dev 发布档单 broker、DryRun)。
# 两路假 kubectl 缺省都是「成功、无输出」:没有 StatefulSet、没有 PVC。
function Reset-S5bFixture {
    param(
        [hashtable]$Reply = @{ ExitCode = 0; Stdout = '' },
        [hashtable]$PvcReply = @{ ExitCode = 0; Stdout = '' }
    )
    $script:S5bKubectlReply = $Reply
    $script:S5bKubectlPvcReply = $PvcReply
    $script:S5bKubectlCalls.Clear()
    $script:RepoRoot = Get-RepoRoot
    $script:KafkaBrokers = 0
    $script:ReleaseProfile = 'dev'
    $script:OpsProfile = 'custom'
    $script:InfraNamespace = 'contract-infra'
    $script:KubeContext = ''
    $script:KubeConfig = ''
    $script:DryRun = $true
    $script:KafkaSegmentBytes = [long]33554432
    $script:KafkaRetentionBytes = [long]536870912
    $script:KafkaOtherTopicsReserveGi = 4
    $script:KafkaStorageGi = 0
    $script:KafkaDiskPlan = $null
}

Test-Case 'Kafka 盘预算夹具前提:审计 6 + 3 个分区、命令 topic 2 × 256 个分区(缺省值表按这组数算;变了就重算 README 与本节期望值)' {
    Assert-Equal -Expected 9 -Actual $S5bAuditPartitions -Because 'data_service.yaml 的 TransactionLogPartitions + SnapshotPartitions'
    Assert-Equal -Expected 512 -Actual $S5bCommandPartitions -Because 'bin/etc/base_deploy_config.yaml 的 Kafka.CommandTopicPartitions × 2(gate-cmd 与 scene-cmd)'
}

Test-Case 'Kafka 盘预算(Get-KafkaDiskPlan):新集群按公式建盘 —— prod 3 broker / RF3 与 1 broker / RF1 都是 40Gi,prod-like 30Gi,dev 取下限 20Gi;不告警' {
    foreach ($case in @(
        @{ Label = 'prod 3 broker RF3'; Profile = 'prod'; Overrides = @{}; Gi = 40 }
        @{ Label = 'prod 1 broker RF1'; Profile = 'prod'; Overrides = @{ Brokers = 1; ReplicationFactor = 1 }; Gi = 40 }
        @{ Label = 'prod-like'; Profile = 'prod-like'; Overrides = @{}; Gi = 30 }
        @{ Label = 'dev'; Profile = 'dev'; Overrides = @{ Brokers = 1; ReplicationFactor = 1 }; Gi = 20 }
    )) {
        $plan = New-S5bDiskPlan -Tier $case.Profile -Overrides $case.Overrides
        Assert-Equal -Expected $case.Gi -Actual $plan.RequiredGi -Because "$($case.Label):1.3 × (审计 × (broker 缺省 retention.bytes + segment) + 命令 × segment + 预留),取到 10Gi、下限 20Gi"
        Assert-Equal -Expected 'computed' -Actual $plan.Source -Because "$($case.Label):线上没有、也没显式给"
        Assert-Equal -Expected $case.Gi -Actual $plan.EffectiveGi -Because "$($case.Label):新集群直接按公式建盘"
        Assert-True -Condition (-not $plan.BelowRequired) -Because "$($case.Label):按公式建的盘不告警"
    }
    # 公式逐项可复现:prod = 1.3 × (9 × (512 + 32)MiB + 512 × 32MiB + 4GiB) ≈ 32.2GiB,向上取到 40。命令分区多一倍就要多 16GiB × 1.3 ≈ 20.8GiB。
    $moreCommands = New-S5bDiskPlan -Tier 'prod' -Overrides @{ CommandPartitions = 2 * $S5bCommandPartitions }
    Assert-Equal -Expected 60 -Actual $moreCommands.RequiredGi -Because '命令分区数翻倍:1.3 × (4.78 + 32 + 4) ≈ 53GiB,取到 60'
    $moreAudit = New-S5bDiskPlan -Tier 'prod' -Overrides @{ AuditPartitions = 18 }
    Assert-Equal -Expected 40 -Actual $moreAudit.RequiredGi -Because '审计分区数翻倍:1.3 × (9.56 + 16 + 4) ≈ 38.4GiB,仍取到 40'
    $moreReserve = New-S5bDiskPlan -Tier 'prod' -Overrides @{ OtherTopicsReserveGi = 10 }
    Assert-Equal -Expected 50 -Actual $moreReserve.RequiredGi -Because '预留 10GiB:1.3 × (4.78 + 16 + 10) ≈ 40.02GiB,取到 50'
}

Test-Case 'Kafka 盘预算:已有集群沿用线上 PVC,盘小于公式值只标 BelowRequired;显式的盘同样只告警' {
    $plan = New-S5bDiskPlan -Tier 'prod' -Overrides @{ LiveStorageGi = 35 }
    Assert-Equal -Expected 'live/35/35' -Actual ('{0}/{1}/{2}' -f $plan.Source, $plan.EffectiveGi, $plan.StorageTemplateGi) -Because '自动模式沿用线上大小(volumeClaimTemplates 不可变,渲染值 = 线上值才不会 apply 冲突)'
    Assert-Equal -Expected 40 -Actual $plan.RequiredGi -Because '需求照算,告警里给出要扩到多大'
    Assert-True -Condition $plan.BelowRequired -Because '线上 35Gi 小于公式值 40Gi'

    $big = New-S5bDiskPlan -Tier 'prod' -Overrides @{ LiveStorageGi = 80 }
    Assert-Equal -Expected 'live/80/80' -Actual ('{0}/{1}/{2}' -f $big.Source, $big.EffectiveGi, $big.StorageTemplateGi) -Because '线上盘比公式值大:沿用,PVC 不能缩'
    Assert-True -Condition (-not $big.BelowRequired) -Because '盘够用不告警'

    $explicitDisk = New-S5bDiskPlan -Tier 'prod' -Overrides @{ ExplicitStorageGi = 30 }
    Assert-Equal -Expected 'explicit/30' -Actual ('{0}/{1}' -f $explicitDisk.Source, $explicitDisk.EffectiveGi) -Because '显式 -KafkaStorageGi 优先于公式(线上没有时)'
    Assert-True -Condition $explicitDisk.BelowRequired -Because '显式的盘小于公式值同样告警'
}

Test-Case 'Kafka 盘预算:每个 broker 按「每个分区各一份副本」取上界,5 broker / RF3 与 3 broker 相同;线上模板与最小实际 PVC 取小,StatefulSet 不在时按 PVC(live-pvc)' {
    # 3 → N 扩容是放行的,kafka-reassign-partitions 之前老的 3 个 broker 仍持有全部分区:不能按 RF ÷ broker 数均摊。
    $three = New-S5bDiskPlan -Tier 'prod'
    $five = New-S5bDiskPlan -Tier 'prod' -Overrides @{ Brokers = 5; ReplicationFactor = 3 }
    Assert-Equal -Expected $three.RequiredGi -Actual $five.RequiredGi -Because 'RequiredGi 不随 broker 数变小'
    Assert-Equal -Expected '5/3' -Actual ('{0}/{1}' -f $five.Brokers, $five.ReplicationFactor) -Because 'broker 数与 RF 仍原样带回,账本行照打'

    # 线上盘 = min(StatefulSet 模板, 最小的实际 PVC);StatefulSet 不在、PVC 在时按 PVC,不按公式值。
    $pvcOnly = New-S5bDiskPlan -Tier 'prod' -Overrides @{ LivePvcGi = 30 }
    Assert-Equal -Expected 'live-pvc/30/30' -Actual ('{0}/{1}/{2}' -f $pvcOnly.Source, $pvcOnly.EffectiveGi, $pvcOnly.StorageTemplateGi) -Because '--cascade=orphan 之后 StatefulSet 不在:按最小的实际 PVC 算并以它为模板,不按公式值'
    $templateBigger = New-S5bDiskPlan -Tier 'prod' -Overrides @{ LiveStorageGi = 80; LivePvcGi = 30 }
    Assert-Equal -Expected 'live/30/80' -Actual ('{0}/{1}/{2}' -f $templateBigger.Source, $templateBigger.EffectiveGi, $templateBigger.StorageTemplateGi) -Because '模板 80Gi、有一块 PVC 只有 30Gi:盘按 30Gi 判,kafka.yaml 照旧渲染线上模板 80Gi(不可变字段,不同即 apply 被拒)'
    Assert-True -Condition $templateBigger.BelowRequired -Because '实际盘 30Gi 小于公式值'
    $pvcBigger = New-S5bDiskPlan -Tier 'prod' -Overrides @{ LiveStorageGi = 30; LivePvcGi = 80 }
    Assert-Equal -Expected 'live/30/30' -Actual ('{0}/{1}/{2}' -f $pvcBigger.Source, $pvcBigger.EffectiveGi, $pvcBigger.StorageTemplateGi) -Because '只 patch 了 PVC、没重建 StatefulSet:按旧模板(更小的)算,方向保守'
    $explicitWithPvc = New-S5bDiskPlan -Tier 'prod' -Overrides @{ LivePvcGi = 80; ExplicitStorageGi = 80 }
    Assert-Equal -Expected 'explicit/80/80' -Actual ('{0}/{1}/{2}' -f $explicitWithPvc.Source, $explicitWithPvc.EffectiveGi, $explicitWithPvc.StorageTemplateGi) -Because '显式值优先(与线上是否相符由 Assert-KafkaStorageChangeIsSafe 判)'
    $thrown = ''
    try { $null = New-S5bDiskPlan -Tier 'prod' -Overrides @{ LivePvcGi = 0 } } catch { $thrown = $_.Exception.Message }
    Assert-Match -Text $thrown -Pattern 'fail-closed' -Because '最小实际 PVC 为 0:不替你猜一块盘'
}

Test-Case 'Kafka 盘预算:连每分区一个 segment 加预留都放不下即 throw(线上 20Gi、prod),错误写明「放不下」与所需的 Gi;非法输入一律 throw' {
    $thrown = ''
    try { $null = New-S5bDiskPlan -Tier 'prod' -Overrides @{ LiveStorageGi = 20 } } catch { $thrown = $_.Exception.Message }
    Assert-Match -Text $thrown -Pattern '放不下' -Because '1.3 × (521 × 32MiB + 4GiB) ≈ 26.4GiB 超过 20Gi 的盘,不能只告警'
    Assert-Match -Text $thrown -Pattern '-KafkaStorageGi 40' -Because '错误里给出按公式所需的盘与扩盘后的重跑参数'
    Assert-Match -Text $thrown -Pattern '尚未做任何写操作' -Because '拒绝早于任何写操作'
    # 恰好放得下下限:同一块 20Gi 的盘,dev 档(segment 16MiB、预留 1GiB,约 11.9GiB)不拒绝。
    $dev = New-S5bDiskPlan -Tier 'dev' -Overrides @{ LiveStorageGi = 20 }
    Assert-Equal -Expected 'live/20' -Actual ('{0}/{1}' -f $dev.Source, $dev.EffectiveGi) -Because 'dev 档 20Gi 放得下'
    foreach ($bad in @(
        @{ Label = 'RF 大于 broker 数'; Overrides = @{ Brokers = 1; ReplicationFactor = 3 } }
        @{ Label = '线上 0Gi'; Overrides = @{ LiveStorageGi = 0 } }
        @{ Label = '审计分区数为 0'; Overrides = @{ AuditPartitions = 0 } }
        @{ Label = '命令分区数为 0'; Overrides = @{ CommandPartitions = 0 } }
    )) {
        $thrown = ''
        try { $null = New-S5bDiskPlan -Tier 'prod' -Overrides $bad.Overrides } catch { $thrown = $_.Exception.Message }
        Assert-Match -Text $thrown -Pattern 'fail-closed' -Because "$($bad.Label):不替你猜一块盘"
    }
}

Test-Case 'Kafka PVC 变更判定(Get-KafkaStorageChangeVerdict):absent / auto / unchanged 放行,扩、缩与「显式值大于最小的实际 PVC」一律拒绝' {
    foreach ($case in @(
        @{ Live = $null; Pvc = $null; Explicit = 0; Verdict = 'absent' }
        @{ Live = $null; Pvc = $null; Explicit = 80; Verdict = 'absent' }
        @{ Live = 20; Pvc = $null; Explicit = 0; Verdict = 'auto' }
        @{ Live = 20; Pvc = $null; Explicit = 20; Verdict = 'unchanged' }
        @{ Live = 20; Pvc = $null; Explicit = 80; Verdict = 'expand-refused' }
        @{ Live = 80; Pvc = $null; Explicit = 20; Verdict = 'shrink-refused' }
        # --cascade=orphan 之后:StatefulSet 不在、PVC 在,判定不再是 absent。
        @{ Live = $null; Pvc = 20; Explicit = 0; Verdict = 'auto' }
        @{ Live = $null; Pvc = 20; Explicit = 20; Verdict = 'unchanged' }
        @{ Live = $null; Pvc = 20; Explicit = 80; Verdict = 'pvc-not-expanded' }
        @{ Live = $null; Pvc = 80; Explicit = 40; Verdict = 'shrink-refused' }
        # StatefulSet 在:先按模板判(不等即 apply 被拒),再按最小的实际 PVC 判。
        @{ Live = 20; Pvc = 80; Explicit = 20; Verdict = 'unchanged' }
        @{ Live = 20; Pvc = 80; Explicit = 80; Verdict = 'expand-refused' }
        @{ Live = 80; Pvc = 20; Explicit = 80; Verdict = 'pvc-not-expanded' }
        @{ Live = 80; Pvc = 20; Explicit = 0; Verdict = 'auto' }
    )) {
        $liveText = if ($null -eq $case.Live) { '<不存在>' } else { "$($case.Live)Gi" }
        $pvcText = if ($null -eq $case.Pvc) { '<没有>' } else { "$($case.Pvc)Gi" }
        Assert-Equal -Expected $case.Verdict -Actual (Get-KafkaStorageChangeVerdict -LiveStorageGi $case.Live -LivePvcGi $case.Pvc -ExplicitStorageGi $case.Explicit) -Because "模板 $liveText、最小 PVC $pvcText、显式 $($case.Explicit):volumeClaimTemplates 不可变、PVC 不能缩、不按不存在的盘算"
    }
}

Test-Case 'Kafka Get-LiveKafkaStorageGi(假 kubectl):DryRun 不查;不存在返回 $null;只认 kafka:<整数>Gi,别的单位、没有大小、kubectl 失败一律 throw' {
    Reset-S5bFixture
    Assert-True -Condition ($null -eq (Get-LiveKafkaStorageGi)) -Because 'DryRun 一律当线上没有'
    Assert-Equal -Expected 0 -Actual $script:S5bKubectlCalls.Count -Because 'DryRun 一次集群都不读'

    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = 'kafka:20Gi' }
    $script:DryRun = $false
    Assert-Equal -Expected 20 -Actual (Get-LiveKafkaStorageGi) -Because '读出线上 volumeClaimTemplates 的大小'
    Assert-Match -Text ([string]$script:S5bKubectlCalls[0]) -Pattern '^get statefulset kafka -n contract-infra --ignore-not-found -o jsonpath=\{\.metadata\.name\}:\{\.spec\.volumeClaimTemplates\[0\]\.spec\.resources\.requests\.storage\}$' -Because '名字与大小一起取,两种「空」分得开'

    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = '' }
    $script:DryRun = $false
    Assert-True -Condition ($null -eq (Get-LiveKafkaStorageGi)) -Because 'StatefulSet 不存在(--ignore-not-found 无输出)返回 $null'

    foreach ($bad in @(
        @{ Label = '别的单位'; Reply = @{ ExitCode = 0; Stdout = 'kafka:1Ti' }; Pattern = '只认 Gi' }
        @{ Label = '没有大小'; Reply = @{ ExitCode = 0; Stdout = 'kafka:' }; Pattern = '只认 Gi' }
        @{ Label = 'kubectl 失败'; Reply = @{ ExitCode = 1; Stdout = '' }; Pattern = 'fail-closed' }
    )) {
        Reset-S5bFixture -Reply $bad.Reply
        $script:DryRun = $false
        $thrown = ''
        try { $null = Get-LiveKafkaStorageGi } catch { $thrown = $_.Exception.Message }
        Assert-Match -Text $thrown -Pattern $bad.Pattern -Because "$($bad.Label):不知道线上盘多大,就渲染不出 apply 不被拒的模板"
    }
}

Test-Case 'Kafka Get-LiveKafkaPvcMinGi(假 kubectl):DryRun 不查;只数 kafka-data-kafka-<序号>、取最小的实际容量;没绑定的取 requests;别的单位、列数不对、kubectl 失败一律 throw' {
    Reset-S5bFixture
    Assert-True -Condition ($null -eq (Get-LiveKafkaPvcMinGi)) -Because 'DryRun 一律当没有'
    Assert-Equal -Expected 0 -Actual $script:S5bKubectlCalls.Count -Because 'DryRun 一次集群都不读'

    # kafka-data-kafka-1 停在扩容途中(requests 已是 80Gi、实际仍是 20Gi);别的 PVC 与名字不完全匹配的不算。
    Reset-S5bFixture -PvcReply @{ ExitCode = 0; Stdout = "kafka-data-kafka-0   80Gi   80Gi`nkafka-data-kafka-1   20Gi   80Gi`nkafka-data-kafka-2   80Gi   80Gi`nmysql-data   5Gi   5Gi`nkafka-data-kafka-old   1Gi   1Gi" }
    $script:DryRun = $false
    Assert-Equal -Expected 20 -Actual (Get-LiveKafkaPvcMinGi) -Because '取最小的 status.capacity,不读 requests(patch 之后立刻就变,扩容没做完时比实际盘大)'
    Assert-Match -Text ([string]$script:S5bKubectlCalls[0]) -Pattern '^get pvc -n contract-infra --no-headers -o custom-columns=NAME:\.metadata\.name,CAPACITY:\.status\.capacity\.storage,REQUEST:\.spec\.resources\.requests\.storage$' -Because '名字、实际容量、申请量一起取'

    Reset-S5bFixture -PvcReply @{ ExitCode = 0; Stdout = "kafka-data-kafka-0   20Gi   20Gi`nkafka-data-kafka-3   <none>   80Gi" }
    $script:DryRun = $false
    Assert-Equal -Expected 20 -Actual (Get-LiveKafkaPvcMinGi) -Because '还没绑定的 PVC 取它的 requests(绑定时至少这么大、盘上还没数据),不拦下部署'

    Reset-S5bFixture -PvcReply @{ ExitCode = 0; Stdout = '' }
    $script:DryRun = $false
    Assert-True -Condition ($null -eq (Get-LiveKafkaPvcMinGi)) -Because '一块都没有返回 $null'

    foreach ($bad in @(
        @{ Label = '别的单位'; Reply = @{ ExitCode = 0; Stdout = 'kafka-data-kafka-0   20G   20Gi' }; Pattern = '只认 Gi' }
        @{ Label = '列数不对'; Reply = @{ ExitCode = 0; Stdout = 'kafka-data-kafka-0   20Gi' }; Pattern = '三列' }
        @{ Label = 'kubectl 失败'; Reply = @{ ExitCode = 1; Stdout = '' }; Pattern = 'fail-closed' }
    )) {
        Reset-S5bFixture -PvcReply $bad.Reply
        $script:DryRun = $false
        $thrown = ''
        try { $null = Get-LiveKafkaPvcMinGi } catch { $thrown = $_.Exception.Message }
        Assert-Match -Text $thrown -Pattern $bad.Pattern -Because "$($bad.Label):不知道每块盘实际多大,就判不了盘够不够"
    }
}

Test-Case 'Kafka Resolve-KafkaDiskPlan:按 prod 档解出 40Gi 并缓存;线上 35Gi 时沿用并标 BelowRequired;结果里没有 zone 相关的字段' {
    Reset-S5bFixture
    $plan = Resolve-KafkaDiskPlan
    Assert-Equal -Expected '1/1' -Actual ('{0}/{1}' -f $plan.Brokers, $plan.ReplicationFactor) -Because 'dev 发布档单 broker'
    Assert-Equal -Expected 'computed/40' -Actual ('{0}/{1}' -f $plan.Source, $plan.EffectiveGi) -Because 'DryRun 按公式建盘'
    Assert-Equal -Expected $S5bAuditPartitions -Actual $plan.AuditPartitions -Because '审计分区数取自 data_service.yaml'
    Assert-Equal -Expected $S5bCommandPartitions -Actual $plan.CommandPartitions -Because '命令分区数取自 bin/etc/base_deploy_config.yaml × 2'
    Assert-True -Condition ([object]::ReferenceEquals($plan, $script:KafkaDiskPlan)) -Because '结果缓存进 $script:KafkaDiskPlan,kafka.yaml 读同一份'
    Assert-True -Condition (-not $plan.Contains('ZoneCount')) -Because '审计与命令 topic 都是全服一份,盘预算与 zone 数无关'

    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = 'kafka:35Gi' }
    $script:DryRun = $false
    $live = Resolve-KafkaDiskPlan
    Assert-Equal -Expected 'live/35' -Actual ('{0}/{1}' -f $live.Source, $live.EffectiveGi) -Because '已有集群沿用线上 35Gi'
    Assert-True -Condition $live.BelowRequired -Because '小于公式值 40Gi'
}

Test-Case 'Kafka Assert-KafkaStorageChangeIsSafe 与 Write-KafkaDiskLedger:扩盘拒绝附 runbook、缩盘拒绝;账本行字段齐全,盘小于公式值时打 BelowRequired 告警' {
    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = 'kafka:40Gi' }
    $script:DryRun = $false
    $script:KafkaStorageGi = 80
    $expand = Resolve-KafkaDiskPlan
    $thrown = ''
    try { Assert-KafkaStorageChangeIsSafe -Plan $expand } catch { $thrown = $_.Exception.Message }
    foreach ($fragment in @('volumeClaimTemplates 不可变', 'patch pvc kafka-data-kafka-<i>', 'delete statefulset kafka --cascade=orphan', '-KafkaStorageGi 80', 'allowVolumeExpansion')) {
        Assert-Match -Text $thrown -Pattern ([regex]::Escape($fragment)) -Because "expand-refused 的错误要带完整 runbook(缺「$fragment」)"
    }

    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = 'kafka:80Gi' }
    $script:DryRun = $false
    $script:KafkaStorageGi = 40
    $thrown = ''
    try { Assert-KafkaStorageChangeIsSafe -Plan (Resolve-KafkaDiskPlan) } catch { $thrown = $_.Exception.Message }
    Assert-Match -Text $thrown -Pattern 'PVC 不能缩' -Because 'shrink-refused'

    foreach ($ok in @(@{ Live = 'kafka:40Gi'; Explicit = 0 }, @{ Live = 'kafka:40Gi'; Explicit = 40 }, @{ Live = ''; Explicit = 80 })) {
        Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = $ok.Live }
        $script:DryRun = $false
        $script:KafkaStorageGi = $ok.Explicit
        Assert-KafkaStorageChangeIsSafe -Plan (Resolve-KafkaDiskPlan)
    }

    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = 'kafka:35Gi' }
    $script:DryRun = $false
    $lines = @(Write-KafkaDiskLedger -Plan (Resolve-KafkaDiskPlan) 6>&1 3>&1 | ForEach-Object { [string]$_ })
    $ledger = @($lines | Where-Object { $_ -like 'Kafka disk ledger: brokers=*' })
    Assert-Equal -Expected 1 -Actual $ledger.Count -Because '恰好一行账本'
    $want = 'Kafka disk ledger: brokers=1 rf=1 audit_partitions=9 command_partitions=512 segment_bytes=33554432 broker_retention_bytes=536870912 audit_retention_bytes=536870912 other_topics_reserve_gib=4 pvc_gib=35 pvc_source=live required_gib=40 live_sts_gib=35 live_pvc_min_gib=none'
    Assert-Equal -Expected $want -Actual $ledger[0] -Because '账本行字段与顺序(README「Kafka 磁盘预算」一节照抄这一行;改字段要两边一起改)'
    Assert-Match -Text ($lines -join "`n") -Pattern '\[KafkaDiskLedger\]BelowRequired:' -Because '盘小于公式值要告警(只告警不阻断)'
    Assert-Match -Text ($lines -join "`n") -Pattern ([regex]::Escape('infra-up -KafkaStorageGi 40')) -Because '告警给出扩盘后的重跑参数'

    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = 'kafka:40Gi' }
    $script:DryRun = $false
    $quiet = @(Write-KafkaDiskLedger -Plan (Resolve-KafkaDiskPlan) 6>&1 3>&1 | ForEach-Object { [string]$_ })
    Assert-NotMatch -Text ($quiet -join "`n") -Pattern '\[KafkaDiskLedger\]' -Because '盘够用时只有账本一行,没有告警'
}

Test-Case 'Kafka --cascade=orphan 之后(StatefulSet 不在、PVC 30Gi)不带参数按 live-pvc/30 算,显式 80 被拒;模板 80Gi 而 PVC 30Gi 时按 30Gi 判、渲染模板仍是 80Gi' {
    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = '' } -PvcReply @{ ExitCode = 0; Stdout = "kafka-data-kafka-0   30Gi   30Gi" }
    $script:DryRun = $false
    $orphan = Resolve-KafkaDiskPlan
    Assert-Equal -Expected 'live-pvc/30/30' -Actual ('{0}/{1}/{2}' -f $orphan.Source, $orphan.EffectiveGi, $orphan.StorageTemplateGi) -Because 'StatefulSet 不在、PVC 30Gi、不带 -KafkaStorageGi:按实际盘算,不按公式值'
    Assert-KafkaStorageChangeIsSafe -Plan $orphan

    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = '' } -PvcReply @{ ExitCode = 0; Stdout = "kafka-data-kafka-0   30Gi   80Gi" }
    $script:DryRun = $false
    $script:KafkaStorageGi = 80
    $thrown = ''
    try { Assert-KafkaStorageChangeIsSafe -Plan (Resolve-KafkaDiskPlan) } catch { $thrown = $_.Exception.Message }
    foreach ($fragment in @('30Gi', '先完成', '第 ② 步', 'CAPACITY', 'FileSystemResizePending')) {
        Assert-Match -Text $thrown -Pattern ([regex]::Escape($fragment)) -Because "StatefulSet 不在 + PVC 实际 30Gi + 显式 80 必须拒绝(pvc-not-expanded),错误要带「$fragment」"
    }

    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = '' } -PvcReply @{ ExitCode = 0; Stdout = "kafka-data-kafka-0   80Gi   80Gi`nkafka-data-kafka-1   80Gi   80Gi" }
    $script:DryRun = $false
    $script:KafkaStorageGi = 80
    $adopt = Resolve-KafkaDiskPlan
    Assert-KafkaStorageChangeIsSafe -Plan $adopt
    Assert-Equal -Expected 'explicit/80/80' -Actual ('{0}/{1}/{2}' -f $adopt.Source, $adopt.EffectiveGi, $adopt.StorageTemplateGi) -Because 'runbook 第 ④ 步:每块都已扩到 80Gi,带 -KafkaStorageGi 80 放行'

    Reset-S5bFixture -Reply @{ ExitCode = 0; Stdout = 'kafka:80Gi' } -PvcReply @{ ExitCode = 0; Stdout = "kafka-data-kafka-0   30Gi   80Gi" }
    $script:DryRun = $false
    $stale = Resolve-KafkaDiskPlan
    Assert-Equal -Expected 'live/30/80' -Actual ('{0}/{1}/{2}' -f $stale.Source, $stale.EffectiveGi, $stale.StorageTemplateGi) -Because '模板 80Gi、实际 30Gi:盘按 30Gi 判,kafka.yaml 渲染线上模板 80Gi(不可变字段)'
    Assert-KafkaStorageChangeIsSafe -Plan $stale
    $staleLedger = @(Write-KafkaDiskLedger -Plan $stale 6>&1 3>&1 | ForEach-Object { [string]$_ } | Where-Object { $_ -like 'Kafka disk ledger: brokers=*' })
    Assert-Match -Text ([string]$staleLedger[0]) -Pattern 'pvc_gib=30 pvc_source=live .* live_sts_gib=80 live_pvc_min_gib=30$' -Because '账本行同时给出模板与最小实际 PVC'
}

Test-Case 'zone-up 不算 Kafka 盘预算:DryRun 输出没有账本行;db ConfigMap 没有旧的 ServerConfig.Kafka 段,login ConfigMap 没有保留期键' {
    Assert-NotMatch -Text $devOut -Pattern 'Kafka disk ledger:' -Because 'zone-up 不 apply kafka.yaml,预算也与 zone 无关'
    $dbFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-db-config')
    # go/db 连 Kafka 只剩一处:审计发件箱转发(顶层 AuditOutbox 段,只生产、不声明 topic,盘预算仍由 data-service 的审计 topic 配置决定)。
    $dbKafkaKeys = @($dbFlat.Scalars.Keys | Where-Object { $_ -like 'data.db.yaml.ServerConfig.Kafka*' })
    Assert-Equal -Expected 0 -Actual $dbKafkaKeys.Count -Because "go/db 不再消费 db_task topic,ServerConfig.Kafka 段不该再写(实际出现:$($dbKafkaKeys -join ', '))"
    $loginFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-login-config')
    foreach ($key in @('RetentionMs', 'RetentionBytes', 'TopicGeneration', 'PartitionCnt')) {
        Assert-True -Condition (-not $loginFlat.Scalars.Contains("data.login.yaml.Kafka.$key")) -Because "login 不再声明 db_task topic,Kafka.$key 不该再写"
    }
}

Test-Case 'Kafka infra-up DryRun:kafka 清单的 PVC 是 80Gi(prod 档,审计 topic 每分区 4GiB),-KafkaProfile dev 是 20Gi;没有残留的 __KAFKA_STORAGE_SIZE__;账本行恰好一行' {
    Assert-Equal -Expected 0 -Actual $battleInfraRun.ExitCode -Because "infra-up DryRun 必须成功。输出: $($battleInfraRun.Output)"
    $kafka = Select-ManifestByName -Output $battleInfraRun.Output -Name 'kafka'
    # 缺口清单第 3 条(2026-11-11):prod 档审计 topic 每分区 4GiB,1.3 × (9 × (4096 + 32)MiB + 512 × 32MiB + 4GiB) ≈ 73.2GiB,取到 80。
    Assert-Match -Text $kafka -Pattern '(?m)^\s+storage: 80Gi\s*$' -Because 'prod 档:RequiredGi 80'
    Assert-NotMatch -Text $battleInfraRun.Output -Pattern '__KAFKA_STORAGE_SIZE__' -Because '占位必须替换'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($battleInfraRun.Output, 'Kafka disk ledger: brokers=').Count) -Because '写路径入口恰好打一行盘预算'
    $prodLedger = Get-S5bLedgerText -Output $battleInfraRun.Output
    foreach ($token in @('pvc_source=computed', 'required_gib=80', 'pvc_gib=80', 'audit_retention_bytes=4294967296', 'audit_partitions=9', 'command_partitions=512')) {
        Assert-Match -Text $prodLedger -Pattern ('(?<![\w])' + [regex]::Escape($token) + '(?![\w])') -Because "账本行要有 $token"
    }
    Assert-NotMatch -Text $battleInfraRun.Output -Pattern '\[KafkaDiskLedger\]BelowRequired:' -Because '按公式建盘不告警'

    $devRunS5b = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-KafkaProfile', 'dev')) -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $devRunS5b.ExitCode -Because "-KafkaProfile dev 的 infra-up DryRun 必须成功。输出: $($devRunS5b.Output)"
    Assert-Match -Text (Select-ManifestByName -Output $devRunS5b.Output -Name 'kafka') -Pattern '(?m)^\s+storage: 20Gi\s*$' -Because 'dev 档按公式约 14Gi,取下限 20Gi'
    Assert-NotMatch -Text $devRunS5b.Output -Pattern '__KAFKA_STORAGE_SIZE__' -Because '占位必须替换'
    $ledger = Get-S5bLedgerText -Output $devRunS5b.Output
    foreach ($token in @('segment_bytes=16777216', 'broker_retention_bytes=134217728', 'audit_retention_bytes=134217728', 'required_gib=20', 'pvc_source=computed')) {
        Assert-Match -Text $ledger -Pattern ('(?<![\w])' + [regex]::Escape($token) + '(?![\w])') -Because "dev 档账本行要有 $token"
    }

    $kafkaYaml = Get-Content -LiteralPath (Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/infra/kafka.yaml') -Raw
    Assert-Match -Text $kafkaYaml -Pattern '(?m)^\s+storage: __KAFKA_STORAGE_SIZE__\s*$' -Because 'kafka.yaml 的 PVC 大小只能来自 Get-KafkaDiskPlan'
    Assert-NotMatch -Text $kafkaYaml -Pattern '(?m)^\s+storage: \d+Gi' -Because '不得再写死尺寸'
}

Test-Case 'Kafka infra-up DryRun -KafkaStorageGi 30:显式的盘小于公式值 → PVC 渲染 30Gi,账本行 pvc_source=explicit 并打 BelowRequired,不阻断' {
    $run = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-KafkaStorageGi', '30')) -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "盘小于公式值只告警、不阻断。输出: $($run.Output)"
    Assert-Match -Text (Select-ManifestByName -Output $run.Output -Name 'kafka') -Pattern '(?m)^\s+storage: 30Gi\s*$' -Because '显式值渲染进模板'
    $ledger = Get-S5bLedgerText -Output $run.Output
    foreach ($token in @('pvc_source=explicit', 'pvc_gib=30', 'required_gib=80')) {
        Assert-Match -Text $ledger -Pattern ('(?<![\w])' + [regex]::Escape($token) + '(?![\w])') -Because "账本行要有 $token"
    }
    Assert-Match -Text $run.Output -Pattern '\[KafkaDiskLedger\]BelowRequired:' -Because '盘小于公式值要告警'
}

Test-Case 'Kafka 负向:-KafkaStorageGi -1 被参数校验拒绝;已删的 -KafkaDbTask* 参数不再接受' {
    # 冒号写法:pwsh -File 下 "-1" 单独作为一个参数时可能被当成参数名,冒号把值钉在参数上(about_Pwsh 的 -File 一节)。
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipJavaSvc', '-KafkaStorageGi:-1'))
    Assert-True -Condition ($run.ExitCode -ne 0) -Because '负的 PVC 大小必须由入口参数校验拒绝'
    Assert-Match -Text $run.Output -Pattern 'KafkaStorageGi' -Because '不能把其他执行错误误判为参数校验成功'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl apply' -Because '参数校验必须先于任何资源变更'

    $paramNames = @($deadlineDeployAst.ParamBlock.Parameters | ForEach-Object { $_.Name.VariablePath.UserPath })
    foreach ($retired in @('KafkaDbTaskRetentionMs', 'KafkaDbTaskRetentionBytes', 'KafkaDbTaskDesignBytesPerSec', 'KafkaDbTaskBufferTargetMs', 'DbConsumerGroup', 'GuildRequireRouteReady')) {
        Assert-True -Condition ($paramNames -notcontains $retired) -Because "-$retired 已随旧存盘路径删除"
    }
}

Test-Case 'Kafka 写路径门禁块:Write-MysqlConnectionLedger 之后,infra-up / 带 infra 的 all-up 依次 Resolve-KafkaDiskPlan → Write-KafkaDiskLedger → Assert-KafkaStorageChangeIsSafe;Apply-Infra 替换 __KAFKA_STORAGE_SIZE__' {
    $writeGates = @($deadlineDeployAst.EndBlock.Statements | Where-Object {
            $_ -is [System.Management.Automation.Language.IfStatementAst] -and
            $_.Clauses[0].Item1.Extent.Text -match '^\$Command\s+-in\s+@\(\s*"zone-up"\s*,\s*"all-up"\s*,\s*"infra-up"\s*\)$'
        })
    Assert-Equal -Expected 1 -Actual $writeGates.Count -Because '顶层恰好一个写路径门禁块'
    $gateStatements = @($writeGates[0].Clauses[0].Item2.Statements)
    $texts = @($gateStatements | ForEach-Object { $_.Extent.Text.Trim() })
    $mysqlAt = [Array]::IndexOf($texts, 'Write-MysqlConnectionLedger')
    $diskAt = -1
    for ($i = 0; $i -lt $gateStatements.Count; $i++) {
        if ($gateStatements[$i] -is [System.Management.Automation.Language.IfStatementAst] -and $texts[$i] -match 'Resolve-KafkaDiskPlan') { $diskAt = $i; break }
    }
    Assert-True -Condition ($mysqlAt -ge 0 -and $diskAt -gt $mysqlAt) -Because "盘预算要排在 Write-MysqlConnectionLedger 之后(实际下标 mysql=$mysqlAt disk=$diskAt)"
    Assert-Match -Text $gateStatements[$diskAt].Clauses[0].Item1.Extent.Text -Pattern "^\`$Command -eq 'infra-up' -or \(\`$Command -eq 'all-up' -and -not \`$SkipInfra\)$" -Because '只有本次会 apply kafka.yaml 才算盘预算'
    $statements = @($gateStatements[$diskAt].Clauses[0].Item2.Statements | ForEach-Object { $_.Extent.Text.Trim() })
    Assert-Equal -Expected '$null = Resolve-KafkaDiskPlan|Write-KafkaDiskLedger -Plan $script:KafkaDiskPlan|Assert-KafkaStorageChangeIsSafe -Plan $script:KafkaDiskPlan' -Actual ($statements -join '|') -Because '先算、再打账本、最后判盘变更;全部在门禁块里,早于 switch ($Command) 的任何写操作'
    $applyInfra = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Apply-Infra' }, $true)
    Assert-Match -Text $applyInfra.Extent.Text -Pattern ([regex]::Escape('.Replace("__KAFKA_STORAGE_SIZE__"')) -Because 'Apply-Infra 的 kafka.yaml 分支替换 PVC 大小占位'
    Assert-Match -Text $applyInfra.Extent.Text -Pattern ([regex]::Escape('$infraDiskPlan.StorageTemplateGi')) -Because '渲染的是线上模板(StorageTemplateGi),不是按实际盘取小的 EffectiveGi:模板不可变,不同即 apply 被拒'
    Assert-NotMatch -Text $applyInfra.Extent.Text -Pattern ([regex]::Escape('$infraDiskPlan.EffectiveGi')) -Because 'EffectiveGi 只用于判盘够不够'
}

Remove-Item -Path Function:kubectl -ErrorAction SilentlyContinue
foreach ($s5bVar in @('RepoRoot', 'KafkaBrokers', 'ReleaseProfile', 'OpsProfile', 'InfraNamespace', 'KubeContext', 'KubeConfig', 'DryRun',
        'KafkaSegmentBytes', 'KafkaRetentionBytes', 'KafkaOtherTopicsReserveGi', 'KafkaStorageGi', 'KafkaDiskPlan', 'S5bKubectlReply', 'S5bKubectlCalls',
        'S5bKubectlPvcReply')) {
    Remove-Variable -Name $s5bVar -Scope Script -ErrorAction SilentlyContinue
}

# ─────────────────────────────────────────────────────────────────
# go/db 的新形状:ConfigMap 只写 config.go 认的段,Redis 总账没有 Kafka 重试时代的专用连接
# ─────────────────────────────────────────────────────────────────
# 函数按 AST 抽出直接调用(与上文 MySQL 总账同一做法),依赖再抽一次,本节不依赖前文各节的执行顺序;
# 读文件的函数经 $RepoRoot 定位仓库,由各用例自己设(Kafka 盘预算一节收尾时删了脚本级的 $RepoRoot)。
$S1FunctionNames = @(
    # 依赖(与 k8s_deploy.ps1 里同一份函数体)。
    'Get-AuthoritativeScalar', 'Get-ManifestDeploymentReplicas',
    'Get-RedisPoolMirror', 'Get-RedisMaxClientsFromManifest', 'Get-RedisConnectionLedgerInputs',
    'Get-RedisPlayerPoolMirror', 'Get-RedisPoolMirrorSource', 'Get-RedisControlClientRows', 'Get-RedisClusterConnectionLedgerInputs', 'Get-RedisCluster'
)
foreach ($s1FnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($S1FunctionNames -contains $s1FnAst.Name) {
        Set-Item -Path "Function:script:$($s1FnAst.Name)" -Value $s1FnAst.Body.GetScriptBlock()
    }
}
foreach ($s1FnName in $S1FunctionNames) {
    if (-not (Test-Path "Function:$s1FnName")) { throw "k8s_deploy.ps1 缺少函数 ${s1FnName}(Redis 总账被删了?后续断言无意义)" }
}

Test-Case 'zone-up DryRun:db ConfigMap 只写 go/db/internal/config 认的段(PlayerStore、Database、MethodTimeouts、Placement、AuditOutbox),旧的 ServerConfig.Kafka / Fencing / Redis 都不再写' {
    $block = Select-ManifestByName -Output $devOut -Name 'go-svc-db-config'
    $flat = ConvertTo-FlatManifest -Block $block
    $embedded = Get-ConfigMapEmbeddedText -Block $block -FileName 'db.yaml'
    Assert-Match -Text $embedded -Pattern '(?m)^  PlayerStore: \{\}\s*$' -Because 'ServerConfig.PlayerStore 段与 go/db/etc/db.yaml 同形;payload 预算不写 = 代码默认值'
    foreach ($keyPath in @('ServerConfig.Fencing', 'ServerConfig.Kafka', 'ServerConfig.RedisClient', 'ServerConfig.PlayerStore.Path', 'Placement.Required', 'Placement.RequireRouteReady', 'Placement.Redis')) {
        $found = @($flat.Scalars.Keys | Where-Object { $_ -eq "data.db.yaml.$keyPath" -or $_ -like "data.db.yaml.$keyPath.*" })
        Assert-Equal -Expected 0 -Actual $found.Count -Because "$keyPath 已从 go/db 的配置里删掉(实际出现:$($found -join ', '))"
    }
    $expected = @(Get-ZrpcMethodTimeouts -Text ([IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/db/etc/db.yaml'))) | ForEach-Object { "$($_.FullMethod)=$($_.Timeout)" }) -join ';'
    $actual = @(Get-ZrpcMethodTimeouts -Text $embedded | ForEach-Object { "$($_.FullMethod)=$($_.Timeout)" }) -join ';'
    Assert-True -Condition ($expected.Length -gt 0) -Because '夹具前提:go/db/etc/db.yaml 里有存盘接口的 MethodTimeouts'
    Assert-Equal -Expected $expected -Actual $actual -Because '存盘接口的服务端超时必须与服务 yaml 一致,否则被 go-zero 默认 2000ms 截断、结果未知'
}

# 各服务的总账行(没有 db 行、login 没有订阅、data-service 两个控制域句柄与唤醒订阅、scene-manager 的铸造通道)由
# 「Redis 总账输入(两个域都在核心上…)」与 redis_player_cluster_contract 的「玩家域总账输入」逐行核;这里只钉 guild 两个写死的专用池的装配。
Test-Case 'Redis 连接总账:guild 控制域行 Fixed == application_quota.go 的 ApplicationQuotaRedisPoolSize(申请配额专用客户端连控制域);玩家域行 Fixed == 摘要 bump 池' {
    # 两个池都在源码里装配、池上限写成常量。源码改了池大小、改回字面量或换了连接目标,这里先变红,逼着同改总账那一行。
    $RepoRoot = Get-RepoRoot
    $quotaSource = [System.IO.File]::ReadAllText((Join-Path $RepoRoot 'go/guild/internal/logic/application_quota.go'))
    $quotaPool = [regex]::Matches($quotaSource, '(?m)^\s*(?:const\s+)?ApplicationQuotaRedisPoolSize\s*=\s*(\d+)\s*$')
    Assert-Equal -Expected 1 -Actual $quotaPool.Count -Because 'application_quota.go 里 ApplicationQuotaRedisPoolSize 应恰好定义一次(字面量整数)'
    $mainSource = [System.IO.File]::ReadAllText((Join-Path $RepoRoot 'go/guild/guild.go'))
    Assert-Match -Text $mainSource -Pattern 'quotaRedisConf\s*:=\s*config\.AppConfig\.EffectiveControlRedis\(\)' -Because '配额客户端用控制域的配置(地址、口令同 ControlRedis),所以记在控制域那一行'
    Assert-Match -Text $mainSource -Pattern 'quotaRedisConf\.PoolSizePerNode\s*=\s*logic\.ApplicationQuotaRedisPoolSize\b' -Because '池上限取 logic.ApplicationQuotaRedisPoolSize,不许写字面量(总账从这个常量读)'
    Assert-Match -Text $mainSource -Pattern 'clusterredis\.New\(quotaRedisConf,\s*clusterredis\.ControlClusterKeys\)' -Because '配额客户端按控制域的键策略建'
    $syncSource = [System.IO.File]::ReadAllText((Join-Path $RepoRoot 'go/guild/internal/svc/servicecontext.go'))
    $syncPool = [regex]::Matches($syncSource, '(?m)^\s*(?:const\s+)?playerSyncRedisPoolSize\s*=\s*(\d+)\s*$')
    Assert-Equal -Expected 1 -Actual $syncPool.Count -Because 'servicecontext.go 里 playerSyncRedisPoolSize 应恰好定义一次(字面量整数)'
    Assert-Match -Text $syncSource -Pattern 'conf\.PoolSizePerNode\s*=\s*playerSyncRedisPoolSize\b[\s\S]*?return playerredis\.New\(conf\)' -Because '摘要 bump 专用客户端连玩家域(newPlayerSyncRedis),池上限取同一个常量'
    $controlRow = @(Get-RedisControlClientRows -Cluster $false | Where-Object { $_.Name -eq 'guild' })
    Assert-Equal -Expected 1 -Actual $controlRow.Count -Because '控制域表里 guild 只能有一行'
    Assert-Equal -Expected ([int]$quotaPool[0].Groups[1].Value) -Actual $controlRow[0].Fixed -Because 'guild 控制域行的 Fixed 就是申请配额池'
    $playerRow = @((Get-RedisClusterConnectionLedgerInputs -Cluster (Get-RedisCluster -Kind 'player')).Clients | Where-Object { $_.Name -eq 'guild' })
    Assert-Equal -Expected 1 -Actual $playerRow.Count -Because '玩家域表里 guild 只能有一行'
    Assert-Equal -Expected ([int]$syncPool[0].Groups[1].Value) -Actual $playerRow[0].Fixed -Because 'guild 玩家域行的 Fixed 就是摘要 bump 池,跟着玩家域走(没开玩家域集群时一起记在核心那份)'
}

Test-Case 'G3b zone-up DryRun:scene-manager ConfigMap 的 OwnerEpochMint.WaitAOFNumLocal / WaitAOFTimeoutMs == scene_manager_service.yaml,WaitAOFNumReplicas 按玩家域所在 Redis 的形态(dev 单实例 0、prod 玩家域集群 1)' {
    # 铸造 owner_epoch 之后的落盘确认(docs/design/zone-redis-regression-guard-20261022.md §4.3.2)。高可用形态下 NumReplicas 若停在 0,
    # 主节点宕机切主时被提升的副本上可能没有这次铸造,持有者缓存着一个 Redis 里已经不存在的 epoch,下一次存盘被拒、按废黜销毁。
    $yamlPath = 'go/scene_manager/etc/scene_manager_service.yaml'
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-scene-manager-config')
    foreach ($key in @('OwnerEpochMint.WaitAOFNumLocal', 'OwnerEpochMint.WaitAOFTimeoutMs')) {
        $expected = Get-EtcValue -RelativePath $yamlPath -KeyPath $key
        Assert-True -Condition (-not [string]::IsNullOrWhiteSpace($expected)) -Because "前提:$yamlPath 必须显式写出 $key(不写 = Go 代码默认值,ConfigMap 镜像不出来)"
        Assert-Equal -Expected $expected -Actual (Get-FlatValue -Flat $flat -KeyPath "data.scene_manager_service.yaml.$key") -Because "$key 必须与 $yamlPath 一致(生成器不得自带常数)"
    }
    Assert-Equal -Expected '0' -Actual (Get-EtcValue -RelativePath $yamlPath -KeyPath 'OwnerEpochMint.WaitAOFNumReplicas') -Because "$yamlPath 的 WaitAOFNumReplicas 给本机 compose 单实例用,保持 0(写 1 本机启动探针等不到副本而拒启)"
    Assert-Equal -Expected '0' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.scene_manager_service.yaml.OwnerEpochMint.WaitAOFNumReplicas') -Because 'dev 档缺省单实例(redis.yaml),铸造的 WAITAOF 不等副本'
    $prodFlat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $prodRun.Output -Name 'go-svc-scene-manager-config')
    Assert-Equal -Expected '1' -Actual (Get-FlatValue -Flat $prodFlat -KeyPath 'data.scene_manager_service.yaml.OwnerEpochMint.WaitAOFNumReplicas') -Because 'prod 档开着玩家域集群(铸造的键在玩家域,每主至少 1 副本),铸造的 WAITAOF 等 1 个副本'
}

# ─────────────────────────────────────────────────────────────────
# 玩家归属直读全局库之后的部署形状(docs/design/player-route-mapping-durability-proposal.md §15.9)
# ─────────────────────────────────────────────────────────────────
# 路由只在目录 player_route 一份,没有可切换的模式,部署脚本不再有开关与粘滞核对。

Test-Case '路由开关已删:参数块里没有,给了就在参数绑定处失败,早于任何写操作;粘滞核对与 WAITAOF 渲染的旧函数都不在了' {
    $paramNames = @($deadlineDeployAst.ParamBlock.Parameters | ForEach-Object { $_.Name.VariablePath.UserPath })
    foreach ($retired in @('RouteStoreMode', 'RouteReconcileArm', 'RouteReadRequiresReady', 'DbPlacementRequireRouteReady', 'ConfirmRouteSwitchChange')) {
        Assert-True -Condition ($paramNames -notcontains $retired) -Because "-$retired 已删:路由只在全局库,没有可切换的模式"
    }
    $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-RouteStoreMode', 'db_first'))
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "已删的参数不能被静默接受。输出: $($run.Output)"
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '参数绑定失败先于任何写操作'
    $functionNames = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $true) | ForEach-Object { $_.Name })
    foreach ($retired in @('Assert-RouteSwitchPreflight', 'Assert-RouteSwitchClusterState', 'Read-LiveRouteSwitchFacts', 'Get-RouteSwitchParamErrors',
            'Get-RouteStoreDeploySettings', 'Get-RouteStoreWaitAOFNumReplicas', 'Get-MappingRedisTopology', 'Get-MappingRedisTopologyFor')) {
        Assert-True -Condition ($functionNames -notcontains $retired) -Because "$retired 已随路由开关删除"
    }
}

Test-Case '核心 Redis 与 WAITAOF:Apply-Infra 的清单列表只在部署核心时加 redis.yaml;scene-manager 的 WaitAOFNumReplicas 按玩家域所在的 Redis 取(集群 1,核心 0),不另存常量' {
    # 只看 `=` 赋值(初值表):核心清单只能以 `+=` 条件追加,初值表里不能有它。
    $infraAssign = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$infraManifests' -and $a.Operator -eq [System.Management.Automation.Language.TokenKind]::Equals }, $true))
    Assert-Equal -Expected 1 -Actual $infraAssign.Count -Because 'Apply-Infra 里 $infraManifests 的初值表只能有一处'
    Assert-NotMatch -Text $infraAssign[0].Right.Extent.Text -Pattern 'redis(-ha)?\.yaml' -Because '核心清单不在初值表里,只在 $coreRedisDeployed 时追加'
    $generator = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'New-GoSvcConfigMapYaml' }, $true)
    Assert-Match -Text $generator.Body.Extent.Text -Pattern ([regex]::Escape("`$sceneManagerWaitAOFNumReplicas = if ((Get-PlayerRedisTopology).Enabled) { '1' } else { '0' }")) -Because '铸造的键在玩家域:建了玩家域集群取 1,没建(只有 dev,在核心单实例上)取 0'
}

Test-Case 'guild:go/guild 已删合服标记段,ConfigMap 不再写 MergeMarkerRedis / RequireRouteReady' {
    $infraArgs = @($BattleInfraArgs | Where-Object { $_ -notin @('-SkipGoSvc', '-WaitReady') }) + @('-GoSvcRegistry', 'registry.invalid/test', '-KafkaBrokers', '3')
    Assert-True -Condition (($infraArgs -contains '-DryRun') -and -not ($infraArgs -contains '-SkipGoSvc')) -Because '夹具前提:infra-up 仍是 DryRun,且部署全局 Go 服务'
    $run = Invoke-DeployDryRun -Arguments $infraArgs -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "infra-up DryRun 应当成功。输出: $($run.Output)"
    # 按 kind 过滤:guild 的 Deployment / 迁移 Job 也引用这个 ConfigMap 名,Select-ManifestByName 只按名字取第一块。
    $blocks = @(Get-ManifestBlocks -Output $run.Output | Where-Object { $_ -match '(?m)^kind: ConfigMap\s*$' -and $_ -match '(?m)^  name:\s*go-svc-guild-config\s*$' })
    Assert-Equal -Expected 1 -Actual $blocks.Count -Because 'infra-up 带全局 Go 服务时应当恰好生成一份 go-svc-guild-config'
    Assert-NotMatch -Text $blocks[0] -Pattern 'MergeMarkerRedis|RequireRouteReady' -Because 'go/guild/internal/config 已没有这两个键'
}

# ── 全局服务的部署顺序(deploy/k8s/README.md 同名一节)──
# 全局库的表只由 zone 阶段的 data-service-migrate 建,match / chat / friend / mail / player-inbox / guild 启动要核它们,guild / trade 启动还要读
# data_service.GetMergedZones,rank 启动阻塞拨号 mail。这些进程排在 zone 之前,全新集群上 -WaitReady 就等不到头。反过来 data_service 启动要核
# trade / guild / mail / match / player-inbox 的表,所以它们的迁移 Job 不能跟着往后排。

# 输出里第一次出现某段文字的位置;没有就 throw,免得 -1 把「先后」断言变成假绿。
function Get-OutputIndex {
    param([Parameter(Mandatory = $true)][string]$Text, [Parameter(Mandatory = $true)][string]$Needle)
    $at = $Text.IndexOf($Needle, [System.StringComparison]::Ordinal)
    if ($at -lt 0) { throw "输出里找不到「$Needle」" }
    return $at
}

$GlobalSvcAfterDataService = @('chat', 'friend', 'guild', 'mail', 'match', 'player-inbox', 'rank', 'trade', 'payment')
$GlobalOrderArgs = @('-Command', 'all-up', '-DryRun', '-SkipPreflight', '-SkipJavaSvc', '-WaitReady', '-KafkaBrokers', '3', '-InfraNamespace', 'contract-order-infra', '-BattleReplicas', '0',
    '-ZonesConfigPath', (Join-Path (Get-RepoRoot) 'deploy/k8s/zones.sample.json'), '-GoSvcRegistry', 'registry.invalid/test', '-NodeImage', 'registry.invalid/test/mmorpg-node:0123456789ab')
$globalOrderAllUp = Invoke-DeployDryRun -Arguments $GlobalOrderArgs -Env $BattleTestEnv

Test-Case '全局服务目录:只有 client-rpc-router 的进程排在 zone 之前;新增全局服务缺省排在 data-service 之后' {
    $catalogueText = (Get-Content -LiteralPath (Join-Path (Get-ToolsScriptsDir) 'k8s_deploy.ps1') -Raw) -replace "`r`n", "`n"
    $flagged = @([regex]::Matches($catalogueText, '(?m)^\s*"?(?<svc>[a-z-]+)"?\s*=\s*@\{[^\n}]*StartsBeforeZones\s*=\s*\$true') | ForEach-Object { $_.Groups['svc'].Value })
    Assert-Equal -Expected 'client-rpc-router' -Actual ($flagged -join ',') -Because 'gate 的依赖门要等路由服,它自己启动不读全局库、不调 data_service;其余全局服务启动都依赖 data-service'
}

Test-Case 'all-up:全局服务的迁移 Job 先于 data-service,进程排在第一个 zone 的 data-service 就绪之后,再到其余 zone' {
    Assert-Equal -Expected 0 -Actual $globalOrderAllUp.ExitCode -Because "带 infra 与全局 Go 服务的 all-up DryRun 应当成功。输出: $($globalOrderAllUp.Output)"
    $out = $globalOrderAllUp.Output
    $firstZone = 'mmorpg-zone-yesterday'
    $dataServiceApplied = Get-OutputIndex -Text $out -Needle '[applied] data-service'
    # data-service 就绪等待:-WaitReady 下 Wait-ForZoneReady 等过一次,Apply-GlobalGoSvcWorkloads 再等一次,取最后一次(只数第一个 zone 的)。
    $dataServiceReady = $out.LastIndexOf("kubectl rollout status statefulset/data-service -n $firstZone", [System.StringComparison]::Ordinal)
    Assert-True -Condition ($dataServiceReady -gt $dataServiceApplied) -Because '全局服务的进程之前必须等第一个 zone 的 data-service 就绪'
    $secondZone = Get-OutputIndex -Text $out -Needle 'Applying zone deployment: zone=today'
    foreach ($svc in $GlobalSvcAfterDataService) {
        Assert-True -Condition ((Get-OutputIndex -Text $out -Needle "[prepared] $svc ->") -lt $dataServiceApplied) -Because "$svc 的迁移 Job 要排在 data-service 之前:data_service 启动要核这些表(ConfigureAssetContracts),或这些服务互相核表"
        $applied = Get-OutputIndex -Text $out -Needle "[applied] $svc ->"
        Assert-True -Condition ($applied -gt $dataServiceReady) -Because "$svc 的进程必须排在 data-service 就绪之后"
        Assert-True -Condition ($applied -lt $secondZone) -Because "$svc 的进程在第一个 zone 之后就起,不等其余 zone"
        # 这一批全局服务都是 SQL 写者,是 StatefulSet(Wait-ForDeploymentReady 转给 Wait-ForStatefulSetReady)。
        Assert-True -Condition ((Get-OutputIndex -Text $out -Needle "kubectl rollout status statefulset/$svc -n contract-order-infra") -gt $applied) -Because "-WaitReady 下要等 $svc 就绪,而且是 apply 之后才等"
        $configMaps = @(Get-ManifestBlocks -Output $out | Where-Object { $_ -match '(?m)^kind: ConfigMap\s*$' -and $_ -match ('(?m)^  name:\s*go-svc-' + [regex]::Escape($svc) + '-config\s*$') })
        Assert-Equal -Expected 1 -Actual $configMaps.Count -Because "$svc 的 ConfigMap 只在第一步写一次"
    }
    Assert-True -Condition ((Get-OutputIndex -Text $out -Needle '[applied] client-rpc-router ->') -lt $dataServiceApplied) -Because 'gate 的依赖门要等路由服,它排在 zone 之前'
}

Test-Case 'all-up -SqlSchemaOnly:infra 和全局服务的 Job 照跑,zone 只跑 db、data-service 的 Job,不起写者进程' {
    $schemaOnlyArgs = @($GlobalOrderArgs | Where-Object { $_ -ne '-WaitReady' }) + @('-SqlSchemaOnly')
    $run = Invoke-DeployDryRun -Arguments $schemaOnlyArgs -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "输出: $($run.Output)"
    $out = $run.Output
    foreach ($svc in @('db', 'data-service') + $GlobalSvcAfterDataService) {
        Assert-Match -Text $out -Pattern ('\[prepared\] ' + [regex]::Escape($svc) + ' ->') -Because "$svc 的迁移 Job 要跑,下一步读它种下的 generation"
        Assert-NotMatch -Text $out -Pattern ('\[applied\] ' + [regex]::Escape($svc) + ' ->') -Because "$svc 的进程这一遍不起:名册还没定"
    }
    Assert-Match -Text $out -Pattern '\[applied\] client-rpc-router ->' -Because '路由服不是写者,照常起'
    Assert-Match -Text $out -Pattern 'name: db-migrate' -Because 'db 的迁移 Job 要渲染'
    Assert-NotMatch -Text $out -Pattern 'Starting global Go services|Applying zone deployment:|\[applied\] login ->|name: sql-writer-pod-reaper' -Because '没有写者,不起 gate、scene,也不要回收 CronJob'
    Assert-Match -Text $out -Pattern 'Zone schema Jobs finished, no workload was started' -Because '告诉操作者下一步'
    foreach ($job in @('db-migrate', 'data-service-migrate')) {
        Assert-Match -Text $out -Pattern ("wait job/$job -n ") -Because "$job 恒等 Job 结束,dev 也等:下一步要读 generation"
    }
}

Test-Case 'infra-up:DryRun 按「已有 zone」渲染升级路径,全局服务的进程排在 data-service 就绪之后;zone-up 不碰全局服务' {
    $infraOrderArgs = @('-Command', 'infra-up', '-DryRun', '-SkipPreflight', '-SkipJavaSvc', '-KafkaBrokers', '3', '-InfraNamespace', 'contract-order-infra', '-BattleReplicas', '0', '-ZoneName', 'contract-test',
        '-GoSvcRegistry', 'registry.invalid/test', '-NodeImage', 'registry.invalid/test/mmorpg-node:0123456789ab')
    $waited = Invoke-DeployDryRun -Arguments ($infraOrderArgs + @('-WaitReady')) -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $waited.ExitCode -Because "infra-up DryRun 应当成功。输出: $($waited.Output)"
    Assert-Match -Text $waited.Output -Pattern 'would look for a ready statefulset/data-service in the mmorpg-zone-\* namespaces' -Because 'DryRun 不查集群,要写明按什么假设渲染'
    Assert-True -Condition ((Get-OutputIndex -Text $waited.Output -Needle 'kubectl rollout status statefulset/data-service -n mmorpg-zone-contract-test') -lt (Get-OutputIndex -Text $waited.Output -Needle '[applied] guild ->')) -Because '-WaitReady 下先等 data-service 就绪,再起依赖它的进程'
    $notWaited = Invoke-DeployDryRun -Arguments $infraOrderArgs -Env $BattleTestEnv
    Assert-Equal -Expected 0 -Actual $notWaited.ExitCode -Because "不带 -WaitReady 的 infra-up DryRun 应当成功。输出: $($notWaited.Output)"
    Assert-NotMatch -Text $notWaited.Output -Pattern 'rollout status statefulset/data-service' -Because 'dev 档不带 -WaitReady 不等,与迁移 Job 同一条门禁(靠 K8s 重启收敛)'
    Assert-Match -Text $notWaited.Output -Pattern '\[applied\] guild ->' -Because '不等也要起进程'
    # zone-up 的产物里没有全局服务的进程与 Job,也不等它们。
    foreach ($svc in $GlobalSvcAfterDataService) {
        Assert-NotMatch -Text $devOut -Pattern ('\[(applied|prepared)\] ' + [regex]::Escape($svc) + ' ->') -Because "zone-up 不碰全局服务 $svc"
    }
    $branches = @($deadlineDeployAst.EndBlock.Statements | Where-Object { $_ -is [System.Management.Automation.Language.SwitchStatementAst] -and $_.Condition.Extent.Text -match '^\(?\s*\$Command\s*\)?$' })
    Assert-Equal -Expected 1 -Actual $branches.Count -Because '顶层恰好一个 switch ($Command)'
    $clause = { param($Name) ($branches[0].Clauses | Where-Object { $_.Item1.Extent.Text -eq "`"$Name`"" } | Select-Object -First 1).Item2.Extent.Text }
    Assert-Match -Text (& $clause 'infra-up') -Pattern 'Apply-Infra\s+Apply-GlobalGoSvcWorkloadsIfDataServiceReady' -Because 'infra-up 先做基础设施,再按线上 data-service 决定起不起全局服务的进程'
    Assert-Match -Text (& $clause 'zone-up') -Pattern 'Write-GlobalGoSvcPendingReminder' -Because 'zone-up 只提醒,不写 infra namespace'
    Assert-NotMatch -Text (& $clause 'zone-up') -Pattern 'Apply-GlobalGoSvcWorkloads' -Because 'zone-up 不碰全局服务'
}

# 第二步的判定与告警:按 AST 抽出函数直接调,读集群给替身。
$globalOrderFunctionNames = @('Find-ReadyDataServiceNamespace', 'Apply-GlobalGoSvcWorkloadsIfDataServiceReady', 'Write-GlobalGoSvcPendingReminder',
    'Get-GlobalGoSvcNames', 'Get-GlobalGoSvcNamesAfterDataService', 'Get-ZoneNamespace')
foreach ($globalOrderFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($globalOrderFunctionNames -contains $globalOrderFnAst.Name) {
        Set-Item -Path "Function:script:$($globalOrderFnAst.Name)" -Value $globalOrderFnAst.Body.GetScriptBlock()
    }
}

Test-Case 'Find-ReadyDataServiceNamespace:只认 <前缀>- 开头且有就绪副本的 namespace;没有回 $null,kubectl 失败或输出不是 JSON 即 throw' {
    $DryRun = $false; $NamespacePrefix = 'mmorpg-zone'; $KubeContext = ''; $KubeConfig = ''; $ZoneName = 'unused'
    $script:StubDeployments = $null
    function Invoke-ClientEntryKubectl { param($KubectlArgs, $KubeContext, $KubeConfig, [switch]$CaptureOutput, [switch]$AllowFailure) return $script:StubDeployments }
    $items = {
        param([object[]]$Entries)
        $list = @($Entries | ForEach-Object { @{ metadata = @{ namespace = $_.Namespace }; status = $(if ($null -ne $_.Ready) { @{ readyReplicas = $_.Ready } } else { @{} }) } })
        return [pscustomobject]@{ ExitCode = 0; Stdout = (@{ items = $list } | ConvertTo-Json -Depth 6); Stderr = '' }
    }
    $script:StubDeployments = & $items @(@{ Namespace = 'other-zone-x'; Ready = 2 }, @{ Namespace = 'mmorpg-zone-a'; Ready = $null }, @{ Namespace = 'mmorpg-zone-b'; Ready = 1 })
    Assert-Equal -Expected 'mmorpg-zone-b' -Actual (Find-ReadyDataServiceNamespace) -Because '别的前缀不算,没有就绪副本的不算'
    $script:StubDeployments = & $items @(@{ Namespace = 'mmorpg-zone-a'; Ready = $null })
    Assert-True -Condition ($null -eq (Find-ReadyDataServiceNamespace)) -Because '只有没就绪的副本 = 还没有可用的 data-service'
    $script:StubDeployments = [pscustomobject]@{ ExitCode = 1; Stdout = ''; Stderr = 'forbidden' }
    $message = ''
    try { $null = Find-ReadyDataServiceNamespace } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern '读不到不等于没有' -Because 'kubectl 失败不能当成全新集群'
    $script:StubDeployments = [pscustomobject]@{ ExitCode = 0; Stdout = 'not json'; Stderr = '' }
    $message = ''
    try { $null = Find-ReadyDataServiceNamespace } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern '不是合法 JSON' -Because '输出认不出同样拒绝'
    $DryRun = $true
    Assert-Equal -Expected 'mmorpg-zone-unused' -Actual ((Find-ReadyDataServiceNamespace 6>$null)) -Because 'DryRun 不查集群,按 -ZoneName 那个 zone 已有 data-service 渲染'
}

Test-Case 'infra-up 第二步:线上 data-service 就绪就起进程;全新集群只告警、点名下一步,不起也不失败' {
    $NamespacePrefix = 'mmorpg-zone'
    $GoSvcCatalogue = @{
        guild = @{ Global = $true }; mail = @{ Global = $true }; 'client-rpc-router' = @{ Global = $true; StartsBeforeZones = $true }; db = @{}
    }
    $script:StartedWith = $null
    function Test-GlobalGoSvcDeployed { return $true }
    function Find-ReadyDataServiceNamespace { return $script:LiveNamespace }
    function Apply-GlobalGoSvcWorkloads { param($DataServiceNamespace) $script:StartedWith = $DataServiceNamespace }
    $script:LiveNamespace = 'mmorpg-zone-b'
    Apply-GlobalGoSvcWorkloadsIfDataServiceReady
    Assert-Equal -Expected 'mmorpg-zone-b' -Actual $script:StartedWith -Because '已有 zone(升级、第一个 zone 之后重跑)就接着起'
    $script:StartedWith = $null
    $script:LiveNamespace = $null
    $warnings = (Apply-GlobalGoSvcWorkloadsIfDataServiceReady 3>&1 | Out-String -Width 4096)
    Assert-True -Condition ($null -eq $script:StartedWith) -Because '全新集群不起进程'
    Assert-Match -Text $warnings -Pattern '\[GlobalGoSvc\]Deferred:' -Because '要告警,否则运维以为全局服务都起了'
    Assert-Match -Text $warnings -Pattern 'guild, mail' -Because '点名没起的服务,client-rpc-router 不在其中'
    Assert-Match -Text $warnings -Pattern 're-run infra-up' -Because '点名下一步'
}

Test-Case 'zone-up 的提醒:infra-up 留下的全局服务进程还没起就告警重跑 infra-up;读失败只告警;DryRun 不查集群' {
    $InfraNamespace = 'mmorpg-infra'; $KubeContext = ''; $KubeConfig = ''; $DryRun = $false
    $GoSvcManifestsDir = Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc'
    $GoSvcCatalogue = @{ guild = @{ Global = $true; Manifest = 'guild.yaml' }; trade = @{ Global = $true; Manifest = 'trade.yaml' } }
    function Test-ZoneDbDeployed { return $true }
    $script:StubDeployments = $null
    $script:ReminderArgs = $null
    function Invoke-ClientEntryKubectl { param($KubectlArgs, $KubeContext, $KubeConfig, [switch]$CaptureOutput, [switch]$AllowFailure) $script:ReminderArgs = @($KubectlArgs); return $script:StubDeployments }
    $script:StubDeployments = [pscustomobject]@{ ExitCode = 0; Stdout = "statefulset.apps/trade`n"; Stderr = '' }
    $warnings = (Write-GlobalGoSvcPendingReminder 3>&1 | Out-String -Width 4096)
    Assert-Match -Text $warnings -Pattern '\[GlobalGoSvc\]NotStarted:guild not deployed' -Because '缺哪个点名哪个'
    # guild、trade 是 SQL 写者,线上是 StatefulSet:只查 Deployment 会把起好的服务报成没起。
    $reminderQuery = @($script:ReminderArgs) -join ' '
    Assert-Match -Text $reminderQuery -Pattern '^get deployment,statefulset ' -Because "两种工作负载一起查。实际:$reminderQuery"
    Assert-True -Condition (@($script:ReminderArgs) -ccontains 'guild' -and @($script:ReminderArgs) -ccontains 'trade') -Because "点名要查的服务。实际:$reminderQuery"
    $script:StubDeployments = [pscustomobject]@{ ExitCode = 0; Stdout = "statefulset.apps/guild`nstatefulset.apps/trade`n"; Stderr = '' }
    Assert-Equal -Expected '' -Actual ((Write-GlobalGoSvcPendingReminder 3>&1 | Out-String).Trim()) -Because '都在就不打扰'
    $script:StubDeployments = [pscustomobject]@{ ExitCode = 1; Stdout = ''; Stderr = 'forbidden' }
    Assert-Match -Text (Write-GlobalGoSvcPendingReminder 3>&1 | Out-String -Width 4096) -Pattern '\[GlobalGoSvc\]ReadFailed:' -Because 'zone 已经部署完,读失败不该让它变成失败'
    $DryRun = $true
    $script:StubDeployments = $null
    Assert-Equal -Expected '' -Actual ((Write-GlobalGoSvcPendingReminder 3>&1 | Out-String).Trim()) -Because 'DryRun 不查集群'
}

Test-Case 'guild / trade 的 startupProbe 预算盖住 shared/mergedzone.StartupBudget:探针不抢在进程自己判定之前杀它' {
    $source = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/shared/mergedzone/mergedzone.go'))
    $budget = [regex]::Match($source, '(?m)^\s*StartupBudget\s*=\s*(?<s>\d+)\s*\*\s*time\.Second')
    Assert-True -Condition $budget.Success -Because 'mergedzone.go 里应当有 StartupBudget = N * time.Second(换了写法要同步本用例)'
    foreach ($svc in @('guild', 'trade')) {
        $manifest = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) "deploy/k8s/manifests/go-svc/$svc.yaml")) -replace "`r`n", "`n"
        $probe = [regex]::Match($manifest, '(?m)^          startupProbe:\n(?<body>(?:^            [^\n]*\n)+)')
        Assert-True -Condition $probe.Success -Because "$svc 的主容器要有 startupProbe:gRPC 口在读到合服映射之后才监听,没有它 liveness 会在预算用完之前杀进程"
        $period = [regex]::Match($probe.Groups['body'].Value, '(?m)^\s*periodSeconds:\s*(\d+)\s*$')
        $threshold = [regex]::Match($probe.Groups['body'].Value, '(?m)^\s*failureThreshold:\s*(\d+)\s*$')
        Assert-True -Condition ($period.Success -and $threshold.Success) -Because "$svc 的 startupProbe 要显式写 periodSeconds 与 failureThreshold"
        Assert-True -Condition (([int]$period.Groups[1].Value * [int]$threshold.Groups[1].Value) -gt [int]$budget.Groups['s'].Value) -Because "$svc 的 startupProbe 总预算必须大于启动时等映射的 $($budget.Groups['s'].Value) 秒,否则进程还在等就被杀"
    }
}

Test-Case '核心 Redis 启动参数:redis.yaml 的两条 exec、docker-compose 的 redis 都显式 --enable-debug-command no' {
    $redisYaml = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/infra/redis.yaml')) -replace "`r`n", "`n"
    $execLines = @([regex]::Matches($redisYaml, '(?m)^[ \t]*exec redis-server [^\n]*$') | ForEach-Object { $_.Value })
    Assert-True -Condition ($execLines.Count -ge 2) -Because "redis.yaml 有口令、无口令两条 exec redis-server(实际 $($execLines.Count) 条)"
    foreach ($line in $execLines) {
        Assert-Match -Text $line -Pattern '--enable-debug-command[ \t]+no(?:[ \t]|$)' -Because "每一条 exec 都要关掉 DEBUG(DEBUG RELOAD 在进程内替换数据而 run_id / replid 不变):$($line.Trim())"
    }
    $compose = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/docker-compose.yml')) -replace "`r`n", "`n"
    $redisService = [regex]::Match($compose, '(?ms)^  redis:\n(?<body>.*?)(?=^  [A-Za-z0-9_-]+:\n|\z)')
    Assert-True -Condition $redisService.Success -Because 'docker-compose.yml 里应当有 redis 服务'
    Assert-Match -Text $redisService.Groups['body'].Value -Pattern '(?m)^\s+--enable-debug-command no\s*$' -Because '本机 compose 的 redis 与线上同样关掉 DEBUG'
}

# ── 告警引用的指标名与标签取值从 Go 源码核对(路由与落点告警;照 mail-alerts / rank-alerts 用例读 metrics.go 的做法)──
# 改名后告警表达式恒为空、不报错,与「一切正常」长得一样;手写名单拦不住(review B3-6 / OPS-7)。读到的 Go 文件同步列在
# .github/workflows/deploy-config-tests.yml 的 paths 里,只改这些 Go 文件也会重跑本用例。

# 一个 metrics 包里注册的指标全名:`const subsystem = "..."` + 每个 `Name: "..."`(prometheus.*Opts,包内都写 Subsystem: subsystem)。
# 读目录下全部非 _test.go 的 .go 文件(一个包的指标可以分在几个文件里)。换了写法要同步本函数。
function Get-GoSubsystemMetricNames {
    param([Parameter(Mandatory = $true)][string]$RelativeDir)
    $dir = Join-Path (Get-RepoRoot) $RelativeDir
    $sources = @(Get-ChildItem -LiteralPath $dir -Filter '*.go' -File | Where-Object { $_.Name -notlike '*_test.go' } | Sort-Object Name |
            ForEach-Object { [IO.File]::ReadAllText($_.FullName) })
    $subsystems = @($sources | ForEach-Object { [regex]::Matches($_, '(?m)^const subsystem = "(?<s>[a-z_]+)"') } | ForEach-Object { $_.Groups['s'].Value } | Sort-Object -Unique)
    if ($subsystems.Count -ne 1) { throw "$RelativeDir 里应当恰好一个 const subsystem = `"...`"(实际 $($subsystems -join ',')),换了写法要同步 Get-GoSubsystemMetricNames" }
    return @($sources | ForEach-Object { [regex]::Matches($_, '(?m)^\s*Name:\s*"(?<n>[a-z0-9_]+)"') } | ForEach-Object { $subsystems[0] + '_' + $_.Groups['n'].Value } | Sort-Object -Unique)
}

# 一个 Go 文件里以 -Prefix 开头的字符串常量的取值(`<Prefix>Xxx = "value"`,const 块里对齐写法也认)。
function Get-GoPrefixedStringConsts {
    param([Parameter(Mandatory = $true)][string]$RelativePath, [Parameter(Mandatory = $true)][string]$Prefix)
    $source = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) $RelativePath))
    $values = @([regex]::Matches($source, ('(?m)^\s*{0}[A-Za-z0-9]*\s*=\s*"(?<v>[a-z0-9_]+)"' -f [regex]::Escape($Prefix))) | ForEach-Object { $_.Groups['v'].Value } | Sort-Object -Unique)
    if ($values.Count -eq 0) { throw "$RelativePath 里找不到以 $Prefix 开头的字符串常量(改名了?要同步本用例)" }
    return $values
}

# 告警文件里全部 expr 块拼成一段文本(`expr: |` 到同一规则的 `for:` 之前)。
function Get-AlertExprText {
    param([Parameter(Mandatory = $true)][string]$Text)
    return (@([regex]::Matches($Text, '(?ms)^          expr: \|\n(?<e>.*?)(?=^          for:)') | ForEach-Object { $_.Groups['e'].Value }) -join "`n")
}

# 表达式里 <Metric>{...} 选择器中 <Label> 的每个匹配都要落在 -Allowed 里:= / != 的字面量必须是其中之一;=~ / !~ 是纯 | 分隔的字面量时
# 逐个必须是其中之一,否则(如 freeze_.*)至少要匹配到一个取值。写错取值的表达式不报错,只会永远不响(或 unless / != 永远不过滤)。
function Assert-AlertLabelValues {
    param(
        [Parameter(Mandatory = $true)][string]$Exprs,
        [Parameter(Mandatory = $true)][string]$Metric,
        [Parameter(Mandatory = $true)][string]$Label,
        [Parameter(Mandatory = $true)][string[]]$Allowed,
        [Parameter(Mandatory = $true)][string]$Source
    )
    $selectors = @([regex]::Matches($Exprs, ('\b{0}\{{(?<sel>[^}}]*)\}}' -f [regex]::Escape($Metric))) | ForEach-Object { $_.Groups['sel'].Value })
    foreach ($selector in $selectors) {
        foreach ($m in [regex]::Matches($selector, ('\b{0}\s*(?<op>=~|!~|!=|=)\s*"(?<v>[^"]*)"' -f [regex]::Escape($Label)))) {
            $op = $m.Groups['op'].Value
            $value = $m.Groups['v'].Value
            $matcher = '{0}{{{1}{2}"{3}"}}' -f $Metric, $Label, $op, $value
            $allowedText = $Allowed -join ' | '
            if ($op -in @('=', '!=') -or $value -match '^[a-z0-9_]+(\|[a-z0-9_]+)*$') {
                foreach ($literal in ($value -split '\|')) {
                    Assert-True -Condition ($Allowed -ccontains $literal) -Because ('{0}:取值 {1} 必须是 {2} 定义的常量之一({3})' -f $matcher, $literal, $Source, $allowedText)
                }
            }
            else {
                $hits = @($Allowed | Where-Object { $_ -cmatch ('^(?:' + $value + ')$') })
                Assert-True -Condition ($hits.Count -gt 0) -Because ('{0}:正则至少要匹配到 {1} 的一个取值({2})' -f $matcher, $Source, $allowedText)
            }
        }
    }
}

Test-Case '告警 data-service-route-alerts.yaml:PrometheusRule 形状、interval 30s、每条规则有 severity / summary / description / for;规则名单钉死;指标名与标签取值从 Go 源码核对' {
    $path = 'deploy/k8s/data-service-route-alerts.yaml'
    $text = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) $path)) -replace "`r`n", "`n"
    Assert-Match -Text $text -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule(与 owner-epoch-alerts.yaml 同一安装方式)'
    $intervals = @([regex]::Matches($text, '(?m)^      interval:[ ]*(\S+)[ ]*$') | ForEach-Object { $_.Groups[1].Value } | Sort-Object -Unique)
    Assert-Equal -Expected '30s' -Actual ($intervals -join ',') -Because '每个组 interval: 30s'
    $alertNames = @([regex]::Matches($text, '(?m)^        - alert:[ ]*(\S+)[ ]*$') | ForEach-Object { $_.Groups[1].Value })
    $expectedAlerts = @('DataServiceMergedZoneRefreshFailing', 'DataServiceRouteReadErrors', 'DataServiceRouteRegisterFailures',
        'GuildMergedZoneRefreshFailing', 'MatchMergedZoneRefreshFailing', 'TradeMergedZoneRefreshFailing' | Sort-Object)
    Assert-Equal -Expected ($expectedAlerts -join ',') -Actual (@($alertNames | Sort-Object) -join ',') -Because '路由只在全局库之后,副本、就绪、发布、对账类规则全部删除;合服映射刷新四个服务各一条'
    $rules = @(($text -split '(?m)^        - alert:') | Select-Object -Skip 1)
    Assert-Equal -Expected $alertNames.Count -Actual $rules.Count -Because '按 - alert: 切出的规则块数等于告警数'
    foreach ($rule in $rules) {
        $ruleName = ($rule -split "`n")[0].Trim()
        Assert-Match -Text $rule -Pattern '(?m)^            severity:[ ]*(critical|warning|info)[ ]*$' -Because "$ruleName 要有 severity(critical / warning / info)"
        Assert-Match -Text $rule -Pattern '(?m)^            summary:' -Because "$ruleName 要有 summary"
        Assert-Match -Text $rule -Pattern '(?m)^            description:' -Because "$ruleName 要有 description"
        Assert-Match -Text $rule -Pattern '(?m)^          for:[ ]*\d+[ms][ ]*$' -Because "$ruleName 要写 for"
    }
    # 指标名从源码拼全名(不手写名单):data_service / match 读 metrics 包的 subsystem + Name;guild、trade 的刷新指标写在 svc 包里,单独核。
    $registered = @(Get-GoSubsystemMetricNames -RelativeDir 'go/data_service/internal/metrics') + @(Get-GoSubsystemMetricNames -RelativeDir 'go/match/internal/metrics')
    $guildSource = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/guild/internal/svc/merged_zones.go'))
    Assert-Match -Text $guildSource -Pattern '(?s)Namespace:\s*"guild",\s*Subsystem:\s*"merged_zone",\s*Name:\s*"refresh_total"' -Because 'guild 的指标全名是 guild_merged_zone_refresh_total(告警引用它,改名后告警静默失效)'
    $registered += 'guild_merged_zone_refresh_total'
    $tradeSource = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/trade/internal/svc/servicecontext.go'))
    Assert-Match -Text $tradeSource -Pattern '(?s)Subsystem:\s*"trade",\s*Name:\s*"merged_zone_refresh_total"' -Because 'trade 的指标全名是 trade_merged_zone_refresh_total(告警引用它,改名后告警静默失效)'
    $registered += 'trade_merged_zone_refresh_total'
    $exprs = Get-AlertExprText -Text $text
    $referenced = @([regex]::Matches($exprs, '\b(?:data_service|db|guild|trade|match)_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-True -Condition ($referenced.Count -ge 6) -Because "正则失配时这条先红(实际 $($referenced -join ','))"
    foreach ($metric in $referenced) {
        Assert-True -Condition ($registered -contains $metric) -Because "表达式里的 $metric 必须由代码注册(名字逐字一致,改名后告警会静默失效)"
    }
    # 标签取值从常量核对(写错取值的表达式不报错、只会永远不响)。
    $dsMetrics = 'go/data_service/internal/metrics/metrics.go'
    foreach ($check in @(
            @{ Metric = 'data_service_route_register_total'; Label = 'outcome'; Path = $dsMetrics; Prefix = 'RouteRegister' }
            @{ Metric = 'data_service_route_read_total'; Label = 'result'; Path = $dsMetrics; Prefix = 'RouteReadResult' }
            @{ Metric = 'data_service_route_read_total'; Label = 'path'; Path = $dsMetrics; Prefix = 'RouteReadPath' }
            @{ Metric = 'data_service_merged_zone_refresh_total'; Label = 'result'; Path = $dsMetrics; Prefix = 'MergedZoneRefresh' }
            @{ Metric = 'match_merged_zone_refresh_total'; Label = 'result'; Path = 'go/match/internal/metrics/metrics.go'; Prefix = 'MergedZoneRefresh' }
        )) {
        Assert-AlertLabelValues -Exprs $exprs -Metric $check.Metric -Label $check.Label -Allowed (Get-GoPrefixedStringConsts -RelativePath $check.Path -Prefix $check.Prefix) -Source "$($check.Path) 的 $($check.Prefix)*"
    }
    Assert-AlertLabelValues -Exprs $exprs -Metric 'guild_merged_zone_refresh_total' -Label 'result' -Allowed @(Get-GoPrefixedStringConsts -RelativePath 'go/guild/internal/svc/merged_zones.go' -Prefix 'mergedZoneRefresh') -Source 'go/guild/internal/svc/merged_zones.go 的 mergedZoneRefresh*'
    Assert-AlertLabelValues -Exprs $exprs -Metric 'trade_merged_zone_refresh_total' -Label 'result' -Allowed @('ok', 'error') -Source 'go/trade/internal/svc/servicecontext.go 的 ResultOK / ResultError'
    Assert-Match -Text $tradeSource -Pattern '(?m)^\s*ResultOK\s*=\s*"ok"' -Because 'trade 的 result 取值 ok 来自 ResultOK'
    Assert-Match -Text $tradeSource -Pattern '(?m)^\s*ResultError\s*=\s*"error"' -Because 'trade 的 result 取值 error 来自 ResultError'
    foreach ($check in @(
            @{ Rule = 'DataServiceRouteReadErrors'; Pattern = 'data_service_route_read_total\{result="error"\}' }
            @{ Rule = 'DataServiceRouteRegisterFailures'; Pattern = 'data_service_route_register_total\{outcome="store_error"\}' }
            @{ Rule = 'GuildMergedZoneRefreshFailing'; Pattern = 'guild_merged_zone_refresh_total\{result="error"\}' }
            @{ Rule = 'TradeMergedZoneRefreshFailing'; Pattern = 'trade_merged_zone_refresh_total\{result="error"\}' }
            @{ Rule = 'MatchMergedZoneRefreshFailing'; Pattern = 'match_merged_zone_refresh_total\{result="error"\}' }
        )) {
        $body = $rules | Where-Object { $_ -match ('^\s*' + $check.Rule + '\b') }
        Assert-Match -Text $body -Pattern $check.Pattern -Because "$($check.Rule) 的选择器"
    }
    Assert-Match -Text $text -Pattern 'ServiceMonitor' -Because '文件头写明抓取前提:这些服务只有 Prometheus 注解、没有 ServiceMonitor'
}

Test-Case '存盘告警 player-store-alerts.yaml:PrometheusRule 形状、每条规则有 severity / summary / description / for;指标名由 go/db 源码注册;result 取值只能是 proto 枚举名或 go/db 的三个常量;提交失败和被拒的规则选择器钉死' {
    # 设计 docs/design/player-save-direct-commit.md。写错取值的表达式不报错,只会永远不响。
    $text = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/player-store-alerts.yaml')) -replace "`r`n", "`n"
    Assert-Match -Text $text -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule(与 owner-epoch-alerts.yaml 同一安装方式)'
    $intervals = @([regex]::Matches($text, '(?m)^      interval:[ ]*(\S+)[ ]*$') | ForEach-Object { $_.Groups[1].Value } | Sort-Object -Unique)
    Assert-Equal -Expected '30s' -Actual ($intervals -join ',') -Because '每个组 interval: 30s'
    $alertNames = @([regex]::Matches($text, '(?m)^        - alert:[ ]*(\S+)[ ]*$') | ForEach-Object { $_.Groups[1].Value })
    foreach ($name in @('DbPlayerStoreCommitFailures', 'DbPlayerStoreCallerDenied', 'DbPlayerStorePayloadRejected', 'DbPlayerStoreSchemaMismatch', 'DbPlayerStoreWriterRejected', 'DbPlayerStoreLatencyHigh')) {
        Assert-True -Condition ($alertNames -contains $name) -Because "存盘告警 $name 必须在"
    }
    Assert-Equal -Expected $alertNames.Count -Actual (@($alertNames | Sort-Object -Unique).Count) -Because '告警名不重复'
    $rules = @(($text -split '(?m)^        - alert:') | Select-Object -Skip 1)
    Assert-Equal -Expected $alertNames.Count -Actual $rules.Count -Because '按 - alert: 切出的规则块数等于告警数'
    foreach ($rule in $rules) {
        $ruleName = ($rule -split "`n")[0].Trim()
        Assert-Match -Text $rule -Pattern '(?m)^            severity:[ ]*(critical|warning|info)[ ]*$' -Because "$ruleName 要有 severity(critical / warning / info)"
        Assert-Match -Text $rule -Pattern '(?m)^            summary:' -Because "$ruleName 要有 summary"
        Assert-Match -Text $rule -Pattern '(?m)^            description:' -Because "$ruleName 要有 description"
        Assert-Match -Text $rule -Pattern '(?m)^          for:[ ]*\d+[ms][ ]*$' -Because "$ruleName 要写 for"
    }

    $registered = @(Get-GoSubsystemMetricNames -RelativeDir 'go/db/internal/metrics')
    $exprs = Get-AlertExprText -Text $text
    # 直方图的 _bucket 序列是 client_golang 按 Name 派生的,核对时还原成注册名。
    $referenced = @([regex]::Matches($exprs, '\bdb_[a-z0-9_]+') | ForEach-Object { $_.Value -replace '_bucket$', '' } | Sort-Object -Unique)
    foreach ($metric in @('db_player_store_requests_total', 'db_player_store_seconds')) {
        Assert-True -Condition ($referenced -contains $metric) -Because "夹具前提:表达式里引用 $metric"
    }
    foreach ($metric in $referenced) {
        Assert-True -Condition ($registered -contains $metric) -Because "表达式里的 $metric 必须由 go/db 的 metrics 包注册(名字逐字一致,改名后告警会静默失效)"
    }
    $proto = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'proto/player_store/player_store.proto'))
    $enumNames = @([regex]::Matches($proto, '(?m)^\s*((?:SAVE_PLAYER|LOAD_AND_CLAIM)_[A-Z_]+)\s*=') | ForEach-Object { $_.Groups[1].Value })
    Assert-True -Condition ($enumNames -contains 'SAVE_PLAYER_STALE_OWNER') -Because '夹具前提:能从 proto 读到结果枚举'
    $dbMetrics = 'go/db/internal/metrics/metrics.go'
    $allowed = @($enumNames) + @(Get-GoPrefixedStringConsts -RelativePath $dbMetrics -Prefix 'PlayerStore')
    # Assert-AlertLabelValues 把全小写的 a|b 当字面量逐个核对,大写枚举名走正则分支(只要求匹配到一个),这里逐个核对。
    foreach ($m in [regex]::Matches($exprs, 'db_player_store_requests_total\{(?<sel>[^}]*)\}')) {
        foreach ($r in [regex]::Matches($m.Groups['sel'].Value, '\bresult\s*(?:=~|=)\s*"(?<v>[^"]*)"')) {
            foreach ($literal in ($r.Groups['v'].Value -split '\|')) {
                Assert-True -Condition ($allowed -ccontains $literal) -Because "result 取值 $literal 必须是 player_store.proto 的枚举名或 $dbMetrics 的 PlayerStore 常量"
            }
        }
        foreach ($o in [regex]::Matches($m.Groups['sel'].Value, '\bop\s*(?:=~|=)\s*"(?<v>[^"]*)"')) {
            foreach ($literal in ($o.Groups['v'].Value -split '\|')) {
                Assert-True -Condition (@('save', 'claim') -ccontains $literal) -Because "op 取值 $literal 必须是 save 或 claim"
            }
        }
    }

    $ruleOf = { param([string]$Name) $rules | Where-Object { $_ -match ('^\s*' + $Name + '\b') } }
    foreach ($check in @(
            @{ Rule = 'DbPlayerStoreCommitFailures'; Pattern = 'result=~"unavailable\|unknown_outcome"'; Severity = 'critical' }
            @{ Rule = 'DbPlayerStoreCallerDenied'; Pattern = 'result="denied"'; Severity = 'critical' }
            @{ Rule = 'DbPlayerStorePayloadRejected'; Pattern = 'result=~"SAVE_PLAYER_TOO_LARGE\|SAVE_PLAYER_INVALID"'; Severity = 'critical' }
            @{ Rule = 'DbPlayerStoreSchemaMismatch'; Pattern = 'SAVE_PLAYER_SCHEMA_REGRESSED\|SAVE_PLAYER_SCHEMA_TOO_NEW\|LOAD_AND_CLAIM_SCHEMA_TOO_NEW'; Severity = 'critical' }
            @{ Rule = 'DbPlayerStoreWriterRejected'; Pattern = 'SAVE_PLAYER_STALE_OWNER\|SAVE_PLAYER_NOT_HOLDER\|SAVE_PLAYER_UNCLAIMED\|SAVE_PLAYER_NO_OWNER'; Severity = 'warning' }
        )) {
        $body = & $ruleOf $check.Rule
        Assert-Match -Text $body -Pattern $check.Pattern -Because "$($check.Rule) 的选择器"
        Assert-Match -Text $body -Pattern ('(?m)^            severity:[ ]*' + $check.Severity + '[ ]*$') -Because "$($check.Rule) 的级别是 $($check.Severity)"
    }
    # scene 侧那一条(第一轮数据审计 §4 第 2 条:超过传输上限的存盘 scene 发送前就拒掉,go/db 看不见):
    # 指标名由 scene 的 Prometheus 采集器注册,result 取值只能是 player_store_refused_stats::kCounterNames,改名会让告警静默失效。
    $sceneRule = & $ruleOf 'ScenePlayerStoreSaveRefused'
    Assert-Match -Text $sceneRule -Pattern 'increase\(scene_player_store_save_refused_total\[' -Because 'ScenePlayerStoreSaveRefused 选 scene 的拒存计数'
    Assert-Match -Text $sceneRule -Pattern '(?m)^            severity:[ ]*critical[ ]*$' -Because 'ScenePlayerStoreSaveRefused 是 critical(这名玩家的进度在丢)'
    $sceneCollector = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'cpp/libs/services/scene/player/system/player_ownership_metrics.cpp'))
    Assert-Match -Text $sceneCollector -Pattern 'BeginFamily\("scene_player_store_save_refused_total"' -Because 'scene_player_store_save_refused_total 必须由 player_ownership_metrics.cpp 注册(名字逐字一致)'
    $lifecycleHeader = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'cpp/libs/services/scene/player/system/player_lifecycle.h'))
    $refusedNames = [regex]::Match($lifecycleHeader, '(?s)namespace player_store_refused_stats.*?kCounterNames\[\]\s*=\s*\{(?<b>[^}]*)\}')
    Assert-True -Condition $refusedNames.Success -Because '夹具前提:能从 player_lifecycle.h 读到 player_store_refused_stats::kCounterNames'
    $sceneResults = @([regex]::Matches($refusedNames.Groups['b'].Value, '"(?<v>[a-z_]+)"') | ForEach-Object { $_.Groups['v'].Value })
    Assert-True -Condition ($sceneResults -ccontains 'too_large') -Because '夹具前提:kCounterNames 里有 too_large'
    foreach ($m in [regex]::Matches($exprs, 'scene_player_store_save_refused_total\{(?<sel>[^}]*)\}')) {
        foreach ($r in [regex]::Matches($m.Groups['sel'].Value, '\bresult\s*(?:=~|=)\s*"(?<v>[^"]*)"')) {
            foreach ($literal in ($r.Groups['v'].Value -split '\|')) {
                Assert-True -Condition ($sceneResults -ccontains $literal) -Because "scene 的 result 取值 $literal 必须是 player_store_refused_stats::kCounterNames 之一"
            }
        }
    }
    # scene 侧认领时存盘序号下限没被 go/db 照办(player-save-direct-commit.md §3.1):go/db 比 scene 旧,保护没生效、已提交的数据不丢。
    # 指标名是日志标签 metric=player_store_claim_save_seq_floor_ignored 加前缀 scene_、后缀 _total,由 player_ownership_metrics.cpp 注册、
    # player_store_claim_stats.h 计数;改名会让告警静默失效。
    $floorRule = & $ruleOf 'ScenePlayerStoreClaimFloorIgnored'
    Assert-Match -Text $floorRule -Pattern 'increase\(scene_player_store_claim_save_seq_floor_ignored_total\[' -Because 'ScenePlayerStoreClaimFloorIgnored 选 scene 的认领下限被忽略计数'
    Assert-Match -Text $floorRule -Pattern '(?m)^            severity:[ ]*warning[ ]*$' -Because 'ScenePlayerStoreClaimFloorIgnored 是 warning(已提交的数据不丢,升级 go/db 即可)'
    Assert-Match -Text $sceneCollector -Pattern 'BeginFamily\("scene_player_store_claim_save_seq_floor_ignored_total"' -Because 'scene_player_store_claim_save_seq_floor_ignored_total 必须由 player_ownership_metrics.cpp 注册(名字逐字一致)'
    Assert-Match -Text $sceneCollector -Pattern 'player_store_claim_stats::ReadSaveSeqFloorIgnored\(\)' -Because '导出的是 player_store_claim_stats 的计数'
    $storeClient = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'cpp/libs/services/scene/player/system/player_store_client.cpp'))
    Assert-Match -Text $storeClient -Pattern 'player_store_claim_stats::IncSaveSeqFloorIgnored\(\);' -Because '存盘状态机在认领成功而 go/db 没按下限抬序号时计数'
    # 序列要预建,否则「从无到 1」的第一次 increase 抓不到。预建写在 go/db 启动路径上。
    Assert-Match -Text ([IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/db/internal/playerstore/server.go'))) -Pattern 'metrics\.PrimePlayerStore\(' -Because 'NewServer 要预建 db_player_store_requests_total 的全部取值'
}

Test-Case '落点告警 player-placement-alerts.yaml:PrometheusRule 形状;设计 §13 要求且指标还在的规则都在;指标名与 result 取值都由 go/db 源码定义;两条规则都带「新序列」分支' {
    # 设计 docs/design/player-storage-placement.md §13 / §14。db_placement_guard_total 随旧存盘路径删除,按它写的四条规则一并删了;
    # scene_manager 的 home_zone_merging 随合服围栏删除,规则同样删了。
    $text = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/player-placement-alerts.yaml')) -replace "`r`n", "`n"
    Assert-Match -Text $text -Pattern '(?m)^kind:[ ]*PrometheusRule[ ]*$' -Because '必须是 PrometheusRule(与 owner-epoch-alerts.yaml 同一安装方式)'
    $intervals = @([regex]::Matches($text, '(?m)^      interval:[ ]*(\S+)[ ]*$') | ForEach-Object { $_.Groups[1].Value } | Sort-Object -Unique)
    Assert-Equal -Expected '30s' -Actual ($intervals -join ',') -Because '每个组 interval: 30s'
    $alertNames = @([regex]::Matches($text, '(?m)^        - alert:[ ]*(\S+)[ ]*$') | ForEach-Object { $_.Groups[1].Value })
    foreach ($name in @('DbPlacementStoreRejected', 'DbPlacementStoreOpenErrors')) {
        Assert-True -Condition ($alertNames -contains $name) -Because "设计 §13 / §14 要求的告警 $name 必须在"
    }
    Assert-Equal -Expected $alertNames.Count -Actual (@($alertNames | Sort-Object -Unique).Count) -Because '告警名不重复'
    $rules = @(($text -split '(?m)^        - alert:') | Select-Object -Skip 1)
    Assert-Equal -Expected $alertNames.Count -Actual $rules.Count -Because '按 - alert: 切出的规则块数等于告警数'
    foreach ($rule in $rules) {
        $ruleName = ($rule -split "`n")[0].Trim()
        Assert-Match -Text $rule -Pattern '(?m)^            severity:[ ]*(critical|warning|info)[ ]*$' -Because "$ruleName 要有 severity(critical / warning / info)"
        Assert-Match -Text $rule -Pattern '(?m)^            summary:' -Because "$ruleName 要有 summary"
        Assert-Match -Text $rule -Pattern '(?m)^            description:' -Because "$ruleName 要有 description"
        Assert-Match -Text $rule -Pattern '(?m)^          for:[ ]*\d+[ms][ ]*$' -Because "$ruleName 要写 for"
    }
    # 同名告警在 Alertmanager 里按 alertname 分组,会与别的文件的规则混在一起、互相掩盖:落点规则名不得与相邻几份告警文件重名。
    foreach ($other in @('deploy/k8s/scene-manager-alerts.yaml', 'deploy/k8s/data-service-route-alerts.yaml')) {
        $otherText = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) $other)) -replace "`r`n", "`n"
        $otherNames = @([regex]::Matches($otherText, '(?m)^\s+- alert:[ ]*(\S+)[ ]*$') | ForEach-Object { $_.Groups[1].Value })
        foreach ($name in $alertNames) {
            Assert-True -Condition (-not ($otherNames -contains $name)) -Because "落点告警 $name 不得与 $other 里的规则重名"
        }
    }

    # 指标名从源码拼全名(go/db 的 metrics 包),逐个核对表达式引用的名字。
    $registered = @(Get-GoSubsystemMetricNames -RelativeDir 'go/db/internal/metrics')
    $exprs = Get-AlertExprText -Text $text
    $referenced = @([regex]::Matches($exprs, '\bdb_[a-z0-9_]+') | ForEach-Object { $_.Value } | Sort-Object -Unique)
    Assert-True -Condition ($referenced -contains 'db_placement_store_open_total') -Because '夹具前提:表达式里引用 db_placement_store_open_total'
    foreach ($metric in $referenced) {
        Assert-True -Condition ($registered -contains $metric) -Because "表达式里的 $metric 必须由 go/db 的 metrics 包注册(名字逐字一致,改名后告警会静默失效)"
    }
    $dbMetrics = 'go/db/internal/metrics/metrics.go'
    Assert-AlertLabelValues -Exprs $exprs -Metric 'db_placement_store_open_total' -Label 'result' -Allowed (Get-GoPrefixedStringConsts -RelativePath $dbMetrics -Prefix 'StoreOpen') -Source "$dbMetrics 的 StoreOpen*"

    # 规则口径(评审 B3-4 定的选择器)。
    $ruleOf = { param([string]$Name) $rules | Where-Object { $_ -match ('^\s*' + $Name + '\b') } }
    foreach ($check in @(
            @{ Rule = 'DbPlacementStoreRejected'; Pattern = 'db_placement_store_open_total\{result="rejected"\}'; Severity = 'critical' }
            @{ Rule = 'DbPlacementStoreOpenErrors'; Pattern = 'db_placement_store_open_total\{result="error"\}'; Severity = 'warning' }
        )) {
        $body = & $ruleOf $check.Rule
        Assert-Match -Text $body -Pattern $check.Pattern -Because "$($check.Rule) 的选择器"
        Assert-Match -Text $body -Pattern ('(?m)^            severity:[ ]*' + $check.Severity + '[ ]*$') -Because "$($check.Rule) 的级别是 $($check.Severity)"
    }
    # 出现即报的两条要有 `unless … offset 10m` 第二支(带 > 0),漏掉「从无到 1」的第一次就是漏报。
    foreach ($name in @('DbPlacementStoreRejected', 'DbPlacementStoreOpenErrors')) {
        $body = & $ruleOf $name
        Assert-Match -Text $body -Pattern '(?s)\bor\b.*\bunless\b[^\n]*\boffset 10m\b.*\)\s*>\s*0' -Because "$name 要用 unless … offset 10m 把 10 分钟内新出现的序列也算进来,并以 > 0 过滤(以后预置 0 时不误报)"
    }
}

# ─────────────────────────────────────────────────────────────────
# B0-4 部署侧(2026-10-20):NODE_OPEN_FILE_LIMIT_MODE 接线、C++ Deployment 的 maxUnavailable 0、-WaitReady 失败时捞拒启行
# ─────────────────────────────────────────────────────────────────
# 进程侧是 cpp/libs/engine/core/node/system/node/open_file_limit.h:软限抬到硬限后仍不够就缺省拒启,NODE_OPEN_FILE_LIMIT_MODE=warn 豁免
# (负责人 2026-10-17 拍板)。生成侧钉住:不传参数时五套 C++ 模板一个字都不写;给了值就写进本次部署的全部 C++ 工作负载,
# 每个只写一次、值原样小写;大写或拼错在入口就拒(C++ 只认小写,大写会被进程静默当成 enforce)。五套模板 = 本脚本的
# Deployment(gate / scene / battle)与 scene Fleet,加 lib 的 gate StatefulSet / battle Fleet / battle hostPort Deployment ——
# 只改其中几套正是本仓踩过的坑。默认值复用上文的 $devOut / $agonesOut / $zoneRedisEntryRun / $battleInfraRun / $battleZoneRedisFleetRun。
$OpenFileLimitEnvName = 'NODE_OPEN_FILE_LIMIT_MODE'
$oflZoneWarnRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-NodeOpenFileLimitMode', 'warn'))
$oflZoneEntryEnforceRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-SceneOrchestrator', 'agones',
    '-ClientEntryMode', 'external', '-GateServiceType', 'NodePort', '-GateNodePortBase', '30000', '-ClientPublicHost', '127.0.0.1', '-NodeOpenFileLimitMode', 'enforce'))
$oflBattleWarnRun = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-NodeOpenFileLimitMode', 'warn')) -Env $BattleTestEnv
# external + 缺省 -BattleOrchestrator deployment = battle 的 hostPort 形态(lib New-BattleHostPortDeploymentYaml)。
$oflBattleHostPortWarnRun = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-ClientEntryMode', 'external', '-NodeOpenFileLimitMode', 'warn')) -Env $BattleTestEnv
$oflBattleFleetEnforceRun = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-BattleOrchestrator', 'agones', '-ClientEntryMode', 'external',
    '-ClientPublicHost', '127.0.0.1', '-NodeOpenFileLimitMode', 'enforce')) -Env $BattleTestEnv

# DryRun 输出里的 C++ 工作负载块:只有 C++ 模板挂 /app/bin/etc(Go / Java 清单与 infra 都不挂)。返回 { Key = kind/name; Block }。
function Get-CppWorkloadBlocks {
    param([Parameter(Mandatory = $true)][AllowEmptyString()][string]$Output)
    foreach ($block in (Get-ManifestBlocks -Output $Output)) {
        if ($block -notmatch 'mountPath: /app/bin/etc') { continue }
        $kind = [regex]::Match($block, '(?m)^kind:[ ]*(?<v>\S+)[ ]*$').Groups['v'].Value
        $name = [regex]::Match($block, '(?m)^  name:[ ]*(?<v>\S+)[ ]*$').Groups['v'].Value
        [pscustomobject]@{ Key = "$kind/$name"; Block = $block }
    }
}

# 工作负载里 NODE_OPEN_FILE_LIMIT_MODE 的取值:没有返回 $null;必须按「- name / value」成对写出且最多一处,否则 throw
# (重复的 env 键以哪条为准不该交给 kubelet;只写名字不写值会被当成空串,进程按 enforce)。
function Get-OpenFileLimitModeEnvValue {
    param(
        [Parameter(Mandatory = $true)][string]$Block,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $pairs = [regex]::Matches($Block, '(?m)^[ ]+- name: ' + $OpenFileLimitEnvName + '[ ]*\n[ ]+value: "(?<v>[^"\n]*)"[ ]*$')
    $mentions = [regex]::Matches($Block, [regex]::Escape($OpenFileLimitEnvName)).Count
    if ($mentions -ne $pairs.Count) { throw "${Label}:$OpenFileLimitEnvName 出现 $mentions 处,按「- name / value」成对写出的只有 $($pairs.Count) 处" }
    if ($pairs.Count -gt 1) { throw "${Label}:$OpenFileLimitEnvName 应最多写一处,实际 $($pairs.Count) 处" }
    if ($pairs.Count -eq 0) { return $null }
    return $pairs[0].Groups['v'].Value
}

# 一次 DryRun 的全部 C++ 工作负载都带(或都不带)这个变量、取值一致,并且恰好覆盖预期的那几套模板。
function Assert-OpenFileLimitModeRendered {
    param(
        [Parameter(Mandatory = $true)]$Run,
        [Parameter(Mandatory = $true)][string]$Label,
        [Parameter(Mandatory = $true)][string[]]$ExpectedWorkloads,
        [AllowNull()][string]$ExpectedValue
    )
    Assert-Equal -Expected 0 -Actual $Run.ExitCode -Because "${Label}:DryRun 应当成功。输出: $($Run.Output)"
    $workloads = @(Get-CppWorkloadBlocks -Output $Run.Output)
    Assert-Equal -Expected ((@($ExpectedWorkloads) | Sort-Object) -join ',') -Actual ((@($workloads | ForEach-Object { $_.Key }) | Sort-Object -Unique) -join ',') -Because "${Label}:这次 DryRun 要覆盖的 C++ 模板(夹具前提)"
    foreach ($workload in $workloads) {
        $actual = Get-OpenFileLimitModeEnvValue -Block $workload.Block -Label "$Label $($workload.Key)"
        if ([string]::IsNullOrEmpty($ExpectedValue)) {
            Assert-True -Condition ($null -eq $actual) -Because "${Label} $($workload.Key):不传 -NodeOpenFileLimitMode 时不得写 $OpenFileLimitEnvName(进程按 enforce,模板与引入开关之前逐字相同)"
        }
        else {
            Assert-True -Condition ($actual -ceq $ExpectedValue) -Because "${Label} $($workload.Key):$OpenFileLimitEnvName 必须原样写成 '$ExpectedValue'(实际 '$actual');漏了这一套模板,运维以为全开了豁免,这一种形态仍会拒启"
        }
    }
    foreach ($block in (Get-ManifestBlocks -Output $Run.Output)) {
        if ($block -match 'mountPath: /app/bin/etc') { continue }
        Assert-NotMatch -Text $block -Pattern $OpenFileLimitEnvName -Because "${Label}:只有 C++ 进程读这个变量,其它工作负载不写"
    }
}

Test-Case 'B0-4:不传 -NodeOpenFileLimitMode 时五套 C++ 模板都不写 NODE_OPEN_FILE_LIMIT_MODE,也不打豁免告警' {
    foreach ($case in @(
        @{ Label = 'zone-up 缺省'; Run = $devRun; Expected = @('Deployment/gate', 'Deployment/scene') }
        @{ Label = 'zone-up Agones scene'; Run = $agonesRun; Expected = @('Deployment/gate', 'Fleet/scene') }
        @{ Label = 'zone-up external gate + Agones scene'; Run = $zoneRedisEntryRun; Expected = @('StatefulSet/gate', 'Fleet/scene') }
        @{ Label = 'infra-up battle Deployment'; Run = $battleInfraRun; Expected = @('Deployment/battle') }
        @{ Label = 'infra-up battle Agones Fleet'; Run = $battleZoneRedisFleetRun; Expected = @('Fleet/battle') }
    )) {
        Assert-OpenFileLimitModeRendered -Run $case.Run -Label $case.Label -ExpectedWorkloads $case.Expected -ExpectedValue $null
        Assert-NotMatch -Text $case.Run.Output -Pattern '-NodeOpenFileLimitMode warn:' -Because "$($case.Label):没开豁免就不该打豁免告警"
    }
}

Test-Case 'B0-4:-NodeOpenFileLimitMode warn / enforce 写进本次部署的全部 C++ 工作负载(五套模板),每个恰好一次、取值原样;只有 warn 打告警' {
    foreach ($case in @(
        @{ Label = 'zone-up warn'; Run = $oflZoneWarnRun; Expected = @('Deployment/gate', 'Deployment/scene'); Value = 'warn' }
        @{ Label = 'zone-up external gate + Agones scene enforce'; Run = $oflZoneEntryEnforceRun; Expected = @('StatefulSet/gate', 'Fleet/scene'); Value = 'enforce' }
        @{ Label = 'infra-up battle Deployment warn'; Run = $oflBattleWarnRun; Expected = @('Deployment/battle'); Value = 'warn' }
        @{ Label = 'infra-up battle hostPort warn'; Run = $oflBattleHostPortWarnRun; Expected = @('Deployment/battle'); Value = 'warn' }
        @{ Label = 'infra-up battle Agones Fleet enforce'; Run = $oflBattleFleetEnforceRun; Expected = @('Fleet/battle'); Value = 'enforce' }
    )) {
        Assert-OpenFileLimitModeRendered -Run $case.Run -Label $case.Label -ExpectedWorkloads $case.Expected -ExpectedValue $case.Value
        if ($case.Value -ceq 'warn') {
            Assert-Match -Text $case.Run.Output -Pattern '-NodeOpenFileLimitMode warn:' -Because "$($case.Label):warn 只作短时应急,每次部署都要打一行告警,免得被当成常态配置"
        }
        else {
            Assert-NotMatch -Text $case.Run.Output -Pattern '-NodeOpenFileLimitMode warn:' -Because "$($case.Label):enforce 不是豁免,不打豁免告警"
        }
    }
    $hostPort = Select-CppWorkloadBlock -Output $oflBattleHostPortWarnRun.Output -Kind 'Deployment' -Name 'battle' -Label 'infra-up battle hostPort warn'
    Assert-Match -Text $hostPort -Pattern 'hostPort: 20000' -Because '夹具前提:external + deployment 渲染的是 hostPort 形态,不是 New-NodeDeploymentYaml 的 battle'
}

Test-Case '负向:-NodeOpenFileLimitMode 只收小写 enforce / warn,大写与其它值在入口被拒、先于任何资源变更' {
    foreach ($bad in @('WARN', 'off')) {
        $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-NodeOpenFileLimitMode', $bad))
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "'$bad' 必须在脚本入口被拒:C++ 只认小写 enforce / warn,其余值按 enforce 处理,原样写进 env 等于运维以为开了豁免、进程照样拒启"
        Assert-Match -Text $run.Output -Pattern 'NodeOpenFileLimitMode' -Because '不能把其他执行错误误判为参数校验成功'
        Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl' -Because '参数校验必须先于任何资源变更'
    }
}

# ─────────────────────────────────────────────────────────────────
# 连接准入覆盖变量(2026-11-20):-ConnectionAdmissionEnv 接线
# ─────────────────────────────────────────────────────────────────
# 进程侧是 gate connection_admission.h 与 battle battle_connection_admission.h 的 k*Env(写错拒启;名单与 C++ 一致由
# k8s_client_entry_contract.tests.ps1 核对)。生成侧钉住:不传时五套 C++ 模板一个都不写;给了就按角色分组 —— GATE_* 只进 gate
# (Deployment / external StatefulSet),BATTLE_* 只进 battle(Deployment / hostPort / Agones Fleet),scene 一个都不进;
# 每个只写一次、值原样、按契约名单顺序(与命令行先后无关);拼错在入口就拒。默认值复用上文的五次 DryRun。
$AdmissionEnvArg = 'GATE_SOURCE_BURST=40,BATTLE_PREAUTH_BUDGET=600,GATE_ACCEPT_RATE_PER_SECOND=2000,BATTLE_ACCEPT_BURST=300'
$AdmissionExpected = @{ gate = 'GATE_ACCEPT_RATE_PER_SECOND=2000,GATE_SOURCE_BURST=40'; battle = 'BATTLE_ACCEPT_BURST=300,BATTLE_PREAUTH_BUDGET=600'; scene = '' }
$AdmissionNone = @{ gate = ''; battle = ''; scene = '' }
$admZoneRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-ConnectionAdmissionEnv', $AdmissionEnvArg))
$admZoneEntryRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-SceneOrchestrator', 'agones',
    '-ClientEntryMode', 'external', '-GateServiceType', 'NodePort', '-GateNodePortBase', '30000', '-ClientPublicHost', '127.0.0.1', '-ConnectionAdmissionEnv', $AdmissionEnvArg))
$admBattleRun = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-ConnectionAdmissionEnv', $AdmissionEnvArg)) -Env $BattleTestEnv
$admBattleHostPortRun = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-ClientEntryMode', 'external', '-ConnectionAdmissionEnv', $AdmissionEnvArg)) -Env $BattleTestEnv
$admBattleFleetRun = Invoke-DeployDryRun -Arguments ($BattleInfraArgs + @('-BattleOrchestrator', 'agones', '-ClientEntryMode', 'external',
    '-ClientPublicHost', '127.0.0.1', '-ConnectionAdmissionEnv', $AdmissionEnvArg)) -Env $BattleTestEnv
$AdmissionEnvNamePattern = '(?:GATE|BATTLE)_(?:ACCEPT|PREAUTH|SOURCE)_[A-Z_]+'

# 工作负载里连接准入变量的「名字=值」,按出现顺序逗号拼接;名字出现的次数必须等于按「- name / value」成对写出的次数。
function Get-ConnectionAdmissionEnvPairs {
    param(
        [Parameter(Mandatory = $true)][string]$Block,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $pairs = [regex]::Matches($Block, '(?m)^[ ]+- name: (?<n>' + $AdmissionEnvNamePattern + ')[ ]*\n[ ]+value: "(?<v>[^"\n]*)"[ ]*$')
    $mentions = [regex]::Matches($Block, $AdmissionEnvNamePattern).Count
    if ($mentions -ne $pairs.Count) { throw "${Label}:连接准入变量出现 $mentions 处,按「- name / value」成对写出的只有 $($pairs.Count) 处" }
    return (@($pairs | ForEach-Object { '{0}={1}' -f $_.Groups['n'].Value, $_.Groups['v'].Value }) -join ',')
}

# 一次 DryRun 的每个 C++ 工作负载只带本角色那一组(-Expected:角色 → 期望的「名字=值」串,空串 = 一个都不写),
# 并且恰好覆盖预期的那几套模板;非 C++ 工作负载一个都不带。
function Assert-ConnectionAdmissionRendered {
    param(
        [Parameter(Mandatory = $true)]$Run,
        [Parameter(Mandatory = $true)][string]$Label,
        [Parameter(Mandatory = $true)][string[]]$ExpectedWorkloads,
        [Parameter(Mandatory = $true)][hashtable]$Expected
    )
    Assert-Equal -Expected 0 -Actual $Run.ExitCode -Because "${Label}:DryRun 应当成功。输出: $($Run.Output)"
    $workloads = @(Get-CppWorkloadBlocks -Output $Run.Output)
    Assert-Equal -Expected ((@($ExpectedWorkloads) | Sort-Object) -join ',') -Actual ((@($workloads | ForEach-Object { $_.Key }) | Sort-Object -Unique) -join ',') -Because "${Label}:这次 DryRun 要覆盖的 C++ 模板(夹具前提)"
    foreach ($workload in $workloads) {
        $role = $workload.Key.Split('/')[1]
        $actual = Get-ConnectionAdmissionEnvPairs -Block $workload.Block -Label "$Label $($workload.Key)"
        Assert-Equal -Expected ([string]$Expected[$role]) -Actual $actual -Because "${Label} $($workload.Key):只写本角色那一组、每个一次、值原样、按契约名单顺序(漏了这一套模板,运维以为改了阈值,这种形态仍按推导缺省跑)"
    }
    foreach ($block in (Get-ManifestBlocks -Output $Run.Output)) {
        if ($block -match 'mountPath: /app/bin/etc') { continue }
        Assert-NotMatch -Text $block -Pattern $AdmissionEnvNamePattern -Because "${Label}:只有 gate / battle 进程读这些变量,其它工作负载不写"
    }
}

Test-Case '连接准入:不传 -ConnectionAdmissionEnv 时五套 C++ 模板都不写准入变量,也不打覆盖提示' {
    foreach ($case in @(
        @{ Label = 'zone-up 缺省'; Run = $devRun; Expected = @('Deployment/gate', 'Deployment/scene') }
        @{ Label = 'zone-up external gate + Agones scene'; Run = $zoneRedisEntryRun; Expected = @('StatefulSet/gate', 'Fleet/scene') }
        @{ Label = 'infra-up battle Deployment'; Run = $battleInfraRun; Expected = @('Deployment/battle') }
        @{ Label = 'infra-up battle Agones Fleet'; Run = $battleZoneRedisFleetRun; Expected = @('Fleet/battle') }
    )) {
        Assert-ConnectionAdmissionRendered -Run $case.Run -Label $case.Label -ExpectedWorkloads $case.Expected -Expected $AdmissionNone
        Assert-NotMatch -Text $case.Run.Output -Pattern '\[connection-admission\]' -Because "$($case.Label):没给覆盖就不打覆盖提示"
    }
}

Test-Case '连接准入:-ConnectionAdmissionEnv 按角色分组写进五套 C++ 模板(gate 只有 GATE_*、battle 只有 BATTLE_*、scene 没有),顺序按契约名单;每次部署打出实际写进去的值' {
    foreach ($case in @(
        @{ Label = 'zone-up'; Run = $admZoneRun; Expected = @('Deployment/gate', 'Deployment/scene') }
        @{ Label = 'zone-up external gate + Agones scene'; Run = $admZoneEntryRun; Expected = @('StatefulSet/gate', 'Fleet/scene') }
        @{ Label = 'infra-up battle Deployment'; Run = $admBattleRun; Expected = @('Deployment/battle') }
        @{ Label = 'infra-up battle hostPort'; Run = $admBattleHostPortRun; Expected = @('Deployment/battle') }
        @{ Label = 'infra-up battle Agones Fleet'; Run = $admBattleFleetRun; Expected = @('Fleet/battle') }
    )) {
        Assert-ConnectionAdmissionRendered -Run $case.Run -Label $case.Label -ExpectedWorkloads $case.Expected -Expected $AdmissionExpected
        Assert-Match -Text $case.Run.Output -Pattern '\[connection-admission\] gate overrides: GATE_ACCEPT_RATE_PER_SECOND=2000, GATE_SOURCE_BURST=40 \(not sticky' -Because "$($case.Label):参数不粘滞,部署输出要看得出这次带了什么"
        Assert-Match -Text $case.Run.Output -Pattern '\[connection-admission\] battle overrides: BATTLE_ACCEPT_BURST=300, BATTLE_PREAUTH_BUDGET=600 \(not sticky' -Because "$($case.Label):两组都打"
    }
    $hostPort = Select-CppWorkloadBlock -Output $admBattleHostPortRun.Output -Kind 'Deployment' -Name 'battle' -Label 'infra-up battle hostPort'
    Assert-Match -Text $hostPort -Pattern 'hostPort: 20000' -Because '夹具前提:external + deployment 渲染的是 hostPort 形态,不是 New-NodeDeploymentYaml 的 battle'
}

Test-Case '负向:-ConnectionAdmissionEnv 拼错名字、值不是规范十进制正整数或同名给两次,在入口被拒、先于任何资源变更' {
    foreach ($bad in @('GATE_ACCEPT_RATE=2000', 'gate_accept_burst=10', 'GATE_ACCEPT_BURST=0', 'GATE_ACCEPT_BURST=010', 'GATE_ACCEPT_BURST=10,GATE_ACCEPT_BURST=20')) {
        $run = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SkipGoSvc', '-SkipJavaSvc', '-ConnectionAdmissionEnv', $bad))
        Assert-True -Condition ($run.ExitCode -ne 0) -Because "'$bad' 必须在脚本入口被拒:C++ 按原名 getenv,拼错的名字静默不生效,写错的值让 Pod 拒启"
        Assert-Match -Text $run.Output -Pattern 'ConnectionAdmissionEnv' -Because '不能把其他执行错误误判为参数校验成功'
        Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl' -Because '参数校验必须先于任何资源变更'
    }
}

# ─────────────────────────────────────────────────────────────────
# C++ 节点主容器的 resources.requests(2026-11-26,gate 准入设计 P1-5 / G11)
# ─────────────────────────────────────────────────────────────────
# 分档表只在 k8s_deploy.ps1 的 Get-CppNodeResourceRequests 一处:按 AST 取出来直接调,核三档 × 三个角色。DryRun 核五套模板都把本角色那一档
# 写进主容器,紧跟 imagePullPolicy、只有 requests(日志 sidecar 自己的 requests / limits 不算)。默认值复用上文的几次 DryRun。

# 主容器 resources 段的「cpu/memory」:必须恰好一处、紧跟 imagePullPolicy 且后面就是 workingDir(段里只有 requests,没有 limits),否则 throw。
function Get-CppMainContainerRequests {
    param(
        [Parameter(Mandatory = $true)][string]$Block,
        [Parameter(Mandatory = $true)][string]$Label
    )
    $found = [regex]::Matches($Block, '(?m)^(?<ind>[ ]+)imagePullPolicy: \S+[ ]*\n\k<ind>resources:\n\k<ind>  requests:\n\k<ind>    cpu: (?<cpu>\S+)\n\k<ind>    memory: (?<mem>\S+)\n\k<ind>workingDir: /app/bin[ ]*$')
    if ($found.Count -ne 1) { throw "${Label}:主容器紧跟 imagePullPolicy 的 resources 段应恰好一处、只有 requests,实际 $($found.Count) 处" }
    return '{0}/{1}' -f $found[0].Groups['cpu'].Value, $found[0].Groups['mem'].Value
}

Test-Case 'P1-5:Get-CppNodeResourceRequests 的分档表(dev / staging / prod × gate / battle / scene);认不出的角色在参数绑定处拒' {
    . ([scriptblock]::Create((Get-ToolScriptFunctionText -ScriptName 'k8s_deploy.ps1' -FunctionName 'Get-CppNodeResourceRequests')))
    $expected = @{
        dev     = @{ gate = '100m/128Mi'; battle = '100m/128Mi'; scene = '100m/256Mi' }
        staging = @{ gate = '1/512Mi'; battle = '1/512Mi'; scene = '1/1Gi' }
        prod    = @{ gate = '1/512Mi'; battle = '1/512Mi'; scene = '1/1Gi' }
    }
    foreach ($releaseProfileName in @('dev', 'staging', 'prod')) {
        # 被测函数按动态作用域读脚本参数 $ReleaseProfile,这里放进本作用域。
        $ReleaseProfile = $releaseProfileName
        foreach ($role in @('gate', 'battle', 'scene')) {
            $requests = Get-CppNodeResourceRequests -Role $role
            Assert-Equal -Expected $expected[$releaseProfileName][$role] -Actual ('{0}/{1}' -f $requests.Cpu, $requests.Memory) -Because "$releaseProfileName 档 $role 的 requests(取值与理由见函数注释)"
        }
    }
    $err = $null
    try { Get-CppNodeResourceRequests -Role 'scene-world' | Out-Null } catch { $err = $_.Exception.Message }
    Assert-True -Condition ($null -ne $err) -Because '认不出的角色必须拒绝:新加 C++ 工作负载要先在表里定值,不能静默不写 requests'
}

Test-Case 'P1-5:五套 C++ 模板的主容器都带本角色那一档的 resources.requests,紧跟 imagePullPolicy,没有 limits' {
    $devValues = @{ gate = '100m/128Mi'; battle = '100m/128Mi'; scene = '100m/256Mi' }
    $fullValues = @{ gate = '1/512Mi'; battle = '1/512Mi'; scene = '1/1Gi' }
    foreach ($case in @(
        @{ Label = 'zone-up 缺省'; Run = $devRun; Expected = @('Deployment/gate', 'Deployment/scene'); Values = $devValues }
        @{ Label = 'zone-up external gate + Agones scene'; Run = $zoneRedisEntryRun; Expected = @('StatefulSet/gate', 'Fleet/scene'); Values = $devValues }
        @{ Label = 'infra-up battle Deployment'; Run = $battleInfraRun; Expected = @('Deployment/battle'); Values = $devValues }
        @{ Label = 'infra-up battle hostPort'; Run = $oflBattleHostPortWarnRun; Expected = @('Deployment/battle'); Values = $devValues }
        @{ Label = 'infra-up battle Agones Fleet'; Run = $battleZoneRedisFleetRun; Expected = @('Fleet/battle'); Values = $devValues }
        @{ Label = 'zone-up staging'; Run = $peakStagingRun; Expected = @('Deployment/gate'); Values = $fullValues }
    )) {
        Assert-Equal -Expected 0 -Actual $case.Run.ExitCode -Because "$($case.Label):DryRun 应当成功。输出: $($case.Run.Output)"
        $workloads = @(Get-CppWorkloadBlocks -Output $case.Run.Output)
        $keys = @($workloads | ForEach-Object { $_.Key })
        foreach ($key in $case.Expected) {
            Assert-True -Condition ($keys -ccontains $key) -Because "$($case.Label):这次 DryRun 要渲染 $key(夹具前提;实际 $($keys -join ','))"
        }
        foreach ($workload in $workloads) {
            $name = $workload.Key.Split('/')[1]
            $role = if ($name -like 'scene*') { 'scene' } else { $name }
            Assert-Equal -Expected $case.Values[$role] -Actual (Get-CppMainContainerRequests -Block $workload.Block -Label "$($case.Label) $($workload.Key)") -Because "$($case.Label) $($workload.Key):主容器按 $role 那一档(漏了这一套模板,主容器 oom_score_adj 仍是 999,节点内存紧张时整台在线玩家最先被杀)"
        }
    }
}

# Pod 级 safe sysctl(2026-11-26,gate 准入设计 P1-5):取值只在 lib Get-ClientFacingPodSysctlsYaml 一处,这里独立钉一份,改值要同改设计稿 P1-5。
# 按缩进拼出期望文本:Pod spec 键所在缩进 + securityContext.sysctls 五项(keepalive 120 / 10 / 6,收发缓冲上限 512KB)。
function Get-ExpectedClientFacingPodSysctls {
    param([Parameter(Mandatory = $true)][string]$Indent)
    $items = [ordered]@{
        'net.ipv4.tcp_keepalive_time'   = '120'
        'net.ipv4.tcp_keepalive_intvl'  = '10'
        'net.ipv4.tcp_keepalive_probes' = '6'
        'net.ipv4.tcp_rmem'             = '4096 131072 524288'
        'net.ipv4.tcp_wmem'             = '4096 16384 524288'
    }
    $lines = @("${Indent}securityContext:", "${Indent}  sysctls:")
    foreach ($name in $items.Keys) {
        $lines += "${Indent}    - name: $name"
        $lines += "${Indent}      value: `"$($items[$name])`""
    }
    return $lines -join "`n"
}

Test-Case 'P1-5:gate / battle 的 Pod spec 紧跟 terminationGracePeriodSeconds 带五项 safe sysctl(keepalive、收发缓冲上限),scene 两套模板不带' {
    foreach ($case in @(
        @{ Label = 'zone-up 缺省'; Run = $devRun; Expected = @('Deployment/gate', 'Deployment/scene') }
        @{ Label = 'zone-up external gate + Agones scene'; Run = $zoneRedisEntryRun; Expected = @('StatefulSet/gate', 'Fleet/scene') }
        @{ Label = 'infra-up battle Deployment'; Run = $battleInfraRun; Expected = @('Deployment/battle') }
        @{ Label = 'infra-up battle hostPort'; Run = $oflBattleHostPortWarnRun; Expected = @('Deployment/battle') }
        @{ Label = 'infra-up battle Agones Fleet'; Run = $battleZoneRedisFleetRun; Expected = @('Fleet/battle') }
    )) {
        Assert-Equal -Expected 0 -Actual $case.Run.ExitCode -Because "$($case.Label):DryRun 应当成功。输出: $($case.Run.Output)"
        $workloads = @(Get-CppWorkloadBlocks -Output $case.Run.Output)
        $keys = @($workloads | ForEach-Object { $_.Key })
        foreach ($key in $case.Expected) {
            Assert-True -Condition ($keys -ccontains $key) -Because "$($case.Label):这次 DryRun 要渲染 $key(夹具前提;实际 $($keys -join ','))"
        }
        foreach ($workload in $workloads) {
            $label = "$($case.Label) $($workload.Key)"
            $isScene = $workload.Key.Split('/')[1] -like 'scene*'
            if ($isScene) {
                Assert-NotMatch -Text $workload.Block -Pattern 'sysctls:' -Because "${label}:scene 没有客户端连接,不写 Pod 级 sysctl"
                continue
            }
            $grace = [regex]::Matches($workload.Block, '(?m)^(?<ind>[ ]+)terminationGracePeriodSeconds: \d+[ ]*$')
            Assert-Equal -Expected 1 -Actual $grace.Count -Because "${label}:Pod spec 恰好一行 terminationGracePeriodSeconds(夹具前提)"
            $expected = "$($grace[0].Value)`n" + (Get-ExpectedClientFacingPodSysctls -Indent $grace[0].Groups['ind'].Value)
            Assert-Equal -Expected 1 -Actual ([regex]::Matches($workload.Block, [regex]::Escape($expected)).Count) -Because "${label}:Pod spec 紧跟宽限期写这五项、值与设计稿 P1-5 一致(漏了这一套模板,这套 Pod 的死连接回收仍是内核缺省 2 小时 11 分、单连接缓冲上限仍是 6MB / 4MB)"
            Assert-Equal -Expected 1 -Actual ([regex]::Matches($workload.Block, '(?m)^[ ]+sysctls:[ ]*$').Count) -Because "${label}:只写这一处(sysctl 是 Pod 级,不进任何容器)"
        }
    }
}

Test-Case 'B0-4:C++ Deployment(gate / scene / battle)显式 maxUnavailable 0、maxSurge 留缺省;battle hostPort 仍是 maxSurge 0 / maxUnavailable 1' {
    # scene 缺省 4 副本,K8s 缺省 25% 向下取整 = 先缩 1 台旧 scene;新 Pod 因 nofile 硬限不够拒启时,这份容量一直缺到回滚。
    foreach ($case in @(
        @{ Label = 'gate'; Output = $devOut; Name = 'gate' }
        @{ Label = 'scene'; Output = $devOut; Name = 'scene' }
        @{ Label = 'battle'; Output = $battleInfraRun.Output; Name = 'battle' }
    )) {
        $block = Select-CppWorkloadBlock -Output $case.Output -Kind 'Deployment' -Name $case.Name -Label $case.Label
        Assert-Match -Text $block -Pattern '(?m)^  strategy:\n    type: RollingUpdate\n    rollingUpdate:\n      maxUnavailable: 0[ ]*$' -Because "$($case.Label):新 Pod 就绪之前不缩旧 Pod,B0-4 拒启只让滚动停住"
        Assert-NotMatch -Text $block -Pattern 'maxSurge' -Because "$($case.Label):maxSurge 留 K8s 缺省 25%(至少 1 个新 Pod),滚动节奏与改动前相同"
    }
    $hostPort = Select-CppWorkloadBlock -Output $oflBattleHostPortWarnRun.Output -Kind 'Deployment' -Name 'battle' -Label 'battle hostPort'
    Assert-Match -Text $hostPort -Pattern '(?m)^  strategy:\n    type: RollingUpdate\n    rollingUpdate:\n      maxSurge: 0\n      maxUnavailable: 1[ ]*$' -Because 'hostPort 独占同一节点端口(D86):新 Pod 不能与旧 Pod 抢端口,保持先删后起'
}

# -WaitReady 失败诊断:Write-CppOpenFileLimitRefusals 按 AST 抽出直接调用(同上文各守卫),用假 kubectl 喂回包,不碰集群。
$oflDiagFnAst = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Write-CppOpenFileLimitRefusals' }, $true)
if ($null -eq $oflDiagFnAst) { throw 'k8s_deploy.ps1 缺少函数 Write-CppOpenFileLimitRefusals(-WaitReady 的 B0-4 拒启诊断被删了?后续断言无意义)' }
Set-Item -Path 'Function:script:Write-CppOpenFileLimitRefusals' -Value $oflDiagFnAst.Body.GetScriptBlock()

Test-Case 'B0-4 -WaitReady 失败诊断:只读未就绪 Pod,先 --previous、没有上一个实例才读当前实例,只打印拒启行;kubectl 失败只告警不 throw,DryRun 不碰集群' {
    # 假 kubectl:函数优先于外部程序,被测函数里的 `& kubectl` 解析到这里(按动态作用域)。按命令回应 $fake,记下每次调用的参数。
    function Build-KubectlBaseArgs { return , @() }
    $calls = [System.Collections.Generic.List[string]]::new()
    function kubectl {
        $line = $args -join ' '
        $calls.Add($line)
        $reply = $null
        if ($line -match '^get pods ') { $reply = $fake.Pods }
        elseif ($line -match '^logs (?<pod>\S+) .*--previous$') { $reply = $fake.Previous[$Matches['pod']] }
        elseif ($line -match '^logs (?<pod>\S+) ') { $reply = $fake.Current[$Matches['pod']] }
        if ($null -eq $reply) { $reply = @{ Exit = 1; Out = @() } }
        $global:LASTEXITCODE = [int]$reply.Exit
        return $reply.Out
    }
    $refusal = 'FATAL open file limit config: role=gate soft=1024 hard=1024 required=24096 (GateMaxConnections=20000 + reserve 4096) shortfall=23072 raise=none'
    # gate-ok 已就绪(旧 Pod,不读);gate-crash 在 CrashLoop(读 --previous);gate-fresh 刚崩第一次、没有上一个实例(改读当前实例);
    # gate-init 还没有容器状态(Init 卡住,两次都读不到,跳过)。
    $podsJson = '{"items":[' +
        '{"metadata":{"name":"gate-ok"},"status":{"containerStatuses":[{"name":"gate","ready":true,"restartCount":0}]}},' +
        '{"metadata":{"name":"gate-crash"},"status":{"containerStatuses":[{"name":"gate","ready":false,"restartCount":4}]}},' +
        '{"metadata":{"name":"gate-fresh"},"status":{"containerStatuses":[{"name":"gate","ready":false,"restartCount":0}]}},' +
        '{"metadata":{"name":"gate-init"},"status":{}}]}'
    $DryRun = $false
    try {
        $fake = @{
            Pods     = @{ Exit = 0; Out = $podsJson }
            Previous = @{ 'gate-crash' = @{ Exit = 0; Out = @('[open_file_limit] role=gate verdict=insufficient mode=enforce required=24096', $refusal) } }
            Current  = @{ 'gate-fresh' = @{ Exit = 0; Out = @('starting', $refusal) } }
        }
        $calls.Clear()
        $text = (Write-CppOpenFileLimitRefusals -Namespace 'contract-ns' -WorkloadName 'gate' 6>&1 3>&1 | Out-String)
        Assert-Match -Text $text -Pattern ([regex]::Escape("pod=gate-crash (previous): $refusal")) -Because 'CrashLoop 的 Pod 拒启行在上一个容器实例里'
        Assert-Match -Text $text -Pattern ([regex]::Escape("pod=gate-fresh (current): $refusal")) -Because '没有上一个实例(Agones GameServer 不重启、或刚崩第一次)时读当前实例'
        Assert-NotMatch -Text $text -Pattern 'verdict=insufficient' -Because '只打印拒启行,启动行与其它日志不往部署输出里倒'
        Assert-Match -Text $text -Pattern 'refused to start' -Because '命中后要给出处置方向(调低准入上限 / 改运行时 LimitNOFILE / 短时 warn)'
        $joined = $calls -join "`n"
        Assert-Match -Text $joined -Pattern '(?m)^get pods -n contract-ns -l app=gate -o json$' -Because '按工作负载标签列 Pod'
        Assert-NotMatch -Text $joined -Pattern 'logs gate-ok ' -Because '已就绪的旧 Pod 不读日志,失败路径上的耗时只花在可疑 Pod 上'
        Assert-Match -Text $joined -Pattern '(?m)^logs gate-crash -n contract-ns -c gate --tail 200 --previous$' -Because '指定容器名(原生 sidecar 也在 Pod 里)、只拉尾部、先读上一个实例'
        Assert-Equal -Expected 1 -Actual (@($calls | Where-Object { $_ -like 'logs gate-crash *' }).Count) -Because '上一个实例读到了就不再读当前实例'
        Assert-Equal -Expected 2 -Actual (@($calls | Where-Object { $_ -like 'logs gate-init *' }).Count) -Because '两次都读不到就跳过,不 throw'

        # 都读到了但没有拒启行:明确说「排除了」,运维不必再去翻。
        $fake.Previous = @{ 'gate-crash' = @{ Exit = 0; Out = @('connect etcd failed') } }
        $fake.Current = @{ 'gate-fresh' = @{ Exit = 0; Out = @('starting') } }
        $text = (Write-CppOpenFileLimitRefusals -Namespace 'contract-ns' -WorkloadName 'gate' 6>&1 3>&1 | Out-String)
        Assert-Match -Text $text -Pattern ([regex]::Escape("no 'FATAL open file limit' line in the logs of 3 not-ready pod(s) (app=gate, 3 not ready of 4)")) -Because '没命中也要打一行,说明查过哪些 Pod'

        # 未就绪 Pod 很多时最多读 10 个。
        $manyPods = @(1..12 | ForEach-Object { '{"metadata":{"name":"gate-' + $_ + '"},"status":{"containerStatuses":[{"name":"gate","ready":false}]}}' })
        $fake = @{ Pods = @{ Exit = 0; Out = ('{"items":[' + ($manyPods -join ',') + ']}') }; Previous = @{}; Current = @{} }
        $calls.Clear()
        $text = (Write-CppOpenFileLimitRefusals -Namespace 'contract-ns' -WorkloadName 'gate' 6>&1 3>&1 | Out-String)
        Assert-Equal -Expected 10 -Actual (@($calls | Where-Object { $_ -like 'logs * --previous' }).Count) -Because '失败路径上最多读 10 个 Pod'
        Assert-Match -Text $text -Pattern ([regex]::Escape('of 10 not-ready pod(s) (app=gate, 12 not ready of 12)')) -Because '截断要在输出里看得出来'

        # 列 Pod 失败、回包不是 JSON:只告警、不 throw(调用方随后照常抛等待超时)。
        foreach ($broken in @(
            @{ Why = 'kubectl get pods 失败'; Pods = @{ Exit = 1; Out = '' }; Pattern = 'open file limit check skipped' }
            @{ Why = '回包不是 JSON'; Pods = @{ Exit = 0; Out = 'not json' }; Pattern = 'open file limit check failed' }
        )) {
            $fake = @{ Pods = $broken.Pods; Previous = @{}; Current = @{} }
            $calls.Clear()
            $message = ''
            $text = ''
            try { $text = (Write-CppOpenFileLimitRefusals -Namespace 'contract-ns' -WorkloadName 'gate' 6>&1 3>&1 | Out-String) } catch { $message = $_.Exception.Message }
            Assert-Equal -Expected '' -Actual $message -Because "$($broken.Why):诊断是尽力而为,不能 throw 把原本的等待失败盖掉"
            Assert-Match -Text $text -Pattern $broken.Pattern -Because "$($broken.Why):要告警说明没查成"
            Assert-Equal -Expected 1 -Actual $calls.Count -Because "$($broken.Why):列不出 Pod 就不读日志"
        }

        # DryRun 不碰集群。
        $DryRun = $true
        $calls.Clear()
        Write-CppOpenFileLimitRefusals -Namespace 'contract-ns' -WorkloadName 'gate' 6>&1 3>&1 | Out-Null
        Assert-Equal -Expected 0 -Actual $calls.Count -Because 'DryRun 下不调 kubectl'
    }
    finally {
        # 假 kubectl 改过全局退出码;复位,免得影响后面按 $LASTEXITCODE 判断的用例。
        $global:LASTEXITCODE = 0
    }
}

Test-Case 'B0-4 -WaitReady 接线:gate / scene / battle 的五个等待点失败时都捞拒启行(Deployment 带 -CppNode,StatefulSet / Fleet 在 catch 里捞完原样抛出),Go / Java 服务不捞' {
    $cppTargets = @('"gate"', '$sceneDeployment', "'battle'")
    $deploymentSites = 0
    $wrappedSites = 0
    foreach ($fnName in @('Wait-ForZoneReady', 'Apply-BattlePool')) {
        $fn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq $fnName }, $true)
        Assert-True -Condition ($null -ne $fn) -Because "k8s_deploy.ps1 里应当有 $fnName"
        foreach ($cmd in @($fn.Body.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] }, $true))) {
            $commandName = $cmd.GetCommandName()
            $elements = @($cmd.CommandElements)
            if ($commandName -eq 'Wait-ForDeploymentReady') {
                $target = ''
                for ($i = 1; $i -lt $elements.Count - 1; $i++) {
                    if ($elements[$i] -is [System.Management.Automation.Language.CommandParameterAst] -and $elements[$i].ParameterName -eq 'DeploymentName') { $target = $elements[$i + 1].Extent.Text }
                }
                $hasSwitch = @($elements | Where-Object { $_ -is [System.Management.Automation.Language.CommandParameterAst] -and $_.ParameterName -eq 'CppNode' }).Count -eq 1
                if ($cppTargets -contains $target) {
                    Assert-True -Condition $hasSwitch -Because "$fnName 等 C++ Deployment $target 必须带 -CppNode,否则 B0-4 拒启时运维只看到 rollout 超时"
                    $deploymentSites++
                }
                else {
                    Assert-True -Condition (-not $hasSwitch) -Because "$fnName 等的 $target 不是 C++ 节点,不该去捞 C++ 的拒启行"
                }
            }
            elseif ($commandName -in @('Wait-ForGateStatefulSetReady', 'Wait-ForFleetReady')) {
                $try = $cmd.Parent
                while ($null -ne $try -and $try -isnot [System.Management.Automation.Language.TryStatementAst]) { $try = $try.Parent }
                Assert-True -Condition ($null -ne $try) -Because "$fnName 的 $commandName 必须包在 try 里:库函数超时即 throw,诊断只能在 catch 里做"
                $catchText = (@($try.CatchClauses | ForEach-Object { $_.Body.Extent.Text })) -join "`n"
                Assert-Match -Text $catchText -Pattern 'Write-CppOpenFileLimitRefusals -Namespace' -Because "$fnName 的 $commandName 失败时要捞拒启行"
                Assert-Match -Text $catchText -Pattern '(?m)^\s*throw\s*$' -Because "$fnName 的 $commandName:诊断之后必须原样抛出,不能把等待失败吞掉"
                $wrappedSites++
            }
        }
    }
    Assert-Equal -Expected 3 -Actual $deploymentSites -Because 'gate Deployment、scene 池、battle Deployment(含 hostPort 形态)三个调用点'
    Assert-Equal -Expected 2 -Actual $wrappedSites -Because 'external gate StatefulSet 与 battle Agones Fleet 两个调用点'
    $waitFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Wait-ForDeploymentReady' }, $true)
    Assert-Match -Text $waitFn.Body.Extent.Text -Pattern '(?s)if \(\$CppNode\) \{\s*Write-CppOpenFileLimitRefusals -Namespace \$Namespace -WorkloadName \$DeploymentName\s*\}\s*throw "Deployment rollout failed' -Because 'Wait-ForDeploymentReady 在失败分支、throw 之前捞拒启行'
}

Test-Case 'B0-4 lib 纵深防御:Get-ClientEntryNodeBaseEnv 只写小写 enforce / warn,大写或其它值在渲染时 throw;留空或 PodCommon 缺这个成员时不写' {
    . (Join-Path (Get-ToolsScriptsDir) 'lib' 'k8s_client_entry.ps1')
    $common = @{ Image = 'registry.invalid/test/mmorpg-node:0123456789ab'; ImagePullPolicy = 'IfNotPresent'; LogVolumeSizeLimit = '2Gi' }
    $baseNames = 'POD_IP,RPC_PORT'
    $entries = Get-ClientEntryNodeBaseEnv -PodCommon (New-ClientEntryPodCommon @common) -RpcPort 20000
    Assert-Equal -Expected $baseNames -Actual (@($entries | ForEach-Object { $_.Name }) -join ',') -Because '不传 -OpenFileLimitMode:不写,三个生成器与引入开关之前逐字相同'
    $entries = Get-ClientEntryNodeBaseEnv -PodCommon ([pscustomobject]@{ Image = 'registry.invalid/test/mmorpg-node:0123456789ab' }) -RpcPort 20000
    Assert-Equal -Expected $baseNames -Actual (@($entries | ForEach-Object { $_.Name }) -join ',') -Because '手拼的 PodCommon 没有这个成员 = 不写'
    foreach ($good in @('enforce', 'warn')) {
        $entries = Get-ClientEntryNodeBaseEnv -PodCommon (New-ClientEntryPodCommon @common -OpenFileLimitMode $good) -RpcPort 20000
        $mode = @($entries | Where-Object { $_.Name -eq $OpenFileLimitEnvName })
        Assert-Equal -Expected 1 -Actual $mode.Count -Because "${good}:写且只写一次"
        Assert-True -Condition ([string]$mode[0].Value -ceq $good) -Because "${good}:值原样写出(实际 '$($mode[0].Value)')"
    }
    foreach ($bad in @('WARN', 'Enforce', 'off', ' warn')) {
        $message = ''
        try { Get-ClientEntryNodeBaseEnv -PodCommon (New-ClientEntryPodCommon @common -OpenFileLimitMode $bad) -RpcPort 20000 | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern 'OpenFileLimitMode 只收小写' -Because "'$bad' 必须在渲染时 throw:C++ 只认小写,其余值会被进程静默当成 enforce"
    }
}

Test-Case '有限roster模板绑定真实PodUID且normal不持registrar或其他boot配置' {
    . "$PSScriptRoot/../maintenance_drain.ps1"
    $source=Join-Path $PSScriptRoot '../k8s_deploy.ps1'
    $tk=$null;$errors=$null;$ast=[Management.Automation.Language.Parser]::ParseFile($source,[ref]$tk,[ref]$errors)
    if($errors.Count){throw '部署源解析失败，不能用其它断言掩盖'}
    foreach($name in @('Get-SqlRuntimeManifestRange','Get-SqlWriterCatalogEntry','Get-SqlWriterRosterMinimumEntries','Assert-SqlWriterRosterAccountsDisjoint','Get-SqlWriterDeploymentEntry','Add-SqlWriterBootManifest','Add-GoSvcSecretEnv')){
        $definition=$ast.Find({param($n)$n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq $name},$true)
        Set-Item -Path "Function:script:$name" -Value $definition.Body.GetScriptBlock()
    }
    $taskRoot=Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-sql-deploy-'+[Guid]::NewGuid().ToString('N'))
    $null=[IO.Directory]::CreateDirectory($taskRoot)
    $savedCatalog=[Environment]::GetEnvironmentVariable('MMORPG_SQL_K8S_BOOT_CATALOG','Process')
    $savedRepo=$RepoRoot
    try {
        $RepoRoot=[IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../..'))
        $template=Get-Content -LiteralPath (Join-Path $RepoRoot 'deploy/k8s/manifests/go-svc/data-service.yaml') -Raw
        # 容量来自正式槽位名册:一个槽位一个 StatefulSet 序号,同一序号每次启动在槽位上换代,不消耗条目(writer-roster-exhaustion-20261106.md §5)。
        $single=[regex]::Replace($template,'(?m)^  replicas:\s*\d+\s*$','  replicas: 1')
        # 2 个槽位:够 2 个副本,不够 3 个。各槽位一个账号。
        $DatabaseBackend='tidb'
        $roster=Join-Path $taskRoot 'roster.json';$null=Write-MaintenanceImmutableJson -Path $roster -Value @{format='SQL_WRITER_BOOT_ROSTER_V2';entries=@(0..1 | ForEach-Object {@{requests=@(@{authoritySchema='fixture_db';protectedSchemas=@('fixture_db');writer=@{sqlPrincipal=[Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes("slot_$_@%"))}})}})}
        $entry=@{requestSecret='fixture-request';registrarSecret='fixture-registrar';registrarImage=('fixture.invalid/registrar@sha256:'+('a'*64));physicalAuthoritySha256=('b'*64);runtimeConfigSecret='fixture-runtime';replicas=1;rosterFile=$roster;rosterSha256=(Get-FileHash -LiteralPath $roster -Algorithm SHA256).Hash.ToLowerInvariant()}
        $catalog=Join-Path $taskRoot 'catalog.json';$null=Write-MaintenanceImmutableJson -Path $catalog -Value @{'fixture/data-service'=$entry}
        [Environment]::SetEnvironmentVariable('MMORPG_SQL_K8S_BOOT_CATALOG',$catalog,'Process')
        $rendered=Add-SqlWriterBootManifest -ManifestContent $single -Namespace fixture -SvcName data-service
        Assert-True -Condition ($rendered -notmatch 'PLACEHOLDER_SQL_WRITER_') -Because '真实boot占位全部必须固定'
        Assert-Match -Text $rendered -Pattern 'fieldPath: metadata.uid' -Because '部署身份必须来自真实PodUID'
        Assert-Match -Text $rendered -Pattern '"-roster-sha256"' -Because 'init必须再次核已批准有限roster原件'
        Assert-Match -Text $rendered -Pattern 'name: MMORPG_SQL_BACKEND\s+value: "tidb"' -Because 'registrar 按它核真实引擎,不设就是 tidb,mysql 档必败'
        Assert-Match -Text $rendered -Pattern '(?m)^kind: StatefulSet\s*$' -Because '写者是 StatefulSet:Pod 序号就是名册的槽位'
        Assert-Match -Text $rendered -Pattern '"-pod-name","\$\(POD_NAME\)"' -Because 'init 按 Pod 序号选槽位'
        Assert-Match -Text $rendered -Pattern 'name: POD_NAME\s+valueFrom: \{fieldRef: \{fieldPath: metadata\.name\}\}' -Because 'Pod 名来自 metadata.name'
        $asDeployment=$single -creplace '(?m)^kind: StatefulSet$','kind: Deployment'
        $message='';try{$null=Add-SqlWriterBootManifest -ManifestContent $asDeployment -Namespace fixture -SvcName data-service}catch{$message=$_.Exception.Message}
        Assert-Match -Text $message -Pattern 'must be a StatefulSet' -Because 'Deployment 的 Pod 名是随机后缀,选不出槽位,写者清单必须是 StatefulSet'
        $range=Get-SqlRuntimeManifestRange -ManifestContent $rendered -SvcName data-service
        $normal=$rendered.Substring($range.Start,$range.End-$range.Start)
        Assert-True -Condition ($normal -notmatch 'MMORPG_SQL_REGISTRAR_DSN|MMORPG_SQL_OPERATOR_PRINCIPAL|name: sql-writer-runtime-input|name: sql-writer-request') -Because 'init控制能力和其他boot完整凭据不泄漏给normal容器'
        Assert-Match -Text $normal -Pattern 'readOnly: true' -Because 'grant源对normal只读'
        $multi=[regex]::Replace($single,'(?m)^  replicas: 1\s*$','  replicas: 2')
        $message='';try{$null=Add-SqlWriterBootManifest -ManifestContent $multi -Namespace fixture -SvcName data-service}catch{$message=$_.Exception.Message}
        Assert-Match -Text $message -Pattern '副本集合不符' -Because '真实副本数必须与已批准部署输入相符'
        $entry.replicas=2
        $multiCatalog=Join-Path $taskRoot 'multi-catalog.json';$null=Write-MaintenanceImmutableJson -Path $multiCatalog -Value @{'fixture/data-service'=$entry}
        [Environment]::SetEnvironmentVariable('MMORPG_SQL_K8S_BOOT_CATALOG',$multiCatalog,'Process')
        $renderedMulti=Add-SqlWriterBootManifest -ManifestContent $multi -Namespace fixture -SvcName data-service
        Assert-Match -Text $renderedMulti -Pattern '(?m)^  replicas: 2\s*$' -Because '槽位够时允许两个Pod，不得退化为强制单副本'
        # Java 写者往同一个 env: 段插两次。换行曾写成平台换行,Windows 上 env: 后面变成 \r\r\n,下一步注入管理口令就找不到这个段,所有带 gateway 的 zone-up 都失败。
        $gatewayTemplate=Get-Content -LiteralPath (Join-Path $RepoRoot 'deploy/k8s/manifests/java-svc/gateway.yaml') -Raw
        $gatewayCatalog=Join-Path $taskRoot 'gateway-catalog.json';$null=Write-MaintenanceImmutableJson -Path $gatewayCatalog -Value @{'fixture/gateway'=$entry}
        [Environment]::SetEnvironmentVariable('MMORPG_SQL_K8S_BOOT_CATALOG',$gatewayCatalog,'Process')
        $renderedGateway=Add-SqlWriterBootManifest -ManifestContent $gatewayTemplate -Namespace fixture -SvcName gateway -RuntimeKind java
        Assert-True -Condition (-not $renderedGateway.Contains("`r")) -Because '清单是 LF,渲染不能随运行平台混进 CR,否则同一份清单在 Windows 和 Linux 上产物不同'
        Assert-Match -Text $renderedGateway -Pattern '"-pod-name","\$\(POD_NAME\)"' -Because 'login、gateway 的 init 由 data-service 原型注入,同样按 Pod 序号选槽位'
        $gatewayWithSecret=Add-GoSvcSecretEnv -SvcName gateway -ManifestContent $renderedGateway -EnvName ADMIN_APIKEY -SecretName fixture-admin -SecretKey key
        Assert-Match -Text $gatewayWithSecret -Pattern '(?m)^            - name: ADMIN_APIKEY\s*$' -Because 'Java 写者的 env: 段注入之后还要能再注入管理口令'
        $entry.replicas=3
        $tooManyCatalog=Join-Path $taskRoot 'too-many-catalog.json';$null=Write-MaintenanceImmutableJson -Path $tooManyCatalog -Value @{'fixture/data-service'=$entry}
        [Environment]::SetEnvironmentVariable('MMORPG_SQL_K8S_BOOT_CATALOG',$tooManyCatalog,'Process')
        $message='';try{$null=Get-SqlWriterDeploymentEntry -Namespace fixture -SvcName data-service}catch{$message=$_.Exception.Message}
        Assert-Match -Text $message -Pattern '3 replicas need at least 3 slots and at most 1024, it has 2' -Because '槽位不够必须在渲染前拒绝;重启不消耗槽位,条数只看副本数上限'
        # 两个槽位共用一个账号会互相换代;模板里预先填了身份说明是旧格式或手写错误。两种都在渲染前拒绝。
        foreach($bad in @(
            @{Name='shared';Pattern='is also used by';Entries=@(0..1 | ForEach-Object {@{requests=@(@{authoritySchema='fixture_db';protectedSchemas=@('fixture_db');writer=@{sqlPrincipal='c2xvdF9zaGFyZWRAJQ=='}})}})},
            @{Name='prefilled';Pattern='is not a slot roster';Entries=@(@{requests=@(@{authoritySchema='fixture_db';protectedSchemas=@('fixture_db');requestId='AQEBAQEBAQEBAQEBAQEBAQ==';writer=@{sqlPrincipal='c2xvdF8wQCU=';writerKey='AgICAgICAgICAgICAgICAg=='}})}, @{requests=@(@{authoritySchema='fixture_db';protectedSchemas=@('fixture_db')})})},
            # registered_by(登记这一代的工作负载身份)由注册器在运行期从集群里读,模板里预先写了就拒绝:写死的值会跟着名册被带到别的集群。
            @{Name='registered-by';Pattern='is not a slot roster: its REGISTER templates carry registeredBy';Entries=@(@{requests=@(@{authoritySchema='fixture_db';protectedSchemas=@('fixture_db');registeredBy='k8s-sa:fixture/default/0f8fad5b-d9cb-469f-a165-70867728950e';writer=@{sqlPrincipal='c2xvdF8wQCU='}})}, @{requests=@(@{authoritySchema='fixture_db';protectedSchemas=@('fixture_db');writer=@{sqlPrincipal='c2xvdF8xQCU='}})})}
        )){
            $badRoster=Join-Path $taskRoot "$($bad.Name)-roster.json";$null=Write-MaintenanceImmutableJson -Path $badRoster -Value @{format='SQL_WRITER_BOOT_ROSTER_V2';entries=$bad.Entries}
            $badEntry=@{requestSecret='fixture-request';registrarSecret='fixture-registrar';registrarImage=('fixture.invalid/registrar@sha256:'+('a'*64));physicalAuthoritySha256=('b'*64);runtimeConfigSecret='fixture-runtime';replicas=2;rosterFile=$badRoster;rosterSha256=(Get-FileHash -LiteralPath $badRoster -Algorithm SHA256).Hash.ToLowerInvariant()}
            $badCatalog=Join-Path $taskRoot "$($bad.Name)-catalog.json";$null=Write-MaintenanceImmutableJson -Path $badCatalog -Value @{'fixture/data-service'=$badEntry}
            [Environment]::SetEnvironmentVariable('MMORPG_SQL_K8S_BOOT_CATALOG',$badCatalog,'Process')
            $message='';try{$null=Get-SqlWriterDeploymentEntry -Namespace fixture -SvcName data-service}catch{$message=$_.Exception.Message}
            Assert-Match -Text $message -Pattern $bad.Pattern -Because "$($bad.Name) 名册要在渲染前拒绝"
        }
        # 只有两个 schema Secret 的条目:迁移 Job 的那一遍够了,要起进程时点名名册没定。
        $entry=@{schemaConfigSecret='fixture-schema-config';schemaPermissionSecret='fixture-schema-permission'}
        $schemaOnlyCatalog=Join-Path $taskRoot 'schema-only-catalog.json';$null=Write-MaintenanceImmutableJson -Path $schemaOnlyCatalog -Value @{'fixture/data-service'=$entry}
        [Environment]::SetEnvironmentVariable('MMORPG_SQL_K8S_BOOT_CATALOG',$schemaOnlyCatalog,'Process')
        Assert-Equal -Expected 'fixture-schema-config' -Actual (Get-SqlWriterCatalogEntry -Namespace fixture -SvcName data-service).schemaConfigSecret -Because '迁移 Job 只读这一层,不要名册'
        $message='';try{$null=Get-SqlWriterDeploymentEntry -Namespace fixture -SvcName data-service}catch{$message=$_.Exception.Message}
        Assert-Match -Text $message -Pattern '维护原件缺字段' -Because '起进程要完整条目'
        $entry=@{requestSecret='fixture-request';registrarSecret='fixture-registrar';registrarImage=('fixture.invalid/registrar@sha256:'+('a'*64));physicalAuthoritySha256=('b'*64);runtimeConfigSecret='fixture-runtime';replicas=2}
        $noRosterCatalog=Join-Path $taskRoot 'no-roster-catalog.json';$null=Write-MaintenanceImmutableJson -Path $noRosterCatalog -Value @{'fixture/data-service'=$entry}
        [Environment]::SetEnvironmentVariable('MMORPG_SQL_K8S_BOOT_CATALOG',$noRosterCatalog,'Process')
        $message='';try{$null=Get-SqlWriterDeploymentEntry -Namespace fixture -SvcName data-service}catch{$message=$_.Exception.Message}
        Assert-Match -Text $message -Pattern 'boot roster of fixture/data-service is not set yet' -Because '点名这个服务'
        Assert-Match -Text $message -Pattern '-SqlSchemaOnly' -Because '告诉操作者先跑 Job 拿 generation'
    } finally {
        $RepoRoot=$savedRepo
        [Environment]::SetEnvironmentVariable('MMORPG_SQL_K8S_BOOT_CATALOG',$savedCatalog,'Process')
        $full=[IO.Path]::GetFullPath($taskRoot);$allowed=[IO.Path]::GetFullPath([IO.Path]::GetTempPath()).TrimEnd('\','/')+[IO.Path]::DirectorySeparatorChar
        if(-not $full.StartsWith($allowed,[StringComparison]::OrdinalIgnoreCase) -or (Split-Path -Leaf $full) -notlike 'mmorpg-sql-deploy-*'){throw '夹具清理范围非法'}
        Remove-Item -LiteralPath $full -Recurse -Force
    }
}

# ─────────────────────────────────────────────────────────────────
# scene_manager 接管 Agones 容量(k8s_deploy.ps1 Test-SceneManagerAgonesEnabled:-SceneOrchestrator agones -AgonesHighDensity)
# ─────────────────────────────────────────────────────────────────
# 以前 Fleet 的 rooms 和 FleetAutoscaler 都按 rooms 计数,scene_manager 的 ConfigMap 却没有 Agones 段:Go 侧 Agones.Enabled
# 落回 false,rooms 没人记账,自动扩容对人数增长无感;访问 Agones API 的 RBAC 只能手工 apply,Pod 用的还是 default 身份。
# 2026-11-10 起 rooms 是按条目的 List(docs/design/agones-scene-node-high-density.md §13),FleetAutoscaler 用 List 策略。
$sceneManagerAgonesRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SceneOrchestrator', 'agones', '-AgonesHighDensity', '-AgonesRoomCapacity', '6', '-AgonesAutoscale', '-AgonesMaxReplicas', '4', '-SkipJavaSvc'))

Test-Case 'Agones 高密度:scene Fleet 挂 rooms List(不是 Counter),FleetAutoscaler 用 List 策略按 rooms 扩缩' {
    if ($sceneManagerAgonesRun.ExitCode -ne 0) { Write-Host $sceneManagerAgonesRun.Output }
    Assert-Equal -Expected 0 -Actual $sceneManagerAgonesRun.ExitCode -Because '高密度 Agones 加自动扩缩的 DryRun 要能渲染'
    $blocks = @(Get-ManifestBlocks -Output $sceneManagerAgonesRun.Output | Where-Object { $_ -cmatch '(?m)^  name: scene\s*$' })
    $fleet = @($blocks | Where-Object { $_ -cmatch '(?m)^kind: Fleet\s*$' }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $fleet) -Because 'DryRun 输出里应当有 scene 的 Fleet'
    Assert-Match -Text $fleet -Pattern '(?m)^      lists:\s+rooms:\s+capacity: 6\s*$' -Because 'rooms 是 GameServer spec 下的 List,容量取 -AgonesRoomCapacity;名字与 Go 侧 agones.RoomListName 同名'
    Assert-NotMatch -Text $fleet -Pattern '(?m)^\s+counters:' -Because 'rooms 不再是 Counter:按条目的 List 才能幂等增删、逐条对账'
    $autoscaler = @($blocks | Where-Object { $_ -cmatch '(?m)^kind: FleetAutoscaler\s*$' }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $autoscaler) -Because '-AgonesAutoscale 时应当有 scene 的 FleetAutoscaler'
    Assert-Match -Text $autoscaler -Pattern '(?m)^    type: List\s+list:\s+key: rooms\s+bufferSize: 5\s+minCapacity: 6\s+maxCapacity: 24\s*$' -Because 'List 策略按 rooms 条目扩缩;容量单位是整个 Fleet 的房间数(副本数 x 每进程容量)'
    Assert-NotMatch -Text $autoscaler -Pattern 'type: Counter|counter:' -Because 'Counter 策略对应的 rooms Counter 已不存在'
}

Test-Case 'scene_manager 接管 Agones:ConfigMap 写 Agones 段,Pod 用 scene-manager 身份,RBAC 先于 Deployment apply' {
    if ($sceneManagerAgonesRun.ExitCode -ne 0) { Write-Host $sceneManagerAgonesRun.Output }
    Assert-Equal -Expected 0 -Actual $sceneManagerAgonesRun.ExitCode -Because '高密度 Agones 的 DryRun 要能渲染'
    $out = $sceneManagerAgonesRun.Output
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'go-svc-scene-manager-config')
    Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.scene_manager_service.yaml.Agones.Enabled') -Because 'scene_manager 要经 GameServerAllocation 选节点'
    Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.scene_manager_service.yaml.Agones.HighDensityEnabled') -Because 'rooms 计数要由 scene_manager 原子加减'
    Assert-Equal -Expected '6' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.scene_manager_service.yaml.Agones.RoomCapacity') -Because '参考值与 Fleet 的 rooms capacity 同源(-AgonesRoomCapacity)'
    Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.scene_manager_service.yaml.Agones.RevokeGoneGameServerRegistrations') `
        -Because '领导者拿 GameServer 列表作证据,提前撤销已不存在的 GameServer 上的场景节点登记(docs/design/cross-zone-scene-travel.md §11.10)'

    $deployment = @(Get-ManifestBlocks -Output $out | Where-Object {
        $_ -cmatch '(?m)^kind: Deployment\s*$' -and $_ -cmatch '(?m)^  name: scene-manager\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $deployment) -Because 'DryRun 输出里应当有 scene-manager 的 Deployment'
    Assert-Match -Text $deployment -Pattern '(?m)^      serviceAccountName: scene-manager\s*$' -Because 'Pod 要用有 Agones 权限的身份,不能用 default'
    Assert-Match -Text $deployment -Pattern 'name: POD_NAMESPACE\s+valueFrom:\s+fieldRef: \{fieldPath: metadata.namespace\}' -Because 'ConfigMap 不写 Agones.Namespace,Go 侧按 POD_NAMESPACE 找 Fleet'

    $role = Select-ManifestByName -Output $out -Name 'scene-manager-agones'
    Assert-True -Condition ($null -ne $role) -Because 'Role / RoleBinding 要随部署 apply,不再靠手工'
    Assert-Match -Text $role -Pattern '(?m)^kind: Role\s*$' -Because '权限只限本 zone namespace(Role,不是 ClusterRole)'
    Assert-Match -Text $role -Pattern 'resources: \["gameservers"\]\s*\n\s*verbs: \["get", "list", "update"\]' `
        -Because 'rooms 增删是对 GameServer 本身的 update(CRD 没有 status 子资源,k8s_allocator.go);少了这个动词,真实集群里 rooms 写入是 403'
    $roleIndex = $out.IndexOf('name: scene-manager-agones')
    $deployIndex = $out.IndexOf('name: scene-manager-pdb')
    Assert-True -Condition ($roleIndex -ge 0 -and $deployIndex -gt $roleIndex) -Because 'RBAC 必须先于 Deployment apply,否则新 Pod 第一次调 Agones API 就是 403'
}

Test-Case 'scene_manager 不接管 Agones(默认编排):不写 Agones 段,不挂 scene-manager 身份' {
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $devOut -Name 'go-svc-scene-manager-config')
    Assert-True -Condition (@(Get-FlatSubtreeKeys -Flat $flat -Path 'data.scene_manager_service.yaml.Agones').Count -eq 0) -Because '不是 Agones 编排时 Agones 段必须缺席(撤销开关也不写),Go 侧默认关闭'
    $deployment = @(Get-ManifestBlocks -Output $devOut | Where-Object {
        $_ -cmatch '(?m)^kind: Deployment\s*$' -and $_ -cmatch '(?m)^  name: scene-manager\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $deployment) -Because 'DryRun 输出里应当有 scene-manager 的 Deployment'
    Assert-NotMatch -Text $deployment -Pattern 'serviceAccountName' -Because '不是 Agones 编排时不挂有 Agones 权限的身份'
}

# 只开 agones 编排、不接管容量(没有 -AgonesHighDensity):scene_manager 仍要列本 zone 的 GameServer,作为「这台已经不在了」的证据,
# 提前撤销它在 etcd 的场景节点登记(docs/design/cross-zone-scene-travel.md §11.10)。2026-12-19 前这种部署不写 Agones 段、不挂身份,
# scene 崩溃后它上面的玩家要等租约过期(当时 180 秒,约 200 秒进不去)。
$sceneManagerAgonesReaderRun = Invoke-DeployDryRun -Arguments ($BaseArgs + @('-SceneOrchestrator', 'agones', '-SkipJavaSvc'))

Test-Case 'Agones 不接管容量:ConfigMap 只写撤销开关,Pod 用 scene-manager 身份,只能列 GameServer 的 RBAC 先于 Deployment apply' {
    if ($sceneManagerAgonesReaderRun.ExitCode -ne 0) { Write-Host $sceneManagerAgonesReaderRun.Output }
    Assert-Equal -Expected 0 -Actual $sceneManagerAgonesReaderRun.ExitCode -Because '不接管容量的 Agones DryRun 要能渲染'
    $out = $sceneManagerAgonesReaderRun.Output
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'go-svc-scene-manager-config')
    Assert-Equal -Expected 'true' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.scene_manager_service.yaml.Agones.RevokeGoneGameServerRegistrations') `
        -Because '高密度与否都要提前撤销已不存在的 GameServer 上的登记'
    foreach ($key in @('Enabled', 'HighDensityEnabled', 'RoomCapacity')) {
        Assert-True -Condition (-not $flat.Scalars.Contains("data.scene_manager_service.yaml.Agones.$key")) `
            -Because "不接管容量时不写 Agones.$key,Go 侧按默认 false 走 Redis 负载分"
    }

    $deployment = @(Get-ManifestBlocks -Output $out | Where-Object {
        $_ -cmatch '(?m)^kind: Deployment\s*$' -and $_ -cmatch '(?m)^  name: scene-manager\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $deployment) -Because 'DryRun 输出里应当有 scene-manager 的 Deployment'
    Assert-Match -Text $deployment -Pattern '(?m)^      serviceAccountName: scene-manager\s*$' -Because '列 GameServer 要用有权限的身份,不能用 default'

    $role = Select-ManifestByName -Output $out -Name 'scene-manager-agones'
    Assert-True -Condition ($null -ne $role) -Because '只读 RBAC 要随部署 apply'
    Assert-Match -Text $role -Pattern '(?m)^kind: Role\s*$' -Because '权限只限本 zone namespace(Role,不是 ClusterRole)'
    Assert-Match -Text $role -Pattern 'resources: \["gameservers"\]\s*\n\s*verbs: \["list"\]' -Because '只需要列 GameServer'
    Assert-NotMatch -Text $role -Pattern 'gameserverallocations|resources: \["pods"\]|verbs: \[[^\]]*"(?:update|patch|create|delete)"' `
        -Because '不接管容量时不分配、不写 GameServer、不看 Pod'
    $roleIndex = $out.IndexOf('name: scene-manager-agones')
    $deployIndex = $out.IndexOf('name: scene-manager-pdb')
    Assert-True -Condition ($roleIndex -ge 0 -and $deployIndex -gt $roleIndex) -Because 'RBAC 必须先于 Deployment apply,否则新 Pod 第一次列 GameServer 就是 403'
}

Test-Case 'Agones:scene 的 GameServer 模板带 mmorpg.io/zone-id=<zone id>,与 scene_manager 选 GameServer 用的标签键一致' {
    $fleet = @(Get-ManifestBlocks -Output $agonesOut | Where-Object {
        $_ -cmatch '(?m)^kind: Fleet\s*$' -and $_ -cmatch '(?m)^  name: scene\s*$'
    }) | Select-Object -First 1
    Assert-True -Condition ($null -ne $fleet) -Because 'Agones DryRun 输出里应当有 scene 的 Fleet'
    Assert-Match -Text $fleet -Pattern '(?m)^  template:\s*\n    metadata:\s*\n      labels:\s*\n(?:        [^\n]*\n)*?        mmorpg\.io/zone-id: "101"[ \t]*$' `
        -Because 'GameServer 模板的 zone-id 标签值是 -ZoneId:scene_manager 按它列本 zone 的 GameServer、分配与对账'
    Assert-Match -Text $fleet -Pattern '(?m)^        mmorpg\.io/zone: contract-test[ \t]*$' -Because '夹具前提:mmorpg.io/zone 写的是 zone 名字,不能拿 zone id 去选'
    $allocator = [System.IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/scene_manager/internal/agones/k8s_allocator.go'))
    Assert-Match -Text $allocator -Pattern '(?m)^const ZoneIDLabelKey = "mmorpg\.io/zone-id"\s*$' `
        -Because 'Go 侧选择器的标签键要与部署模板一致(2026-12-19 前 Go 侧用的是 mmorpg.io/zone=<zone id>,真实部署里一台都选不中)'
}

# ─── 发号器地域码绑定的部署侧(docs/handoff/global-id-issuer-registry-20261105.md §8.4)───────────────────────────────
# 地域码绑定到「部署身份 + 两套本地 etcd 的集群号」。部署身份是 kube-system 的 UID,data-service 运行期用 ServiceAccount data-service 读;
# etcd 的集群号只由 peer 地址和引导令牌算出,所以三套 etcd 的令牌也带这个 UID。复用基线 zone-up($devOut)与 battle 那次 infra-up 的输出。
Test-Case 'zone-up DryRun:data-service 读集群身份的 RBAC 先于它的 StatefulSet,绑定落在本 zone 命名空间' {
    $blocks = @(Get-ManifestBlocks -Output $devOut)
    $rbacAt = -1
    $workloadAt = -1
    for ($i = 0; $i -lt $blocks.Count; $i++) {
        if ($rbacAt -lt 0 -and $blocks[$i] -cmatch '(?m)^kind: ClusterRoleBinding\s*$' -and $blocks[$i] -cmatch '(?m)^  name: mmorpg-cluster-identity-mmorpg-zone-contract-test\s*$') { $rbacAt = $i }
        if ($workloadAt -lt 0 -and $blocks[$i] -cmatch '(?m)^kind: StatefulSet\s*$' -and $blocks[$i] -cmatch '(?m)^  name: data-service\s*$') { $workloadAt = $i }
    }
    Assert-True -Condition ($rbacAt -ge 0) -Because 'zone-up 要 apply data-service 读集群身份的 RBAC,绑定名带本 zone 命名空间'
    Assert-True -Condition ($workloadAt -gt $rbacAt) -Because 'RBAC 先于 StatefulSet,否则第一次预留读身份拿到 403'
    $rbac = $blocks[$rbacAt]
    Assert-Match -Text $rbac -Pattern '(?m)^kind: ServiceAccount\s*$' -Because 'ServiceAccount data-service 与绑定同一份清单'
    Assert-Match -Text $rbac -Pattern 'subjects:\s*\n\s*- kind: ServiceAccount\s*\n\s*name: data-service\s*\n\s*namespace: mmorpg-zone-contract-test' -Because '只授权本 zone 的 data-service'
    Assert-NotMatch -Text $rbac -Pattern '(?-i)__[A-Z][A-Z0-9_]*__' -Because '占位全部替换'
    Assert-Match -Text $blocks[$workloadAt] -Pattern '(?m)^      serviceAccountName: data-service\s*$' -Because 'Pod 用专用身份读 kube-system,不用 default'
}

Test-Case 'infra-up DryRun:etcd 引导令牌带本 K8s 集群的 UID(DryRun 是全零标记),不留 __KUBE_CLUSTER_UID__' {
    Assert-True -Condition ($battleInfraRun.ExitCode -eq 0) -Because '夹具前提:battle 那次 infra-up DryRun 成功'
    $out = $battleInfraRun.Output
    Assert-Match -Text $out -Pattern 'Kubernetes cluster uid: 00000000-0000-0000-0000-000000000000 \[dry-run marker\]' -Because 'DryRun 不连集群,打出固定标记值'
    $etcd = @(Get-ManifestBlocks -Output $out | Where-Object { $_ -cmatch '(?m)^kind: StatefulSet\s*$' -and $_ -cmatch '(?m)^  name: etcd\s*$' })
    Assert-Equal -Expected 1 -Actual $etcd.Count -Because 'infra-up 恰好 apply 一份主 etcd'
    Assert-Match -Text $etcd[0] -Pattern 'name: ETCD_INITIAL_CLUSTER_TOKEN\s*\n\s*value: "mmorpg-etcd-contract-battle-infra-00000000-0000-0000-0000-000000000000"' `
        -Because '令牌 = 命名空间 + 本 K8s 集群的 UID,两个集群用同一份清单也起不出同一个集群号'
    Assert-NotMatch -Text $out -Pattern '__KUBE_CLUSTER_UID__' -Because '占位全部替换'
}

# 存档世代顺序(数据覆写审计 r2-ps#11,mixed-version-persist-field-protection.md §8.2):本 zone 的 go/db 先于 scene 换版本。
Test-Case 'zone-up:db 与回收 CronJob 先于 scene 下发;staging / prod 恒等 db 滚完再发 scene,dev 不带 -WaitReady 不等;db 只发一次' {
    foreach ($case in @(@{ Name = 'dev'; Run = $devRun; Waits = $false }, @{ Name = 'staging'; Run = $peakStagingRun; Waits = $true })) {
        Assert-Equal -Expected 0 -Actual $case.Run.ExitCode -Because "$($case.Name) 的 zone-up DryRun 应当成功"
        $out = $case.Run.Output -replace "`r`n", "`n"
        $sceneOffsets = @(foreach ($kind in @('Deployment', 'Fleet')) {
                foreach ($name in @('scene', 'scene-world', 'scene-instance')) { Get-WorkloadOffset -Output $out -Kind $kind -Name $name }
            }) | Where-Object { $_ -ge 0 } | Sort-Object
        Assert-True -Condition (@($sceneOffsets).Count -gt 0) -Because '夹具前提:找得到 scene 工作负载'
        $sceneAt = @($sceneOffsets)[0]
        $dbAt = Get-OutputIndex -Text $out -Needle '[applied] db ->'
        Assert-True -Condition ($dbAt -lt $sceneAt) -Because "$($case.Name):db 要在 scene 之前下发"
        Assert-True -Condition ((Get-OutputIndex -Text $out -Needle 'name: sql-writer-pod-reaper') -lt $dbAt) -Because '回收 CronJob 先于写者落地'
        $waitAt = $out.IndexOf('kubectl rollout status statefulset/db -n ', [System.StringComparison]::Ordinal)
        if ($case.Waits) {
            Assert-True -Condition ($waitAt -gt $dbAt -and $waitAt -lt $sceneAt) -Because 'staging / prod 等 db 滚完再发 scene(与迁移 Job 门禁同一口径)'
        }
        else {
            Assert-True -Condition ($waitAt -lt 0 -or $waitAt -gt $sceneAt) -Because 'dev 不带 -WaitReady 不在 scene 之前等 db'
        }
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($out, '\[applied\] db ->').Count) -Because 'db 只下发一次,scene 之后那批 Go 服务跳过它'
        Assert-True -Condition ((Get-OutputIndex -Text $out -Needle '[applied] data-service ->') -gt $sceneAt) -Because '其余 Go 服务照旧在 scene 之后'
    }
}

# ─────────────────────────────────────────────────────────────────
# content-guard 外部平台审核(微信 msgSecCheck / 抖音 antidirt;docs/design/rename-and-content-safety.md §6.5、§6.9)
# ─────────────────────────────────────────────────────────────────
# 链路:-ContentGuardWeChatAppId / -ContentGuardDouyinAppId → content-guard ConfigMap 的 Platform.WeChat / Platform.Douyin(AppID + AppSecretEnv);
# 环境变量 MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET / MMORPG_CONTENT_GUARD_DOUYIN_APP_SECRET → infra namespace 的单键 Secret
# content-guard-wechat / content-guard-douyin → content-guard 容器的同名变量(secretKeyRef)+ 各自的指纹注解。两个都不给 = 不写 Platform。
# 防误关闸(线上接着平台而本次漏传或换了 AppID)只在真跑时查集群,这里按 AST 抽出纯函数与闸本身,把读集群那一步换成夹具。
# Go 侧契约见 go/content_guard/internal/config/config.go(validatePlatform、Timeout 预算)与 content_guard.go buildPlatformRouter。
# 端到端另起 3 个 DryRun 子进程:dev infra-up 接两个平台、dev infra-up 缺 AppSecret、zone-up 给了参数(不生效)。基线复用 $guildInfraRun。
$ContentGuardPlatformFunctionNames = @('Get-ContentGuardPlatformParamErrors', 'New-ContentGuardPlatformYaml', 'Resolve-ContentGuardPlatformAppSecret',
    'ConvertFrom-ContentGuardPlatformYaml', 'Get-ContentGuardPlatformDrift', 'Assert-ContentGuardPlatformClusterState')
foreach ($contentGuardFnAst in $deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $false)) {
    if ($ContentGuardPlatformFunctionNames -contains $contentGuardFnAst.Name) {
        Set-Item -Path "Function:script:$($contentGuardFnAst.Name)" -Value $contentGuardFnAst.Body.GetScriptBlock()
    }
}
foreach ($contentGuardFnName in $ContentGuardPlatformFunctionNames) {
    if (-not (Test-Path "Function:$contentGuardFnName")) { throw "k8s_deploy.ps1 缺少函数 $contentGuardFnName(content-guard 外部平台审核的渲染 / 校验 / 防误关被删了?后续断言无意义)" }
}
# 防误关闸读集群的那一步换成夹具:闸只经它拿线上现状,测试里改 $script:ContentGuardLiveFixture 就能模拟各种线上状态。
$script:ContentGuardLiveFixture = $null
Set-Item -Path 'Function:script:Get-ContentGuardPlatformLiveState' -Value { param([string]$Namespace) return $script:ContentGuardLiveFixture }

$ContentGuardWeChatTestAppId = 'wxcafe0123456789ab'
$ContentGuardDouyinTestAppId = 'ttcafe0123456789ab'
# ≥16 位、非占位、不含首尾空白与 ${,互不相同,也与本文件别处的测试密钥不同;用来断言它们不出现在任何输出里。
$ContentGuardWeChatTestSecret = 'contract-cg-wechat-secret-0123456789'
$ContentGuardDouyinTestSecret = 'contract-cg-douyin-secret-9876543210'
$ContentGuardPlatforms = @(
    @{ Section = 'WeChat'; SecretName = 'content-guard-wechat'; Env = 'MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET'; Param = '-ContentGuardWeChatAppId'; AppId = $ContentGuardWeChatTestAppId; Secret = $ContentGuardWeChatTestSecret }
    @{ Section = 'Douyin'; SecretName = 'content-guard-douyin'; Env = 'MMORPG_CONTENT_GUARD_DOUYIN_APP_SECRET'; Param = '-ContentGuardDouyinAppId'; AppId = $ContentGuardDouyinTestAppId; Secret = $ContentGuardDouyinTestSecret }
)
# dev infra-up(参数同 $guildInfraArgs)接两个平台。
$contentGuardPlatformDevRun = Invoke-DeployDryRun -Arguments ($guildInfraArgs + @('-ContentGuardWeChatAppId', $ContentGuardWeChatTestAppId, '-ContentGuardDouyinAppId', $ContentGuardDouyinTestAppId)) `
    -Env ($BattleTestEnv + @{ MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET = $ContentGuardWeChatTestSecret; MMORPG_CONTENT_GUARD_DOUYIN_APP_SECRET = $ContentGuardDouyinTestSecret })
# 负向:dev 档给了微信的 AppID 却没设它的 AppSecret(dev 也没有回落值)。
$contentGuardPlatformNoSecretRun = Invoke-DeployDryRun -Arguments ($guildInfraArgs + @('-ContentGuardWeChatAppId', $ContentGuardWeChatTestAppId)) `
    -Env ($BattleTestEnv + @{ MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET = '' })
# zone-up 不部署全局服务:给了参数只告警,也不解析它的 AppSecret(这里刻意不设环境变量)。
$contentGuardPlatformZoneRun = Invoke-DeployDryRun -Arguments ($LoginAuthDevArgs + @('-ContentGuardWeChatAppId', $ContentGuardWeChatTestAppId)) `
    -Env @{ MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET = '' }

Test-Case '纯函数 New-ContentGuardPlatformYaml:没给 AppID 不写 Platform;给了才写 AppID 与 AppSecretEnv(变量名,与工作负载密钥目录一致),不写密钥值、时限与地址;两段先后固定、顶层键只有一个;键名与 Go 侧配置结构一致' {
    Assert-Equal -Expected '' -Actual (New-ContentGuardPlatformYaml) -Because '两个 AppID 都没给 = 空串:模板里不出现 Platform,只跑本地词库层(与接线之前相同)'
    $wechatOnly = ConvertFrom-YamlToFlatMap -Text (New-ContentGuardPlatformYaml -WeChatAppId $ContentGuardWeChatTestAppId)
    Assert-Equal -Expected 'Platform,Platform.WeChat,Platform.WeChat.AppID,Platform.WeChat.AppSecretEnv' -Actual ((Get-FlatSubtreeKeys -Flat $wechatOnly -Path 'Platform') -join ',') `
        -Because '只接微信:只写 AppID 与 AppSecretEnv;BaseURL 不写 = 生产地址,四个时限不写 = 服务的缺省值(服务的 Timeout 按缺省值核过,见下一条)'
    Assert-True -Condition ($wechatOnly.Scalars['Platform.WeChat.AppID'] -ceq $ContentGuardWeChatTestAppId) -Because 'AppID 原样写出'

    $bothText = New-ContentGuardPlatformYaml -WeChatAppId $ContentGuardWeChatTestAppId -DouyinAppId $ContentGuardDouyinTestAppId
    $both = ConvertFrom-YamlToFlatMap -Text $bothText
    $sectionOrder = (@([regex]::Matches($bothText, '(?m)^  (?<name>[A-Za-z]+):[ ]*$') | ForEach-Object { $_.Groups['name'].Value }) -join ',')
    Assert-Equal -Expected 'WeChat,Douyin' -Actual $sectionOrder -Because '两段的先后固定'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($bothText, '(?m)^Platform:[ ]*$').Count) -Because '片段里顶层 Platform: 恰好一个'
    Assert-True -Condition (-not $bothText.Contains('${')) -Because 'AppSecretEnv 是变量名,不是 ${...}:服务对含 ${ 的 AppSecretEnv 拒绝启动'

    # 生成器里的 AppSecretEnv 是字面量(它会被按 AST 单独抽出来跑,不读目录表):这里核对它与目录表的变量名逐字相同,否则服务读的变量没人注入、拒绝启动。
    $catalogAssign = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.AssignmentStatementAst] -and $a.Left.Extent.Text -eq '$script:WorkloadSecretCatalog' }, $true)
    Assert-True -Condition ($null -ne $catalogAssign) -Because 'k8s_deploy.ps1 里必须有 $script:WorkloadSecretCatalog'
    $catalog = & ([scriptblock]::Create($catalogAssign.Right.Extent.Text))
    foreach ($platform in $ContentGuardPlatforms) {
        Assert-True -Condition ($catalog.Contains($platform.SecretName)) -Because "工作负载密钥目录里要有 $($platform.SecretName)"
        Assert-Equal -Expected ([string]$catalog[$platform.SecretName].Env) -Actual $both.Scalars["Platform.$($platform.Section).AppSecretEnv"] -Because "Platform.$($platform.Section).AppSecretEnv 必须是目录表给 $($platform.SecretName) 注入的那个变量"
        Assert-Equal -Expected $platform.Env -Actual ([string]$catalog[$platform.SecretName].Env) -Because "$($platform.SecretName) 的变量名与部署输入同名"
        Assert-Equal -Expected 'content-guard' -Actual (@($catalog[$platform.SecretName].Consumers) -join ',') -Because "$($platform.SecretName) 只注入 content-guard"
    }

    # 键名核对自服务的配置结构:Go 侧改了字段名,渲染出的键会被 go-zero 当未知键忽略、平台审核悄悄不开,所以这里先红。
    $configGo = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/content_guard/internal/config/config.go'))
    foreach ($field in @('Platform\s+PlatformConfig', 'WeChat\s+MiniGamePlatformConf', 'Douyin\s+MiniGamePlatformConf', 'AppID\s+string', 'AppSecretEnv\s+string')) {
        Assert-Match -Text $configGo -Pattern ('(?m)^\s*' + $field + '\s+`json:",optional"`') -Because "content-guard 的配置结构里要有 $field(生成器按这个键名写)"
    }
}

Test-Case '服务端超时盖得住平台调用:content-guard 的 Timeout(服务 yaml,ConfigMap 镜像同一个值)不小于「最长的平台调用 + 查渠道身份 + 200」;生成器不写时限,按服务的缺省值算' {
    $configGo = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'go/content_guard/internal/config/config.go'))
    $defaults = [ordered]@{}
    foreach ($name in @('SyncTimeoutMs', 'AsyncTimeoutMs', 'LookupTimeoutMs')) {
        $m = [regex]::Match($configGo, '(?m)^\s*' + $name + '\s+int\s+`json:",default=(?<v>\d+)"`')
        Assert-True -Condition $m.Success -Because "夹具前提:config.go 的 PlatformConfig.$name 带 default 标签"
        $defaults[$name] = [int]$m.Groups['v'].Value
    }
    $margin = [regex]::Match($configGo, '(?m)^const platformTimeoutMarginMs = (?<v>\d+)')
    Assert-True -Condition $margin.Success -Because '夹具前提:config.go 有常量 platformTimeoutMarginMs'
    $need = [Math]::Max($defaults['SyncTimeoutMs'], $defaults['AsyncTimeoutMs']) + $defaults['LookupTimeoutMs'] + [int]$margin.Groups['v'].Value
    $timeout = [int](Get-EtcValue -RelativePath 'go/content_guard/etc/content_guard.yaml' -KeyPath 'Timeout')
    Assert-True -Condition ($timeout -ge $need) -Because "go/content_guard/etc/content_guard.yaml 的 Timeout($timeout)必须不小于 ${need}:小于时接了平台的 content-guard 拒绝启动(config.Validate)"

    Assert-Equal -Expected 0 -Actual $contentGuardPlatformDevRun.ExitCode -Because "接两个平台的 infra-up DryRun 必须成功。输出: $($contentGuardPlatformDevRun.Output)"
    $embedded = Get-ConfigMapEmbeddedText -Block (Select-ManifestByName -Output $contentGuardPlatformDevRun.Output -Name 'go-svc-content-guard-config') -FileName 'content_guard.yaml'
    Assert-Match -Text $embedded -Pattern ("(?m)^Timeout: {0}\s*$" -f $timeout) -Because '接了平台时 ConfigMap 的 Timeout 照样镜像服务 yaml'
    foreach ($name in $defaults.Keys) {
        Assert-NotMatch -Text $embedded -Pattern ("(?m)^\s+{0}:" -f $name) -Because "生成器不写 Platform.${name}:按服务的缺省值算,上面的不等式才成立"
    }
    Assert-NotMatch -Text $embedded -Pattern '(?m)^\s+BaseURL:' -Because '不写 BaseURL = 平台的生产地址'
}

Test-Case '纯函数 Get-ContentGuardPlatformParamErrors:非法 AppID 报错并点名参数;微信与 login 微信小游戏的 AppID 不同即拒绝,抖音不比;合法组合放行;生成器用同一份规则纵深防御' {
    $rejects = @(
        @{ Why = '微信 AppID 含空格'; Args = @{ WeChatAppId = 'wx 0123' }; Pattern = '-ContentGuardWeChatAppId only allows \[A-Za-z0-9_\.-\]' }
        @{ Why = '抖音 AppID 含 ${'; Args = @{ DouyinAppId = 'tt01${APP_ID}' }; Pattern = '-ContentGuardDouyinAppId only allows' }
        @{ Why = '微信 AppID 结尾带换行($ 会放过,必须 \z)'; Args = @{ WeChatAppId = "wx0123`n" }; Pattern = '-ContentGuardWeChatAppId only allows' }
        @{ Why = '抖音 AppID 含引号'; Args = @{ DouyinAppId = 'tt"01' }; Pattern = '-ContentGuardDouyinAppId only allows' }
        @{ Why = '微信与 login 微信小游戏的 AppID 不同'; Args = @{ WeChatAppId = 'wx0123'; LoginWeChatMiniGameAppId = 'wx4567' }; Pattern = '-ContentGuardWeChatAppId differs from -LoginWeChatMiniGameAppId' }
        @{ Why = '只差大小写也算不同(按字节比)'; Args = @{ WeChatAppId = 'wxABC'; LoginWeChatMiniGameAppId = 'wxabc' }; Pattern = '-ContentGuardWeChatAppId differs from -LoginWeChatMiniGameAppId' }
    )
    foreach ($case in $rejects) {
        $fnArgs = $case.Args
        $errors = @(Get-ContentGuardPlatformParamErrors @fnArgs)
        Assert-True -Condition ($errors.Count -ge 1) -Because "$($case.Why):必须报错(fail-closed),不能放行"
        Assert-Match -Text ($errors -join "`n") -Pattern $case.Pattern -Because "$($case.Why):错误文本必须点名参数与原因"
    }
    foreach ($bad in @(@{ WeChatAppId = 'wx 0123' }, @{ DouyinAppId = "tt0123`n" })) {
        $message = ''
        try { New-ContentGuardPlatformYaml @bad | Out-Null } catch { $message = $_.Exception.Message }
        Assert-Match -Text $message -Pattern '^Cannot render the Platform section of the content-guard ConfigMap: ' -Because '生成器用同一份规则纵深防御,必须 throw'
    }
    $passes = @(
        @{ Why = '都不给'; Args = @{} }
        @{ Why = '两个都给'; Args = @{ WeChatAppId = 'wx0123'; DouyinAppId = 'tt0123' } }
        @{ Why = '微信与 login 微信小游戏的 AppID 相同'; Args = @{ WeChatAppId = 'wx0123'; LoginWeChatMiniGameAppId = 'wx0123' } }
        @{ Why = '只给 login 那一边(无从比较)'; Args = @{ LoginWeChatMiniGameAppId = 'wx0123' } }
        @{ Why = '只给 content-guard 这一边(无从比较)'; Args = @{ WeChatAppId = 'wx0123' } }
    )
    foreach ($case in $passes) {
        $fnArgs = $case.Args
        $errors = @(Get-ContentGuardPlatformParamErrors @fnArgs)
        Assert-Equal -Expected 0 -Actual $errors.Count -Because "$($case.Why):合法组合必须放行(实际报错:$($errors -join ' | '))"
    }
    # 抖音的内容检测只带应用的调用凭据、不带玩家标识(go/content_guard/internal/platform/douyin.go),AppID 与 login 的不同也调得通:不比,也不收那个参数。
    $paramFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Get-ContentGuardPlatformParamErrors' }, $false)
    $paramNames = @($paramFn.Body.ParamBlock.Parameters | ForEach-Object { $_.Name.VariablePath.UserPath })
    Assert-Equal -Expected 'WeChatAppId,DouyinAppId,LoginWeChatMiniGameAppId' -Actual ($paramNames -join ',') -Because '只比微信:抖音不收 login 的 AppId'
}

Test-Case '纯函数 Resolve-ContentGuardPlatformAppSecret:任何档位缺失即 throw(dev 也没有回落值)并点名参数与环境变量;staging 短于 16 位、prod 占位串、首尾空白、${ 都拒绝且不回显值;合法值原样返回' {
    foreach ($platform in $ContentGuardPlatforms) {
        $envName = $platform.Env
        $saved = [System.Environment]::GetEnvironmentVariable($envName)
        try {
            $cases = @(
                @{ Why = 'dev 未设置'; Profile = 'dev'; Value = ''; Pattern = ([regex]::Escape($platform.Param) + ' needs the environment variable ' + $envName) }
                @{ Why = 'staging 未设置'; Profile = 'staging'; Value = ''; Pattern = ('ReleaseProfile=staging 要求从环境变量 ' + $envName) }
                @{ Why = 'staging 短于 16 位'; Profile = 'staging'; Value = 'cg-short-secret'; Pattern = ($envName + '.*长度 15 < 要求的 16'); NoEcho = $true }
                @{ Why = 'prod 占位串'; Profile = 'prod'; Value = 'change-me-in-production'; Pattern = ($envName + '.*仍是占位串') }
                @{ Why = 'dev 首尾空白'; Profile = 'dev'; Value = "$($platform.Secret) "; Pattern = ('The environment variable ' + $envName + ' has leading or trailing whitespace'); NoEcho = $true }
                @{ Why = 'prod 首尾空白'; Profile = 'prod'; Value = " $($platform.Secret)"; Pattern = ('The environment variable ' + $envName + ' has leading or trailing whitespace'); NoEcho = $true }
                @{ Why = 'dev 含 ${'; Profile = 'dev'; Value = 'contract-${CG_APP_SECRET}-0123'; Pattern = ('The environment variable ' + $envName + ' contains an unexpanded') }
            )
            foreach ($case in $cases) {
                [System.Environment]::SetEnvironmentVariable($envName, $case.Value)
                $message = ''
                try { Resolve-ContentGuardPlatformAppSecret -EnvName $envName -ParamName $platform.Param -Section $platform.Section -ReleaseProfile $case.Profile | Out-Null } catch { $message = $_.Exception.Message }
                Assert-Match -Text $message -Pattern $case.Pattern -Because "$($platform.Section) $($case.Why):必须在写操作之前 throw 并点名环境变量"
                if ($case.NoEcho) {
                    Assert-NotMatch -Text $message -Pattern ([regex]::Escape($case.Value.Trim())) -Because "$($platform.Section) $($case.Why):报错不回显密钥"
                }
            }
            foreach ($profileName in @('dev', 'staging', 'prod')) {
                [System.Environment]::SetEnvironmentVariable($envName, $platform.Secret)
                $got = Resolve-ContentGuardPlatformAppSecret -EnvName $envName -ParamName $platform.Param -Section $platform.Section -ReleaseProfile $profileName
                Assert-True -Condition ($got -ceq $platform.Secret) -Because "$($platform.Section) $profileName 档合法密钥必须原样返回(不 trim、不改写)"
            }
        }
        finally {
            [System.Environment]::SetEnvironmentVariable($envName, $saved)
        }
    }
}

Test-Case 'content-guard 外部平台审核不配(基线 dev infra-up):ConfigMap 没有 Platform,不注入这两把 AppSecret、不带指纹、不建 Secret,残留的 Secret 照删;清单不引用任何 Secret;摘要行写明都没开,DryRun 不查集群现状' {
    $out = [string]$guildInfraRun.Output
    $flat = ConvertTo-FlatManifest -Block (Select-ManifestByName -Output $out -Name 'go-svc-content-guard-config')
    $platformKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.content_guard.yaml.Platform')
    Assert-True -Condition ($platformKeys.Count -eq 0) -Because "没给参数 = 不写 Platform,只跑本地词库层(实际出现:$($platformKeys -join ', '))"
    $doc = Select-WorkloadSecretDoc -Output $out -Name 'content-guard' -Label 'dev 基线 content-guard'
    foreach ($platform in $ContentGuardPlatforms) {
        Assert-NoWorkloadSecret -Doc $doc -SecretName $platform.SecretName -Label 'dev 基线 content-guard'
        Assert-NotMatch -Text $out -Pattern ('# Secret ' + [regex]::Escape($platform.SecretName) + ' ') -Because "没接这个平台就不建 Secret $($platform.SecretName)"
        Assert-Match -Text $out -Pattern ('(?m)^\[dry-run\] kubectl delete secret ' + [regex]::Escape($platform.SecretName) + ' -n \S+ --ignore-not-found\s*$') -Because "不粘滞:上次接过、这次没给,要删掉残留的 Secret $($platform.SecretName)(集群里没有就是空操作)"
    }
    $manifest = [IO.File]::ReadAllText((Join-Path (Get-RepoRoot) 'deploy/k8s/manifests/go-svc/content-guard.yaml'))
    # 清单只引用部署托管的那把查渠道身份密钥(domain-service-secrets 的 account-directory-content-guard,部署总会补齐)。
    # 两个平台的 Secret 没接平台时不能要求它存在,接了才由 k8s_deploy.ps1 注入。
    # 非注释行(第一个非空白字符不是 #)里的 secretKeyRef:前导空白用原子组吃干净,行首就是 secretKeyRef(块式 valueFrom)也认,缩进的注释行不认。
    $manifestRefs = @([regex]::Matches($manifest, '(?m)^(?>[ \t]*)(?!#)[^\r\n]*secretKeyRef[^\r\n]*') | ForEach-Object { $_.Value.Trim() })
    Assert-Equal -Expected 'secretKeyRef: {name: domain-service-secrets, key: account-directory-content-guard, optional: false}' -Actual ($manifestRefs -join ' | ') -Because '清单只引用部署托管的查渠道身份密钥,不引用两个平台的 Secret'
    Assert-NotMatch -Text $manifest -Pattern '(?m)^[ \t]*-[ \t]+name:[ \t]*"?MMORPG_CONTENT_GUARD_' -Because '两把 AppSecret 的变量由 k8s_deploy.ps1 注入,清单里手写会被 Add-GoSvcSecretEnv 拒绝'
    Assert-Match -Text $out -Pattern 'content-guard platform review: wechat=False douyin=False' -Because '写路径入口要写明两个平台都没开'
    Assert-Match -Text $out -Pattern '\[dry-run\] Skipping content-guard platform review' -Because 'DryRun 不查集群现状,只打一行说明(真跑时防误关闸在任何写操作之前查)'
}

Test-Case '端到端 dev 档接微信 + 抖音(infra-up):ConfigMap 写 Platform 两段(AppID + 变量名)与账号目录连接,两把 AppSecret 原文不进输出,各经 infra namespace 的单键 Secret 注入并带指纹,Secret 先于引用、各写一次,开着的平台不删 Secret;摘要行写明都开了' {
    $run = $contentGuardPlatformDevRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "dev 档接两个平台并给了 AppSecret 必须成功。输出: $($run.Output)"
    $out = [string]$run.Output

    $cmBlock = Select-ManifestByName -Output $out -Name 'go-svc-content-guard-config'
    $flat = ConvertTo-FlatManifest -Block $cmBlock
    $expected = [ordered]@{
        'data.content_guard.yaml.Platform.WeChat.AppID'        = $ContentGuardWeChatTestAppId
        'data.content_guard.yaml.Platform.WeChat.AppSecretEnv' = 'MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET'
        'data.content_guard.yaml.Platform.Douyin.AppID'        = $ContentGuardDouyinTestAppId
        'data.content_guard.yaml.Platform.Douyin.AppSecretEnv' = 'MMORPG_CONTENT_GUARD_DOUYIN_APP_SECRET'
    }
    foreach ($key in $expected.Keys) {
        $actual = Get-FlatValue -Flat $flat -KeyPath $key
        Assert-True -Condition ($actual -ceq $expected[$key]) -Because "$key 期望 '$($expected[$key])',实际 '$actual'"
    }
    $leafKeys = @(Get-FlatSubtreeKeys -Flat $flat -Path 'data.content_guard.yaml.Platform' | Where-Object { $flat.Scalars[$_] -ne '' })
    Assert-Equal -Expected ($expected.Keys -join ',') -Actual ($leafKeys -join ',') -Because 'Platform 下只有这四个值:不写内联密钥,不写时限与地址'
    Assert-Equal -Expected 1 -Actual ([regex]::Matches($cmBlock, '(?m)^ {4}Platform:[ ]*\r?$').Count) -Because 'content_guard.yaml 里顶层 Platform: 只能有一个'
    Assert-Equal -Expected 'dataservice.rpc' -Actual (Get-FlatValue -Flat $flat -KeyPath 'data.content_guard.yaml.DataServiceRpc.Etcd.Key') -Because '接了平台要能查账号目录(DataServiceRpc),没有它服务拒绝启动'
    foreach ($platform in $ContentGuardPlatforms) {
        Assert-True -Condition (-not $out.Contains($platform.Secret)) -Because "$($platform.Section) 的 AppSecret 只经 Secret 进容器:ConfigMap、Secret 意图行、指纹注解、日志里都不得有原文"
    }

    $doc = Select-WorkloadSecretDoc -Output $out -Name 'content-guard' -Label 'dev 平台审核 content-guard'
    foreach ($platform in $ContentGuardPlatforms) {
        $secretName = $platform.SecretName
        Assert-WorkloadSecretEnvRef -Doc $doc -SecretName $secretName -Label 'dev 平台审核 content-guard'
        Assert-WorkloadSecretHash -Doc $doc -SecretName $secretName -Value $platform.Secret -Label 'dev 平台审核 content-guard'
        $pattern = '(?m)^\[dry-run\] kubectl apply -n contract-battle-infra -f -   # Secret ' + [regex]::Escape($secretName) + ' \(key secret; value hidden\)'
        $line = [regex]::Match($out, $pattern)
        $firstRef = $out.IndexOf("- name: $($platform.Env)")
        Assert-True -Condition ($line.Success -and $firstRef -gt $line.Index) -Because "infra namespace 的 Secret $secretName 必须先于引用它的 content-guard 落地(secretKeyRef 不是 optional)"
        Assert-Equal -Expected 1 -Actual ([regex]::Matches($out, $pattern).Count) -Because "同一次运行里 Secret $secretName 只写一次"
        Assert-NotMatch -Text $out -Pattern ('kubectl delete secret ' + [regex]::Escape($secretName) + ' ') -Because "开着的平台不删自己要用的 Secret $secretName"
    }
    Assert-Match -Text $out -Pattern 'content-guard platform review: wechat=True douyin=True' -Because '写路径入口要写明两个平台都开了(只展示开没开,不展示密钥)'
}

Test-Case '端到端负向:dev 档给了 -ContentGuardWeChatAppId 却没设 MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET,在任何 kubectl 写操作之前拒绝(没有回落值)' {
    $run = $contentGuardPlatformNoSecretRun
    Assert-True -Condition ($run.ExitCode -ne 0) -Because "缺微信 AppSecret 必须阻断:content-guard 对缺失的 AppSecretEnv 拒绝启动。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern '-ContentGuardWeChatAppId needs the environment variable MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET' -Because '错误必须点名参数与缺哪个环境变量'
    Assert-NotMatch -Text $run.Output -Pattern '\[dry-run\] kubectl [^\r\n]*\b(apply|create|delete|patch|replace)\b' -Because '密钥解析(Initialize-InjectedSecrets)先于任何写操作,不留半截部署'
}

Test-Case 'zone-up 不部署全局服务:给了 -ContentGuardWeChatAppId 只告警「不生效」,不解析它的 AppSecret(没设环境变量也照常部署),不打开关摘要' {
    $run = $contentGuardPlatformZoneRun
    Assert-Equal -Expected 0 -Actual $run.ExitCode -Because "zone-up 不部署 content-guard,不能因为它的 AppSecret 没设而被挡。输出: $($run.Output)"
    Assert-Match -Text $run.Output -Pattern '\[content-guard\]PlatformReview=ignored' -Because '给了不生效的参数要告警'
    Assert-True -Condition ($null -eq (Select-ManifestByName -Output $run.Output -Name 'go-svc-content-guard-config')) -Because 'zone-up 不生成 content-guard 的 ConfigMap'
    Assert-NotMatch -Text $run.Output -Pattern 'content-guard platform review: wechat=' -Because '摘要只说本次部署的 content-guard,不部署就不打'
}

Test-Case '纯函数 ConvertFrom-ContentGuardPlatformYaml:读回生成器写的 Platform 段;没有 Platform 时 Present 为假;顶格键大小写或引号不是生成器的写法、出现两次、同一行带值、段里读不到 AppID,都记进 Errors(判不出,不能当作没开)' {
    $none = ConvertFrom-ContentGuardPlatformYaml -ConfigYaml "Name: content_guard.rpc`nTimeout: 3000`n"
    Assert-True -Condition (-not $none.Present -and $none.WeChatAppId -eq '' -and $none.DouyinAppId -eq '' -and @($none.Errors).Count -eq 0) -Because '没有 Platform 段 = 线上没接平台'
    Assert-True -Condition (-not (ConvertFrom-ContentGuardPlatformYaml -ConfigYaml '').Present) -Because '空文本(ConfigMap 不存在)= 没接'
    $generated = "Name: content_guard.rpc`n" + (New-ContentGuardPlatformYaml -WeChatAppId $ContentGuardWeChatTestAppId -DouyinAppId $ContentGuardDouyinTestAppId) + "`nTelemetry:`n  Disabled: true`n"
    $live = ConvertFrom-ContentGuardPlatformYaml -ConfigYaml $generated
    Assert-True -Condition ($live.Present -and $live.WeChatAppId -ceq $ContentGuardWeChatTestAppId -and $live.DouyinAppId -ceq $ContentGuardDouyinTestAppId -and @($live.Errors).Count -eq 0) -Because '生成器写的段要原样读回(防误关闸按它比对)'
    $wechatOnly = ConvertFrom-ContentGuardPlatformYaml -ConfigYaml (New-ContentGuardPlatformYaml -WeChatAppId $ContentGuardWeChatTestAppId)
    Assert-True -Condition ($wechatOnly.Present -and $wechatOnly.WeChatAppId -ceq $ContentGuardWeChatTestAppId -and $wechatOnly.DouyinAppId -eq '' -and @($wechatOnly.Errors).Count -eq 0) -Because '只接微信时抖音读成空串,不算认不出'
    foreach ($case in @(
            @{ Why = '顶格键小写(go-zero 照样生效)'; Yaml = "platform:`n  WeChat:`n    AppID: `"wx0123`"`n" }
            @{ Why = '顶格键带引号'; Yaml = "`"Platform`":`n  WeChat:`n    AppID: `"wx0123`"`n" }
            @{ Why = '出现两次'; Yaml = "Platform:`n  WeChat:`n    AppID: `"wx0123`"`nPlatform:`n  Douyin:`n    AppID: `"tt0123`"`n" }
            @{ Why = '同一行带值'; Yaml = "Platform: {}`n" }
            @{ Why = '段里读不到 AppID'; Yaml = "Platform:`n  WeChat:`n    AppSecretEnv: `"MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET`"`n" }
        )) {
        $parsed = ConvertFrom-ContentGuardPlatformYaml -ConfigYaml $case.Yaml
        Assert-True -Condition ($parsed.Present -and @($parsed.Errors).Count -ge 1) -Because "$($case.Why):必须记进 Errors(判不出就 fail-closed)"
    }
}

Test-Case '纯函数 Get-ContentGuardPlatformDrift:线上没接、本次新开或照传都不拦;漏传(会关掉)、换了 AppID、线上段认不出都要确认,并给出照传现状的参数串;认不出的值不拼进命令行' {
    $liveBoth = [pscustomobject]@{ Present = $true; WeChatAppId = 'wxlive01'; DouyinAppId = 'ttlive01'; Errors = [string[]]@() }
    $liveNone = [pscustomobject]@{ Present = $false; WeChatAppId = ''; DouyinAppId = ''; Errors = [string[]]@() }
    $liveUnreadable = [pscustomobject]@{ Present = $true; WeChatAppId = ''; DouyinAppId = ''; Errors = [string[]]@('shape') }
    $cases = @(
        @{ Why = '线上没接、本次新开'; Live = $liveNone; Args = @{ WeChatAppId = 'wxnew01' }; Drifts = 0 }
        @{ Why = '线上没接、本次也不给'; Live = $liveNone; Args = @{}; Drifts = 0 }
        @{ Why = '照传现状'; Live = $liveBoth; Args = @{ WeChatAppId = 'wxlive01'; DouyinAppId = 'ttlive01' }; Drifts = 0 }
        @{ Why = '两个都漏传'; Live = $liveBoth; Args = @{}; Drifts = 2; Pattern = 'platform review on WeChat is on .*-ContentGuardWeChatAppId was not given: this deployment switches it off' }
        @{ Why = '漏传抖音'; Live = $liveBoth; Args = @{ WeChatAppId = 'wxlive01' }; Drifts = 1; Pattern = 'platform review on Douyin is on .*deletes the Secret content-guard-douyin' }
        @{ Why = '换了微信的 AppID'; Live = $liveBoth; Args = @{ WeChatAppId = 'wxother01'; DouyinAppId = 'ttlive01' }; Drifts = 1; Pattern = 'Platform\.WeChat\.AppID differs from the live one' }
        @{ Why = '只差大小写也算换了(按字节比)'; Live = $liveBoth; Args = @{ WeChatAppId = 'WXLIVE01'; DouyinAppId = 'ttlive01' }; Drifts = 1; Pattern = 'Platform\.WeChat\.AppID differs' }
        @{ Why = '线上段认不出'; Live = $liveUnreadable; Args = @{ WeChatAppId = 'wxnew01' }; Drifts = 1; Pattern = 'cannot be read \(shape\)' }
    )
    foreach ($case in $cases) {
        $fnArgs = $case.Args
        $drift = Get-ContentGuardPlatformDrift -Live $case.Live @fnArgs
        Assert-Equal -Expected $case.Drifts -Actual (@($drift.Drifts).Count) -Because "$($case.Why):差异条数"
        if ($case.Pattern) {
            Assert-Match -Text ($drift.Drifts -join "`n") -Pattern $case.Pattern -Because "$($case.Why):文本要点名平台、参数与后果"
        }
    }
    Assert-Equal -Expected '-ContentGuardWeChatAppId wxlive01 -ContentGuardDouyinAppId ttlive01' -Actual (Get-ContentGuardPlatformDrift -Live $liveBoth).KeepArgs -Because '照传串按线上值拼,先微信后抖音'
    $odd = Get-ContentGuardPlatformDrift -Live ([pscustomobject]@{ Present = $true; WeChatAppId = 'wx 0123'; DouyinAppId = ''; Errors = [string[]]@() })
    Assert-Equal -Expected '-ContentGuardWeChatAppId <see ConfigMap>' -Actual $odd.KeepArgs -Because '认不出的值不原样拼进命令行'
}

Test-Case '防误关闸 Assert-ContentGuardPlatformClusterState:线上接着平台而本次漏传,在任何写操作之前拒绝并给出照传串与确认开关;加 -ConfirmContentGuardPlatformChange 只告警放行;线上没接或照传不拦' {
    $InfraNamespace = 'contract-cg-infra'
    $ContentGuardWeChatAppId = ''
    $ContentGuardDouyinAppId = ''
    $ConfirmContentGuardPlatformChange = $false
    $script:ContentGuardLiveFixture = [pscustomobject]@{ Present = $true; WeChatAppId = 'wxlive01'; DouyinAppId = ''; Errors = [string[]]@() }
    $message = ''
    try { Assert-ContentGuardPlatformClusterState } catch { $message = $_.Exception.Message }
    Assert-Match -Text $message -Pattern '^content-guard platform review cluster-state check failed; nothing was written\.' -Because '线上接着微信、本次漏传:必须在写操作之前拒绝'
    Assert-Match -Text $message -Pattern 'namespace contract-cg-infra: ' -Because '报错点名 namespace'
    Assert-Match -Text $message -Pattern 'To keep the live setup pass -ContentGuardWeChatAppId wxlive01;' -Because '报错给出照传现状的参数串'
    Assert-Match -Text $message -Pattern 'add -ConfirmContentGuardPlatformChange' -Because '报错点名确认开关'

    $ConfirmContentGuardPlatformChange = $true
    $message = ''
    $captured = @()
    try { $captured = @(Assert-ContentGuardPlatformClusterState 3>&1) } catch { $message = $_.Exception.Message }
    Assert-Equal -Expected '' -Actual $message -Because '加了确认开关只告警放行'
    Assert-Match -Text (($captured | ForEach-Object { [string]$_ }) -join "`n") -Pattern '\[content-guard\]PlatformChange=confirmed: ' -Because '放行时要告警,写明放行了什么'

    $ConfirmContentGuardPlatformChange = $false
    $ContentGuardWeChatAppId = 'wxlive01'
    $message = ''
    try { Assert-ContentGuardPlatformClusterState } catch { $message = $_.Exception.Message }
    Assert-Equal -Expected '' -Actual $message -Because '照传现状不拦'

    $script:ContentGuardLiveFixture = [pscustomobject]@{ Present = $false; WeChatAppId = ''; DouyinAppId = ''; Errors = [string[]]@() }
    $ContentGuardWeChatAppId = ''
    $message = ''
    try { Assert-ContentGuardPlatformClusterState } catch { $message = $_.Exception.Message }
    Assert-Equal -Expected '' -Actual $message -Because '线上没接(首次部署、ConfigMap 不存在)不拦'
}

Test-Case 'content-guard 平台审核源码形状:写路径入口在密钥解析之前调预检,DryRun 不查集群;两把 AppSecret 只在 Initialize-InjectedSecrets 解析、只在部署全局 Go 服务且给了对应 AppID 时;删残留用的 Secret 名就是工作负载密钥目录的键' {
    $preflightCalls = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Assert-ContentGuardPlatformPreflight' }, $true))
    Assert-Equal -Expected 1 -Actual $preflightCalls.Count -Because '写路径入口只调一次预检'
    $initCalls = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Initialize-InjectedSecrets' }, $true))
    Assert-True -Condition ($initCalls.Count -ge 1) -Because '夹具前提:写路径入口调 Initialize-InjectedSecrets'
    foreach ($initCall in $initCalls) {
        Assert-True -Condition ($preflightCalls[0].Extent.StartOffset -lt $initCall.Extent.StartOffset) -Because '参数形状与防误关闸排在密钥解析之前:报的是参数或线上现状的原因,不是「缺环境变量」'
    }
    $preflight = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Assert-ContentGuardPlatformPreflight' }, $false)
    $dryRunAt = $preflight.Extent.Text.IndexOf('if ($DryRun)')
    $assertAt = $preflight.Extent.Text.IndexOf('Assert-ContentGuardPlatformClusterState')
    Assert-True -Condition ($dryRunAt -ge 0 -and $assertAt -gt $dryRunAt) -Because 'DryRun 先返回、不查集群;真跑才进防误关闸'
    Assert-True -Condition ($preflight.Extent.Text.Contains('Test-GlobalGoSvcDeployed')) -Because '只在本次部署全局 Go 服务时查'

    $initFn = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Initialize-InjectedSecrets' }, $false)
    $resolveCalls = @($deadlineDeployAst.FindAll({ param($a) $a -is [System.Management.Automation.Language.CommandAst] -and $a.GetCommandName() -eq 'Resolve-ContentGuardPlatformAppSecret' }, $true))
    Assert-Equal -Expected 2 -Actual $resolveCalls.Count -Because '两个平台各解析一次,没有第三处'
    $guardedBy = @()
    foreach ($call in $resolveCalls) {
        Assert-True -Condition ($call.Extent.StartOffset -gt $initFn.Extent.StartOffset -and $call.Extent.EndOffset -lt $initFn.Extent.EndOffset) -Because '解析在 Initialize-InjectedSecrets 里(写路径入口懒解析,*-down / *-status 不被它挡住)'
        $guard = $call.Parent
        while ($null -ne $guard -and $guard -isnot [System.Management.Automation.Language.IfStatementAst]) { $guard = $guard.Parent }
        Assert-True -Condition ($null -ne $guard) -Because '解析必须包在 if 里'
        $condition = $guard.Clauses[0].Item1.Extent.Text
        $platform = @($ContentGuardPlatforms | Where-Object { $call.Extent.Text.Contains($_.Env) })
        Assert-Equal -Expected 1 -Actual $platform.Count -Because "每次解析读的是两个环境变量里的一个(实际调用:$($call.Extent.Text))"
        $appIdVariable = '$ContentGuard' + $platform[0].Section + 'AppId'
        Assert-True -Condition ($condition.Contains($appIdVariable) -and $condition.Contains('Test-GlobalGoSvcDeployed')) -Because "只在部署全局 Go 服务且给了 $($platform[0].Param) 时解析(实际条件:$condition)"
        Assert-True -Condition ($call.Extent.Text.Contains('"' + $platform[0].Param + '"')) -Because "报错里点名的参数必须是 $($platform[0].Param)"
        $guardedBy += $platform[0].Section
    }
    Assert-Equal -Expected 'Douyin,WeChat' -Actual ((@($guardedBy | Sort-Object)) -join ',') -Because '两个平台各一处'

    $applyOne = $deadlineDeployAst.Find({ param($a) $a -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $a.Name -eq 'Apply-OneGoSvc' }, $false)
    $deleted = @([regex]::Matches($applyOne.Extent.Text, '"delete", "secret", "(?<name>content-guard-[a-z]+)"') | ForEach-Object { $_.Groups['name'].Value })
    Assert-Equal -Expected 'content-guard-douyin,content-guard-wechat' -Actual ((@($deleted | Sort-Object)) -join ',') -Because 'Apply-OneGoSvc 删残留的 Secret 名必须是目录表的键(名字不一致就删不到),各一处'
}


Test-Case 'gateway 官方通行证回调密钥没设(基线):不注入 MMORPG_GATEWAY_PASSPORT_WEBHOOK_SECRET、不带指纹,残留的 Secret gateway-passport-webhook 照删(入口回 404,official-passport-registration.md §3.7)' {
    $doc = Select-WorkloadSecretDoc -Output $devOut -Name 'gateway' -Label 'dev 基线 gateway'
    Assert-NoWorkloadSecret -Doc $doc -SecretName 'gateway-passport-webhook' -Label 'dev 基线 gateway'
    Assert-NotMatch -Text $devOut -Pattern '# Secret gateway-passport-webhook ' -Because '没设环境变量就不建 Secret'
    Assert-Match -Text $devOut -Pattern '(?m)^\[dry-run\] kubectl delete secret gateway-passport-webhook -n \S+ --ignore-not-found\s*$' -Because '不粘滞:上次开过、这次没设,要删掉残留的回调密钥 Secret'
}
exit (Complete-TestRun -SuiteName "k8s_deploy contract")
