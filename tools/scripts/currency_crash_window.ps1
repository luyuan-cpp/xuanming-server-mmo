<#
.SYNOPSIS
    Currency-crash-window verification driver. Runs the 4 cases (A/B/C/D)
    described in docs/notes/currency-crash-window-verification.md and writes
    the results table to the same document's "执行结果" appendix.

.DESCRIPTION
    Each case is two robot legs separated by either kill -9 + restart (A/B/C)
    or a normal LeaveGame (D):

      Leg 1 (pre):   robot logs in → reads pre balance → GmAddCurrency 10000
                     → reads post balance → exits (no LeaveGame for A/B/C
                     so the variant lives only in scene memory; D uses the
                     normal logout path inside the robot scenario).
      <kill / wait>
      Leg 2 (post):  robot logs in → reads pre balance (= "what survived")
                     → exits.

    Per case we record:
      - leg1_pre, leg1_post, leg1_delta
      - wait_seconds (actual time between leg1 exit and kill)
      - leg2_pre  (== leg2_post since add_amount=0)
      - lost      = leg1_post - leg2_pre  (gold that disappeared due to kill)
      - expected  = "lost" or "preserved" depending on case
      - pass/fail

    This script does NOT launch gate, login, db, or other go services — those
    are assumed to already be running via tools/scripts/go_services.ps1 +
    tools/scripts/cpp_nodes.ps1. It DOES launch/restart the scene node since
    that's the unit under test.

.PARAMETER Cases
    Comma-separated list of cases to run: A, B, C, D. Default: all four.

.PARAMETER Account
    Account name to use for the robot. Default: robot_0001. Each case uses a
    different account so a failed case doesn't leak state into the next.

.PARAMETER NoReset
    By default the script wipes redis/mysql/kafka offsets before each case
    (per CLAUDE.md §9.6). Pass -NoReset to skip the wipe — only useful when
    iterating the script itself; never set for a real run.

.PARAMETER OutDir
    Where to write per-leg snapshot JSONs and the summary table.
    Default: robot/logs/currency-crash-window-<yyyyMMdd-HHmmss>

.PARAMETER ScenePort
    Scene metrics port to wait on after restart (default 9150). Used to know
    when the new scene process is actually ready to accept the post-leg robot.

.EXAMPLE
    pwsh tools/scripts/currency_crash_window.ps1
    Runs all four cases with default settings.

.EXAMPLE
    pwsh tools/scripts/currency_crash_window.ps1 -Cases C
    Run only case C (accelerated cross-period via SCENE_PLAYER_SAVE_INTERVAL_SECONDS=10).
#>
param(
    [string]$Cases = "A,B,C,D",
    [string]$Account = "robot_0001",
    [switch]$NoReset,
    [string]$OutDir,
    # Deprecated/unused: scene readiness is now detected via the scene process +
    # cpp_nodes.ps1's "STARTED SUCCESSFULLY" banner, not a fixed metrics port
    # (scene ports are assigned dynamically; 9150 is scene_manager, not scene).
    # Kept only so older invocations passing -ScenePort don't error.
    [int]$ScenePort = 9150,
    # Zone whose MySQL schema (zone_<Zone>_db) gets wiped between cases. Must
    # match the robot config's zone_id (robot.currency-crash.yaml -> zone_id: 1).
    [int]$Zone = 1,
    # data_service 全局库(go/data_service/etc/data_service.yaml 的 SnapshotMySQL.DBName):
    # 映射持久化的路由表与账号目录在这里(见 Clear-GlobalRouteTables):只清 player_store 不清账号目录,
    # 下一条用例登录会读到旧角色,认领时写权行已经没了(LOAD_AND_CLAIM_NO_OWNER)。
    [string]$GlobalDbName = "mmorpg_global"
)

$ResetData = -not $NoReset

