#Requires -Version 7.0
<#
.SYNOPSIS
    本机一键增量编译并启动服务器（默认单区 1 区；仅重编有改动的 C++ / Go / Java 模块）。
.DESCRIPTION
    1. 自动检测 C++（仅 gate / scene / battle 三个服务端节点，跳过全部测试工程）、
       Go（区分公共包全量缓存构建与单服务精准增量构建）与 Java 网关（gateway_node）是否有源码更新或产物缺失。
    2. 仅停止即将被重编模块的运行中进程，避免 Windows 链接写锁（LNK1104 / Access denied），未改动模块不重编也不误杀。
    3. 默认各端服务端均采用双核编译（C++: /m:1 + MultiProcessorCompilation=true + ProcessorNumber=2；Go: GOMAXPROCS=2 / -p=2；Java: mvn -T 2）兼顾速度与功耗；如需放开全核并行传 -ParallelCompile。
    4. 编译通过后复用 tools/scripts/start_game.ps1 启动并验活（保留现有数据）。
#>
[CmdletBinding()]
param(
    [string[]]$Zones = @('1'),
    [ValidateSet('Debug', 'Release')][string]$Configuration = 'Debug',
    [switch]$SkipCpp,
    [switch]$SkipGo,
    [switch]$SkipJava,
    [switch]$SkipStart,
    [switch]$ForceBuild,
    [switch]$ParallelCompile,
    [switch]$OpenClient,
    [string]$ClientPath = '',
    [ValidateSet('1', '0')][string]$GateRouterMode = '1',
    [switch]$DryRun
)

$ErrorActionPreference = 'Stop'
$serverRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../..'))

function Write-BuildStep([string]$Message) {
    Write-Host "`n[$(Get-Date -Format HH:mm:ss)] $Message" -ForegroundColor Cyan
}

function Get-LatestSourceInfo {
    param(
        [string[]]$Directories = @(),
        [string[]]$Files = @(),
        [string[]]$IncludeExtensions = @(),
        [string[]]$ExcludeDirNames = @('.git', '.vs', 'build', 'bin', 'lib', 'obj', 'x64', 'Debug', 'Release', 'target', 'vendor'),
        [string[]]$ExcludeFileSuffixes = @()
    )

    $extSet = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    foreach ($ext in $IncludeExtensions) { [void]$extSet.Add($ext) }

    $excludeSet = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    foreach ($dirName in $ExcludeDirNames) { [void]$excludeSet.Add($dirName) }

    $latestUtc = [datetime]::MinValue
    $latestPath = ''

    foreach ($filePath in $Files) {
        if (-not [string]::IsNullOrWhiteSpace($filePath) -and (Test-Path -LiteralPath $filePath -PathType Leaf)) {
            $utc = [IO.File]::GetLastWriteTimeUtc($filePath)
            if ($utc -gt $latestUtc) {
                $latestUtc = $utc
                $latestPath = $filePath
            }
        }
    }

    $stack = [Collections.Generic.Stack[string]]::new()
    foreach ($dir in $Directories) {
        if (-not [string]::IsNullOrWhiteSpace($dir) -and (Test-Path -LiteralPath $dir -PathType Container)) {
            $stack.Push([IO.Path]::GetFullPath($dir))
        }
    }

    while ($stack.Count -gt 0) {
        $current = $stack.Pop()
        try {
            foreach ($subDir in [IO.Directory]::EnumerateDirectories($current)) {
                $leaf = [IO.Path]::GetFileName($subDir)
                if (-not $excludeSet.Contains($leaf)) {
                    $stack.Push($subDir)
                }
            }
            foreach ($filePath in [IO.Directory]::EnumerateFiles($current)) {
                $fileName = [IO.Path]::GetFileName($filePath)
                if ($extSet.Count -gt 0) {
                    $ext = [IO.Path]::GetExtension($fileName)
                    if (-not $extSet.Contains($ext)) { continue }
                }
                $excludedSuffix = $false
                foreach ($suffix in $ExcludeFileSuffixes) {
                    if ($fileName.EndsWith($suffix, [StringComparison]::OrdinalIgnoreCase)) {
                        $excludedSuffix = $true
                        break
                    }
                }
                if ($excludedSuffix) { continue }

                $utc = [IO.File]::GetLastWriteTimeUtc($filePath)
                if ($utc -gt $latestUtc) {
                    $latestUtc = $utc
                    $latestPath = $filePath
                }
            }
        } catch [UnauthorizedAccessException] {
            continue
        }
    }

    return [pscustomobject]@{
        LatestUtc  = $latestUtc
        LatestPath = $latestPath
    }
}

