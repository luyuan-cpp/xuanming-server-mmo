<#
.SYNOPSIS
  One-click Round 19 login-stress orchestrator (1 zone x 45k), verifying the two
  R2 gate-token-expiry fixes (gateTokenTTL 5min->10min + robot retry accounting).

.DESCRIPTION
  Drives the full AGENTS.md §6.2 clean-stress protocol in phases:

    plan       (default) print exactly what each phase WILL do, touch nothing.
    baseline   verify prev-summary.txt (R18) exists as the comparison baseline.
    wipe       redis FLUSHALL(单实例 + 玩家域开发集群的每个主节点)+ mysql truncate(本地域的存档库 player_store_<id>_db)
               + etcd 删除发号器记录(/id_issuer/、/id_registry/)之外的全部键
               + kafka offset reset + prune old robot/cpp logs.   [DESTRUCTIVE]
    build      go-svc-build (Go only — NEVER compiles C++, uses existing gate.exe).
    start      dev-start-exe (Go services + cpp gate/scene from prebuilt exe).
    run        launch the 45k robot + background stress_snap (prom snapshots).
    summarize  run stress_summarize.ps1 and print the R18-vs-R19 comparison table.
    all        baseline -> wipe -> build -> start -> run -> (wait) -> summarize.

  SAFETY:
    * Default phase is 'plan' — nothing happens without -Execute.
    * The destructive 'wipe' additionally requires -WipeData (double gate). It
      DESTROYS whatever stack is currently up (incl. the currency-crash task).
    * This script NEVER triggers C++ compilation (repo memory cpp-build-policy).
      gate.exe/scene.exe must already be built.

.EXAMPLE
  # 1) Dry-run the whole plan (safe, prints steps only):
  pwsh tools/scripts/stress_round19.ps1 -Phase all

  # 2) Actually run end-to-end (will wipe data!):
  pwsh tools/scripts/stress_round19.ps1 -Phase all -Execute -WipeData

  # 3) Run phases one at a time:
  pwsh tools/scripts/stress_round19.ps1 -Phase wipe  -Execute -WipeData
  pwsh tools/scripts/stress_round19.ps1 -Phase build -Execute
  pwsh tools/scripts/stress_round19.ps1 -Phase start -Execute
  pwsh tools/scripts/stress_round19.ps1 -Phase run   -Execute
  # ...wait ~18 min...
  pwsh tools/scripts/stress_round19.ps1 -Phase summarize -Execute -RunDir robot/logs/stress-round19-<ts>
#>
[CmdletBinding()]
param(
    [ValidateSet('plan','baseline','wipe','build','start','run','summarize','all')]
    [string]$Phase = 'plan',

    # Master safety switch — without it every phase is a dry-run print.
    [switch]$Execute,

    # Second gate required specifically for the destructive 'wipe' phase.
    [switch]$WipeData,

    [int]$Zone = 1,
    [string]$RobotConfig = 'robot/etc/robot.stress-3zone-z1.yaml',  # 45k, profile=stress (R18 config)
    [string]$PrevSummary = 'docs/stress/prev-summary.txt',          # R18 baseline
    [string]$Stages = '2,5,10,15,18',
    [int]$SteadyMinutes = 18,   # how long 'all' waits before summarize
    [string]$RunDir = '',       # reused by 'summarize'; auto-created by 'run'/'all'

    # mysql tables to truncate in every player store of this region (same set as currency_crash_window.ps1).
    # 玩家存档只在 player_store;player_database 只是内存形状,不建表(player_database_1 已于 2026-11-05 删除),写进来 TRUNCATE 会在第一条就中断。
    # player_audit_outbox 是审计发件箱(docs/design/player-audit-outbox.md §3):不清的话上一轮没投完的流水与快照会在这一轮投出去,
    # 落进一份已经清空的账本。排在最后:基线早于它的旧库缺这张表,mysql 客户端在第一条出错的语句处停下,排在前面会拦住其余几张表。
    [string[]]$MySqlTables = @(
        'player_store','player_centre_database',
        'user_accounts','account_share_database',
        'player_audit_outbox'
    ),

    # data_service 全局库(go/data_service/etc/data_service.yaml 的 SnapshotMySQL.DBName):
    # 映射持久化的路由表与账号目录在这里(见 Clear-GlobalRouteTables):只清 player_store 不清账号目录,
    # 下一轮登录会读到旧角色,认领时写权行已经没了(LOAD_AND_CLAIM_NO_OWNER)。
    [string]$GlobalDbName = 'mmorpg_global'
)

