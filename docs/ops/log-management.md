# Log Management

## Directory Layout (Local Development)

Runtime artifacts live under `run/`, separate from build outputs in `bin/`:

| Path | Purpose |
|------|---------|
| `run/logs/go_services/` | Go service stdout/stderr logs;上一轮的在 `archive/<启动标识>/`(见下文「上一轮的启动器日志」) |
| `run/logs/cpp_nodes/`   | C++ node stdout/stderr logs;上一轮的在 `archive/<启动标识>/` |
| `run/logs/sa_token.log` | SA-Token (Java) dev server log |
| `run/logs/robot/`       | Robot load-test client logs |
| `run/pids/*.pid.json`   | PID files for tracked processes |
| `run/scratch/`          | Transient debug dumps and test outputs |

`bin/` remains the C++ runtime working directory (hosts `gate.exe`, `scene.exe`, `bin/etc/`, `bin/nodes/`, `bin/script/`, plus the built Go binaries in `bin/go_services/`).

Use `dev.bat` to manage logs:

```bash
dev clean-logs    # Delete run\logs\go_services and run\logs\cpp_nodes logs, incl. archive\ (其余 run\logs 子目录不动)
dev logs          # Interactive menu to pick a process to tail
dev logs <name>   # Tail a specific process (e.g. dev logs login)
dev logs all      # Dump last 60 lines of every process
dev obs           # Grafana + Loki + Alloy: 三种语言的日志合在一个网页里看 (http://localhost:3000)
dev obs-down      # 停掉上面的观测台
```

### 上一轮的启动器日志(2026-12-09 落地,2026-12-11 补齐)

本机的 `go_services.ps1`、`cpp_nodes.ps1` 和 Linux 预发的 `deploy-staging.sh` 起每个实例之前,先把这个实例上一轮的日志挪进
`archive/<启动标识>/`,每个日志文件各留最近 20 代、合计至多 32 MiB。例如 `run/logs/go_services/archive/20261210-081425-480/login.stdout.log`。

#### 需求分析

- **起因**:三个启动脚本都把实例输出重定向到固定文件名(本机是 `Start-Process -RedirectStandardOutput`,预发是 `> 文件`)。
  重定向会清空同名文件,上一轮的日志在新进程起来那一刻就没了。[本地重启进场事故](incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md)
  复盘时,上午那一轮的 Go 日志就是这样被之后的启动冲掉的。
- **要什么**:
  - 重启之后还能看到前几轮的日志,出事的那一轮通常就在其中;
  - 实时文件名不变:`dev logs`、`start_game.ps1` 的启动检查和退出提示、日志台(Alloy)都按固定文件名读;
  - 占用有上限,不用人记着去清;
  - 整理日志出了岔子不能让服务起不来,也不能反过来把旧日志弄丢。
- **不在此列**:C++ 的 muduo 文件(`bin/logs/cpp_nodes/`)自带时间和 pid,本来就不覆盖;`start_game.ps1` 自己的记录、网关日志、
  Java 写者授权日志都写进每次运行各自的目录;`dev.bat` 起 SA-Token 用的是追加(`>>`)。

#### 设计分析:定下的做法

照 logrotate 的模型做,七条:

1. **实时文件名不变,起进程前把旧文件改名挪走**。挪进同一日志目录下的 `archive/<启动标识>/`,文件的修改时间原样保留。
2. **归档紧挨着启动**。归档调用就是那条重定向 `Start-Process`(预发是那条 `> 文件`)的上一条语句。
   前面的步骤(取配置、注入密钥、找可执行文件)失败时什么都不挪,顶层留的还是上一轮的日志。
