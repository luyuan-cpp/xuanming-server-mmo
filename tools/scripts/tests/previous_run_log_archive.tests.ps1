#requires -Version 7
<#
.SYNOPSIS
    启动前挪走上一轮日志的回归:lib/previous_run_log_archive.ps1 的行为、deploy-staging.sh 里同规则的函数,
    以及两条挡住「起进程时把上一轮日志冲掉」这一类问题的契约。
.DESCRIPTION
    只在独立临时目录里建文件、挪文件,不起服务进程,不碰真实的 run/logs。契约用例只读 tools/scripts 下的脚本源码。
.EXAMPLE
    pwsh -File tools/scripts/tests/previous_run_log_archive.tests.ps1
#>
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"
. "$PSScriptRoot/../lib/previous_run_log_archive.ps1"

$testRoot = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-previous-run-log-tests-' + [guid]::NewGuid().ToString('N'))
$scriptsRoot = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..'))

# 在 $Directory 下建一个日志文件并返回路径;给了 -LastWriteTimeUtc 就改它的最后写入时间(归档的新旧按它排)。
function New-TestLogFile {
    param([string]$Directory, [string]$FileName, [string]$Content, [datetime]$LastWriteTimeUtc)
    New-Item -ItemType Directory -Path $Directory -Force | Out-Null
    $path = Join-Path $Directory $FileName
    Set-Content -LiteralPath $path -Value $Content
    if ($PSBoundParameters.ContainsKey('LastWriteTimeUtc')) { (Get-Item -LiteralPath $path).LastWriteTimeUtc = $LastWriteTimeUtc }
    return $path
}
function Get-TestLogContent([string]$Path) { return (Get-Content -LiteralPath $Path -Raw).Trim() }

# 挪不动而改成复制之后该有的样子:归档里有内容,原文件还在,告警说了原因。
function Assert-CopiedInsteadOfMoved {
    param([string]$LogFile, [string]$ArchiveDir, $Warnings)
    Assert-Equal 'still running' (Get-TestLogContent (Join-Path $ArchiveDir ([IO.Path]::GetFileName($LogFile)))) '已有内容复制进了归档'
    Assert-Equal $true (Test-Path -LiteralPath $LogFile) '原文件还在,由新进程截断重写'
    Assert-Match ($Warnings -join "`n") 'still held open' '告警说明改成了复制'
}

# Start-Process 调用里某个重定向参数的实参原文;没有这个参数返回 $null。参数名按正则认,含缩写与别名(RSO / RSE)。
function Get-RedirectTarget($StartProcessCall, [string]$ParameterPattern) {
    $elements = @($StartProcessCall.CommandElements)
    for ($i = 0; $i -lt $elements.Count; $i++) {
        $element = $elements[$i]
        if ($element -isnot [System.Management.Automation.Language.CommandParameterAst] -or $element.ParameterName -notmatch "^($ParameterPattern)$") { continue }
        if ($element.Argument) { return $element.Argument.Extent.Text }
        if ($i + 1 -lt $elements.Count) { return $elements[$i + 1].Extent.Text }
    }
    return $null
}

# 一条命令所在语句的上一条语句(同一个语句块里);它是块里第一条时返回 $null。
function Get-PreviousStatement($CommandAst) {
    $statement = $CommandAst
    while ($statement.Parent -isnot [System.Management.Automation.Language.StatementBlockAst] -and $statement.Parent -isnot [System.Management.Automation.Language.NamedBlockAst]) {
        $statement = $statement.Parent
    }
    $siblings = $statement.Parent.Statements
    $index = $siblings.IndexOf($statement)
    if ($index -lt 1) { return $null }
    return $siblings[$index - 1]
}