function Get-StampBaselineUtc {
    param(
        [datetime]$OldestArtifactUtc,
        [string]$StampPath
    )
    if (-not [string]::IsNullOrWhiteSpace($StampPath) -and (Test-Path -LiteralPath $StampPath -PathType Leaf)) {
        $stampUtc = [IO.File]::GetLastWriteTimeUtc($StampPath)
        if ($stampUtc -gt $OldestArtifactUtc) {
            return $stampUtc
        }
    }
    return $OldestArtifactUtc
}

function Get-CppBuildPlan {
    param(
        [Parameter(Mandatory = $true)][string]$RepoRoot,
        [bool]$Force = $false,
        [string]$ConfigurationName = 'Debug'
    )

    $targets = @('gate', 'scene', 'battle')
    $missing = [Collections.Generic.List[string]]::new()
    $oldestExeUtc = [datetime]::MaxValue

    foreach ($node in $targets) {
        $exePath = Join-Path $RepoRoot "bin/$node.exe"
        if (-not (Test-Path -LiteralPath $exePath -PathType Leaf)) {
            $missing.Add("bin/$node.exe")
        } else {
            $utc = [IO.File]::GetLastWriteTimeUtc($exePath)
            if ($utc -lt $oldestExeUtc) { $oldestExeUtc = $utc }
        }
    }

    if ($Force) {
        return [pscustomobject]@{ NeedsBuild = $true; Reason = 'forced'; Missing = @($missing); NewestFile = '' }
    }
    if ($missing.Count -gt 0) {
        return [pscustomobject]@{ NeedsBuild = $true; Reason = "missing: $($missing -join ', ')"; Missing = @($missing); NewestFile = '' }
    }

    $stampPath = Join-Path $RepoRoot "run/last_cpp_build_${ConfigurationName}.stamp"
    $baselineUtc = Get-StampBaselineUtc -OldestArtifactUtc $oldestExeUtc -StampPath $stampPath

    $sourceInfo = Get-LatestSourceInfo `
        -Directories @((Join-Path $RepoRoot 'cpp'), (Join-Path $RepoRoot 'third_party/muduo')) `
        -Files @((Join-Path $RepoRoot 'game.sln'), (Join-Path $RepoRoot 'Directory.Build.props'), (Join-Path $RepoRoot 'Directory.Build.targets')) `
        -IncludeExtensions @('.h', '.hpp', '.hh', '.inl', '.c', '.cc', '.cpp', '.cxx', '.vcxproj', '.props', '.targets', '.sln') `
        -ExcludeDirNames @('.git', '.vs', 'build', 'bin', 'lib', 'obj', 'x64', 'Debug', 'Release', 'tests')

    if ($sourceInfo.LatestUtc -gt $baselineUtc) {
        $rel = [IO.Path]::GetRelativePath($RepoRoot, $sourceInfo.LatestPath)
        return [pscustomobject]@{ NeedsBuild = $true; Reason = "source updated: $rel"; Missing = @(); NewestFile = $rel }
    }

    return [pscustomobject]@{ NeedsBuild = $false; Reason = 'up-to-date'; Missing = @(); NewestFile = '' }
}

