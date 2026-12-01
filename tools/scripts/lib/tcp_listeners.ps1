#requires -Version 7
<#
.SYNOPSIS
    本机 TCP 监听端口与 PID 快速查询（纯 PowerShell + 系统 netstat，fail-closed）。
.DESCRIPTION
    替代慢速的 CIM/WMI Get-NetTCPConnection -State Listen（在连接数多或运行 Docker/WSL 的
    Windows 宿主机上单次常耗时 4~5 秒，本函数仅 ~0.15~0.2 秒），同时保持严格的
    IPv4/IPv6 解析与失败中止语义：查询失败绝不当作“端口空闲”。
#>

function ConvertFrom-NetstatListeningLines {
    param([AllowEmptyCollection()][string[]]$Lines = @())

    $pattern = [regex]::new('^\s*TCP\s+(?:\[[^\]]+\]|\d{1,3}(?:\.\d{1,3}){3}):(?<port>\d+)\s+\S+\s+LISTENING\s+(?<pid>\d+)\s*$', [Text.RegularExpressions.RegexOptions]::IgnoreCase)
    $entries = [Collections.Generic.List[object]]::new()
    foreach ($line in @($Lines)) {
        if ([string]::IsNullOrWhiteSpace($line)) { continue }
        $match = $pattern.Match($line)
        if (-not $match.Success) { continue }
        $port = 0
        $processId = 0
        if (-not [int]::TryParse($match.Groups['port'].Value, [ref]$port) -or $port -lt 1 -or $port -gt 65535) { continue }
        if (-not [int]::TryParse($match.Groups['pid'].Value, [ref]$processId) -or $processId -lt 0) { continue }
        $entries.Add([pscustomobject]@{
            LocalPort     = $port
            OwningProcess = $processId
        })
    }
    return $entries.ToArray()
}

function Get-LocalTcpListeners {
    $netstat = if (-not [string]::IsNullOrWhiteSpace($env:SystemRoot)) {
        Join-Path $env:SystemRoot 'System32\netstat.exe'
    } else {
        'netstat.exe'
    }
    $start = [Diagnostics.ProcessStartInfo]::new()
    $start.FileName = $netstat
    $start.ArgumentList.Add('-ano')
    $start.UseShellExecute = $false
    $start.CreateNoWindow = $true
    $start.RedirectStandardOutput = $true
    $start.RedirectStandardError = $true

    $process = [Diagnostics.Process]::new()
    $process.StartInfo = $start
    try {
        if (-not $process.Start()) {
            throw 'Failed to start netstat.exe to query local listening TCP ports.'
        }
        $stdoutTask = $process.StandardOutput.ReadToEndAsync()
        $stderrTask = $process.StandardError.ReadToEndAsync()
        if (-not $process.WaitForExit(15000)) {
            try { $process.Kill($true) } catch { }
            throw 'Timed out querying local listening TCP ports via netstat.exe (15s).'
        }
        $null = $stdoutTask.Wait(5000)
        $null = $stderrTask.Wait(5000)
        if ($process.ExitCode -ne 0) {
            throw "Failed to query local listening TCP ports via netstat.exe (exit code $($process.ExitCode))."
        }
        $stdout = if ($stdoutTask.IsCompleted) { $stdoutTask.Result } else { '' }
        if ([string]::IsNullOrWhiteSpace($stdout)) {
            throw 'netstat.exe returned empty output while querying local listening TCP ports.'
        }
        return @(ConvertFrom-NetstatListeningLines -Lines ($stdout -split '\r?\n'))
    } finally {
        $process.Dispose()
    }
}