$ErrorActionPreference = "Stop"

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot  = Resolve-Path (Join-Path $ScriptDir "..\..")
$RobotDir  = Join-Path $RepoRoot "robot"
$RobotExe  = Join-Path $RobotDir "robot.exe"
$RobotCfg  = Join-Path $RobotDir "etc\robot.currency-crash.yaml"
# 目录的片数和库名(Get-YamlScalar、Get-DirectoryDbNames),见 Get-GlobalResetDatabases。
. (Join-Path $ScriptDir "lib\release_common.ps1")

if (-not $OutDir) {
    $ts     = (Get-Date).ToString("yyyyMMdd-HHmmss")
    $OutDir = Join-Path $RepoRoot "robot\logs\currency-crash-window-$ts"
}
$null = New-Item -ItemType Directory -Force -Path $OutDir

Write-Host "Out dir: $OutDir" -ForegroundColor Cyan

# ── Helpers ────────────────────���─────────────────────────────────────────

# 全局库里的路由表与账号目录(docs/design/player-route-mapping-durability-proposal.md §15):数据表 TRUNCATE,
# 单行表 route_meta 原地复位 writable。与 stress_round19.ps1 的同名函数同一口径,改一处两处同改。
#
# route_meta 不 TRUNCATE:本脚本在服务运行中清库,meta 行没了之后建角会一直 fail-closed(route_meta 缺行),直到下次 -migrate。
# 原地复位不换 generation。
#
# 比 Invoke-DataReset 里存档库表的清理更严格 —— SQL 失败就 throw,不 2>&1 | Out-Null 吞掉:路由表还留着上一轮的行时,
# 同一个 id 再注册会落进冲突或已存在分支,等于拿上一轮的映射跑这一轮,而且没有任何报错。
# 只处理已存在的表:没跑过迁移的库里一张都没有,是合法状态。
#
# 本脚本只连本机 mysql 容器。TiDB 环境的清库按 docs/design/tidb-phase1-and-launch-readiness.md §3.5 做:
# TiDB 上 TRUNCATE 会换表 ID、丢掉预切与 table attributes,清完要重跑 `route_tool -f <yaml> tidb-prepare -zones=… -dry-run=false`
# (连库身份取 MMORPG_SQL_SCHEMA_DSN 与 MMORPG_SQL_SCHEMA_PRINCIPAL,不用 yaml 里的账号)。
# 既有全量本地 reset 同时清全局角色目录；Redis清空不再删除SQL归属。仅原显式wipe门禁允许执行。
# 目录每片一个库(zone_merged_into、zone_merge_history 只在第 0 片,只清已存在的表),流水库没有这些表,只复位 route_meta。
$RouteDataTables   = @('account_role_trade_holder', 'account_role_admission', 'account_role_transfer_receipt', 'account_role_trade', 'account_role_removal', 'account_role_rename', 'account_role', 'account_role_ref', 'account_deletion_receipt', 'account_directory', 'player_name_owner', 'player_route', 'zone_merged_into', 'zone_merge_history')
$RouteMetaResetSql = 'UPDATE route_meta SET writable=1 WHERE id=1;'

# 目录各片(Directory.LogicalShards,与 data_service 同一来源;K=1 时库名就是基名)和流水库。
function Get-GlobalResetDatabases {
    $shards = Get-YamlScalar -Path (Join-Path $RepoRoot 'go/data_service/etc/data_service.yaml') -KeyPath 'Directory.LogicalShards'
    $k = if ($shards.Found -and -not [string]::IsNullOrEmpty($shards.Value)) { [int]$shards.Value } else { 1 }
    return [pscustomobject]@{ Directory = @(Get-DirectoryDbNames -Base $GlobalDbName -LogicalShards $k); Ledger = (Get-DirectoryLedgerDbName -Base $GlobalDbName) }
}