3. **每个日志文件各留最新的一段:至多 20 代,合计至多 32 MiB**。从新到旧数,第一份放不下(超代数或超字节)的那一代起,它和更旧的都删,删空的目录一并删。
   代数是 logrotate 的 `rotate N`,字节上限对应 Docker 日志驱动的「份数 × 单份大小」:两样都限,磁盘占用才有上界。
   - 最新的一代无论多大都留:它就是刚结束、最可能要查的那一轮。
   - 按文件算而不按目录算:只重启一个服务时,不会把别的服务的旧日志挤掉。
   - 新旧按文件最后写入时间排,不按目录名:目录名只是启动标识,沿用了旧标识或手工挪过目录时它不代表先后。
   - 20 代的来历:12-10 一天启动了 10 次,20 代约等于重度调试两天;一次启动的全部日志约 0.6 MB,20 代约 12 MB。
   - 32 MiB 的来历:平常一个文件一轮几百 KB(12-09 最大的是 scene 的 stdout,约 290 KB),20 代远不到 32 MiB,平常起作用的是代数;
     开着 DEBUG 跑大量请求时字节上限才起作用。一个日志目录的归档总量因此至多「日志文件数 × 32 MiB」:本机 Go 约 50 个文件、C++ 约 20 个(三区全开)。
4. **从不覆盖已有归档**。归档目录里已经有同名文件时,换一个带序号的目录(`<启动标识>-2`、`-3`……)。
5. **挪不动就复制**(logrotate 的 `copytruncate`)。上一轮的进程没记在 PID 文件里却还开着文件时,Windows 上改名会失败:
   改为复制已有内容并打一条 warning,原文件照旧由新进程的重定向清空重写。复制也失败就报错停下,不让这次启动把日志冲掉;
   这时文件是被独占打开的,新进程本来也写不进去。Linux 上开着的文件照样能改名,旧进程若还活着会接着写进归档里的那一份。
6. **一次启动只留一个目录**。`start_game.ps1` 一次启动会分几批调用两个启动脚本(Go 两批,gate、scene、battle 各一次)。
   它把自己的启动标识经环境变量 `MMORPG_LOG_ARCHIVE_STAMP` 传下去,这几批挪走的日志就落在同名目录里,
   并且和本次的启动记录目录 `run/logs/game-launcher/<启动标识>/` 同名:知道是哪次启动之前出的事,三处按同一个名字找。
   `dev_tools.ps1 -Command dev-start-zones` 逐区调用两个启动脚本,同样先定一个标识传下去,各区的日志进同一个目录。
   启动脚本单独调用时没有这个变量,取当前时刻。设它的两个入口结束时都还原它。
   变量的值会成为目录名,形状不是 `yyyyMMdd-HHmmss-fff` 就不用它(不拿来拼路径),改用当前时刻并打一条 warning。
   不抛错:两个启动脚本的每条命令(含 `stop`、`status`)一开头都要算它,不能因为一个目录名停不了服。
7. **清旧归档失败只告警**。删不掉(文件被查看器开着)打一条 warning,下次启动再试,不拦启动。
   预发脚本开着 `set -e` 与 `pipefail`,清理那条管道(`find | sort | while`)末尾带 `|| true`:有目录读不了、`find` 返回非零时,部署照样往下走。

目录名是挪走的时刻,也就是下一轮启动的时刻,不是被挪走那一轮开始的时刻(logrotate 的 `dateext` 也按轮转时刻命名)。
找某一轮的日志,看名字比它开始时刻晚的第一个目录。已在运行、这次被跳过的实例,日志不动。

#### 思想分析:没选的做法

