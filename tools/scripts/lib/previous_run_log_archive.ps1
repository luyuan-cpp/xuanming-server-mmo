# 本机启动脚本(go_services.ps1、cpp_nodes.ps1)起进程前,把同一实例上一轮的 stdout / stderr 日志挪进归档目录。
#
# 为什么要挪:两个脚本都用 Start-Process -RedirectStandardOutput / -RedirectStandardError 把实例输出写到
# run/logs/<go_services|cpp_nodes>/<实例>.stdout.log / .stderr.log,重定向会截断同名文件,上一轮的日志
# 在新进程起来那一刻就没了(2026-12-09 的事故复盘因此查不到上午那一轮,
# 见 docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md §8)。
#
# 归档目录 = <日志目录>/archive/<本次启动时刻>/,调用方每次运行定一个,同一次启动挪走的文件放在一起。
# 目录名是挪走的时刻(即下一轮启动的时刻),不是被挪走那一轮开始的时刻;文件的修改时间原样保留。
# 放子目录而不在同目录改名:Alloy(deploy/observability/alloy/config.alloy)只采日志目录顶层的
# *.stdout.log / *.stderr.log,改名后留在顶层会被当成新文件,从头再送一遍 Loki。
# 不自动删旧归档,与 run/logs/game-launcher/<时间戳>/、bin/logs/cpp_nodes/ 的本机惯例一致;要清用 dev clean-logs。

function Move-PreviousRunLog {
    param(
        [Parameter(Mandatory = $true)][string[]]$LogFile,
        [Parameter(Mandatory = $true)][string]$ArchiveDir
    )
    foreach ($file in $LogFile) {
        if (-not (Test-Path -LiteralPath $file -PathType Leaf)) { continue }
        New-Item -ItemType Directory -Path $ArchiveDir -Force | Out-Null
        $target = Join-Path $ArchiveDir ([IO.Path]::GetFileName($file))
        try {
            Move-Item -LiteralPath $file -Destination $target -ErrorAction Stop
        } catch {
            # 上一轮的进程没记在 PID 文件里却还活着时,它开着这个文件,挪不动:先把已有内容复制走,
            # 新进程照旧截断重写。复制也失败就抛错停下,不让这次启动把它冲掉。
            Copy-Item -LiteralPath $file -Destination $target -ErrorAction Stop
            Write-Warning "previous run log $file is still held open; copied it to $target instead of moving it"
        }
    }
}