$ErrorActionPreference = 'Stop'
$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot  = (Resolve-Path (Join-Path $ScriptDir '..\..')).Path
$DevTools  = Join-Path $ScriptDir 'dev_tools.ps1'
$SnapPs1   = Join-Path $ScriptDir 'stress_snap.ps1'
$SummPs1   = Join-Path $ScriptDir 'stress_summarize.ps1'
# 目录的片数和库名(Get-YamlScalar、Get-DirectoryDbNames),见 Get-GlobalResetDatabases。
. (Join-Path $ScriptDir 'lib/release_common.ps1')

function Hdr($t)  { Write-Host "`n=== $t ===" -ForegroundColor Cyan }
function Plan($t) { Write-Host "  [plan] $t" -ForegroundColor DarkGray }
function Do1($t)  { Write-Host "  [exec] $t" -ForegroundColor Green }
function Warn($t) { Write-Host "  [warn] $t" -ForegroundColor Yellow }

# Resolve the mysql root password the same way the rest of the repo does.
$MysqlPwd = if ($env:MYSQL_PASSWORD) { $env:MYSQL_PASSWORD } else { 'Mmorpg#2026db' }
# 玩家存档在本地域的存档库(docs/design/player-data-tidb-scaling-plan.md §7.2 A17c,zone 库已退役),地域码和 K 取 go/login 的 Placement。
$PlayerStoreDbNames = @(Get-LoginPlayerStoreDbNames -LoginConfigPath (Join-Path $RepoRoot 'go/login/etc/login.yaml'))

# ────────────────────────────────────────────────────────────────────────────
function Invoke-Baseline {
    Hdr 'Phase: baseline (verify R18 comparison baseline exists)'
    $p = Join-Path $RepoRoot $PrevSummary
    if (Test-Path $p) {
        Do1 "prev-summary present: $PrevSummary ($((Get-Item $p).Length) bytes)"
    } else {
        Warn "MISSING baseline: $PrevSummary"
        Warn "CLAUDE.md §6.2: prev-summary.txt must exist before the next round."
        Warn "Store the R18 stress_summarize output there first, or you must NOT proceed."
        if ($Execute) { throw "baseline missing — refusing to continue (CLAUDE §6.2)" }
    }
}

# ────────────────────────────────────────────────────────────────────────────
# 全局库里的路由表与账号目录(docs/design/player-route-mapping-durability-proposal.md §15):数据表 TRUNCATE,
# 单行表 route_meta 原地复位 writable。与 currency_crash_window.ps1 的同名函数同一口径,改一处两处同改。
#
# route_meta 不 TRUNCATE:清库可能发生在服务运行中,meta 行没了之后建角会一直 fail-closed(route_meta 缺行),直到下次 -migrate。
# 原地复位不换 generation。
#
# 比 Invoke-Wipe 里 zone 表的清理更严格 —— SQL 失败就 throw,不 2>&1 | Out-Null 吞掉:路由表还留着上一轮的行时,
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
        throw 'mysql client not on PATH and docker unavailable'
    }
    $code = $LASTEXITCODE
    if ($code -ne 0) {
        $errText = ($raw | ForEach-Object { "$_" }) -join ' | '
        throw "global DB ${What} failed (mysql exit ${code}): $errText"
    }
    return @($raw | Where-Object { $_ -isnot [System.Management.Automation.ErrorRecord] } |
        ForEach-Object { "$_".Trim() } | Where-Object { $_ })
}