| 做法 | 为什么没选 |
|---|---|
| 每轮直接写进带时间的目录,不存在「挪」这一步 | 最干净,但 `dev logs`、`start_game.ps1` 的启动检查与退出提示、Alloy 的采集路径都按固定文件名读,全要跟着改 |
| 追加写,不清空 | `Start-Process` 的重定向不支持追加;几轮混在一个文件里,也分不清哪一轮 |
| 在同一目录里改名加后缀 | Alloy 只采顶层的 `*.stdout.log` / `*.stderr.log`,改了名留在顶层会被当成新文件重送一遍 Loki |
| 按目录留最近 N 个 | 反复只重启一个服务,会把整轮的归档挤掉 |
| 按天数删 | 隔几天没开机再启动,会把上次留下的一次删光;调试密集的一天又不设上限 |
| 整个归档目录一个总字节上限(journald 的 `SystemMaxUse`) | 要跨文件挑最旧的删,还得护住这次启动刚挪进来的那几份;按文件限字节规则一样、上界照样有,代码只是在原来那次排序上多数一个字节数 |
| 启动标识用参数传 | 要穿过 `dev_tools.ps1` 的多处转发;`start_game.ps1` 现有的跨进程设置都是靠子进程继承环境变量 |
| 启动标识形状不对就报错 | 两个启动脚本的每条命令一开头都要算归档目录,报错会连 `stop`、`status` 一起拦住;它只是目录名,不用它、改用当前时刻就够 |
| 用持久化的递增序号排新旧,不依赖时钟 | 要多一份状态文件,并发起服时还要加锁;这台机器频繁断电,写到一半的文件会变成全零,状态文件坏了又要一套恢复逻辑,新的故障面比它要防的情形大 |

#### 漏洞分析:现在还挡不住什么

- **系统时钟往回拨过,「最新的一段」会挑错**。新旧按最后写入时间排,某一轮跑的时候时钟是错的(比如断电后主板时钟复位、还没对时),
  那一轮的归档会排错位置,超出上限时可能删掉它而留下更旧的。修不了的原因:能拿来排先后的只有时钟或一个持久化的序号,
  后者的代价见上表最后一行;logrotate 按日期命名、journald 按时间清理,也都有同样的前提。后果只是多删或少删一代归档,不影响服务。
- Java 版的本机脚本(`tools/local/start-slice.sh`、`battle-crash-window.sh`)同样用 `> run/logs/<实例>.log` 起进程,还没改,记在 Java 仓 `PARITY.md` 待做。

#### 步骤分析与执行步骤

- **代码**:本机的函数在 `tools/scripts/lib/previous_run_log_archive.ps1`(`Get-PreviousRunLogArchiveStamp`、`Move-PreviousRunLog`、`Remove-ExpiredPreviousRunLog`),
  预发的在 `deploy-staging.sh` 的 `archive_previous_log`,两边规则相同。
- **挡住这一类的检查**(`tools/scripts/tests/previous_run_log_archive.tests.ps1`,不用起服):
  - `tools/scripts` 下每一处把子进程输出重定向到文件的 `Start-Process`,要么上一条语句就是归档同一对文件,要么登记了为什么冲不掉旧日志(写进每次运行各自的目录)。新加一处两边都不沾的,这条就红。
  - `tools/scripts` 下的 shell 脚本,每一处 `> "….log" 2>&1 &` 之前必须对同一路径调用过 `archive_previous_log`。
  - `start_game.ps1` 在第一次起服务之前注入启动标识,结束时还原。
- **谁跑、何时跑、红了怎么办**:
  - Gemini 在提交前跑 `pwsh -NoProfile -File tools/scripts/tests/previous_run_log_archive.tests.ps1`。共 15 条,Windows 上跑 12 条(少三条只在 Linux 跑的预发函数用例)。
  - CI「部署配置契约测试」每次推送改到 `tools/scripts/**` 时会跑整个目录,Linux 上跑 14 条(少一条只在 Windows 跑的真实占用用例)。截至 12-11 这个任务每次都撞 20 分钟超时被取消,还跑不到这份文件,修它的事在「修绿主分支 CI」那一路。
  - 行为用例红了:看用例名,分别对应挪动、限代数、限字节、不覆盖、挪不动改复制、启动标识。登记类契约红了:按报错里的文件名和行号,给新加的重定向补归档或补登记。

#### 实测与运行证据

