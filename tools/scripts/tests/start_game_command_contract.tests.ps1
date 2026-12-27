#requires -Version 7
<#
.SYNOPSIS
    一键启动的 Kafka 命令契约复用回归,覆盖好友和帮会异步推送生产者。
.DESCRIPTION
    仅从 AST 加载契约函数,进程全用桩,PID 记录只写临时目录。不启动服务或访问真实运行环境。
.EXAMPLE
    pwsh -File tools/scripts/tests/start_game_command_contract.tests.ps1
#>
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"
$parseErrors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path $PSScriptRoot '../start_game.ps1'), [ref]$null, [ref]$parseErrors)
if ($parseErrors.Count) { throw ($parseErrors | Out-String) }
$functionNames = @(
    'Test-UsesKafkaCommandContract','Assert-RunningCommandContract','Save-LocalCommandContract',
    'ConvertFrom-KafkaTopicsDescribe','ConvertFrom-KafkaTopicConfigsDescribe',
    'Assert-LocalKafkaTopicSnapshot','Get-LocalKafkaTopicMetadataMap','Get-LocalKafkaTopicConfigMap',
    'Get-LocalComposeRequiredImages','Ensure-LocalComposeImages','Get-LocalInfraRecreateArguments','Get-RunningGameProcessLabels','Initialize-LocalKafkaTopics',
    'Select-LocalRpcPort','Repair-PidRecords','Read-SharedLog','Get-ConfigTableCheckFailures'
)
foreach ($definition in $ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -in $functionNames }, $false)) {
    . ([scriptblock]::Create($definition.Extent.Text))
}
$testRoot = Join-Path ([IO.Path]::GetTempPath()) ('mmorpg-command-contract-tests-' + [guid]::NewGuid().ToString('N'))
$serverRoot = $testRoot
$recordPath = Join-Path $serverRoot 'run/pids/kafka_command_contract.json'
$kafkaContract = @{ Generation = 2; Partitions = 256 }
$script:ProcessStart = [datetime]::SpecifyKind([datetime]'2026-09-22T12:00:00', [DateTimeKind]::Utc)
$script:ProcessQueries = 0
function Get-Process {
    [CmdletBinding()] param([int]$Id)
    $script:ProcessQueries++
    return [pscustomobject]@{ Id = $Id; StartTime = $script:ProcessStart }
}
function Get-ThrownMessage([scriptblock]$Action) {
    try { & $Action | Out-Null } catch { return $_.Exception.Message }
    return ''
}
function Write-TestRecords($Records) { $Records | ConvertTo-Json -Depth 4 | Set-Content -LiteralPath $recordPath -Encoding utf8 }
try {
    New-Item -ItemType Directory -Path (Split-Path -Parent $recordPath) -Force | Out-Null
    Test-Case '正式启动在首次拉起服务前注入契约并核对真实进程' {
        # 只验证启动接线：仅函数测试无法发现整段启动上下文意外丢失。
        $assignments = @($ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.AssignmentStatementAst] }, $true))
        $goStart = @($ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Start-LocalGoServices' -and $node.Extent.Text -match "'db','data_service'" }, $true))
        Assert-Equal 1 $goStart.Count '首次存档服务启动接线必须存在'
        foreach ($binding in @(
            @{ Left = '$env:KAFKA_COMMAND_TOPIC_PARTITIONS'; Right = '$kafkaContract.Partitions' },
            @{ Left = '$env:KAFKA_COMMAND_TOPIC_GENERATION'; Right = '$kafkaContract.Generation' }
        )) {
            $injection = @($assignments | Where-Object { $_.Left.Extent.Text -ceq $binding.Left -and $_.Right.Extent.Text.Contains($binding.Right) })
            Assert-Equal 1 $injection.Count "$($binding.Left) 必须从当前权威契约注入一次"
            Assert-Equal $true ($injection[0].Extent.EndOffset -lt $goStart[0].Extent.StartOffset) '契约必须先于任何服务启动生效'
        }
        foreach ($recordName in @('go_services.pid.json','cpp_nodes.pid.json')) {
            $repair = @($ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Repair-PidRecords' }, $true) | Where-Object { $_.Extent.Text.Contains($recordName) })
            Assert-Equal 1 $repair.Count "$recordName 必须先校验真实路径并备份失效 PID"
            Assert-Equal $true ($repair[0].Extent.EndOffset -lt $goStart[0].Extent.StartOffset) 'PID 校验必须先于服务复用'
        }
        $runningScan = @($assignments | Where-Object { $_.Left.Extent.Text -ceq '$running' -and $_.Right.Extent.Text.Contains('Get-CimInstance Win32_Process') -and $_.Right.Extent.Text.Contains('ExecutablePath.StartsWith($serverRoot') })
        Assert-Equal 1 $runningScan.Count '复用门禁必须枚举真实本仓进程，不能依赖未赋值变量'
        Assert-Equal $true ($runningScan[0].Extent.EndOffset -lt $goStart[0].Extent.StartOffset) '真实进程扫描必须先于服务复用'
    }
    # 存盘路径开关、db_task 世代与 game-events 已随旧存盘路径退役,启动前检查不应再读它们。
    Test-Case 'pre-start checks read live config only: PlayerStorePath, db_task generation and game-events are retired' {
        foreach ($retired in @('PlayerStorePath','PersistSchemaRegressionMode','DbTaskTopicGeneration','db_task','game-events')) {
            Assert-NotMatch $ast.Extent.Text ([regex]::Escape($retired)) "start_game.ps1 must not check the retired $retired"
        }
    }
    # player_inbox:在线提醒(PlayerInboxNotifyEvent)发往 scene-cmd,与 friend / guild 的推送同为命令主题生产者。
    # mail:新邮件提醒(NotifyMailEvent)经 gate-cmd_g<N> 推送,同为命令主题生产者(docs/design/mail-system.md §12.3)。
    # chat:世界频道广播 chat-world-bcast_g<N> 取同一个命令主题代号(shared/kafkacmd 进程内只读一次),
    # 换代后复用旧进程会把推送写进旧主题(docs/design/chat-world-channel-fanout.md §4)。
    foreach ($serviceName in @('friend','guild','player_inbox','mail','chat')) {
        Test-Case "$serviceName 缺少可信启动记录时拒绝复用" {
            Write-TestRecords @{}
            $process = [pscustomobject]@{ Name = "$serviceName.exe"; ProcessId = 77 }
            Assert-Match (Get-ThrownMessage { Assert-RunningCommandContract $process }) '不能确认它使用本次 Kafka 契约' '不能只凭进程存活就给异步推送生产者盖当前代契约'
        }
        Test-Case "$serviceName 保存契约后可按 PID/启动时间/generation/分区复用" {
            Write-TestRecords @{}
            Save-LocalCommandContract $serviceName 77
            $saved = Get-Content -LiteralPath $recordPath -Raw | ConvertFrom-Json -AsHashtable
            Assert-Equal 2 $saved[$serviceName].Generation '保存当前命令主题代数'
            Assert-Equal 256 $saved[$serviceName].Partitions '保存当前分区数'
            Assert-Equal '' (Get-ThrownMessage { Assert-RunningCommandContract ([pscustomobject]@{ Name = "$serviceName.exe"; ProcessId = 77 }) }) '可信的同一进程可复用'
        }
        foreach ($field in @('Generation','Partitions','ProcessId','StartTimeUtcTicks')) {
            Test-Case "$serviceName 拒绝不匹配的 $field" {
                Save-LocalCommandContract $serviceName 77
                $saved = Get-Content -LiteralPath $recordPath -Raw | ConvertFrom-Json -AsHashtable
                $saved[$serviceName][$field] = if ($field -eq 'StartTimeUtcTicks') { '0' } else { 1 }
                Write-TestRecords $saved
                Assert-Match (Get-ThrownMessage { Assert-RunningCommandContract ([pscustomobject]@{ Name = "$serviceName.exe"; ProcessId = 77 }) }) '不能确认它使用本次 Kafka 契约' '旧代、旧分区及复用PID不能通过检查'
            }
        }
    }
    Test-Case '现有控制面消费者和生产者继续要求契约' {
        foreach ($serviceName in @('gate','scene','battle','login','scene_manager','player_locator','match')) {
            Write-TestRecords @{}
            Assert-Match (Get-ThrownMessage { Assert-RunningCommandContract ([pscustomobject]@{ Name = "$serviceName.exe"; ProcessId = 77 }) }) '不能确认它使用本次 Kafka 契约' "$serviceName 既有保护仍生效"
        }
    }
    Test-Case '没有命令主题生产链的服务不检查或写契约' {
        Write-TestRecords @{}
        $script:ProcessQueries = 0
        foreach ($serviceName in @('db','data_service','client_rpc_router','trade')) {
            Assert-RunningCommandContract ([pscustomobject]@{ Name = "$serviceName.exe"; ProcessId = 77 })
            Save-LocalCommandContract $serviceName 77
        }
        Assert-Equal 0 $script:ProcessQueries '无命令生产链的服务不依赖进程契约记录'
        $saved = Get-Content -LiteralPath $recordPath -Raw | ConvertFrom-Json -AsHashtable
        Assert-Equal 0 $saved.Count '不为非命令生产者创建无意义的契约记录'
    }
    Test-Case 'Kafka 批量校验全量核对全部主题且只执行两次批量查询，不误读 synonyms 默认值' {
        $topicsOut = @"
Topic: gate-cmd_g2	TopicId: A	PartitionCount: 256	ReplicationFactor: 1	Configs: retention.ms=3600000
	Topic: gate-cmd_g2	Partition: 0	Leader: 1	Replicas: 1	Isr: 1
Topic: chat-world-bcast_g2	TopicId: B	PartitionCount: 4	ReplicationFactor: 1	Configs: retention.ms=600000
Topic: transaction_log_topic_g1	TopicId: C	PartitionCount: 12	ReplicationFactor: 1	Configs: retention.ms=2592000000
"@
        $configsOut = @"
All configs for topic gate-cmd_g2 are:
  cleanup.policy=delete sensitive=false synonyms={DEFAULT_CONFIG:log.cleanup.policy=delete}
  retention.ms=3600000 sensitive=false synonyms={DYNAMIC_TOPIC_CONFIG:retention.ms=3600000, STATIC_BROKER_CONFIG:log.retention.ms=1800000}
All configs for topic chat-world-bcast_g2 are:
  cleanup.policy=delete sensitive=false synonyms={DEFAULT_CONFIG:log.cleanup.policy=delete}
  retention.ms=600000 sensitive=false synonyms={DYNAMIC_TOPIC_CONFIG:retention.ms=600000, STATIC_BROKER_CONFIG:log.retention.ms=1800000}
All configs for topic transaction_log_topic_g1 are:
  cleanup.policy=delete sensitive=false synonyms={DEFAULT_CONFIG:log.cleanup.policy=delete}
  retention.ms=2592000000 sensitive=false synonyms={DYNAMIC_TOPIC_CONFIG:retention.ms=2592000000, STATIC_BROKER_CONFIG:log.retention.ms=1800000}
"@
        $script:DockerCalls = [Collections.Generic.List[string]]::new()
        function Invoke-Docker([string[]]$Arguments, [int]$Timeout = 30) {
            $joined = $Arguments -join ' '
            $script:DockerCalls.Add($joined)
            if ($joined -like '*kafka-topics.sh*--describe*') { return [pscustomobject]@{ Code = 0; Out = $topicsOut; Err = '' } }
            if ($joined -like '*kafka-configs.sh*--entity-type topics --describe --all*') { return [pscustomobject]@{ Code = 0; Out = $configsOut; Err = '' } }
            throw "unexpected docker call: $joined"
        }
        $contract = [pscustomobject]@{
            Generation = 2; Partitions = 256; AuditGeneration = 1
            Topics = @(
                @{ Name = 'gate-cmd_g2'; Partitions = 256; RetentionMs = 3600000 },
                @{ Name = 'chat-world-bcast_g2'; Partitions = 4; RetentionMs = 600000 },
                @{ Name = 'transaction_log_topic_g1'; Partitions = 6; RetentionMs = 2592000000; GrowOnly = $true }
            )
        }
        Initialize-LocalKafkaTopics $contract @('compose') 6>$null
        Assert-Equal 2 $script:DockerCalls.Count '所有主题已存在时只做 1 次 topics --describe + 1 次 configs --describe --all'

        $meta = ConvertFrom-KafkaTopicsDescribe $topicsOut
        $cfg = ConvertFrom-KafkaTopicConfigsDescribe $configsOut
        $partitionMismatch = Get-ThrownMessage { Assert-LocalKafkaTopicSnapshot @{ Name = 'gate-cmd_g2'; Partitions = 128; RetentionMs = 3600000 } $meta $cfg }
        Assert-Match $partitionMismatch 'needs exactly 128 partitions with replication factor 1, has 256 partitions' '命令主题分区数严格相等，报错写明实际分区数'
        Assert-Match $partitionMismatch '--delete --topic gate-cmd_g2' '报错给出本机删掉重建的命令'
        Assert-Match (Get-ThrownMessage { Assert-LocalKafkaTopicSnapshot @{ Name = 'transaction_log_topic_g1'; Partitions = 16; RetentionMs = 2592000000; GrowOnly = $true } $meta $cfg }) 'needs at least 16 partitions' '审计主题分区数不得小于下限'
        $badRetentionCfg = ConvertFrom-KafkaTopicConfigsDescribe @"
All configs for topic gate-cmd_g2 are:
  cleanup.policy=delete sensitive=false synonyms={DEFAULT_CONFIG:log.cleanup.policy=delete}
  retention.ms=1800000 sensitive=false synonyms={DYNAMIC_TOPIC_CONFIG:retention.ms=3600000}
"@
        Assert-Match (Get-ThrownMessage { Assert-LocalKafkaTopicSnapshot @{ Name = 'gate-cmd_g2'; Partitions = 256; RetentionMs = 3600000 } $meta $badRetentionCfg }) '保留/清理配置不符' '只认行首有效 retention.ms，不被 synonyms 误导'
        $badCleanupCfg = ConvertFrom-KafkaTopicConfigsDescribe @"
All configs for topic gate-cmd_g2 are:
  cleanup.policy=compact sensitive=false synonyms={DEFAULT_CONFIG:log.cleanup.policy=delete}
  retention.ms=3600000 sensitive=false synonyms={}
"@
        Assert-Match (Get-ThrownMessage { Assert-LocalKafkaTopicSnapshot @{ Name = 'gate-cmd_g2'; Partitions = 256; RetentionMs = 3600000 } $meta $badCleanupCfg }) '保留/清理配置不符' '拒绝非 delete 清理策略'
    }
    Test-Case 'Kafka 缺失主题时先验既有主题、再预建缺失项并全量复验' {
        $logDir = Join-Path $testRoot 'logs'
        New-Item -ItemType Directory -Path $logDir -Force | Out-Null
        $script:KafkaCreated = $false
        $script:DockerSeq = [Collections.Generic.List[string]]::new()
        function Invoke-Docker([string[]]$Arguments, [int]$Timeout = 30) {
            $joined = $Arguments -join ' '
            $script:DockerSeq.Add($joined)
            if ($Arguments -contains 'config') { return [pscustomobject]@{ Code = 0; Out = '{"services":{"kafka-topic-init":{"image":"apache/kafka:4.3.1@sha256:77e3df90"}}}'; Err = '' } }
            if ($Arguments.Count -ge 3 -and $Arguments[0] -ceq 'image' -and $Arguments[1] -ceq 'inspect') { return [pscustomobject]@{ Code = 0; Out = 'cached'; Err = '' } }
            if ($joined -like '*kafka-topic-init*') {
                $script:KafkaCreated = $true
                return [pscustomobject]@{ Code = 0; Out = 'created'; Err = '' }
            }
            if ($joined -like '*kafka-topics.sh*--describe*') {
                $out = if ($script:KafkaCreated) {
                    "Topic: gate-cmd_g2`tTopicId: A`tPartitionCount: 256`tReplicationFactor: 1`nTopic: chat-world-bcast_g2`tTopicId: B`tPartitionCount: 4`tReplicationFactor: 1"
                } else {
                    "Topic: gate-cmd_g2`tTopicId: A`tPartitionCount: 256`tReplicationFactor: 1"
                }
                return [pscustomobject]@{ Code = 0; Out = $out; Err = '' }
            }
            if ($joined -like '*kafka-configs.sh*--entity-type topics --describe --all*') {
                $out = @"
All configs for topic gate-cmd_g2 are:
  cleanup.policy=delete sensitive=false synonyms={}
  retention.ms=3600000 sensitive=false synonyms={}
All configs for topic chat-world-bcast_g2 are:
  cleanup.policy=delete sensitive=false synonyms={}
  retention.ms=600000 sensitive=false synonyms={}
"@
                return [pscustomobject]@{ Code = 0; Out = $out; Err = '' }
            }
            throw "unexpected docker call: $joined"
        }
        $contract = [pscustomobject]@{
            Generation = 2; Partitions = 256; AuditGeneration = 1
            Topics = @(
                @{ Name = 'gate-cmd_g2'; Partitions = 256; RetentionMs = 3600000 },
                @{ Name = 'chat-world-bcast_g2'; Partitions = 4; RetentionMs = 600000 }
            )
        }
        Initialize-LocalKafkaTopics $contract @('compose') 6>$null
        Assert-Equal $true $script:KafkaCreated '缺失主题触发 kafka-topic-init'
        Assert-Equal 7 $script:DockerSeq.Count '先批量验既有(2) + 镜像本地预检(2) + 预建(1) + 建后全量复验(2)'
    }
    Test-Case 'Docker 镜像预检：已存在容器的镜像也查、本地已有 0 次 pull、仅缺失镜像拉取一次、拉不到拒启' {
        $composeJson = @{
            services = @{
                etcd = @{ container_name = 'etcd'; image = 'quay.io/coreos/etcd:v3.6.16@sha256:a9c7cc' }
                mysql = @{ container_name = 'mysql'; image = 'mysql:latest' }
                redis = @{ container_name = 'redis'; image = 'redis:latest' }
                'redis-cluster-0' = @{ container_name = 'redis-cluster-0'; image = 'redis:7.2' }
                'redis-cluster-1' = @{ container_name = 'redis-cluster-1'; image = 'redis:7.2' }
                kafka = @{ container_name = 'kafka'; image = 'apache/kafka:4.3.1@sha256:77e3df90' }
                'kafka-topic-init' = @{ container_name = 'kafka-topic-init'; image = 'apache/kafka:4.3.1@sha256:77e3df90' }
                nacos = @{ container_name = 'nacos'; image = 'nacos/nacos-server:latest' }
            }
        } | ConvertTo-Json -Depth 5
        $script:LocalImages = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
        foreach ($img in @('quay.io/coreos/etcd:v3.6.16@sha256:a9c7cc','mysql:latest','redis:latest','redis:7.2','apache/kafka:4.3.1@sha256:77e3df90')) { $null = $script:LocalImages.Add($img) }
        $script:FailPullImage = ''
        $script:PulledImages = [Collections.Generic.List[string]]::new()
        $script:InspectedImages = [Collections.Generic.List[string]]::new()
        # 不再逐个探容器在不在:容器与 compose 定义不一致时要按定义重建,重建用的镜像必须在本机(--pull never)。
        function Invoke-Docker([string[]]$Arguments, [int]$Timeout = 30) {
            if ($Arguments -contains 'config') { return [pscustomobject]@{ Code = 0; Out = $composeJson; Err = '' } }
            if ($Arguments.Count -ge 3 -and $Arguments[0] -ceq 'image' -and $Arguments[1] -ceq 'inspect') {
                $script:InspectedImages.Add($Arguments[2])
                $code = if ($script:LocalImages.Contains($Arguments[2])) { 0 } else { 1 }
                return [pscustomobject]@{ Code = $code; Out = ''; Err = '' }
            }
            if ($Arguments.Count -ge 2 -and $Arguments[0] -ceq 'pull') {
                $script:PulledImages.Add($Arguments[1])
                if ($Arguments[1] -ceq $script:FailPullImage) { return [pscustomobject]@{ Code = 1; Out = ''; Err = 'network refused' } }
                $null = $script:LocalImages.Add($Arguments[1])
                return [pscustomobject]@{ Code = 0; Out = 'pulled'; Err = '' }
            }
            throw "unexpected docker call: $($Arguments -join ' ')"
        }
        $targetServices = @('etcd','mysql','redis','redis-cluster-0','redis-cluster-1','kafka')
        Ensure-LocalComposeImages -ComposeArguments @('compose') -Services $targetServices 6>$null
        Assert-Equal 5 $script:InspectedImages.Count '六个服务去重后查 5 个镜像,已存在容器的也查'
        Assert-Equal 0 $script:PulledImages.Count '全部已在本地缓存时 0 次 docker pull'

        $null = $script:LocalImages.Remove('apache/kafka:4.3.1@sha256:77e3df90')
        $script:InspectedImages.Clear()
        $script:PulledImages.Clear()
        Ensure-LocalComposeImages -ComposeArguments @('compose') -Services $targetServices 6>$null
        Assert-Equal 1 $script:PulledImages.Count '仅缺失的那 1 个目标镜像触发 pull'
        Assert-Equal 'apache/kafka:4.3.1@sha256:77e3df90' $script:PulledImages[0] '只拉取缺失的钉版镜像'

        $null = $script:LocalImages.Remove('apache/kafka:4.3.1@sha256:77e3df90')
        $script:FailPullImage = 'apache/kafka:4.3.1@sha256:77e3df90'
        Assert-Match (Get-ThrownMessage { Ensure-LocalComposeImages -ComposeArguments @('compose') -Services $targetServices 6>$null }) 'Failed to pull missing Docker image' '缺失镜像拉取失败时 fail-closed 拒启'

        $ensureCall = @($ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Ensure-LocalComposeImages' -and $node.Extent.Text -match '\$infraServices' }, $true))
        $upCall = @($ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Invoke-Docker' -and $node.Extent.Text -match "'up','-d'" }, $true))
        Assert-Equal 1 $ensureCall.Count 'start_game 启动链必须对全部基础设施服务调用 Ensure-LocalComposeImages'
        Assert-NotMatch $ensureCall[0].Extent.Text 'SkipExistingContainers' '不再跳过已存在容器的镜像'
        Assert-Equal 1 $upCall.Count 'start_game 启动链必须调用 compose up'
        Assert-Equal $true ($ensureCall[0].Extent.EndOffset -lt $upCall[0].Extent.StartOffset) '镜像本地预检必须在 compose up 之前执行'
        Assert-NotMatch $upCall[0].Extent.Text 'no-recreate' 'compose up 不写死 --no-recreate:游戏没在跑时按 compose 定义重建不一致的容器'
        Assert-Match $upCall[0].Extent.Text '\$recreateArguments' 'compose up 的重建开关只来自 Get-LocalInfraRecreateArguments'
    }
    Test-Case '基础设施容器重建开关:游戏进程都没在跑时让 compose 按定义重建,有在跑的照旧原样复用并告警' {
        Assert-Equal 0 @(Get-LocalInfraRecreateArguments -RunningGameProcesses @()).Count '没有在跑的游戏进程:不带 --no-recreate'
        $output = @(Get-LocalInfraRecreateArguments -RunningGameProcesses @('scene (PID 42)','db (PID 7)') 3>&1)
        $warnings = @($output | Where-Object { $_ -is [System.Management.Automation.WarningRecord] })
        $arguments = @($output | Where-Object { $_ -isnot [System.Management.Automation.WarningRecord] })
        Assert-Equal '--no-recreate' ($arguments -join ' ') '有在跑的游戏进程:原样复用已有容器'
        Assert-Equal 1 $warnings.Count '原样复用时告警一次'
        Assert-Match $warnings[0].Message 'scene \(PID 42\), db \(PID 7\)' '告警点名在跑的进程'
        $scan = @($ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.AssignmentStatementAst] -and $node.Left.Extent.Text -ceq '$runningGameProcesses' }, $true))
        Assert-Equal 1 $scan.Count '启动链枚举一次在跑的游戏进程'
        Assert-Match $scan[0].Right.Extent.Text 'Get-CimInstance Win32_Process' '按真实进程枚举'
        Assert-Match $scan[0].Right.Extent.Text '\$services \+ @\(''gate'',''scene'',''battle''\)' 'Go 服务与 C++ 节点都算'
        Assert-Match $scan[0].Right.Extent.Text 'Get-RunningGameProcessLabels' '怎么认集中在 Get-RunningGameProcessLabels(下一条用例)'
        Assert-Match $scan[0].Right.Extent.Text '-GatewayJarPath \$jar\.FullName' '网关也算,认法与复用网关时相同:命令行里有本仓的网关 jar'
        Assert-Match $scan[0].Right.Extent.Text '-SessionId \(\[Diagnostics\.Process\]::GetCurrentProcess\(\)\.SessionId\)' '读不到路径的进程只认本登录会话里的'
    }
    Test-Case '在跑的游戏进程:按本仓路径与网关 jar 认;本会话里读不到路径的同名进程(多为管理员身份起的)认不出,拒绝启动' {
        $root = 'C:\repo'
        $jarPath = 'C:\repo\java\gateway_node\target\gateway_node.jar'
        $processes = @(
            [pscustomobject]@{ Name = 'scene.exe'; ExecutablePath = 'C:\repo\bin\scene.exe'; CommandLine = 'scene.exe'; ProcessId = 42; SessionId = 1 }
            [pscustomobject]@{ Name = 'scene.exe'; ExecutablePath = 'D:\other-checkout\bin\scene.exe'; CommandLine = 'scene.exe'; ProcessId = 43; SessionId = 1 }
            [pscustomobject]@{ Name = 'db.exe'; ExecutablePath = $null; CommandLine = $null; ProcessId = 8; SessionId = 0 }
            [pscustomobject]@{ Name = 'notepad.exe'; ExecutablePath = $null; CommandLine = $null; ProcessId = 9; SessionId = 1 }
            [pscustomobject]@{ Name = 'java.exe'; ExecutablePath = 'C:\jdk\bin\java.exe'; CommandLine = "java -jar $jarPath"; ProcessId = 10; SessionId = 1 }
            [pscustomobject]@{ Name = 'java.exe'; ExecutablePath = 'C:\jdk\bin\java.exe'; CommandLine = 'java -jar other.jar'; ProcessId = 11; SessionId = 1 }
            [pscustomobject]@{ Name = 'java.exe'; ExecutablePath = $null; CommandLine = $null; ProcessId = 12; SessionId = 1 }
        )
        $labels = @(Get-RunningGameProcessLabels -Processes $processes -ServerRoot $root -GameProcessNames @('db','scene') -GatewayJarPath $jarPath -SessionId 1)
        Assert-Equal 'scene (PID 42)|gateway (PID 10)' ($labels -join '|') '本仓路径与网关 jar 认得出;别的检出、会话 0 的服务、无关进程、别的 jar 与读不到命令行的 JVM 都不算'
        Assert-Equal 0 @(Get-RunningGameProcessLabels -Processes @() -ServerRoot $root -GameProcessNames @('db') -GatewayJarPath $jarPath -SessionId 1).Count '没有进程时为空'
        $elevated = $processes + @([pscustomobject]@{ Name = 'db.exe'; ExecutablePath = $null; CommandLine = $null; ProcessId = 7; SessionId = 1 })
        $message = Get-ThrownMessage { Get-RunningGameProcessLabels -Processes $elevated -ServerRoot $root -GameProcessNames @('db','scene') -GatewayJarPath $jarPath -SessionId 1 }
        Assert-Match $message 'Cannot tell whether these processes belong to this repository: db \(PID 7\)\.' '本会话里读不到路径的同名进程:拒绝启动并点名'
        Assert-Match $message 'elevated PowerShell' '告诉人怎么处理'
    }
    Test-Case '多区 Kafka 命令契约按实例键隔离保存并按服务名与 PID 精确核对' {
        Write-TestRecords @{}
        Save-LocalCommandContract 'gate' 101 'z1_gate'
        Save-LocalCommandContract 'gate' 102 'z2_gate'
        Save-LocalCommandContract 'gate' 103 'z3_gate'
        Save-LocalCommandContract 'login' 201 'z1_login'
        Save-LocalCommandContract 'login' 202 'z2_login'
        Save-LocalCommandContract 'login' 203 'z3_login'
        $saved = Get-Content -LiteralPath $recordPath -Raw | ConvertFrom-Json -AsHashtable
        Assert-Equal 6 $saved.Count '三区 gate 与 login 各自保留独立契约记录不互相覆盖'
        foreach ($pidValue in @(101, 102, 103)) {
            Assert-Equal '' (Get-ThrownMessage { Assert-RunningCommandContract ([pscustomobject]@{ Name = 'gate.exe'; ProcessId = $pidValue }) }) "gate PID $pidValue 契约核验通过"
        }
        foreach ($pidValue in @(201, 202, 203)) {
            Assert-Equal '' (Get-ThrownMessage { Assert-RunningCommandContract ([pscustomobject]@{ Name = 'login.exe'; ProcessId = $pidValue }) }) "login PID $pidValue 契约核验通过"
        }
        Assert-Match (Get-ThrownMessage { Assert-RunningCommandContract ([pscustomobject]@{ Name = 'scene.exe'; ProcessId = 101 }) }) '不能确认它使用本次 Kafka 契约' '跨服务不得冒用同 PID 契约记录'
        Assert-Match (Get-ThrownMessage { Assert-RunningCommandContract ([pscustomobject]@{ Name = 'gate.exe'; ProcessId = 999 }) }) '不能确认它使用本次 Kafka 契约' '未登记 PID 的多区实例拒绝复用'
        $saved['z2_login'].Generation = 1
        Write-TestRecords $saved
        Assert-Match (Get-ThrownMessage { Assert-RunningCommandContract ([pscustomobject]@{ Name = 'login.exe'; ProcessId = 202 }) }) '不能确认它使用本次 Kafka 契约' '单区契约代次不匹配立即拒绝'
        Assert-Equal '' (Get-ThrownMessage { Assert-RunningCommandContract ([pscustomobject]@{ Name = 'login.exe'; ProcessId = 201 }) }) '其他正常区的契约记录不受影响'
    }
    Test-Case 'Select-LocalRpcPort skips reserved, busy TCP, and busy gRPC+30000 ports' {
        function Test-LocalPortBindable([Net.IPAddress]$Address, [int]$Port) {
            return ($Port -notin @(10000, 20001, 50002))
        }
        $reserved = [Collections.Generic.HashSet[int]]::new([int[]]@(10001, 20000))
        Assert-Equal 10002 (Select-LocalRpcPort 10000 10010 $reserved) 'gate 跳过宿主占用的 10000 与预留的 10001'
        Assert-Equal 20003 (Select-LocalRpcPort 20000 20010 $reserved -CheckGrpc) 'scene 跳过预留 20000、被占 TCP 20001 与被占 gRPC 50002'
    }
    Test-Case '起服务前核对配置表:没通过的程序一次报全,份数已经起齐的不查' {
        $logDir = Join-Path $testRoot 'logs-tables'
        New-Item -ItemType Directory -Path $logDir -Force | Out-Null
        foreach ($relative in @('bin/gate.exe','bin/scene.exe','bin/battle.exe','bin/go_services/login.exe','bin/go_services/rank.exe','go/guild/guild.exe')) {
            New-Item -ItemType File -Path (Join-Path $serverRoot $relative) -Force | Out-Null
        }
        $Zones = @(1,2)
        $zoneScopedGoServices = @('login')
        # 两个区:scene 只剩一份在跑,login 两份都在,全局的 battle 一份在跑,其余没在跑。
        $runningPaths = @('bin/scene.exe','bin/battle.exe','bin/go_services/login.exe','bin/go_services/login.exe') | ForEach-Object { Join-Path $serverRoot $_ }
        $started = [Collections.Generic.List[string]]::new()
        $killed = [Collections.Generic.List[string]]::new()
        function Get-Process {
            [CmdletBinding()] param([string]$Name)
            $runningPaths | Where-Object { [IO.Path]::GetFileNameWithoutExtension($_) -ceq $Name } | ForEach-Object { [pscustomobject]@{ Path = $_ } }
        }
        function Start-Process {
            [CmdletBinding()] param([string]$FilePath, [string]$ArgumentList, [string]$WorkingDirectory, [string]$WindowStyle, [string]$RedirectStandardOutput, [string]$RedirectStandardError, [switch]$PassThru)
            $program = [IO.Path]::GetFileNameWithoutExtension($FilePath)
            $started.Add("$program $ArgumentList")
            [IO.File]::WriteAllText($RedirectStandardError, "schema_digest mismatch`n")
            # guild 通过,rank 一直不退出,其余没通过。
            $process = [pscustomobject]@{ Program = $program; ExitCode = [int]($program -cne 'guild') }
            $process | Add-Member -MemberType ScriptMethod -Name WaitForExit -Value { param($Milliseconds) $this.Program -cne 'rank' }
            $process | Add-Member -MemberType ScriptMethod -Name Kill -Value { $killed.Add($this.Program) }
            return $process
        }
        $failures = @(Get-ConfigTableCheckFailures @('gate','scene','battle','login','rank','guild'))
        $expected = 'gate','scene','rank','guild' | ForEach-Object { "$_ --validate-tables `"$(Join-Path $serverRoot 'generated/tables')`"" }
        Assert-Equal ($expected -join '|') ($started -join '|') '起齐的 battle 与 login 不查;缺一份的 scene 要查,补起的那份会重新读表'
        Assert-Equal 'gate (exit 1): schema_digest mismatch|scene (exit 1): schema_digest mismatch|rank: --validate-tables timed out after 60 s' ($failures -join '|') '没通过的全部列出,通过的 guild 不列,不退出的也算没通过'
        Assert-Equal 'rank' ($killed -join '|') '不退出的要结束掉'
    }
    Test-Case '配置表核对名单不漏读表的程序,对不上时还没起任何东西' {
        $list = @($ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.AssignmentStatementAst] -and $node.Left.Extent.Text -ceq '$configTableReaders' }, $true))
        Assert-Equal 1 $list.Count '名单只定义一次'
        $goReaders = @(Get-ChildItem -Path (Join-Path $PSScriptRoot '../../../go/*/*.go') | Select-String -Pattern 'MaybeRunValidateTablesCLI\("([a-z_]+)"' | ForEach-Object { $_.Matches[0].Groups[1].Value })
        Assert-Equal ((@('gate','scene','battle') + $goReaders | Sort-Object) -join ',') (($list[0].Right.Expression.SafeGetValue() | Sort-Object) -join ',') '名单等于三个 C++ 节点加全部带 --validate-tables 的 Go 服务'
        $check = @($ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Get-ConfigTableCheckFailures' }, $true))
        $dockerStep = @($ast.FindAll({ param($node) $node -is [System.Management.Automation.Language.CommandAst] -and $node.GetCommandName() -eq 'Write-Step' -and $node.Extent.Text.Contains("'2/6 ") }, $true))
        Assert-Equal '1/1' "$($check.Count)/$($dockerStep.Count)" '启动链核对一次,第 2 步的标题还在'
        Assert-Equal $true ($check[0].Extent.EndOffset -lt $dockerStep[0].Extent.StartOffset) '核对先于启动 Docker 与任何服务'
    }
    Test-Case 'Repair-PidRecords backs up and resets NUL-zeroed PID file' {
        $logDir = Join-Path $testRoot 'logs-pid'
        New-Item -ItemType Directory -Path $logDir -Force | Out-Null
        $corruptPath = Join-Path $serverRoot 'run/pids/cpp_nodes.pid.json'
        [IO.File]::WriteAllBytes($corruptPath, [byte[]]::new(134))
        $repaired = Repair-PidRecords 'cpp_nodes.pid.json' -Cpp
        Assert-Equal 0 $repaired.Count '断电清零的 PID 文件应恢复为空表'
        Assert-Equal $true (Test-Path -LiteralPath (Join-Path $logDir 'cpp_nodes.pid.json.backup')) '恢复前须保留原文件备份'
        Assert-Equal 0 ((Get-Content -LiteralPath $corruptPath -Raw | ConvertFrom-Json -AsHashtable).Count) '重写后的 PID 文件应为合法空 JSON'
    }
}
finally {
    $resolvedRoot = [IO.Path]::GetFullPath($testRoot)
    $tempParent = [IO.Path]::GetFullPath([IO.Path]::GetTempPath()).TrimEnd('\','/') + [IO.Path]::DirectorySeparatorChar
    if (-not $resolvedRoot.StartsWith($tempParent, [StringComparison]::OrdinalIgnoreCase) -or (Split-Path -Leaf $resolvedRoot) -notlike 'mmorpg-command-contract-tests-*') { throw "拒绝清理测试目录以外的路径: $resolvedRoot" }
    if (Test-Path -LiteralPath $resolvedRoot) { Remove-Item -LiteralPath $resolvedRoot -Recurse -Force }
}
exit (Complete-TestRun -SuiteName 'start_game Kafka 命令契约')