function Clear-GlobalRouteTables {
    param([bool]$HasDocker)
    # 库名要拼进 SQL:只认普通标识符,防的是参数里带引号 / 分号。
    if ($GlobalDbName -notmatch '^[A-Za-z0-9_]+$') { throw "GlobalDbName '$GlobalDbName' is not a plain identifier" }
    $names = (@($RouteDataTables) + @('route_meta') | ForEach-Object { "'$_'" }) -join ','
    $databases = Get-GlobalResetDatabases
    foreach ($database in @($databases.Directory) + @($databases.Ledger)) {
        $existing = @(Invoke-GlobalDbSql -HasDocker $HasDocker -What 'route table lookup' -Sql (
            "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = '$database' AND TABLE_NAME IN ($names);"))
        $stmts = @()
        foreach ($t in $RouteDataTables) {
            if ($existing -contains $t) { $stmts += "TRUNCATE TABLE $t;" }
        }
        if ($existing -contains 'route_meta') { $stmts += $RouteMetaResetSql }
        if ($stmts.Count -eq 0) {
            Warn "no route tables in $database (migration never ran) - nothing to wipe"
            continue
        }
        $sql = (@("USE $database;") + $stmts) -join "`n"
        Invoke-GlobalDbSql -HasDocker $HasDocker -What 'route table wipe' -Sql $sql | Out-Null
        Do1 "global DB ${database}: $($stmts -join ' ')"
    }
}

# 发号器在 etcd 里的两组键:本地两份预留记录(go/data_service/internal/svc/servicecontext.go 的 idIssuerPrimaryKey、
# idIssuerSecondaryKey)和登记处(go/data_service/internal/idissuer 的 registryRoot)。dev 档三份都在这一套 etcd 上。
# 清 etcd 时保留,理由见 Invoke-Wipe 与 docs/ops/id-issuer-runbook.md §1。
$IssuerEtcdPrefixes = @('/id_issuer/', '/id_registry/')

# Remove-EtcdKeysExceptIssuer 删掉发号器之外的全部键。按键的字节序分四段删,跳开两组发号器的键:
# [空格, /)、[/, /id_issuer/)、[/id_issuer0, /id_registry/)、[/id_registry0, 末尾)。'0' 是 '/' 的下一个字节,
# 前缀 p/ 的区间终点就是 p0。空格之前只剩控制字符,没有键用。不传空字符串:旧版 PowerShell 会把它从参数里丢掉。
# 删完再列一遍,还有发号器之外的键就告警;列不出来(容器不在、etcd 不通)也告警,不把没核对当成删干净。
function Remove-EtcdKeysExceptIssuer {
    & docker exec etcd etcdctl del ' ' / 2>&1 | Out-Null
    & docker exec etcd etcdctl del / /id_issuer/ 2>&1 | Out-Null
    & docker exec etcd etcdctl del /id_issuer0 /id_registry/ 2>&1 | Out-Null
    & docker exec etcd etcdctl del --from-key /id_registry0 2>&1 | Out-Null
    $keys = @(& docker exec etcd etcdctl get --from-key ' ' --keys-only)
    if ($LASTEXITCODE -ne 0) {
        Warn "etcd key listing failed (exit $LASTEXITCODE); the etcd wipe was not verified"
        return
    }
    $left = @($keys | ForEach-Object { "$_" } | Where-Object {
        $key = $_
        $key -ne '' -and @($IssuerEtcdPrefixes | Where-Object { $key.StartsWith($_) }).Count -eq 0
    })
    if ($left.Count -gt 0) { Warn "etcd keys outside the id issuer survived the wipe: $($left -join ', ')" }
}

