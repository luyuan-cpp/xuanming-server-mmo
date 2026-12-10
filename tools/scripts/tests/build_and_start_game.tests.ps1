#requires -Version 7
<#
.SYNOPSIS
    一键增量编译启动脚本（build_and_start_game.ps1）增量判定与跨机路径回归测试。
.EXAMPLE
    pwsh -NoProfile -File tools/scripts/tests/build_and_start_game.tests.ps1
#>
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"

$scriptPath = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../build_and_start_game.ps1'))
$cmdPath    = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../../build-and-start-server.cmd'))

function Set-FileStamp([string]$Path, [datetime]$Utc) {
    $dir = Split-Path -Parent $Path
    if (-not (Test-Path -LiteralPath $dir -PathType Container)) {
        New-Item -ItemType Directory -Path $dir -Force | Out-Null
    }
    'stub' | Set-Content -LiteralPath $Path -Encoding utf8
    [IO.File]::SetLastWriteTimeUtc($Path, $Utc)
}

Test-Case '脚本语法无错误且不含硬编码盘符或用户路径' {
    $parseErrors = $null
    [System.Management.Automation.Language.Parser]::ParseFile($scriptPath, [ref]$null, [ref]$parseErrors) | Out-Null
    Assert-Equal 0 $parseErrors.Count 'build_and_start_game.ps1 不应有语法错误'
    Assert-True (Test-Path -LiteralPath $cmdPath -PathType Leaf) '根目录应存在 build-and-start-server.cmd 入口'

    $text = Get-Content -LiteralPath $scriptPath -Raw
    Assert-NotMatch $text '(?i)[A-Z]:\\(Users|work|Program Files)' '脚本不得写死本机盘符或用户目录'
}

. $scriptPath

