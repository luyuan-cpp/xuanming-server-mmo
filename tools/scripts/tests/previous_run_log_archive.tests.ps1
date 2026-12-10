#requires -Version 7
<#
.SYNOPSIS
    本机启动脚本起进程前挪走上一轮日志(lib/previous_run_log_archive.ps1)的回归。
.DESCRIPTION
    只在独立临时目录里建文件、挪文件,不起进程,不碰真实的 run/logs。
.EXAMPLE
    pwsh -File tools/scripts/tests/previous_run_log_archive.tests.ps1
#>
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"
. "$PSScriptRoot/../lib/previous_run_log_archive.ps1"

$testRoot = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-previous-run-log-tests-' + [guid]::NewGuid().ToString('N'))
try {
    Test-Case '上一轮的 stdout/stderr 都在:原样挪进归档目录,顶层不再有' {
        $logDir = Join-Path $testRoot 'moved'
        $archiveDir = Join-Path $logDir 'archive/20261209-111123-133'
        New-Item -ItemType Directory -Path $logDir -Force | Out-Null
        $out = Join-Path $logDir 'login.stdout.log'
        $err = Join-Path $logDir 'login.stderr.log'
        Set-Content -LiteralPath $out -Value 'previous run stdout'
        Set-Content -LiteralPath $err -Value 'previous run stderr'
        Move-PreviousRunLog -LogFile $out, $err -ArchiveDir $archiveDir
        Assert-Equal $false (Test-Path -LiteralPath $out) 'stdout 已挪走'
        Assert-Equal $false (Test-Path -LiteralPath $err) 'stderr 已挪走'
        Assert-Equal 'previous run stdout' (Get-Content -LiteralPath (Join-Path $archiveDir 'login.stdout.log') -Raw).Trim() 'stdout 内容不变'
        Assert-Equal 'previous run stderr' (Get-Content -LiteralPath (Join-Path $archiveDir 'login.stderr.log') -Raw).Trim() 'stderr 内容不变'
    }
    Test-Case '第一次启动没有上一轮:什么都不做,也不建空的归档目录' {
        $logDir = Join-Path $testRoot 'fresh'
        $archiveDir = Join-Path $logDir 'archive/20261209-111123-133'
        New-Item -ItemType Directory -Path $logDir -Force | Out-Null
        Move-PreviousRunLog -LogFile (Join-Path $logDir 'db.stdout.log'), (Join-Path $logDir 'db.stderr.log') -ArchiveDir $archiveDir
        Assert-Equal $false (Test-Path -LiteralPath $archiveDir) '没有文件就不建目录'
    }
    Test-Case '上一轮进程还开着文件:挪不动就复制已有内容并告警,原文件留在原处' {
        $logDir = Join-Path $testRoot 'held'
        $archiveDir = Join-Path $logDir 'archive/20261209-111123-133'
        New-Item -ItemType Directory -Path $logDir -Force | Out-Null
        $out = Join-Path $logDir 'scene_manager.stdout.log'
        Set-Content -LiteralPath $out -Value 'still running'
        # 共享方式同 Start-Process 重定向的句柄:允许别人读写,不允许删除或改名。
        $holder = [IO.File]::Open($out, [IO.FileMode]::Open, [IO.FileAccess]::ReadWrite, [IO.FileShare]::ReadWrite)
        try {
            Move-PreviousRunLog -LogFile $out -ArchiveDir $archiveDir -WarningVariable warnings -WarningAction SilentlyContinue
        } finally {
            $holder.Dispose()
        }
        Assert-Equal 'still running' (Get-Content -LiteralPath (Join-Path $archiveDir 'scene_manager.stdout.log') -Raw).Trim() '已有内容复制进了归档'
        Assert-Equal $true (Test-Path -LiteralPath $out) '原文件还在,由新进程截断重写'
        Assert-Match ($warnings -join "`n") 'still held open' '告警说明改成了复制'
    }
}
finally {
    if (Test-Path -LiteralPath $testRoot) { Remove-Item -LiteralPath $testRoot -Recurse -Force }
}
exit (Complete-TestRun -SuiteName '启动前挪走上一轮日志')