# ────────────────────────────────────────────────────────────────────────────
function Invoke-Wipe {
    Hdr 'Phase: wipe  [DESTRUCTIVE]  redis + mysql + etcd + kafka + logs'
    $hasDocker = [bool](Get-Command docker -ErrorAction SilentlyContinue)

    if (-not $Execute -or -not $WipeData) {
        Plan 'redis : FLUSHALL the local redis and every primary of redis-player-cluster-* when running (lib/redis_local_flush.ps1)'
        Plan "mysql : TRUNCATE $($MySqlTables -join ', ') in every player store: $($PlayerStoreDbNames -join ', ')"
        Plan "mysql : TRUNCATE $($RouteDataTables -join ', ') in every directory shard of $GlobalDbName (only tables that exist; fail-closed)"
        Plan "mysql : route_meta(id=1) writable reset in place in every directory shard and the ledger of ${GlobalDbName}: $RouteMetaResetSql"
        Plan "etcd  : delete every key except the id issuer records under $($IssuerEtcdPrefixes -join ' and ') (docs/ops/id-issuer-runbook.md §1)"
        Plan 'kafka : reset all consumer groups --to-latest (best-effort)'
        Plan 'logs  : prune robot/logs/stress-* (keep newest 1), bin/log/*, run/logs/*'
        if ($Execute -and -not $WipeData) {
            Warn 'wipe is gated behind BOTH -Execute AND -WipeData. Add -WipeData to actually wipe.'
        }
        return
    }

    Warn 'About to DESTROY all runtime data (redis/mysql/etcd/kafka) — this also'
    Warn 'tears down the stack currently up for the currency-crash task.'

    # redis
    Do1 'redis FLUSHALL'
    . (Join-Path $PSScriptRoot 'lib/redis_local_flush.ps1')
    Invoke-LocalRedisFlushAll -WriteLine { param($line) Do1 $line }

    # mysql
    $sqlBody = ($MySqlTables | ForEach-Object { "TRUNCATE TABLE $_;" }) -join "`n"
    $sql = "SET FOREIGN_KEY_CHECKS=0;`n$sqlBody`nSET FOREIGN_KEY_CHECKS=1;"
    foreach ($dbName in $PlayerStoreDbNames) {
        Do1 "mysql TRUNCATE in $dbName"
        if (Get-Command mysql -ErrorAction SilentlyContinue) {
            $sql | & mysql -uroot "-p$MysqlPwd" $dbName 2>&1 | Out-Null
        } elseif ($hasDocker) {
            $sql | & docker exec -i mysql mysql -uroot "-p$MysqlPwd" $dbName 2>&1 | Out-Null
        } else { throw 'mysql client not on PATH and docker unavailable' }
    }

    # 全局库的路由表(fail-closed,理由见 Clear-GlobalRouteTables 上方注释)
    Do1 "mysql route tables in $GlobalDbName"
    Clear-GlobalRouteTables -HasDocker $hasDocker

    # etcd:节点号分配、服务发现、锁、合服副本都删,发号器的预留记录留着。它们是「发过的号」的水位:dev 档记录没了会自动补,
    # 新块从当前时间下限起步;而计数器可能超前于时钟(每次重启作废手里的一块,约 256 秒,短时间内反复重启会累积),
    # 本脚本又不清邮件、帮会、交易、流水、名字等库,只清记录就可能把这些库里还留着的号再发一次。
    Do1 "etcd delete every key except $($IssuerEtcdPrefixes -join ', ')"
    if ($hasDocker) {
        try { Remove-EtcdKeysExceptIssuer }
        catch { Warn "etcd wipe skipped (non-fatal): $($_.Exception.Message)" }
    } else { Warn 'docker unavailable — skipped etcd wipe' }

    # kafka offsets — best-effort (group must be idle; non-fatal otherwise)
    Do1 'kafka reset all consumer-group offsets --to-latest'
    if ($hasDocker) {
        try {
            & docker exec kafka /opt/kafka/bin/kafka-consumer-groups.sh `
                --bootstrap-server kafka:29092 --all-groups --all-topics `
                --reset-offsets --to-latest --execute 2>&1 | Out-Null
        } catch { Warn "kafka offset reset skipped (non-fatal): $($_.Exception.Message)" }
    }

    # logs — keep newest stress dir for diffing, prune the rest
    Do1 'prune old logs'
    $stressGlob = Join-Path $RepoRoot 'robot\logs\stress-*'
    Get-ChildItem $stressGlob -Directory -ErrorAction SilentlyContinue |
        Sort-Object LastWriteTime -Descending | Select-Object -Skip 1 |
        ForEach-Object { Remove-Item $_.FullName -Recurse -Force -ErrorAction SilentlyContinue }
    foreach ($d in @('bin\log','run\logs')) {
        $p = Join-Path $RepoRoot $d
        if (Test-Path $p) { Get-ChildItem $p -File -Recurse -ErrorAction SilentlyContinue | Remove-Item -Force -ErrorAction SilentlyContinue }
    }
}

