<#
.SYNOPSIS
  一键拉起本地 LiveKit SFU（优先 Docker Compose，Docker 未启动时自动使用 run/bin/livekit-server.exe），
  并输出/注入 Go / Java / Python 三套后端通用的 TEAM_VOICE_* 本地联调环境变量。

.EXAMPLE
  # 启动本地 LiveKit 并打印要导出的环境变量
  pwsh -File tools/scripts/dev_livekit_voice.ps1

  # 在当前 PowerShell 会话中直接点源加载环境变量后再起服：
  . .\tools\scripts\dev_livekit_voice.ps1 -ApplyEnv
#>
[CmdletBinding()]
param(
    [switch]$ApplyEnv,
    [switch]$Stop,
    [string]$NodeIp = '127.0.0.1',
    [string]$RoomSalt = 'local-dev-voice-room-salt-0123456789'
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'lib/previous_run_log_archive.ps1')
$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..\..')).Path
$pidFile = Join-Path $repoRoot 'run\pids\livekit-dev.pid'
$logDir = Join-Path $repoRoot 'run\logs'
$LogArchiveDir = Join-Path $logDir (Join-Path 'archive' (Get-PreviousRunLogArchiveStamp))
$binExe = Join-Path $repoRoot 'run\bin\livekit-server.exe'

if ($Stop) {
    if (Test-Path $pidFile) {
        $procId = [int](Get-Content $pidFile -Raw).Trim()
        Stop-Process -Id $procId -Force -ErrorAction SilentlyContinue
        Remove-Item -Force $pidFile -ErrorAction SilentlyContinue
        Write-Host "Stopped native livekit-server (PID=$procId)."
    }
    docker compose -f (Join-Path $repoRoot 'deploy\docker-compose.livekit.yml') down 2>$null | Out-Null
    return
}

function Test-LiveKitReady {
    try {
        $r = Invoke-WebRequest -Uri 'http://127.0.0.1:7880/' -TimeoutSec 2 -UseBasicParsing
        return ($r.StatusCode -eq 200)
    } catch {
        return $false
    }
}

if (-not (Test-LiveKitReady)) {
    docker ps -q 2>$null | Out-Null
    if ($LASTEXITCODE -eq 0) {
        Write-Host 'Starting LiveKit via deploy/docker-compose.livekit.yml ...'
        docker compose -f (Join-Path $repoRoot 'deploy\docker-compose.livekit.yml') up -d
        if ($LASTEXITCODE -ne 0) { throw "docker compose livekit failed ($LASTEXITCODE)" }
    } elseif (Test-Path $binExe) {
        New-Item -ItemType Directory -Force -Path (Split-Path $pidFile), $logDir | Out-Null
        $stdout = Join-Path $logDir 'livekit-dev.stdout.log'
        $stderr = Join-Path $logDir 'livekit-dev.stderr.log'
        Write-Host "Starting native LiveKit ($binExe) ..."
        # 重定向会截断同名文件:紧挨着 Start-Process 先把上一轮的挪走(契约见 tests/previous_run_log_archive.tests.ps1)。
        Move-PreviousRunLog -LogFile $stdout, $stderr -ArchiveDir $LogArchiveDir
        $p = Start-Process -FilePath $binExe -ArgumentList @('--dev', '--bind', '0.0.0.0', '--node-ip', $NodeIp) `
            -RedirectStandardOutput $stdout -RedirectStandardError $stderr -PassThru -WindowStyle Hidden
        Set-Content -Path $pidFile -Value $p.Id -Encoding ascii
    } else {
        throw "Docker engine is not running and $binExe was not found."
    }

    for ($i = 0; $i -lt 15; $i++) {
        if (Test-LiveKitReady) { break }
        Start-Sleep -Milliseconds 500
    }
    if (-not (Test-LiveKitReady)) {
        throw 'LiveKit did not become healthy on http://127.0.0.1:7880/ within 7.5s.'
    }
}

Write-Host '[OK] LiveKit SFU is live at ws://127.0.0.1:7880 (Twirp HTTP: http://127.0.0.1:7880)'

$envMap = [ordered]@{
    TEAM_VOICE_ENABLED            = 'true'
    TEAM_VOICE_ROOM_PREFIX        = 'tv'
    TEAM_VOICE_ROOM_SALT          = $RoomSalt
    TEAM_VOICE_LIVEKIT_SERVER_URL = 'ws://127.0.0.1:7880'
    TEAM_VOICE_LIVEKIT_HTTP_URL   = 'http://127.0.0.1:7880'
    TEAM_VOICE_LIVEKIT_API_KEY    = 'devkey'
    TEAM_VOICE_LIVEKIT_API_SECRET = 'secret'
}

if ($ApplyEnv) {
    foreach ($kv in $envMap.GetEnumerator()) {
        Set-Item -Path ("Env:" + $kv.Key) -Value $kv.Value
    }
    Write-Host '[OK] Applied TEAM_VOICE_* dev environment variables to current shell.'
} else {
    Write-Host 'Export these env vars before starting Go match / Java game-team / Python match:'
    foreach ($kv in $envMap.GetEnumerator()) {
        Write-Host ("  `$env:{0} = '{1}'" -f $kv.Key, $kv.Value)
    }
}