function Get-GoBuildPlan {
    param(
        [Parameter(Mandatory = $true)][string]$RepoRoot,
        [bool]$Force = $false
    )

    $coreServices = @('db', 'data_service')
    $standaloneServices = @('client_rpc_router', 'scene_manager', 'player_locator', 'login', 'match', 'chat', 'guild', 'trade', 'friend', 'player_inbox', 'mail', 'rank')
    $requiredTools = @('writer_authority', 'db_migrate', 'private_control_file')

    if ($Force) {
        return [pscustomobject]@{ Mode = 'All'; Services = @(); Reason = 'forced'; NewestFile = '' }
    }

    $allRequired = @($coreServices + $standaloneServices + $requiredTools)
    $oldestCoreOrToolUtc = [datetime]::MaxValue
    foreach ($name in @($coreServices + $requiredTools)) {
        $exePath = Join-Path $RepoRoot "bin/go_services/$name.exe"
        if (-not (Test-Path -LiteralPath $exePath -PathType Leaf)) {
            return [pscustomobject]@{ Mode = 'All'; Services = @(); Reason = "missing required: bin/go_services/$name.exe"; NewestFile = '' }
        }
        $utc = [IO.File]::GetLastWriteTimeUtc($exePath)
        if ($utc -lt $oldestCoreOrToolUtc) { $oldestCoreOrToolUtc = $utc }
    }

    $oldestAnyUtc = $oldestCoreOrToolUtc
    foreach ($svc in $standaloneServices) {
        $exePath = Join-Path $RepoRoot "bin/go_services/$svc.exe"
        if (Test-Path -LiteralPath $exePath -PathType Leaf) {
            $utc = [IO.File]::GetLastWriteTimeUtc($exePath)
            if ($utc -lt $oldestAnyUtc) { $oldestAnyUtc = $utc }
        }
    }

    $goRoot = Join-Path $RepoRoot 'go'
    $nonSharedSet = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    foreach ($dirName in @($standaloneServices + @('table_sync', 'payment', 'content_guard'))) { [void]$nonSharedSet.Add($dirName) }

    $sharedDirs = [Collections.Generic.List[string]]::new()
    if (Test-Path -LiteralPath $goRoot -PathType Container) {
        foreach ($sub in [IO.Directory]::EnumerateDirectories($goRoot)) {
            $leaf = [IO.Path]::GetFileName($sub)
            if ($leaf.StartsWith('.')) { continue }
            if (-not $nonSharedSet.Contains($leaf)) {
                $sharedDirs.Add($sub)
            }
        }
    }

    $goStampPath = Join-Path $RepoRoot 'run/last_go_build_all.stamp'
    $sharedBaselineUtc = Get-StampBaselineUtc -OldestArtifactUtc $oldestAnyUtc -StampPath $goStampPath

    $sharedInfo = Get-LatestSourceInfo `
        -Directories @($sharedDirs) `
        -Files @((Join-Path $goRoot 'go.work'), (Join-Path $goRoot 'go.mod'), (Join-Path $goRoot 'go.sum')) `
        -IncludeExtensions @('.go', '.mod', '.sum', '.work') `
        -ExcludeDirNames @('.git', 'vendor', 'bin', 'build', 'tmp') `
        -ExcludeFileSuffixes @('_test.go')

    if ($sharedInfo.LatestUtc -gt $sharedBaselineUtc) {
        $rel = [IO.Path]::GetRelativePath($RepoRoot, $sharedInfo.LatestPath)
        return [pscustomobject]@{ Mode = 'All'; Services = @(); Reason = "shared/core updated: $rel"; NewestFile = $rel }
    }

    $dirtyServices = [Collections.Generic.List[string]]::new()
    $triggerFile = ''
    foreach ($svc in $standaloneServices) {
        $exePath = Join-Path $RepoRoot "bin/go_services/$svc.exe"
        if (-not (Test-Path -LiteralPath $exePath -PathType Leaf)) {
            $dirtyServices.Add($svc)
            continue
        }
        $exeUtc = [IO.File]::GetLastWriteTimeUtc($exePath)
        $svcInfo = Get-LatestSourceInfo `
            -Directories @((Join-Path $goRoot $svc)) `
            -IncludeExtensions @('.go', '.mod', '.sum') `
            -ExcludeDirNames @('.git', 'vendor', 'bin', 'build') `
            -ExcludeFileSuffixes @('_test.go')
        if ($svcInfo.LatestUtc -gt $exeUtc) {
            $dirtyServices.Add($svc)
            if (-not $triggerFile) { $triggerFile = [IO.Path]::GetRelativePath($RepoRoot, $svcInfo.LatestPath) }
        }
    }

    if ($dirtyServices.Count -gt 0) {
        $reason = "changed services: $($dirtyServices -join ', ')"
        if ($triggerFile) { $reason += " (e.g. $triggerFile)" }
        return [pscustomobject]@{ Mode = 'Services'; Services = @($dirtyServices); Reason = $reason; NewestFile = $triggerFile }
    }

    return [pscustomobject]@{ Mode = 'Skip'; Services = @(); Reason = 'up-to-date'; NewestFile = '' }
}

function Get-JavaGatewayBuildPlan {
    param(
        [Parameter(Mandatory = $true)][string]$RepoRoot,
        [bool]$Force = $false
    )

    if ($Force) {
        return [pscustomobject]@{ NeedsBuild = $true; Reason = 'forced'; NewestFile = '' }
    }

    $targetDir = Join-Path $RepoRoot 'java/gateway_node/target'
    $jar = $null
    if (Test-Path -LiteralPath $targetDir -PathType Container) {
        $jar = Get-ChildItem -LiteralPath $targetDir -Filter 'gateway-node-*.jar' -File -ErrorAction SilentlyContinue |
            Where-Object { -not $_.Name.EndsWith('.original', [StringComparison]::OrdinalIgnoreCase) -and -not $_.Name.EndsWith('-sources.jar', [StringComparison]::OrdinalIgnoreCase) } |
            Sort-Object LastWriteTimeUtc -Descending |
            Select-Object -First 1
    }

    if (-not $jar) {
        return [pscustomobject]@{ NeedsBuild = $true; Reason = 'missing gateway-node jar'; NewestFile = '' }
    }

    $sourceInfo = Get-LatestSourceInfo `
        -Directories @(
            (Join-Path $RepoRoot 'java/gateway_node/src/main'),
            (Join-Path $RepoRoot 'java/authority_jdbc/src/main'),
            (Join-Path $RepoRoot 'java/server_startup/src/main')
        ) `
        -Files @(
            (Join-Path $RepoRoot 'java/pom.xml'),
            (Join-Path $RepoRoot 'java/gateway_node/pom.xml'),
            (Join-Path $RepoRoot 'java/authority_jdbc/pom.xml'),
            (Join-Path $RepoRoot 'java/server_startup/pom.xml')
        ) `
        -ExcludeDirNames @('.git', 'target', 'build')

    if ($sourceInfo.LatestUtc -gt $jar.LastWriteTimeUtc) {
        $rel = [IO.Path]::GetRelativePath($RepoRoot, $sourceInfo.LatestPath)
        return [pscustomobject]@{ NeedsBuild = $true; Reason = "source updated: $rel"; NewestFile = $rel }
    }

    return [pscustomobject]@{ NeedsBuild = $false; Reason = 'up-to-date'; NewestFile = '' }
}