# 在全局库所在的 MySQL 上执行一段 SQL(不指定默认库,语句自己带库名或 USE),非 0 退出码即 throw。
# 返回 stdout 的非空行(-N -B:不带列名、tab 分隔);stderr(含口令警告)不进返回值。
function Invoke-GlobalDbSql {
    param(
        [Parameter(Mandatory = $true)][string]$Sql,
        [Parameter(Mandatory = $true)][string]$What,
        [Parameter(Mandatory = $true)][string]$MysqlPwd,
        [bool]$HasDocker
    )
    # 函数内局部改回 Continue:脚本级是 Stop,而 mysql 每次都往 stderr 写口令警告。Windows PowerShell 5.1 /
    # pwsh < 7.2 下 Stop + `2>&1` 会把这行 stderr 当 NativeCommandError 直接抛出,清库在查表那一步就中断 ——
    # 成败就取决于宿主版本了。这里只认 $LASTEXITCODE(下面非 0 即 throw),stderr 只是收进 $raw 供报错引用。
    # 赋值只作用于本函数作用域,不影响脚本其它部分的 Stop。
    $ErrorActionPreference = 'Continue'
    $mysqlArgs = @('-uroot', "-p$MysqlPwd", '-N', '-B')
    if (Get-Command mysql -ErrorAction SilentlyContinue) {
        $raw = @($Sql | & mysql @mysqlArgs 2>&1)
    } elseif ($HasDocker) {
        $raw = @($Sql | & docker exec -i mysql mysql @mysqlArgs 2>&1)
    } else {
        throw "[reset] mysql client not on PATH and docker unavailable — cannot reach global DB $GlobalDbName"
    }
    $code = $LASTEXITCODE
    if ($code -ne 0) {
        $errText = ($raw | ForEach-Object { "$_" }) -join ' | '
        throw "[reset] global DB ${What} failed (mysql exit ${code}): $errText"
    }
    return @($raw | Where-Object { $_ -isnot [System.Management.Automation.ErrorRecord] } |
        ForEach-Object { "$_".Trim() } | Where-Object { $_ })
}

function Clear-GlobalRouteTables {
    param(
        [Parameter(Mandatory = $true)][string]$MysqlPwd,
        [bool]$HasDocker
    )
    # 库名要拼进 SQL:只认普通标识符,防的是参数里带引号 / 分号。
    if ($GlobalDbName -notmatch '^[A-Za-z0-9_]+$') { throw "[reset] GlobalDbName '$GlobalDbName' is not a plain identifier" }
    $names = (@($RouteDataTables) + @('route_meta') | ForEach-Object { "'$_'" }) -join ','
    $databases = Get-GlobalResetDatabases
    foreach ($database in @($databases.Directory) + @($databases.Ledger)) {
        $existing = @(Invoke-GlobalDbSql -MysqlPwd $MysqlPwd -HasDocker $HasDocker -What 'route table lookup' -Sql (
            "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = '$database' AND TABLE_NAME IN ($names);"))
        $stmts = @()
        foreach ($t in $RouteDataTables) {
            if ($existing -contains $t) { $stmts += "TRUNCATE TABLE $t;" }
        }
        if ($existing -contains 'route_meta') { $stmts += $RouteMetaResetSql }
        if ($stmts.Count -eq 0) {
            Write-Host "[reset] no route tables in $database (migration never ran) - nothing to wipe" -ForegroundColor DarkYellow
            continue
        }
        $sql = (@("USE $database;") + $stmts) -join "`n"
        Invoke-GlobalDbSql -MysqlPwd $MysqlPwd -HasDocker $HasDocker -What 'route table wipe' -Sql $sql | Out-Null
        Write-Host "[reset] global DB ${database}: $($stmts -join ' ')" -ForegroundColor Yellow
    }
    Remove-MergedZoneEtcdCopy -HasDocker $HasDocker
}