$tmpRoot = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-inc-build-test-' + [guid]::NewGuid().ToString('N'))
try {
    $tOld  = [datetime]::SpecifyKind([datetime]'2026-12-01T10:00:00', [DateTimeKind]::Utc)
    $tArt  = [datetime]::SpecifyKind([datetime]'2026-12-01T11:00:00', [DateTimeKind]::Utc)
    $tNew  = [datetime]::SpecifyKind([datetime]'2026-12-01T12:00:00', [DateTimeKind]::Utc)
    $tLate = [datetime]::SpecifyKind([datetime]'2026-12-01T13:00:00', [DateTimeKind]::Utc)

    Test-Case 'C++ 产物缺失触发编译，全部更新后跳过，单改 cpp/tests 不触发服务端重编' {
        $repo = Join-Path $tmpRoot 'cpp_case'
        Set-FileStamp (Join-Path $repo 'cpp/nodes/scene/main.cpp') $tOld
        Set-FileStamp (Join-Path $repo 'bin/gate.exe') $tArt
        Set-FileStamp (Join-Path $repo 'bin/battle.exe') $tArt

        $p1 = Get-CppBuildPlan -RepoRoot $repo
        Assert-Equal $true $p1.NeedsBuild '缺少 bin/scene.exe 时必须触发编译'

        Set-FileStamp (Join-Path $repo 'bin/scene.exe') $tArt
        $p2 = Get-CppBuildPlan -RepoRoot $repo
        Assert-Equal $false $p2.NeedsBuild '全部节点产物均新于源码时应跳过'

        Set-FileStamp (Join-Path $repo 'cpp/tests/bag_test/foo_test.cpp') $tNew
        $p3 = Get-CppBuildPlan -RepoRoot $repo
        Assert-Equal $false $p3.NeedsBuild '仅改动 cpp/tests 不应触发服务端节点重编'

        Set-FileStamp (Join-Path $repo 'cpp/libs/services/scene/player.cpp') $tNew
        $p4 = Get-CppBuildPlan -RepoRoot $repo
        Assert-Equal $true $p4.NeedsBuild '改动服务端业务源码应触发增量编译'

        # 仅 scene.exe 重链后通过构建戳记避免 gate/battle 长期误判脏状态。
        Set-FileStamp (Join-Path $repo 'bin/scene.exe') $tLate
        Set-FileStamp (Join-Path $repo 'run/last_cpp_build_Debug.stamp') $tLate
        $p5 = Get-CppBuildPlan -RepoRoot $repo
        Assert-Equal $false $p5.NeedsBuild '全节点编译成功后再次运行无改动应跳过'
    }

    Test-Case 'Go 区分单服务增量、跳过 _test.go 与公共包触发全量缓存构建' {
        $repo = Join-Path $tmpRoot 'go_case'
        $allBins = @('db','data_service','client_rpc_router','scene_manager','player_locator','login','match','chat','guild','trade','friend','player_inbox','mail','rank','writer_authority','db_migrate','private_control_file')
        foreach ($b in $allBins) {
            Set-FileStamp (Join-Path $repo "bin/go_services/$b.exe") $tArt
        }
        Set-FileStamp (Join-Path $repo 'go/shared/util.go') $tOld
        Set-FileStamp (Join-Path $repo 'go/guild/guild.go') $tOld

        $g1 = Get-GoBuildPlan -RepoRoot $repo
        Assert-Equal 'Skip' $g1.Mode '全部 Go 产物最新时应跳过'

        Set-FileStamp (Join-Path $repo 'go/guild/guild_test.go') $tNew
        $g2 = Get-GoBuildPlan -RepoRoot $repo
        Assert-Equal 'Skip' $g2.Mode '仅改 _test.go 不应触发服务二进制重编'

        Set-FileStamp (Join-Path $repo 'go/table_sync/cmd/table-sync/main.go') $tNew
        $g2b = Get-GoBuildPlan -RepoRoot $repo
        Assert-Equal 'Skip' $g2b.Mode '仅改离线工具 go/table_sync 不应触发运行时 Go 服务重编'

        Set-FileStamp (Join-Path $repo 'go/guild/guild.go') $tNew
        $g3 = Get-GoBuildPlan -RepoRoot $repo
        Assert-Equal 'Services' $g3.Mode '仅改单服务目录应只重编该服务'
        Assert-Equal 'guild' ($g3.Services -join ',') '应精准命中 guild'

        Set-FileStamp (Join-Path $repo 'go/shared/util.go') $tLate
        $g4 = Get-GoBuildPlan -RepoRoot $repo
        Assert-Equal 'All' $g4.Mode '改动 go/shared 应触发全量缓存构建'
    }

    Test-Case 'Java 网关仅在 main 源码或依赖模块变动时重打 jar，改 test 不触发' {
        $repo = Join-Path $tmpRoot 'java_case'
        Set-FileStamp (Join-Path $repo 'java/gateway_node/src/main/App.java') $tOld
        Set-FileStamp (Join-Path $repo 'java/gateway_node/target/gateway-node-0.0.1-SNAPSHOT.jar') $tArt

        $j1 = Get-JavaGatewayBuildPlan -RepoRoot $repo
        Assert-Equal $false $j1.NeedsBuild 'jar 新于源码时应跳过'

        Set-FileStamp (Join-Path $repo 'java/gateway_node/src/test/AppTest.java') $tNew
        $j2 = Get-JavaGatewayBuildPlan -RepoRoot $repo
        Assert-Equal $false $j2.NeedsBuild '仅改 src/test 不应触发重打 jar'

        Set-FileStamp (Join-Path $repo 'java/authority_jdbc/src/main/Auth.java') $tNew
        $j3 = Get-JavaGatewayBuildPlan -RepoRoot $repo
        Assert-Equal $true $j3.NeedsBuild '改动上游依赖模块 authority_jdbc 应触发重打 jar'
    }
} finally {
    if (Test-Path -LiteralPath $tmpRoot) {
        Remove-Item -LiteralPath $tmpRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

exit (Complete-TestRun)