function Resolve-MSBuildPath {
    if (-not [string]::IsNullOrWhiteSpace($env:MSBUILD_EXE) -and (Test-Path -LiteralPath $env:MSBUILD_EXE -PathType Leaf)) {
        return $env:MSBUILD_EXE
    }

    foreach ($vsRoot in @(${env:ProgramFiles(x86)}, $env:ProgramFiles)) {
        if ([string]::IsNullOrWhiteSpace($vsRoot)) { continue }
        $vswhere = Join-Path $vsRoot 'Microsoft Visual Studio/Installer/vswhere.exe'
        if (-not (Test-Path -LiteralPath $vswhere -PathType Leaf)) { continue }
        foreach ($pattern in @('MSBuild\**\Bin\amd64\MSBuild.exe', 'MSBuild\**\Bin\MSBuild.exe')) {
            try {
                $found = & $vswhere -products * -latest -prerelease -requires Microsoft.Component.MSBuild -find $pattern 2>$null | Select-Object -First 1
                if ($found -and (Test-Path -LiteralPath $found -PathType Leaf)) { return $found }
            } catch {
                continue
            }
        }
    }

    $cmd = Get-Command msbuild.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($cmd) { return $cmd.Source }

    # 跨盘符动态探测（不写死本机盘符，兼容 VS 18 / 2022 装在任意固定盘）。
    $drives = [IO.DriveInfo]::GetDrives() | Where-Object { $_.DriveType -eq [IO.DriveType]::Fixed -and $_.IsReady }
    foreach ($ver in @('18', '2022')) {
        foreach ($edition in @('Enterprise', 'Professional', 'Community', 'BuildTools')) {
            foreach ($drive in $drives) {
                foreach ($relBin in @('MSBuild\Current\Bin\amd64\MSBuild.exe', 'MSBuild\Current\Bin\MSBuild.exe')) {
                    $candidate = Join-Path $drive.RootDirectory.FullName "Program Files\Microsoft Visual Studio\$ver\$edition\$relBin"
                    if (Test-Path -LiteralPath $candidate -PathType Leaf) { return $candidate }
                }
            }
        }
    }

    throw 'MSBuild.exe not found. Install Visual Studio (C++ workload) or set MSBUILD_EXE.'
}