# 合服映射的 etcd 副本(docs/design/merged-zone-etcd-copy.md):上面清掉了 zone_merge_history,第 0 片的映射版本回到 0。
# 副本还记着清表之前的版本的话,data_service 会认成「第 0 片回档了」而拒绝,所以和表一起删掉,下一个读得到第 0 片的副本重新发布。
# 本机 etcd 在名为 etcd 的容器里(与 stress_round19.ps1 的 wipe 同口径)。删不到只告警:没合过服的环境,副本的版本本来就是 0。
# 合过服的环境清表之后还要重启 data_service:在跑的进程回答过大于 0 的版本,不会跟着退回 0,只会一直报 restart this replica。
function Remove-MergedZoneEtcdCopy {
    param([bool]$HasDocker)
    # 键按目录第 0 片的库名取(shared/mergedzonecopy.Key):K=1 时就是基名,否则是 <基名>_00。
    $copyKey = "/mmorpg/merged_zone_copy/$(@((Get-GlobalResetDatabases).Directory)[0])"
    if (-not $HasDocker) {
        Write-Warning "[reset] docker unavailable - the etcd copy $copyKey of the merged zone mapping was not deleted"
        return
    }
    # 局部改回 Continue,理由同 Invoke-GlobalDbSql:stderr 不能在旧版 PowerShell 里被当成脚本错误抛出,只认退出码。
    $ErrorActionPreference = 'Continue'
    $raw = @(& docker exec etcd etcdctl del $copyKey 2>&1)
    if ($LASTEXITCODE -ne 0) {
        Write-Warning ("[reset] could not delete the etcd copy $copyKey of the merged zone mapping (exit $LASTEXITCODE): $(($raw | ForEach-Object { "$_" }) -join ' | '); " +
            "if this environment ever merged zones, data_service refuses the cleared directory until that key is deleted")
        return
    }
    Write-Host "[reset] etcd: deleted $copyKey" -ForegroundColor Yellow
}

function Invoke-DataReset {
    param([int]$Zone = 1)
    Write-Host "[reset] flushing redis / mysql / kafka offsets (zone $Zone)..." -ForegroundColor Yellow

    # Per CLAUDE.md §9.6: every kill-test login round must wipe redis/mysql/etcd
    # before the next round. We trim the wipe set to what currency persistence
    # actually depends on so this script stays usable outside stress contexts.
    #
    # This dev box runs infra (redis/mysql/kafka) inside docker containers and
    # the host redis-cli/mysql clients are NOT installed, so we detect the host
    # CLI first and fall back to `docker exec <container>` transparently.

    $hasDocker = [bool](Get-Command docker -ErrorAction SilentlyContinue)

    $mysqlPwd = $env:MYSQL_PASSWORD
    if (-not $mysqlPwd) { $mysqlPwd = "Mmorpg#2026db" }

    # Redis full flush — clears the coordination keys (owner_epoch, location, handoff fence, handoff marks).
    # 单实例,加上玩家域开发集群正在跑时的每个主节点:Cluster 的 FLUSHALL 只清本节点,见 lib/redis_local_flush.ps1。
    . (Join-Path $PSScriptRoot 'lib/redis_local_flush.ps1')
    Invoke-LocalRedisFlushAll -WriteLine { param($line) Write-Host "[reset] $line" -ForegroundColor Yellow }

    # MySQL: truncate the player tables in every player store of this region (player_store_<id>_db, region and K
    # from go/login Placement; zone databases are retired, player-data-tidb-scaling-plan.md §7.2 A17c).
    # Keep table definitions (DROP would force a re-init dance). We touch only the tables this verification reads.
    # player_audit_outbox(审计发件箱,docs/design/player-audit-outbox.md §3)同 stress_round19.ps1 的 $MySqlTables:不清的话上一轮没投完的
    # 流水与快照会投进这一轮的账本;排在最后,旧库缺这张表时 mysql 客户端停在这一条,不拦住前面几张表。
    $sql = @"
SET FOREIGN_KEY_CHECKS=0;
TRUNCATE TABLE player_store;
TRUNCATE TABLE player_centre_database;
TRUNCATE TABLE user_accounts;
TRUNCATE TABLE account_share_database;
TRUNCATE TABLE player_audit_outbox;
SET FOREIGN_KEY_CHECKS=1;
"@
    foreach ($dbName in @(Get-LoginPlayerStoreDbNames -LoginConfigPath (Join-Path $RepoRoot 'go/login/etc/login.yaml'))) {
        if (Get-Command mysql -ErrorAction SilentlyContinue) {
            $sql | & mysql -uroot "-p$mysqlPwd" $dbName 2>&1 | Out-Null
        } elseif ($hasDocker) {
            $sql | & docker exec -i mysql mysql -uroot "-p$mysqlPwd" $dbName 2>&1 | Out-Null
        } else {
            throw "[reset] mysql client not on PATH and docker unavailable — cannot truncate $dbName"
        }
    }

    # 全局库的路由表(fail-closed,理由见 Clear-GlobalRouteTables 上方注释)。
    Clear-GlobalRouteTables -MysqlPwd $mysqlPwd -HasDocker $hasDocker

    # Kafka offset reset — best-effort only. Player saves do not go through Kafka;
    # the groups left are the data_service audit consumers and match results, and
    # skipping their backlog keeps the previous case's audit rows out of this one.
    # Resetting also requires the consumer group to be idle, which it isn't while
    # data_service runs, so we treat failure as non-fatal.
    if ($hasDocker) {
        try {
            & docker exec kafka /opt/kafka/bin/kafka-consumer-groups.sh `
                --bootstrap-server kafka:29092 --all-groups --all-topics `
                --reset-offsets --to-latest --execute 2>&1 | Out-Null
        } catch {
            Write-Host "[reset] kafka offset reset skipped (non-fatal): $($_.Exception.Message)" -ForegroundColor DarkYellow
        }
    }
}

