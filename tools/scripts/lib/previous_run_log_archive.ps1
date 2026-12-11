# 本机启动脚本(go_services.ps1、cpp_nodes.ps1)起进程前,把同一实例上一轮的 stdout / stderr 日志挪进归档目录。
#
# 为什么要挪:两个脚本都用 Start-Process -RedirectStandardOutput / -RedirectStandardError 把实例输出写到
# run/logs/<go_services|cpp_nodes>/<实例>.stdout.log / .stderr.log,重定向会截断同名文件,上一轮的日志
# 在新进程起来那一刻就没了(2026-12-09 的事故复盘因此查不到上午那一轮,
# 见 docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md §8)。
#
# 做法照 logrotate 的模型(分析与没选的做法见 docs/ops/log-management.md「上一轮的启动器日志」):
#   - 实时文件名固定不变,起进程前把旧文件改名挪进 <日志目录>/archive/<启动标识>/,文件的修改时间原样保留;
#   - 每个日志文件各留最新的一段归档:至多若干代、合计至多若干字节,更旧的删掉
#     (logrotate 的 rotate N 加上 Docker 日志「份数 × 单份大小」那样的字节上限,按文件各算各的);
#   - 挪不动(上一轮的进程还开着文件)就复制已有内容,截断由新进程的重定向完成(logrotate 的 copytruncate);
#   - 归档里已有同名文件时换一个带序号的目录,从不覆盖。
# 放子目录而不在同目录改名:Alloy(deploy/observability/alloy/config.alloy)只采日志目录顶层的
# *.stdout.log / *.stderr.log,改名后留在顶层会被当成新文件,从头再送一遍 Loki。
# Linux 预发的 deploy-staging.sh 有一份同规则的 archive_previous_log。

# 本次启动的归档目录名。start_game.ps1 一次启动会分几批调用启动脚本,它把自己的启动标识经
# MMORPG_LOG_ARCHIVE_STAMP 传下来,同一次启动挪走的日志就落在同名目录里,和 run/logs/game-launcher/<标识>/ 对得上。
# 单独调用启动脚本时取当前时刻。
function Get-PreviousRunLogArchiveStamp {
    $inherited = [Environment]::GetEnvironmentVariable('MMORPG_LOG_ARCHIVE_STAMP', 'Process')
    $now = Get-Date -Format 'yyyyMMdd-HHmmss-fff'
    if ([string]::IsNullOrWhiteSpace($inherited)) { return $now }
    # 它会成为目录名:形状不对就不用它(不拿来拼路径),改用当前时刻并告警。
    # 不抛错:两个启动脚本的每条命令(含 stop、status)一开头都要算它,只是归档目录的名字,不能因此停不了服。
    if ($inherited -cnotmatch '^[0-9]{8}-[0-9]{6}-[0-9]{3}$') {
        Write-Warning "MMORPG_LOG_ARCHIVE_STAMP '$inherited' does not look like yyyyMMdd-HHmmss-fff; ignoring it and using $now"
        return $now
    }
    return $inherited
}

function Move-PreviousRunLog {
    param(
        [Parameter(Mandatory = $true)][string[]]$LogFile,
        [Parameter(Mandatory = $true)][string]$ArchiveDir,
        # 每个日志文件留最近多少代归档。20 代约等于重度调试两天(2026-12-10 一天启动了 10 次),一次启动的全部日志约 0.6 MB。
        [ValidateRange(1, 1000)][int]$GenerationsToKeep = 20,
        # 每个日志文件的归档合计至多多少字节。平常一个文件一轮几百 KB,20 代远不到 32 MiB,上限只在开着 DEBUG 跑大量请求时起作用;
        # 一个日志目录的归档总量因此至多「日志文件数 × 32 MiB」(本机 Go 约 50 个文件、C++ 约 20 个)。
        [ValidateRange(1, [long]::MaxValue)][long]$BytesToKeep = 32MB
    )
    foreach ($file in $LogFile) {
        if (-not (Test-Path -LiteralPath $file -PathType Leaf)) { continue }
        $name = [IO.Path]::GetFileName($file)
        # 这个目录里已经有同名归档(同一次启动里同一实例起了两次,或调用方沿用了旧的启动标识):换一个带序号的目录,不覆盖。
        $targetDir = $ArchiveDir
        for ($sequence = 2; Test-Path -LiteralPath (Join-Path $targetDir $name); $sequence++) { $targetDir = "${ArchiveDir}-$sequence" }
        New-Item -ItemType Directory -Path $targetDir -Force | Out-Null
        $target = Join-Path $targetDir $name
        try {
            Move-Item -LiteralPath $file -Destination $target -ErrorAction Stop
        } catch {
            # 上一轮的进程没记在 PID 文件里却还活着时,它开着这个文件,挪不动:先把已有内容复制走,
            # 新进程照旧截断重写。复制也失败就抛错停下,不让这次启动把它冲掉。
            Copy-Item -LiteralPath $file -Destination $target -ErrorAction Stop
            Write-Warning "previous run log $file is still held open; copied it to $target instead of moving it"
        }
        Remove-ExpiredPreviousRunLog -ArchiveRoot (Split-Path -Parent $ArchiveDir) -Name $name -GenerationsToKeep $GenerationsToKeep -BytesToKeep $BytesToKeep
    }
}

# 一个日志文件的归档只留最新的一段:至多 $GenerationsToKeep 代,并且合计不超过 $BytesToKeep 字节。
# 最新的一代无论多大都留:它就是刚结束、最可能要查的那一轮。从第一份放不下的那一代起,它和更旧的都删。
# 新旧按文件的最后写入时间排(挪动和复制都保留它),不按目录名:目录名只是启动标识。删空的归档目录一并删。
function Remove-ExpiredPreviousRunLog {
    param(
        [Parameter(Mandatory = $true)][string]$ArchiveRoot,
        [Parameter(Mandatory = $true)][string]$Name,
        [Parameter(Mandatory = $true)][int]$GenerationsToKeep,
        [Parameter(Mandatory = $true)][long]$BytesToKeep
    )
    $generations = @(Get-ChildItem -LiteralPath $ArchiveRoot -Directory | Get-ChildItem -File -Filter $Name | Sort-Object LastWriteTimeUtc -Descending)
    $keepCount = 0
    $keptBytes = 0L
    foreach ($generation in $generations) {
        if ($keepCount -gt 0 -and ($keepCount -ge $GenerationsToKeep -or $keptBytes + $generation.Length -gt $BytesToKeep)) { break }
        $keepCount++
        $keptBytes += $generation.Length
    }
    foreach ($generation in $generations | Select-Object -Skip $keepCount) {
        try {
            Remove-Item -LiteralPath $generation.FullName -Force -ErrorAction Stop
            if (-not (Get-ChildItem -LiteralPath $generation.DirectoryName -Force | Select-Object -First 1)) {
                Remove-Item -LiteralPath $generation.DirectoryName -Force -ErrorAction Stop
            }
        } catch {
            # 清旧归档是顺手的事:删不掉(被查看器开着)只告警,下次启动再试,不能因此起不了服。
            Write-Warning "could not remove expired archived log $($generation.FullName): $($_.Exception.Message)"
        }
    }
}