function Resolve-MavenCommand([string]$RepoRoot) {
    $candidates = @(
        (Join-Path $RepoRoot 'java/gateway_node/mvnw.cmd'),
        (Join-Path $RepoRoot 'tools/apache-maven/bin/mvn.cmd')
    )
    foreach ($c in $candidates) {
        if (Test-Path -LiteralPath $c -PathType Leaf) { return $c }
    }
    $cmd = Get-Command mvn.cmd, mvn -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($cmd) { return $cmd.Source }
    throw 'Maven (mvnw.cmd / mvn) not found.'
}

function Resolve-ProtocSpecUri([string]$RepoRoot) {
    $candidates = [Collections.Generic.List[string]]::new()
    if (-not [string]::IsNullOrWhiteSpace($env:PROTOC)) { [void]$candidates.Add($env:PROTOC) }
    foreach ($rel in @(
        'third_party/protobuf/install_vs2026_dbg/bin/protoc.exe',
        'third_party/protobuf/install_vs2026_rel/bin/protoc.exe',
        'third_party/protobuf/install/bin/protoc.exe'
    )) {
        [void]$candidates.Add((Join-Path $RepoRoot $rel))
    }
    foreach ($c in $candidates) {
        if (Test-Path -LiteralPath $c -PathType Leaf) {
            return ([System.Uri](Resolve-Path -LiteralPath $c).Path).AbsoluteUri
        }
    }
    $protoDir = Join-Path $RepoRoot 'third_party/protobuf'
    if (Test-Path -LiteralPath $protoDir -PathType Container) {
        $found = Get-ChildItem -LiteralPath $protoDir -Recurse -Filter 'protoc.exe' -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($found) { return ([System.Uri]$found.FullName).AbsoluteUri }
    }
    $cmd = Get-Command protoc.exe, protoc -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($cmd) { return ([System.Uri]$cmd.Source).AbsoluteUri }
    throw 'protoc.exe not found for Java gateway_node build (-Dprotoc.spec). Set PROTOC or build third_party/protobuf first.'
}