# This repo's scene.exe processes only: matching by process name alone would also kill (or count as ready)
# a scene.exe started from another checkout on this machine.
function Get-RepoSceneProcess {
    $sceneExe = Join-Path $RepoRoot "bin\scene.exe"
    return @(Get-Process scene -ErrorAction SilentlyContinue |
        Where-Object { [string]::Equals([string]$_.Path, $sceneExe, [StringComparison]::OrdinalIgnoreCase) })
}

function Stop-SceneProcess {
    # Kill this repo's scene.exe processes (case A/B/C want the abrupt-death path).
    # cpp_nodes.ps1 also has Stop, but it does graceful cleanup of the pid
    # file — we want kill -9 semantics, not graceful, so we Stop-Process -Force.
    $procs = @(Get-RepoSceneProcess)
    if ($procs.Count -eq 0) {
        Write-Host "[kill] no scene process running" -ForegroundColor DarkYellow
        return
    }
    foreach ($p in $procs) {
        Write-Host "[kill] scene.exe PID=$($p.Id)" -ForegroundColor Magenta
        Stop-Process -Id $p.Id -Force
    }
    # The pid file stays as it is: cpp_nodes.ps1 checks each recorded PID against bin\scene.exe, so status shows the
    # killed scene as GONE and the next start launches it again. Deleting the file would also drop the gate and battle
    # records and leave those processes running out of reach of cpp_nodes.ps1 -Command stop.
}