- 12-10(限代数、合并目录之前的版本,随 `17b25fe83` 提交):本机当天有 10 次启动生成了归档;第一批归档里就是 12-09 11:12 那一轮的 26 个 Go 日志文件,
  文件名和大小与挪走前逐个相同;当天 12 份启动记录里没有出现挪不动改复制的告警;10 次启动共留下 50 个目录、6 MB(Go 3.3 MB、C++ 2.7 MB)。
- 12-11 补齐的部分(限代数、限字节、不覆盖、一次启动一个目录、启动标识形状不对时的退路、预发脚本、三条契约)只做了语法解析检查,没有运行。
- 没验证过的环境行为:观测台开着时,Alloy 经 Docker 的文件共享读这些文件,会不会挡住 Windows 上的改名。两种结果代码都接得住:
  挡不住就照常挪;挡住了走第 5 条,复制加一条 warning,日志不丢。冒烟时开着 `dev obs` 重启一次,看启动输出里有没有那条 warning 就知道。

### 本地 Grafana / Loki 日志台(2026-09-13)

`dev obs` 起 `deploy/docker-compose.observability.yml`:Alloy 盯着 `run/logs/go_services`、`run/logs/cpp_nodes`、
`run/logs/java`、`run/logs/game-launcher/<时间戳>/gateway.*.log`(start_game.ps1 起的网关)和 `run/logs/sa_token.log`
下的文件,按语言各自的格式解析(Go = go-zero JSON,C++ = muduo 文本,Java = Spring Boot JSON/文本),
打上 `job / service / zone / instance / level` 标签送进 Loki,Grafana 预置了数据源和看板「游戏服务日志总览」。
服务本身不用改代码(Java 只加了一段 `logging.structured` 配置)。
详细的接入方式、标签约定、常用查询和排障见 [grafana-loki-local-logs.md](grafana-loki-local-logs.md)。
2026-11-11 起三种语言的 `trace_id` / `span_id` / `player_id` 进了结构化元数据,看板顶部多了这两个过滤框:
一条 trace_id 能查到一次请求经过的各服务的行(网关的登录请求从 Java 网关到 login;进游戏后客户端的一条消息从 gate 到 scene),
按 player_id 能串起一个玩家在各服务的行(设计见 [distributed-tracing.md](../design/distributed-tracing.md))。

## Production (K8s)