try {
    Test-Case '上一轮的 stdout/stderr 都在:原样挪进归档目录,顶层不再有' {
        $logDir = Join-Path $testRoot 'moved'
        $archiveDir = Join-Path $logDir 'archive/20261209-111123-133'
        $out = New-TestLogFile -Directory $logDir -FileName 'login.stdout.log' -Content 'previous run stdout'
        $err = New-TestLogFile -Directory $logDir -FileName 'login.stderr.log' -Content 'previous run stderr'
        Move-PreviousRunLog -LogFile $out, $err -ArchiveDir $archiveDir
        Assert-Equal $false (Test-Path -LiteralPath $out) 'stdout 已挪走'
        Assert-Equal $false (Test-Path -LiteralPath $err) 'stderr 已挪走'
        Assert-Equal 'previous run stdout' (Get-TestLogContent (Join-Path $archiveDir 'login.stdout.log')) 'stdout 内容不变'
        Assert-Equal 'previous run stderr' (Get-TestLogContent (Join-Path $archiveDir 'login.stderr.log')) 'stderr 内容不变'
    }
    Test-Case '第一次启动没有上一轮:什么都不做,也不建空的归档目录' {
        $logDir = Join-Path $testRoot 'fresh'
        New-Item -ItemType Directory -Path $logDir -Force | Out-Null
        Move-PreviousRunLog -LogFile (Join-Path $logDir 'db.stdout.log'), (Join-Path $logDir 'db.stderr.log') -ArchiveDir (Join-Path $logDir 'archive/20261209-111123-133')
        Assert-Equal $false (Test-Path -LiteralPath (Join-Path $logDir 'archive')) '没有文件就不建目录'
    }
    Test-Case '每个日志文件各留最近若干代:更旧的删掉,删空的目录一并删,别的实例的归档不算在内' {
        $archiveRoot = Join-Path $testRoot 'retention/archive'
        $now = [datetime]::UtcNow
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261201-000000-000') -FileName 'login.stdout.log' -Content 'round 1' -LastWriteTimeUtc $now.AddDays(-3)
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261201-000000-000') -FileName 'db.stdout.log' -Content 'db round 1' -LastWriteTimeUtc $now.AddDays(-3)
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261202-000000-000') -FileName 'login.stdout.log' -Content 'round 2' -LastWriteTimeUtc $now.AddDays(-2)
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261203-000000-000') -FileName 'login.stdout.log' -Content 'round 3' -LastWriteTimeUtc $now.AddDays(-1)
        $live = New-TestLogFile -Directory (Join-Path $testRoot 'retention') -FileName 'login.stdout.log' -Content 'round 4'
        Move-PreviousRunLog -LogFile $live -ArchiveDir (Join-Path $archiveRoot '20261204-000000-000') -GenerationsToKeep 2
        Assert-Equal 'round 4' (Get-TestLogContent (Join-Path $archiveRoot '20261204-000000-000/login.stdout.log')) '刚挪进来的这一代留着'
        Assert-Equal 'round 3' (Get-TestLogContent (Join-Path $archiveRoot '20261203-000000-000/login.stdout.log')) '上一代留着'
        Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261202-000000-000')) '更旧的一代删掉,目录空了一并删'
        Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261201-000000-000/login.stdout.log')) '最旧的一代删掉'
        Assert-Equal 'db round 1' (Get-TestLogContent (Join-Path $archiveRoot '20261201-000000-000/db.stdout.log')) '别的实例的归档不算在这个文件的代数里'
    }
    Test-Case '归档的新旧按文件最后写入时间排,不按目录名' {
        $archiveRoot = Join-Path $testRoot 'retention-by-time/archive'
        $now = [datetime]::UtcNow
        # 目录名更「新」的那份反而更旧:沿用了旧启动标识、手工挪过目录都会这样。
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261209-000000-000') -FileName 'gate.stdout.log' -Content 'written earlier' -LastWriteTimeUtc $now.AddDays(-2)
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261201-000000-000') -FileName 'gate.stdout.log' -Content 'written later' -LastWriteTimeUtc $now.AddDays(-1)
        $live = New-TestLogFile -Directory (Join-Path $testRoot 'retention-by-time') -FileName 'gate.stdout.log' -Content 'written last'
        Move-PreviousRunLog -LogFile $live -ArchiveDir (Join-Path $archiveRoot '20261205-000000-000') -GenerationsToKeep 2
        Assert-Equal 'written later' (Get-TestLogContent (Join-Path $archiveRoot '20261201-000000-000/gate.stdout.log')) '写入时间更近的留着'
        Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261209-000000-000')) '写入时间最早的删掉'
    }
    Test-Case '每个日志文件的归档合计不超过字节上限:最新的一代再大也留,第一份放不下的连同更旧的都删' {
        $archiveRoot = Join-Path $testRoot 'retention-by-bytes/archive'
        $liveDir = Join-Path $testRoot 'retention-by-bytes'
        $now = [datetime]::UtcNow
        # 从旧到新:a 10 字节、b 100 字节、c 40 字节(另加一个换行),再挪进 d 50 字节。上限 120:d、c 放得下,b 放不下;
        # a 虽然放得下,但比 b 更旧,一并删(留的是最新的连续一段)。
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261201-000000-000') -FileName 'match.stderr.log' -Content ('a' * 10) -LastWriteTimeUtc $now.AddDays(-3)
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261202-000000-000') -FileName 'match.stderr.log' -Content ('b' * 100) -LastWriteTimeUtc $now.AddDays(-2)
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261203-000000-000') -FileName 'match.stderr.log' -Content ('c' * 40) -LastWriteTimeUtc $now.AddDays(-1)
        $live = New-TestLogFile -Directory $liveDir -FileName 'match.stderr.log' -Content ('d' * 50)
        Move-PreviousRunLog -LogFile $live -ArchiveDir (Join-Path $archiveRoot '20261204-000000-000') -BytesToKeep 120
        Assert-Equal ('d' * 50) (Get-TestLogContent (Join-Path $archiveRoot '20261204-000000-000/match.stderr.log')) '刚挪进来的留着'
        Assert-Equal ('c' * 40) (Get-TestLogContent (Join-Path $archiveRoot '20261203-000000-000/match.stderr.log')) '还放得下的上一代留着'
        Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261202-000000-000')) '放不下的那一代删掉'
        Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261201-000000-000')) '比它更旧的也删掉,哪怕单看放得下'
        # 一份就超过上限:这一轮最可能要查,照样留,更旧的全删。
        $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261203-000000-000') -FileName 'chat.stderr.log' -Content 'older' -LastWriteTimeUtc $now.AddDays(-1)
        $big = New-TestLogFile -Directory $liveDir -FileName 'chat.stderr.log' -Content ('e' * 200)
        Move-PreviousRunLog -LogFile $big -ArchiveDir (Join-Path $archiveRoot '20261204-000000-000') -BytesToKeep 120
        Assert-Equal ('e' * 200) (Get-TestLogContent (Join-Path $archiveRoot '20261204-000000-000/chat.stderr.log')) '最新的一代超过上限也留'
        Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261203-000000-000/chat.stderr.log')) '更旧的删掉'
        Assert-Equal ('c' * 40) (Get-TestLogContent (Join-Path $archiveRoot '20261203-000000-000/match.stderr.log')) '别的日志文件的归档不受影响'
    }
    Test-Case '归档目录里已有同名文件:换带序号的目录,原有归档一个字不动' {
        $logDir = Join-Path $testRoot 'collision'
        $archiveDir = Join-Path $logDir 'archive/20261209-111123-133'
        $null = New-TestLogFile -Directory $archiveDir -FileName 'scene.stdout.log' -Content 'archived earlier' -LastWriteTimeUtc ([datetime]::UtcNow.AddHours(-1))
        $live = New-TestLogFile -Directory $logDir -FileName 'scene.stdout.log' -Content 'archived later'
        Move-PreviousRunLog -LogFile $live -ArchiveDir $archiveDir
        Assert-Equal 'archived earlier' (Get-TestLogContent (Join-Path $archiveDir 'scene.stdout.log')) '先归档的那份没被覆盖'
        Assert-Equal 'archived later' (Get-TestLogContent (Join-Path "${archiveDir}-2" 'scene.stdout.log')) '后来的进了带序号的目录'
    }
    Test-Case '挪不动时:复制已有内容并告警,原文件留在原处' {
        $logDir = Join-Path $testRoot 'move-fails'
        $archiveDir = Join-Path $logDir 'archive/20261209-111123-133'
        $live = New-TestLogFile -Directory $logDir -FileName 'scene_manager.stdout.log' -Content 'still running'
        # 用桩让挪动失败:CI 跑在 Linux,那里开着的文件照样能改名,真句柄走不到兜底分支。桩只活在本用例的作用域里。
        function Move-Item { throw 'file is in use' }
        $warnings = Move-PreviousRunLog -LogFile $live -ArchiveDir $archiveDir 3>&1
        Assert-CopiedInsteadOfMoved -LogFile $live -ArchiveDir $archiveDir -Warnings $warnings
    }
    # 兜底的前提只在 Windows 成立,也只在 Windows 验:文件被不带删除共享的句柄开着时,改名失败、复制读得出。
    if ($IsWindows) {
        Test-Case 'Windows:上一轮进程还开着文件时,真实的挪动失败并落到复制' {
            $logDir = Join-Path $testRoot 'held'
            $archiveDir = Join-Path $logDir 'archive/20261209-111123-133'
            $live = New-TestLogFile -Directory $logDir -FileName 'scene_manager.stdout.log' -Content 'still running'
            # 共享方式同 Start-Process 重定向的句柄:允许别人读写,不允许删除或改名。
            $holder = [IO.File]::Open($live, [IO.FileMode]::Open, [IO.FileAccess]::ReadWrite, [IO.FileShare]::ReadWrite)
            try {
                $warnings = Move-PreviousRunLog -LogFile $live -ArchiveDir $archiveDir 3>&1
            } finally {
                $holder.Dispose()
            }
            Assert-CopiedInsteadOfMoved -LogFile $live -ArchiveDir $archiveDir -Warnings $warnings
        }
    }
    Test-Case '归档目录名:没继承到启动标识就取当前时刻,继承到的原样用,形状不对就告警并改用当前时刻' {
        $saved = [Environment]::GetEnvironmentVariable('MMORPG_LOG_ARCHIVE_STAMP', 'Process')
        try {
            [Environment]::SetEnvironmentVariable('MMORPG_LOG_ARCHIVE_STAMP', $null, 'Process')
            Assert-Match (Get-PreviousRunLogArchiveStamp) '^[0-9]{8}-[0-9]{6}-[0-9]{3}$' '自己取的时刻与 start_game.ps1 的启动标识同一种形状'
            [Environment]::SetEnvironmentVariable('MMORPG_LOG_ARCHIVE_STAMP', '20261209-111123-133', 'Process')
            Assert-Equal '20261209-111123-133' (Get-PreviousRunLogArchiveStamp) 'start_game.ps1 传下来的标识原样用'
            foreach ($malformed in @('..\..\elsewhere', '20261209-111123', 'latest')) {
                [Environment]::SetEnvironmentVariable('MMORPG_LOG_ARCHIVE_STAMP', $malformed, 'Process')
                # 不抛错:两个启动脚本的每条命令(含 stop、status)一开头都要算它,不能因为一个目录名停不了服。
                $output = @(Get-PreviousRunLogArchiveStamp 3>&1)
                $stamps = @($output | Where-Object { $_ -is [string] })
                $warnings = @($output | Where-Object { $_ -is [System.Management.Automation.WarningRecord] })
                Assert-Equal 1 $stamps.Count "'$malformed':照样给出一个目录名"
                Assert-Match $stamps[0] '^[0-9]{8}-[0-9]{6}-[0-9]{3}$' "'$malformed':不拿来拼路径,改用当前时刻"
                Assert-Match ($warnings -join "`n") 'does not look like yyyyMMdd-HHmmss-fff' "'$malformed':告警说明没用它"
            }
        } finally {
            [Environment]::SetEnvironmentVariable('MMORPG_LOG_ARCHIVE_STAMP', $saved, 'Process')
        }
    }
    Test-Case '契约:start_game.ps1 在第一次起服务之前把自己的启动标识传给启动脚本,结束时还原' {
        $launcherAst = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path $scriptsRoot 'start_game.ps1'), [ref]$null, [ref]$null)
        $assignments = @($launcherAst.FindAll({ param($node) $node -is [System.Management.Automation.Language.AssignmentStatementAst] -and $node.Left.Extent.Text -ceq '$env:MMORPG_LOG_ARCHIVE_STAMP' }, $true))
        $inject = @($assignments | Where-Object { $_.Right.Extent.Text -ceq '$stamp' })
        $restore = @($assignments | Where-Object { $_.Right.Extent.Text -ceq '$oldLogArchiveStamp' })
        $firstStart = @($launcherAst.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Start-LocalGoServices' }, $true) | Sort-Object { $_.Extent.StartOffset })[0]
        Assert-Equal 1 $inject.Count '启动标识注入一次,值就是 run/logs/game-launcher/<标识>/ 用的那个 $stamp'
        Assert-True ($inject[0].Extent.EndOffset -lt $firstStart.Extent.StartOffset) '注入先于第一次起服务,否则第一批的归档目录名对不上'
        Assert-Equal 1 $restore.Count '结束时还原:留在交互式会话里会让之后单独起服务沿用旧标识'
    }
    Test-Case '契约:tools/scripts 里把子进程输出重定向到文件的 Start-Process,要么紧挨着先归档,要么登记了为什么冲不掉旧日志' {
        # 重定向会截断同名文件。写固定文件名的启动脚本必须在 Start-Process 的上一条语句归档同一对文件;
        # 写进每次运行各自目录的登记在下表。新增一处两边都不沾的重定向,会红在这里。
        $archiveFirst = @('go_services.ps1', 'cpp_nodes.ps1', 'dev_livekit_voice.ps1')
        $freshPathEachRun = @{
            'start_game.ps1'                 = '每次启动一个 run/logs/game-launcher/<启动标识>/ 目录'
            'currency_crash_window.ps1'      = '每次尝试一个文件名,落在调用方给的输出目录'
            'run_cpp_tests.ps1'              = '测试输出:调用方给的验证目录或临时文件,重跑就是要换新'
            'stress_round19.ps1'             = '每轮压测一个 robot/logs/stress-<名字>-<时间>/ 目录'
            'lib/sql_boot_catalog_local.ps1' = '每次授权一个 run/logs/java-boot/<bootId>/ 目录'
            'lib/fault_drill_common.ps1'     = '每次演练一个 run/logs/fault-drill/<场景>-<时间>/ 目录'
        }
        $redirectingScripts = @()
        $candidates = @(Get-ChildItem -LiteralPath $scriptsRoot -Filter '*.ps1' -File) + @(Get-ChildItem -LiteralPath (Join-Path $scriptsRoot 'lib') -Filter '*.ps1' -File)
        foreach ($scriptFile in $candidates) {
            # 先按文本粗筛,只解析提到重定向参数的脚本(k8s_deploy.ps1 这样的大文件不必解析)。
            if ((Get-Content -LiteralPath $scriptFile.FullName -Raw) -notmatch '(?i)-(RedirectStandardO|RSO\b)') { continue }
            $scriptAst = [System.Management.Automation.Language.Parser]::ParseFile($scriptFile.FullName, [ref]$null, [ref]$null)
            $redirecting = @($scriptAst.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Start-Process' -and [bool](Get-RedirectTarget $node 'RedirectStandardO\w*|RSO') }, $true))
            if ($redirecting.Count -eq 0) { continue }
            $relative = [IO.Path]::GetRelativePath($scriptsRoot, $scriptFile.FullName).Replace('\', '/')
            $redirectingScripts += $relative
            if ($relative -notin $archiveFirst) {
                Assert-True $freshPathEachRun.ContainsKey($relative) "$relative 把子进程输出重定向到文件:要么先归档(加进 archiveFirst),要么在 freshPathEachRun 登记为什么冲不掉旧日志"
                continue
            }
            foreach ($call in $redirecting) {
                $expected = "Move-PreviousRunLog -LogFile $(Get-RedirectTarget $call 'RedirectStandardO\w*|RSO'), $(Get-RedirectTarget $call 'RedirectStandardE\w*|RSE') -ArchiveDir `$LogArchiveDir"
                $previous = Get-PreviousStatement $call
                $actual = if ($previous) { $previous.Extent.Text } else { '' }
                Assert-Equal $expected $actual "$relative 第 $($call.Extent.StartLineNumber) 行的 Start-Process,上一条语句必须归档它要重定向的那两个文件"
            }
        }
        foreach ($registered in @($archiveFirst) + @($freshPathEachRun.Keys)) {
            Assert-True ($registered -in $redirectingScripts) "$registered 已不再重定向子进程输出(或已改名),把它从登记里清掉"
        }
    }
    Test-Case '契约:tools/scripts 下的 shell 脚本把后台进程的输出写进 .log 之前,先对同一路径调用 archive_previous_log' {
        # 「> 文件 2>&1 &」会清空同名文件;>> 是追加,不在此列。
        $launchCount = 0
        foreach ($scriptFile in Get-ChildItem -LiteralPath $scriptsRoot -Filter '*.sh' -File) {
            $lines = @(Get-Content -LiteralPath $scriptFile.FullName)
            for ($i = 0; $i -lt $lines.Count; $i++) {
                if ($lines[$i] -notmatch '(?<![>&0-9])>\s*"(?<path>[^"]+\.log)"\s*2>&1\s*&\s*$') { continue }
                $launchCount++
                $archiveCall = "archive_previous_log `"$($Matches.path)`""
                $archivedBefore = @($lines[0..$i] | Where-Object { $_.Trim() -ceq $archiveCall }).Count -gt 0
                Assert-True $archivedBefore "$($scriptFile.Name) 第 $($i + 1) 行清空 $($Matches.path) 之前,没有调用 $archiveCall"
            }
        }
        Assert-True ($launchCount -ge 4) 'deploy-staging.sh 的四处后台启动(Go 服务、scene、gate、网关)都要被认出来;认不出说明写法变了,这条用例的正则要跟着改'
    }
    # deploy-staging.sh 只在 Linux 用,函数里是 GNU find / sort / mv;Windows 上的 bash 可能是 WSL 的,路径对不上,不在这里跑。
    if (-not $IsWindows) {
        Test-Case 'deploy-staging.sh 的 archive_previous_log:挪进归档、留最近若干代、不覆盖已有归档,文件不在时什么都不做' {
            $source = Get-Content -LiteralPath (Join-Path $scriptsRoot 'deploy-staging.sh') -Raw
            $function = [regex]::Match($source, '(?ms)^archive_previous_log\(\) \{.*?^\}').Value
            Assert-True ($function.Length -gt 0) '在 deploy-staging.sh 里找到 archive_previous_log'
            $logDir = Join-Path $testRoot 'staging'
            $archiveRoot = Join-Path $logDir 'archive'
            $now = [datetime]::UtcNow
            $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261201-000000') -FileName 'login.log' -Content 'round 1' -LastWriteTimeUtc $now.AddDays(-2)
            $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261202-000000') -FileName 'login.log' -Content 'round 2' -LastWriteTimeUtc $now.AddDays(-1)
            $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261203-000000') -FileName 'login.log' -Content 'archived earlier' -LastWriteTimeUtc $now.AddHours(-1)
            $live = New-TestLogFile -Directory $logDir -FileName 'login.log' -Content 'round 4'
            # 只取函数本身,不执行脚本顶层;同一个文件调两次,第二次文件已不在。
            $driver = Join-Path $testRoot 'archive_previous_log_driver.sh'
            Set-Content -LiteralPath $driver -Value ("set -euo pipefail`nARCHIVE_STAMP=20261203-000000`nLOG_GENERATIONS_TO_KEEP=2`nLOG_BYTES_TO_KEEP=1048576`n$function`narchive_previous_log `"`$1`"`narchive_previous_log `"`$1`"`n")
            & bash $driver $live
            Assert-Equal 0 $LASTEXITCODE '两次调用都正常返回'
            Assert-Equal $false (Test-Path -LiteralPath $live) '顶层的日志已挪走'
            Assert-Equal 'archived earlier' (Get-TestLogContent (Join-Path $archiveRoot '20261203-000000/login.log')) '同名的已有归档没被覆盖'
            Assert-Equal 'round 4' (Get-TestLogContent (Join-Path $archiveRoot '20261203-000000-2/login.log')) '这一轮进了带序号的目录'
            Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261202-000000')) '超出代数的删掉,目录空了一并删'
            Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261201-000000')) '最旧的一代同样删掉'
        }
        Test-Case 'deploy-staging.sh 的 archive_previous_log:字节上限与本机同一规则(最新的一代再大也留,第一份放不下的连同更旧的都删)' {
            $source = Get-Content -LiteralPath (Join-Path $scriptsRoot 'deploy-staging.sh') -Raw
            $function = [regex]::Match($source, '(?ms)^archive_previous_log\(\) \{.*?^\}').Value
            $logDir = Join-Path $testRoot 'staging-bytes'
            $archiveRoot = Join-Path $logDir 'archive'
            $now = [datetime]::UtcNow
            $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261201-000000') -FileName 'scene.log' -Content ('a' * 10) -LastWriteTimeUtc $now.AddDays(-3)
            $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261202-000000') -FileName 'scene.log' -Content ('b' * 100) -LastWriteTimeUtc $now.AddDays(-2)
            $null = New-TestLogFile -Directory (Join-Path $archiveRoot '20261203-000000') -FileName 'scene.log' -Content ('c' * 40) -LastWriteTimeUtc $now.AddDays(-1)
            $live = New-TestLogFile -Directory $logDir -FileName 'scene.log' -Content ('d' * 50)
            $driver = Join-Path $testRoot 'archive_previous_log_bytes_driver.sh'
            Set-Content -LiteralPath $driver -Value ("set -euo pipefail`nARCHIVE_STAMP=20261204-000000`nLOG_GENERATIONS_TO_KEEP=20`nLOG_BYTES_TO_KEEP=120`n$function`narchive_previous_log `"`$1`"`n")
            & bash $driver $live
            Assert-Equal 0 $LASTEXITCODE '正常返回'
            Assert-Equal ('d' * 50) (Get-TestLogContent (Join-Path $archiveRoot '20261204-000000/scene.log')) '刚挪进来的留着'
            Assert-Equal ('c' * 40) (Get-TestLogContent (Join-Path $archiveRoot '20261203-000000/scene.log')) '还放得下的上一代留着'
            Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261202-000000')) '放不下的那一代删掉'
            Assert-Equal $false (Test-Path -LiteralPath (Join-Path $archiveRoot '20261201-000000')) '比它更旧的也删掉'
        }
        Test-Case 'deploy-staging.sh 的 archive_previous_log:清旧归档时 find 出错(有目录读不了)也不中断部署' {
            # 脚本开着 set -e 与 pipefail:清理那条管道末尾少了 || true,这里就会在函数里退出,echo 不到 survived。
            # 以 root 跑时 chmod 000 挡不住读,走不到出错的分支,但这条照样不红。
            $source = Get-Content -LiteralPath (Join-Path $scriptsRoot 'deploy-staging.sh') -Raw
            $function = [regex]::Match($source, '(?ms)^archive_previous_log\(\) \{.*?^\}').Value
            $logDir = Join-Path $testRoot 'staging-unreadable'
            $locked = Join-Path $logDir 'archive/20261201-000000'
            New-Item -ItemType Directory -Path $locked -Force | Out-Null
            $live = New-TestLogFile -Directory $logDir -FileName 'gate.log' -Content 'round 2'
            $driver = Join-Path $testRoot 'archive_previous_log_unreadable_driver.sh'
            # trap 在退出时把权限还回去,否则 finally 删不掉测试目录。
            Set-Content -LiteralPath $driver -Value ("set -euo pipefail`nARCHIVE_STAMP=20261202-000000`nLOG_GENERATIONS_TO_KEEP=20`nLOG_BYTES_TO_KEEP=1048576`n$function`nchmod 000 `"`$2`"`ntrap 'chmod 755 `"`$2`"' EXIT`narchive_previous_log `"`$1`"`necho survived`n")
            $output = & bash $driver $live $locked 2>$null
            Assert-Equal 0 $LASTEXITCODE '正常返回'
            Assert-Match ($output -join "`n") 'survived' '函数返回后部署接着往下走'
            Assert-Equal 'round 2' (Get-TestLogContent (Join-Path $logDir 'archive/20261202-000000/gate.log')) '日志照样挪进了归档'
        }
    }
}
finally {
    if (Test-Path -LiteralPath $testRoot) { Remove-Item -LiteralPath $testRoot -Recurse -Force }
}
exit (Complete-TestRun -SuiteName '启动前挪走上一轮日志')