function Start-Scene {
    param([int]$SaveIntervalSec = 0)
    if ($SaveIntervalSec -gt 0) {
        $env:SCENE_PLAYER_SAVE_INTERVAL_SECONDS = "$SaveIntervalSec"
        Write-Host "[scene] starting with SCENE_PLAYER_SAVE_INTERVAL_SECONDS=$SaveIntervalSec" -ForegroundColor DarkCyan
    } else {
        # Clear so the next start uses the default 60s.
        Remove-Item env:SCENE_PLAYER_SAVE_INTERVAL_SECONDS -ErrorAction SilentlyContinue
        Write-Host "[scene] starting with default save interval (60s)" -ForegroundColor DarkCyan
    }
    $cppNodes = Join-Path $RepoRoot "tools\scripts\cpp_nodes.ps1"

    # cpp_nodes.ps1 launches scene.exe detached and blocks until it reads
    # "STARTED SUCCESSFULLY" from the scene log (or times out). That banner is
    # the real readiness signal — scene's TCP/gRPC ports are assigned
    # dynamically via the etcd allocator (e.g. 20000/50000), so there is NO
    # fixed port to probe. (Port 9150 is the Go scene_manager's metrics port,
    # NOT scene — probing it gave an instant false-positive that let the robot
    # leg race a not-yet-existent scene.)
    #
    # The first scene.exe launch of a session can fail with "Access is denied"
    # (Defender real-time scan / a briefly-held stdout log handle); cpp_nodes.ps1
    # swallows that Start-Process error, so we verify a scene process actually
    # came up and retry the launch a few times if it didn't.
    $maxAttempts = 4
    for ($attempt = 1; $attempt -le $maxAttempts; $attempt++) {
        # IMPORTANT: launch cpp_nodes fire-and-forget — do NOT block on it.
        # cpp_nodes.ps1 starts scene.exe via Start-Process with redirected std
        # handles (CreateProcess bInheritHandles=TRUE), so the detached scene
        # inherits and holds open every inheritable handle of the launcher,
        # including its redirected stdout. Any wait that depends on that handle
        # reaching EOF (a `| Out-Host` pipe, or `Start-Process -Wait` on a
        # file-redirected child) therefore blocks for scene's entire lifetime
        # and deadlocks the driver. Instead we fire cpp_nodes and poll for the
        # scene process + its "STARTED SUCCESSFULLY" readiness banner ourselves.
        $startLog = Join-Path $OutDir "scene-start-attempt$attempt.log"
        Start-Process -FilePath "pwsh" `
            -ArgumentList @('-NoProfile','-File', $cppNodes, '-Command','start','-Nodes','scene','-SceneCount','1') `
            -WorkingDirectory $RepoRoot `
            -RedirectStandardOutput $startLog `
            -RedirectStandardError  "$startLog.err" `
            -WindowStyle Hidden | Out-Null

        # Wait for scene to come up. cpp_nodes writes "STARTED SUCCESSFULLY" to
        # the scene node log once it's fully registered; that banner (plus a
        # live scene process) is the real readiness signal.
        $deadline = (Get-Date).AddSeconds(45)
        while ((Get-Date) -lt $deadline) {
            if (@(Get-RepoSceneProcess).Count -gt 0) {
                $sceneLog = Get-ChildItem (Join-Path $RepoRoot "run\logs\cpp_nodes\scene.*.log") `
                    -ErrorAction SilentlyContinue | Sort-Object LastWriteTime | Select-Object -Last 1
                if ($sceneLog -and (Select-String -Path $sceneLog.FullName -Pattern "STARTED SUCCESSFULLY" -Quiet -ErrorAction SilentlyContinue)) {
                    # Give scene_manager a moment to observe the new scene's etcd
                    # registration before the robot leg tries to enter the scene.
                    Start-Sleep -Seconds 3
                    return
                }
            }
            Start-Sleep -Milliseconds 500
        }
        Write-Host "[scene] launch attempt $attempt did not become ready in 45s; retrying..." -ForegroundColor Yellow
        Stop-SceneProcess
        Start-Sleep -Seconds 2
    }
    throw "scene failed to start after $maxAttempts attempts"
}