function Stop-GatewayIfRunning([string]$RepoRoot) {
    $stopped = $false
    $pidFile = Join-Path $RepoRoot 'run/pids/gateway_node.pid'
    $targetPids = [Collections.Generic.HashSet[int]]::new()

    if (Test-Path -LiteralPath $pidFile -PathType Leaf) {
        $raw = (Get-Content -LiteralPath $pidFile -Raw -ErrorAction SilentlyContinue).Trim()
        $parsed = 0
        if ([int]::TryParse($raw, [ref]$parsed) -and $parsed -gt 0) {
            [void]$targetPids.Add($parsed)
        }
    }

    try {
        $jarDir = [IO.Path]::GetFullPath((Join-Path $RepoRoot 'java/gateway_node/target'))
        $javaProcs = Get-CimInstance Win32_Process -Filter "Name = 'java.exe'" -ErrorAction SilentlyContinue |
            Where-Object { $_.CommandLine -and $_.CommandLine.Contains($jarDir, [StringComparison]::OrdinalIgnoreCase) }
        foreach ($p in $javaProcs) { [void]$targetPids.Add([int]$p.ProcessId) }
    } catch {
        # CIM 在受限环境不可用时仅依赖 PID 文件。
    }

    foreach ($procId in $targetPids) {
        $proc = Get-Process -Id $procId -ErrorAction SilentlyContinue
        if ($proc -and $proc.ProcessName -eq 'java') {
            Write-Host "  Stopping running gateway_node (PID $procId)..." -ForegroundColor Yellow
            Stop-Process -Id $procId -Force -ErrorAction SilentlyContinue
            try { $proc.WaitForExit(10000) | Out-Null } catch {}
            $stopped = $true
        }
    }
    if ($stopped -and (Test-Path -LiteralPath $pidFile -PathType Leaf)) {
        Remove-Item -LiteralPath $pidFile -Force -ErrorAction SilentlyContinue
    }
}

function Write-BuildStamp([string]$StampPath) {
    $parent = Split-Path -Parent $StampPath
    if (-not (Test-Path -LiteralPath $parent -PathType Container)) {
        New-Item -ItemType Directory -Path $parent -Force | Out-Null
    }
    [DateTime]::UtcNow.ToString('o') | Set-Content -LiteralPath $StampPath -Encoding utf8
}

# 仅在直接执行脚本时运行主流程；被单元测试 dot-source 时只导出函数。
if ($MyInvocation.InvocationName -eq '.') { return }

$overallSw = [Diagnostics.Stopwatch]::StartNew()

$cppPlan  = if ($SkipCpp)  { [pscustomobject]@{ NeedsBuild = $false; Reason = 'skipped by -SkipCpp' } }  else { Get-CppBuildPlan -RepoRoot $serverRoot -Force:$ForceBuild -ConfigurationName $Configuration }
$goPlan   = if ($SkipGo)   { [pscustomobject]@{ Mode = 'Skip'; Services = @(); Reason = 'skipped by -SkipGo' } } else { Get-GoBuildPlan -RepoRoot $serverRoot -Force:$ForceBuild }
$javaPlan = if ($SkipJava) { [pscustomobject]@{ NeedsBuild = $false; Reason = 'skipped by -SkipJava' } } else { Get-JavaGatewayBuildPlan -RepoRoot $serverRoot -Force:$ForceBuild }

