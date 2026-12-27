#requires -Version 7
<#
.SYNOPSIS
    本机 compose(deploy/docker-compose.yml)与调试栈(deploy/debug/compose.game.yml)的基础设施镜像必须与 K8s 清单逐字相同:
    kafka、mysql、redis(dev 单实例、match 私有集群、玩家域与控制集群同一个镜像),K8s 一侧钉到补丁版本与摘要。

.DESCRIPTION
    只读仓库里的静态文件:不调用 docker,不访问集群或网络。

    事实源是 K8s 清单,compose 一侧只许跟着它走。本测试不写死任何版本号:换版本时 K8s 与 compose 同批改,测试不用动;
    只改了一边就红。调试栈允许用环境变量覆盖镜像(${MYSQL_IMAGE:-…}),核对的是缺省值。

    K8s 一侧必须写成「补丁版本@sha256:摘要」:8.0、7.2、latest 这类标签会被重推,不同机器、不同时间拉到的可能是不同版本。
    Redis 只有一组:生产只剩 Redis Cluster(docs/design/redis-cluster-all-domains-20261110.md §0 第 1 条),dev 与本机的单实例
    顶替的就是它们,所以单实例、match 私有集群、玩家域与控制集群必须是同一个镜像,基准取玩家域与控制集群的 redis-cluster.yaml。

    不在这里守的:etcd 由 etcd_maintenance_contract.tests.ps1 守;本机开发集群 deploy/compose.redis-cluster.yml 由
    redis_player_cluster_contract.tests.ps1 守(它也要求与 redis-cluster.yaml 同一个镜像)。

    来由(2026-12-11):本机 kafka 容器停在 4.0.0,kafka-go 只发 JoinGroup v1,三个消费组八天没入过组;查下去发现调试栈的
    mysql、kafka 还是浮动的 latest,本机 compose 的 match 集群还是 7.2(K8s 11-12 已升 8.10.2)。三处都是「改了 K8s、漏了 compose」,
    文档里写着「四处同改」也没挡住。见 docs/design/kafka-bound-consumer-group.md §16.10。同日又把 mysql、redis 从只钉标签改成钉摘要,
    单实例 redis 从 dev 的 7.2 改成线上集群的 8.10.2,见同一文档 §16.11。

.EXAMPLE
    pwsh -NoProfile -File tools/scripts/tests/infra_image_pin_contract.tests.ps1
#>

$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"

# 路径一律正斜杠 + Join-Path:CI 在 ubuntu 上跑(.github/workflows/deploy-config-tests.yml)。
$script:RepoRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../..'))
$script:InfraDir = Join-Path $script:RepoRoot 'deploy/k8s/manifests/infra'
$script:ComposePath = Join-Path $script:RepoRoot 'deploy/docker-compose.yml'
$script:DebugComposePath = Join-Path $script:RepoRoot 'deploy/debug/compose.game.yml'

# 读文件放在各用例里调用:文件缺失时每条用例各自报红,而不是整个脚本中断。
function Read-RepoText {
    param([Parameter(Mandatory = $true)][string]$Path)
    if (-not (Test-Path -LiteralPath $Path)) { throw "找不到 $Path" }
    return ([IO.File]::ReadAllText($Path) -replace "`r`n", "`n")
}

# K8s 清单里某个镜像仓库的引用。一份清单里同一个仓库只许有一个取值(节点、等待、建群几处必须同一个);
# 按仓库名挑,所以同一份清单里的 busybox、redis_exporter 这类辅助镜像不算在内。
function Get-ManifestImage {
    param([Parameter(Mandatory = $true)][string]$File, [Parameter(Mandatory = $true)][string]$Repository)
    $text = Read-RepoText (Join-Path $script:InfraDir $File)
    $pattern = '(?m)^\s*image:\s*(' + [regex]::Escape($Repository) + ':[^\s#]+)'
    $values = @([regex]::Matches($text, $pattern) | ForEach-Object { $_.Groups[1].Value } | Sort-Object -Unique)
    if ($values.Count -ne 1) { throw "$File 里 $Repository 的镜像应当恰好一个取值,实际 $($values.Count) 个:$($values -join ', ')" }
    return $values[0]
}