function Invoke-RobotLeg {
    param(
        [string]$Account,
        [int64]$AddAmount,
        [string]$OutputPath
    )

    if (-not (Test-Path $RobotExe)) {
        Write-Host "[robot] building robot.exe..." -ForegroundColor DarkGray
        Push-Location $RobotDir
        try { go build -o robot.exe . | Out-Host } finally { Pop-Location }
    }

    # Override the snapshot config via env so we can re-use one yaml for
    # both legs of every case. The robot reads `currency_crash:` from the
    # yaml; we patch the values per leg via a dedicated env-aware override
    # by writing a small per-leg yaml on disk.
    $legCfgPath = "$OutputPath.cfg.yaml"
    $cfgTxt = Get-Content $RobotCfg -Raw
    $cfgTxt = $cfgTxt -replace 'account: "robot_\d+"', ('account: "{0}"' -f $Account)
    $cfgTxt = $cfgTxt -replace 'add_amount: \d+',      ('add_amount: {0}' -f $AddAmount)
    # Force-LF the output path so embedded backslashes don't break yaml.
    $escapedPath = $OutputPath.Replace('\','/')
    $cfgTxt = $cfgTxt -replace 'output_path:.*',       ('output_path: "{0}"' -f $escapedPath)
    Set-Content -Path $legCfgPath -Value $cfgTxt -Encoding utf8

    Push-Location $RobotDir
    try {
        & $RobotExe -c $legCfgPath | Out-Host
        if ($LASTEXITCODE -ne 0) {
            throw "robot leg exited with code $LASTEXITCODE (account=$Account add=$AddAmount)"
        }
    } finally { Pop-Location }

    if (-not (Test-Path $OutputPath)) {
        throw "robot leg did not write snapshot at $OutputPath"
    }
    return Get-Content $OutputPath -Raw | ConvertFrom-Json
}

function Invoke-CrashCase {
    param(
        [string]$Name,
        [string]$Account,
        [int]$WaitSeconds,
        [int]$SaveIntervalSec,
        [bool]$Kill,
        [string]$Expected   # "lost" or "preserved"
    )

    Write-Host "`n========== CASE $Name ($Account, wait=$WaitSeconds`s, kill=$Kill, expect $Expected) ==========" `
        -ForegroundColor Cyan

    if ($ResetData) { Invoke-DataReset -Zone $Zone }

    # Make sure scene is fresh with the right save-interval setting.
    Stop-SceneProcess
    Start-Sleep -Milliseconds 500
    Start-Scene -SaveIntervalSec $SaveIntervalSec

    $legPre  = Join-Path $OutDir ("case-$Name`_leg_pre.json")
    $legPost = Join-Path $OutDir ("case-$Name`_leg_post.json")

    # Leg 1: add 10000 gold, exit (without LeaveGame for A/B/C).
    $snap1 = Invoke-RobotLeg -Account $Account -AddAmount 10000 -OutputPath $legPre

    # Wait for the configured window to open the kill opportunity.
    if ($WaitSeconds -gt 0) {
        Write-Host "[wait] sleeping $WaitSeconds`s before kill..." -ForegroundColor DarkGray
        Start-Sleep -Seconds $WaitSeconds
    }

    if ($Kill) {
        Stop-SceneProcess
        Start-Sleep -Seconds 1
        Start-Scene -SaveIntervalSec $SaveIntervalSec
    }

    # Leg 2: read-only re-snapshot.
    $snap2 = Invoke-RobotLeg -Account $Account -AddAmount 0 -OutputPath $legPost

    $lost     = [int64]$snap1.post_balance - [int64]$snap2.pre_balance
    $passed   = $false
    if ($Expected -eq "lost") {
        # We expect the +10000 to NOT survive, so leg2_pre should equal leg1_pre
        # (i.e. nothing got persisted). Allow any positive lost up to the full
        # delta — partial save is still a "lost" outcome.
        $passed = $lost -gt 0
    } else {
        # "preserved": leg2_pre should equal leg1_post (= leg1_pre + 10000).
        $passed = ($lost -eq 0) -and ([int64]$snap2.pre_balance -eq [int64]$snap1.post_balance)
    }

    return [pscustomobject]@{
        Case        = $Name
        Account     = $Account
        Leg1Pre     = [int64]$snap1.pre_balance
        Leg1Post    = [int64]$snap1.post_balance
        WaitSeconds = $WaitSeconds
        Kill        = $Kill
        Leg2Pre     = [int64]$snap2.pre_balance
        Lost        = $lost
        Expected    = $Expected
        Passed      = $passed
        PlayerID    = [uint64]$snap1.player_id
    }
}

# ── Cases ────────────────────────────────────────────────────────────────

# A: kill 5s after add → expect loss. Pins the period to 300s: the default 60s spreads players over
#    60 one-second slots, so about one run in twelve would save inside the 5s window and turn this red.
# B: wait 350s, well past the default 60s period → expect preserved (a save tick fired).
# C: same as B but with SCENE_PLAYER_SAVE_INTERVAL_SECONDS=10 + wait 15s.
# D: no kill, normal scenario in-process — separate path; reuse case A
#    accounts but Kill=$false so leg2 reads back the freshly-added gold.
$caseList = $Cases.Split(",") | ForEach-Object { $_.Trim().ToUpper() }
$results  = @()

foreach ($c in $caseList) {
    switch ($c) {
        "A" {
            $results += Invoke-CrashCase -Name "A" -Account "robot_0001" `
                -WaitSeconds 5 -SaveIntervalSec 300 -Kill $true -Expected "lost"
        }
        "B" {
            $results += Invoke-CrashCase -Name "B" -Account "robot_0002" `
                -WaitSeconds 350 -SaveIntervalSec 0 -Kill $true -Expected "preserved"
        }
        "C" {
            $results += Invoke-CrashCase -Name "C" -Account "robot_0003" `
                -WaitSeconds 15 -SaveIntervalSec 10 -Kill $true -Expected "preserved"
        }
        "D" {
            $results += Invoke-CrashCase -Name "D" -Account "robot_0004" `
                -WaitSeconds 1 -SaveIntervalSec 0 -Kill $false -Expected "preserved"
        }
        default {
            Write-Host "Unknown case: $c (expected A/B/C/D)" -ForegroundColor Red
        }
    }
}

# ── Summary ──────────────────────────────────────────────────────────────

Write-Host "`n========== SUMMARY ==========" -ForegroundColor Green
$results | Format-Table -AutoSize Case, Account, Leg1Pre, Leg1Post, WaitSeconds, Kill, Leg2Pre, Lost, Expected, Passed

$summaryPath = Join-Path $OutDir "summary.json"
$results | ConvertTo-Json -Depth 4 | Set-Content -Path $summaryPath -Encoding utf8
Write-Host "`nSummary JSON: $summaryPath" -ForegroundColor Cyan

# Markdown table fragment ready to paste into the verification doc.
$md = New-Object System.Text.StringBuilder
[void]$md.AppendLine("| Case | Account | Leg1 Pre | Leg1 Post | Wait (s) | Kill | Leg2 Pre | Lost | Expected | Pass |")
[void]$md.AppendLine("|------|---------|----------|-----------|----------|------|----------|------|----------|------|")
foreach ($r in $results) {
    $passMark = if ($r.Passed) { "✅" } else { "❌" }
    [void]$md.AppendLine("| $($r.Case) | $($r.Account) | $($r.Leg1Pre) | $($r.Leg1Post) | $($r.WaitSeconds) | $($r.Kill) | $($r.Leg2Pre) | $($r.Lost) | $($r.Expected) | $passMark |")
}
$mdPath = Join-Path $OutDir "summary.md"
Set-Content -Path $mdPath -Value $md.ToString() -Encoding utf8
Write-Host "Summary MD : $mdPath (paste into docs/notes/currency-crash-window-verification.md)" -ForegroundColor Cyan

# Exit non-zero on any failure so CI / babysitting scripts notice.
$failCount = ($results | Where-Object { -not $_.Passed }).Count
if ($failCount -gt 0) {
    Write-Host "`n$failCount case(s) failed." -ForegroundColor Red
    exit 1
}
Write-Host "`nAll cases passed." -ForegroundColor Green