> 本节的 Collection Pipeline / Local Rotation / Tiered Storage / Key Practices 是**通用参考口径**,
> 写的是"生产上应该长成什么样",不是本仓已经部署的样子 ——
> `deploy/k8s/manifests/infra/loki.yaml` 的头部注释和 [grafana-loki-local-logs.md](grafana-loki-local-logs.md) §6
> 引的正是这几段目标形态,所以这里**只在个别条目下加了指向本仓实际情况的注记**
> (见 Collection Pipeline 的前两条),结论性内容保留原样。
> 本仓**当前实际**跑的是什么,只看本节末尾的 [This Project](#this-project)。

### Collection Pipeline

```
Container stdout/stderr
    → Fluentd / Filebeat (DaemonSet)
    → Elasticsearch / Loki / ClickHouse
    → Kibana / Grafana (query & alert)
```

- Applications write structured JSON logs to stdout.
  **这一条对 C++ 节点不成立**:Linux 下 muduo 的业务日志根本不进 stdout(原因见 This Project),
  所以本仓的 C++ 业务日志走的是"共享卷直接读文件",而不是上面这条管线。Go / Java 与 C++ 容器自己的 stdout / stderr
  走的就是这条,DaemonSet 用的是 Alloy(2026-11-12,见 This Project)。
- Fluentd / Filebeat 与 Elasticsearch / ClickHouse / Kibana:**本项目未部署**,这里只是通用参考;
  本仓落地的是 Alloy + Loki + Grafana。
- Every log entry should include `trace_id` for cross-service correlation.
- Log level defaults to WARN in production; temporarily switch to DEBUG for troubleshooting.

### Local Rotation (Prevent Disk Full)

Container runtime handles log rotation automatically:

| Platform | Config | Example |
|----------|--------|---------|
| Docker | `--log-opt` | `max-size=100m`, `max-file=5` |
| K8s | kubelet | `containerLogMaxSize: 100Mi`, `containerLogMaxFiles: 5` |
| Bare metal | logrotate | Daily/size-based rotation + gzip compression |

### Tiered Storage

| Tier | Retention | Storage | Use Case |
|------|-----------|---------|----------|
| Hot | 7–30 days | Elasticsearch / Loki | Real-time query, alerting |
| Warm | 30–90 days | S3 / OSS (compressed) | On-demand investigation |
| Cold | 90 days – years | Glacier / Archive storage | Audit, compliance |

### Key Practices

1. **Structured logging** — JSON format with consistent fields (`timestamp`, `level`, `trace_id`, `service`, `message`).
2. **Sensitive data masking** — Never log passwords, tokens, or PII in plaintext.
3. **Disk monitoring** — Alert when node disk usage exceeds 80%.
4. **Log level control** — WARN by default in production. Enable DEBUG temporarily via config reload or env var, not code change.
5. **Retention policy** — Define per-environment retention; automate cleanup with lifecycle policies.

### This Project

本仓 k8s 上**当前实际**的日志形态(2026-09-19;2026-11-12 补上容器 stdout / stderr 与 trace 字段),与上面的通用参考对照着看:

- **C++ 节点的业务日志 = 共享卷 + Alloy sidecar → 集群内 Loki(已落码)**。不走 stdout,DaemonSet 不参与这一路:
  每个 C++ Pod 带一个名为 `log-sidecar` 的 **k8s 原生 sidecar**(写在 `initContainers` 里,带 `restartPolicy: Always`),
  与业务容器共享 `node-logs` 卷(sidecar 侧只读),直接读 `/app/bin/logs/cpp_nodes/*.log` 推给 infra namespace 的 Loki
  (`deploy/k8s/manifests/infra/loki.yaml`)。生成逻辑集中在 `tools/scripts/k8s_deploy.ps1` 的 `New-CppLogSidecar*`,
  默认开启,`-NoCppLogSidecar` / `-CppLogSidecarImage` / `-LokiPushUrl` 三个开关已从 `dev_tools.ps1`、`k8s_image.ps1` 透传。
  用原生 sidecar 而不是普通容器,是因为:① Agones 给 GameServer Pod 写死 `restartPolicy: Never`,普通容器形态下
  sidecar OOM 后永不重启,而 Agones 的健康检查只看游戏容器、不会把 GameServer 置 Unhealthy,日志会静默断流;
  ② Pod 终止时 kubelet 会等业务容器完全退出后再停原生 sidecar,scene 那 60 秒 drain 期写的日志才追得完
  (普通容器是与业务容器同时收 SIGTERM)。细节见 [grafana-loki-local-logs.md](grafana-loki-local-logs.md) §6。
- **C++ 节点的日志级别(2026-10-30 补)**:`bin/etc/base_deploy_config.yaml` 的 `LogLevel` 直接按 muduo 枚举解释
  (0=TRACE 1=DEBUG 2=INFO 3=WARN 4=ERROR 5=FATAL),必填,缺键或越界拒启。K8s 的 `node-config` / `battle-node-config`
  由 `k8s_deploy.ps1` 从这里镜像,默认 2 = INFO(2026-10-22 前写死 1 = DEBUG)。只在启动时读一次:上面 Key Practices 第 4 条说的
  config reload 与环境变量对 C++ 都不适用(`MUDUO_LOG_DEBUG` 会被配置覆盖)。临时看 DEBUG 的做法、预检拦截与重启条件见
  [演练手册](cross-zone-failure-test-runbook.md) §3.1 第 7 条。
- **集群内 Loki 的两种形态(2026-11-10 落码,未编译、未在集群上验证;[去单点总纲](../design/no-single-node-horizontal-scaling-20261001.md) §10)**:
  `k8s_deploy.ps1 -LokiReplicas` 选,只认 1 和 3,缺省按档位(非 dev 或非 custom 取 3)。
  - 1:`infra/loki.yaml`,单副本加本地盘,只给 dev、kind。
  - 3:`infra/loki-ha.yaml`,单体模式 3 副本(StatefulSet,`-target=all`),memberlist 组环、`replication_factor: 3`,
    日志块与 TSDB 索引在共享 S3,每个 Pod 的 WAL 在自己的 PVC,PDB `minAvailable: 2`。Service 名和推送地址不变(`loki.<infra>:3100`),sidecar 和 Grafana 不用改。
  - 对象存储:生产只接外部 S3 兼容存储(`-LokiS3Endpoint host:port`、`-LokiS3Bucket`、`-LokiS3Region`、`-LokiS3ForcePathStyle`;
    访问密钥经环境变量 `MMORPG_LOKI_S3_ACCESS_KEY_ID`、`MMORPG_LOKI_S3_SECRET_ACCESS_KEY` 注入成 Secret)。云上用云厂商的对象存储,自建机房用平台层的 Rook-Ceph RGW。
    dev、kind 上验证 3 副本用 `-LokiS3DevFixture`(单进程 SeaweedFS,数据在 emptyDir,不进 staging、prod)。
  - 1 → 3 要 `-ConfirmLokiTopologyChange`,旧 PVC 里的日志不迁移;3 → 1 拒绝。细节见 `deploy/k8s/README.md`「Loki:单副本与单体模式 3 副本」。
- **容器 stdout / stderr = 读 `/var/log/pods` 的 Alloy DaemonSet → 同一个 Loki(2026-11-12 已落码,未运行)**:
  infra namespace 里的 `pod-log-collector`,每个节点一个,采 Go 服务与 Java 网关的全部日志(清单标了 `tier: go-svc` / `java-svc` 的 Pod),
  以及 C++ 节点容器自己的 stdout / stderr(gRPC / abseil、librdkafka、未捕获异常、gate 的启动行)。解析规则照搬本机 `config.alloy`,
  时间用 CRI 时间戳;标签从 Pod 元数据取(`service` = `app` 标签,`zone` 取自命名空间)。与 C++ sidecar 同开同关(`-NoCppLogSidecar`)、
  推同一个地址,只随 `infra-up` 部署。细节、权限(root 只读 hostPath,PSA baseline 会拒)与排障见
  [grafana-loki-local-logs.md](grafana-loki-local-logs.md) §6.11。
- **这套方案采不到的东西**(别以为都进了 Loki):infra 里 etcd / Kafka / Redis / MySQL / Loki 自己的日志;没有文本的崩溃
  (段错误、被信号杀掉);DaemonSet 没部署的集群里上面那一路的全部内容。Loki 里的 `level="fatal"` 覆盖 `LOG_FATAL` 与未捕获异常,
  查不到仍不等于没崩,崩没崩看 Pod 的 `Last State`。
- **链路关联字段**:本机(2026-11-11)与集群(2026-11-12,未运行)都把 `trace_id` / `span_id` / `player_id` 提成结构化元数据,
  只在那一行真带了值时才写,绝不做标签。集群里 C++ 由 sidecar 的两条行尾正则取,Go / Java 由 DaemonSet 照本机的规则取
  ([distributed-tracing.md](../design/distributed-tracing.md) §9.2)。查询:`{env="k8s"} | trace_id="<32 位>"`、`{env="k8s"} | player_id="<id>"`。
  sidecar 规则这一改会让下一次 `zone-up` 滚动重启 C++ 节点。
- **未部署**:Fluentd / Filebeat / Elasticsearch / Kibana 本项目一个都没有。
- **本地文件只留最近一小段**:业务容器的启动命令里带一个每 5 分钟跑一次的清理循环,把
  `/app/bin/logs/cpp_nodes/*.log` 按时间排序后只留最近 8 个(≈64MiB)—— muduo 每 8MiB 滚一个新文件且**从不删旧文件**。
  `node-logs` 另加 `emptyDir.sizeLimit: 2Gi` 作为远端兜底。要查更早的日志只能去 Loki。
  兜底口径别记错:本机 kind 的 `evictionHard` 是 nodefs/imagefs 0%,`DiskPressure` **永远不会置位**,
  所以盘写满的表现不是"节点级驱逐挑谁",而是 MySQL / Kafka / etcd / Loki 一起 ENOSPC 写失败、存档有损坏风险且不会自愈;
  `sizeLimit` 走的是 kubelet 的 `emptyDirLimitEviction`,与 `DiskPressure` 无关,只驱逐越界的那个 Pod。
  正常情况下清理循环让用量停在几十 MiB,碰不到这道闸。
- **改 sidecar 配置 = 滚动重启 C++ 节点**。pod 模板上带一个 `mmorpg.io/cpp-log-sidecar-config-hash` 注解:
  只改 ConfigMap 不会让跑着的 Alloy 重读配置,而 pod 模板逐字节不变时 `kubectl apply` 是 no-op,所以把配置哈希打进模板。
  代价是改 `-LokiPushUrl` 或改解析规则后,下次 zone-up 会滚动重启 C++ 节点(Agones 侧是 Fleet RollingUpdate 换 GameServer),**要挑时机**。
- **验证到哪一步了**(2026-09-19):本机 kind 集群的临时 namespace 里端到端跑通过一次 ——
  `zone-up -DryRun` 真实产出的 sidecar ConfigMap 与 gate Deployment 原样 apply(只把业务容器镜像换成
  `ubuntu:24.04`、启动命令尾部换成按 muduo 格式写日志的循环),Loki 用本仓 `infra/loki.yaml` 原样部署在同一 namespace:
  Pod `2/2 Running`、info / warn / error 三类条目都查得到、muduo 行时间戳按 +08:00 正确解析、
  `Dropped log messages at ...` 独立成条且 `level=warn`、流标签里确认没有 `filename` 与 `pid`、
  清理循环把 12 个 `.log` 降到 8 个且 sidecar 的 `loki_source_file_files_active_total` 同步降到 8。
  **仍未验证**:没有用真实 C++ 镜像跑过(上面是 `ubuntu:24.04` 假节点写 muduo 格式行);
  **没有在真实 zone / infra namespace 上 apply 过**(只在临时 namespace);
  Agones Fleet 未经真实 Agones 准入校验(本机 kind 没装 Agones controller);
  `tools/scripts/tests/k8s_deploy_contract.tests.ps1` 的契约用例尚未运行。
  完整验证记录见 [grafana-loki-local-logs.md](grafana-loki-local-logs.md) §7。

本地 / Docker Compose 形态(与上面的 k8s 形态无关):

- Docker Compose (local infra): use Docker's built-in log rotation via `deploy/docker-compose.yml` logging config.
- C++ nodes(本地 Windows):muduo 日志经 `Node::AsyncOutput` 写 `bin/logs/cpp_nodes/` 滚动文件;**写控制台那一路只在 Windows 生效**
  (`#ifdef WIN32`),这正是上面"Linux / k8s 容器里业务日志不进 stdout"的根因。
  本地(Windows)由 `cpp_nodes.ps1` 把控制台 stdout/stderr 分别重定向到 `run/logs/cpp_nodes/<实例>.stdout.log / .stderr.log`;
  stdout 是 4096 字节整块缓冲,最新的几十条日志会滞后,排查以 `bin/logs/cpp_nodes/` 下的 muduo 文件为准。
  stderr 里是 gRPC/abseil 和 librdkafka 自己的日志。
- Go services:go-zero `logx` 控制台模式下 info/debug/stat 写 stdout,error/slow 等告警级别写 stderr;本地由 `go_services.ps1` 分别重定向到
  `run/logs/go_services/<实例>.stdout.log / .stderr.log`。