# ────────────────────────────────────────────────────────────────────────────
function Invoke-Build {
    Hdr 'Phase: build (Go services ONLY — never compiles C++)'
    if (-not $Execute) {
        Plan "pwsh $DevTools -Command go-svc-build"
        Plan 'NOTE: gate.exe/scene.exe must already be built (C++ build is manual).'
        return
    }
    Do1 'go-svc-build (login/db/scene_manager/data_service/player_locator)'
    & pwsh -NoProfile -File $DevTools -Command go-svc-build
    if ($LASTEXITCODE -ne 0) { throw 'go-svc-build failed' }
}

# ────────────────────────────────────────────────────────────────────────────
function Invoke-Start {
    Hdr 'Phase: start (dev-start-exe: Go services + cpp gate/scene from prebuilt exe)'
    if (-not $Execute) {
        Plan "pwsh $DevTools -Command dev-start-exe"
        Plan 'Also ensure Java sa-token(18080)+gateway-node(8081) are up (started separately).'
        return
    }
    Do1 'dev-start-exe'
    & pwsh -NoProfile -File $DevTools -Command dev-start-exe
}

# ────────────────────────────────────────────────────────────────────────────
function New-RunDir {
    $ts = Get-Date -Format 'yyyyMMdd-HHmmss'
    $rd = "robot/logs/stress-round19-$ts"
    New-Item -ItemType Directory -Path (Join-Path $RepoRoot $rd) -Force | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $RepoRoot "$rd/prom-snapshots") -Force | Out-Null
    return $rd
}

function Invoke-Run {
    Hdr 'Phase: run (launch 45k robot + background stress_snap)'
    $robotDir = Join-Path $RepoRoot 'robot'
    $robotExe = Join-Path $robotDir 'robot.exe'
    $cfgFull  = Join-Path $RepoRoot $RobotConfig

    if (-not $Execute) {
        Plan "build robot.exe if missing: (cd robot; go build -o robot.exe .)"
        Plan "robot.exe -c $RobotConfig   (45k, profile=stress, fire-and-forget)"
        Plan "stress_snap.ps1 -RunDir robot/logs/stress-round19-<ts> -StartTime <now> -Stages $Stages  (detached process)"
        return
    }
    if (-not (Test-Path $cfgFull)) { throw "robot config not found: $RobotConfig" }

    if (-not (Test-Path $robotExe)) {
        Do1 'building robot.exe'
        Push-Location $robotDir
        try { & go build -o robot.exe . ; if ($LASTEXITCODE -ne 0) { throw 'robot build failed' } }
        finally { Pop-Location }
    }

    $rd = if ($RunDir) { $RunDir } else { New-RunDir }
    $rdFull = Join-Path $RepoRoot $rd
    $script:RunDir = $rd
    $startTime = Get-Date -Format 'yyyy-MM-dd HH:mm:ss'

    # Robot: fire-and-forget detached (avoid handle-inheritance pipe deadlocks).
    Do1 "launch robot ($RobotConfig) -> $rd"
    Start-Process -FilePath $robotExe `
        -ArgumentList @('-c', $cfgFull) `
        -WorkingDirectory $robotDir `
        -RedirectStandardOutput (Join-Path $rdFull 'robot.stdout') `
        -RedirectStandardError  (Join-Path $rdFull 'robot.stderr') `
        -WindowStyle Hidden | Out-Null

    # Snapshots: detached process so it survives this orchestrator exiting.
    # (Start-Job dies with the parent pwsh process, which would silently drop
    #  every prom snapshot — must be a real detached Start-Process instead.
    #  Use -Command (not -File): the -File form exited immediately under
    #  -WindowStyle Hidden, dropping every snapshot.)
    Do1 "start detached stress_snap (stages=$Stages, start=$startTime)"
    $snapCmd  = "& '$SnapPs1' -RunDir '$rd' -StartTime '$startTime' -Stages '$Stages'"
    $snapProc = Start-Process -FilePath 'pwsh' `
        -ArgumentList @('-NoProfile', '-Command', $snapCmd) `
        -WorkingDirectory $RepoRoot `
        -WindowStyle Hidden -PassThru
    Write-Host "  snap PID = $($snapProc.Id)" -ForegroundColor DarkGray

    Write-Host "  RunDir   = $rd"          -ForegroundColor Green
    Write-Host "  StartTime= $startTime"   -ForegroundColor Green
    Write-Host "  tail: Get-Content $rd/robot.stderr -Wait" -ForegroundColor DarkGray
}