# compose 里某个服务的 image。只在顶层 services 段里找服务块:调试栈在它前面的 x-* 锚点里有同样缩进的
# depends_on 条目(`  redis:` 等),从文件头找会取错。调试栈的 ${VAR:-缺省} 取缺省值。
function Get-ComposeImage {
    param([Parameter(Mandatory = $true)][string]$Path, [Parameter(Mandatory = $true)][string]$Service)
    $file = [IO.Path]::GetFileName($Path)
    $lines = (Read-RepoText $Path) -split "`n"
    $start = -1
    $inServices = $false
    for ($i = 0; $i -lt $lines.Count; $i++) {
        if ($lines[$i] -match '^services:\s*$') { $inServices = $true; continue }
        if (-not $inServices) { continue }
        if ($lines[$i] -match '^[^\s#]') { break }
        if ($lines[$i] -match ('^  ' + [regex]::Escape($Service) + ':\s*$')) { $start = $i; break }
    }
    if ($start -lt 0) { throw "$file 的 services 段里找不到服务 $Service" }

    $images = [System.Collections.Generic.List[string]]::new()
    for ($i = $start + 1; $i -lt $lines.Count; $i++) {
        $line = $lines[$i]
        $isKeyLine = $line.Trim().Length -gt 0 -and -not $line.TrimStart().StartsWith('#')
        if ($isKeyLine -and ($line.Length - $line.TrimStart().Length) -le 2) { break }
        if ($line -match '^\s*image:\s*([^\s#]+)\s*(?:#.*)?$') { $images.Add($Matches[1]) }
    }
    if ($images.Count -ne 1) { throw "$file 的 $Service 应当恰好一行 image,实际 $($images.Count) 行" }
    if ($images[0] -match '^\$\{[A-Z_]+:-([^}]+)\}$') { return $Matches[1] }
    if ($images[0].Contains('$')) { throw "$file 的 $Service 的 image 是 '$($images[0])':要么写死,要么写成 `${变量:-缺省},缺省值才能核对" }
    return $images[0]
}

# 每一组:K8s 清单是事实源(第一份是基准),其余清单与 compose 两边的服务逐个对它。
$script:PinGroups = @(
    @{ Label = 'kafka'; Repository = 'apache/kafka'
       Manifests = @('kafka.yaml', 'kafka-topic-init.yaml')
       Compose = @('kafka', 'kafka-topic-init'); Debug = @('kafka', 'kafka-init') }
    @{ Label = 'mysql'; Repository = 'mysql'
       Manifests = @('mysql.yaml', 'mysql-backup-cronjob.yaml')
       Compose = @('mysql'); Debug = @('mysql') }
    @{ Label = 'redis'; Repository = 'redis'
       Manifests = @('redis-cluster.yaml', 'redis-match-cluster.yaml', 'redis.yaml')
       Compose = @('redis', 'redis-cluster-0', 'redis-cluster-1', 'redis-cluster-2', 'redis-cluster-3', 'redis-cluster-4', 'redis-cluster-5', 'redis-cluster-init')
       Debug = @('redis') }
)

Write-Host "== 基础设施镜像:本机 compose 与调试栈逐字跟随 K8s 清单 =="

foreach ($group in $script:PinGroups) {
    Test-Case "$($group.Label):本机 compose 与调试栈的镜像与 K8s 清单逐字相同,K8s 一侧钉到补丁版本与摘要" {
        $images = [ordered]@{}
        foreach ($file in $group.Manifests) { $images["K8s $file"] = Get-ManifestImage -File $file -Repository $group.Repository }
        foreach ($service in $group.Compose) { $images["deploy/docker-compose.yml 的 $service"] = Get-ComposeImage -Path $script:ComposePath -Service $service }
        foreach ($service in $group.Debug) { $images["deploy/debug/compose.game.yml 的 $service(缺省值)"] = Get-ComposeImage -Path $script:DebugComposePath -Service $service }

        $reference = @($images.Values)[0]
        Assert-Match -Text $reference -Pattern ('^' + [regex]::Escape($group.Repository) + ':\d+\.\d+\.\d+@sha256:[0-9a-f]{64}$') -Because "K8s 一侧要写成「补丁版本@sha256:摘要」:latest、8.0 这类标签会被重推,各机器缓存的版本说不清。实际 '$reference'"
        foreach ($where in $images.Keys) {
            Assert-Equal -Expected $reference -Actual $images[$where] -Because "$where 必须与 K8s 清单同一个镜像引用:本机与线上跑同一个版本,换版本时同批改"
        }
    }
}

# 上面只逐字比对有 K8s 清单可跟的三组。没有清单可跟的服务只有本机 compose 用(nacos 原来一直挂着 latest),这里按「每一个镜像」查。
Test-Case '本机 compose 的每个镜像都钉到版本与摘要,没有 latest 这类会被重推的标签' {
    $images = @([regex]::Matches((Read-RepoText $script:ComposePath), '(?m)^\s*image:\s*([^\s#]+)') | ForEach-Object { $_.Groups[1].Value } | Sort-Object -Unique)
    Assert-True ($images.Count -ge 4) "至少应读到 kafka、redis、mysql、etcd 四个镜像,实际 $($images.Count) 个:读法和文件写法对不上"
    foreach ($image in $images) {
        Assert-Match -Text $image -Pattern ':v?\d+\.\d+\.\d+@sha256:[0-9a-f]{64}$' -Because "'$image' 要写成「补丁版本@sha256:摘要」"
    }
}

exit (Complete-TestRun -SuiteName 'infra_image_pin_contract')