Write-BuildStep '1/4 Incremental build plan'
Write-Host ("  C++  (gate/scene/battle): {0} ({1})" -f ($(if ($cppPlan.NeedsBuild) { 'BUILD' } else { 'SKIP' }), $cppPlan.Reason))
Write-Host ("  Go   (services/tools)   : {0} ({1})" -f ($goPlan.Mode.ToUpperInvariant(), $goPlan.Reason))
Write-Host ("  Java (gateway_node)     : {0} ({1})" -f ($(if ($javaPlan.NeedsBuild) { 'BUILD' } else { 'SKIP' }), $javaPlan.Reason))
Write-Host ("  Start server            : {0} (Zones: {1})" -f ($(if ($SkipStart) { 'SKIP' } else { 'YES' }), ($Zones -join ',')))

if ($DryRun) {
    Write-Host "`n[DryRun] No binaries built and no services stopped or started." -ForegroundColor Yellow
    exit 0
}

# ── Step 1b: 清掉没跟上头文件的旧 .obj ─────────────────────────────────────
# 增量构建漏掉该重编的文件时,编译期和链接期都不报(2026-12-10 事故 A1:协议重生成之后一个旧 .obj 按旧的字段布局写内存,
# battle.exe 建房即崩)。构建之前先把比源文件或所含仓内头文件旧的 .obj 删掉,MSBuild 见产物缺失必然重编;删过就强制构建一次。
# 判法见 tests/test_cpp_obj_freshness.py。只管本脚本构建的 lib / nodes,不管测试工程。
if (-not $SkipCpp) {
    $env:CPP_OBJ_FRESHNESS_SCOPE = 'lib;nodes'
    $global:LASTEXITCODE = 0
    $removedObjects = @(& python -X utf8 -B (Join-Path $PSScriptRoot 'tests/test_cpp_obj_freshness.py') --delete-stale)
    $freshnessExit = $LASTEXITCODE
    Remove-Item Env:CPP_OBJ_FRESHNESS_SCOPE -ErrorAction SilentlyContinue
    if ($freshnessExit -ne 0) {
        throw "Stale C++ object check failed (exit code $freshnessExit); see tools/scripts/tests/test_cpp_obj_freshness.py."
    }
    if ($removedObjects.Count -gt 0) {
        Write-Host ("  Removed {0} stale C++ object file(s); forcing a C++ build:" -f $removedObjects.Count) -ForegroundColor Yellow
        $removedObjects | Select-Object -First 20 | ForEach-Object { Write-Host "    $_" -ForegroundColor DarkGray }
        $cppPlan = [pscustomobject]@{ NeedsBuild = $true; Reason = "removed $($removedObjects.Count) stale object file(s)" }
    }
}

# ── Step 2: C++ incremental build (server nodes only) ──────────────────────
Write-BuildStep '2/4 C++ incremental build'
if ($cppPlan.NeedsBuild) {
    $msbuild = Resolve-MSBuildPath
    $msbuildParallelArgs = if ($ParallelCompile) {
        @('/m', '/p:MultiProcessorCompilation=true')
    } else {
        @('/m:1', '/p:MultiProcessorCompilation=true', '/p:ProcessorNumber=2')
    }
    Write-Host "  Stopping running C++ nodes (if any) before linking..." -ForegroundColor DarkGray
    & (Join-Path $PSScriptRoot 'cpp_nodes.ps1') -Command stop
    Write-Host ("  MSBuild: $msbuild (Configuration=$Configuration, {0})" -f ($msbuildParallelArgs -join ' ')) -ForegroundColor DarkGray
    $slnPath = Join-Path $serverRoot 'game.sln'
    $global:LASTEXITCODE = 0
    & $msbuild $slnPath '/t:cpp\nodes\gate' '/t:cpp\nodes\scene' '/t:cpp\nodes\battle' @msbuildParallelArgs "/p:Configuration=$Configuration" '/p:Platform=x64' '/nologo' '/v:minimal'
    if ($LASTEXITCODE -ne 0) {
        throw "C++ incremental build failed (MSBuild exit code $LASTEXITCODE)."
    }
    Write-BuildStamp (Join-Path $serverRoot "run/last_cpp_build_${Configuration}.stamp")
    Write-Host '  C++ server nodes built cleanly.' -ForegroundColor Green
} else {
    Write-Host "  [skip] C++ ($($cppPlan.Reason))" -ForegroundColor DarkGray
}