# ────────────────────────────────────────────────────────────────────────────
function Invoke-Summarize {
    Hdr 'Phase: summarize (R18 vs R19 comparison table)'
    if (-not $RunDir) { throw 'summarize requires -RunDir (the round19 run dir)' }
    if (-not $Execute) {
        Plan "pwsh $SummPs1 -RunDir $RunDir"
        Plan "Then 2D-compare against $PrevSummary (R18). PASS = token expired -> ~0,"
        Plan 'login_fail/gave-up down sharply, pipeline enter_fail=0/player store unknown=0/audit Kafka lag=0.'
        return
    }
    Do1 "stress_summarize -RunDir $RunDir"
    & pwsh -NoProfile -File $SummPs1 -RunDir $RunDir
    Write-Host "`nCompare the table above against baseline: $PrevSummary" -ForegroundColor Yellow
    Write-Host 'PASS criteria: token expired -> ~0; login_fail & gave-up down sharply;' -ForegroundColor Yellow
    Write-Host '              pipeline stays enter_fail=0 / player store unknown=0 / audit Kafka lag=0.' -ForegroundColor Yellow
    Write-Host 'Do NOT claim "fixed" without this comparison table (CLAUDE §6).'          -ForegroundColor Yellow
}

# ────────────────────────────────────────────────────────────────────────────
Write-Host "Round 19 orchestrator — phase=$Phase  Execute=$Execute  WipeData=$WipeData" -ForegroundColor Magenta
if (-not $Execute) { Write-Host '(dry-run: nothing will be changed; add -Execute to act)' -ForegroundColor DarkYellow }

switch ($Phase) {
    'plan'      { Invoke-Baseline; Invoke-Wipe; Invoke-Build; Invoke-Start; Invoke-Run; if (-not $RunDir) { $script:RunDir = 'robot/logs/stress-round19-<ts>' }; Invoke-Summarize }
    'baseline'  { Invoke-Baseline }
    'wipe'      { Invoke-Wipe }
    'build'     { Invoke-Build }
    'start'     { Invoke-Start }
    'run'       { Invoke-Run }
    'summarize' { Invoke-Summarize }
    'all' {
        Invoke-Baseline
        Invoke-Wipe
        Invoke-Build
        Invoke-Start
        if ($Execute) { Write-Host "`n[all] waiting 20s for services to settle..." -ForegroundColor DarkGray; Start-Sleep -Seconds 20 }
        Invoke-Run
        if ($Execute) {
            Write-Host "`n[all] robot running; waiting $SteadyMinutes min for steady-state before summarize..." -ForegroundColor Cyan
            Start-Sleep -Seconds ($SteadyMinutes * 60)
            Invoke-Summarize
        } else {
            if (-not $RunDir) { $script:RunDir = 'robot/logs/stress-round19-<ts>' }
            Invoke-Summarize
        }
    }
}

Write-Host "`nDone (phase=$Phase)." -ForegroundColor Magenta