# ── Step 3: Go incremental build ───────────────────────────────────────────
Write-BuildStep '3/4 Go incremental build'
if ($goPlan.Mode -ne 'Skip') {
    if ($goPlan.Mode -eq 'All') {
        Write-Host '  Stopping running Go services (if any) before full Go build...' -ForegroundColor DarkGray
        & (Join-Path $PSScriptRoot 'go_services.ps1') -Command stop
        $global:LASTEXITCODE = 0
        & (Join-Path $PSScriptRoot 'dev_tools.ps1') -Command go-svc-build
        if ($LASTEXITCODE -ne 0) {
            throw "Go full build failed (exit code $LASTEXITCODE)."
        }
        Write-BuildStamp (Join-Path $serverRoot 'run/last_go_build_all.stamp')
    } else {
        $svcList = @($goPlan.Services)
        Write-Host ("  Stopping changed Go services: {0}" -f ($svcList -join ', ')) -ForegroundColor DarkGray
        & (Join-Path $PSScriptRoot 'go_services.ps1') -Command stop -Services $svcList
        $global:LASTEXITCODE = 0
        & (Join-Path $PSScriptRoot 'dev_tools.ps1') -Command go-svc-build -GoServices $svcList
        if ($LASTEXITCODE -ne 0) {
            throw "Go incremental build failed for [$($svcList -join ', ')] (exit code $LASTEXITCODE)."
        }
    }
    Write-Host '  Go services built cleanly.' -ForegroundColor Green
} else {
    Write-Host "  [skip] Go ($($goPlan.Reason))" -ForegroundColor DarkGray
}

# ── Step 3b: Java gateway incremental build ────────────────────────────────
if ($javaPlan.NeedsBuild) {
    Write-Host "`n[Java] Rebuilding gateway_node ($($javaPlan.Reason))..." -ForegroundColor Cyan
    Stop-GatewayIfRunning -RepoRoot $serverRoot
    $mvnCmd = Resolve-MavenCommand -RepoRoot $serverRoot
    $protocSpec = Resolve-ProtocSpecUri -RepoRoot $serverRoot
    $reactorPom = Join-Path $serverRoot 'java/pom.xml'
    $global:LASTEXITCODE = 0
    & $mvnCmd -T 2 -f $reactorPom -pl gateway_node -am -DskipTests "-Dprotoc.spec=$protocSpec" package
    if ($LASTEXITCODE -ne 0) {
        throw "Java gateway_node build failed (exit code $LASTEXITCODE)."
    }
    Write-Host '  Java gateway_node built cleanly.' -ForegroundColor Green
} else {
    Write-Host "  [skip] Java gateway_node ($($javaPlan.Reason))" -ForegroundColor DarkGray
}

# ── Step 4: Start server via start_game.ps1 ────────────────────────────────
Write-BuildStep '4/4 Start game server'
if ($SkipStart) {
    Write-Host ("`nBuild completed in {0:N1}s (-SkipStart)." -f $overallSw.Elapsed.TotalSeconds) -ForegroundColor Green
    exit 0
}

$startArgs = @{
    Zones          = $Zones
    GateRouterMode = $GateRouterMode
}
if ($OpenClient) { $startArgs.OpenClient = $true }
if (-not [string]::IsNullOrWhiteSpace($ClientPath)) { $startArgs.ClientPath = $ClientPath }

$global:LASTEXITCODE = 0
& (Join-Path $PSScriptRoot 'start_game.ps1') @startArgs
$startExit = $LASTEXITCODE
if ($startExit -ne 0) {
    exit $startExit
}

Write-Host ("`nBuild + start completed in {0:N1}s." -f $overallSw.Elapsed.TotalSeconds) -ForegroundColor Green
exit 0
