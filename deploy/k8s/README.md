# K8s One-Click Open-Server

> **2026-10-19 现役邮件/排行**：mail、rank 均使用 `domain-service-secrets` 的独占 SQL DSN 与分用途生产者签名；配置从服务 YAML 整体镜像，非 dev 禁自动迁移。mail CLI 使用 MAIL_PRODUCER_SECRET_ADMIN，后台 Sweep 默认 report_only 并保护资产待办。下文邮件一节的旧 M1 token、MySQL 字段运维记录仅供追溯，不再生成第二套 runtime；实际连接总账以部署输出为准（rank 现役 SQL 池也计入）。
>
> **2026-10-30 玩家存盘**:scene 经 gRPC 直接调 go/db 提交 TiDB 的 `player_store` 表,这是唯一路径,不再走 Redis + Kafka,见「go/db:玩家存盘服务」一节。


This directory contains Kubernetes-only deployment assets for opening game zones.

## Scope

- `single zone`: open one zone (for example, `yesterday` zone).
- `all zones`: open all zones defined in a JSON or YAML config file.
- This flow is Kubernetes-only and does not include Docker Compose or local process startup scripts.

## Ops Runbook

- Day-2 operations and release/rollback steps: `docs/ops/k8s-open-server-runbook.md`.

## Directory Layout

- `manifests/infra/`: infra resources applied per namespace (`etcd`, `redis`, `redis-match-cluster`, `kafka`, `mysql`, `loki`; non-dev profiles add `etcd-id-secondary`, `-HostIdRegistry` adds `etcd-id-registry`). `etcd` is a 3-replica StatefulSet with one PVC per member (see "etcd:3 副本 StatefulSet" below), MVCC 历史压缩用 etcd 内置的自动压缩(见该节「维护」;以前的压缩 CronJob `etcd-compact` 已退役) and `kafka` is a **single-broker** StatefulSet with one PVC (see "Kafka:StatefulSet + PVC" below); `redis` / `mysql` are still single-replica Deployments. `redis-match-cluster` 是 match 私有的 Redis Cluster(StatefulSet + 一次性建群 Job,Job template 落地后不可变,改建群脚本要先删 Job 再 apply)。`loki` 是 C++ 日志 sidecar 的写入目标(Deployment + `loki-data-pvc` 10Gi,retention 7 天),**只在 sidecar 开着且没给 `-LokiPushUrl` 时才随 `infra-up` apply** —— 关了 sidecar 或指向外部 Loki 时它不占集群资源(见 Optional Flags 的 `-NoCppLogSidecar`)。`pod-log-collector`(2026-11-12)是读 `/var/log/pods` 的 Alloy DaemonSet,采 Go / Java 的日志与 C++ 容器的 stdout / stderr,推同一个 Loki,与 sidecar 同开同关,`infra-up` 在全部 infra 清单之后 apply(`docs/ops/grafana-loki-local-logs.md` §6.11)。
- `manifests/go-svc/`: Go micro-service K8s manifests (`db`, `data-service`, `login`, `player-locator`, `scene-manager`, `match`, `trade` + its `trade-migrate` schema Job, `friend` + its `friend-migrate` schema Job). `guild` has no manifest / ConfigMap yet (see "snowflake 缓存目录 / PlayerId 号段 / data_service 全局库" below). trade 见下面「聚宝斋 trade」,friend 见下面「好友 friend」。
- `Dockerfile.go-svc`: multi-stage Dockerfile for building Go service images.
- `zones.sample.json`: sample multi-zone definition file (JSON).
- `zones.sample.yaml`: sample multi-zone definition file (YAML).

## Quick Start

1. Ensure `kubectl` is installed and your kube context works.
2. Stage Linux runtime files under `deploy/k8s/runtime/linux/`.
3. Build and push your C++ node runtime image.
4. Run one of the commands below from repo root.

## Runtime Image Flow

C++ 节点镜像有两条现役路径(2026-09-16 按代码核对;详表与风险见 `deploy/k8s/AGENTS.md`「C++ 节点镜像:两条路径」):

| 路径 | 编译在哪 | 调用方 | 构建入口自带门禁 |
|---|---|---|---|
| `deploy/k8s/Dockerfile.runtime` | 镜像外:Linux 主机 `build_linux.sh` → `k8s-stage-runtime` 拷进 `deploy/k8s/runtime/linux/` | `k8s-build-image` / `k8s-push-image` / `k8s-release-zone` / `k8s-release-all`(`tools/scripts/k8s_image.ps1`,`-DockerfilePath` 默认值)、`publish_images.ps1` 的 cpp 族 | 仅 `release-zone` / `release-all` 构建前跑不可变 tag 校验 + `release_preflight.ps1`;`build-image` / `publish_images.ps1` 不跑 |
| `deploy/k8s/Dockerfile.cpp` | 镜像内全量编译(独立 Protobuf / Abseil / BoringSSL) | `k8s-build-all`、`.github/workflows/cpp-build-ci.yml`(`--target builder` 编节点,`--target tests` 编并跑 C++ gtest,不出生产镜像) | 无(`k8s-build-all` 只构建) |

- 部署侧门禁与镜像出自哪个 Dockerfile **无关**:`k8s_deploy.ps1 -ReleaseProfile staging|prod` 的 `zone-up` / `all-up` / `infra-up` 对任意 `-NodeImage` 都做不可变 tag 校验与 `release_preflight.ps1`。上表只说明构建入口自己多不多查一次。
- 版本化发布(`publish_images.ps1` → `make_release.ps1`,见下方「发布打包」)走 `Dockerfile.runtime`。
- ⚠️ 两条路径的运行层**不等价**。按代码核对到的差异(不保证穷尽):`Dockerfile.cpp` 额外带了 `/usr/local/lib/*.so*` 并跑 `ldconfig`、带了 `data/scene_nav_bin/`、把表文件名转小写、apt 多装 `libssl3t64` 与 `libzstd1`;`Dockerfile.runtime` 与 staging 契约里都没有这些(二进制若动态链接 libssl / libzstd,runtime 路径的镜像会在加载共享库时起不来)。runtime 路径的镜像真实起过一次 scene 之前,不要假定二者可互换。
- Do not use the repository root `Dockerfile` as a K8s image(它是 C++ 开发工具链镜像)。
- Required staging layout is documented in `deploy/k8s/runtime/README.md`. 根 `.dockerignore` 不得排除 `deploy/k8s/runtime/linux/`(`Dockerfile.runtime` 以仓库根为 context COPY 它)。
- Current manifests assume Linux containers. Windows `.exe` outputs under `bin/` are not deployable to this image.

### Preflight Runtime Image

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-image-preflight
```

### Build C++ Nodes

容器内全量编译(`Dockerfile.cpp`,等价于 `k8s-build-all` 的 C++ 段;首次 30–60 分钟):

```bash
# 从仓库根执行 — 产出含 gate + scene + battle 的完整运行镜像
docker build -f deploy/k8s/Dockerfile.cpp -t mmorpg-node:<tag> .
# 只导出分离符号 → ./debug-symbols/symbols/*.debug(symbols 阶段把文件放在 /symbols/ 下,-o 导出整个阶段根目录)
docker build -f deploy/k8s/Dockerfile.cpp --target=symbols -o ./debug-symbols .
```

或在 Linux 主机上直接编译(`Dockerfile.runtime` 路径的前置步骤)。仓库里**没有** `build_grpc_linux.sh`:
`build_linux.sh` 不带 `--skip-deps` 时会先 `git submodule update --init --recursive`,
再跑 `tools/archived/setup_dependencies.sh` 编独立 Protobuf / Abseil / BoringSSL / muduo / librdkafka / yaml-cpp / hiredis / zlib(已装且源码 stamp 未变则跳过)。

```bash
# 产出 bin/{gate,scene,battle};--split-debug 另出 bin/symbols/*.debug(publish_images.ps1 归档用)
bash tools/scripts/build_linux.sh --relwithdebinfo --split-debug
# 内存紧张时限制并行度
bash tools/scripts/build_linux.sh --relwithdebinfo --split-debug --jobs 4
```

### Stage Runtime Files

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-stage-runtime `
  -BinarySourceRoot D:/linux-build/bin `
  -ZoneInfoSource bin/zoneinfo `
  -TableSource generated/tables
```

This copies Linux `gate` / `scene` / `battle` binaries plus local `zoneinfo` and generated tables into `deploy/k8s/runtime/linux`.

### Build Runtime Image

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-build-image `
  -ImageRepository ghcr.io/luyuancpp/mmorpg-node `
  -ImageTag v1
```

### Push Runtime Image

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-push-image `
  -ImageRepository ghcr.io/luyuancpp/mmorpg-node `
  -ImageTag v1
```

### One-Command Release One Zone

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-release-zone `
  -ZoneName yesterday `
  -ZoneId 101 `
  -OpsProfile managed-cloud `
  -ImageRepository ghcr.io/luyuancpp/mmorpg-node `
  -ImageTag v1 `
  -WaitReady
```

## Go Micro-Service Image Flow

Go services use `deploy/k8s/Dockerfile.go-svc` (multi-stage build). Build context is the `go/` directory.
Each service gets its own image: `{registry}/mmorpg-{service}:{tag}`.

| Service | Image Name |
|---------|------------|
| db | `mmorpg-db` |
| data-service | `mmorpg-data-service` |
| login | `mmorpg-login` |
| player-locator | `mmorpg-player-locator` |
| scene-manager | `mmorpg-scene-manager` |
| match | `mmorpg-match` (global pool, deployed by `infra-up`, not per zone) |
| trade | `mmorpg-trade` (global pool, deployed by `infra-up`; the same image also runs the `trade-migrate` Job) |
| payment | `mmorpg-payment`(全局池,由 `infra-up` 部署;同一镜像也跑 `payment-migrate` Job,见「支付 payment」) |

### Build all Go service images

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command go-svc-build-images `
  -GoSvcRegistry ghcr.io/luyuancpp -GoSvcTag v1
```

### Push all Go service images

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command go-svc-push-images `
  -GoSvcRegistry ghcr.io/luyuancpp -GoSvcTag v1
```

### Deploy Go services alongside a zone

Pass `-GoSvcRegistry` to include Go services in zone deployment.
Each service image is derived as `{GoSvcRegistry}/mmorpg-{svc}:{GoSvcTag}`:

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-zone-up `
  -ZoneName yesterday -ZoneId 101 `
  -OpsProfile managed-cloud `
  -NodeImage ghcr.io/luyuancpp/mmorpg-node:latest `
  -GoSvcRegistry ghcr.io/luyuancpp -GoSvcTag v1 `
  -WaitReady
```

Omit `-GoSvcRegistry` or pass `-SkipGoSvc` to deploy only C++ nodes.

## Java Service Image Flow

Java services use `deploy/k8s/Dockerfile.java-svc` (multi-stage build). Build context is the `java/<service>/` directory.

| Service | Image Name |
|---------|------------|
| gateway | `mmorpg-gateway` |
| mall | `mmorpg-mall`(官方商城,全局服务:`infra-up` 同时部署全局 Go 服务时才部署,`zone-up` 不部署,见「商城 mall」) |

### Build Java service image

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command java-svc-build-image `
  -JavaSvcRegistry ghcr.io/luyuancpp -JavaSvcTag v1
```

### Push Java service image

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command java-svc-push-image `
  -JavaSvcRegistry ghcr.io/luyuancpp -JavaSvcTag v1
```

### Deploy Java services alongside a zone

Pass `-JavaSvcRegistry` to include Java services in zone deployment:

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-zone-up `
  -ZoneName yesterday -ZoneId 101 `
  -OpsProfile managed-cloud `
  -NodeImage ghcr.io/luyuancpp/mmorpg-node:latest `
  -GoSvcRegistry ghcr.io/luyuancpp -GoSvcTag v1 `
  -JavaSvcRegistry ghcr.io/luyuancpp -JavaSvcTag v1 `
  -WaitReady
```

Omit `-JavaSvcRegistry` or pass `-SkipJavaSvc` to skip Java service deployment.

### gateway 探针、管理端口与回退口径(2026-10-15,G2b §9 第 7 条;未编译、未测试,待 Gemini 验证)

- **探针打独立管理端口 8082**:`k8s_deploy.ps1` 生成的 `java-svc-gateway-config` 写 `management.server.port: 8082`,
  `manifests/java-svc/gateway.yaml` 的 startup / readiness / liveness 三个探针都打 8082,容器 ports 声明 `8082`(名 `management`)。
  两边由契约测试「Java gateway 探针走独立管理端口」按 DryRun 产物比对,任一处单改都会红。
  原因:探针原先与业务共用 8081 的 Tomcat 线程池,MySQL 慢 / 不可达、Redis 卡住或不限流的端点被刷时业务线程耗尽,
  liveness 跟着超时,两个副本被一起杀,重启时 `ddl-auto: validate` 又要连库。actuator 换到独立连接器与线程池后,这条连锁断开。
  代价:探针不再反映业务端口能否接新连接,业务线程卡死时 liveness 仍是 UP,要靠日志与上游错误率发现。
- **8082 只在集群内、只给 kubelet**:Service `gateway` 只暴露 8081,Ingress 只路由 `/api`。K8s 上 `/actuator/*`(health、info)只在 8082,
  8081 上不再有;排障或核对 `/actuator/info` 的版本号用 `kubectl -n <zone ns> port-forward statefulset/gateway 18082:8082`,
  再 `curl http://127.0.0.1:18082/actuator/health`。仓库目前没有 NetworkPolicy;以后加时要放行 kubelet 到 8082 的探针流量
  (多数 CNI 默认放行本节点发起的流量,以实际 CNI 为准)。以后若开放 `/actuator/prometheus`(G2b §10 第 10 条),抓取端口同样是 8082。
- **本机不受影响**:jar 内 `application.yaml` 刻意不写 `management.server.port`,`start_game.ps1` 与排障文档照旧按 8081 取 `/actuator/health`。
- **回退不要跨这次改动做 `kubectl rollout undo`**:undo 只把 Pod 模板退回(探针回到 8081),ConfigMap 仍把 actuator 放在 8082,
  三个探针全部失败(startupProbe 约 600s 后杀容器)。回退一律用旧 commit 重跑 `k8s_deploy.ps1 zone-up`,ConfigMap 与 Pod 模板同批生成。
  滚动期间旧 Pod 的容器若被重启,可能读到已经同步进卷的新 ConfigMap(8082),而探针仍是旧模板的 8081,这个 Pod 起不来,等滚动把它替换掉即可。
- **相关的两处应用侧改动**(同一条修复):Hikari `connection-timeout: 3000`(取不到连接最多等 3s,原默认 30s;由 ConfigMap 镜像,见下面
  「MySQL 连接总账」);`/api/server-list` 的 zone_config 行改为 1s 短缓存,过期瞬间的并发请求只查一次库,查库失败不缓存。
  `/api/queue-status` 有意不加「先按 zone 目录判断 `zone_id` 是否存在」的前置校验:开区瞬间新 zone 还没进目录快照时会把真实排队玩家判成
  `zone_not_found`;探针已隔离、取连接有 3s 上限之后,刷这个端点只会让碰库的请求回 5xx,不再连带重启。
- **2026-10-16 补注(readiness 同样不再摘流;发现与处置)**:上面「代价」只举了 liveness。readiness 同样打 8082、只看 `readinessState`
  (应用代码不在运行期改它),业务 Tomcat 线程(默认 200)被占满或业务代码死锁时,这个副本仍是 Ready:不会被摘出 Service 的 Endpoints,
  继续分到约一半请求;PDB(minAvailable 1)也照样算它健康,drain 节点时可能先驱逐正常的那个副本。改动前 readiness 在 8081 上
  (默认 timeout 1s、period 10s、failureThreshold 3)约 30s 就会把它摘流。上面说的「上游错误率」目前没有落地手段:gateway 的 actuator
  只暴露 health、info,没有导出指标(开放 `/actuator/prometheus` 需新增 micrometer 依赖,见 G2b §10 第 10 条),仓库里也没有 gateway
  或 Ingress 的错误率告警,现阶段只能人工看日志和客户端 / Ingress 侧报错。处置:只有单个副本卡住、另一副本正常且 MySQL 可达时,用
  `kubectl -n <zone ns> delete pod <卡住的 Pod>` 让 Deployment 重建(直接 delete 不经 PDB);MySQL 本身不可达、两个副本都慢时不要删 Pod,
  新 Pod 启动时 `ddl-auto: validate` 要连库,会进 CrashLoopBackOff,正是本改动要断开的连锁。
  另外,上面「刷这个端点只会让碰库的请求回 5xx」偏乐观:业务线程池是所有端点共用的。MySQL 不可达(取不到连接)时每个碰库请求占线程约 3s,
  碰库请求超过约 200/3≈67 次/s 就能占满一个副本;MySQL 正常时阈值是 5 条连接的池吞吐;queue-status 还要调 login 的 gRPC
  (`login.grpc.timeout-ms: 3000`、`retry: 1`)。占满后同一副本上不碰库的请求也会排队变慢或超时,只是不再连带重启。
- **2026-10-16 补注(server-list 等待方上限;JDBC 读超时缺口;回滚清单未同步)**:
  - `/api/server-list` 的合并查库落码时等待方用无上限的 `join()`:查库方一旦挂在已取到的连接上(半开 TCP、zone_config 上的 MDL 排队),
    过期后到达的全部请求都会无限期挂在同一个 future 上,线程占用随挂住时长无界增长,而探针在 8082 上照样是绿的。已改为等待方最多等
    3000ms(与 `connection-timeout` 同口径)后回 5xx。这只在「取不到连接」时恢复了改动前「最多等 3s 回 5xx」的语义:查库方挂在
    已取到的连接上时,在途查库只有它自己能摘,这个副本上后到的全部 server-list 请求都会等满 3s 回 5xx,直到那条套接字自己断开
    (半开 TCP 按内核重传约 15 分钟,在等回包时按 keepalive 约 2 小时)。改动前这种单连接故障只拖住拿到那条连接的请求,合并查库把它
    放大成整个副本的 server-list 不可用;概率低(查库方恰好在查询中途遇到连接异常),根治靠下面的 JDBC 读超时。
    (2026-10-16 续)已补:gateway 的 JDBC URL 带 `connectTimeout=3000&socketTimeout=10000`(jar 内 `application.yaml` 为单一真相,
    `k8s_deploy.ps1` 从它的查询串镜像进 `java-svc-gateway-config`,缺项即生成失败,契约测试钉住两边一致;取值与 Java 版
    game-gateway 相同)。查库方挂住最多约 10s 即失败、摘掉在途查询,上面的不可用窗口收到约 10s。代价:管理接口的写在行锁 / MDL
    上等超过 10s 会以通信异常回 5xx。`/api/assign-gate`、`/api/queue-status` 的准入缓存等待方(`AssignGateService.awaitAdmission`)
    也已改为最多等 3000ms,到点 fail-closed 回 500 `zone_admission_unavailable`。
  - `connection-timeout` 只限取连接。两份 JDBC URL(jar 内 `application.yaml` 与 `k8s_deploy.ps1` 生成的 `java-svc-gateway-config`)都没配
    `socketTimeout`、也没配查询超时,已取到连接后的查询本身没有上限,查库方仍可能占住 1 个线程与 1 条连接,登记为后续。
    `/api/assign-gate` 的准入缓存等待方(`AssignGateService.awaitAdmission`)仍是无上限 `join()`(改动前就有,G2b §9 第 7 条已记),本次未改。
  - gateway 的上一个 revision 早于 2026-10-15 探针改端口时,不做 `rollout undo`,用旧 commit 重跑 `k8s_deploy.ps1 zone-up`。
    [docs/ops/release-checklist.md](../../docs/ops/release-checklist.md) §4「快速回滚单个 Deployment」与附录 E.2 第 3 级已于 2026-10-16
    追加这条 gateway 例外,并注明 E.2 里的 `deploy/gateway-node -n mmorpg` 是 2026-05 的旧名(当前是 StatefulSet `gateway`,位于各 zone namespace)。

## 发布打包(版本库外制品 + release manifest)

标准与分批方案见 [docs/design/release-packaging-standard-20260914.md](../../docs/design/release-packaging-standard-20260914.md),
发布步骤清单见 [docs/ops/release-checklist.md](../../docs/ops/release-checklist.md)。本节只列入口与约定。

- **制品根**:环境变量 `MMORPG_ARTIFACT_ROOT`,缺省 `<仓库父目录>/artifacts`,**不在仓库内**。布局:
  `{snapshots|releases}/images/<版本>/{images/*.tar, images-manifest.json, build-info.json, symbols/*.debug, sha256sums.txt}`、
  `{snapshots|releases}/images/latest.json`、`releases/manifests/<vX.Y.Z>.{json,md}`。
  版本目录已存在即拒绝覆盖(不可变),先写 `.tmp-*` 再整目录 rename(原子);快照轨目录名 `g<sha12>`,发布轨 `vX.Y.Z`。
- **镜像 tag 与版本**:给 `-Version vX.Y.Z`(或 `MMORPG_RELEASE_VERSION`)时 tag = `vX.Y.Z-<sha12>`,否则 `<sha12>`;
  发布轨拒绝脏树。所有运行镜像带 OCI label(`org.opencontainers.image.{version,revision,created,source,title}`)
  与 `/app/BUILD_INFO`;`publish_images.ps1` 核对 `org.opencontainers.image.revision` == 当前 commit,不符即拒绝。
  出事时 `kubectl exec <pod> -- cat /app/BUILD_INFO` 确认 Pod 实际跑的提交。
- **每个镜像单独 `docker save`**:规避"两个镜像层链完全相同时批量 save 丢一个"的坑;`import_images.ps1` 逐个 load 后核对镜像 ID。
- **发布集合只有 cpp / go / java 三族**(`-Families`);`Dockerfile.robot` / `Dockerfile.sandbox-mock` 是测试工具镜像,不进制品目录。
  cpp 族走 `k8s_image.ps1`(`Dockerfile.runtime`),打包前先在 Linux 主机 `build_linux.sh --relwithdebinfo --split-debug` + `k8s-stage-runtime`。
- **推 registry 是受限操作**(AGENTS §9):只推用户明确指定的 dev registry,AI 不执行 push;推送后用 `-DigestsOut` 记录 digest 再交给 `make_release.ps1`。

```powershell
# 快照轨(工作树必须干净):构建三族镜像 → 逐个 docker save → snapshots/images/g<sha12>/
pwsh -File tools/scripts/publish_images.ps1

# 发布轨:版本号注入镜像 → releases/images/v1.2.3/
# -Registry 填最终要推送的 registry 前缀:镜像 ref(含 images-manifest.json 里的 ref)按它命名,下面推送时才对得上;
# 不填则出包与推送都用各镜像脚本默认的 ghcr.io/luyuancpp(与 docs/ops/release-checklist.md §2.1 ③ 一致)。
pwsh -File tools/scripts/publish_images.ps1 -Version v1.2.3 -Registry <registry>
# CI 重跑幂等:-SkipBuild 只收集已按当前提交构建好的镜像(-Registry 必须与构建时相同,否则按另一个前缀找镜像);
# -SkipIfExists 在同一提交的版本目录已存在时 exit 0
pwsh -File tools/scripts/publish_images.ps1 -Version v1.2.3 -Registry <registry> -SkipBuild -SkipIfExists
# 本机没有 Linux staging 时只发 Go 与 Java(快照轨同理,去掉 -Version / -Registry)
pwsh -File tools/scripts/publish_images.ps1 -Version v1.2.3 -Registry <registry> -Families go,java

# (可选)推送并把 digest 合并写进同一个 JSON。约束:
#  - <registry> 与出包时的 -Registry 完全一致(cpp 族对应 -ImageRepository <registry>/mmorpg-node):
#    push 只推本地已有的同名 ref、不重新打 tag;make_release.ps1 要求 digest 记录与 manifest 的 ref 逐一对应;
#  - 在同一提交的干净检出上执行,只推出包时实际发布了的镜像族;
#  - 记录文件放仓库外:放在仓库内就是未跟踪文件,git status 变脏,下一条带 -Version 的命令会以"不接受脏工作树"拒绝。
$digests = Join-Path (Split-Path $PWD.Path -Parent) 'image-digests-v1.2.3.json'   # 当前目录 = 仓库根
pwsh -File tools/scripts/k8s_image.ps1      -Command push-image -ImageRepository <registry>/mmorpg-node -Version v1.2.3 -DigestsOut $digests
pwsh -File tools/scripts/go_svc_image.ps1   -Command push-all   -Registry <registry> -Version v1.2.3 -DigestsOut $digests
pwsh -File tools/scripts/java_svc_image.ps1 -Command push       -Registry <registry> -Version v1.2.3 -DigestsOut $digests

# release manifest:CHANGELOG.md 必须有 "## [1.2.3]" 段 → releases/manifests/v1.2.3.md 与 .json(.json 最后落,是"已发布"哨兵)
# 纯离线交付、没推 registry 时省略 -ImageDigestsFile
pwsh -File tools/scripts/make_release.ps1 -Version v1.2.3 -ImageDigestsFile $digests

# 目标机:先校验再落地(缺省 deploy/offline-images/v1.2.3,不入库,根 .dockerignore 已排除)→ 离线导入
pwsh -File tools/scripts/fetch_images.ps1 -Channel release -Version v1.2.3
pwsh -File tools/scripts/import_images.ps1 -Dir deploy/offline-images/v1.2.3

# 快照清理:默认 dry-run,加 -Force 才删;releases/ 永不触碰
pwsh -File tools/scripts/artifacts_retention.ps1 -KeepLast 10
```

## Ops Recommendation

- Config format: prefer YAML for daily operations. It is the normal Kubernetes ops format and easier to review during change windows.
- Keep JSON only for tool interoperability or automated generators.
- External gate exposure:
  - Managed cloud K8s: prefer `-GateServiceType LoadBalancer`.
  - Self-hosted / bare metal K8s: prefer `-GateServiceType NodePort` behind an external L4 load balancer.
  - Exposing the Service is only half of it, and the missing half is **not** in this script: clients never learn gate's address from the Service. `login` reads gate's etcd-registered endpoint — the cluster-internal `POD_IP` — and hands it to the client verbatim (`go/login/internal/svc/servicecontext.go`, `CandidatesForZone`). Until `login` is taught to translate `node_id` to an externally reachable address, external clients cannot connect no matter how the Service is configured. The deploy script warns on any non-`ClusterIP` setting for this reason.
  - The gate process deliberately does not try to discover its own external address. It binds `0.0.0.0` and registers its pod identity; deciding what the outside world should dial is the job of whoever hands the address out.
  - **(2026-09-29 更正:上面两条已被集群外入口 D76–D93 取代,原文保留作历史)** 最终没有采用"login 按 `node_id` 翻译地址"(D76 否决的方案④),而是**进程自报客户端可达地址**:`-ClientEntryMode external` 下 gate / battle 在发布 etcd 之前把 `NodeInfo.client_endpoint`(`proto/common/base/common.proto:33`)填好,login / scene_manager / battle 三个出口按同一规则选地址(Go `go/shared/clientendpoint/select.go:41` `Select`,C++ `client_endpoint::ClientFacing`)。`endpoint` 仍是集群内身份,只在 `podip` 模式下被当成客户端地址下发 —— 所以**上面那段"Service 怎么配都连不上"的结论对默认的 `podip` 仍然成立**,集群外玩家必须用 external。external 下 gate 是 StatefulSet + 每序号 Service `gate-<i>`,见下方 Optional Flags「集群外客户端入口」与 `docs/design/k8s_gate_exposure_guidance.md`;权威设计见 `docs/design/k8s-client-entry.md`(D76–D93、「运维手册」、「kind 端到端验证」)。**未上集群验证**,待 Gemini / 用户按 kind 端到端验收。
- Do not treat `LoadBalancer` as the universal default. If the cluster does not have a mature, production-grade LB implementation, `NodePort` plus an external L4 balancer is usually the more stable choice.
- Internal-only services should stay inside the cluster and do not need external exposure.
- Stability baseline per zone: `centre=1`, `gate=2`, `scene=4`.
- C++ 节点主容器的 `resources.requests`(2026-11-26,未运行;gate 准入设计 P1-5,一张表在 `k8s_deploy.ps1` 的 `Get-CppNodeResourceRequests`):
  - staging / prod:gate、battle 每个 `1` 核 / `512Mi`,scene 每个 `1` 核 / `1Gi`。按上面的基线,一个 zone 的调度请求是 6 核 / 5Gi,另加 battle 池每台 1 核 / 512Mi。
  - dev:`100m` / `128Mi`(scene `256Mi`),只为让主容器有自己的 request,kind 这类单节点集群放得下。
  - 都不配 limits:cpu limit 的 CFS 限流会打出单线程 loop 的毛刺;memory limit 要先实测「连接上限 × 每连接输出缓冲高水位」。节点池按 requests 规划,
    请求放不下时 Pod 停在 Pending,不会挤占已在跑的节点。
- gate、battle 的 Pod 级 safe sysctl(2026-11-26,未运行;gate 准入设计 P1-5,取值只在 `tools/scripts/lib/k8s_client_entry.ps1` 的 `Get-ClientFacingPodSysctlsYaml`,四套模板都写,scene 不写):
  - `net.ipv4.tcp_keepalive_time` / `_intvl` / `_probes` = `120` / `10` / `6`:真死的对端约 3 分钟回收(内核缺省约 2 小时 11 分)。
  - `net.ipv4.tcp_rmem` = `4096 131072 524288`、`net.ipv4.tcp_wmem` = `4096 16384 524288`:只把单连接收发缓冲上限压到 512KB(内核缺省 6MB / 4MB)。
  - **集群要求**:Kubernetes ≥ 1.32(keepalive 三项 1.29 起、收发缓冲两项 1.32 起才算 safe sysctl),节点内核 ≥ 4.15。本仓钉的 Agones 1.58 只支持 1.33~1.35,装得上 Agones 的集群都满足。
    不满足时 kubelet 以 `SysctlForbidden` 拒收 Pod(Pod 停在 Failed,gate / battle 起不来);namespace 若开了 Pod Security `baseline` 且把 `enforce-version` 钉在 1.32 以前,同样拒收。
    核对:`kubectl version` 的 Server Version;`kubectl get nodes -o wide` 的 KERNEL-VERSION。上线后的集群不用改节点或 kubelet 参数。
  - `-ClientEntryMode external` 下 gate 是 OnDelete 的 StatefulSet:已在跑的 gate Pod 要按 `k8s_gate_drain.ps1` 逐台排空删 Pod 才换上新值;Deployment 形态的 gate 与 battle 随下次发布滚动。
- 日志采集的常驻开销(默认开着 sidecar 时要算进容量):
  - 每个 C++ Pod 多一个 sidecar 容器,`requests` `20m` / `64Mi`、`limits` `256Mi`。按上面那条基线,一个 zone 是 `gate=2` + `scene=4` 共 6 份,再加不分 zone 的 battle 池。
    - "6 份"只对**默认编排 + legacy 单 scene 池**成立(`-SceneOrchestrator deployment` + `-SceneReplicas`)。`-SceneOrchestrator agones` 下 scene 那部分按 **Fleet 当前副本数**算(开了 `-AgonesAutoscale` 还会随房间容量上下浮动,不是一个固定数);scene 角色拆分档(`-SceneWorldReplicas` / `-SceneInstanceReplicas`,见 `docs/ops/scene-node-role-split.md`)会把 scene 拆成 `scene-world` + `scene-instance` 两个池,份数按两池之和算。
  - infra 侧多一个 Loki,`requests` `100m` / `256Mi`、`limits` `1Gi`,外挂 `10Gi` PVC。
  - 每个节点多一个容器日志 DaemonSet 的 Pod(`pod-log-collector`),`requests` `50m` / `128Mi`、`limits` `512Mi`,与 zone 数无关。
  - 资源紧张时两条路:`-NoCppLogSidecar` 整个关掉(代价是集群里的日志全都无人采集,sidecar 与 DaemonSet 一起关),或 `-LokiPushUrl` 指向集群外已有的 Loki(此时 `infra-up` 不再部署集群内 Loki,只剩 sidecar 与 DaemonSet 的开销)。
- You can encode this choice directly with `-OpsProfile managed-cloud` or `-OpsProfile bare-metal`.

### Open One Zone

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-zone-up `
  -ZoneName yesterday `
  -ZoneId 101 `
  -OpsProfile managed-cloud `
  -WaitReady `
  -NodeImage ghcr.io/luyuancpp/mmorpg-node:latest
```

### Check One Zone

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-zone-status -ZoneName yesterday
```

### Close One Zone

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-zone-down -ZoneName yesterday
```

## Open All Zones (One-Click)

1. Copy either `deploy/k8s/zones.sample.json` to `deploy/k8s/zones.json`, or
  `deploy/k8s/zones.sample.yaml` to `deploy/k8s/zones.yaml`.
2. Edit zone names, IDs, and replica counts.
3. Run:

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-all-up `
  -ZonesConfigPath deploy/k8s/zones.yaml `
  -OpsProfile managed-cloud `
  -NodeImage ghcr.io/luyuancpp/mmorpg-node:latest
```

### Check All Zones

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-all-status -ZonesConfigPath deploy/k8s/zones.yaml
```

### Close All Zones

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-all-down -ZonesConfigPath deploy/k8s/zones.yaml
```

## Runtime Behavior

- Namespace naming: `<NamespacePrefix>-<ZoneName>` (default prefix is `mmorpg-zone`).
- Node config (`base_deploy_config.yaml`, `game_config.yaml`) is generated into a `ConfigMap` per zone.
- **C++ 节点日志级别**:node-config / battle-node-config 的 `LogLevel` 从 `bin/etc/base_deploy_config.yaml` 镜像(2026-10-22 起;默认 2 = INFO,此前写死 1 = DEBUG),只在进程启动时读。Pod 模板不带整份 node-config 的哈希,只改 ConfigMap 不会滚动,要手动重启;Agones 编排的 scene / battle 要让 Fleet 换一批 GameServer。调级方法和发布预检为什么拒绝 1,见[演练手册](../../docs/ops/cross-zone-failure-test-runbook.md) §3.1 第 7 条。
- `ClusterId` (from `-ClusterId`, default `0`) is written into that ConfigMap's `base_deploy_config.yaml` and into the `scene-manager` Go ConfigMap (`login`, `guild` and `match` mint their ids from the id issuer and no longer carry it). It is the high 5 bits of the snowflake worker field (`docs/design/node-id-overhaul-plan-20260908.md` §5): one value per Kubernetes cluster, set once by ops, never per zone.
- Node pods use:
  - `POD_IP` from Kubernetes Downward API.
  - `RPC_PORT`/`NODE_PORT` env vars (fixed per role: gate `18000`, scene `20000`). The value must fall inside the engine's per-role TCP range — gate `10000-19999`, everything else `20000-35535` — since the gRPC port is derived as TCP+30000. A node now refuses to start (retrying, nothing published to etcd) if the requested port is taken, rather than silently picking a different one.
  - `GRPC_SERVER_MAX_POLLERS` **已退役**(`docs/design/grpc-muduo-transport.md` §15.11):第 4 批起 scene / battle 的 gRPC 服务端跑在节点 EventLoop 上(muduo + nghttp2),没有 poller 线程,进程不再读这个变量(设了只打一行 WARN)。Deployment、Fleet 与客户端入口生成器都不再注入它。并发上限改由服务端内建:每连接 `MAX_CONCURRENT_STREAMS=256`、全节点在途 1024,超限回 `RESOURCE_EXHAUSTED`。
  - scene / battle 的 readinessProbe 探 gRPC 口(TCP+30000):新服务端对不发 HTTP/2 preface 的探针连接静默处理(不写字节、只打 DEBUG、计 `closed_before_preface`);停机排空期间监听已关,探针失败属预期。
- **C++ 业务日志不在容器 stdout**:Linux 下 muduo 的 `LogToConsole` 那一句包在 `#ifdef WIN32` 里,业务日志只落 `/app/bin/logs/cpp_nodes/<节点>.*.log`。`kubectl logs` 对 gate / scene / battle 只看得到启动行和 gRPC / librdkafka 写在 stderr 上的东西 —— 查不到业务日志不是没打,是采集口不同。默认的 Alloy sidecar 正是为此读文件送 Loki(见 Optional Flags 的 `-NoCppLogSidecar`)。
  - 这个目录**不会无限长**:muduo 每 8MiB 滚一个新文件且从不删旧文件,所以业务容器的启动命令里带了一个每 5 分钟跑一次的清理循环,按时间只留最近 8 个 `.log`(≈64MiB);`node-logs` 这个 emptyDir 另有 `sizeLimit: 2Gi` 作远端兜底。`kubectl exec` 进去只看得到最近这几个文件,更早的要去 Loki 查。
  - **采不到的东西**:容器 stdout 上的 gRPC / librdkafka stderr,以及崩溃现场文本(glibc 断言、`terminate called`、abort 栈)——它们只在 `kubectl logs` 里,Pod 一重建就没了。Loki 里的 `level="fatal"` 只覆盖代码里显式 `LOG_FATAL` 的分支。
- A `gate-entry` Service is created per zone namespace for external TCP access.
  **(2026-09-29 更正,D90)** 上面这句已不成立:单一 `gate-entry` 只在 `-ClientEntryMode podip` **且 gate 副本数恰为 1** 时生成
  (`tools/scripts/lib/k8s_client_entry.ps1:509` `Test-GateEntryServiceWanted`,`tools/scripts/k8s_deploy.ps1:4994-4999`)。
  原因:login 签的票据绑 `gate_node_id`,gate 不符即以 `token_gate_node_mismatch` 断开(`cpp/nodes/gate/handler/rpc/client_message_processor.cpp:1052-1057`),
  副本数 ≥2 时 Service 随机分流,约一半票据会被拒。其余情形(podip 多副本、external)不生成,并在删旧形态时清掉残留
  (`lib/k8s_client_entry.ps1:1894-1895`、`:1908-1910`)。而且 podip 下 login 下发的是 PodIP,`gate-entry` 本身并不能让集群外客户端连上;
  集群外入口一律走 external 的每序号 Service `gate-<i>`。`gate-entry` 的 spec 也没有 `externalTrafficPolicy`(`k8s_deploy.ps1:2405-2424`,默认 Cluster,会 SNAT)。

## Optional Flags

- `-SkipInfra`: deploy only node workloads。跳过的是**整个基础设施阶段**(`Apply-Infra`),不只是最早那三个:`etcd` / `redis` / `redis-match-cluster` / `kafka` / `mysql`,加上**条件部署**的 `loki`(只在日志 sidecar 开着且没给 `-LokiPushUrl` 时才会 apply),以及 `kafka-topic-init` Job、不分 zone 的 battle 池和全局池服务(`match` / `trade`)。只对 `all-up` / `all-down` 有意义(`zone-up` 本来就不碰 infra)。**代价**:跳过 infra = 集群内 Loki 不会被部署,而 C++ Pod 上的日志 sidecar 照装不误 —— 于是 sidecar 有配置却没有推送目标,见下面 `-LokiPushUrl` 后面那条"半配置状态"。
- `-ClusterId`: deployment-level cluster number, `0..31`, default `0`. Becomes the `cluster` segment of every snowflake id minted in this cluster, so `infra-up` and every `zone-up` / `all-up` against the same cluster must pass the same value (the script reads one parameter for both paths; `zones.json` deliberately has no per-zone override). Leave it at `0` unless you are standing up a second, independent cluster that must never collide with the first. Only `tools/scripts/k8s_deploy.ps1` accepts it today; `dev_tools.ps1`'s `k8s-*` wrappers do not forward it yet.
- `-DryRun`: print kubectl commands without applying.
- `-WaitReady`: wait for `centre` / `gate` / `scene` deployments to roll out. On `infra-up` / `all-up` it also waits for the `etcd` StatefulSet to reach quorum before the global `match` service is applied, and then for the `kafka-topic-init` Job to complete, so the audit topics exist with their contracted partition counts before any zone is applied (see "Kafka 审计 topic 预建" below). `infra-kafka-topics -WaitReady` waits for the same Job. For the global `trade` service on the `dev` profile it also waits for `deploy/mysql` and then for the `trade-migrate` Job to reach Complete before the `trade` Deployment is applied; a Failed Job (or a timeout) aborts the release. On `staging` / `prod` that migrate-Job gate always runs, with or without `-WaitReady` (port-decisions D-14 item 4; see "聚宝斋 trade" below).
- `-WaitTimeoutSeconds`: rollout wait timeout per deployment (default `180`). It is also the base budget of the two `trade-migrate` waits: the pre-delete check that waits for a previous in-flight Job to finish (runs on every profile and waits until the Job has a completion/failure condition and every Pod owned by its UID is Succeeded or Failed; terminating Pods and unknown/query-failure states never permit deletion), and the poll of the new Job for Complete / Failed (always on `staging` / `prod`, on `dev` only with `-WaitReady`). Each of those two waits uses `max(-WaitTimeoutSeconds, 300)` (`$GoSvcMigrateJobMinWaitSeconds` in the script), because a normal migrate Pod needs scheduling + image pull + the `wait-mysql` initContainer (up to 150 + 8 s) + the migration itself. The `deploy/mysql` rollout wait in front of the Job still uses `-WaitTimeoutSeconds` alone, so for the first `infra-up` on a fresh cluster pass a larger value (e.g. `600`); otherwise a slow MySQL pull / initdb is reported as a timeout and the release stops (re-running the same command resumes: an in-flight Job is waited on, never deleted).
- `-KubeContext`: pass an explicit kube context.
- `-KubeConfig`: pass an explicit kubeconfig path.
- `-NamespacePrefix`: change namespace prefix.
- `-CentreReplicas`, `-GateReplicas`, `-SceneReplicas`: per-zone replica overrides for `k8s-zone-up`.
- `-GrpcServerMaxPollers`:**已退役**,默认 `0`。只为兼容旧命令保留:传入大于 `0` 的值只打一条 `Write-Warning`,取值被忽略,任何清单都不再写 `GRPC_SERVER_MAX_POLLERS`(原因见上面 Runtime Behavior)。
- `-NodeOpenFileLimitMode`(2026-10-22 补登记,已落码、未验证;权威口径是 `tools/scripts/k8s_deploy.ps1` 的参数注释):B0-4 的运维豁免开关,写进 C++ 进程读的环境变量 `NODE_OPEN_FILE_LIMIT_MODE`。
  - 留空(默认)= 不写,进程按 `enforce`:nofile 软限抬到硬限后仍低于需求就拒启。只收小写 `enforce` / `warn`,大写或拼错在入口就拒。
  - 写进本次部署的全部 C++ 工作负载:`zone-up` 的 gate(Deployment / external StatefulSet)与 scene(Deployment / Agones Fleet),`infra-up` 的 battle(Deployment / hostPort / Agones Fleet)。
  - `warn` 只作短时应急,每次部署打一条 `Write-Warning`;代价与首选做法(调低准入上限)见下文「C++ 节点的文件描述符上限」与 runbook §3.1。
  - **不粘滞**:脚本不从集群读回旧值,以 `warn` 运行的环境下一次部署不传就落回 `enforce`。external gate 是 OnDelete,模板改了还要按 `k8s_gate_drain.ps1` 逐台换 Pod。
  - `dev_tools.ps1` / `k8s_image.ps1` **尚未透传**,要直接调 `k8s_deploy.ps1`。
    - (2026-10-22 更正,已落码、未验证)两个包装入口已透传同名参数 `-NodeOpenFileLimitMode`:`dev_tools.ps1` 的 `k8s-infra-up` / `k8s-zone-up` / `k8s-all-up`、`k8s-release-*`(经 `k8s_image.ps1`),以及直接调 `k8s_image.ps1`。写法同 `-GateRouterMode`:包装层默认留空 = 不透传,默认值只在 `k8s_deploy.ps1` 一处;包装层同样只收小写,大写或拼错在包装入口就拒。
- `-GateServiceType`: `ClusterIP`, `NodePort`, or `LoadBalancer`.
- `-GateServicePort`: external gate service port.
- `-OpsProfile`: `managed-cloud`, `bare-metal`, or `custom`.
- With `-OpsProfile custom`, the baseline default is `-GateServiceType NodePort` unless overridden.
- `-GoSvcRegistry`: Docker registry for Go micro-services (e.g. `ghcr.io/luyuancpp`). If not set, Go services are skipped.
- `-GoSvcTag`: Image tag for Go service images (default: `latest`).
- `-SkipGoSvc`: explicitly skip Go service deployment even if `-GoSvcRegistry` is set.
- `-PaymentConfigPath`: 支付服务的渠道配置文件,只含顶层 `Payment:` 一段,不放密钥值。只在部署全局 Go 服务的 `infra-up` / `all-up` 上有效,`zone-up` 带上它会被拒绝。不粘滞:不给就回到缺省段(dev 只开 devpay,staging / prod 不开渠道)。见下文「支付 payment」。
- `-SqlSchemaOnly`: `zone-up` / `all-up` 只跑迁移 Job,不起写者进程,全新集群拿 generation 用,顺序见[开服手册](../../docs/ops/k8s-open-server-runbook.md) §5。不粘滞。
- `-SqlWriterReaperImage`: 写者 Pod 回收 CronJob 的镜像,默认官方 `registry.k8s.io/kubectl`,版本钉死。这个镜像没有 shell,清单只用 `/go-runner` 和 `/bin/kubectl`,换版本或换镜像之前先核这两个路径,以及 `kubectl delete` 的输出还带不带 namespace。
- `-NoCppLogSidecar`: turn the C++ log sidecar off. 默认是**开着**的:每个 C++ Pod(`gate` / `scene` / `battle`,普通 Deployment 与 Agones Fleet 两条路径一样)以 k8s 原生 sidecar 形态多带一个 Alloy 容器 —— 放在 `initContainers` 里并带 `restartPolicy: Always`,只读共享业务容器的 `node-logs` 卷,直接读 `/app/bin/logs/cpp_nodes/*.log` 推 Loki,全程不经过 stdout(为什么必须读文件见 Runtime Behavior 里 C++ 日志那一条)。选原生 sidecar 而不是普通容器,是因为 Agones 给 GameServer Pod 写死 `restartPolicy: Never`(普通容器形态下 sidecar 一 OOM 就永远停着,而 Agones 的健康检查只看游戏容器、不会把 GameServer 置 Unhealthy,日志会在这个 Pod 的余生里静默断流),以及 Pod 终止时 kubelet 会等业务容器退完再停原生 sidecar(scene 那 60 秒 drain 里写的存档 / 踢人日志才追得完)。关掉它就回到"C++ 业务日志无人采集",只给"集群里没有 Loki 也不打算部署"的场景用;`infra-up` 同时不再部署容器日志 DaemonSet `pod-log-collector`(Go / Java 的日志与 C++ 容器的 stdout / stderr 也没人采)。
- `-CppLogSidecarImage`: sidecar 镜像,默认 `grafana/alloy:v1.10.0`。**版本钉死是有原因的**:`v1.19.2` 的 `loki.source.file` 有读取位置回归(重启后几乎整文件重读),升级前先跑 `docs/ops/grafana-loki-local-logs.md` §5.3 的读取位置自检。
- `-LokiPushUrl`: sidecar 与容器日志 DaemonSet 的推送地址。留空(默认)= 写 infra namespace 里的 Loki,即 `http://loki.<InfraNamespace>:3100/loki/api/v1/push`(`manifests/infra/loki.yaml`,3 副本时 `loki-ha.yaml`,Service 同名;也只有这种情况 `infra-up` 才部署它);指向集群外 / 已有的 Loki 时写完整 push 地址,例如 `http://loki.observability:3100/loki/api/v1/push`。地址原样写进两份 ConfigMap,**不许带凭据**(`http://用户:口令@...`),也不许有引号、反斜杠、空白,写路径入口拒绝。DaemonSet 有自己的配置指纹,改地址后下一次 `infra-up` 滚动它,不碰业务 Pod。**改它要挑时机**:Alloy 的配置正文哈希以 `mmorpg.io/cpp-log-sidecar-config-hash` 注解打进 pod 模板(只改 ConfigMap 不会让跑着的 Alloy 重读配置,而模板不变时 `kubectl apply` 是 no-op),所以改推送地址或改解析规则 = 下次 `zone-up` 滚动重启该 zone 的 C++ 节点,Agones 侧是 Fleet RollingUpdate 换 GameServer。**别漏了 battle**:battle 是不分 zone 的全局池,由 `Apply-Infra` → `Apply-BattlePool` 部署在 infra namespace(连它那份 sidecar ConfigMap 也建在 infra namespace),`zone-up` 根本不碰它 —— 它要等下一次 `infra-up` / `all-up` 才跟着滚。
- 上面三个参数 `dev_tools.ps1` 与 `k8s_image.ps1` 都已透传(与 `-ClusterId` 不同,不必绕开包装脚本直接调 `k8s_deploy.ps1`)。两个字符串参数在包装脚本里默认留空 = **不覆盖**,不会把空的 `image:` 渲染进清单;镜像默认版本这个事实源只存在于 `tools/scripts/k8s_deploy.ps1` 一处。
- **"sidecar 装上了但推无可推"这个半配置状态要知道**:集群内 Loki 只随 `infra-up` 部署,所以只跑 `zone-up`、跑 `all-up -SkipInfra`、或在存量集群上直接升级这三种走法,都会得到"每个 C++ Pod 里 sidecar 跑得好好的、推送目标压根不存在"的组合。脚本对此**只做只读探测、不阻断**:用默认 Loki(没给 `-LokiPushUrl`)时跑一次 `kubectl -n <InfraNamespace> get svc loki --ignore-not-found`,查不到就 `Write-Warning` 提示去跑 `infra-up` / 给 `-LokiPushUrl` / 用 `-NoCppLogSidecar`,然后照常 apply;`-DryRun` 下整段跳过,`-LokiPushUrl` 指向集群外 Loki 时无从判断也不探。表现是**部署全绿、一条 C++ 日志都查不到**(Alloy 的推送失败只写在它自己的 stdout 里,脚本不会失败)。处置见 `docs/ops/grafana-loki-local-logs.md` §6。
- `-GateRouterMode`(2026-09-29 补登记;权威口径是 `tools/scripts/k8s_deploy.ps1:140-164` 的参数注释,决策 turn-based §22 D75 / port-decisions D-12 修订):
  gate 的客户端 RPC 路由模式,只写进 gate 的环境变量 `GATE_CLIENT_RPC_ROUTER`。**K8s 默认 `"1"`**(路由模式:gate 只连 `client-rpc-router`,
  chat / friend / trade 等只承诺路由模式的服务经它可达);`"0"` = 旧的逐服务直连,只作回退。只收 `"0"` / `"1"`,拼错在入口就拒。
  C++ 进程默认值(`cpp/nodes/gate/gate_router_mode.h`,未设即直连)与 `gate_security_test` 的默认值断言一字不改,翻转只落在部署层。
  两种模式下战斗都只走客户端 ↔ battle 直连,gate 不中继战斗(turn-based §22 D66),本开关与战斗无关。
  - **前置**:路由模式下 gate 的依赖门等 ClientRpcRouter + Scene(不再是 Login)。`infra-up` 必须已把 `client-rpc-router` 部署就绪 ——
    不带 `-SkipGoSvc`、给了 `-GoSvcRegistry`;否则 zone-up 之后 gate 卡在依赖门,登录 / 匹配 / 聊天全部 `no_target`。
    **脚本没有运行时拦截**,只有参数注释。`k8s_image.ps1` 的 `release-zone` / `release-all` 从不传 `-GoSvcRegistry`、不部署任何 Go 服务,
    全新集群只走发布路径时同样会卡住 —— 先跑一次带 Go 服务的 `infra-up`。
  - **回退 `"0"` 的后果**:chat / friend / trade 及所有只承诺路由模式的服务**同时**不可达;gate 已不再中继战斗(D66),没有任何兜底。
    回退前先用 killswitch 关掉这些方法并公告(D-12)。
  - **回退态不粘滞**:本值每次部署都原样重写进 gate env,脚本不从集群读回旧值。以 `"0"` 回退运行的 zone,之后**每一次**重新部署
    (日常 `zone-up` / `release-zone`、合服后的 `zone-up`,以及经 `dev_tools.ps1` / `k8s_image.ps1` 的入口)
    都必须显式再传 `-GateRouterMode 0`,否则静默落回 `"1"`;回退的原因(如路由服不可用)若仍在,gate 就卡在依赖门。
    这些入口都没有预检拦截。
  - **验证状态**:K8s 上从未以路由模式跑过含 gate 的链路(09-15 kind 隔离环境只验过 router→chat,见 `docs/design/microservice-zone-contract-20260914.md` §16)。
    "K8s 上以路由模式跑通一次 battle-smoke"已由用户豁免为**事后补验**(D65 / D75)。补验之前,不能声称 K8s 默认部署下登录、匹配、聊天可用。
- **集群外客户端入口**(D76–D93;设计 `docs/design/k8s-client-entry.md`,参数速查见其「运维手册」;权威参数注释 `tools/scripts/k8s_deploy.ps1:166-233`,
  生成器、preflight 与就绪等待在 `tools/scripts/lib/k8s_client_entry.ps1`)。以下全部**未上集群**,待 kind 端到端验证:
  - `-ClientEntryMode podip|external`,默认 `podip`。podip:gate / battle 通告 PodIP,只有集群内 robot / 压测连得上。
    external:gate 为 StatefulSet(`podManagementPolicy: Parallel`、`updateStrategy: OnDelete`、PDB `maxUnavailable: 0`)+ 每序号 Service `gate-<i>`,
    gate 在发布 etcd 之前自报 `NodeInfo.client_endpoint`,login / scene_manager 下发它;battle 的形态由 `-BattleOrchestrator` 决定。
  - `-BattleOrchestrator deployment|agones`,默认 `deployment`,只对 `infra-up` / `all-up`(不带 `-SkipInfra`)生效。
    external + agones = battle Agones Fleet(`portPolicy: Dynamic`,生产推荐);external + deployment = battle hostPort 20000,
    每节点 1 个、无忙碌保护,只用于验证与回退(D86,preflight 警告)。与 `-SceneOrchestrator` 相互独立。
  - `-ClientPublicHost`:gate 与 battle 共用的客户端可达主机(裸主机名或 IPv4,不带 scheme / 端口;kind 填 `127.0.0.1`)。
    `-GateClientHostTemplate`:如 `gate-{ordinal}.{zone}.example.com`,优先级高于 `-ClientPublicHost`;`-GateServiceType LoadBalancer` 时必填,
    gate 副本数 >1 时必须含 `{ordinal}`。两者都留空时 gate 取节点 `status.hostIP`。
    多节点 + NodePort + 默认 `Local` 时**不要只给 `-ClientPublicHost`**:所有序号自报同一主机,Pod 不在该主机所在节点的 gate 流量会被丢弃、不可达,
    preflight 不告警;改用 `{ordinal}` DNS 模板或 LoadBalancer(D89,`docs/design/gate-connection-admission-control.md` §4.2.1)。单节点(kind)不受影响。
  - `-GateNodePortBase`(默认 `30000`):external + NodePort 时 `gate-<i>` 的 nodePort = base + i,gate 自报同一个端口;只给单 zone 的 `zone-up` 用。
  - `-GateExternalTrafficPolicy Local|Cluster`(默认 `Local`,D89):保留玩家真实源 IP;`Cluster` 会 SNAT,gate 按源限流(G9)不可用,preflight 警告。
  - `-RequireClientEndpoint auto|true|false`(默认 `auto` = external → true、podip → false):login / scene_manager 下发 gate 地址时是否必须用自报地址。
    逐个 zone 切 external 的窗口里,已切 zone 显式传 `false`(否则跨 zone `RedirectToGate` 会跳过未切 zone 的 gate),全部切完再回 `auto`(`k8s_deploy.ps1:180-187`)。
    podip 配 `true` 在任何写操作之前拒绝。
  - `-GatewayIngressHost` / `-GatewayIngressClassName`(默认 `nginx`)/ `-GatewayIngressTlsSecret` / `-GatewayTrustedProxies`(逗号分隔 CIDR):
    gateway Ingress **由 `zone-up` 随 gateway 生成**(只在本次确实部署 Java 服务时),只路由 `/api`;`infra-up` 上给只会得到"被忽略"警告。
    配了 host 就必须给 trusted proxies(preflight 报错,否则全体玩家共用一个限流桶,D91)。留空 host 不生成、也**不删除**已有 Ingress。
  - `-LoginDevPasswordAuth`(switch):集群内 login 的开发口令认证,**只允许 `-ReleaseProfile dev`**;共享口令读环境变量
    `MMORPG_LOGIN_DEV_PASSWORD_SHARED_SECRET`,经 Secret `login-dev-password` 注入,绝不进 ConfigMap。不传 = login 没有任何口令认证配置(fail-closed)。
  - `-LoginPasswordAuth`(switch,2026-11-12,未运行):集群内 login 的生产口令登录(`PasswordAuth`),各档位都可用,与 `-LoginDevPasswordAuth` 互斥
    (同时给在任何写操作之前拒绝)。口令库的只读连接串由运维预置:zone namespace 里一个 Secret(键 `dsn`,go-sql-driver 写法,库名 `mmorpg`),
    名字写在 SQL boot 目录 login 条目的 `passwordAuthSecret`;部署脚本只按名字经 `secretKeyRef` 注入 login 常驻容器里 `DSNEnv` 指的变量,写前只核
    目录字段与 Secret 的键名、长度,不读值、不建、不删(没有指纹,换口令后运维 `kubectl rollout restart statefulset/login`)。
    login 的配置模板多一段 `PasswordAuth`(只写变量名 `DSNEnv`,`Backend` 跟 `-DatabaseBackend`,`Database: mmorpg`,其余镜像
    `go/login/etc/login.yaml`);login 是 SQL 写者,进程读的是运维预置的 `runtimeConfigSecret`,**这一段要照抄进去才生效**
    (`docs/ops/k8s-open-server-runbook.md` §1)。login 的内存请求与上限各加 `KDFConcurrency × 64Mi`(Argon2id 工作集);SQL 总账每 zone 加
    login 副本数 × `PasswordAuth.MaxOpenConns`(记在 `mmorpg` 上),Redis 总账每个 login 副本加 4 条(失败配额池,跟着登录域走)。
    连接串这个账号只要 `mmorpg.user_accounts` 的 SELECT,全部 login 副本共用,它不是写者身份。不粘滞:开着的 zone 重新部署要照传,
    漏传时按线上 login ConfigMap 在任何写操作之前拒绝,确要关闭先从运行配置里去掉 `PasswordAuth` 再加 `-ConfirmLoginAuthProviderChange`。
    账号由运维用 `go/login/cmd/password_admin` 开通,建表在 `gateway-schema` Job 里,开关不建表。
  - 第三方登录:`-LoginWeChatAppId` / `-LoginWeChatEndpoint` / `-LoginWeChatAllowOpenId`、`-LoginQQAppId` / `-LoginQQEndpoint` / `-LoginQQAllowOpenId`。
    AppId 留空不启用,Endpoint 留空使用生产地址,AllowOpenId 才允许 unionid 缺失时使用 openid。微信密钥只从部署机环境变量
    `MMORPG_LOGIN_WECHAT_APP_SECRET` 经 Secret `login-oauth` 注入。参数不粘滞,重新部署均须照传。
  - 小游戏登录(2026-11-12,未运行):`-LoginWeChatMiniGameAppId` / `-LoginWeChatMiniGameEndpoint` / `-LoginWeChatMiniGameAllowOpenId`、
    `-LoginDouyinMiniGameAppId` / `-LoginDouyinMiniGameEndpoint` / `-LoginDouyinMiniGameAllowOpenId`,渲染 `AuthProviders.WeChatMiniGame` / `DouyinMiniGame`。
    规则与上一条相同;AppSecret 分别读部署机环境变量 `MMORPG_LOGIN_WECHAT_MINIGAME_APP_SECRET` / `MMORPG_LOGIN_DOUYIN_MINIGAME_APP_SECRET`,
    经工作负载密钥目录的单键 Secret `login-wechat-minigame` / `login-douyin-minigame` 注入 login 容器的同名变量,Pod 模板带各自的指纹。
    小游戏与微信 App 是两个应用:`-LoginWeChatMiniGameAppId` 与 `-LoginWeChatAppId` 相同在写操作之前拒绝。没开的渠道,它的 Secret 在 login 部署之后删掉。
  - Apple / Google 登录(2026-11-13,未运行):`-LoginAppleClientId` / `-LoginAppleEndpoint`、`-LoginGoogleClientId` / `-LoginGoogleEndpoint`,
    渲染 `AuthProviders.Apple` / `Google`(只有 `ClientId` 与给了的 `Endpoint`)。没有密钥,不建 Secret;ClientId 只允许 `[A-Za-z0-9_.-]`,
    Google 的必须以 `.apps.googleusercontent.com` 结尾。不粘滞与防误关同上,见[沙盒手册](../../docs/ops/wechat-qq-sandbox-runbook.md) §I。
    注销账号时撤销 Apple 令牌(2026-11-19,未运行):再给 `-LoginAppleTeamId` / `-LoginAppleKeyId`(各 10 位大写字母或数字,要么都给要么都不给),
    `AuthProviders.Apple` 多写 `TeamId`、`KeyId` 与 `PrivateKeyEnv`(变量名);.p8 私钥读部署机环境变量 `MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY`,
    经工作负载密钥目录的单键 Secret `login-apple-signin`(键 `private-key`)注入 login 容器的同名变量,见沙盒手册 §I.4。
  - 官方通行证登录(自托管 Casdoor OIDC,`auth_type` 是 `passport`;2026-11-26,未运行):`-LoginPassportIssuer` / `-LoginPassportClientId` /
    `-LoginPassportAdminClientId` 要么都给要么都不给,给了才渲染 `AuthProviders.Passport`;`-LoginPassportEndpoint` 可选(取验签公钥与调管理接口的
    内网基址,留空直接用 Issuer),只能与它们一起给。Issuer 只接受 `https://`(dev 档也接受 `http://`),不带末尾 `/`、用户信息、查询串与片段;
    AdminClientId 是注销账号时删通行证用户用的机密应用,不能与 ClientId 相同。它的 ClientSecret 读部署机环境变量
    `MMORPG_LOGIN_PASSPORT_ADMIN_CLIENT_SECRET`(任何档位都没有回落值,值含首尾空白即拒绝),经工作负载密钥目录的单键 Secret `login-passport-admin`
    (键 `client-secret`)注入 login 容器的同名变量,Pod 模板带指纹;`AdminClientSecretEnv` 只写变量名。不粘滞与防误关同上(线上开着而本次漏传或
    换了值,在写操作之前拒绝);没开时它的 Secret 在 login 部署之后删掉。设计见 `docs/design/official-passport-registration.md`。
  - 实名与防沉迷(国内 App 形态,2026-11-19,未运行):`-LoginNppaAppId` / `-LoginNppaBizId`(要么都给要么都不给,只允许 `[A-Za-z0-9_.-]`)渲染 login 顶层
    `AntiAddiction` 段(`Enabled: true`、两个小游戏渠道由平台管、`Nppa.SecretKeyEnv` 只写变量名);`-LoginAntiAddictionExtraPlayDays`(逗号分隔的北京日期)
    与接口测试用的 `-LoginNppaCheckUrl` / `-LoginNppaQueryUrl` / `-LoginNppaLoginoutUrl`(http 与 https 都收)给了才写。secretKey 读部署机环境变量
    `MMORPG_LOGIN_NPPA_SECRET_KEY`(32 位十六进制,任何档位都没有回落值),经工作负载密钥目录的单键 Secret `login-nppa` 注入 login 容器的同名变量,Pod 模板带指纹。
    不粘滞与防误关同上(确认开关共用 `-ConfirmLoginAuthProviderChange`);login 是 SQL 写者,`AntiAddiction` 段要照抄进 `runtimeConfigSecret`,
    部署另把 AppId / BizId 明文注入 login(`MMORPG_LOGIN_NPPA_EXPECTED_APP_ID` / `_BIZ_ID`),漏抄或抄错时 login 拒启;开、关、换应用都是先改那份 Secret、不单独滚动,紧接着部署。
    data-service 与 payment 另从 `domain-service-secrets` 的 `account-directory-payment` 注入 `MMORPG_ACCOUNT_DIRECTORY_SECRET_PAYMENT`(查实名的调用密钥,
    `optional: false`,由部署补齐、全集群同值,见 `-ResyncDomainServiceSecrets`),见 `docs/ops/k8s-open-server-runbook.md` §1 与 `docs/design/real-name-anti-addiction.md` §8。
    data-service 与 content-guard 同样从 `account-directory-content-guard` 注入 `MMORPG_ACCOUNT_DIRECTORY_SECRET_CONTENT_GUARD`(查渠道身份的调用密钥,
    `docs/design/rename-and-content-safety.md` §6.5)。
  - `-ConfirmLoginAuthProviderChange`(switch):确认本次部署可关闭或改动已开启的第三方登录。未确认时,部署在任何写操作之前核对线上现状;
    漏传 AppId / Endpoint / AllowOpenId、改 AppId 或现状判不出时拒绝,并提示照传参数。`-DryRun` 不读集群;确认开关的边界见
    [微信 / QQ 沙盒手册](../../docs/ops/wechat-qq-sandbox-runbook.md) §B。
  - `-AllowDisruptiveSwitch`(switch):确认本次就是要切换形态或改客户端地址来源(整台 gate 踢人、在打的战斗作废)。
    不给时,只要会踢人的另一种形态在集群里存在,或现有 gate / battle 的入口形态与地址来源会被改写,部署就在任何写操作之前整条拒绝。只在维护窗口里显式加。
  - `-ConfirmRedisCoreRestart`(switch,2026-10-15 P0-E):确认本次 `infra-up` / 不带 `-SkipInfra` 的 `all-up` 可以重启核心 Redis
    (redis-0 重启,登录中断并重放 AOF;核心只在 dev 没开控制集群时部署)。
    `redis.yaml` 的 Pod 模板有变化(或线上 `sts/redis` 还没有模板摘要注解)而不给时,在 `Apply-Infra` 的任何写操作之前拒绝。`dev_tools.ps1` / `k8s_image.ps1`
    只在被指定时透传。**本项合入后第一次 `infra-up` 必须带它**,见「Redis 连接上限与总账」。
  - `-ResyncDomainServiceSecrets`(switch,2026-11-20):`domain-service-secrets` 里 zone 工作负载引用的 17 把内部调用密钥由部署维护
    (托管键表 `$script:ManagedDomainServiceSecrets`):缺的自动补齐,全集群每把一个值。不给时,任何 namespace 的值与 infra 不同、不足 32 字节、
    两把同值,都在任何写操作之前拒绝;给了就统一成一个值(不可用的重新生成),并对读这些键的 StatefulSet / Deployment 触发滚动重启
    (`kubectl rollout restart`,Agones `scene` Fleet 不直接删 Pod、告警提示 `k8s_scene_roll.ps1 -Restart`;选低峰)。`dev_tools.ps1` 只在被指定时透传,
    `k8s-image-*` / `k8s-release-*` 不透传、给了就拒绝。规则与换值步骤见 `docs/ops/k8s-open-server-runbook.md` §1。
  - **模式参数不粘滞**:每次部署按本次取值生成,漏传就落回默认 `podip` / `deployment`;以 external 运行的环境每次重跑都要照传同一组值
    (漏传时由上一条的集群现状核对在写操作之前拒绝)。
  - **上线口径**:集群外部署须与 `-GateRouterMode 1` 在同一窗口启用 `-ClientEntryMode external`(`k8s_deploy.ps1:176`),不再按旧计划"第 4 批才翻 GateRouterMode"。
    只翻路由模式而不开 external,集群外玩家仍连不上 gate 与 battle(两者都通告 PodIP)。
  - **zones 配置的 `gateNodePortBase`**(D88):external + NodePort 时每个 zone 一个;`all-up` 多 zone 时每个 zone 必须显式写(不从 zoneId 推导),
    各段 `[base, base + gate 副本数 − 1]` 不能重叠,建议收在 K8s 静态子段 `30000–30085`(超出只警告,越过 `32767` 拒绝)。
    YAML 里该键**单独占一行、行尾不写注释**(脚本的 YAML 回退解析读不到带行尾注释的行)。示例:`zones.sample.{json,yaml}`(30000 / 30010)、
    `zones.10zones.yaml`(30000–30072,步长 8)。podip 模式不读它。
  - **zones 配置的 `cosmeticGiftSendEnabled`**(2026-12-22,未运行):本 zone 开不开放好友外观赠礼(扣真实灵石)。不写 = 关,没有版号的区不能开;
    只认不带引号的 `true` / `false`,别的写法在任何写操作之前拒绝。没有命令行参数:`all-up` 与 `zone-up`(含 `k8s-release-zone`)都从
    zones 配置取,`zone-up` 按 `name` + `zoneId` 认本 zone,所以例行发包不会把它改回去。认不出本 zone(文件不在,或没带对 `-ZonesConfigPath`)就按关渲染,
    并打 `[CosmeticGift]ZoneNotListed:` 告警:这个区本来开着的话,带上列了它的那份重跑一次。渲染进 node-config 的 `game_config.yaml`
    → `cosmetic_gift.send_enabled`,scene 启动时读,改了要滚动 scene;要立刻停,先用 RPC 热关停关 `SceneAppearanceClientPlayer/SendCosmeticGift`
    (`docs/design/rpc-kill-switch.md` §6)。`bin/etc/game_config.yaml` 里的 `true` 只管本机。设计见 `docs/design/fair-monetization-v2-asset-seams.md` §6.11。
  - **gate 滚动与排空**:external 的 gate 是 `OnDelete`,滚动一律走 `tools/scripts/k8s_gate_drain.ps1`(标 draining → 等 drained → `-DeletePod`);
    kind 上带 `-KubeContext kind-mmorpg -KubeConfig "$env:TEMP\kind-mmorpg.kubeconfig"`(与下方 kind 小节同一口径;脚本两个参数都支持,`k8s_gate_drain.ps1:91-92`、`:159-160`)。PDB `maxUnavailable: 0` 会挡住 `kubectl drain` 与 cluster-autoscaler,维护节点前先按此排空。
- **包装入口的透传口径**(2026-09-29,ingress 2b / 2c / 2d 批 WP12 与对齐包):
  - `dev_tools.ps1` 与 `k8s_image.ps1` 的 `-GateRouterMode`、`-GateServiceType` 与全部集群外入口参数一律**默认留空 = 不覆盖**,非空才透传
    (`-GateNodePortBase` 用 `-1` 表示未指定);默认值只留在 `k8s_deploy.ps1` 一处。本文「好友 friend」一节里"`dev_tools.ps1` 不透传 `-GateRouterMode`"的说法已作废。
  - `dev_tools.ps1` 的 `k8s-infra-up` / `k8s-zone-up` / `k8s-all-up` 透传全部参数。
  - `-PaymentConfigPath`(2026-11-20):`dev_tools.ps1` 留空不透传、非空原样透传;经 `k8s-image-*` / `k8s-release-*` 给了即报错(`k8s_image.ps1` 不部署 Go 服务)。
  - `k8s_image.ps1`(以及 `dev_tools.ps1` 的 `k8s-image-*` / `k8s-release-*`)只透传 gate / battle 侧 6 个参数(`-ClientEntryMode`、`-ClientPublicHost`、
    `-GateClientHostTemplate`、`-GateNodePortBase`、`-GateExternalTrafficPolicy`、`-BattleOrchestrator`),外加 `-GateRouterMode`、`-AllowDisruptiveSwitch`、
    `-RequireClientEndpoint`(经这条路只参与预检、不改写 login / scene_manager 的 ConfigMap,给了在入口打告警)。
    `-Gateway*`、`-LoginDevPasswordAuth`、`-LoginPasswordAuth`、第三方登录六参数、小游戏登录六参数与 `-ConfirmLoginAuthProviderChange` 经 `k8s-image-*` / `k8s-release-*` **显式给了即报错**:`k8s_image.ps1` 不部署 Go / Java 服务,
    要用请走 `k8s-zone-up` / `k8s-all-up` 或直接调 `k8s_deploy.ps1`。`-BattleOrchestrator` 经这条路只对 `release-all`(不带 `-SkipInfra`)生效。
  - `-GateServiceType` 默认值统一为留空、跟随 `k8s_deploy.ps1`。行为变化只有一处:经 `k8s_image.ps1`、`-OpsProfile custom`、没显式给 `-GateServiceType` 时,
    由原来的 `LoadBalancer` 变为 `NodePort`(managed-cloud / bare-metal 两档由 `Apply-OpsProfileDefaults` 强制,不变)。`k8s_image.ps1` 默认
    `-OpsProfile managed-cloud`(强制 LoadBalancer),所以经它发布 external 时必须给 `-GateClientHostTemplate`,否则被 preflight 拒绝。
  - 存量缺陷已修:`dev_tools.ps1` 的 `k8s-image-preflight` / `k8s-build-image` / `k8s-push-image` / `k8s-release-zone` / `k8s-release-all` 自提交 `31e4d1d4c`
    起因多传 4 个 Agones 参数在参数绑定阶段就失败,现已去掉并对 `-AgonesHighDensity` / `-AgonesAutoscale` 显式拒绝。这条链很久没人跑通,首次使用先加 `-DryRun`。
  - 以上透传与拒绝**未运行**,契约测试 `tools/scripts/tests/k8s_client_entry_contract.tests.ps1`、`k8s_deploy_contract.tests.ps1`、
    `k8s_login_auth_provider_guard.tests.ps1` 待 Gemini 验证。
- **削峰(G4b):`-GatewayRateLimit` / `-LoginQueue`**(2026-10-14;设计 `docs/design/open-server-rate-limit-design.md` §十一,规格
  `docs/handoff/launch-readiness-20261013/spec_G4b.md`;权威口径是 `tools/scripts/k8s_deploy.ps1` 的参数注释与常量表 `$script:PeakShavingLaunchTier`)。
  状态:已落码,**未编译、未测试**,待 Gemini 验证。下面的阈值是开服档取值,**已定(2026-11-12),压测出基线后可调**(L-14);它们是配置值,不能据此下容量结论(AGENTS §6)。
  依据:zone 桶 2000/s、burst 5000 取设计稿「Layer 1 配额参考」的开服档(负责人 2026-10-13 定),burst 等于 2.5 秒的补充量,吸收开服整点的瞬时洪峰;
  IP 5/s、burst 20 与 jar 内缺省相同,一次登录(首认证 + assign-gate)扣 2 个 IP 令牌,同一个 NAT 出口约 10 人可以同时登录;账号冷却 5000ms 与设计稿 §5.2、jar 内缺省一致。
  单一来源是 `k8s_deploy.ps1` 的 `$script:PeakShavingLaunchTier`(2026-11-12 核对与上面一致)。
  - 两个参数都取 `auto|on|off`,缺省 `auto` = 跟随 `-ReleaseProfile`:dev 关(ConfigMap 与 G4b 之前逐字相同),staging / prod 开。
    `off` 只用于事故止血与基线压测;`on` 只用于 dev 档联调。取值拼错在参数绑定时就失败。
    - `-GatewayRateLimit`(gateway 令牌桶限流):开时 gateway ConfigMap 的 `gate.rate-limit` 下写 `enabled: true`、`zone-default-rps: 2000`、
      `zone-default-burst: 5000`、`ip-rps: 5`、`ip-burst: 20`、`account-cooldown-ms: 5000`,与 `trusted-proxies` 共用同一个 `rate-limit:` 键;
      不写 `wave.*`(开服波次要一个开服时刻,属运营决策)、`zone-overrides` 和没有消费方的 `queue-timeout-ms`。关时不写,落回 jar 内的 `enabled: false`。
    - `-LoginQueue`(login 登录排队):开时 login ConfigMap 写 `Queue` 段:`Enabled: true`;`DispatcherLockKey` = login.yaml 的值加 `:zone:<本 zone>`(见下面 ②);
      不写区容量(2026-11-10 起只认网关区服目录 `zone_config.capacity`,本区网关经 etcd 发布给本区 login;此前写的 `ZoneCapacityOverride` 已删);其余键(`DispatchInterval` / `AdmitTTL` / `QueueEntryTTL` /
      `SoftCapMultiplier` / `DefaultRetryAfterMs` / `DispatcherLockTTL` / `MaxAdmitPerTick` / `MaxQueueLength`)从 `go/login/etc/login.yaml` 镜像。`Secrets` 下另写
      `QueueToken.Env: MMORPG_LOGIN_QUEUE_TOKEN_SECRET`:ConfigMap 里只有变量名,密钥本身在 Secret `login-queue-token` 里(见下一条)。
    - 与开关无关:gateway ConfigMap 的 `spring.data.redis` 在 `MMORPG_REDIS_PASSWORD` 非空时写 `password`(staging / prod 必须设该变量;dev 档没设时回落空串,不写)。
      限流专用的 Lettuce 客户端只从这个属性取口令,而 release 档的 Redis 带 `--requirepass`;不写口令时限流过不了 Redis 认证,要么每次调用都 fail-open 放行,
      要么 gateway 建连接时就起不来(取决于 Lettuce 的握手行为,未实测)。2026-11-06 起这里写的是引用 `"${SHARED_REDIS_PASSWORD}"`,口令经 Secret `redis-auth`
      注入容器、不进 ConfigMap,见「Go 服务与 gateway 的共享 Redis 口令」。
  - **登录排队的合入门槛(2026-10-15 更正注:上面「staging / prod 开」目前只对 `-GatewayRateLimit` 成立)**。G4b-2 的 login 段已先于合入门槛
    随 `e4ff1d165` / `ebccaf04d` 入库(越序),`k8s_deploy.ps1` 用脚本常量 `$script:LoginQueueMergeGateCleared`(当前 `$false`)机械拦截:
    - 三项门槛(`docs/handoff/launch-readiness-20261013/spec_G4b.md` §7「合入门槛」):① G1b 规格指定的多 zone 用例(L-01 验收:每个 zone 的队列都能出队)
      由 Gemini 跑绿;② G4b-G 由 Gemini 跑绿;③ `spec_G4b-G.md` §8.4 的真实 Redis 最小冒烟跑通,命令原文与输出摘要记进 `docs/PROGRESS.md`。
    - 门槛未清时:`-LoginQueue auto` 在任何档位都解析为关(写路径打印是 `login_queue=off(-LoginQueue auto)`,下文计划行示例里的 `login_queue=on` 要等门槛清掉),
      本次部署 login 的非 dev 档另打 `[PeakShaving]LoginQueueGate=closed` 警告;`-LoginQueue on` 在参数解析后、任何 kubectl 之前拒绝(`*-down` / `*-status` 带它也拒绝)。
      login ConfigMap 不写 `Queue` / `Secrets.QueueToken`,`MMORPG_LOGIN_QUEUE_TOKEN_SECRET` 也不要求。`-GatewayRateLimit` 不受影响。
    - 放开:三项都满足、`docs/PROGRESS.md` 有记录之后,由负责人在同一提交里把常量改为 `$true`,并在常量注释里写上那条 PROGRESS 条目的标题;
      契约测试 `k8s_deploy_contract.tests.ps1` 里断「门槛未清」产物的两例(用例 19 / 20)随之改写。
    - 门槛未清时手改 login ConfigMap 或 `go/login/etc/login.yaml` 的 `Queue.Enabled` 同样违规(文档约束,脚本拦不住)。清门槛本身要跑的真实 Redis 冒烟
      用本地栈 + scratchpad 里的 login 配置副本,不经过 `k8s_deploy.ps1`,不受这道门禁影响。
    - 契约测试用的环境变量 `MMORPG_TEST_LOGIN_QUEUE_GATE_CLEARED=1` 只在 `-DryRun` 下视为门槛已清;不带 `-DryRun` 时只要设置了它,脚本就在任何写操作之前拒绝。
      运维机器上不要设它。
  - **环境变量 `MMORPG_LOGIN_QUEUE_TOKEN_SECRET`**:login 排队令牌的 HMAC 密钥。只放 Secret `login-queue-token`,经 secretKeyRef 注入同名环境变量;
    login ConfigMap 的 `Secrets.QueueToken` 只写 `Env: MMORPG_LOGIN_QUEUE_TOKEN_SECRET`(见下文「工作负载密钥只放 Secret」)。
    staging / prod、排队开、且本次部署 login(`zone-up` / `all-up`,给了 `-GoSvcRegistry`、不带 `-SkipGoSvc`)时**必填**:非空、不是占位串、至少 32 位,
    并且与 `MMORPG_GATE_TOKEN_SECRET`、`MMORPG_INTERNAL_AUTH_SIGNING_KEY` 都不同(原样比较,不 trim);不满足即在任何写操作之前拒绝,报错只点变量名、不回显值。
    `-LoginQueue off`、`infra-up`、`-SkipGoSvc` 都不要求它。dev 档可以不设:不写 `Secrets.QueueToken`,login 宽松档回落 GateToken 密钥并打 WARN;
    生产模式开了排队却没有合格的 QueueToken,login 拒绝启动(`go/login/internal/config/secrets.go`)。
    - 用随机串:login 的占位判定按前缀(以 `secret`、`example`、`test-secret`、`change-me`、`local-dev` 等开头一律算占位,`secrets.go` 的 `placeholderPrefixes`),
      比部署侧的精确匹配严,撞上前缀的值能过部署检查、login 却 CrashLoopBackOff。值里不要有 `"` 和 `\`(会破坏生成的 YAML)。
    - 轮换会自动滚动 login(见下),在排玩家手里的 token 随之失效、重新入队,排位丢失;只在维护窗口轮换。
  - **写路径打印**:`zone-up` / `all-up` / `infra-up` 打一行(`-DryRun` 也打,`*-down` / `*-status` 不打),排在密钥解析之前:
    ```text
    PeakShaving: gateway_rate_limit=on(-GatewayRateLimit auto) login_queue=on(-LoginQueue auto) profile=prod initial values (pending stress-test validation) zone=2000/s burst=5000 ip=5/s burst=20 cooldown=5000ms queue_capacity=5000/zone
    ```
    常量表被改坏时 throw `内部错误:…`:限流阈值(rps < 1、burst < rps、冷却为负,本次部署 gateway 且限流开时)与排队容量(不在 1..uint32,
    本次部署 login 且排队开时)都在这一行之后、任何写操作之前就查;`go/login/etc/login.yaml` 缺 `Queue.*` 镜像键也在这里 throw(`生成 ConfigMap 失败:…`)。
    另有三条英文 WARNING,只告警、不阻断,只在本次确实部署对应服务时打;开头都是不含空格的锚点(控制台可能在空格处折行,按锚点 grep):
    - `[PeakShaving]GatewayRateLimit=off`:非 dev 档关了限流;
    - `[PeakShaving]LoginQueue=off`:非 dev 档关了排队;
    - `[PeakShaving]LoginQueueGate=closed`(2026-10-15 新增,上文「三条」更正为四条,四个锚点互不为前缀):非 dev 档按档位本该开排队,
      却因合入门槛未清被关(见上面「登录排队的合入门槛」)。这时不再打上一条:它说的「不粘滞、下次部署恢复」在门槛未清时不成立;显式 `-LoginQueue off` 仍打上一条;
    - `[PeakShaving]GatewayTrustedProxies=unset`:限流开着却没给 `-GatewayTrustedProxies`。IP 桶按 socket 对端分:集群内直连的 robot 按 Pod IP 共用一个桶(5/s、突发 20),
      前面若有未登记的 L7 代理,全体玩家共用一个桶。已有 Ingress 却不给 trusted proxies 的情形由入口预检直接拒绝,不走这条警告。
  - **参数不粘滞**(与 `-GateRouterMode` 同一口径):每次部署按本次取值生成,不从集群读回。以 `off` 止血之后,下一次部署 —— 日常 `zone-up`、合服后的 `zone-up`、
    经 `dev_tools.ps1` / `k8s_image.ps1` 的入口 —— 不传就按档位恢复为开。
    (2026-10-15 更正,上句原文保留:合入门槛未清时这一条对 login 排队不适用,不传 `-LoginQueue` 在任何档位都是关,见上面「登录排队的合入门槛」。)
  - **切换自动滚动**:开着时 gateway 与 login 的 Pod 模板各带一条注解 `mmorpg.io/peak-shaving-hash`(gateway 的指纹输入 = 整段 `rate-limit` 文本 + Redis 口令,
    排在管理面口令指纹 `mmorpg.io/gateway-admin-api-key-hash` 之后;login 的 = `Queue` 段 + 排队密钥),关时注解消失。开关、阈值、可信代理网段、Redis 口令、
    排队密钥任一变化 → 模板变 → apply 即滚动,不需要手工 `rollout restart`(ConfigMap 只在进程启动时读,靠的就是这条注解)。
    只改 Redis 口令时,gateway、login 与其余连共享 Redis 的 Go 服务都由只哈希口令的 `mmorpg.io/shared-redis-auth-hash` 滚动(2026-11-06),与这两个开关无关。
  - **不要用 `kubectl rollout undo` 关排队或关限流**:它只退 Pod 模板(镜像与注解),不退 ConfigMap,排队 / 限流照旧开着。止血一律走下一条。
  - **① 止血要直接调 `k8s_deploy.ps1`**:`dev_tools.ps1`、`k8s_image.ps1` 都**不透传**这两个参数(它们透传 `-ReleaseProfile`,`auto` 随档位开启),
    事故时在包装入口上找不到参数。`zone-up` 会按本次参数重写该 zone 的全部工作负载,所以除了加上的 `off`,其余参数(模式、地址、Ingress、档位、镜像 tag)必须与该 zone
    上一次部署一致;镜像 tag 留空 = 当前工作树的 git 短 sha,不一定是线上那一版,要显式给。环境变量照常设好(`MMORPG_REDIS_PASSWORD` 等;关排队时不要求排队密钥):
    ```powershell
    # 先加 -DryRun 跑一遍,核对 "PeakShaving:" 那一行是 off、渲染无误,再去掉 -DryRun 执行。只关一项就只给那一项。
    pwsh -File tools/scripts/k8s_deploy.ps1 -Command zone-up -ZoneName <zone> -ZoneId <id> -ReleaseProfile prod `
      -NodeImage <线上 node 镜像> -GoSvcRegistry <registry> -GoSvcTag <线上 tag> -JavaSvcRegistry <registry> -JavaSvcTag <线上 tag> `
      <该 zone 上一次部署的其余参数照传> `
      -GatewayRateLimit off -LoginQueue off
    ```
    关排队后,在排玩家轮询 `/api/queue-status` 拿到 EXPIRED(gateway 回 410),丢掉 token 重走 assign-gate 快速通道。是否给包装入口补透传待拍板(规格 §10 #9)。
  - **② K8s 上实际的排队 leader 锁键是 `dispatcher:lock:login_queue:zone:<id>:zone:<id>`**:ConfigMap 写的 `DispatcherLockKey` 已带本 zone,而 login(G1b 之后)把配置值当前缀,
    再拼一次 `:zone:<Node.ZoneId>`。每个 zone 仍恰好一个 leader,选主日志是 `[loginqueue] elected dispatcher leader zone=<id> key=dispatcher:lock:login_queue:zone:<id>:zone:<id>`。
    排查时按这个键查;`docs/ops/login-queue-stress-runbook.md` 与 `docs/design/login-queue-2026-05.md` 里的 `dispatcher:lock:login_queue:zone:<id>` 是本地 / compose 默认配置下的键名,
    在 K8s 上不适用。显式带 zone 是纵深防御:`kubectl rollout undo` 把 login 退回 G1b 之前的镜像、ConfigMap 仍开着排队时,旧镜像原样使用配置值,仍按 zone 隔离。
  - **③ 对已在运行的 staging / prod zone 首次打开排队之前**,先核对该 zone 当前在线(各 gate 在 etcd NodeInfo 里自报的 `player_count` 之和,login 算余量用的就是它)
    低于 login 实际用的区容量 `login_queue_capacity`(区服目录 `zone_config.capacity` 再按本区 gate 到 90% 水位的承载封顶)。否则排队一开,
    新登录全部入队,直到在线降下来才出队,dispatcher 不会因此报错(规格 R20)。超过的先经 `PUT /admin/zones/<id>`(先 `GET` 取 `ETag`,`PUT` 带 `If-Match`)调大区容量并按
    「gate 副本 × 18000 ≥ 区容量」补 gate,或先只开 gateway 限流(`-LoginQueue off`)。
    整行 PUT 比的是强 ETag:不要把管理面 `/admin/**` 放到会压缩响应的代理后面,压缩之后强 ETag 会被改成 `W/` 弱标签,
    带回来的 If-Match 永远对不上、PUT 永远 412(现在管理面不经 Ingress、网关没开压缩,不受影响;2026-11-26 记)。
    (2026-10-15 补:「首次打开排队」还要先过上面的合入门槛;门槛未清时排队在任何环境都关着,本条暂不适用。)
  - **调阈值**:阈值只在常量表 `$script:PeakShavingLaunchTier`(不设覆盖参数);改常量后重跑部署,gateway / login 按指纹自动滚动。
    (2026-11-05 改,服务器缺口清单第 29 条)限流不再用 Bucket4j,改成一段令牌桶 Lua(`ratelimit/RedisRateLimitStore.java`),rps / burst 每次随调用传进脚本,
    gateway 滚动完即对已有的桶生效(余量按新 burst 封顶),**不用清桶**;只是关掉限流也不用清:放行后桶键在补满的那一刻过期(秒级)。
    唯一要清的场合是**从 Bucket4j 版本升级到这一版**:旧桶键是 STRING、新脚本按 Hash 读,撞上就报 WRONGTYPE、按 fail-open 放行,直到旧键过期(约 1 小时加补满时间)。
    升级前对 gateway 连的那个 Redis(控制端点:staging / prod 是控制集群 `redis-control`,要逐主节点执行;dev 是 `redis.<InfraNamespace>`;有口令时带上)执行一次:
    ```bash
    redis-cli --scan --pattern 'rl:zone:*' | xargs -r redis-cli DEL
    redis-cli --scan --pattern 'rl:ip:*'   | xargs -r redis-cli DEL
    ```
    代价:清空后每个桶会重新拿到一次满额 burst。上线前没有存量,压测流程本来就先清 Redis。
  - **观测**:gateway 的限流计数(2026-11-05 起)经管理端口 8082 的 `/actuator/prometheus` 暴露:`gateway_rate_limit_decisions_total{outcome}`
    (pass / wave_queue / zone_queue / ip_deny / cooldown_deny)与 `gateway_rate_limit_fail_open_total{reason}`(store_error = 碰 Redis 出错,
    bypass = 熔断期间没碰 Redis 就放过两个桶)。K8s 的 login ConfigMap 没有 `Prometheus` 段,`login_queue_*` 在集群里抓不到。日志:gateway 启动时打
    `rate-limit Redis client -> …`(限流开)或 `RateLimiter disabled …`(关);Redis 出错时 WARN `rate-limit fail-open: store error, bypassing token buckets …`,
    之后熔断 5 秒、不再碰 Redis,所以每个副本最多每 5 秒一条,放过了多少请求看上面的 fail_open 计数;恢复时 INFO `rate-limit store recovered, token buckets enforced again`。login 的选主日志见 ②。
  - 已知风险(保护不了 EnterGame、IP 桶误伤 NAT、排队轮询压在共享 Redis 等)见设计稿 §十一。

## 工作负载密钥只放 Secret(2026-11-10,`docs/design/workload-secrets-via-k8s-secret.md`;未编译、未在集群上验证)

除共享 Redis 口令(上文 `redis-auth`)外,下列密钥同样不进任何 ConfigMap,也不出现在 `-DryRun` 输出里。部署脚本按 `$script:WorkloadSecretCatalog`
在每个有消费者的 namespace 建一个单键 Secret(先于引用它的工作负载与迁移 Job),工作负载经 `secretKeyRef`(不写 optional)拿同名环境变量,
Pod 模板带只哈希这把密钥的指纹 `mmorpg.io/<Secret 名>-hash`,换密钥即滚动。各档位一条路径:dev 档的回落值也经 Secret 注入。

| Secret(键) | 部署输入 = 容器环境变量 | 读它的工作负载 | ConfigMap 里写什么 |
|---|---|---|---|
| `gate-token`(secret) | `MMORPG_GATE_TOKEN_SECRET` | C++ gate、C++ battle、login、scene-manager、gateway | node-config / battle-node-config 的 `GateTokenSecret: ""`;login `Secrets.GateToken.Env`;scene-manager `GateTokenSecretEnv`;gateway `gate.token-secret: "${MMORPG_GATE_TOKEN_SECRET}"` |
| `spectate-token`(secret) | `MMORPG_SPECTATE_TOKEN_SECRET` | C++ gate、match | node-config `SpectateTokenSecret: ""`;match `Spectate.TicketSecretEnv` |
| `battle-token`(secret) | `MMORPG_BATTLE_TOKEN_SECRET` | C++ battle | battle-node-config `BattleTokenSecret: ""` |
| `match-ops-caller`(secret) | `MMORPG_MATCH_OPS_CALLER_SECRET`(不给 = 运营入口关闭) | match | 给了才写 `Spectate.OpsCallerSecretEnv` |
| `login-queue-token`(secret) | `MMORPG_LOGIN_QUEUE_TOKEN_SECRET`(排队开才有) | login | `Secrets.QueueToken.Env` |

- **部署脚本不经手任何数据库口令**(2026-11-12)。db、data-service、login、gateway 与全局 Go 服务都是 SQL 写者:常驻进程读运维预置的 `runtimeConfigSecret`,
  迁移 Job 读 `schemaConfigSecret`,每个槽位一个专用账号,口令写在那两份 Secret 的配置里(开服手册 §1)。route-tool 的 Job 用 data-service 的 schema
  身份(见下文「route-tool 入口」),freeze / unfreeze 在运维机上用维护身份跑。ConfigMap 只是运维抄写的模板,数据库口令一律写空串、不指名变量;
  部署脚本不再要求 `MMORPG_MYSQL_PASSWORD` 与 `MMORPG_GATEWAY_DB_PASSWORD`,设了也不读。gateway 模板里 `spring.datasource.password: ""`。

- 会话身份签名(docs/design/gate-online-identity.md §10.1):
  - gate 的 Ed25519 私钥 `MMORPG_INTERNAL_AUTH_SIGNING_KEY` 只放 Secret `gate-identity-auth`(键 `signing-key`),只有 gate 引用;
  - 验证方公钥列表 `MMORPG_INTERNAL_AUTH_PUBLIC_KEYS` 不是密钥,明文注入 gate、login 与 7 个在线服务;
  - login 的 ConfigMap 不再有 `Secrets.InternalAuth`。
  - 两个值 staging / prod 都必须注入。用 `Push-Location go/shared; go run ./cmd/identitykeygen; Pop-Location` 一次生成一对;私钥只交给密钥管理。
  - 轮换三步:新公钥先加进列表并滚动验证方 → 换 gate 私钥 → 撤旧公钥。
  - 公钥列表里没有私钥配对的那一把时,gate 拒绝启动。
- C++ 由 `config.cpp` 用这几个变量覆盖 yaml;Go 服务在配置里指名变量(`go/shared/secretenv`),指名了却没有值就拒启;gateway 由 Spring 解析 `${...}`。
- route-tool 的清单(`manifests/go-svc/data-service-route-tool.yaml`)只引用 schema 身份 Secret 的 `dsn` / `principal`,Secret 名由 `k8s_route_tool.ps1`
  按 SQL boot 目录替换;Job 每次重建,不需要指纹。本脚本不为它建 Secret。
- 上线顺序:先发带新读法的镜像,再用新部署脚本;反过来旧镜像会读到空密钥。项目未上线,首次部署整批起步即可。

## Important Notes

- The default node image is a placeholder. Replace `-NodeImage` with your real image.
- The script assumes Linux containers and `/app/bin` runtime layout.
- Deleting a zone currently deletes the entire namespace (`k8s-zone-down`).
- `infra-down` / `all-down` 删的是整个 infra namespace,**`loki-data-pvc`(10Gi)连同里面已采集的全部 C++ 日志一起删**(与 etcd / kafka / mysql 的 PVC 同一性质)。排障还要用的日志先导出,或者用 `-LokiPushUrl` 把 sidecar 指向集群外的 Loki —— 那种情况下集群内根本不部署 Loki,删 namespace 也不碰日志。
- Do not use `LoadBalancer` in production unless the cluster provides a real, mature LB implementation. Otherwise use `NodePort` plus an external L4 balancer.

## etcd:3 副本 StatefulSet + PVC(2026-09-08,node-id-overhaul-plan §7 Phase 0.5)

`manifests/infra/etcd.yaml` 现在是:ClusterIP Service `etcd`(仍是 `etcd.<InfraNamespace>:2379`,所有 ConfigMap 不用改)
+ headless Service `etcd-headless`(成员间 peer 地址)+ `PodDisruptionBudget minAvailable: 2`
+ StatefulSet `etcd` 3 副本、`podManagementPolicy: Parallel`、每成员一块 `8Gi` PVC(集群默认 StorageClass)。
成员表是静态的(`etcd-0/1/2.etcd-headless.<ns>.svc.cluster.local:2380`),成员重启后凭 PVC 里的数据以原身份回到集群。

- **为什么**:所有节点 id / 发号槽位都是 etcd lease 绑定的。单副本 etcd 一重启(哪怕只是 Pod 漂移),全部 lease 消失,
  每个 C++ / Go 节点都会收到 ownership lost 并自 fence 退出。验收口径:`kubectl -n mmorpg-infra delete pod etcd-1`,
  没有任何 gate / scene / login 被 fence。
- **首次从旧单副本切换**:旧的 `Deployment etcd` 用的是 emptyDir,里面的数据**不迁移**,也不需要迁移 ——
  那里只有 lease 绑定的节点注册键与 snowflake 槽位、killswitch 规则,没有任何玩家数据(玩家数据在 MySQL / Redis)。
  `infra-up` 会先 `kubectl delete deployment etcd --ignore-not-found` 再 apply StatefulSet
  (两者 kind 不同、名字相同,`apply` 不会回收旧 Deployment;而 Service 的 selector 会同时命中新旧 Pod,不删就是脑裂)。
  切换期间 etcd 短暂不可用;切完之后**所有节点必须重启一次重新注册**(node id 都在启动时重新申领,
  `kubectl -n <zone-ns> rollout restart deploy` 再 `rollout restart statefulset` 即可,SQL 写者是 StatefulSet)。killswitch 规则(`/mmorpg/killswitch/...`)如果有,需要重新 put。
- **`etcdctl` 怎么进**:不再有 `deploy/etcd`,用 StatefulSet 或指定成员:
  `kubectl exec -n mmorpg-infra sts/etcd -- etcdctl endpoint status --cluster -w table`(任一成员)或
  `kubectl exec -n mmorpg-infra etcd-0 -- etcdctl get --prefix --keys-only LoginNodeService.rpc/`。
- **PVC 生命周期**:删 StatefulSet 不删 PVC,删 namespace(`infra-down`)才删。`infra-down` → `infra-up` 之后是一套空 etcd,
  同样按上一条重启节点。
- **kind / minikube**:dev 档单节点也能跑(etcd 与 Kafka 的成员反亲和在 dev 档渲染成 preferred),但 PVC 要有默认 StorageClass(kind 自带 local-path)。
  staging / prod 渲染成 required(`Get-QuorumMemberAntiAffinityYaml`):3 个 etcd 成员、3 个 broker 两两不在同一节点,节点少于 3 个时多出的成员 Pending;
  发号器的 `etcd-id-secondary` / `etcd-id-registry` 只在 staging / prod 部署,清单里直接写 required。
  `infra-status` 现在会列 `sts` / `pvc` / `pdb`;etcd 起不来先看 PVC 是否 Pending。
- **维护:MVCC 历史压缩与镜像(P0-C,2026-11-05 阶段 2 收尾)**:etcd 不压缩就保留每个 key 的全部历史,本仓库每 zone 每秒约 6 个
  revision(Go 发号水位等),写到配额就 NOSPACE:新注册、失租重注册、gate 上报、发号水位全部失败。
  - **镜像**:官方 `quay.io/coreos/etcd:v3.6.16`,按 Quay 的清单列表摘要钉死(`etcd.yaml`、发号器两套、两份 compose 同一个引用,
    `tools/scripts/tests/etcd_maintenance_contract.tests.ps1` 守住)。以前的 `bitnamilegacy/etcd:latest` 是停更的归档(实为 3.6.1)。
    官方镜像是 distroless,**没有 shell**:`kubectl exec` 只能直接跑 `etcdctl`(上一条的写法照用),不能 `sh -c`、`df`、`curl`。
    数据目录是 PVC 下的 `data/` 子目录,挂载点从 `/bitnami/etcd` 改到 `/var/lib/etcd`,已有 PVC 里的数据照用。
  - **压缩**:只靠 etcd 内置的自动压缩(`ETCD_AUTO_COMPACTION_MODE=revision`、保留 1000000 个 revision,每 5 分钟一次;与 compose 同值,
    已定(2026-11-12),压测出基线后可调:依据是 [etcd 运维手册](../../docs/ops/etcd-maintenance-runbook.md) §3 的历史窗口推算与盘余量判据),配额 3GiB。阶段 1 的 CronJob `etcd-compact`(`etcd-maintenance.yaml`)退役:`infra-up` 不再下发它,
    并在 apply `etcd.yaml` 之前删掉以前留下的 CronJob 与 ConfigMap `etcd-maintenance-scripts`。
  - **告警**:`deploy/k8s/etcd-alerts.yaml`(无主、库文件到配额 80% / 95%、增长过快、碎片过半等,照 etcd 官方 mixin),
    三套 etcd 的 Pod 模板都带抓取注解。
  - **已有集群换镜像会逐个滚动 3 个成员**:先核对每个成员的 `etcd --version`(3.5.x 要先升到 3.5.32+);C++ etcd 流重建
    (`docs/design/grpc-muduo-transport.md` §10.2 第 2 批)还没有「重启成员后零重注册」的运行证据,有 C++ 节点在跑的集群把这次滚动放进
    全栈维护窗口。全新集群(未上线前的首次部署)没有这个问题。
  - defrag 只手工、逐成员做;NOSPACE 的处置顺序、compose 环境的手工压缩与部署前置,全在 `docs/ops/etcd-maintenance-runbook.md`。

## snowflake 缓存目录 / PlayerId 号段 / data_service 全局库(2026-09-08,node-id-overhaul-plan §3.5 / §6 / §2.0c)

生成器(`tools/scripts/k8s_deploy.ps1`)与静态 manifest 新增的键。凡是"脚本常量 + 静态文件写死"的组合,改一处必须同步改另一处。

- **`SnowflakeCacheDir: /tmp/snowflake`**(`scene-manager` 的 Go ConfigMap)。路径常量在脚本顶部 `$SnowflakeCacheDir`;
  `manifests/go-svc/scene-manager.yaml` 在同一路径挂一个 **`emptyDir`**(卷名 `snowflake-cache`)。它是每个 Pod 自己的启动期草稿 ——
  etcd 不可达时凭它续用上次的槽位(2h 内),不跨 Pod 共享、不需要持久卷,Pod 重建就重新申领。Go 默认的 `../../run/snowflake`
  在容器里落到 `/run/snowflake`,能不能写取决于镜像是否以 root 跑、根文件系统是否只读,部署侧不赌这个。
  `scene-manager.yaml` 的 `mountPath` 是写死的(脚本不替换),改 `$SnowflakeCacheDir` 时一起改。
  申领槽位的只剩 scene-manager(scene_id):login、guild、match 只由发号器发号,ConfigMap 不写 `SnowflakeCacheDir` / `ClusterId`,
  清单不挂这个卷;C++ 的槽位客户端早已删掉,gate / scene / battle 的 Deployment、Fleet、StatefulSet 也不再注入 `SNOWFLAKE_CACHE_DIR`、
  不挂这个卷(login、guild 与 C++ 节点的残留都在 2026-11-12 删掉;`tools/scripts/tests/id_issuer_deploy_contract.tests.ps1` 守住)。
- **login ConfigMap 新增 `DataServiceRpc` + `IdSegment`**:`DataServiceRpc` 走 etcd 发现 `dataservice.rpc`,`Timeout: 3000`,
  `NonBlock: true`(弱依赖:data-service 没起 login 照常起服);`IdSegment: { Enabled: true, Step: <go/login/etc/login.yaml 的 IdSegment.Step> }`。
  `Enabled` 必须**显式写 true**(整块不写 = 发不出 id,建角一律失败);`Step` 从服务 yaml 取,`Enabled` 是部署决策,模板里写死并注释。
  后果:**建角要求 data-service 可达**,领段失败即建角失败,没有回退。
  data-service 目前仍按 zone namespace 各部署一份(`$GoSvcCatalogue` 里不是 Global),但 go-zero 发现键 `dataservice.rpc` 不分 zone、全局库也只有一份 ——
  多实例是设计内的:每个实例从自己预留的块里切段,预留靠两份记录上的 CAS 仲裁(`go/data_service/internal/idissuer`),不需要改。
- **data-service ConfigMap 新增 `SnapshotMySQL` / `Schema` / `Kafka`**(以前没有这三段,Go 默认 `127.0.0.1:3306/testdb`,K8s 上必然连不上,三个 store 置 nil):
  - `SnapshotMySQL`:`mysql.<InfraNamespace>:3306`,用户名取模板账号 `MMORPG_MYSQL_USER`(dev 回落 root),口令写空串、不指名变量
    (常驻进程是写者,用 runtimeConfigSecret 里的槽位账号;直接挂这份 ConfigMap 的 route-tool Job 只用库名、后端与映射,账号来自 schema 身份),
    `DBName` = 脚本顶部 `$GlobalDbName`(`mmorpg_global`,刻意不叫 testdb)。
  - `Schema.AutoMigrate`:所有档位固定 `false`,不镜像服务 yaml(服务 yaml 的 `true` 是本机口径)。常驻 data_service 见到 `true` 直接 panic,
    表只由 `data-service-migrate` Job 建(`data_service -f /app/etc/data_service.yaml -migrate`)。
  - `Kafka`:brokers `kafka.<InfraNamespace>:9092`;topic 名 / 分区数 / 消费组 / 保留期全部从 `go/data_service/etc/data_service.yaml` 取
    (2026-11-06 起两个审计 topic 的分区数只许加:broker 上少于配置时 `EnsureTopics` 原地加,多于配置照收)。Kafka 不可达不影响 RPC,只记日志并后台重试。
  - `Kafka.TopicGeneration`:同样从服务 yaml 镜像(当前 `1`),有效 topic 名 = `<基名>_g<N>`,当前集群消费第几代 topic 在 ConfigMap 里一眼可见;
    加分区直接改配置的分区数;减分区才要这个数 +1,见下面「Kafka 审计 topic 预建」。
  - `IdSegment`:`AllowAutoSeed` dev 档取服务 yaml 的值(`true`),staging / prod 固定 `false`(与 `Schema.AutoMigrate` 同一条纪律;为什么见 [发号器运维手册](../../docs/ops/id-issuer-runbook.md) §2);
    `Tags` 与服务 yaml / Go 的 `DefaultIdSegmentTags` 同一份清单,新增永久身份三处同加(`id_issuer_deploy_contract.tests.ps1` 钉住);
    `Issuer.Region` 是 `-Region` 的地域码,所有档位都写(见下面「逻辑库和角色护栏的部署」);`Issuer` 的三组地址只在 staging / prod 写:两份本地预留记录分别放 `etcd` 和 `etcd-id-secondary`(`manifests/infra/etcd-id-secondary.yaml`,`infra-up` 非 dev 档部署),
    第三份在全世界共用的全局号源登记处 `RegistryEtcd`(`-IdRegistryEtcd`;托管它的集群带 `-HostIdRegistry`,`infra-up` 部署 `manifests/infra/etcd-id-registry.yaml`)。
  - `manifests/go-svc/data-service.yaml` 的 Deployment **2026-10-08 起是 2 副本 + RollingUpdate(maxSurge 1 / maxUnavailable 0)+ 反亲和 + 同文件 PDB**
    (docs/design/no-single-node-horizontal-scaling-20261001.md §4)。以前钉成 `Recreate` + `replicas: 1` 的理由(快照去重靠「单条语句 + 间隙锁」,
    两个实例互相等锁)已经过时:去重现在是唯一键 `uk_snapshot_guid_nz` + ON DUPLICATE KEY;消费者是 consumer group,分区在实例间独占分配;
    发号由发号器在 etcd 上按 CAS 预留整块、各副本各发各的块(docs/ops/id-issuer-runbook.md),副本之间不等锁。多副本的两个服务侧前提:常驻进程不跑迁移(`Schema.AutoMigrate=true` 直接拒启,表由下一条的 `data-service-migrate` Job 建);ConfigMap 写 `Store.Required: true`,store 装配不起来就拒启。
  - **建表改由 `data-service-migrate` Job 做**(2026-10-30 起发号不用数据库,迁移不再种号段行;`manifests/go-svc/data-service-migrate.yaml`,目录条目 `MigrateJob`):
    `Apply-OneGoSvc` 在 ConfigMap 之后、Deployment 之前 apply 它,staging / prod 恒等它 Complete(与 trade / friend 同一条门禁)。
    每个 zone 各跑一份,迁的是同一批库,由 `GET_LOCK` 串行;锁忙以退出码 3 重试。已经齐全、K 对得上的库直接跳过,返回 0,不换 generation,所以重复跑不会失败。半成品库以退出码 1 失败,要人工处理。以前这一步靠人手工跑 `-migrate`,全新集群上没人跑。
  - 连接预算:data-service 每实例 = 流水库两个池 + K × 目录每片(名字、账号目录、路由各一个池)+ 每个存档库一个池,
    按 zone 数 × 副本数计入总账。怎么加总、`max_connections` 怎么取,见下面「MySQL 连接总账」一节,不要在这里手算。
- **目录和流水库预建**:`infra-up` 的 `mysql-init-sql` ConfigMap 现在多生成一份 `02_k8s_global_db.sql`
  (按 `-DirectoryLogicalShards` 建目录各片和 `mmorpg_global_ledger`,各 `GRANT ALL ... TO 'appuser'@'%'`),data-service 的 `-migrate` 在目录片建账号、名字、路由的表,
  在流水库建 `transaction_log` / `player_snapshot` / `rollback_audit_log`。全集群一份,不按 zone 拆。K=1 时目录库就是 `mmorpg_global`。
  initdb 只在 mysql PVC 为空时执行:**存量 PVC 要手工执行这两句**
  (`kubectl exec -n mmorpg-infra deploy/mysql -- sh -c 'mysql -uroot -p"$MYSQL_ROOT_PASSWORD" -e "CREATE DATABASE IF NOT EXISTS mmorpg_global; GRANT ALL PRIVILEGES ON mmorpg_global.* TO '"'"'appuser'"'"'@'"'"'%'"'"';"'`,`mmorpg_global_ledger` 同样一句,K>1 时每片一句),
  否则 data-service 只剩 `schema auto-migrate failed`,login 建角全部失败。
  本地 compose 的对应物是 `deploy/mysql-init/00_init_zone_dbs.sql` 顺带建的 `testdb`、`testdb_ledger` 和 `mmorpg_global`、`mmorpg_global_ledger`,同样只对空数据卷生效。
- **地域存档库预建(2026-11-06,A17b;2026-11-11 A17c 起不再建 zone 库)**:`01_k8s_player_store_dbs.sql` 按 `-Region`、`-PlayerStoreShards` 建本地域的存档库(dev 缺省 `player_store_1000000_db`)。
  同样只对空数据卷生效。项目未上线,**存量 dev 环境切到 A17b / A17c 一律清空重建**:`dev_tools.ps1 -Command k8s-all-down` 删掉各 namespace(PVC 随之删除),再 `k8s-all-up`。
  不清的话 `db-migrate` Job 因存档库不存在以退出码 1 失败,部署停在 db、data-service 之前,不会新旧混跑;不要为了绕过它手工建库。
  口径见[总体方案 §7.2](../../docs/design/player-data-tidb-scaling-plan.md)「切换口径」。
- **发号器的恢复与全局库无关**:发号器不用 `mmorpg_global`,恢复全局库不再影响发号。发号器的预留记录在本地两套 etcd 和全局号源登记处里,世界第一次部署要开启登记处(`-id-registry-open`),
  每个新地域要显式初始化一次(`-id-issuer-init`);丢数据、从备份恢复走 `-id-issuer-recover`,处理见 [发号器运维手册](../../docs/ops/id-issuer-runbook.md)。记录不全时 staging / prod 拒绝发号,把决定留给人;dev 档会自动补。
  **登记处不许从备份恢复**。
- **地域码绑定到 K8s 集群(2026-11-11)**:登记处把每个地域码绑定到「部署身份 + 两套本地 etcd 的集群号」(设计 §6.3)。部署侧两件事:
  - **data-service 读集群身份**:部署身份是 `kube-system` 命名空间的 UID,data-service 运行期用 ServiceAccount `data-service` 经 K8s API 读
    (只有 staging / prod 读,dev 不读)。权限在 `manifests/go-svc/data-service-identity-rbac.yaml`:ServiceAccount、全集群一份只读 `namespaces/kube-system`
    的 ClusterRole `mmorpg-cluster-identity-reader`、每个 zone 一个 ClusterRoleBinding `mmorpg-cluster-identity-<zone 命名空间>`。`Apply-OneGoSvc` 在
    data-service 的 StatefulSet 之前 apply,所有档位同一份;`zone-down` 删命名空间时一并删本 zone 的 ClusterRoleBinding。Pod 不能关
    `automountServiceAccountToken`;以后给 zone 命名空间加限制出口的 NetworkPolicy,要放行 data-service 到 API server。
    RBAC 晚于 StatefulSet 时,第一次预留读身份拿到 403,上报 `identity_error`,不写任何记录,下次预留再读。
  - **三套 etcd 的引导令牌带集群 UID**:`etcd`、`etcd-id-secondary`、`etcd-id-registry` 的令牌是 `mmorpg-etcd[-id-secondary|-id-registry]-<infra 命名空间>-<kube-system UID>`。
    etcd 的集群号只由 peer 地址和引导令牌算出,以前令牌只带命名空间,同一份清单部署到两个 K8s 集群集群号完全相同,地域码绑定分不出两套环境。
    `infra-up` 在第一个写操作之前用 `kubectl get namespace kube-system -o jsonpath={.metadata.uid}` 读 UID,读不到就拒绝,什么都不写;
    部署账号要有读 `namespaces/kube-system` 的权限。DryRun 不连集群,令牌里是全零的标记值,输出行 `Kubernetes cluster uid: ... [dry-run marker]`。
    已有数据的 etcd 忽略引导令牌,改它只触发一次滚动重启,集群号不变;有 C++ 节点在跑的集群,主 etcd 这次滚动按上面「已有集群换镜像会逐个滚动
    3 个成员」的口径放进全栈维护窗口。项目未上线,首次部署没有这个问题。
  - **登记处双向 TLS**:`etcd-id-registry` 的客户端口是 https 并要求客户端证书(`--client-cert-auth`)。探针和 Prometheus 走单独的 http 指标口 2381(`--listen-metrics-urls`)。
    证书由运维签发并预置:托管集群 infra 命名空间的 Secret `etcd-id-registry-tls`,各 zone 命名空间的 Secret `id-registry-client-tls`,键都是
    `ca.crt`、`tls.crt`、`tls.key`。data-service 把客户端证书挂在 `/etc/mmorpg/id-registry-tls`,staging / prod 的 ConfigMap 模板在 `IdSegment.Issuer.RegistryTLS`
    写这三个路径;常驻进程读的是运维预置的配置 Secret,那里同样要写。`infra-up -HostIdRegistry` 和 staging / prod 部署 data-service 时,
    在写操作之前核对对应的 Secret 在、三个键都有值,缺了就拒绝;DryRun 只打 `[dry-run] would check that Secret …`。dev 没有登记处 TLS。
  - **换码(`-IdIssuerRegion`)**:发号器地域码缺省等于 `-Region`。换码之后(发号器手册 §4.4、§4.5)给 `-IdIssuerRegion <新码>`,只换 data-service 的
    `IdSegment.Issuer.Region` 和 `MMORPG_ID_ISSUER_EXPECTED_REGION`;存档库名、`MMORPG_DB_ALLOWED_DATABASES` 的核对和 login 的 `Placement.Region` 仍按 `-Region`,
    老玩家的存档库不动。不粘滞:换码之后这个地域每次部署都要照传,`dev_tools.ps1` 转发。
- **guild 的 ConfigMap 带 `DataServiceRpc` + `IdSegment`**(清单与 ConfigMap 2026-10-16 补齐,见下文「帮会 guild」一节):guild_id 号段与 PlayerId
  走同一个 `AllocateIdSegment`(不同 `biz_tag`),op_id 走 `guild_asset_op`,都没有回退号源。guild 不申领 snowflake 槽位,
  ConfigMap 不写 `ClusterId` / `SnowflakeCacheDir`,清单不挂 `snowflake-cache`(2026-11-12 删)。

## 逻辑库和角色护栏的部署(2026-10-31,批 K1;未编译、未在集群上验证)

设计 [docs/design/horizontal-scale-logical-db.md](../../docs/design/horizontal-scale-logical-db.md)。写路径入口的 `Assert-LogicalDbPreflight` 先于任何写操作核下面的参数,打一行 `Logical databases: directory_shards=... directory=... ledger=... id_region=... sql_clusters=... default_cluster=...`。

| 参数 | dev | staging | prod | 写到哪 |
|---|---|---|---|---|
| `-DirectoryLogicalShards` | 缺省 1 | 必须显式,64 的约数 | 必须显式 64 | data-service 的 `Directory.LogicalShards`、`mysql-init-sql` 的片库、连接总账 |
| `-PlayerStoreShards` | 缺省 1 | 必须显式,1..1000 | 必须显式,1..1000(TiDB 档初值 64) | login 的 `Placement.StorageShards`、`MMORPG_DB_ALLOWED_DATABASES` 必须恰好列出的本地域存档库、go/db 与 data-service 每库的存档库池、`mysql-init-sql` 的存档库、连接总账 |
| `-Region` | 缺省 0 | 必须显式,1..63 | 必须显式,1..63 | data-service 的 `IdSegment.Issuer.Region` |
| `-SqlClusters`、`-SqlDefaultCluster` | 留空时单集群 `main` | 同左 | 同左 | 各写者的 `DbPlacement` 段、registrar init 的 `MMORPG_DB_PLACEMENT` |

都不粘滞:每次部署照传,`dev_tools.ps1` 同名转发。灾难恢复后起服同样要照传,见 [PITR 手册](../../docs/ops/mysql-backup-pitr-runbook.md) §4.0。

- **目录分片**:K=1 目录库是 `mmorpg_global`,否则 `mmorpg_global_00..`;流水和快照总在 `mmorpg_global_ledger`。AccountDirectory、PlayerName、RouteStore 的池每片一个,ConfigMap 里的上限 = `max(2, ceil(服务 yaml 的值 / K))`(`Get-DirectoryShardPoolLimit`),K=64 时每片 2 条,服务 yaml 写的是 K=1 的预算。
- **`DbPlacement` 段的位置**:guild、trade、friend、player-inbox 在 `MySQL` 下,match 在 `GlobalMatch` 下,data-service 在 `SnapshotMySQL` 下,chat、mail、rank、db 在顶层。默认集群的地址必须等于 `-GlobalAuthorityTiDBHost`。login、gateway 写区域 MySQL 上的 `mmorpg`,不走映射,registrar init 也不带 `MMORPG_DB_PLACEMENT`。
- **角色护栏**:data-service 的 `RoleFence.Participants` 列全部六个参与者,经 infra namespace 的 Service 直连。它们大多不写 go-zero 的 `Etcd.Key`(D-13),etcd 上发现不到。密钥走 `domain-service-secrets`,由部署补齐、全集群同值,清单见 [K8s 开服手册](../../docs/ops/k8s-open-server-runbook.md) §1。
- **data-service 的名册**:`Assert-DataServiceRosterSchemas` 在 apply 之前核 boot 名册恰好是片库、流水库和 `MMORPG_DB_ALLOWED_DATABASES`,对不上就拒绝。Pod 里 data_service 启动时同样核一次。
- **告警**:`deploy/k8s/logical-db-alerts.yaml`,与 `owner-epoch-alerts.yaml` 同法安装,抓取前提写在文件头。`WriterGateFrozenTooLong`(`writer_frozen_seconds` 超过 2 分钟)是搬库工具被杀的主要信号,处置见[搬库手册](../../docs/ops/db-move-runbook.md) §6;排空期间也会响,按排空计划静默;大库的搬库窗口里要做一次全量比对(2026-11-12 起),超过 2 分钟时同样会响,先确认工具是不是还在跑。
  ```bash
  kubectl apply -n observability -f deploy/k8s/logical-db-alerts.yaml
  ```
- **运行配置**:ConfigMap 是渲染模板,常驻进程实际用运维预置的 `runtimeConfigSecret`,schema Job 用 `schemaConfigSecret`。这些新段要抄进去,见开服手册 §1。
- **schema Job 的账号**:`schemaPermissionSecret` 的 `principal` 所有 Job 都读,`dsn` 只有 guild、mail、rank 读(`MMORPG_GUILD_SQL_DSN`、`MMORPG_MAIL_SQL_DSN`、`MMORPG_RANK_SQL_DSN`),两个键是同一个账号,对不上时 Job 报 `authority SQL restricted principal mismatch`。`Add-SchemaPermissionManifest` 负责注入,块式和流式的 `configMap` 都认。
- **schema Job 的 `DbPlacement`**:`-migrate` 靠它看 `state=MOVING`,漏了就可能在搬库期间跑 DDL。staging、prod 的 schema Job 由 `Add-SchemaPermissionManifest` 注入 `MMORPG_DB_PLACEMENT_REQUIRED=1`,`schemaConfigSecret` 没有这一段时 `-migrate` 拒绝运行。dev 不注入。go/db 的 `db-migrate` Job 同样注入;手工跑 `cmd/migrate -command up` 时,staging、prod 自己设 `MMORPG_DB_PLACEMENT_REQUIRED=1`,配置文件同样带 `DbPlacement` 段。
- **存档库清单**:`MMORPG_DB_ALLOWED_DATABASES` 所有档位都要显式给,没有回落值。`zone-up` / `all-up` 部署 Go 服务时 `Assert-LogicalDbPreflight` 在任何写操作之前核,没给就拒绝。
- **地域码**:`-Region` 除了写 ConfigMap 模板,还注入 data-service 主容器的 `MMORPG_ID_ISSUER_EXPECTED_REGION`,data_service 启动时比对它和实际读到的配置,不一致拒启。验收要核 Pod 里生效的配置,见开服手册 §7。

## 写者 Pod 的启动目录、迁移和回收(2026-10-31;未在集群上验证)

写者是 db、data-service、login、gateway 和 infra namespace 的全局服务,都是 StatefulSet:Pod 序号就是写者名册的槽位,每次启动在同一槽位上换代,名册不随启动消耗([写者名册换代](../../docs/design/writer-roster-exhaustion-20261106.md) §5)。`k8s_deploy.ps1` 在 apply 之前删掉换类型之前留下的同名 Deployment(`Remove-LegacySqlWriterDeployment`),等就绪按 StatefulSet 等。名册、账号和处置步骤在[开服手册](../../docs/ops/k8s-open-server-runbook.md) §1、§5、§9。

- **私有子目录**:控制文件都在 emptyDir 挂载根下的 `private` 子目录。Memory 介质的挂载根是 `drwxrwsrwt`、属主 root,过不了 `checkPrivateControlDirectory`(目录本身不能被组或其他人写,只有父目录能靠 sticky 放行),Java 的 `WriterAuthority` 还要求属主是自己,uid 10001 也改不了挂载根的权限。init 用 `umask 077; mkdir -p` 建 grant、runtime 下的子目录,主容器建消费目录(Java 在镜像入口)。不需要 root 容器。路径:

  | 东西 | init 写 | 主容器读 |
  |---|---|---|
  | 启动 grant | `/run/sql-writer/grant/private/boot-grant.json` | 同左(`MMORPG_SQL_WRITER_GRANT_FILE`) |
  | 消费标记 | 不碰 | `/run/sql-writer/consume/private`(`MMORPG_SQL_WRITER_CONSUME_DIR`) |
  | 选中配置 | `/run/sql-writer/runtime/private/<配置文件>` | `/app/etc/private/<配置文件>`,Java 是 `/app/config/private/application-k8s.yaml`(`SPRING_CONFIG_ADDITIONAL_LOCATION`) |
  | SQL 环境文件 | `/run/sql-writer/runtime/private/env/<变量名>` | `/app/etc/private/env/<变量名>` |

  调试栈(`sql_boot_catalog_docker.ps1`)靠 root chown,路径不变。
- **registrar 的后端档位**:`Add-SqlWriterBootManifest` 给 init 注入 `MMORPG_SQL_BACKEND`,全部写者都取 `-DatabaseBackend`。2026-11-06 起 login、gateway 也一样:它们登记的 `mmorpg` 在全球权威入口上,见下一节。
- **首次部署先跑 Job**:名册里的 `generation` 由迁移 Job 随机生成,所以名册定不下来就没法起进程。迁移 Job 这一步只读目录条目的两个 schema Secret,不读名册。全局服务本来就分 Prepare 和 Workload 两步;zone 里的 db、data-service 用 `-SqlSchemaOnly` 走同一个 Prepare,tidb 档还跑网关的 `gateway-schema`(另读 gateway 条目的 `registrarImage`)。Job 重复跑是幂等的,不需要清库。目录缺名册时,不带这个开关的 `zone-up` 在写任何东西之前拒绝。
- **`db-migrate` Job**(`manifests/go-svc/db-migrate.yaml`,目录条目 `MigrateJob`、`MigrateImageName`):存档库的表和闸门表只有 go/db 的 `cmd/migrate` 建。它不在服务二进制里,镜像是单独的 `mmorpg-db-migrate`(`go_svc_image.ps1` 的 `db-migrate` 条目)。逐库迁 `MMORPG_DB_ALLOWED_DATABASES` 列出的全部存档库,因为 data_service 的写资格覆盖它们;排在 db、data-service 的 Deployment 之前(`Get-ZoneScopedGoSvcNames`)。退出码:0 成功,3 锁忙重试,1 失败(FailJob),4 迁移成功但有要人工过目的漂移,记一行告警接着迁。库不存在就失败,不带 `-create-database`。
- **写者 Pod 回收**(`manifests/go-svc/sql-writer-pod-reaper.yaml`,`Apply-SqlWriterPodReaper`):写资格一次性,写过之后主容器一重启就拒启,Pod 自己恢复不了。写者的入口脚本看到消费标记就以退出码 78 退出。每个跑写者的 namespace 一个 CronJob,每分钟删一次带 label `mmorpg.io/sql-writer=true`、主容器上一次以 78 退出的 Pod,StatefulSet 按同一序号建新 Pod,新 Pod 在同一槽位上换代。还没写过就退出的进程(依赖没就绪)没有标记,容器原地重启接着用这份写资格,不删。Java 读的时候就消费,gateway 任何一次重启都是 78。init 反复失败的 Pod(副本数比名册槽位多、同序号另一个 Pod 抢先注册)这里看不到,不删,由告警 `SqlWriterRegistrarFailing`(`logical-db-alerts.yaml`,要 kube-state-metrics)覆盖。权限只有这个 namespace 的 `pods` 的 get、list、delete,非 root。官方 kubectl 镜像没有 shell,所以拆成 init(`kubectl get` 经 `/go-runner` 写文件)和主容器(`kubectl delete -f`)两步。删多少次都不消耗名册,`k8s_deploy.ps1` 只要求槽位数 ≥ 副本数。kind 上要先把镜像载入节点,或者保证节点能访问 `registry.k8s.io`。
- **缩容收尾**(`manifests/go-svc/sql-writer-slot-retirer.yaml`,`New-SqlWriterSlotRetirerManifest` / `Apply-SqlWriterSlotRetirer`,设计 `docs/design/writer-roster-exhaustion-20261106.md` §5.9):缩容之后被缩掉的序号没有下一代来换代,它们在每个逻辑库的末代由这份 CronJob 结束。每个写者 StatefulSet(Go 的稳定版与 `<svc>-canary`、Java 的 gateway)一份,名字 `sql-writer-slot-retirer-<StatefulSet>`,和写者清单一起在任何集群写操作之前渲染,写者 apply 之后紧跟着落地。每 5 分钟跑一轮 `writer_authority -command retire-removed-slots`:先读副本数与名册里被缩掉槽位的在役一代,再看这个序号的 Pod 对象没了才按非 run 的 RETIRE 结束;闸门冻结、排空 run 开着时跳过。只结束本 namespace 的工作负载登记的一代:注册器登记时把自己的 ServiceAccount 连同 UID 记进 REGISTER(`registered_by`,运行期用 SelfSubjectReview 读,要 K8s 1.28+,写者不用加 RBAC),收尾读回来和本 namespace 现在同名 ServiceAccount 的 UID 比,对不上记 `registered-elsewhere`、不动它、这一轮失败 —— 这份 CronJob 连同名册和账号被备份恢复或克隆到另一个集群时,不会把正式集群在役的写者结束掉。凭据和这个写者 init 里的 registrar 一样(同一镜像、名册 Secret、注册账号 Secret、库映射),不挂运行配置;集群权限只有这一个 StatefulSet、pods 与 serviceaccounts 的 get。定时这一份是兜底:写者副本数变小时,`Complete-SqlWriterScaleDown` 在 apply 之后按它的模板当场起 Job(`kubectl create job --from=cronjob`),等日志汇总行 `pending=0` 才往下走(门禁同迁移 Job),部署结束就可以开排空;没做完只警告,不中断部署。金丝雀收尾删 `<svc>-canary` 之后,`Complete-SqlWriterCanaryRemoval` 同样当场跑一轮(不看门禁),做完才删这份 CronJob 与它的 RBAC,没做完留给下一次部署。手工起的 Job 不算进 CronJob 的历史上限,靠 `ttlSecondsAfterFinished: 86400` 回收。一直不成功由告警 `SqlWriterSlotRetirerFailing`(`logical-db-alerts.yaml`,要 kube-state-metrics v2.3+)覆盖。

## `mmorpg` 库在全球权威入口上,集群内 MySQL 只做 dev 夹具(2026-11-06~10,批 A;未编译、未在集群上验证)

设计见 [去单点总纲](../../docs/design/no-single-node-horizontal-scaling-20261001.md) §6。`mmorpg` 上是 Java 网关的区目录、公告、白名单和这个库自己的写者闸门,login 也作为写者登记在这里。以前它是最后一个只放在 infra 单实例 MySQL 上的逻辑库。

- **网关连哪里**(`Resolve-GatewaySqlMode`,写路径入口 `Assert-LogicalDbPreflight` 与 ConfigMap 生成共用这一处):
  - JDBC 主机就是 `-GlobalAuthorityTiDBHost`。和 Go 服务一样所有档位都要显式给,不再回落 infra MySQL:回落了,网关写 infra MySQL 上的 `mmorpg`,login 写入口上的 `mmorpg`,同一个库分成两份。
  - 档位跟 `-DatabaseBackend`,写成 `mmorpg.sql.backend`,两档都是 `mmorpg.run-mode: prod`(与 jar 内缺省一致),不靠 dev 模式放宽核验。规则在 `java/authority_jdbc` 的 `AuthorityDataSource.Backend.resolve`,网关与 auth 共用:
    - tidb 档:每条物理连接核对端是真实 TiDB 并固定强会话,`require-tidb: true`;
    - mysql 档(2026-11-11 起,MySQL 主从省钱档,任何档位都可用):每条物理连接核对端是可写的 MySQL 主库(版本串与 `version_comment` 里没有 TiDB,`read_only`、`super_read_only` 都是 0),会话固定 RC 加严格模式,不发 `tidb_*` 语句,与 Go 的 `authoritysql` 同一判据。`require-tidb` 只对 tidb 档有意义,这里写 `false`。
    - 本机 compose 与调试栈仍用 `require-tidb: false` 加 `run-mode: dev` 的放宽口径,不受影响。
- **写者**:login、gateway 的 registrar 档位跟 `-DatabaseBackend`,init 注入 `MMORPG_DB_PLACEMENT`,和其余写者一样按库映射拨号。
- **建表 Job `gateway-schema`**(`manifests/java-svc/gateway-schema.yaml`,`New-GatewaySchemaJobManifests` / `Invoke-GatewaySchemaJob`),tidb 档和外部 MySQL 主库都跑,`MMORPG_SQL_BACKEND` 跟着档位;只有入口是集群内单实例 MySQL 时不跑:
  - 网关没有 Go 的 `-migrate`。Job 跑 `writer_authority -command prepare-schema -schema mmorpg -ddl-file /app/gateway-schema/schema.sql`:闸门表走与其余逻辑库同一份 `authoritysql.EnsureCatalogSchema`;业务表和种子行执行网关的 `schema.sql`,脚本把它原样渲染进 ConfigMap `gateway-schema-sql`。`-ddl-file` 只认 `CREATE TABLE IF NOT EXISTS` 与 `INSERT IGNORE INTO`,表名不许带库名,有一句不合格整份拒绝,重跑无害。
  - 2026-11-12 起 `-ddl-file` 可以重复,这个 Job 传两份:网关的 `schema.sql` 之后是 login 的口令凭据表 `go/login/model/password_auth_schema.sql`(ConfigMap 的键 `login-password-auth.sql`;口令登录没开时也建,空表无害)。来源清单在 `Get-MmorpgSchemaDdlFiles`。拆句识别引号,列注释里可以有分号。**registrar 镜像要用这之后构建的**:旧镜像传两份时只执行后一份,网关的表不会建。
  - 镜像是 boot 目录 gateway 条目的 `registrarImage`(按摘要固定,`writer_authority` 就在里面);DSN 与主体出自同一个 `schemaPermissionSecret`(键 `dsn`、`principal`),网关常驻账号不给 DDL 权限。
  - 排在网关 Deployment 之前;staging、prod 与 `-SqlSchemaOnly` 恒等它完成,失败或超时中断发布;dev 只在 `-WaitReady` 下等。`zone-up` 开头(名册检查旁边)先渲染一次,目录条目不对在任何写操作之前拒绝。
  - `mmorpg` 全区共用,每个 zone 的 `zone-up` 各跑一次,语句都是幂等的。
- **集群内单实例 MySQL**(`manifests/infra/mysql.yaml` 与 `mysql-init-sql`,`Test-InfraMysqlInUse`):1 副本、没有主从,只当 dev、kind 的夹具。
  - 只在 dev 的 mysql 档、入口就是 `mysql.<infra>:3306` 时部署;这时 `mmorpg` 由 mysql-init 的 `gateway_tables.sql` 建,不跑 `gateway-schema`。那份脚本里的四张业务表与建表 Job 执行的两份 DDL 文件逐句相同,`logical_db_deploy_contract.tests.ps1` 钉住,改的时候两边一起改。
  - tidb 档不部署它。staging、prod 把入口写成它,或者入口是它却选了 tidb 档,都在写之前拒绝。
  - 已经部署过的不会被删,PVC 留给手工处理。项目未上线,旧环境按开服手册重建。
  - 迁移 Job 的 init 容器 `wait-sql` 等这次实际的入口(`SQL_HOST`、`SQL_PORT` 由 `Get-SqlEntryEndpoint` 替换);脚本只在入口是集群内 MySQL 时先等 `deploy/mysql` 就绪。
- **连接总账**:上限跟着连接实际打到的服务器走(`Resolve-MysqlLedgerLimit`,2026-11-12 起)。tidb 档一律对照 TiDB 规划预算(打印行 `limit=tidb_budget`);mysql 档连集群内那台 MySQL(只在 dev)时对照 `mysql.yaml` 的 `max_connections`(`limit=mysql_manifest`);mysql 档连外部主库时对照 `-MysqlMaxConnections`(`limit=mysql_external`),staging、prod 不给就在写操作之前拒绝,dev 不给时仍按 `mysql.yaml` 的值比并标成 `limit=mysql_manifest_assumed`。
- **运维要准备的**(开服手册 §1、§5):
  1. TiDB 上预建 `mmorpg`,与其余逻辑库同一口径显式写排序规则;schema 账号对它有 DDL 权限。
  2. boot 目录的 gateway 条目带 `schemaPermissionSecret` 和 `registrarImage`。
  3. 网关、login 的 `runtimeConfigSecret` 按 TiDB 入口重做:网关的 JDBC URL 指向入口,`mmorpg.sql.backend` 跟 `-DatabaseBackend`、`mmorpg.run-mode: prod`,tidb 档 `mmorpg.sql.require-tidb: true`。ConfigMap 只是模板,写者 Pod 读的是这份 Secret。
  4. 先 `zone-up -SqlSchemaOnly` 让 Job 种下 `route_meta.generation`,再按它写 login、gateway 的名册(锁原语 `SELECT_ONLY`)。

## 全局服务的部署顺序(2026-10-30;未在集群上验证)

全局池 Go 服务的启动依赖 data-service,而 data-service 是 zone 级服务,所以全局服务分两步部署。`zone-up` 从不写 infra namespace 里的全局服务。

| 启动时依赖什么 | 谁 |
|---|---|
| `data_service.GetMergedZones`,等 60 秒读不到拒绝启动 | guild、trade、match |
| 阻塞拨号 mail | rank |
| 都不依赖,而 gate 的依赖门要等它 | client-rpc-router |

各服务只建、只读自己的库,不再核别的服务的表。chat、mail、friend、player-inbox 连 data_service 是非阻塞的,它没起时照常启动,用到时回错误;排在第 3 步是为了少一轮重启。

顺序:

1. 基础设施阶段:全部全局服务的 ConfigMap 与迁移 Job,client-rpc-router 连进程一起起(目录字段 `StartsBeforeZones`)。
2. 第一个 zone:`data-service-migrate`、data-service 与其余 zone 级服务。
3. data-service 就绪之后:其余全局服务的进程。等 data-service 的门禁与迁移 Job 相同:staging / prod 恒等,dev 只在 `-WaitReady` 下等。dev 不等时 Pod 可能先起来等依赖:进程还没写过就退出,容器原地重启接着用这份写资格,依赖就绪之后自己收敛,不烧名册。

每条命令怎么走:

- **`all-up`**:按上面的顺序,第 3 步在第一个 zone 之后做,其余 zone 不等它。
- **`infra-up`**:先看各 zone 有没有就绪的 data-service(`kubectl get deployment --all-namespaces`,只认 `<NamespacePrefix>-*`)。有就接着做第 3 步,这是升级路径;没有就只告警 `[GlobalGoSvc]Deferred:`,不失败。读失败 throw,读不到不等于没有。DryRun 不查集群,按「有」渲染。
- **`zone-up` / `all-up -SkipInfra`**:不碰全局服务。全局服务的进程还没起时告警 `[GlobalGoSvc]NotStarted:`。
- **全新集群分开跑**:`infra-up` → `zone-up`(第一个 zone)→ 再跑一次 `infra-up`。第二次 `infra-up` 对基础设施是空操作,Pod 模板没变就不用 `-ConfirmRedisCoreRestart`。

`-WaitReady` 不会死锁:基础设施阶段只等 client-rpc-router,其余进程的 `rollout status` 排在 data-service 就绪之后,而 data-service 只依赖第 1 步已经做完的迁移 Job。zone 的就绪不依赖这些全局服务(gate 等路由服与 scene,scene 等 scene-manager 与 data_service 的号段)。

guild、trade 有 `startupProbe`,预算 150 秒:gRPC 口在读到合服映射之后才监听,没有它 liveness 会抢在 60 秒的等待用完之前杀进程。全部 zone 都下线之后它们一旦重启就起不来:进程退出,回收 CronJob 删 Pod,新 Pod 领名册下一条再等 60 秒,每轮烧一条名册,直到第一个 zone 的 data-service 起来。下线全部 zone 时间长的话,把这些 Deployment 也缩到 0,别让它们空烧名册。

## 聚宝斋 trade:独占库 `mmorpg_trade` + `trade-migrate` Job(2026-09-14,port-decisions D-14 / docs/design/jubaozhai-market.md)

trade 是全局池服务(`$GoSvcCatalogue.trade`,`Global = $true`):`infra-up` / `all-up` 部署到 `mmorpg-infra` 一份,`zone-up` 跳过,顺序见上一节。

- **可达性**:只承诺路由服模式。客户端经 gate → `client-rpc-router` → trade;K8s 默认 `-GateRouterMode "0"`,
  此时 Deployment 起得来、探针绿,但玩家够不着(与 chat 同一已知缺口)。内部方法 `TradeAdmin.SeedListing` 不经 gate(gate 不认它的消息号),
  只在 `Mode ∈ {dev, test}` 时可用,否则回 gRPC `PermissionDenied`。
  **(2026-09-29 更正)** K8s 默认已改为 `-GateRouterMode "1"`(turn-based §22 D75,`k8s_deploy.ps1:163-164`),默认部署下 gate → `client-rpc-router` → trade
  这条路已接上,trade **按设计可达,但尚未在 K8s 上实跑补验**(D65 / D75 豁免的事后补验项)。前置:`client-rpc-router` 已随 `infra-up` 部署就绪;
  集群外玩家还需 `-ClientEntryMode external`(podip 下 gate 通告 PodIP)。以 `"0"` 回退运行的环境仍然够不着,见 Optional Flags 的 `-GateRouterMode`。
- **工作负载**:`manifests/go-svc/trade.yaml` = Service `trade`(50800)+ Deployment(`replicas: 2`、podAntiAffinity、grpc 探针、
  `preStop sleep 5`、Downward API `POD_IP`、metrics 9230)+ 同文件 PDB `trade-pdb`。ConfigMap `go-svc-trade-config` 由脚本生成。
- **ConfigMap 键**与 `go/trade/etc/trade.yaml` / `go/trade/internal/config` 逐字一致;契约值只从服务 yaml 取,且只在生成 trade 自己的 ConfigMap 时求值
  (yaml 缺键即 fail-closed,不会拖挂别的服务的 ConfigMap):
  - 从服务 yaml 取:`Name`、`Timeout`、`LeaseTTL`、`MySQL.DBName` / `MaxOpenConn` / `MaxIdleConn`、`DataServiceRpc.Timeout`、
    `Market.Scope` / `DefaultPageSize` / `MaxPageSize` / `MaxPage` / `MaxFavoritesPerPlayer`;`IdSegment.Step` / `MinStep` / `MaxStep` 有就镜像、没有就整行不写。
  - 部署侧写死:`ListenOn: 0.0.0.0:50800`、`Etcd.Key: ""`(D-13)、`ZoneId`(命令行 `-ZoneId`)、`MetricsListenAddr: ":9230"`、`KillSwitchPrefix: ""`、
    `MySQL.Host: mysql.<InfraNamespace>:3306`、用户名 = `MMORPG_MYSQL_USER` 注入值(dev 回落 root)、口令写空串(trade 是写者,运行配置里填槽位账号)、
    `DataServiceRpc.Etcd.Key: dataservice.rpc`(`NonBlock: true`,Breaker 关)、`IdSegment.Enabled: true`。
  - **按档位锁死**:`Mode` 与 `Schema.AutoMigrate` 只有 `-ReleaseProfile dev` 取服务 yaml 的值;staging / prod 固定 `Mode: pro`
    (SeedListing 造数入口关死)与 `AutoMigrate: false`(表只由 Job 建)。
- **建库**:`mmorpg_trade` 只登记在 `deploy/mysql-init/00_init_zone_dbs.sql`(`CREATE DATABASE ... utf8mb4_unicode_ci` + `GRANT ALL ... TO 'appuser'@'%'`),
  `infra-up` 的 `mysql-init-sql` ConfigMap 把整个目录原样带入;脚本**不**另生成建库 sql(D-14 第 5 条,`02_k8s_global_db.sql` 不是范式)。
  initdb 只在 mysql PVC 为空时执行:**存量 PVC 要手工执行**
  (`kubectl exec -n mmorpg-infra deploy/mysql -- sh -c 'mysql -uroot -p"$MYSQL_ROOT_PASSWORD" -e "CREATE DATABASE IF NOT EXISTS mmorpg_trade DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci; GRANT ALL PRIVILEGES ON mmorpg_trade.* TO '"'"'appuser'"'"'@'"'"'%'"'"'; FLUSH PRIVILEGES;"'`),
  否则 `trade-migrate` 以退出码 1 失败(日志点名库名),发布在 trade Deployment 之前中断。本地 compose 的存量卷同理,见该 sql 文件里的注释。
- **建表**:`manifests/go-svc/trade-migrate.yaml` 一次性 Job,与 trade Deployment 同镜像、同 ConfigMap,`args: ["-f", "/app/etc/trade.yaml", "-migrate"]`
  (只连 MySQL 跑 `go/schemamigrate`,不起 gRPC、不连 etcd / data-service)。目录条目用 `MigrateJob = "trade-migrate.yaml"` 登记,
  以后的建表服务照这个字段加,不要另写 Job 调度逻辑。
  trade 与 friend / guild / mail / rank 一样把「缺普通索引」升级成退出码 4(需人工),常驻启动同样拒启(2026-11-12 起):
  schemamigrate 不给已有的表补建普通索引,按错误里列出的表名与索引名手工 `ADD INDEX`,开发期也可以删库重建。
  - **门禁**(D-14 第 4 条,**不受 `-WaitReady` 控制**):`staging` / `prod` 恒等 Job Complete 才 apply trade Deployment;
    `dev` 档只在 `-WaitReady` 下等,不等时靠服务 Pod 的 init 重试收敛(`k8s_deploy.ps1` 的 `Apply-GoSvcMigrateJob`)。
    常驻 trade 不建表:dev 的 ConfigMap 镜像 `go/trade/etc/trade.yaml` 的 `AutoMigrate: false`,写 true 直接拒启
    (2026-12-11 更正:原文写「dev 的 `AutoMigrate=true`,服务启动期自己也会在同一把锁下迁移」,已不成立)。
  - **等待预算**:两段 Job 等待(下面的在途检查与终态轮询)各用 `max(-WaitTimeoutSeconds, 300)` 秒。默认 180s 装不下
    "调度 / 拉镜像 + initContainer 等 3306(≤ 158s)+ 迁移",所以脚本有下限 `$GoSvcMigrateJobMinWaitSeconds = 300`;
    它与 `trade-migrate.yaml` 的 `WAIT_MYSQL_TIMEOUT_SECONDS` 联动,**改其一必须核对另一个**。Job 前面的 `deploy/mysql` rollout 等待
    仍只用 `-WaitTimeoutSeconds`:全新集群首次 `infra-up` 建议带 `-WaitTimeoutSeconds 600`,否则 MySQL 拉镜像 / initdb 慢会被判超时、中断发布。
  - **顺序**(`Apply-OneGoSvc` → `Apply-GoSvcMigrateJob`):apply ConfigMap →(门禁)等 `deploy/mysql` 滚动完成 →
    检查上一次 `trade-migrate` 是否在途 → `kubectl delete job trade-migrate --ignore-not-found` → apply Job →(门禁)轮询 Job 终态 → apply trade Deployment。
    Job **Failed 或超时即中断发布**:打印 describe / Pod 列表 / `kubectl logs job/trade-migrate`,trade Deployment 不 apply。
  - **不删在途 Job**:迁移 runner 执行 DDL 前先在 `schema_migrations` 写 `dirty=1`、成功后才清零。删掉正在跑的 Job(Pod 被 SIGTERM)
    打断 DDL 会把台账留在 dirty,之后每次 `-migrate` 都以 1 退出、被 FailJob 直接判失败,只能人工清台账。
    所以脚本删之前先读 Job 和所属 Pod 状态:Job 不存在才可直接继续;存在时须有 `Complete` / `Failed` / `FailureTarget` 条件,且按该 Job UID 核对所属 Pod 全部为 `Succeeded` / `Failed`,才可删除。仍在途、状态未知或查询失败时在同一预算(`max(-WaitTimeoutSeconds, 300)`)内等待,等不到就中断发布且**不删**。
    kafka-topic-init 没有台账,才能无脑先删再建;**不要手工删除仍有非终态所属 Pod 的 `trade-migrate` Job**。`ACTIVE=0` 不含正在 terminating 的 Pod,不能单独作为安全删除判据。
    发布门禁的轮询同时认 `Complete` 与 `Failed`(以及 1.31+ 的 `FailureTarget`),失败条件出现即中断发布,不必等 Pod 清理完;重跑时的删前检查仍须核对 UID 所属 Pod 均终态。不用 `kubectl wait --for=condition=complete`,否则 FailJob 要白等到超时。
  - **退出码**:0 成功 → Complete;3 锁忙 → 按 `backoffLimit: 4` 退避重试;1 失败 / 4 需人工(类型漂移、缺主键、表清单异常)→
    `podFailurePolicy` 的 `FailJob` 立即失败。`podFailurePolicy` 需要 **Kubernetes ≥ 1.26**,且 Pod 必须 `restartPolicy: Never`。
    Go panic(2)、OOMKilled(137)与 initContainer 失败走 backoff 重试;节点驱逐(`DisruptionTarget`)不计次数。
  - **initContainer `wait-sql`**(同一镜像里 busybox 的 `nc`)等这次实际的 SQL 入口可连(`SQL_HOST`、`SQL_PORT`,2026-11-10 起由脚本按 `-GlobalAuthorityTiDBHost` 替换,
    不再写死 `mysql.<InfraNamespace>:3306`),预算 `WAIT_SQL_TIMEOUT_SECONDS=150`
    (按 `/proc/uptime` 单调计时;截止后最多再跑一轮 `nc -w 3` + `sleep 5`,硬上限 158s;超时以 1 退出,走 backoff 重试):
    入口是集群内 MySQL(只有 dev)时,它的 readinessProbe 走 localhost socket,initdb 期间 Pod 就可能 Ready 而端口还没开;不等的话 `-migrate` 以 1 退出,被当成不可重试。
  - 只有 `dev` 档不带 `-WaitReady` 时脚本才只打印核对命令、不等 Job:自己看 `kubectl -n mmorpg-infra get job trade-migrate`(COMPLETIONS `1/1`)
    与 `kubectl -n mmorpg-infra logs job/trade-migrate`。`infra-status` 的 `job` 一栏也会列它。
  - staging / prod 的 trade 启动路径只跑一次只读 plan,有待执行语句或需人工项就拒绝启动(CrashLoop)并打印补救命令;
    先看 Job 日志修根因,**不要**把 `Schema.AutoMigrate` 改成 true 绕过。
  - **重跑迁移**:先核对 `trade-migrate` 的 `status.conditions` 与 `metadata.uid`,确认该 UID 所属 Pod 均为 `Succeeded` / `Failed`,再跑一次同一条 `infra-up`
    (满足上述删前条件的 Job 会先删再建,迁移幂等;仍有非终态所属 Pod、状态未知或查询失败时脚本会先等,等不到就再次中断且不删)。`ACTIVE=0` 不能代替所属 Pod 终态检查;上一次因**超时**中断时,旧 Job 可能还在 backoff 重试或执行 DDL,尤其要先看这一步。
    日志里是 **dirty 台账**(`schemamigrate.ErrDirty`,退出码 1)时重跑不会自己好:先人工核对 `mmorpg_trade.schema_migrations` 的 dirty 行与表的实际结构,
    确认那条迁移做完或补做后再清 dirty,然后重跑。
- **号段**:listing_id 走 data-service 号段(`biz_tag = trade_listing`),data-service ConfigMap 的 `IdSegment.Tags` 已加。没登记时 trade 领段拿到 `ErrCodeIdSegmentUnknownTag`,SeedListing 回 `kServiceUnavailable`。
- **连接数**:`MySQL.MaxOpenConn`(20)× 2 个副本计入共用 MySQL 的总账(「全局」一项),`trade-migrate` Job 的连接算在运维余量里;
  总账与 `max_connections` 的取值见下面「MySQL 连接总账」一节。
- **上线前未做(P3)**:`mmorpg_trade` 的 audit auditor / data_consistency_check、TiDB BR 按库恢复清单;
  `trade_listing.market_zone` 带 home_zone 语义,合服改写步骤在 `tools/merge_zone`。

## 好友 friend:独占库 `mmorpg_friend` + `friend-migrate` Job(2026-09-18,port-decisions D-14 / docs/design/friend-port-20260918.md)

friend 与 trade 同形:全局池服务(`$GoSvcCatalogue.friend`,`Global = $true`),`infra-up` / `all-up` 部署到 `mmorpg-infra` 一份,`zone-up` 跳过,顺序见「全局服务的部署顺序」。
下面只写与 trade 不同的地方,共性(Job 门禁 / 等待预算 / 不删在途 Job / 退出码 / 重跑迁移)一律照上面「聚宝斋 trade」那节,不重复一遍。

- **可达性**:只承诺路由服模式(D-12)。客户端经 gate → `client-rpc-router` → friend;K8s 默认 `-GateRouterMode "0"`,
  此时 Deployment 起得来、探针绿,但玩家够不着(与 chat / trade 同一已知缺口)。内部方法(`NotifyFriendEvent` 等下行)
  客户端直呼一律回 gRPC `PermissionDenied`,由路由服翻成信封级 `kServiceUnavailable`(D-9)。
  **(2026-09-29 更正)** 同「聚宝斋 trade」一节:K8s 默认已是 `"1"`(D75),friend 在默认部署下**按设计可达、待 K8s 事后补验**;
  前置与集群外口径(`client-rpc-router` 已部署、集群外玩家需 `-ClientEntryMode external`)相同,以 `"0"` 回退运行时仍不可达。
- **工作负载**:`manifests/go-svc/friend.yaml` = Service `friend`(50400)+ Deployment(`replicas: 2`、podAntiAffinity、grpc 探针、
  `preStop sleep 5`、Downward API `POD_IP`、metrics 9180)+ 同文件 PDB `friend-pdb`。ConfigMap `go-svc-friend-config` 由脚本生成。
  **不挂 snowflake 卷**:好友边/拉黑仍用玩家对主键；2026-10-15 起申请另有唯一 `request_id`，由 data_service 的 `friend_request` 号段生成，失败不回退 Snowflake。
- **端口五处登记必须逐字一致**:`go_services.ps1` 的 `Port = 50400`、`go/friend/etc/friend.yaml` 的 `ListenOn`、
  `k8s_deploy.ps1` 的 `$GoSvcCatalogue.friend.Port`、生成的 ConfigMap 里的 `ListenOn`、本 manifest 的 Service / `containerPort` / 探针。
- **建库**:`mmorpg_friend` 只登记在 `deploy/mysql-init/00_init_zone_dbs.sql`,`infra-up` 的 `mysql-init-sql` ConfigMap 原样带入。
  initdb 只在 mysql PVC 为空时执行:**存量 PVC 要手工执行**
  (`kubectl exec -n mmorpg-infra deploy/mysql -- sh -c 'mysql -uroot -p"$MYSQL_ROOT_PASSWORD" -e "CREATE DATABASE IF NOT EXISTS mmorpg_friend DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci; GRANT ALL PRIVILEGES ON mmorpg_friend.* TO '"'"'appuser'"'"'@'"'"'%'"'"'; FLUSH PRIVILEGES;"'`),
  否则 `friend-migrate` 以退出码 1 失败(日志点名库名),发布在 friend Deployment 之前中断。本地 compose 的存量卷同理。
- **建表**:`manifests/go-svc/friend-migrate.yaml`,`args: ["-f", "/app/etc/friend.yaml", "-migrate"]`,
  按 `proto/friend/friend_table.proto` 建 `friend` / `friend_request` / `friend_block` / `friend_capacity` 四张表。
  目录条目用 `MigrateJob = "friend-migrate.yaml"` 登记。`WAIT_SQL_TIMEOUT_SECONDS=150` 与 `trade-migrate.yaml` 取同一个值,
  同样与 `$GoSvcMigrateJobMinWaitSeconds`(300)联动,改其一必须核对另一个。
- **后端档位(2026-10-30)**:`-DatabaseBackend tidb|mysql`(缺省 tidb)一个参数切 db、data-service、friend、trade、player-inbox、guild、mail、rank、chat、match 的 ConfigMap。mysql 档时 `-GlobalAuthorityTiDBHost` 填 MySQL 主库地址(参数名沿用);服务逐连接核对不是 TiDB、不是只读实例,不符拒绝。直接跑的工具(writer_authority、admission_recover、maintenance_phase、password_admin、merge_zone)不读服务 yaml,要设环境变量 `MMORPG_SQL_BACKEND=mysql`。历练结果 topic 的 RF3 门禁不随档位放开,mysql 档生产仍要 3 个 Kafka broker。差异和回归清单见 `docs/design/player-data-tidb-scaling-plan.md` §9.3、§9.4。
- **全服 TiDB 入口（2026-10-15）**:staging/prod 部署全局 friend 时必须显式传 `-FriendTiDBHost "<同一权威入口>:4000"`，全部副本连接同一逻辑库，服务启动核对真实引擎和档位(`-DatabaseBackend`,缺省 tidb,见方案 §9),tidb 档为每个物理连接固定 RC 与 pessimistic。脚本不创建 TiDB 集群/库/账号，须先准备 `mmorpg_friend` 与注入账号权限。部署 Go 服务时所有档位都要显式给入口;集群内单实例 MySQL 只在 dev 的 mysql 档、入口就是 `mysql.<infra>:3306` 时部署(2026-11-10,`Test-InfraMysqlInUse`);`zone-up` / `all-up -SkipInfra` 不部署 friend。不得把按 zone 独立库拼接当成全服强一致。
- **存量申请升级**:先停旧 friend 写者，再用新二进制 `-migrate`。新增 `request_id` 列可自动补齐，旧表的普通索引不会自动新建；缺索引时迁移明确 exit 4，必须审阅当前 proto 生成的 `friend_request` 索引定义、补建后再迁移到 exit 0，禁止跳过门禁。当前生成名为 `idx_friend_request_2`、列为 `request_id`；新建库由 proto 一次生成。旧 pending 的零 ID 由新服务安全补号，保留原时间，客户端须带非零 request_id；旧业务写者与新协议不能混跑。实际 TiDB 8.5.2 的旧表升级/缺索引拒绝/补索引再迁移已验证，见 `docs/design/friend-port-20260918.md` §9.6。2026-12-21 起 `idx_friend_request_1` 的列是 `(work_shard, status, updated_ms)`（原来是 `(status, updated_ms)`；`work_shard` 是新加的列，存发起方的后台分工片号），迁移也开始核索引的列：旧库上同名索引的列对不上，同样停在 exit 4（报 `index columns mismatch`）。friend 未上线，删库重建即可；确实要留数据的环境，等迁移把 `work_shard` 列加出来之后，按 `work_shard = from_player_id % 64` 回填、重建这条索引，再迁移到 exit 0。这一段没有在真库上验证过。
- **⚠ 旧建表路径已退役**:`deploy/mysql-init/guild_friend_tables.sql` 过去在 initdb 里把 friend 三张表建进**共享库 `mmorpg`**(= `MYSQL_DATABASE`;该文件没有 `USE` 语句,initdb 按 `--database=$MYSQL_DATABASE` 落库,**不是 `zone_N_db`**),
  还带一段 `friend_capacity` 回填与 `friend_capacity_backfill_v1` 门禁。2026-09-18 两段一起删除(D-10 修订)。
  **不要把它们加回去**:两处都建表 → schemamigrate 把 initdb 建出来的旧结构判成类型漂移(退出码 4,需人工),friend 起不来。
  **存量卷上那三张陈旧表现在仍躺在 `mmorpg` 库里**:删 sql 不会删掉已经建出来的表。清理时去 `mmorpg` 找,不要去 `zone_N_db` 找 —— 那里从来没有过 friend 表。
  `guild_schema_migration` 表保留,guild 的积分迁移门禁还在用。
- **Redis**:`FriendRedis`(好友列表缓存 / 申请配额 / 限流)在 K8s 上**不配**,回落共享库。
  缓存键已带 hash tag、Cluster 安全;但 staging/prod 若要给它配独立实例,该实例必须 `maxmemory-policy=noeviction` ——
  否则缓存被淘汰只是多打一次 MySQL,**配额 / 限流 key 被淘汰等于限流静默失效**。回落时它们在共享库上:共享库是 `noeviction`、
  不设 maxmemory(`infra/redis.yaml` 的取舍),今天不淘汰,但与契约 key 抢内存,将来设了上限写满即拒写,所以回落只是过渡。
  *(2026-10-19 更正:原文称共享库是 LFU 全键淘汰型,K8s 清单从未用过淘汰型策略;那是本地 compose 2026-10-12 之前的配置。)*
  跨运行时契约 key `player:session:{id}`(判好友在不在线)永远走共享库,共享库不许集群化(C++ 侧 hiredis 没有集群客户端)。
- **备份与恢复**:开发 MySQL 上的 `mmorpg_friend` 由既有 `mysql-backup-cronjob.yaml` 的 mysqldump 覆盖；迁到独立 TiDB 后该 Job 不会覆盖新入口，须另按 TiDB BR/PITR 方案纳入备份与演练，不能沿用“备份侧不用改”的旧结论。恢复清单必须包含好友库，并核对玩家引用的孤儿边。`friend_request` 的号来自发号器，预留记录在 etcd 三份、不在任何数据库里，恢复好友库或全局库都不会让号回退；发号器自己的记录按 `docs/ops/id-issuer-runbook.md` §4 恢复（登记处不许从备份恢复，本地两套 etcd 不许用同一个备份同时回档，§4.7）。生产备份/恢复尚未在本批部署或演练。
- **连接数**:开发共库时 `MySQL.MaxOpenConn`(20)× 2 个副本仍计既有 MySQL 总账，迁移 Job 算运维余量；独立 TiDB 时另核连接与故障预算，现有 MySQL 总账保守保留该份额，不能据此认定 TiDB 容量已验收。
- **Kafka 命令 topic 代号不一致(存量全仓缺口,2026-09-28 已修,下面保留原记录)**:friend 的 S2C 推送经 `gate-cmd_g<N>` 到目标 zone 的 gate。
  `bin/etc/base_deploy_config.yaml` 当前是 `CommandTopicGeneration: 2`,`kafka-topic-init` 预建 `gate-cmd_g2`、C++ gate 也消费 g2;
  而 **没有任何 go-svc manifest 注入 `KAFKA_COMMAND_TOPIC_PARTITIONS` / `KAFKA_COMMAND_TOPIC_GENERATION`**,
  `go/shared/kafkacmd` 因此在 K8s 上回落到编译期默认 256 / **1**,Go 侧(login / scene-manager / player-locator / guild / friend)
  发出的 gate 命令落到 `gate-cmd_g1`,无人消费、静默丢失。本地 `start_game.ps1` 会注入这两个变量,所以本机与 robot 冒烟看不到这个问题。
  修法是让 `k8s_deploy.ps1` 从 `base_deploy_config.yaml` 统一注入到所有 go-svc Deployment(一处真相),
  **不要**在单个 manifest 里补一行写死的值 —— 那会把部署级常量复制成第二份真相,下次换代号必漏改。
  **已按此修复**:`Apply-OneGoSvc` 在任何集群写操作之前调用 `Add-GoSvcCommandTopicEnv`,把两个变量插进每个 go-svc
  唯一的 `env:` 段;manifest 手写这两个变量、没有 / 多于一个 `env:` 段都会让部署直接失败(fail-closed)。
  契约测试 `k8s_deploy_contract.tests.ps1` 钉住 zone 内服务的注入值,`k8s_migrate_gate.tests.ps1` 覆盖全局服务与形状校验。
- **上线前未做(P3)**:`mmorpg_friend` 的 audit auditor;`-GateRouterMode` 默认仍是 `"0"`(与 chat / trade 同一缺口);
  `dev_tools.ps1` 的 `k8s-*` 包装不透传 `-GateRouterMode`。合服:friend 三张表里没有 `zone_id` / `home_zone` 列,
  合服后行自动存活,`tools/merge_zone` 只需把审计连到 `mmorpg_friend`,不需要改写数据。
  **(2026-09-29 更正)** 上面两条关于 `-GateRouterMode` 的缺口已关闭:默认值已翻为 `"1"`(D75,K8s 路由模式 battle-smoke 为事后补验项);
  `dev_tools.ps1` 与 `k8s_image.ps1` 都已加"留空不覆盖、非空透传"的 `-GateRouterMode`(见 Optional Flags「包装入口的透传口径」)。audit auditor 缺口不变。

## 玩家收件箱 player-inbox:独占库 `mmorpg_player_inbox` + `player-inbox-migrate` Job + 运维口令 Secret + 告警(2026-10-15,docs/design/player-inbox-service.md 第 4 批)

> 状态:已落码,**未编译、未测试**,待 Gemini 验证。服务本体(`go/player_inbox`)由第 2 批落码;本节只管部署接线。
> 运维手册(上线顺序、回滚下限、epoch-raise、库恢复、毒消息、批量处置):`docs/ops/player-inbox-runbook.md`。

player-inbox 与 trade / friend 同形:全局池服务(`$GoSvcCatalogue['player-inbox']`,`Global = $true`),`infra-up` / `all-up` 在基础设施阶段部署到
`mmorpg-infra` 一份,`zone-up` 跳过。共性(Job 门禁 / 等待预算 / 不删在途 Job / 退出码 / 重跑迁移)照「聚宝斋 trade」一节。不同之处:

- **调用方不是客户端**:C++ scene 按 etcd 前缀 `PlayerInboxNodeService.rpc` 直连 `PlayerInbox.FetchItems / AckItems`;运维直连
  `PlayerInboxAdmin`(GM 处置 / 作废 / 查询 / 对账)。与 `-GateRouterMode` 无关。两份前缀表都已登记:`bin/etc/base_deploy_config.yaml`
  与 `New-NodeConfigMapYaml`。C++ deadline `GrpcClient.CallDeadlineMs.PlayerInboxNodeService` 进了预算门禁(见「C++ gRPC 客户端 deadline」)。
  收件箱是**弱依赖**:不进 scene 的 DependencyGate,不可用时 scene 只退避、玩家照常进场(设计 IB-7)。
- **工作负载**:`manifests/go-svc/player-inbox.yaml` = Service `player-inbox`(50950)+ Deployment(`replicas: 2`、podAntiAffinity、grpc 探针、
  `preStop sleep 5`、Downward API `POD_IP`、metrics 9270)+ 同文件 PDB `player-inbox-pdb`。ConfigMap `go-svc-player-inbox-config` 由脚本生成,
  值从 `go/player_inbox/etc/player_inbox.yaml` 镜像(`Name` / `Timeout` / `LeaseTTL` / `MySQL.DBName|MaxOpenConn|MaxIdleConn` / `DataServiceRpc.Timeout` /
  `Kafka.WriteTimeoutMs` / `PlayerInbox.EnqueueTypes` 与六个后台循环参数,dev 档另镜像 `Mode` / `Schema.AutoMigrate`);`MySQL.Host`、
  `Kafka.Brokers`、`DataServiceRpc.Etcd.Key` 的**值**由模板按集群形态写死,`ControlRedis` 段的地址取控制端点、池上限镜像 `ControlRedis.PoolSizePerNode`;
  这几个**键**必须在服务 yaml 里出现,生成期逐个核对(go-zero 对写错的键静默忽略)。
  - **顶层 `Middlewares` 段整段复制**(评审 L12,`Get-AuthoritativeYamlBlock`):服务 yaml 的 `Middlewares.StatConf.IgnoreContentMethods` 列出
    `/player_inbox.PlayerInbox/FetchItems` 与 `/player_inbox.PlayerInbox/AckItems`,只屏蔽这两个方法的请求体日志(方法名、耗时、慢调用照常记;
    `PlayerInboxAdmin` 不屏蔽,它的请求体是审计线索)。go-zero 的 `Middlewares.Stat` 缺省 true,Go 侧 `config.Validate` 在 Stat 开着时要求两个方法都在列表里,
    缺了 player-inbox 与 `player-inbox-migrate` Job(同一份 ConfigMap)都拒启。**硬前置**:带这条校验的 Go 版本不能早于带这一段的部署脚本上线,
    旧脚本渲染出的 ConfigMap 会让新版 Go 拒启;反过来没问题,这一段是 go-zero `RpcServerConf` 自带的键,旧版 Go 照常加载。
- **端口登记必须逐字一致**:`go_services.ps1` 的 `Port = 50950`、服务 yaml 的 `ListenOn` / `MetricsListenAddr ":9270"`、`$GoSvcCatalogue` 的 `Port`、
  生成的 ConfigMap、本 manifest 的 Service / `containerPort` / 探针 / `prometheus.io/port`(D14)。
- **运维口令**(`PlayerInbox.AdminToken`,设计 §1.6):常驻,**不与 data_service 的运维口令共用**。部署侧从环境变量 `MMORPG_PLAYER_INBOX_ADMIN_TOKEN`
  读入 infra namespace 的 Secret `player-inbox-admin-token`(key `admin-token`),经 `secretKeyRef` 注入容器的 `PLAYER_INBOX_ADMIN_TOKEN`;
  ConfigMap 只写变量名 `PlayerInbox.AdminTokenEnv: PLAYER_INBOX_ADMIN_TOKEN`,口令值不进 ConfigMap / manifest / 仓库。
  - **Go 侧前提**:`go/player_inbox` 的配置要认 `PlayerInbox.AdminTokenEnv`(非空时从该环境变量取口令;与字面 `AdminToken` 二选一)。
    2026-10-15 第 2 批的 config 只有字面 `AdminToken`;在它补上之前,要注入口令的部署在写操作之前被拒(`Assert-PlayerInboxAdminTokenEnvDeclared`),
    不注入口令时运维接口照常停用。
  - **未注入(任何档位)**= 不建 Secret、不注入 env,运维接口停用(fail-closed,不是免鉴权,设计 §1.6「为空就停用」),写路径打一行
    `player-inbox: MMORPG_PLAYER_INBOX_ADMIN_TOKEN unset ...`;不为它挡住整次 `infra-up`。上一次带口令部署过、这次没带,残留 Secret 在新 Deployment apply 之后删除。
  - **注入了**:staging / prod 占位或短于 32 位、任何档位短于 16 字节(服务端下限)、与 Gate / InternalAuth / MySQL / gateway 管理面口令相同,
    都在任何写操作之前拒绝部署。
  - 轮换:Pod 模板注解 `mmorpg.io/player-inbox-admin-token-hash` 是口令指纹(SHA-256 前 12 位;manifest 里是占位,由 `Apply-OneGoSvc` 替换,
    未注入时写 `disabled`),换了口令重跑 `infra-up` 即滚动,旧口令随旧 Pod 退场。**不要绕过脚本直接 `kubectl apply` 本 manifest**。
- **建库**:ConfigMap 的 `MySQL.Host` 是全球权威入口(和角色目录同事务),脚本不在那里建库,`mmorpg_player_inbox` 要预先建好;infra MySQL 的 `deploy/mysql-init/00_init_zone_dbs.sql` 也登记了它。**存量 PVC 要手工执行**
  (`kubectl exec -n mmorpg-infra deploy/mysql -- sh -c 'mysql -uroot -p"$MYSQL_ROOT_PASSWORD" -e "CREATE DATABASE IF NOT EXISTS mmorpg_player_inbox DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci; GRANT ALL PRIVILEGES ON mmorpg_player_inbox.* TO '"'"'appuser'"'"'@'"'"'%'"'"'; FLUSH PRIVILEGES;"'`),
  否则 `player-inbox-migrate` 以退出码 1 失败。staging / prod(或 dev 带 `-WaitReady`)的发布在 Deployment 之前中断;
  dev 不带 `-WaitReady` 时脚本不等 Job,Deployment 照常滚动,新 Pod 表现为 CrashLoopBackOff(`Apply-GoSvcMigrateJob` 的 `$gateOnJob`)。
- **建表**:`manifests/go-svc/player-inbox-migrate.yaml`,`args: ["-f", "/app/etc/player_inbox.yaml", "-migrate"]`,按 `proto/player_inbox/player_inbox_table.proto`
  建 `player_inbox_stream` / `player_inbox_item` / `player_inbox_audit`(入口 `go/player_inbox/player_inbox.go` 的 `-migrate`,照 go/trade)。
  TiDB 上的索引预切 2026-12-11 起由这个 Job 的 `-migrate` 自动做(原先这里写的「不在 Job 里做」已不成立),见 runbook §12「TiDB 索引预切」。
  缺 proto 声明的普通索引时 Job 以 4 退出、常驻拒启(2026-12-18 起,口径同 trade),报错列出缺的是哪张表的哪条索引。
- **账本不在这个库**:消费端账本是玩家存档里的 `inbox_ledger`(`mysql_database_table.proto` 字段 20,分行 7 = `PLAYER_STORE_KIND_WALLET`),
  随存盘写进玩家落点库的 `player_store` 行,不需要为它加列。
- **入箱开关**:`PlayerInbox.EnqueueTypes` 镜像服务 yaml(各档位一致,白名单进 git、可审),每项必须是 `PlayerInboxMessageType` 的枚举名,否则生成期 throw。
  仓库默认列了 Battle 结算(`PLAYER_INBOX_MSG_BATTLE_SETTLEMENT`),`bin/etc/game_config.yaml` 默认 `consumer_enabled: true`,未上线阶段整批起步(2026-11-01,runbook §2)。
  上线之后再加类型:**全部 scene 打开 `consumer_enabled` 之后**才在服务 yaml 里填上并重跑 `infra-up`(上线顺序第 6 步)。
- **消费开关**(2026-10-17 起,交接 `docs/handoff/player-inbox-handoff-20261015.md` §6 H1):权威值只有 git 跟踪的 `bin/etc/game_config.yaml`
  的 `player_inbox.consumer_enabled`,与入箱白名单同口径。`node-config` 的 `game_config.yaml` 把 `player_inbox` 段从那里整段复制
  (`Get-AuthoritativeYamlBlock`,`periodic_fetch_minutes` 跟着走);渲染值不从集群取(`zone-down` 会删 zone namespace),
  集群现状只用于下面写前门禁的交叉核对。值只认小写 `true` / `false`,缺键或写成 `yes` 等都在生成期 throw。
  - **开消费 = 改 yaml 并提交**:把 `consumer_enabled` 改成 `true` 并提交,再逐 zone `zone-up` 并滚动 scene(上线第 5 步;ConfigMap 变了
    不会自己重启 C++ 进程)。`false` 就是回滚下限(第 4 步)。这份 yaml 本机 scene 也读,改了本机同时生效。
  - 以前的 `-PlayerInboxConsumer off|on` 默认 off、不粘滞、包装入口不透传,打开消费之后任何一次 `k8s-release-zone` / `zone-up`
    都会把它写回 false。现在这个参数**只核对、不改值**:留空 = 不核对;给 `on` / `off` 时必须与 yaml 一致,不一致在任何写操作之前拒绝并提示去改 yaml。
    包装入口不透传它,也不需要透传。
  - **写前门禁**(`Assert-PlayerInboxConsumerGate`,`zone-up` / `all-up` / `infra-up` 都判,先于任何写操作):拦「消费端关、入箱白名单非空」。
    这种状态下 GM 处置照样回 `created=true`,却没有 scene 执行,条目 `delivery_count=0`,进不了任何告警。分三层:
    1. **两份 yaml**:当前检出里 `consumer_enabled=false` 而 `EnqueueTypes` 非空。这一层只拦同一个检出里的矛盾。
    2. **另一侧线上的值**(非 DryRun,`Read-PlayerInboxGateLiveFacts`,只读):zone 与 infra 分开部署、可以来自不同 commit。
       本次把 `false` 渲染进 node-config(zone-up / `all-up -SkipInfra`)时,读 infra 线上 `go-svc-player-inbox-config` 的白名单,非空即拒;
       本次把非空白名单渲染进 ConfigMap(infra-up / all-up)时,读线上全部 `<-NamespacePrefix>-*` 的 node-config,有 zone 不是 `true` 即拒
       (all-up 先部署白名单、后部署 zone,所以「同一提交里开消费又填白名单」不能用一次 all-up 完成)。读不到就拒绝(fail-closed);
       跨 namespace 列 ConfigMap 要集群级读权限。DryRun 不读集群,门禁行写 `live=skipped(dry-run)`。
       局限:读的是 ConfigMap 不是进程,ConfigMap 改了而 Pod 没滚动时两者可以不一致,验收仍看 scene 启动行与 `GmSanctionPlayer` 的回包。
    3. **来源**:两份 yaml 相对 HEAD 有未提交改动时,staging / prod 的真部署拒绝;dev 与 DryRun 只告警。部署读的是工作区文件,
       而 `bin/etc/game_config.yaml` 也是本机 scene 的配置,本机联调改了它不能随部署进集群。
    明知如此仍要部署(例如紧急关消费),直接调本脚本并显式传 `-AllowPlayerInboxConsumerOff`(只豁免 1、2 两层,打一条警告放行,不改渲染值)。
    包装入口(`dev_tools.ps1` / `k8s_image.ps1`)没有这个开关;从包装入口被拒时,先把 `EnqueueTypes` 改回 `[]` 并提交、
    重跑 `infra-up`,门禁随之放行。正常关消费的顺序是先把 `EnqueueTypes` 改回 `[]` 并重跑 `infra-up`,再关 `consumer_enabled`。
    放行时写路径打一行 `player-inbox consumer gate: consumer_enabled=... enqueue_types=N ... head=<sha> worktree=clean|dirty live=... OK`。
  - **开消费之后回滚 zone**:用当前 HEAD 的脚本配旧 `-NodeImage`,或 `kubectl rollout undo`。不要检出开消费之前的旧 commit 重跑 `zone-up`:
    那个 commit 的 yaml 里 `consumer_enabled=false`,会把消费关掉(带线上核对的脚本会拒绝;更早的脚本没有这一层,直接关掉)。
    确实要重跑旧 commit,先按 runbook §11 第 1 步关入箱。
- **连接数**:`MySQL.MaxOpenConn`(以服务 yaml 为准,规划按 20)× 2 副本已登记进 MySQL 连接总账(`PlayerInboxReplicas` / `PlayerInboxMaxOpen`);
  按公式手算规划档峰值 1620 → 1700(未运行)。
- **告警**:`deploy/k8s/player-inbox-alerts.yaml`(PrometheusRule,与 `owner-epoch-alerts.yaml` 同法安装):
  ```bash
  kubectl apply -n observability -f deploy/k8s/player-inbox-alerts.yaml
  ```
  收件箱侧五组 20 条、scene 侧一组 7 条(2026-12-25 起;在 Alertmanager 按组名配路由 / 静默时六组都要配):
  - `player-inbox.correctness`(critical):`FenceRegressed` 围栏倒退、`CursorAhead` 收件箱库比存档旧、`CursorBehind` 存档比收件箱旧、
    `AckAnomaly` Ack 异常结果、`GiftRefundConflict` / `GiftRevokeManual` / `GiftItemRejectedByScene` 赠礼退款与撤回要人工处理;
  - `player-inbox.stuck`(warning):`ConsumerMaybeDisabled` 入箱在涨而放行的 Fetch 不涨、`DeliveredUnackedTooOld` 已投递未确认最老 > 1h、
    `PoisonSuspect` 投递 ≥ 5 次、`NotifyBacklog` 提醒积压 > 5 分钟、`SqlPoolSaturated` 独占库连接池用满、`SettledUnknown`、
    `GiftRefundRejected` / `GiftRevokeRejected` 赠礼退款与撤回被拒收;
  - `player-inbox.payload-clear`(warning):`PayloadClearShardsUnowned` 有分片没有副本负责置空过期载荷;
  - `player-inbox.loop-liveness`(warning):`LoopStalled` 某个副本的某个后台循环停住;
  - `player-inbox.info`(不打扰人):`OpenItemsTrend` 未决条目趋势、`DeliveredUnackedStale` 投递超过 24 小时仍未确认、`ForceVoided` 强制终结;
  - `scene.player-inbox`:`ScenePlayerInbox*` 七条,scene 侧的停用、账本损坏、回放不一致等,指标由 scene 导出(2026-11-27 起,取代原来的 LogQL 查询)。

  收件箱侧告警名都带 `PlayerInbox` 前缀,处置逐条见 runbook §5。连接池指标是 client_golang 的 `go_sql_*{db_name="player_inbox"}`,
  不在 `mysql-connection-alerts.yaml` 的 `mmorpg_sql_pool_*` 覆盖范围内。扫描型 gauge 只由领导者产出,规则一律 `max()`;
  没人当选、或每次扫描都失败时它们停更,由 `go-background-alerts.yaml` 的 `GaugeReadingStale` 报,那份文件要一起装。
  抓取前提:集群里要有指向 9270 的 ServiceMonitor / PodMonitor(或按注解抓取的 job),否则规则全部是哑的。
- **合服**:收件箱表按全局唯一的 player_id 存,没有 zone 列,合服不搬不改;`tools/merge_zone` 的合服前审计多了 `player_inbox` 一行(见 `docs/ops/merge-zone-runbook.md`)。

## 帮会 guild:全局池 + 独占库 `mmorpg_guild` + `guild-migrate` Job(2026-10-16,K8s 上线批 BK8s 第一块)

> 状态:清单、ConfigMap 生成、建表 Job、镜像登记、连接总账已落码;**未编译、未跑契约测试、未上集群**,待 Gemini。
> 依据:`docs/design/guild-phase2/90-consistency.md` G-05(BK8s 汇总)、`92-handoff.md` §13.2 ⑧。资产通道开关与密钥、NetworkPolicy 见下一节「gRPC 口准入与资产通道」;告警与 Loki ruler 是后续块,见本节末。

guild 与 trade / friend 同形:全局池服务(`$GoSvcCatalogue.guild`,`Global = $true`),`infra-up` / `all-up` 部署到 `mmorpg-infra` 一份,`zone-up` 跳过,顺序见「全局服务的部署顺序」。
共性(Job 门禁 / 等待预算 / 不删在途 Job / 退出码 / 重跑迁移)照「聚宝斋 trade」一节,这里只写不同的地方。

- **可达性**:只经 gate → `client-rpc-router` 可达。路由服按 `GuildNodeService.rpc/` 前缀的 NodeInfo 找到它;guild **刻意不写 go-zero 的 `Etcd` 段**(D-13),
  ConfigMap 里也没有。注册进 etcd 的地址是 Pod IP(Downward API `POD_IP`):以前 guild 直接把 `ListenOn` 写进 NodeInfo,K8s 上是 `0.0.0.0`,路由服拨不通 ——
  同批在 `go/guild/guild.go` 补了 `advertisedHost`(与 trade / chat 同口径)。
- **工作负载**:`manifests/go-svc/guild.yaml` = Service `guild`(50300)+ 写者 StatefulSet(`replicas: 2`、`podManagementPolicy: Parallel`、
  RollingUpdate 一次换一个副本、podAntiAffinity、initContainer `sql-writer-registrar` 按 Pod 序号选写者槽位,见「写者 Pod 的启动目录、迁移和回收」;
  探针都是 TCP:启动探针 5s × 30 盖住启动时读合服映射与排名重建,之后才开始 readiness / liveness;`POD_IP`、metrics 9220、
  `terminationGracePeriodSeconds: 35`)+ 同文件 PDB `guild-pdb`。不挂 snowflake 卷:guild_id、op_id 只由号段发,guild 不申领槽位(2026-11-12 删)。
  多副本安全性来自帮会二期的设计(资产指令行级租约、清理随机偏移、哨兵行 GET_LOCK、历练结果消费组 `guild-trial`、对账 / 放弃选主),**未在真实多副本下验证**。
- **ConfigMap**:`go-svc-guild-config` 按 `go/guild/etc/guild.yaml` 生成,标量逐个镜像;`AssetOp`、`Activity` 两大块**逐行原样搬运**(含取值说明),
  唯一改写的是 `AssetOp.Enabled`(部署决策,现固定 `false`)。控制域句柄只有 `ControlRedis` 一段(第 5 批取代 `RedisClient` / `PlayerLocatorRedis`),
  地址取控制端点,与 scene 发布唤醒的是同一套 Redis;玩家域句柄 `PlayerRedis`(在线、位置、历练结果)见「玩家域 Redis Cluster」。
  guild 不读登录态:会话身份由 gate 签名,guild 只认签名原件,ConfigMap 里没有 `GlobalLoginSessions` / `LoginRedis`。
  生成期核对 `Activity.TrialResult.Partitions` == match 的 `ResultTopicPartitions`(不等就拒绝生成:结算消费者漏读分区,玩家白打且无报错)。
- **建库 / 建表**:`mmorpg_guild` 只登记在 `deploy/mysql-init/00_init_zone_dbs.sql`;**存量 PVC 要手工建库**(同 friend 一节的命令,把库名换成 `mmorpg_guild`)。
  表由 `manifests/go-svc/guild-migrate.yaml`(派生自 trade-migrate,`args: ["-f", "/app/etc/guild.yaml", "-migrate"]`)按 `proto/guild/guild_db.proto` 建;
  staging/prod 恒等它 Complete 才 apply Deployment,ConfigMap 固定 `Schema.AutoMigrate: false`。
- **连接数**:guild 以前不设 MySQL 池上限(`database/sql` 默认不限),同批给 `go/guild` 加了 `MySQL.MaxOpenConn / MaxIdleConn`(不写 = 20 / 5),
  ConfigMap 镜像、MySQL 连接总账按 2 × 20 记账 —— 加上它之后规划档余量只剩 20,见「MySQL 连接总账」。Redis 连接总账控制域那一行按每副本 P + 1 + 4 记账
  (`ControlRedis` 池 + 落地唤醒订阅 + 申请配额专用池);玩家域句柄 `PlayerRedis` 与摘要专用池(4)记在玩家域那一行,不建玩家域集群时也在核心那份里
  (见「Redis 连接上限与总账」与「玩家域 Redis Cluster」)。
- **上线顺序**(`92-handoff.md` §13.3):battle → match → 路由服与 gate → guild(match 新而 battle 旧时结果不带活动上下文,玩家白打)。
  号段 `guild`、`guild_asset_op` 已登记在 data-service 的 `IdSegment.Tags` 里。
- **镜像**:`tools/scripts/go_svc_image.ps1` 登记 `guild`(ImageName `mmorpg-guild`,与本目录条目一致,契约测试钉住);与路由服成对发布。
- **BK8s 第二块(2026-10-16 已落码)**:资产通道开关 `-AssetOps` + 签名密钥注入 guild / trade / scene、gRPC 口准入 `-NetworkPolicies`,见下一节「gRPC 口准入与资产通道」。
  guild.yaml 原先预留的 optional secretKeyRef 已删(env 改由脚本在 on 时注入)。
- **BK8s 后续块(未做,按批推进)**:告警规则(G-07)与 Loki ruler 接线;TiDB 的 BR 按库恢复清单加 `mmorpg_guild`(随 TiDB 一期)。
- **验证(交 Gemini,未运行)**:`cd go/guild && go build ./... && go vet ./... && go test -count=1 ./...`(新增 `TestValidateMySQLPool`、`TestAdvertisedHost`);
  `pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`(新增 4 条帮会用例,并改了 deadline 用例、MySQL 总账自检与「连 MySQL 的 ConfigMap 名单」三条);
  集群上:guild 两个 Pod Ready、`kubectl logs job/guild-migrate` 迁移报告正常、robot `guild_smoke.yaml` 输出 `GUILD_SMOKE_OK`。

## 内容安全 content-guard:无状态全局服务 + etcd 里的词库(2026-11-20,docs/design/rename-and-content-safety.md §6)

> 状态:部署脚本、清单、告警与契约测试已落码;**未跑契约测试、未上集群**,待 Gemini。

content-guard 是全局池服务(`$GoSvcCatalogue['content-guard']`,`Global = $true`),`infra-up` / `all-up` 部署到 infra namespace 一次。
它不连数据库 / Redis / Kafka,只连 etcd,所以没有迁移 Job。开了外部平台审核才另连 data-service(查渠道身份)、才有两把 AppSecret(见下面「外部平台审核」)。

- **工作负载**:`manifests/go-svc/content-guard.yaml` = Service `content-guard`(50250)+ Deployment(`replicas: 2`、podAntiAffinity、
  `preStop sleep 5`、Downward API `POD_IP`、metrics 9290)+ 同文件 PDB `content-guard-pdb`。ConfigMap `go-svc-content-guard-config` 由脚本生成,
  值镜像 `go/content_guard/etc/content_guard.yaml`。
- **发现**:Go 调用方(login、guild、chat)按 go-zero 的发现键 `contentguard.rpc` 找它,在全部实例之间轮询;C++ scene 按 NodeInfo 前缀
  `ContentGuardNodeService.rpc` 找它。都不走 Service 地址。
- **词库与就绪**:词库在 etcd(前缀 `/mmorpg/content_guard/lexicon/`),不在镜像里。非 dev 档的 ConfigMap 固定 `Mode: pro`、`RequireLexicon: true`:
  没加载到词库的副本**不监听 gRPC 口、不注册进 etcd**,`/healthz`(9290)回 503。调用方按 etcd 里的注册找实例,所以「没准备好」只能靠不注册表达;
  存活探针看 `/livez`,等词库期间不会被重启。dev 档照服务 yaml(`RequireLexicon: false`),没有词库时只有内置的几个防冒充词生效。
- **首次部署前先发布词库**(staging / prod),否则副本一直不就绪,带 `-WaitReady` 的发布会停在这里。发布工具是 `go/content_guard/cmd/lexicon`
  (本机整批构建产出 `bin/go_services/content_guard_lexicon.exe`),对着 etcd 跑:

  ```bash
  kubectl port-forward -n <infra namespace> svc/etcd 2379:2379
  lexicon publish -etcd 127.0.0.1:2379 -by <发布人> -deny politics=<文件> -deny porn=<文件> -deny abuse=<文件> -deny ad=<文件> -allow <白名单文件>
  lexicon show -etcd 127.0.0.1:2379
  ```

  词文件一行一个词。运营临时加词用 `lexicon add -by <人> -category ad -word <词>`,几秒内全部副本生效,不用重启;
  发错了用 `lexicon rollback -by <人> -to <版本号>`(etcd 里保留最近 3 个版本)。
- **准入**:`-NetworkPolicies on` 时 50250 只放行 login、guild、chat、scene 三种工作负载(下一节的表)。它没有调用方签名,来源只靠这张名单。
- **外部平台审核**(可选,微信 `msgSecCheck` / 抖音 `antidirt`;2026-11-26,未运行;设计与取舍见 `docs/design/rename-and-content-safety.md` §6.9):
  `-ContentGuardWeChatAppId` / `-ContentGuardDouyinAppId` 非空才在 ConfigMap 里写 `Platform.WeChat` / `Platform.Douyin`(只有 `AppID` 与变量名 `AppSecretEnv`)。
  AppSecret 从部署机的环境变量 `MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET` / `MMORPG_CONTENT_GUARD_DOUYIN_APP_SECRET` 读入 infra namespace 的单键 Secret
  `content-guard-wechat` / `content-guard-douyin`,经 secretKeyRef 注入,Pod 模板带指纹(换密钥即滚动);任何档位缺环境变量都在写操作之前拒绝。
  两个 AppID 都填玩家登录用的那个小游戏的;微信的与 `-LoginWeChatMiniGameAppId` 同时给了却不同即拒绝(openid 只在那个 AppID 下有效)。
  不粘滞:本次没给的平台,它的 Secret 在 content-guard 部署之后删掉;线上接着而本次漏传或换了 AppID 时在写操作之前拒绝(防误关闸),
  确要关或换加 `-ConfirmContentGuardPlatformChange`。只对 `infra-up` / `all-up` 生效,`zone-up` 给了只告警。集群若限制出站,要放行
  `api.weixin.qq.com`、`developer.toutiao.com` 的 443。

  ```powershell
  $env:MMORPG_CONTENT_GUARD_WECHAT_APP_SECRET = '<微信小游戏的 AppSecret>'
  pwsh -File tools/scripts/k8s_deploy.ps1 -Command infra-up <其余参数照常> -ContentGuardWeChatAppId <微信小游戏的 AppID>
  ```
- **告警**:`deploy/k8s/content-guard-alerts.yaml`(PrometheusRule,与其余告警文件同法安装):全部副本没有词库(critical)、单个副本没有词库、
  加载反复失败、各副本词库版本不一致、有请求被回了不可用(critical)、某个外部平台的调用失败超过 5%(warning,`ContentGuardPlatformFailing`,
  读 `content_guard_platform_reviews_total`)。契约测试 `tools/scripts/tests/content_guard_alerts_contract.tests.ps1`。

  ```bash
  kubectl apply -n observability -f deploy/k8s/content-guard-alerts.yaml
  ```

## gRPC 口准入与资产通道(2026-10-16,K8s 上线批 BK8s 第二块:`-NetworkPolicies` / `-AssetOps`)

> 状态:部署脚本、清单、契约测试已落码;**未跑契约测试、未上集群**,待 Gemini。依据 `docs/design/guild-phase2/90-consistency.md` G-05。
> 两个开关**默认都是 off**,off 时产物与开关引入之前相同(只多几条「删掉以前留下的同名策略 / Secret」的 `--ignore-not-found` 删除)。
>
> 2026-11-12(`docs/design/gate-online-identity.md` §10.2、§10.3,未跑契约测试、未上集群):
> - 准入名单补齐全部收玩家会话身份的服务(login、chat、friend、trade、mail、rank),并补上 match 漏掉的调用方 battle。
> - **staging / prod 必须 `-NetworkPolicies on`**(或设环境变量 `MMORPG_NETWORK_POLICIES=on`)。没开时真部署在任何写操作之前拒绝,`-DryRun` 只打警告;dev 不要求。
> - **staging / prod 必须声明 Pod 间透明加密**:`-PodNetworkEncryption cilium-wireguard` 或 `calico-wireguard`(或环境变量 `MMORPG_POD_NETWORK_ENCRYPTION`)。
>   真部署时只读核对集群,两层都要过:开关(Cilium 看 `kube-system/cilium-config` 的 `enable-wireguard`,Calico 看 `FelixConfiguration default` 的 `spec.wireguardEnabled`),
>   以及每个节点都有 WireGuard 公钥(Calico:Node 注解 `projectcalico.org/WireguardPublicKey`;Cilium:同名 CiliumNode 注解 `network.cilium.io/wg-pub-key`)。
>   缺公钥的节点没有启用 WireGuard(多半是内核不支持),Calico 不报错、只是不加密,所以同样拒绝并点名节点。核对项在 `tools/scripts/lib/pod_network_encryption.ps1`。
>   加密在内核层完成,对 muduo 自定义 RPC 与 gRPC 同样生效,应用不用改。
> - **实测**:契约测试只证明策略对象写对了,拦不拦得住看网络插件(kind 默认的 kindnet 不算数)。部署好之后跑
>   `pwsh tools/scripts/k8s_netpol_probe.ps1 -KubeContext <context> [-PodNetworkEncryption calico-wireguard|cilium-wireguard]`:
>   在独立的探测 namespace 里起带各调用方 app 标签的探测 Pod,逐份策略核对「名单里的连得上、名单之外的连不上」,再按上一条逐节点核对加密;退出 0 = 全部符合。
>   kind 上的集群配置是 `deploy/k8s/kind-netpol-config.yaml`(关掉 kindnet、装 Calico、两个节点,用法见文件头)。
> - 开着准入之后出现连不通的紧急情况:`kubectl delete networkpolicy <服务>-grpc-allowlist -n <namespace>` 立刻放开那一个口,补好名单再重新部署。

**`-NetworkPolicies on`**:给下表每个工作负载各生成一份 NetworkPolicy(`$script:GrpcAllowLists`)。规则只有两条:

1. 工作负载清单里**声明了**的其它端口(节点口、metrics、日志 sidecar 12345)对任何来源开放;**没声明的端口一律不通**,所以给这些工作负载加监听口时要同时写 `containerPort`
   (契约测试逐个核对「声明的端口 − gRPC 口 = 开放端口」);
2. gRPC 口只放行名单里的 `app` 标签(任意 namespace)。本节点 kubelet 的探针不受 NetworkPolicy 约束(K8s 文档:被隔离的 Pod 仍接受本节点来的连接)。

| 被保护 | gRPC 口 | 放行(`app` 标签) | 调用点(2026-10-16 按代码整理) |
|---|---|---|---|
| scene / scene-world / scene-instance(zone ns) | 50000(RPC_PORT 20000 + 30000) | scene-manager、match、player-inbox、guild、trade、mail、data-service | `go/scene_manager` scene_node_client;`go/match` node_watcher;`go/player_inbox` notify;guild / trade / mail / data-service 经 `go/shared/assetop` |
| guild(infra ns) | 50300 | client-rpc-router、data-service、mail、match | 路由表 `GuildNodeService`;角色围栏参与者接口;mail 的 `GuildRpc`(帮会邮件可见性);match 的 `GuildRpc`(江湖生死状查纯帮会对阵的帮派归属,2026-11-26 补) |
| match(infra ns) | 50500 | client-rpc-router、guild、gate、data-service、scene、scene-world、scene-instance、battle | 客户端路由、历练开战、Gate 直连回退、角色围栏参与者接口、Scene 的 `TeamAuthority` 成员读取与 `MatchInternal.GetBattleTerminalDecision`、battle 的 `MatchInternal.CommitBattleOutcome`(2026-11-12 补,原先漏了) |
| login(zone ns) | 50000 | gate、client-rpc-router、gateway | Gate 直连模式的客户端请求与 gate 合成的断线通知 / 迁移要票 / 登录态续租;路由表 `LoginNodeService`;Java 网关的 `LoginRpcClient`(分配 gate、查排队、运维接口) |
| chat(infra ns) | 50700 | client-rpc-router、match | 客户端路由;match 的 `ChatRpc`(江湖生死状的全服系统播报 `PublishSystemWorldNotice`,2026-11-26 补:这个服务端方法靠这张名单只让 match 拨进来)。世界频道的广播走 Kafka |
| friend(infra ns) | 50400 | client-rpc-router、data-service、match、guild、scene、scene-world、scene-instance | 客户端路由;角色围栏参与者接口;match 的 `FriendRpc`(下战书前查拉黑与好友关系,2026-11-26 补);guild 的 `FriendRpc`(发追杀令前查双方是不是好友,2026-12-25 补);Scene 送好友外观之前查 7 天互为好友(2026-12-21 补) |
| trade(infra ns) | 50800 | client-rpc-router、data-service | 客户端路由;角色围栏参与者接口。trade → scene 的资产通道是 trade 往外拨 |
| mail(infra ns) | 50900 | client-rpc-router、data-service、rank、scene、scene-world、scene-instance | 客户端路由;角色围栏参与者接口;rank 的 `MailRpc`(榜单奖励);Scene 在战斗掉落放不下时改投邮件(`MailAdmin.SendPersonalMail`) |
| rank(infra ns) | 51100 | client-rpc-router、match | 客户端路由;match 结算后上报评分 |
| payment(infra ns) | 51200 | client-rpc-router | 客户端路由(`ClientPlayerPayment`)。渠道回调口 18130 与指标口是声明了的其它端口,对任何来源开放:回调来自集群外,靠渠道签名验真 |
| mall(infra ns,Java) | 18120(内部 HTTP 口) | trade、payment | trade 以 gateway、delivery 两个角色调商城,payment 以 payment 角色调;每个请求带 HMAC 签名 |
| content-guard(infra ns) | 50250 | login、guild、chat、scene、scene-world、scene-instance | 收玩家文字的服务送检:login 的建角名、guild 的帮会名与公告、chat 的聊天、Scene 的角色改名与宠物名。它没有调用方签名(只读、无副作用),来源只靠这张名单;客户端经路由服到不了它(2026-11-20 加,不提供金丝雀副本) |

从 login 到 rank 的六行是 2026-11-12 按当天代码整理的(payment、mall 两行 2026-11-19 加,两者都不提供金丝雀副本):查的是谁引用了各服务的协议包(Go 的 `proto/<服务>` 导入、C++ 的 `<服务>pb::Send*` 调用、Java 的 gRPC 客户端),
以及角色围栏参与者名单 `rolefence.Participants`。player-inbox 没有客户端入口,不设准入。

- **金丝雀副本**(`infra-up -CanaryServices`,发布轨道设计 §5.3):生成策略时,两侧名单里能起金丝雀的全局服务各自动补一个 `<app>-canary`
  (`Get-ReleaseTrackAppLabels`):被保护的全局服务同时选中自己的 `<服务>-canary`,放行一侧多出 `client-rpc-router-canary`、`guild-canary`、
  `trade-canary`、`mail-canary`、`rank-canary`、`match-canary` 中名单里有原名的那几个。金丝雀 battle 池(`-CanaryBattleReplicas`)同理:match 的名单里有 battle,
  就同时放行 `battle-canary`。表与 `$script:GrpcAllowLists` 只写真实清单的标签;没起金丝雀时多出的标签选不中任何 Pod。
  scene 的策略在 `zone-up` 时生成,各 zone 要先用同一版脚本部署过,金丝雀的 guild / trade / mail / match 才连得上 scene。操作见 `docs/ops/release-track-canary-runbook.md`。

- 不经这些 gRPC 口的:gate ↔ scene 走 muduo 节点口 20000(开放);battle → scene 走 Kafka 命令;match → guild 的历练结果走 Kafka;路由表里没有 `SceneNodeService`。
- 与 G-05 原文的出入:scene 多放了 player-inbox(收件箱上线晚于 G-05,`notify.go` 会拨 scene);match 多放了 gate(回退模式);guild 不放 match(代码里 match 不调 guild)。
- **新增调用方要同时改名单**(`k8s_deploy.ps1` 的 `$script:GrpcAllowLists` 与契约测试里逐字钉住的名单),否则开了策略就断。名单里每个标签都必须对应一个真实工作负载(契约测试核对)。
- 运维工具(如 `go/guild/cmd/assetopfix`)要连 scene 的 gRPC 口时,在名单内的 Pod 里跑(`kubectl exec` 进 guild),或临时以 off 重跑去掉策略。
  要直连其它被保护的服务(grpcurl 调 LoginAdmin、TradeAdmin 造数等)时,用 `kubectl port-forward`:kubelet 在 Pod 自己的网络命名空间里连本机端口,不经过策略。
- 刻意不用 `endPort` 端口区间:不支持它的网络插件只认起始端口,其余端口会被全部拦下。集群网络插件要支持 NetworkPolicy(Calico / Cilium 等);
  不支持的插件上策略不生效(不断流,也不设防)。

**`-AssetOps on`**(必须同时 `-NetworkPolicies on`,否则在任何写操作之前拒绝):

- 两把签名密钥从环境变量 `MMORPG_ASSET_OP_SECRET_GUILD` / `MMORPG_ASSET_OP_SECRET_TRADE` 读入,**各档位都没有回落值**(同一把要在 infra-up 与每一次 zone-up 之间保持同值;
  本机 dev 的 `run/secrets/assetop-dev.env` 部署链不读)。校验:≥32 字节、不含任何空白(Go / C++ 去空白口径不同)、两把不同、不与其它口令相同;报错只点变量名。
- 写成单键 Secret `asset-op-secret-guild` / `asset-op-secret-trade`(键 `secret`),经 secretKeyRef(非 optional)注入:guild 只拿 GUILD、trade 只拿 TRADE、scene 两把都拿(验签)。
  Secret 先于引用它的工作负载落地;off 时删掉残留(放在工作负载 apply 之后)。
- guild ConfigMap 的 `AssetOp.Enabled` 写 true;trade ConfigMap 的 `AssetOp` 整块从 `go/trade/etc/trade.yaml` 原样搬运(落地恢复与 `Cleanup*` 键随之生效)、Enabled 改 true。
- 悬赏求书求购单(trade kind 7)跟着一起开:trade ConfigMap 的 `Commerce.WantedSkillBook.Enabled` 写 true,`TableDir: /generated/tables`(镜像自带的表);表包模式下 trade 也挂 table-sync sidecar。**负责人 2026-11-27 定:K8s 各档位都以 `-AssetOps on` 部署**(`docs/design/skill-book-wanted-order-trade-escrow.md` §11.2 批 C)。
- 三方 Pod 模板都带密钥指纹注解(`mmorpg.io/asset-op-secret-guild-hash` / `-trade-hash`,SHA-256 前 12 位、以 Secret 名做域分隔):只换密钥也会滚动;
  非 DryRun 时脚本据此做**跨命令核对**(`Assert-AssetOpClusterConsistency`,只读 kubectl,任何写操作之前):
  - zone-up(及带 `-SkipInfra` 的 all-up):调用方(infra 里的 guild / trade Deployment)开着而本次 scene 不开,或两边指纹不同 → 拒绝;
  - infra-up 打开时:全部 namespace 里副本数 > 0 的 scene 工作负载(Deployment;装了 Agones 时含 Fleet)只要有一个没拿到同一把 → 拒绝,并列出是哪些;
  - 不带 `-SkipInfra` 的 all-up 不查(同一次运行里 infra 与各 zone 用同一组值重新部署;调用方先开,zone 部署完之前的资产 RPC 留在 PENDING 由重投补上,不丢东西)。
- **顺序**:打开 = 先逐 zone `zone-up -AssetOps on -NetworkPolicies on`(scene 先拿验签密钥),再 `infra-up -AssetOps on -NetworkPolicies on`;
  关闭 = 先 `infra-up -AssetOps off`,再逐 zone off;**换密钥** = 先关调用方、换值、再按打开的顺序开(在途的 PENDING 指令在重新打开后用新密钥重投)。
- **切换会滚动整个 zone 的 scene**(Pod 模板的 env 与注解变了)= 在线玩家被换节点,只在维护窗口里做。
- 不粘滞:两个开关每次部署按本次取值生成,包装入口(`dev_tools.ps1` / `k8s_image.ps1`)不透传;以 on 运行的环境漏传就落回 off ——
  调用方还开着时 zone-up 会被上面的核对拒绝,不会悄悄把 scene 的验签密钥摘掉。
- **打开之前**还要满足 `docs/design/guild-phase2/08-save-owner-fence.md` §8.3 的六条门禁(运行期验证,脚本核不了)。

**验证(交 Gemini,未运行)**:`pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`(本批新增 9 条、改 1 条)与
`pwsh -NoProfile -File tools/scripts/tests/k8s_migrate_gate.tests.ps1`(新增 2 条 trade 用例)。集群上(装了支持 NetworkPolicy 的网络插件):
打开后从 scene-manager / guild Pod 能连 scene 的 50000、从 gate Pod 连不上;guild / trade 两 Pod Ready;robot `guild_smoke.yaml` 的捐献 / 兑换不再回 `kGuildAssetPending`。

## 发布轨道:金丝雀 zone 与全局服务的金丝雀副本(2026-11-05~06,`-ReleaseTrack` / `-CanaryServices`)

> 状态:部署脚本、契约测试、告警已落码;**未跑契约测试、未上集群**,待 Gemini。规则见 `docs/design/release-track-gray-canary.md`,操作步骤见 `docs/ops/release-track-canary-runbook.md`。

- `zone-up -ReleaseTrack canary`:zone 内的 gate、scene、login、scene-manager、db 写 `MMORPG_RELEASE_TRACK=canary`,Pod 模板加标签 `mmorpg.io/release-track: canary`;
  data-service、player-locator 不重新下发(输出 `[keep-stable]`)。infra-up、all-up 带 canary 直接拒绝。
- `infra-up -CanaryServices <svc,…> -CanaryGoSvcTag <tag> [-CanaryReplicas N]`:为点名的全局服务另起一个 `<svc>-canary` Deployment
  (`app: <svc>-canary`,稳定版 Service 选不中;同样写 env 和轨道标签)。只收 client-rpc-router、chat、friend、trade、mail、rank、guild、match;
  不粘滞,没列出的删掉旧的 `<svc>-canary`。写 SQL 的服务要在 boot 目录里另备 `<ns>/<svc>-canary` 条目,缺了在任何写操作之前拒绝。
- `infra-up -CanaryBattleReplicas <N> -CanaryNodeImage <ref>`(2026-11-10):另起金丝雀 battle 池 `battle-canary`(Deployment 形态是 Deployment,Agones 形态是第二个 Fleet),
  换镜像与副本数、写 canary env 与 Pod 标签、`app: battle-canary`,其余与 stable battle 相同。match 只把全员都是金丝雀会话的新成局放上去。要求 stable 池在;
  不支持 hostPort 形态;不粘滞,没起时删掉旧的 `battle-canary`(只删本次编排形态的那种 kind)。切换 `-BattleOrchestrator` 时另一种 kind 的
  `battle-canary` 与 stable battle 一起按旧形态资源删除(同一道 `-AllowDisruptiveSwitch` 闸),不用先手动撤池。
- **stable 一律不写** env 和标签,生成物与引入参数之前逐字相同,已有 zone 不会因此滚动。`zone-status` / `infra-status` 最后列出各 Pod 的轨道标签,空 = stable。
- **告警**:`deploy/k8s/release-track-alerts.yaml`(PrometheusRule,与 `owner-epoch-alerts.yaml` 同法安装):`ReleaseTrackZoneMixedTooLong`(一个 zone 的
  gate / scene 混轨超过 3 小时,看 `cpp_node_info`)、`ReleaseTrackCanaryForwardErrorsHigh`(路由服 `client_rpc_router_forward_by_track_total` 上
  canary 失败率明显高于 stable)、`ReleaseTrackCanaryForwardLatencyHigh`(2026-11-11,路由服 `client_rpc_router_forward_by_track_seconds` 上
  canary 的 p99 明显慢于 stable)。门槛按设计文档 §2.8「金丝雀判定」定,每批的窗口、流量下限与判定步骤见手册第 4 节。
  判定不依赖 Prometheus 的 relabel;想按轨道聚合 Go 服务自己的指标时,再把 Pod 标签映射成目标标签,写法见手册第 1 节。
- **契约测试**:`k8s_deploy_contract.tests.ps1` 里以「发布轨道:」开头的用例,`release_track_alerts_contract.tests.ps1`。

## 邮件 mail:全局池 + 独占库 `mmorpg_mail` + `mail-migrate` Job + MailAdmin 令牌 Secret + 告警(2026-10-16,docs/design/mail-system.md M1d)

> 状态(2026-10-17):正式协议与配表生成物已入库,`go/mail` 的编译、vet、单元测试和隔离 MySQL 集成测试已通过;
> 合入启用部分后的 robot 编译、vet 与全量单测也已通过。**未上集群、未跑两区联机冒烟**;完整命令、脚本与 C++ 验证结果见 `docs/PROGRESS.md` 的 2026-10-17 邮件合并验证条目。

mail 与 trade / friend 同形:全局池服务(`$GoSvcCatalogue.mail`,`Global = $true`),`infra-up` / `all-up` 部署到 `mmorpg-infra` 一份,`zone-up` 跳过,顺序见「全局服务的部署顺序」。
共性(Job 门禁 / 等待预算 / 不删在途 Job / 退出码 / 重跑迁移)照「聚宝斋 trade」一节,这里只写不同的地方。

- **可达性**:客户端协议 `ClientPlayerMail` 只经 gate → `client-rpc-router` 可达(路由服按 `MailNodeService.rpc/` 前缀发现,mail 的 go-zero `Etcd.Key` 留空,D-13);
  `-GateRouterMode 0` 时部署得起来、探针绿,但玩家够不着(与 chat / friend / trade 同口径)。发件入口 `MailAdmin`(`SendPersonalMail` / `SendSystemMail`)
  **不经 gate**,调用方证明是 ServiceCallAuth。人发管理邮件一律经后台(`java/gm_admin`)发起、另一名管理员批准后才发出:调用方 `admin` 的请求必须带
  双人复核批准记录(`docs/design/admin-identity-and-dual-control.md` §11.2),`go/mail/cmd/mailadmin` 在生产会被拒(只有本机开发打开 `AdminAllowUnapproved` 才收)。
  rank 奖励、battle 掉落、match 赛事这些系统调用方不要求批准记录。
- **工作负载**:`manifests/go-svc/mail.yaml` = Service `mail`(50900)+ Deployment(`replicas: 2`、RollingUpdate maxSurge 1 / maxUnavailable 0、podAntiAffinity、
  grpc 探针、`preStop sleep 5` 配进程 24s 硬截止、`POD_IP`、metrics 9240)+ 同文件 PDB `mail-pdb`。不挂 snowflake 卷(`mail_id` / `sys_mail_id` 只由 data_service 号段发)。
  过期 sweep 在**每个副本**都跑(不选主,`DELETE … LIMIT` 天然可并发),默认 `report_only` 不删任何行。
- **端口登记必须逐字一致**:`go_services.ps1` 的 `Port = 50900`、`go/mail/etc/mail.yaml` 的 `ListenOn` / `MetricsListenAddr ":9240"`、`$GoSvcCatalogue` 的 `Port`、
  生成的 ConfigMap、本 manifest 的 Service / `containerPort` / 探针 / `prometheus.io/port`(契约 §7)。镜像名 `mmorpg-mail` 与 `go_svc_image.ps1` 一致(契约测试钉住)。
- **ConfigMap**:`go-svc-mail-config` 按 `go/mail/etc/mail.yaml` 生成:`Name` / `Timeout` / `LeaseTTL` / `MySQL.DBName|MaxOpenConn|MaxIdleConn` / `DataServiceRpc.Timeout` /
  `IdSegment.Step|MinStep|MaxStep` / `Mail.*` 五项上限(`AllowedCurrencyTypes` 必须是非空流式列表,生成期核对)/ `Sweep` 四键全写;
  `Mode` 与 `Schema.AutoMigrate` 在 dev 档镜像服务 yaml、staging / prod **固定 `pro` / `false`**(M-9:生产禁附件与 `ROBOT` 发件方都靠 `Mode`)。
  共享 Redis 段 `Redis: { Host, Type: node, Pass, Key: "" }`(只读 `player:session:{id}`;Pass 与其它共享库段同批写)、`DataServiceRpc`(调用方发现键,照 trade)、
  `Middlewares.StatConf.IgnoreContentMethods`(两个 MailAdmin 方法的请求体不进 stat 日志)。值由模板写死的那些键(`ListenOn`、`Etcd.Key`、`Redis.*`、`MySQL.Host` 等)
  也要求在服务 yaml 里出现,生成期逐个核对(go-zero 对写错的键静默忽略)。
- **运维令牌**(`MailAdmin`,设计 §2.3):部署侧从环境变量 `MMORPG_MAIL_ADMIN_TOKEN` 读入 infra namespace 的 Secret `mail-admin-auth`(key `token`),
  经 `secretKeyRef` 注入容器的**同名**变量 `MMORPG_MAIL_ADMIN_TOKEN`(go/mail 写死这个名字);ConfigMap 一个字都不写。做法照 player-inbox:
  - **未注入(任何档位)**= 不建 Secret、不注入 env,`MailAdmin` 停用(fail-closed,启动横幅 `mail_admin=disabled`,发件一律 `PermissionDenied`;玩家读信 / 删信照常),
    写路径打一行 `mail: MMORPG_MAIL_ADMIN_TOKEN unset ...`;不为它挡住整次 `infra-up`。上一次带令牌部署过、这次没带,残留 Secret 在新 Deployment apply 之后删除。
  - **注入了**:含空白、去空白后短于 32 字节(go/mail 会**静默**当成未配置)、与 Gate / InternalAuth / MySQL / Redis / gateway / 收件箱 / 排队 / 登录 / 战斗等其它口令相同,
    都在任何写操作之前拒绝部署;非 dev 档的占位值由 `Resolve-InjectedSecret` 拒绝。报错只点变量名,不回显值。
  - 轮换:Pod 模板注解 `mmorpg.io/mail-admin-token-hash` 是令牌指纹(SHA-256 前 12 位;manifest 里是占位,由 `Apply-OneGoSvc` 替换,未注入时写 `disabled`),
    换了令牌重跑 `infra-up` 即滚动。**不要绕过脚本直接 `kubectl apply` 本 manifest**。
- **建库**:`mmorpg_mail` 只登记在 `deploy/mysql-init/00_init_zone_dbs.sql`。**存量 PVC 要手工执行**
  (`kubectl exec -n mmorpg-infra deploy/mysql -- sh -c 'mysql -uroot -p"$MYSQL_ROOT_PASSWORD" -e "CREATE DATABASE IF NOT EXISTS mmorpg_mail DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci; GRANT ALL PRIVILEGES ON mmorpg_mail.* TO '"'"'appuser'"'"'@'"'"'%'"'"'; FLUSH PRIVILEGES;"'`),
  否则 `mail-migrate` 以退出码 1 失败,发布在 Deployment 之前中断。
- **建表**:`manifests/go-svc/mail-migrate.yaml`,`args: ["-f", "/app/etc/mail.yaml", "-migrate"]`,按 `proto/mail/mail_table.proto` 建九张表
  (`mail_message` / `mail_campaign` / `mail_campaign_shard` / `mail_campaign_recipient` / `mail_box` / `mail_state` / `mail_player_op_seq` / `mail_asset_op` /
  `mail_request_receipt`;最后一张是发件判重收据,过期清理不删,见 `docs/design/mail-system.md` §2.4)。
  mail 把「缺普通索引」也升级成退出码 4(需人工),错误里列出缺的是哪张表的哪条索引:否则 Job 绿着结束、随后 Pod 被只读 plan 拦下。
  不带 `-allow-modify`。
- **号段**:`biz_tag = mail` 已在 data-service ConfigMap 的 `IdSegment.Tags` 里(见上面 data-service 号段一节);领不到号时发件回 `kServiceUnavailable`(不静默走回退)。
- **推送**:新邮件提醒 `NotifyMailEvent` 经 `gate-cmd_g<N>` 到收件人所在 zone 的 gate(at-most-once,红点以 `ListMails` 的 `unread_count` 为准)。
  mail 不建新 topic;`KAFKA_COMMAND_TOPIC_*` / `KAFKA_TOPIC_REPLICATION_FACTOR` 由脚本统一注入,manifest 不写。
- **连接数**:`MySQL.MaxOpenConn`(20)× 2 副本已登记进 MySQL 连接总账(`MailReplicas` / `MailMaxOpen`),同批把 `max_connections` 从 1800 调到 2100(见「MySQL 连接总账」);
  共享 Redis 按每副本 1 个 go-zero 池登记进 Redis 连接总账。
- **告警**:`deploy/k8s/mail-alerts.yaml`(PrometheusRule,与 player-inbox 同法安装):
  ```bash
  kubectl apply -n observability -f deploy/k8s/mail-alerts.yaml
  ```
  `MailSweepStalled`(某个副本的 `mail_sweep_last_run_unixtime` 超过 3 个周期没前进;sweep 按 `mail_id` 分片,按副本判)、
  `MailSweepInvalidRows`(出现 `expire_ms = 0` 的行,sweep 只计数不删)。原来的 `MailSystemListTruncated` 已删:ListMails 按
  `(sent_ms, mail_id)` 翻页,没有截断路径(缺口清单第 35 条)。附件重投的停摆在 `asset-channel-alerts.yaml` 的
  `AssetOpRedeliveryLoopStalled{service="mail"}`;清理或重投有一轮 panic 过(被兜住、循环还在跑)由
  `go-background-alerts.yaml` 的 `GoBackgroundPanicRecovered` 报(对全部 Go 服务的后台点位;手工 apply 同法:
  `kubectl apply -n observability -f deploy/k8s/go-background-alerts.yaml`),挂到这个 Pod 重启。抓取前提:集群里要有指向 9240 的 ServiceMonitor / PodMonitor
  (或按注解抓取的 job)。mail 没接 sqlpoolstats,连接池不在 `mysql-connection-alerts.yaml` 的覆盖范围内。
- **备份 / 恢复**:`mysql-backup-cronjob.yaml` 用 `--all-databases`,`mmorpg_mail` 自动覆盖;按库恢复的清单见上面「恢复全局库」一节(M1a 已写 mail 的消费侧核对)。
- **合服**:四张表都没有 zone 列,邮件按全局唯一的 player_id / 号段 id 存,合服不搬不改。
  **不适用**:audit auditor(`tools/merge_zone/audit_checks.go`)—— 没有可比对的 zone 维度(设计 §7.4);这是结论不是遗漏。
  一致性另有 `tools/data_consistency_check` 的 `mail_system_state.sys_mail_id` 孤儿检查(应恒为 0)。
- **上线顺序**(设计 §9.5):data-service → mail(`mail-migrate` Job Complete 后 Deployment 才 apply)→ 路由服 → gate。
  K8s 上**不期望**推送到达或能发信:默认不注入令牌(`mail_admin=disabled`),推送受 g1 / g2 命令主题存量缺口影响(设计 §4.5)。
- **剩余联机验证(未运行)**:见设计 §12.3「给构建方的顺序」;集群上:mail 两个 Pod Ready、`kubectl logs job/mail-migrate` 迁移报告恰好 4 张表、横幅 `mail_admin=disabled`。

## 排行榜 rank:全局池 + 独占库 `mmorpg_rank` + `rank-migrate` Job + 告警(2026-10-19 起 SQL 权威,docs/design/leaderboard-system.md 文首)

rank 与 trade / mail 同形:全局池服务(`$GoSvcCatalogue.rank`,`Global = $true`),`infra-up` / `all-up` 部署到 `mmorpg-infra` 一份,`zone-up` 跳过,顺序见「全局服务的部署顺序」。
共性(Job 门禁 / 等待预算 / 不删在途 Job / 退出码 / 重跑迁移)照「聚宝斋 trade」一节,这里只写不同的地方。

榜代次、写分、封榜快照与奖励意图的权威都在全球权威库。**rank 不连 Redis、不连 Kafka**,也不进共享 Redis 连接总账;旧的专用 Redis 写榜与 Kafka 快照消费都已退役,
遗留的 `manifests/infra/redis-rank.yaml` 2026-11-12 已删除(它没有部署入口,`infra-up` 从不 apply 它;旧运维设计见 leaderboard-system.md 的历史记录)。

- **可达性**:客户端读方法 `ClientPlayerRank.GetRankPage` / `GetRankAround` 只经 gate → `client-rpc-router` 可达(路由服按 `RankNodeService.rpc/` 前缀发现,
  rank 的 go-zero `Etcd.Key` 留空,D-13);`-GateRouterMode 0` 时部署得起来、探针绿,但玩家够不着(与 chat / friend / mail 同口径)。
  写入口 `RankAdmin`(开代次、投分、封榜、移除、隐藏代次)按分用途的生产者签名鉴权,不经 gate。
- **工作负载**:`manifests/go-svc/rank.yaml` = Service `rank`(51100)+ Deployment(`replicas: 2`、RollingUpdate maxSurge 1 / maxUnavailable 0、podAntiAffinity、
  `/healthz` 探针、`preStop sleep 5`、`POD_IP`、metrics 9250)+ 同文件 PDB `rank-pdb`。两个副本共享 SQL,邮件奖励靠逐行租约投递,不选主。
- **端口登记必须逐字一致**:`go/rank/etc/rank.yaml` 的 `ListenOn` / `MetricsListenAddr` 是真源,`go_services.ps1` 与 `$GoSvcCatalogue` 的 `Port`、生成的 ConfigMap、
  本 manifest 的 Service / `containerPort` / 探针 / `prometheus.io/port` 与它对齐(契约 §7;契约测试从服务 yaml 取端口逐处核对)。镜像名 `mmorpg-rank` 与 `go_svc_image.ps1` 一致。
- **ConfigMap**:`go-svc-rank-config` 整份镜像 `go/rank/etc/rank.yaml`,只改写监听与依赖地址(`ListenOn`、`MetricsListenAddr`、etcd、`DataServiceRpc` 改走 etcd 发现、`MailRpc` 指向 `mail.<infra>:50900`、`TableDir`);
  `Mode` dev 档 `dev`、其余 `pro`,非 dev 档固定 `AutoMigrate: false`;`Backend` 跟 `-DatabaseBackend` 走。
- **建库 / 建表**:`mmorpg_rank` 登记在 `deploy/mysql-init/00_init_zone_dbs.sql`;表由 `manifests/go-svc/rank-migrate.yaml`(`args: ["-f", "/app/etc/rank.yaml", "-migrate"]`)
  按 `proto/rank/rank_table.proto` 建,目录条目 `MigrateJob`,门禁同 trade。rank 与 mail 一样把「缺普通索引」升级成退出码 4(需人工),错误里列出缺的是哪张表的哪条索引。DSN 来自目录条目的 `schemaPermissionSecret` 的 `dsn` 键(环境变量 `MMORPG_RANK_SQL_DSN`),账号是 schema 主体,和注入的 `MMORPG_SQL_SCHEMA_PRINCIPAL` 出自同一个 Secret。guild、mail 同样。
- **密钥**:`domain-service-secrets` 的 `rank-producer-admin`、`rank-producer-match`(环境变量 `RANK_PRODUCER_SECRET_MATCH`,match 投分用)、`mail-producer-rank`(rank 调 mail 发奖用),
  都是 `optional: false`,由运维预置,脚本不生成也不读取真实值。
- **写分来源**:match 把评分写进全球权威库已提交的发件箱,`authority.RunRankPublisher` 按 `GlobalMatch.RankEndpoint`(`rank.<infra>:51100`)顺序调 `RankAdmin.SubmitRankScores`;
  RPC 超时不推进游标,重试用同一业务 ID。match 缺 `RANK_PRODUCER_SECRET_MATCH` 或 `RankEndpoint` 时拒启。不经 Kafka,没有发布开关。
- **告警**:`deploy/k8s/rank-alerts.yaml`(PrometheusRule,与 mail / player-inbox 同法安装):
  ```bash
  kubectl apply -n observability -f deploy/k8s/rank-alerts.yaml
  ```
  `RankWriteFailing`(SQL 写持续失败)、`RankRewardScanFailing`(奖励待办查询持续失败)、`RankRewardOverdue`(可领取奖励超过 15 分钟未投递,critical)、
  `RankRewardDispatchFailing`(邮件奖励持续未能确认投递)、`RankRewardInvalidPayload`(奖励原件有坏附件)。
  规则引用的指标名由契约测试与 `go/rank/internal/metrics` 逐个核对。抓取前提:集群里要有按注解抓取 rank 指标端口(9250)的 job 或 PodMonitor。
- **连接数**:`MaxOpenConns`(16)× 2 副本计入 MySQL 连接总账(`RankReplicas` / `RankMaxOpen`)。
- **合服**:榜按全局唯一的 player_id 存、没有 zone 维度,合服不搬不改;audit auditor 不适用(结论不是遗漏)。
- **上线顺序**:没有开关,`infra-up` 一次部署 rank 与 match。rank 还没起来时 match 的投分 RPC 失败、游标不推进,rank 起来之后接着投。

## 支付 payment:全局池 + 独占库 `mmorpg_payment` + `payment-migrate` Job + 回调入口 Service(2026-11-19,docs/design/payment-recharge.md §22;未运行,待 Gemini 验证)

payment 与 rank 同形:全局池服务(`$GoSvcCatalogue.payment`,`Global = $true`),`infra-up` / `all-up` 部署到 infra namespace 一份,`zone-up` 跳过,顺序见「全局服务的部署顺序」。
共性(Job 门禁、等待预算、不删在途 Job、退出码、重跑迁移)照「聚宝斋 trade」一节,这里只写不同的地方。它不提供金丝雀副本。

- **三个端口**:gRPC 51200(客户端协议 `ClientPlayerPayment`,只经 gate → `client-rpc-router` 可达);指标与探针 9280;渠道回调 18130(明文 HTTP,路径 `/notify/<渠道名>`)。
  `go/payment/etc/payment.yaml` 的 `ListenOn` / `MetricsListenAddr` / `Payment.NotifyListenAddr` 是真源,目录的 `Port`、清单与配置模板与它对齐(契约测试核对)。
- **工作负载**:`manifests/go-svc/payment.yaml` = Service `payment`(51200,只在集群内)+ Service `payment-notify`(回调入口)+ 写者 StatefulSet(2 副本、`/healthz` 探针、`preStop sleep 5`)+ PDB `payment-pdb`。
  两个副本都处理请求;后台任务靠行上的租约列互斥,不选主。
- **回调入口**:Service `payment-notify` 对外 443,回源到容器的 18130。不用 Ingress。
  - 类型与 gate 对外 Service 同一口径:`-OpsProfile managed-cloud` 是 `LoadBalancer`,`bare-metal` 是 `NodePort`,`custom` 取 `-GateServiceType`(缺省 `NodePort`)。
  - HTTPS 不在 Pod 里终结:托管云用云厂商的 Service 注解在负载均衡上挂证书,自建集群由外部七层终结后回源到这个 Service。注解与外部七层都不由脚本生成。
  - 各渠道后台登记的回调地址是 `https://<支付域名>/notify/<渠道名>`。渠道名:`wechat_pay`、`alipay`、`wechat_minigame`、`douyin_minigame`、`apple`、`google`。
  - 域名解析到这个 Service 的外部地址(`kubectl -n <infra> get svc payment-notify`)。微信支付、支付宝还要在支付配置里把 `Payment.NotifyBaseURL` 写成 `https://<支付域名>`。
- **支付配置(`-PaymentConfigPath`)**:参数指向一份 YAML,里面只有顶层 `Payment:` 一段,写法照 `go/payment/etc/payment.yaml` 的同名段,不放密钥值。脚本用它替换配置模板里的整段。
  - 两项由脚本写死,文件里写了什么都不用:`NotifyListenAddr: 0.0.0.0:18130`,以及整个 `Mall` 子段(`BaseURL` 指向集群内的商城,`PaymentSecretEnv: MMORPG_COMMERCE_PAYMENT_SECRET`)。
  - 不给这个参数时:dev 用服务 yaml 的段,只开 `devpay`;staging / prod 一个渠道都不开,payment 起得来,`ListPayChannels` 回空。
  - 合规闸不在部署脚本里放宽:非 dev 档 `Mode` 固定 `pro`,go/payment 的 `config.Validate` 照常拒绝没过闸的渠道。`devpay` 在非 dev 档由脚本先拒一次。
  - 文件形状不对在任何写操作之前拒绝:只能有 `Payment:` 一个顶层键,子键缩进两格,不用制表符,渠道段写成块式,各 `*Env` 键的值必须是环境变量名。报错不回显文件内容。
  - 只在部署全局 Go 服务时有效(`infra-up`,或不带 `-SkipInfra` 的 `all-up`);`zone-up` 带上它会被拒绝。包装入口(`dev_tools.ps1` / `k8s_image.ps1`)不透传,直接调 `k8s_deploy.ps1`。
- **密钥**(都不进 ConfigMap):
  - 商城调用密钥(payment 角色):部署输入 `MMORPG_COMMERCE_PAYMENT_SECRET` → Secret `commerce-payment` → 容器里的同名变量。Pod 模板带指纹,换密钥自动滚动。与商城那边同值,见「商城 mall」。
  - dev 的 `devpay` 联调密钥:部署输入 `MMORPG_PAYMENT_DEVPAY_SECRET` → Secret `payment-devpay`,dev 没注入时用回落值。给了 `-PaymentConfigPath` 时这一把不注入。
  - 真实渠道的密钥:由运维预置在 infra namespace 的 Secret `payment-channel-secrets`,键名就是支付配置里各 `*Env` 键写的变量名(没写的取服务 yaml 的缺省名),清单用 `envFrom` 整体注入。
    脚本不生成、不读它的值。开着的渠道要哪些键,脚本在任何写操作之前核对这个 Secret 在不在、键齐不齐、值是不是空的(`Assert-PaymentChannelSecrets`);DryRun 不连集群,只打一行将要核对什么。
    这个 Secret 没有指纹:改了之后要 `kubectl -n <infra> rollout restart statefulset/payment`。
  - 清单还引用 `domain-service-secrets` 的 `account-directory-payment`(变量 `MMORPG_ACCOUNT_DIRECTORY_SECRET_PAYMENT`,按玩家查实名的调用密钥,`optional: false`)。
    它是实名防沉迷那一批加的,由部署补齐(全集群同值,见 Optional Flags 的 `-ResyncDomainServiceSecrets`),缺了 payment 的 Pod 起不来;见上文 Optional Flags 里「实名与防沉迷」一段与[开服手册](../../docs/ops/k8s-open-server-runbook.md) §1。
- **配置模板**:ConfigMap `go-svc-payment-config` 整份镜像 `go/payment/etc/payment.yaml`,只改写监听与依赖地址(`ListenOn`、`MetricsListenAddr`、etcd,根 `Etcd.Key` 写空串),`Payment` 段按上面的规则渲染,末尾加 `DbPlacement`。
  `Mode` dev 档 `dev`、其余 `pro`;`Backend` 跟 `-DatabaseBackend`。payment 是写者:常驻进程读运维预置的 `runtimeConfigSecret`,这份 ConfigMap 是运维照抄的模板。改了支付配置,运行配置要跟着改。
- **建库与建表**:`mmorpg_payment` 登记在 `deploy/mysql-init/00_init_zone_dbs.sql`。表由 `manifests/go-svc/payment-migrate.yaml`(`-migrate`)建,DSN 取目录条目 `schemaPermissionSecret` 的 `dsn` 键(变量 `MMORPG_PAYMENT_SQL_DSN`)。
  迁移只建表,不读渠道密钥;但配置照样过 `config.Validate`,所以 `schemaConfigSecret` 照抄整份配置模板,`Payment` 段也要在。initdb 只在 mysql PVC 为空时执行,dev 集群内 MySQL 的存量 PVC 要手工建库:
  ```bash
  kubectl exec -n <infra> deploy/mysql -- sh -c 'mysql -uroot -p"$MYSQL_ROOT_PASSWORD" -e "CREATE DATABASE IF NOT EXISTS mmorpg_payment DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;"'
  ```
- **boot 目录**:`MMORPG_SQL_K8S_BOOT_CATALOG` 要有 `<infra>/payment` 条目(`replicas` 2),写法同其它写者,见[开服手册](../../docs/ops/k8s-open-server-runbook.md) §1。
- **准入**:`-NetworkPolicies on` 时 51200 只放行 `client-rpc-router`。9280 与 18130 是清单里声明的其它端口,对任何来源开放:回调来自集群外,靠渠道签名验真。
- **连接数**:`MaxOpenConns`(16)× 2 副本计入 MySQL 连接总账(`PaymentReplicas` / `PaymentMaxOpen`)。
- **告警**:`deploy/k8s/payment-alerts.yaml`(PrometheusRule,与 rank / mail 同法安装,2026-11-20,未运行):
  ```bash
  kubectl apply -n observability -f deploy/k8s/payment-alerts.yaml
  ```
  `PaymentMallSyncStalled`(有付款超过 10 分钟没记进商城,critical)、`PaymentMallRejected`(商城拒收,要人工,critical)、`PaymentFactStoreFailing`(事实写不进库,critical)、
  `PaymentFactNeedsManual`(孤儿或冲突的付款)、`PaymentNotificationRetrying` / `PaymentNotificationRejected`(回调处理不成 / 验签不过)、
  `PaymentChannelCallFailing`(调渠道接口失败)、`PaymentRefundFailed`(渠道退不了款)。指标名与取值由契约测试对照 `go/payment/internal/core/workers.go`。
- **没做的**:回调入口的证书、域名与云厂商注解要运维自己配;渠道的真实商户参数没有接过真实接口(设计 §22.11)。
- **验证(交 Gemini,未运行)**:`pwsh -NoProfile -File tools/scripts/tests/k8s_mall_payment_deploy_contract.tests.ps1`,以及改到的 `k8s_deploy_contract`、`k8s_migrate_gate`、`logical_db_deploy_contract`、`redis_player_cluster_contract` 四份契约测试。

## 商城 mall:全局 Java 服务 + 独占库 `mmorpg_mall` + `mall-schema` Job(2026-11-19,docs/design/payment-recharge.md §22;未运行,待 Gemini 验证)

官方商城(`java/mall_game`)在 infra namespace 部署一份,全服共用,`zone-up` 不部署它。它只给集群内的 trade 与 payment 调用,没有对集群外的入口,不提供金丝雀副本。

- **什么时候部署**:`infra-up`(或不带 `-SkipInfra` 的 `all-up`)同时给了 `-GoSvcRegistry` 与 `-JavaSvcRegistry`、没带 `-SkipGoSvc` / `-SkipJavaSvc` 时部署(`Test-GlobalJavaSvcDeployed`)。
  只给 `-JavaSvcRegistry`、不部署全局 Go 服务时不部署商城,脚本打一条 `[Mall]Skipped:` 警告。
- **先后**:配置模板与闸门表 Job 在第一步(基础设施阶段,`Apply-MallPrepare`)。进程在第二步、排在全局 Go 服务之后起(`Apply-MallWorkload`):它出问题不挡住别的全局服务。
  全新集群上第二步要等第一个 zone 的 data-service 就绪,和全局 Go 服务同一条规则(「全局服务的部署顺序」)。
- **工作负载**:`manifests/java-svc/mall.yaml` = Service `mall`(ClusterIP,18120)+ 写者 StatefulSet(2 副本)+ PDB `mall-pdb`。形状照 gateway:写者的 init 容器、控制卷与标签由脚本注入。
  探针与 Prometheus 指标走独立管理口 `18121`(`java-svc-mall-config` 写 `management.server.port: 18121` 与 `exposure.include: health,prometheus`,脚本向 Pod 模板注入 `prometheus.io/*` 注解,Service 不暴露 `18121`;做法同 gateway,避免业务线程池或共享库抖动把两副本同时判死)。jar 内默认 `application.yaml` 仍保持单端口只暴露 `health`(`HmacAuthentication` 仅放行 readiness / liveness 无正文 GET)。
- **库与档位**:`mmorpg_mall` 与其余逻辑库在同一个全球权威 SQL 入口上(`-GlobalAuthorityTiDBHost`)。规则在 `Resolve-MallSqlMode`:
  - `-DatabaseBackend tidb`:核对 TiDB;运行模式 dev 档是 `dev`,其余是 `prod`。
  - `-DatabaseBackend mysql` 且 dev 档:运行模式 `dev`,不核对 TiDB。
  - `-DatabaseBackend mysql` 且 staging / prod:在任何写操作之前拒绝。`java/mall_game` 的生产模式只认 TiDB,没有网关那样的 mysql 档。这种部署跑 `infra-up` 时不要给 `-JavaSvcRegistry`,商城不部署。
- **boot 目录**:`MMORPG_SQL_K8S_BOOT_CATALOG` 要有 `<infra>/mall` 条目(`replicas` 2),写法同 gateway,见[开服手册](../../docs/ops/k8s-open-server-runbook.md) §1。
  名册定下来之前的第一遍,条目里除了两个 schema Secret 还要 `registrarImage`(按摘要固定):闸门表 Job 跑的就是这个镜像,与 gateway 同理。开服手册还没有写商城这一条。
  常驻进程读运维预置的 `runtimeConfigSecret`。ConfigMap `java-svc-mall-config` 是模板:每个槽位照抄一份,把 `spring.datasource` 的账号、口令换成这个槽位的。
- **建库与建表**(建好库之后,表都由部署脚本的 Job 建):
  1. 建库:`mmorpg_mall` 登记在 `deploy/mysql-init/00_init_zone_dbs.sql`,只对 dev 集群内 MySQL 的空 PVC 生效;外部 TiDB / MySQL 由运维建库。存量 PVC 手工建:
     ```bash
     kubectl exec -n <infra> deploy/mysql -- sh -c 'mysql -uroot -p"$MYSQL_ROOT_PASSWORD" -e "CREATE DATABASE IF NOT EXISTS mmorpg_mall DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;"'
     ```
  2. 闸门表与业务表:Job `mall-schema`(`manifests/java-svc/mall-schema.yaml`)跑 `writer_authority -command prepare-schema -schema mmorpg_mall -ddl-file /app/mall-schema/schema.sql`。各档位都跑,门禁同其它迁移 Job,用目录条目的 `schemaPermissionSecret`。
  3. 业务表的来源:`java/mall_game/src/main/resources/db/schema.sql` 由部署脚本原样渲染进 ConfigMap `mall-schema-sql`,做法同 gateway 的建表 Job。
     文件里只有 `CREATE TABLE IF NOT EXISTS` 与 `INSERT IGNORE INTO`,Job 每次部署重跑都无害。
     重跑不升级已有的库:表已存在就跳过,存储合同戳也不改。结构与代码对不上时商城启动核对失败、Pod 起不来,要清空 `mmorpg_mall` 再部署(项目未上线,没有迁移路径)。
- **调用密钥**:四个调用角色各一把 HMAC 密钥,走工作负载密钥目录(`$script:WorkloadSecretCatalog`),各自一个单键 Secret(键 `secret`),容器里的变量与部署输入同名,Pod 模板带指纹。

  | 部署输入(环境变量) | Secret | 读它的工作负载 |
  |---|---|---|
  | `MMORPG_COMMERCE_GATEWAY_SECRET` | `commerce-gateway` | mall、trade |
  | `MMORPG_COMMERCE_PAYMENT_SECRET` | `commerce-payment` | mall、payment |
  | `MMORPG_COMMERCE_DELIVERY_SECRET` | `commerce-delivery` | mall、trade |
  | `MMORPG_COMMERCE_ADMIN_SECRET` | `commerce-admin` | mall、gm-admin(GM 后台的运营处置页,见下一节) |

  - dev 档没注入时用公开回落值,照样经 Secret 注入;staging / prod 必须注入,注入回落值同样拒绝。
  - 形状各档位都查:至少 32 字节;不含空白、双引号、反斜杠、控制字符和 `${`;几把互不相同。报错只点变量名。
  - 只在部署全局 Go 服务时解析,`zone-up` 不要这些变量。admin 那把只在部署商城时解析。
  - trade 以前在清单里手写的 `domain-service-secrets` 引用(`commerce-gateway` / `commerce-delivery` 两个键)已删,只剩目录这一条注入路径。
- **trade 与 payment 怎么找到商城**:trade 的 `Mall.URL` 与 payment 的 `Payment.Mall.BaseURL` 都由脚本写成 `http://mall.<infra>:18120`。trade 只有资产通道开着(`-AssetOps on`)时才连商城。
  本次没部署商城(没给 `-JavaSvcRegistry`)时这个地址照写;商城不在,调用会失败。
- **允许的支付渠道**:模板的 `commerce.allowed-payment-channels` 取同一次渲染里 payment 开着的渠道,不各写一份。改了支付渠道要重新 `infra-up`,并把商城各槽位的运行配置同步改掉。
- **准入**:`-NetworkPolicies on` 时 18120 只放行 `trade`、`payment` 与 GM 后台 `gm-admin`(`/internal/admin/*`,2026-11-27 双人复核批 7)。策略名是 `mall-grpc-allowlist`:沿用 `-grpc-allowlist` 后缀,`k8s_netpol_probe.ps1` 按这个后缀找策略,商城这一份也会被实测。
- **连接数**:Hikari 池上限 16(写在 `DatabaseConfiguration.poolConfig`,没有配置项)× 2 副本计入 MySQL 连接总账(`MallReplicas` / `MallMaxPool`)。和 gateway 一样,本次部不部署都计入。
- **镜像**:`mmorpg-mall`,`java_svc_image.ps1` 与 gateway 一起构建。
- **验证(交 Gemini,未运行)**:同上一节。

## GM 后台 gm-admin:全局 Java 服务,只在集群内,只走 OIDC(2026-11-27,docs/design/admin-identity-and-dual-control.md §11.4;未运行,待 Gemini 验证)

后台(`java/gm_admin`,JeecgBoot 扩展)在 infra namespace 部署一份。管理员只面对它:高风险命令经它的流水由第二个人批准后才下发,
各资源服务的管理口令与密钥只挂给它和资源服务本身。

- **什么时候部署**:部署全局 Go 与 Java 服务的 `infra-up` / `all-up`(同商城的条件)再给 `-GmAdminOidcIssuer`、`-GmAdminOidcClientId`、
  `-GmAdminOidcRedirectUri`、`-GmAdminOidcRoleMapping` 四项(要一起给;别的命令给了在写操作之前拒绝)。不给 = 不部署,已部署的不删。
  进程与商城同一步、排在它之后(`Apply-GmAdminWorkload`)。
- **工作负载**:`manifests/java-svc/gm-admin.yaml` = Service `gm-admin`(ClusterIP,只暴露前端 3101)+ Deployment(1 副本,多副本安全)。一个镜像两个容器:
  后端 JeecgBoot 听 18090,前端 nginx 听 3101、发静态页并把 `/jeecgboot/` 反代到同 Pod 的后端。根文件系统只读,不挂 ServiceAccount 令牌。
- **怎么打开**:不建 Ingress。`kubectl -n <infra> port-forward svc/gm-admin 3101:3101`,浏览器开 `http://127.0.0.1:3101/`。
  `-GmAdminOidcRedirectUri` 填 `http://127.0.0.1:3101/login` 并在身份提供方登记同一个值(后台只许回环地址走明文回调)。
  要给运营配内部入口时自己加,回调地址换成那个 https 地址。
- **登录**:配置模板写 `gm.identity.mode: oidc`,原生口令登录与原生 `/sys/**` 管理页关闭,双人复核恒开。角色映射的值只能是
  `admin`、`gm_operator`、`gm_approver`、`gm_auditor`(后台迁移 7 建的标准角色);发行方必须是 https。
- **运维预置的 Secret `gm-admin-runtime`(infra namespace)**:后台独立的管理库(`gm_admin`,JeecgBoot 上游表结构:`java/gm_admin/prepare.py` 产出的
  `build/gm-admin-runtime/sql/001-jeecg.sql`,首次部署前由运维导入)与独立的单机 Redis。键:`jdbc-url`、`db-user`、`db-password`、`redis-host`、
  `redis-port`、`redis-password`。部署脚本在任何写操作之前核对它在、键齐,不读值、不建、不删(部署脚本不经手任何数据库口令)。改了要 `kubectl rollout restart deployment/gm-admin`。
- **密钥**(全部只给后台与资源服务本身,契约测试钉住;没设的那一路不可用,资源服务那一侧的入口保持关闭):

  | 部署输入(环境变量) | Secret(工作负载密钥目录) | 读它的工作负载 | 资源服务那一侧 |
  |---|---|---|---|
  | `MMORPG_GM_OIDC_CLIENT_SECRET` | `gm-admin-oidc` | gm-admin | 身份提供方的机密客户端;部署后台就必须给 |
  | `MMORPG_TRADE_MANUAL_RESOLUTION_SECRET` | `trade-manual-resolution` | trade、gm-admin | trade 配置写 `Commerce.ManualResolutionSecretEnv` 与环境名 `<档位>-global` |
  | `MMORPG_MATCH_MANUAL_RESOLUTION_SECRET` | `match-manual-resolution` | match、gm-admin | match 配置写 `GlobalMatch.ManualResolutionSecretEnv` 与环境名 `<档位>-global` |
  | `MMORPG_DATA_SERVICE_ADMIN_TOKEN` | `data-service-admin-token` | data-service、gm-admin | data-service 配置写 `AdminTokenEnv`(回收五个入口与名字释放的运维路径) |
  | `MMORPG_LOGIN_ADMIN_TOKEN` | `login-admin-token` | login、gm-admin | login 直接读这个变量(以前读 `domain-service-secrets` 的同名键,已改) |
  | `MMORPG_GATEWAY_ADMIN_MACHINE_KEY` | `gateway-admin-machine-key` | gateway | gateway 配置写 `admin.machine-key`;只给配置表发布命令行 table-bundle(运维机上 `MMORPG_ADMIN_KEY` 填它、带 `-operator table-bundle`) |
  | `MMORPG_COMMERCE_ADMIN_SECRET` | `commerce-admin` | mall、gm-admin | 见上一节 |

  - 另外三把沿用已有的 Secret:网关管理口令 `MMORPG_GATEWAY_ADMIN_API_KEY`(脚本在 infra namespace 另建同名 `gateway-admin-api-key` 给后台)、
    收件箱运维口令 `MMORPG_PLAYER_INBOX_ADMIN_TOKEN`(与 player-inbox 共用 `player-inbox-admin-token`)、邮件 / 榜单的 admin 生产者密钥
    (清单直接引用运维预置的 `domain-service-secrets` 的 `mail-producer-admin` / `rank-producer-admin`)。
  - 形状各档位都查:至少 32 字节(OIDC 客户端密钥 16 字节);不含空白、双引号、反斜杠、控制字符和 `${`;各入口之间、与别的密钥互不相同。报错只点变量名。
  - **同一把要在 `infra-up` 与 `zone-up` 之间保持同值**(后台在 infra,login、data-service、gateway 在 zone):值不同时那一路一律被拒,不会改错数据。
- **下游地址**:配置模板写集群内 Service 名、明文(`<服务>.<命名空间>.svc:<端口>`;集群内服务之间本来就是明文,后台只许回环与这种名字走明文)。
  login、gateway、data-service、player-locator 指向 data-service 已就绪的那个 zone:它们的管理入口操作的都是全服数据。场景玩家命令只限 dev / test 服,集群里不开。
- **准入**:`-NetworkPolicies on` 时,后台调到的 login、trade、mail、rank、match、mall 的准入名单都放行 `gm-admin`;后台自己另有策略 `gm-admin-ingress-deny`,
  拒绝其它 Pod 连它(port-forward 与 kubelet 探针不受影响)。关掉时删掉这份策略。
- **应急开关**:staging / prod 在任何写操作之前拒绝把双人复核的应急开关提交成 true(mail / rank / login / data_service / player_inbox 的 `AdminAllowUnapproved`、
  trade / match 的 `ManualResolutionAllowUnapproved`、商城的 `commerce.admin-allow-unapproved`;`Assert-DualControlEmergencySwitchesOff`)。告警见 `deploy/k8s/dual-control-alerts.yaml`。
- **镜像**:`mmorpg-gm-admin`,`java_svc_image.ps1` 打包宿主机上先构建好的后端 jar 与前端静态页(`deploy/k8s/Dockerfile.gm-admin`;构建顺序见 `java/gm_admin/README.md`「K8s 镜像」)。
  打包前核对产物比源码新,没构建或构建旧了直接失败;所以 `publish_images.ps1` 与 `dev_tools.ps1 build-images` 现在要求宿主机先把后台产物构建好。
  也核协议:jar 里内嵌的协议描述(`gm-contracts.pb`)来自 `prepare.py` 那一刻的 `proto/`,描述要比 `proto/` 下每个 `.proto` 都新、jar 要比描述新,否则拒绝打包。改了任何协议都要重跑 `prepare.py` 再构建。
- **只读根文件系统上的几处可写目录**:配置模板只读挂在 `/app/k8s-config`;`/app/config` 是一块 64Mi 的临时卷,上游的代码模板初始化(`CodeTemplateInitListener`)
  启动时往「工作目录/config」拷内嵌模板(在线代码生成在 prod 档与 oidc 模式下都用不到,只是不让它每次启动打异常栈);`/tmp` 与 `/app/uploads` 同样是有上限的临时卷;日志只打控制台。
  后端用 JeecgBoot 的 `prod` 档(本机开发用 `dev` 档),第一次在集群里起要看一遍后台日志。
- **来源地址**:前端 nginx 用自己看到的对端覆盖 `X-Forwarded-For` / `X-Real-IP`(不追加),浏览器自带的头伪造不了后台日志与审计里的来源地址。以后加内部入口时改成只信那个入口给的头。
- **验证(交 Gemini,未运行)**:`pwsh -NoProfile -File tools/scripts/tests/k8s_gm_admin_deploy_contract.tests.ps1`,以及 `k8s_deploy_contract.tests.ps1`、`k8s_mall_payment_deploy_contract.tests.ps1`。

## scene 节点场景归属对账告警(2026-11-10,缺口清单第 33 条;未编译、未在集群上验证)

- scene 节点每 10 秒读本地场景的 `scene:{ctl:<z>}:<id>:node` 与本节点号持有者 `node:{ctl:<z>}:{n}:holder`(都在本 zone 的控制域 Redis,scene_manager 写),
  不归本进程的场景按每轮 200 名住户的预算排空销毁,与 etcd 失联期间照常收敛。设计见 `docs/design/scene-node-ownership-reconcile.md`。
- **告警**:`deploy/k8s/scene-ownership-alerts.yaml`(PrometheusRule,与 `owner-epoch-alerts.yaml` 同法安装),读 scene 的 Prometheus 出口
  (`-CppMetricsPort`,缺省 9400;传 0 时没有出口,这组告警永远不响)。处置见 `docs/ops/scene-node-role-split.md` §7.1:
  ```
  kubectl apply -n observability -f deploy/k8s/scene-ownership-alerts.yaml
  ```
  共 6 条(2026-11-11 加 `SceneOwnershipOwnHolderUnknown`:节点托管着场景却一直没读到自己的持有者记录)。scene_manager 侧另有
  `SceneManagerEtcdRevisionRegressed`(etcd 修订号倒退,在 `scene-manager-alerts.yaml`,随那份文件一起装;处置见 `docs/ops/etcd-maintenance-runbook.md` §7a)。
- 没有新开关、没有新部署参数;持有者键、纪元旁记与本 zone 的修订号水位、纪元随 scene_manager 升级自动写,不需要迁移(项目尚未上线)。

## scene 版本错位告警(2026-11-12,混版本持久字段保护 §4.4;未编译、未在集群上验证)

- scene 的补缴扣还(`CurrencySystem::AddCurrency`)遇到带着更新版本字段的欠款时不扣还、不删除、收入全额入账,原先只打一行
  `metric=persist_version_skew where=currency_clawback` 的 WARN;现在同一时刻计一次进程计数,导出为 `scene_currency_clawback_version_skew_total`
  (`cpp/libs/services/scene/player/system/currency_metrics.cpp`,启动即以 0 导出)。
- **告警**:`deploy/k8s/persist-version-skew-alerts.yaml`(PrometheusRule,与 `owner-epoch-alerts.yaml` 同法安装),读 scene 的 Prometheus 出口
  (`-CppMetricsPort`,缺省 9400;传 0 时没有出口,这组告警永远不响):
  ```
  kubectl apply -n observability -f deploy/k8s/persist-version-skew-alerts.yaml
  ```
  1 条:`SceneCurrencyClawbackVersionSkew`(warning,10 分钟里出现就报;健康时恒 0,非 0 = 有 scene 停在旧版本、被回滚,或发布次序被打破,
  处置写在规则的 description 里)。指标名由 `tools/scripts/tests/persist_version_skew_alerts_contract.tests.ps1` 对照 C++ 源码钉住。
- 2026-11-27 加第 2 条 `SceneAssetOpVersionSkew`:资产通道的六个 `where`(asset_debit / asset_recall_debt / asset_recall / asset_request /
  asset_currency / asset_config)导出为 `scene_asset_op_version_skew_total{where}`(`asset_op_system.cpp`),原来是 `asset-channel-alerts.yaml`
  文件头的 LogQL 值班查询。同批 `owner-epoch-alerts.yaml` 加组 `owner-epoch.scene`(`SceneAssetOpOwnerEpochUnknown`,资产操作因 owner_epoch
  未铸造被挡)。两条都由 `tools/scripts/tests/persist_version_skew_alerts_contract.tests.ps1` 钉住。
- 没有新开关、没有新部署参数。版本错位的其余 `where`(inbox_* / battle_item / battle_pet 等)还只在 scene 日志里(值班查询见 `player-inbox-alerts.yaml` 文件头)。

## 战斗结算收尾告警(2026-11-27,原 LogQL 值班查询改 PromQL;未编译、未在集群上验证)

- battle 与 scene 的结算类信号原来只在结构化日志里,`asset-channel-alerts.yaml` 文件头为它们写了十一条 LogQL 值班查询,Loki ruler 没接线、
  不会自己响。现在都经 C++ 节点的 Prometheus 出口导出(启动即以 0 导出),十条改成 PromQL 规则并从文件头删掉;日志行保留,按局排查仍看它们。
  只剩 `battle_sql_outcome_unflushed_at_shutdown`:它在进程退出前那一刻才打,之后抓取等不到计数,留在日志查询里。
- **告警**:`deploy/k8s/battle-settlement-alerts.yaml`(PrometheusRule,同法安装;`-CppMetricsPort` 传 0 时没有出口,这组告警永远不响):
  ```
  kubectl apply -n observability -f deploy/k8s/battle-settlement-alerts.yaml
  ```
  9 条。battle 组 `battle.settlement`:`BattleSqlOutcomeRoomsStuck`(按 instance 报,处置三步写在 description 里)、
  `BattleSqlOutcomeSigningKeyMissing`(gauge 现判;原来的日志只在第一次缺失时打一行,10 分钟后查询就灭了)、`BattleSettlementSourceFailed`,都是 critical。
  scene 组 `scene.battle-settlement`:续冻到上限、道具预留超期、普通生死状待退银两超期、终局查询未知(10 分钟超过 20 次)、物品号段不够、
  战斗掉落邮件寄不出去,都是 warning。资产通道的版本错位改到 `persist-version-skew-alerts.yaml`(下一节)。
  指标名与标签取值由 `tools/scripts/tests/battle_settlement_alerts_contract.tests.ps1` 对照 C++ 源码钉住。
- 没有新开关、没有新部署参数。同一批导出的其余业务计数(scene 退出收尾 / 栅栏 / 离线托管,battle 事件,gate 两条 lane 与进场补发)
  本轮不加告警,清单见 `docs/design/infra-reconnect-overview.md` §1.8。

## Go 服务后台循环的活性与 panic 告警(2026-11-11~12,缺口清单第 25 条;未编译、未在集群上验证)

- 按片分工的后台循环(资产指令重投、GM 回收派发、mail 过期清理、帮会 / 交易终态清理、match 终局发件箱)各报一个「最近一次跑完一轮的时刻」
  (`*_last_run_unixtime`,口径只在 `go/shared/looplive` 一处实现);match 经 `StartSourceLoop` / `StartRelayLoop` 起的循环与投榜循环共用一族
  `match_loop_last_run_unixtime{point}`。停摆规则按副本判,随各自的告警文件安装:`asset-channel-alerts.yaml` 的 `asset-channel.loop-liveness` 组(3 条)、
  `mail-alerts.yaml` 的 `MailSweepStalled`、`match-outcome-outbox-alerts.yaml` 的 `MatchOutcomeOutboxLoopStalled`、`match-alerts.yaml` 的
  `MatchBackgroundLoopStalled`(按副本、按点位判)、`player-inbox-alerts.yaml` 的 `PlayerInboxLoopStalled`(2026-12-25)。
  设计见 `docs/design/assetop-redelivery-sharding-20261110.md` §14.3、§14.10。
- 活性只看「有没有跑完一轮」,成败都算。match 的两个保留期清理(剧本审核流水、观战意图)另有失败与逾期告警:`match-alerts.yaml` 的
  `match.retention` 组(`MatchRetentionPurgeFailing`、`MatchRetentionBehind`,2026-11-20),随该文件一起安装;设计见 `docs/design/battle-script.md` §6.4。
  排位换季卡住也另有告警:同一文件的 `match.ranked-season` 组(`MatchRankedSeasonNotOpened` 到期 90 分钟没开出新赛季、`MatchRankedSeasonNotFinished`
  旧赛季到期一天没收尾,2026-12-22);设计见 `docs/design/ranked-play-production-architecture.md` §2.5。
  过了截止却清不掉的成局由同一文件的 `match.formation-recovery` 组报(`MatchFormationsStranded` 进不了自动恢复、`MatchDeadlineAbortOverdue`
  过了最晚落定时刻还没作废,2026-12-25);处置见 `docs/ops/match-formation-manual-abort-runbook.md`。
  match 的事务死锁会整笔重做一次,玩家和返回值都看不出来,由同一文件 `match.transaction` 组的 `MatchTransactionDeadlock` 报(2026-12-22);
  响了按告警正文找出反着加锁的两处,规则见 `docs/design/horizontal-scale-logical-db.md` §8.7。
- 这些循环与 match 的撮合、投榜循环每一轮各自 recover:一轮 panic 不打死进程、循环不退出,那一轮按结局未知打 HOLD。兜住的 panic 计
  `safego_panic_total{point}`(全部 Go 服务共用)。**告警**:`deploy/k8s/go-background-alerts.yaml`(PrometheusRule,与 `owner-epoch-alerts.yaml` 同法安装):
  ```
  kubectl apply -n observability -f deploy/k8s/go-background-alerts.yaml
  ```
  4 条:`GoBackgroundPanicRecovered`(warning,对全部点位报、不列名单;第一次 panic 就报,挂到这个 Pod 重启);
  `ChatPlatformRecheckLagging`(warning,世界频道平台补审积压:最早一条没有结论的已等 3 分钟以上、持续 10 分钟,2026-12-22;
  设计见 `docs/design/rename-and-content-safety.md` §7.3);
  `GoBackgroundLoopStalled`(warning,`safego.Loop` 起的循环超过三个节拍加半小时没跑完一轮,按副本、按循环判,2026-12-25);
  `GaugeReadingStale`(warning,别的告警直接读的数一直没有副本算得出来,那条告警此刻是瞎的;哪个读数归哪个循环、怎么处置见
  `docs/design/alert-reading-freshness.md` §3、§4,2026-12-25)。抓取前提与各服务自己的告警文件相同。
  前两条的指标名、式子形状与阈值由 `tools/scripts/tests/loop_liveness_alerts_contract.tests.ps1` 对照代码钉住,
  后两条由 `tools/scripts/tests/alert_reading_freshness_test.py` 钉住。
- 没有新开关、没有新部署参数。

## Go 服务 etcd 节点注册告警(2026-11-19,断线重连 R4 / R17;未在集群上验证)

- 全部 Go 服务的节点注册都走 `go/shared/noderegistry`,它报 `noderegistry_registered{prefix}`(此刻是否在服务发现里)、
  `noderegistry_lease_lost_total{prefix}`、`noderegistry_reregister_failure_total{prefix,reason}`。注册丢了进程照样活着、探针照样过,
  K8s 不会重启它,只有这组告警能发现。**告警**:`deploy/k8s/noderegistry-alerts.yaml`(与 `go-background-alerts.yaml` 同法安装):
  ```
  kubectl apply -n observability -f deploy/k8s/noderegistry-alerts.yaml
  ```
  2 条:`NodeRegistryInstanceUnregistered`(warning,副本 3 分钟以上不在发现里)、`NodeRegistryLeaseFlapping`(warning,30 分钟内失租 3 次以上)。
  指标名、分组 label 与阈值由 `tools/scripts/tests/noderegistry_alerts_contract.tests.ps1` 对照代码钉住。没有新开关、没有新部署参数。
- C++ 节点(gate / scene / battle)到各依赖的连接也有了指标(断线重连 R17):`cpp_node_dependency_connections{dependency}`、
  `cpp_node_dependency_lost_total{dependency}`、`cpp_node_dependency_connect_failures_total{dependency,reason}`,dependency 取
  redis_player / redis_control / redis_other / etcd / grpc / node_link(定义在 `cpp/libs/engine/core/metrics/dependency_link_metrics.h`,
  走 C++ 节点已有的 Prometheus 出口)。**告警**:`deploy/k8s/cpp-node-dependency-alerts.yaml`(同法安装):
  ```
  kubectl apply -n observability -f deploy/k8s/cpp-node-dependency-alerts.yaml
  ```
  组 `cpp-node.dependencies` 2 条:`CppNodeDependencyConnectFailing`(warning,建连连续 5 分钟都在失败)、`CppNodeDependencyFlapping`(warning,15 分钟内意外断开 3 次以上,
  不含 node_link)。Kafka 的连接状态不在其中(librdkafka 自管连接)。
  组 `cpp-node.calls` 3 条(2026-11-27,原来这些计数只打日志):`CppNodeRpcCallFailureRatioHigh`(warning,节点间 RPC 10 分钟里超过 5% 没正常完成,
  不算热关停的拒绝与本端关机;指标 `cpp_node_rpc_*`,定义在 `cpp/libs/engine/core/network/rpc_channel_stats.cpp`)、`CppNodeKafkaProduceFailing`
  (warning,往 Kafka 发消息连续 5 分钟都有失败)、`CppNodeKafkaProducerFatal`(warning,幂等生产者 fatal 重建,正常恒为 0;指标 `cpp_node_kafka_producer_*`,
  定义在 `cpp/libs/engine/core/node/system/node/node.cpp`)。五条都由 `tools/scripts/tests/cpp_node_dependency_alerts_contract.tests.ps1` 对照 C++ 源码钉住。

## MySQL 连接总账(2026-10-13,G2b:docs/handoff/launch-readiness-20261013/spec_G2b.md)

> 状态(2026-10-17):已完成本地 DryRun 与连接总账契约验证,结果见 `docs/PROGRESS.md` 的邮件合并验证条目。**未在运行集群应用配置**;本节所有数值(`max_connections` 2600(2026-10-31 起,此前 2100)、6Gi、各池大小、余量、告警阈值)都是按公式推算或凭经验取的,**已定(2026-11-12),压测出基线后可调**,不能据此下容量结论(AGENTS §6)。
> 依据:`max_connections` 取规划档(4 个 zone、每地域 4 个存档库,`Get-MysqlConnectionPlan`)的总账峰值再留约两成余量(`mysql.yaml` 注释:手算峰值约 2036,余量 564);
> 滚动时每个 Deployment 多算 2 个实例(maxSurge 1 的新 Pod + 1 个还没释放连接的退出中旧 Pod);内存 6Gi = 缓冲池、全局开销、2600 条连接各约 1MiB、TempTable 合计约 4.8Gi,
> 再留约 1.2Gi(同一注释),超过 limits 是 OOMKill、比 1040 更糟;`DbStorePoolsBeyondPlan` 的阈值与规划档的 `TidbPlayerStoreShards` 同源。

> 2026-11-10:tidb 档(缺省)的部署里没有这台 MySQL(`mmorpg` 也在全球权威入口上,见上面「`mmorpg` 库在全球权威入口上」),总账一律对照 TiDB 规划预算,打印行写 `limit=tidb_budget`。下面讲的 `max_connections` 只约束 mysql 档。

> 2026-11-12:mysql 档连**外部主库**(MySQL 主从省钱档的生产形态)时,上限是那台主库的 `max_connections`,脚本读不到,由 `-MysqlMaxConnections <n>` 给出(打印行 `limit=mysql_external`)。以前这种部署也拿 `mysql.yaml` 的值来比,而那台集群内 MySQL 在这种部署里并不存在。staging、prod 连外部主库却不给这个参数,在任何写操作之前拒绝;dev 不给时仍按 `mysql.yaml` 的值比,打印行写 `limit=mysql_manifest_assumed`,并另打一行说明这不是那台主库的上限。入口是集群内 MySQL 或 tidb 档时给了它也拒绝(给了不生效的参数不静默吞掉)。下面讲 `mysql.yaml` 的 `max_connections` 怎么取,只适用于集群内那台。

所有 zone 的 go/db、data-service、Java gateway 与全局的 friend、trade、player-inbox(2026-10-15 起)、guild、mail(2026-10-16 起)**共用 infra namespace 里那一台 MySQL**(`manifests/infra/mysql.yaml`,单副本)。
以前每个服务各自写一句「要算进 `max_connections`」,没有任何地方把它们加起来:`max_connections` 曾是 500,2 个 zone 的稳态恰好 500、零余量,4 个 zone 的稳态就要 920。
超限的后果不只是变慢:go/db 把 1040(Too many connections)当结果未知回给 scene,存盘由 scene 同内容退避重试、进度这期间只在 scene 内存里,认领重试 30 秒后进场失败(读代码推断,未实测)。
现在这笔账是部署脚本里的可执行函数,文档里不再手算。

- **总账在哪**:`tools/scripts/k8s_deploy.ps1`。
  - `Get-MysqlConnectionPlan`:规划档(见下),`max_connections` 按它的峰值取值。
  - `Get-MysqlConnectionLedgerInputs`:输入全部从权威文件读 —— 各服务 yaml 的池上限、各 manifest 的 `replicas`(`Get-ManifestDeploymentReplicas`)、
    `mysql.yaml` 的 `max_connections`(`Get-MysqlMaxConnectionsFromManifest`)。缺键、或 `max_connections` / `replicas` 不是恰好一处即 throw(fail-closed)。
  - `Get-MysqlConnectionLedger`:纯函数,算出每实例 / 每 zone / 稳态 / 滚动余量 / 峰值 / 余量。
  - 同一批池参数也镜像进 ConfigMap(db 的 `Placement` 池键、data-service 的 `PlayerName.*` 与 `RouteStore.MaxOpenConn` / `MaxIdleConn`、
    gateway 的 `spring.datasource.hikari.maximum-pool-size` / `minimum-idle`),让总账的输入等于集群实际值。清单与核对规则在 `Get-MysqlPoolMirror`:
    池上限必须是正整数,空闲数必须是不超过上限的整数(Go 服务下限 1 —— 0 在 Go 侧等于没配、取默认;gateway 的 `minimum-idle` 允许 0),
    db 的 `Placement.StoreConnMaxIdleSeconds` 必须是正整数。写路径入口的 `Assert-MysqlPoolMirror` 先于任何集群写操作把三个目标都核一遍
    (不看 `-SkipGoSvc` / `-SkipJavaSvc`,`infra-up` 也核),不合格即 throw;生成 ConfigMap 取值时再核一次。
    (2026-10-15 补:gateway 另镜像 `spring.datasource.hikari.connection-timeout`(现值 3000 毫秒,取连接的等待上限,不进总账),
    核对规则是不小于 250 的整数 —— HikariCP 把 0 当成无限等、低于 250 拒启。来由与探针改端口见上面「gateway 探针、管理端口与回退口径」。)
- **公式**(Z = zone 数;E = 本地域的存档库数 K(`-PlayerStoreShards`),至少 1;R = 滚动期间每个 Deployment 多出的实例数。
  2026-11-11 起 go/db 没有本区库,连接全在存档库池里,见 [总体方案 §7.2](../../docs/design/player-data-tidb-scaling-plan.md) A17c):
  ```text
  每库存档池 = max(2, ceil(预算 / E))  # Get-PlayerStorePoolLimit;预算是服务 yaml 写的 K=1 值:go/db 60(Placement.StoreMaxOpenConn)、data_service 8(StoragePools)
  db 每实例 = E·每库存档池(60)          # 本地域每个存档库一个池
  目录每片  = 名字 + 账号目录 + 路由    # K=1 时 20 + 8 + 20;K 大时每项 max(2, ceil(值 / K)),K=64 时 2 + 2 + 2
  ds 每实例 = 3·5 + K·目录每片 + E·每库存档池(8)   # 流水库的三个池 + 目录各片 + 每个地域存档库一个池
  gw 每实例 = 5                        # Java gateway 的 Hikari maximum-pool-size
  每 zone   = 2·db + 2·ds + 2·gw       # 各 2 副本
  全局      = 2·20(friend) + 2·20(trade) + 2·20(player-inbox,2026-10-15 起;池上限取 go/player_inbox/etc/player_inbox.yaml)
            + 2·20(guild,2026-10-16 起;池上限取 go/guild/etc/guild.yaml 的 MySQL.MaxOpenConn,以前 guild 不设上限,同批补上)
            + 2·20(mail,2026-10-16 起;池上限取 go/mail/etc/mail.yaml 的 MySQL.MaxOpenConn)
            + 2·20(rank)+ 2·16(chat)+ 2·16(match,2026-10-31 起进总账;池上限写在 go/match/internal/authority/schema.go)
            + 2·16(payment,2026-11-19 起;池上限取 go/payment/etc/payment.yaml 的 MaxOpenConns)
            + 2·16(mall,2026-11-19 起;Hikari 池上限写在 java/mall_game 的 DatabaseConfiguration.poolConfig,本次部不部署商城都计入)
  steady    = Z·每 zone + 全局
  surge     = R·(db + ds + gw + 20·6 + 16 + 16 + 16(payment) + 16(mall))
  peak      = steady + surge + 运维余量
  ```
- **规划档**:Z=4、E:MySQL 档 4(`PlayerStoreShards`)、TiDB 档 64(`TidbPlayerStoreShards`)、R=2、
  运维余量 20(迁移 Job、备份、探针、merge_zone / route_tool、人工会话,估计值)。写路径打印的本次部署与规划档两份都按本次部署的 K 算。
  **当前(2026-11-19 payment 与官方商城 mall 上 K8s 之后按公式手算,未运行,契约测试复核):MySQL 档(目录 1 片)峰值 2084,`max_connections = 2600` 不变,余量 516;TiDB 档(目录 64 片、存档库 64 个)峰值约 7324,TiDB 预算 8000,余量约 676。**
  〔2026-11-11 A17c 之后、payment 与 mall 之前:峰值 1956 / 余量 644;TiDB 档约 7196 / 余量约 804。两个服务各 2 副本 × 16,稳态加 64、滚动余量加 64,两档峰值各加 128。〕
  〔2026-11-10 A17b:每个 go/db 实例还有本区库池 8 条,峰值 2036 / 余量 564;TiDB 档约 7276 / 余量约 724。〕
  〔2026-10-31:按「每个 go/db 打开其余 3 个 zone 的库」算,K=1 峰值 2386、余量 214;K=64 峰值 5682,预算 6666(N=6)。〕下面括号里的数字是更早的历史值。
  TiDB 预算 = (N−1) × 每台上限 / 不均衡系数,N=7(A17b 从 6 加到 7:每个实例最坏多开 64 个存档库池)、每台 2000、系数 1.5 都是规划值(`Get-MysqlConnectionPlan`),每片、每库 2 条没有压测过。tidb 档(不论目录片数)写路径的上限一律是这个预算:`mmorpg` 也迁到 TiDB 之后,这一档的部署里没有 MySQL;mysql 档照旧对照 `mysql.yaml` 的 `max_connections`。
  〔此前:峰值 1860,`max_connections = 2100`,余量 240(约 11%)〕
  (2026-10-16 mail 上 K8s 之后,staging `infra-up` DryRun 实测打印 `plan zones=4 peak=1860 headroom=240`;最初的规划档是峰值 1620 / 上限 1800 / 余量 180,历次变化见下面几条更正)。
  (2026-10-15 更正:加入 player-inbox 两副本 × 20 后,按公式手算峰值为 1700、余量 100(约 6%),未运行;池上限以 player_inbox.yaml 的实际值为准,
  契约测试「规划档峰值 ≤ max_connections」会按实际值复核。余量收窄后再加全局池就要先重做规划档。)
  (2026-10-16 再更正:guild 上 K8s,两副本 × 20 + 滚动 2 × 20,写路径实算(DryRun)规划档峰值 **1780、余量 20(约 1%)**。
  这已经是「再加任何一个全局池就超限」的位置:下一个连这台 MySQL 的服务、或调大任何一个池之前,先重做规划档或调 `max_connections`
  (〔2026-10-16 更正:改 mysql.yaml 只改 my.cnf,**不会**让 mysqld 自己重启,要按下文「改 `mysql.yaml` 的两个坑」在维护窗口 rollout restart 或 SET GLOBAL〕);TiDB 一期(docs/design/tidb-phase1-and-launch-readiness.md)落地后这本账整体换口径。)
  (2026-10-16 邮件 mail 上 K8s:再加两副本 × 20 + 滚动 2 × 20,规划档峰值 1780 → **1860**,超过 1800,同批重做:`max_connections` 调到 **2100**,
  余量 240(约 11%,回到「约 10%」的口径);内存按 `mysql.yaml` 的核算 +0.3Gi 仍在 5Gi limits 内,limits 不动。staging `infra-up` DryRun 实测规划档 peak=1860、headroom=240。
  **运行中的 mysqld 不会自己变**,上线前按下面「改 `mysql.yaml` 的两个坑」让它拿到 2100。设计 docs/design/mail-system.md §12.3 偏差第 3 条。)
  上限刻意不抬到「不可能触发」:它要保留保护作用。
  - R=2 的含义:滚动发布时每个 Deployment 按多 2 个实例算 —— maxSurge 的 1 个新 Pod,加 1 个仍在优雅退出、连接还没释放的旧 Pod
    (Deployment 控制器算 surge 时不计退出中的 Pod;K8s 行为,未在本机核实)。
  - 余量只覆盖「同一时刻一个 zone 在滚」。`all-up` 不带 `-WaitReady` 时各 zone 的滚动会重叠;带了,上一个 zone 仍在退出的旧 Pod 也可能与下一个 zone 重叠一个 grace 窗口(go/db 45s)。
    发布时用 `-WaitReady` 或逐 zone `zone-up`。
  - 不在规划档里:合服留下、已不在 zones 配置里的源区库(合服后按实际库数重算);login 的 `PasswordAuth` 只读池(开了 `-LoginPasswordAuth` 才有,写路径的总账自动计入:每 zone + login 副本数 × `PasswordAuth.MaxOpenConns`,
    记在 `mmorpg` 上;规划档同一口径)。
  - `zones.10zones.yaml` 那种 10 个 zone 的配置按同一公式(Z=10、E=1)峰值约 3716(2026-11-19 加 payment 与 mall 之前是 3588),单台 MySQL 的 `max_connections = 2600` 装不下,与池怎么调无关:
    要上 10 个 zone 先完成 TiDB Phase 1。〔A17b 之前按「每个 go/db 打开其余 9 个 zone 的库」算是 4404。〕
  - 改规划档 = 重算 `max_connections` 与 MySQL Pod 内存,`mysql.yaml` 的两处注释、告警文件里存档库池数的阈值(`DbStorePoolsBeyondPlan`)一起改。
- **部署时怎么看**:`zone-up` / `all-up` / `infra-up` 的写路径打印一行(`*-down` / `*-status` 不打):
  ```text
  MySQL connection ledger: zones=<Z> steady=<稳态> peak=<峰值> max_connections=<上限> headroom=<余量>; plan zones=4 peak=<规划峰值> headroom=<规划余量>
  ```
  紧接着一行按逻辑库拆开(2026-10-31 起),每一项是一个库(目录片、存档库是每片、每库)的峰值,搬库之前按它算目标集群的预算:
  ```text
  MySQL connection ledger by logical db: logical_shards=<K> limit=tidb_budget|mysql_manifest|mysql_external|mysql_manifest_assumed data_service_per_instance=<n> directory_shard=<n> ledger=<n> player_store=<n> mmorpg=<n> mmorpg_friend=<n> ...
  ```
  分号前是**本次部署**的账(E_z 取 Z−1,其余取规划档),分号后是规划档。`headroom` 为负就是超限。Z 按命令计,同一 zoneId 只算一次(2026-10-15 起):
  - `zone-up`:zones 配置里的 zone ∪ 本次 `-ZoneId`(`-ZoneId` 不在配置里也算进去:这个 zone 确实要部署);
  - `all-up` / `infra-up`:只数 zones 配置里的 zone。这两条命令不为 `-ZoneId` 部署 zone 级工作负载(db / data-service / gateway),
    它在这里用作全局 Go 服务与 battle 的 ZoneId,本身不产生每 zone 的连接,不论缺省值 101 还是显式传入都不并入 ——
    以前并入,配置不含 101 时(例如 `zones.10zones.yaml` 的 1..10)Z 凭空多 1,可能打出虚假的超限告警。
  按仓库当前值手算(未运行):`zones.json` 两个 zone 时是 `zones=2 steady=592 peak=948 max_connections=1800 headroom=852; plan zones=4 peak=1620 headroom=180`。
  (2026-10-15 加入 player-inbox 后同样手算、未运行:`zones=2 steady=632 peak=1028 ... headroom=772; plan zones=4 peak=1700 headroom=100`。)
  (2026-10-16 加入 guild、mail 并调到 2100 后,staging `infra-up` DryRun 实测:`zones=2 steady=712 peak=1188 max_connections=2100 headroom=912; plan zones=4 peak=1860 headroom=240`。
  上面两行是历史值,以部署输出为准。)
  zones 配置文件缺席时 Z 取 1(`zone-up` 即 `-ZoneId` 那一个;`infra-up` 取总账允许的下限 1;`all-up` 在更早的入口预检读 zones 配置时就报错退出),
  行尾多一个 `zones_config=missing`。
- **超限**:任一份峰值大于 `max_connections` 时打一条英文 WARNING,文本以 `[MySQLConnectionLedger]OverLimit:` 开头(这一段刻意不留空格:控制台会按窗口宽度在空格处折行,留了就 grep 不到)。**只警告、不阻断部署**(是否升级为门禁待拍板)。两条出路:
  1. 先完成 TiDB Phase 1(`docs/design/tidb-phase1-and-launch-readiness.md`);
  2. 重做 `Get-MysqlConnectionPlan`,并同步 `mysql.yaml` 的 `max_connections` 与内存 limits。不要只把 `max_connections` 调大:
     内存按每条连接约 1MiB 常驻估算(待实测),limits 不跟上就是把 1040 换成 OOMKill,整台 MySQL 重启。
- **改 `mysql.yaml` 的两个坑**:
  - **只改 my.cnf 不会重启 mysqld。** `max_connections` 在 ConfigMap `mysql-config` 里,Deployment 模板不引用它的内容:只改这一行时运行中的实例仍是旧值,
    而总账与契约测试已经按新值算了,没有任何报错。两条路:维护窗口内 `kubectl -n <infra> rollout restart deploy/mysql`;或 `SET GLOBAL max_connections = <新值>`
    (只改运行值,立即生效,内存 limits 必须先到位;重启后仍读 `mysql.yaml`,所以文件里必须已经是新值)。
    **不要用 `SET PERSIST`**:它把值写进 datadir(在 PVC 上)的 `mysqld-auto.cnf`,启动时优先于 my.cnf(MySQL 8.0 行为,凭记忆,未在本机核实),
    用过之后再改 `mysql.yaml` + 重启都不生效,而总账与契约测试照样按文件里的值通过;已经用过的,先 `RESET PERSIST max_connections` 再改。
    改完用 `SHOW VARIABLES LIKE 'max_connections'` 核对实际值:容器 open files 上限过低时 MySQL 会自己把它压低,
    只在启动日志里留一条警告(MySQL 行为,未在本机核实)。
  - **改 Deployment 模板(例如内存)会触发 `Recreate`,全服唯一的 MySQL 停一次**,所有 zone 的数据层一起停。G2b 把内存 requests / limits 从 512Mi / 1Gi 改成 1Gi / 5Gi,
    所以**第一次 apply 这份 `mysql.yaml` 就属于这种**,只能在维护窗口做。停机期间存盘由 scene 退避重试(进度只在 scene 内存里,MySQL 起来后自动落库),认领重试 30 秒后进场失败;
    有真实存档的环境先停服再动,避免 scene 在 MySQL 恢复之前退出,丢掉最后一次提交之后的进度。
- **观测**:
  - 指标 `mmorpg_sql_pool_*{sql_client,pool}`(`go/shared/sqlpoolstats`):把 `sql.DBStats` 按**池类别**聚合,label 里没有库名。
    共 10 个:`pools`、`max_open_connections`、`open_connections`、`in_use_connections`、`idle_connections`、`wait_count_total`、`wait_duration_seconds_total`、
    `max_idle_closed_total`、`max_idle_time_closed_total`、`max_lifetime_closed_total`。
    - go/db:`sql_client="db"`,端口 **:9160**,`pool` = `store`(每个地域存档库一个池;A17c 起没有本区库,这是唯一的类别)。
      K8s 上 go/db 的 `/metrics` 以前是关的(ConfigMap 不写 `MetricsListenAddr` = 不起端口);现在 db ConfigMap 写 `MetricsListenAddr: ":9160"`,
      与 `manifests/go-svc/db.yaml` 的 `metrics` 端口、`prometheus.io/port` 注解三处必须一致(契约测试钉住)。
      只部署 manifest 而 ConfigMap 没写这一行时抓取会失败,`player-placement-alerts.yaml` 的抓取前提也不成立。
    - data-service:`sql_client="data_service"`,端口 :9260,`pool` = `snapshot` / `transaction_log` / `player_name` / `player_route`。
    - friend / trade / Java gateway 没有导出池指标。
  - 告警 `deploy/k8s/mysql-connection-alerts.yaml`(PrometheusRule,与 `owner-epoch-alerts.yaml` 同法安装):
    ```bash
    kubectl apply -n observability -f deploy/k8s/mysql-connection-alerts.yaml
    ```
    两组 5 条。`sql-pool.client` 组 3 条用上面的池指标,现在就有数据:`SqlPoolSlowAcquire`(取连接排队慢)、`SqlPoolSaturated`(池长期用满,只作趋势)、
    `DbStorePoolsBeyondPlan`(go/db 打开的存档库池数超过 TiDB 档规划的 K;阈值与 `Get-MysqlConnectionPlan` 的 `TidbPlayerStoreShards` 同源,契约测试核对)。
    `mysql.connection-budget` 组 2 条(`MysqlConnectionsRefused` / `MysqlConnectionsNearMax`)需要 mysqld_exporter:仓库里还没有部署它(待拍板),
    在那之前这一组没有数据、不会触发也不会误报,也就是说 **MySQL 服务端的连接数现在仍然看不到**。
- **存档库池的旋钮与回退口径(2026-11-11 A17c)**:go/db 只有一类池 `Placement.StoreMaxOpenConn` / `StoreMaxIdleConn` / `StoreConnMaxIdleSeconds`
  (每个地域存档库一个池,默认 60 秒空闲回收,冷库的池回到 0 条),db ConfigMap 只写这三个键。批 C 的 `ZoneStore*` / `NonZoneStore*` / `ExtraStore*`
  与本区库池 `ServerConfig.Database.MaxOpenConn` / `MaxIdleConn` 都已删除,不留回落。
  **回退 A17c 必须用旧 commit 重跑 `k8s_deploy.ps1 zone-up` 重新生成 ConfigMap,不能只 `kubectl rollout undo statefulset/db`**:
  undo 只换回旧镜像,ConfigMap 里只有新键,旧二进制不认它们、按默认开池(go-zero 对未知配置键静默忽略,凭记忆,未核实),而且旧二进制还要本区库。
- **验证(交 Gemini,未运行)**:`pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`。本项新增 9 例(批 A 7、批 B 2),当前文件 89 → 98:
  规划档与 `zones.json` 的峰值 ≤ `max_connections`;公式自检(复现 2026-10-12 核算的 Z=4 → 920、Z=2 → 500);ConfigMap 镜像值 == 服务 yaml;
  连 MySQL 的 ConfigMap 只有总账认识的那几个;写路径打印那一行;10 个 zone 打超限警告且不阻断;db 指标端口三处一致;告警阈值与规划档同源。
  `.github/workflows/deploy-config-tests.yml` 的触发路径已加上 gateway 的 `application.yaml` 与 `deploy/k8s/*.yaml` / `*.json`,改这些输入也会跑契约测试。
  (2026-10-15 更正注:上面的「89 → 98」只是本项合入当时的计数,此后该文件又陆续加了用例(削峰 G4b、登录排队合入门槛等),用例数不再写死,
  判据以 `Complete-TestRun` 汇总的 fail=0 为准。)

## Redis 连接上限与总账(2026-10-15,P0-E:docs/handoff/global-singletons-p0-findings-20261014.md「## P0-E」)

> 状态(2026-10-17):已完成本地 DryRun 与连接总账契约验证,未做运行集群或容量验证。`MAXCLIENTS=40000`(负责人定)、GOMAXPROCS 按 2、运维余量 50、80% 告警水位都是按公式推算或拍板取的,
> **已定(2026-11-12),压测出基线后可调**(AGENTS §6),不能据此下容量结论。依据:`MAXCLIENTS` 由负责人定;GOMAXPROCS 按 2 取的是 go-redis 缺省池(10 × GOMAXPROCS)在 2 核时的值,
> 各服务的池上限现在显式写成这个数(见下文),不随 CPU limit 漂;运维余量 50 留给探针、运维 redis-cli 与 merge_zone / route_tool 这类一次性工具(下文 `peak` 公式);80% 告警水位给连接风暴(滚动、重连)留两成余量,到 `maxclients` 时新连接直接被拒(`ERR max number of clients reached`)。

核心单实例(infra namespace 的 `redis.<infra>:6379`)在 dev 承载控制域与玩家域;staging / prod 两个域都在各自的 Redis Cluster 上(下面「玩家域 Redis Cluster」
与「控制 Redis Cluster」两节),核心那份总账只打一行 `no clients`(缺口第 34 条第 6b-1 批);第 6b-2 批起 staging / prod 不部署核心。
它只有单实例一种形态(`manifests/infra/redis.yaml`;高可用形态 `redis-ha.yaml` 与 `-RedisReplicas` 第 6b-2 批退役),`MAXCLIENTS` 从这一份读。
以前它没有显式 `maxclients`:上限是 Redis 缺省 10000,而且会被容器 nofile 硬限悄悄压低(需要 maxclients + 32 个 fd,不够就自己下调,只在启动日志里留一条;外部常识,待实测)。
连接数随 zone 数线性增长,而 go-redis 的池没有后台回收,连接数停在历史并发峰值;到线之后新连接被拒,而且**客户端多半看不出原因**(见下)。

- **上限在哪**:`redis.yaml` 的启动薄壳里 `MAXCLIENTS=40000` 只定义一次,两条 `exec redis-server`(有口令、无口令)都带 `--maxclients "$MAXCLIENTS"`;
  启动前打印一行 `redis fd limit: soft=<软限> hard=<硬限> need=<MAXCLIENTS+32> maxclients=<MAXCLIENTS>`,硬限不够时再打一行 `ERROR: nofile hard limit ...`。
  **硬限不够不拒启**:唯一的 Redis 起不来等于全服停,这是有意的 fail-open,靠这行日志、部署后核对与告警兜住;补救是调节点上容器运行时的 `LimitNOFILE`
  (K8s 清单层没有声明 ulimit 的字段)。不设 `timeout`(会踢掉常驻的空闲池连接与 C++ 的常驻连接),就绪探针不改。
  `deploy/docker-compose.yml` 的 redis 同值 `--maxclients 40000`(本机要 `--force-recreate redis` 才生效,见该文件注释)。
  静态契约:`tools/scripts/tests/redis_maxclients_contract.tests.ps1`(恰好定义一次、两条 exec 都带、打印 fd 限值、compose 同值、不 exit)。
- **总账在哪**:`tools/scripts/k8s_deploy.ps1` 的「Redis 连接总账与重启闸」一节,形状与纪律同上面的 MySQL 连接总账。
  `Get-RedisConnectionPlan`(规划档;zone 数与滚动余量取自 `Get-MysqlConnectionPlan`)、`Get-RedisMaxClientsFromManifest`(读 `MAXCLIENTS`,不是恰好一处即 throw)、
  `Get-RedisPoolMirror`(控制域池上限)与 `Get-RedisPlayerPoolMirror`(玩家域、登录域池上限)都读服务 yaml,不是正整数即 throw;
  `Get-RedisControlClientRows`(控制域客户端行,每行带代码出处)、`Get-RedisConnectionLedgerInputs`(核心那份 = 在核心上的域的行,副本数读各 manifest)、
  `Get-RedisConnectionLedger`(纯函数)、`Write-RedisConnectionLedger`(写路径打印)。
- **池上限全部显式**(2026-11-12 起句柄全部是 `shared/clusterredis` / `shared/playerredis`,第 2b、4、5 批):控制域的键是各服务 yaml 的 `ControlRedis.PoolSizePerNode`
  (login 没有这一段,本机回落 `Node.RedisClient`,池上限取 `Node.RedisClient.PoolSize`,K8s 上原样写进它的 `ControlRedis` 段);玩家域是 `PlayerRedis.PoolSizePerNode`,
  login 另有 `LoginRedis.PoolSizePerNode`。集群上按每节点计。ConfigMap 生成器镜像同一个键、总账读同一个键;写路径入口先于任何集群写操作把这些键读一遍,
  不是正整数就拒绝(`Redis 连接池镜像:...`)。go-zero 的 Redis 句柄已全部退役(match 私有集群的句柄 2026-11-26 也换成 `shared/clusterredis`,
  池上限是 `MatchRedis.PoolSizePerNode`),各份账里都没有缺省大小的池,GOMAXPROCS 不再影响它们。
  **改值 = 重算总账**:看部署时打印的 `Redis connection ledger` 一行;池等满时调用方排队(`PoolTimeoutMs`)。
- **公式**(P = 控制域池上限,PP = 玩家域池上限;池没有后台回收,一律按池上限记账):
  ```text
  控制域(每副本)
  login           P + 1          # 排队放行流水线专用 1 条(mustNewQueueAdmitRedis,只在 Queue.Enabled 时建,按打开计)
  data-service    2P + 1         # 名字读缓存、GM 回收的落地唤醒各一个客户端 + 唤醒订阅(集群上每副本 64 条)
  player-locator  P
  scene-manager   P
  gateway(Java)  2              # Lettuce 共享连接 + 限流专用连接
  friend          P
  trade           P + 1          # 唤醒订阅(集群上 64 条)
  guild           P + 1 + 4      # 唤醒订阅(集群上 64 条) + 申请配额专用池(代码写死 4)
  player-inbox    P
  玩家域(每副本,详见「玩家域 Redis Cluster」的连接总账)
  login PP + LoginRedis 池(开了 -LoginPasswordAuth 再 + 4);scene-manager PP + 130(铸造通道);guild PP + 4(摘要池);其余 PP
  C++             每个 scene 进程每个域 1 条;gate、battle 不连 Redis
  每 zone = Σ(zone 级客户端每副本 × 副本数)
  全局    = Σ(全局客户端每副本 × 副本数)            # friend、trade、guild、player-inbox(与玩家域的 match、mail)各 2 副本
  steady  = Z·每 zone + scene 进程数 × 在核心上的域数 + 全局
  surge   = R·(各客户端每副本之和 + 在核心上的域数)   # R = 2,同 MySQL 总账;C++ 只按 scene 一个工作负载计
  peak    = steady + surge + 运维余量 50            # 探针、运维 redis-cli、merge_zone / route_tool 等一次性工具(估计值)
  ```
  核心那份只记在核心上的域:控制端点是核心(没开控制集群)时的控制域行,没开玩家域集群时的玩家域行,同一个服务两行。
  具体条数以代码表与部署时打印的总账一行为准,这里不再手算。
  - 不计入(接上时在常数表加一行):client-rpc-router、go/db、rank(不连 Redis);
    chat(不连 Redis:聊天权威在 SQL,会话身份只认 gate 签名的原件;go/chat 不建任何 Redis 句柄,ConfigMap 也不写 `Redis` / `ChatRedis` 段);
    match 的 MatchRedis(在 redis-match-cluster 上,记在下面那套集群自己的总账)。
  - login 的 PasswordAuth 失败配额池只在开了 `-LoginPasswordAuth` 时计入:每个 login 副本 4 条(`go/login/internal/svc/auth_init.go` 的
    `passwordQuotaRedisPoolSize`),连登录域,所以跟着玩家域走:没建玩家域集群时记在核心那份,建了记在玩家域那一份(每节点)。
  - **match 私有集群 redis-match-cluster(2026-11-11 起单独一份总账)**:
    - 只有 match 连它。句柄是 `shared/clusterredis`(2026-11-26 取代 go-zero 的集群客户端):每个节点一个显式上限的池,
      所以每主节点 = match 副本数 × `MatchRedis.PoolSizePerNode`(服务 yaml 的值,现为 20,与换句柄前按 10G、G = 2 记的数相同),不随 CPU limit 漂移。
    - `MAXCLIENTS=40000` 写在集群清单 Pod 模板的启动薄壳里,与核心同值,启动时打印同格式的 `redis fd limit:` 一行。
    - 写路径打一行 `Redis match connection ledger: per_master match_replicas=<n> steady=… peak=… maxclients=… warn_at=… headroom=…`,超过 80% 水位打 `[RedisMatchConnectionLedger]OverWarnRatio:`,只告警。
    - `-WaitReady` 等建群 Job `redis-match-cluster-init` 完成,再逐节点核对生效的 maxclients(同核心与玩家域集群)。
    - 改 `MAXCLIENTS` 会改 Pod 模板,六个节点会滚动重启。
  - 契约测试钉住:控制域每一行的池上限等于服务 yaml 的值(`ControlRedis.PoolSizePerNode`,login 是 `Node.RedisClient.PoolSize`)、ConfigMap 镜像同一个值、
    yaml 写 0 / 负数 / 非整数时部署侧 throw;有缺省池的行(现在一行都没有)「manifest 的 CPU limit ≤ G 核」—— 以后谁再引入缺省大小的池,调大 CPU limit 会悄悄放大它,
    那时测试变红,逼着重算这一列;guild 申请配额池、login 放行流水线池、guild 摘要池、scene-manager 铸造通道等于源码常量,而且装配处必须引用它;
    match ConfigMap 恒写 `MatchRedis`(redis-match-cluster 每个 Pod 作种子、`Cluster: true`、池上限镜像服务 yaml)。不写时 go/match 的私有键会落到这台、
    多一个池,核心总账的 match 行就不能不记它;
    match 集群清单的 `MAXCLIENTS` 恰好一处、与核心同值(`redis_maxclients_contract` T8)。
- **取值**:`MAXCLIENTS=40000` 时 80% 水位 32000,需要 40032 个 fd;规划档(Z=4,来自 MySQL 规划档)的峰值与余量看部署时打印的那一行。
  契约测试钉住「规划档峰值 ≤ 80% × MAXCLIENTS」。Z≈220 或目标形态(每 zone gate 5~22、scene 9~44,login 4 核)落地时要重算。
  单实例按连接数撑到 100 个 zone 只是算术:命令量约 3 个满载 zone 就到顶,这个上限真正的用处在按用途 / 按玩家拆分之后(每个拆出的实例各自显式 `--maxclients`、各自记账)。
  每条连接的内存是外部常识(空闲几 KB,最坏约 20KB),4 万条最坏约 0.8GB;`redis.yaml` 只有 512Mi 的 requests、没有 limits。
- **部署时怎么看**:`zone-up` / `all-up` / `infra-up` 的写路径在 MySQL 那一行之后打印(`*-down` / `*-status` 不打):
  ```text
  Redis connection ledger: zones=<Z> steady=<稳态> peak=<峰值> maxclients=<上限> warn_at=<80% 水位> headroom=<余量>; plan zones=4 peak=<规划峰值> headroom=<规划余量>
  ```
  zone 集合与 MySQL 那一行同一口径(契约测试比对两行的 `zones=` 相等);各 zone 的 scene 台数按命令行或 zones 配置算(拆分池取两池之和,Agones 自动伸缩取 `-AgonesMaxReplicas`;gate、battle 不连 Redis,不计)。
  两个域都在集群上时这一行是 `Redis connection ledger: zones=<Z> no clients: the control and player domains are on their Redis Clusters ...`,不算数。
  任一份峰值超过 80% 水位时打一条英文 WARNING,以 `[RedisConnectionLedger]OverWarnRatio:` 开头,**只告警、不阻断**(与 MySQL 那份同一纪律,是否升级成门禁两份一起拍板)。
- **部署后核对**:非 DryRun 且带 `-WaitReady` 的 `infra-up` / `all-up`,在 redis-0 就绪后 exec 进 Pod 读 `CONFIG GET maxclients`,与清单的 `MAXCLIENTS` 比较
  (口令取 Pod 自己的 `REDIS_PASSWORD`,经 `REDISCLI_AUTH` 交给 redis-cli,不经本机命令行、不进日志)。相等打 `Redis maxclients check OK`;
  不等打 `[RedisMaxClients]Mismatch:`(多半是 nofile 硬限把它压低了,看 `redis fd limit:` 与 `ERROR` 两行),读不到打 `[RedisMaxClients]CheckFailed:`。都只告警。
- **重启闸 `-ConfirmRedisCoreRestart`**:`redis.yaml` 的 Pod 模板(命令、env、探针、镜像、resources 任何一处)一变,apply 就重启唯一的 redis-0 ——
  **全服登录中断并重放 AOF**。所以 `Apply-Infra` 在它的任何写操作之前先比较(2026-11-05 起按服务端预演判定,取代「比较注解」):
  - 线上有 `sts/redis` 时,把这次要 apply 的那份 StatefulSet 交给 API server 做服务端预演(`kubectl apply --dry-run=server -o json`,
    与真 apply 同一种客户端 apply,不落库),拿预演结果的 `spec.template` 与线上的比较(键排序后的规范 JSON,`Compare-RedisPodTemplateJson`)。
    这就是 `kubectl diff` 的比较,限定在 Pod 模板上:StatefulSet 只在 Pod 模板变化时滚动 Pod。
  - 线上既没有 `sts/redis` 也没有旧的 `deployment/redis` → 放行(全新集群,未上线前的首次部署就是这种);预演后的模板与线上相同 → 放行,
    打 `Redis restart gate: server-side dry-run shows the redis pod template unchanged`;不同 → 没给 `-ConfirmRedisCoreRestart` 就拒绝,
    报错写明两边的模板摘要、变化落在哪些键上(如 `spec.containers`)与「apply 会重启 redis-0,全服登录中断并重放 AOF」,本次不做任何写操作;
    给了开关就放行并打 `[RedisCoreRestart]Confirmed:` 告警。预演本身失败(不可变字段变了、准入拒绝、API 抖动)一律拒绝(fail-closed)。
  - 渲染后的 `spec.template` 段的文本摘要(去掉 YAML 注释与空行后 SHA-256 前 16 位)仍写在 StatefulSet **自己的** metadata 注解
    `mmorpg.io/redis-pod-template-digest` 上(不在 Pod 模板里,改它不滚动),只作标记:看得出线上是哪一版清单 apply 的,DryRun 那一行也打它。
    线上没有这条注解(P0-E 之前部署的)不再一律要求确认,模板真没变就放行。
  - 线上没有 `sts/redis`、但还有 2026-09-19 之前的 `deployment/redis`(emptyDir)→ 同样要 `-ConfirmRedisCoreRestart`:`Apply-Infra` 会先删它再建
    StatefulSet,Redis 停机、数据不迁移(以前这种集群被当成全新集群放行)。查询 `sts` / `deployment` 时 kubectl 失败一律拒绝(fail-closed)。
  - DryRun 不查集群,只打 `Redis restart gate: skipped in DryRun ...` 一行。只改注释不触发。
  - **带外改动**:以前比较的是注解(上次经本脚本 apply 的模板),`kubectl edit` / `set image` / `patch` 带外改过 `redis.yaml` 里声明了的字段时会被
    误判「unchanged」放行,而 apply 的三方合并把它们改回清单值、照样重启 redis-0。改成服务端预演之后,预演结果里这些字段已经被改回,与线上不同,
    闸照实要求确认。`rollout restart` 加的 `restartedAt` 注解不在清单里,三方合并保留它,两边都有,不算变化。对 sts/redis 带外改过之后,
    仍应先把同样的改动落进 `redis.yaml` 再跑 infra-up,否则每次都会被要求确认(而且确认后会被改回)。
    以前的另一个盲区(2026-10-19 已补,未运行,待 Gemini 验证):`kubectl delete sts redis --cascade=orphan` 之后(改 volumeClaimTemplates 之类不可变字段的
    常规做法)redis-<n> Pod 与 PVC 仍在服务,以前闸查不到 sts、也查不到旧 Deployment,按「全新集群」放行。
    现在两样都没有时再查带 `app=redis` 的 `redis-<n>` Pod(`Get-LiveRedisOrphanPodOrdinals`):有就判 `orphan-pods`,要求 `-ConfirmRedisCoreRestart`
    (拒绝文本点名这些 Pod),不再当成全新集群。
  - redis.yaml 在 `Apply-Infra` 里只读一次:过闸算摘要、实际 apply、`-WaitReady` 部署后核对的期望 MAXCLIENTS 都取自同一次读取的内容
    (两次读之间文件被改时,不会出现「闸按旧内容放行、apply 新模板」,也不会拿新值去核对刚 apply 的旧值)。
  - 带 `-WaitReady` 确认重启时,`Wait-ForStatefulSetReady` 的时限是 `-WaitTimeoutSeconds`(缺省 180s),而 `startupProbe` 给 AOF 重放留了 300s、
    大库重放可能更久:等待超时会 throw,**其后的步骤全部没做** —— maxclients 核对、等 `kafka-topic-init` Complete、battle 池(含新的
    `battle-node-config`)、全局 Go 服务,all-up 还有全部 zone。必须重跑同一条命令(安全:线上已是新模板,预演判 unchanged);
    或一开始就给大一点的 `-WaitTimeoutSeconds`。
  - `dev_tools.ps1`(`k8s-infra-up` / `k8s-all-up` / `k8s-release-all`)与 `k8s_image.ps1`(`release-all`)只在被指定时透传同名开关。
  - 它取代了 G4a 设计稿(`docs/design/shared-redis-split-by-purpose.md` §4.2)里「给了 `-RedisCoreMaxMemory` 就必须给 Confirm」的同名开关规划,语义更宽。
  - **运维后果:本项合入后第一次 `infra-up`(以及不带 `-SkipInfra` 的 `all-up`、`k8s-release-all`)必须带 `-ConfirmRedisCoreRestart`** ——
    线上的 `sts/redis` 还没有摘要注解,而且这次 `maxclients` 改动本身就改了 Pod 模板。在维护窗口之前,这类命令被拒是预期行为;
    zone 级发布用 `zone-up` 或 `all-up -SkipInfra`,不受影响。之后模板不变的 `infra-up` 不再需要它。
- **上线顺序**(已有环境;AI 不碰集群,由负责人或运维执行):
  1. **到线之前**先在线调大(立即生效、不重启;不持久,redis-0 任何一次重启都回到清单值):
     ```bash
     kubectl -n <infra> exec redis-0 -c redis -- sh -c 'if [ -n "$REDIS_PASSWORD" ]; then REDISCLI_AUTH=$REDIS_PASSWORD; export REDISCLI_AUTH; fi; exec redis-cli config set maxclients 40000'
     ```
     运行期可调属外部常识,执行后用下面第 3 步的 `CONFIG GET` 核对。
  2. 维护窗口内让清单生效(= 重启一次 redis-0):先停服(在线会话、锁、位置与 owner_epoch 都在这台 Redis 上,玩家存档不在),再
     `pwsh -File tools/scripts/dev_tools.ps1 -Command k8s-infra-up -WaitReady -ConfirmRedisCoreRestart <其余照常的参数>`。
     计划内重启走 SIGTERM,退出前会刷 AOF(30 秒 grace);丢写只在非正常退出。`infra-up` 在 dev 的 mysql 档(入口是集群内 MySQL)会连带 apply `mysql.yaml`(其 Recreate 约束见上一节),建议两次重启并进同一个窗口。
  3. 核对:输出里有 `Redis maxclients check OK`;`kubectl -n <infra> logs redis-0 -c redis` 里有 `redis fd limit:` 一行、没有 `ERROR`、没有 Redis 自己下调 maxclients 的日志。
  4. 回滚:在线 `CONFIG SET maxclients <旧值>`;清单回退需要再重启一次(同样要 `-ConfirmRedisCoreRestart`)。以后要调大:先在线改,再改清单,等下一次窗口。
- **排查**(都在 redis-0 里执行;口令同上经 `REDISCLI_AUTH`):`redis-cli config get maxclients`;`redis-cli info clients`(`connected_clients`);
  `redis-cli info stats`(**`rejected_connections`**,因上限被拒的累计数)。`CLIENT LIST` 不好用:全仓没有客户端设连接名,login / db 连 lib-name 也是空的。
  - **客户端日志里不一定出现 `max number of clients`,以服务端 `rejected_connections` 为准**:go-redis v9 握手时把 HELLO 收到的任何 Redis 错误当成「不支持 HELLO」吞掉,
    Go 侧多半只看到 EOF / 连接重置,release 档还可能是 `failed to authenticate`(容易与「C++ 不发 AUTH」那一项混淆)。
    C++ 的 `Redis disconnected` / `Redis connect attempt failed` 两行 2026-10-16 起带 `reason=<hiredis errstr>`:hiredis 在建连后、发出第一条命令前
    收到的错误回复(到线时的 `ERR max number of clients reached`)会原样进 errstr;更常见的是错误回复被当成 AUTH 的应答
    (`Redis AUTH rejected by ...` 一行带服务端原文)或排队命令的应答,之后断线一行是 `reason=Server closed the connection`。
  - **到线之后 redis-cli 自己也进不去**(Redis 不给管理连接留名额,外部常识,待实测),所以**在线调大必须在到线之前做**;已经到线时只能先停掉一部分客户端腾出名额,
    或重启 redis-0(回到清单值)。
- **上了 Redis Cluster 之后**:玩家域与控制域各记一份每主节点的账(见下面两节);每个节点都显式 `--maxclients`(`redis-cluster.yaml` 只定义一次)。
  加主节点不减少每主连接,它只取决于客户端进程数。
- **第 3 批**:go-redis 直连客户端显式 `PoolSize`(见上「显式池上限」)与 C++ 断连日志带原因已于 2026-10-16 落码(未编译、未测试)。
  **未做**:告警(connected_clients ÷ maxclients、rejected_connections 增量、生效值 < 清单值;依赖 redis_exporter,待拍板,届时照 `mysql-connection-alerts.yaml` 写);
  *(2026-10-23 更正,上一条原文保留:前两项已做。redis.yaml、redis-match-cluster.yaml(2026-11-19 起还有两套 Redis Cluster 的 redis-cluster.yaml) 的每个 Redis Pod 带 `redis-exporter` sidecar(镜像钉 `oliver006/redis_exporter:v1.62.0`,指标端口 9121,口令只走 `REDIS_PASSWORD` 环境变量),告警在 `deploy/k8s/redis-alerts.yaml`,手工 `kubectl apply -n observability`,另需一个指向 9121 的 PodMonitor。加 sidecar 改了核心 Pod 模板,下一次 infra-up 要 `-ConfirmRedisCoreRestart`。「生效值 < 清单值」仍靠 `-WaitReady` 的部署后核对。静态契约 `tools/scripts/tests/redis_exporter_contract.tests.ps1`。)*
  go-zero 客户端的池上限:2026-11-12 起 go-zero 的 Redis 句柄全部换成 `shared/clusterredis`(缺口第 34 条第 2b、5 批),池上限都显式了。
- **验证(交 Gemini,未运行)**:`pwsh -NoProfile -File tools/scripts/tests/redis_maxclients_contract.tests.ps1`(第 1 批静态契约);
  `pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`(第 2 批:规划档 ≤ 80%、输入钉子、公式自检、写路径打印、重启闸四种判定与拒绝文本、
  旧 Deployment 的拒绝、读线上那一步的 fail-closed、摘要语义、infra-up DryRun 的注解、两个包装入口透传;第 3 批:显式池上限等于服务 yaml、
  ConfigMap 镜像 PoolSize、PoolSize 非法时 fail-closed)。Go 侧与 C++ 侧的编译与单测命令见 `docs/PROGRESS.md` 2026-10-16「P0-E 第 3 批」条目。

## 共享 Redis 的高可用形态(2026-11-19 退役)

核心单实例的高可用形态 `redis-ha.yaml`(1 主 2 从 + 哨兵 + haproxy 入口代理)与 `-RedisReplicas` 随缺口第 34 条第 6b-2 批退役
([设计稿](../../docs/design/redis-cluster-all-domains-20261110.md) §10.8):它只给 staging / prod 用,而这两个档位已经不部署核心——控制域与玩家域都在
各自的 Redis Cluster 上(下面「玩家域 Redis Cluster」「控制 Redis Cluster」两节),高可用与扩写入由集群承担。核心单实例 `redis.yaml` 只在 dev 没开控制集群时部署。
三个入口脚本给 `-RedisReplicas` 即在参数绑定处失败。以前在 staging 上切过高可用的环境:确认没有客户端指向 `redis.<infra>` 之后,
人工删掉 `statefulset/redis`、`deployment/redis-proxy` 及其 PVC、PDB、ConfigMap(部署脚本不再碰它们)。

## Redis 运维命令:`redis-split-status` 与 `redis-wipe`(按用途拆实例 2026-11-19 退役;未运行,待 Gemini 验证)

按用途、按 zone 组拆出的单主实例(G4a 第 1a 批的排队实例 `redis-queue-g<N>`、[控制面按 zone 化](../../docs/design/control-plane-zone-scoping-20261105.md)
的控制域实例 `redis-ctl-g<N>`)、它们的模板 `redis-purpose.yaml` / `redis-purpose-ha.yaml`、zones 配置的 `redisQueueGroup`,以及
`-RedisSplit` / `-ConfirmRedisSplitSwitch` / `-RedisQueueMaxMemory` / `-RedisCtlMaxMemory` / `-ConfirmRedisCtlSwitch` 五个参数,随缺口第 34 条第 6b-1 批退役
([设计稿](../../docs/design/redis-cluster-all-domains-20261110.md) §10.7)。现在控制域全部在控制端点:staging / prod 是下面的控制 Redis Cluster
`redis-control`,dev 是核心单实例 `redis`。排队、准入与放行锁(`{q:<zone>}`)、gate 排空标记(`gate:{gm:<zone>}:…`)、gateway 的限流桶都在控制域。
三个入口脚本(`k8s_deploy.ps1`、`k8s_image.ps1`、`dev_tools.ps1`)给这五个参数即在参数绑定处失败。线上还留着的旧 `redis-queue-g<N>` / `redis-ctl-g<N>`
StatefulSet 不会被部署脚本删除或清库,确认没有客户端指向它们之后人工删(连同 PVC)。

- `-Command redis-split-status`(`dev_tools.ps1 -Command k8s-redis-split-status`):只读,命令名沿用。逐集群读 `statefulset/redis-player`、`statefulset/redis-control`
  与 `<名>-0` 的 `CLUSTER INFO`,每套一行 `cluster=<名> namespace=<ns> ready=<就绪>/<副本> state=… slots_ok=… known_nodes=…`。没部署打 `<absent>`,不算失败;
  没全部就绪、读不出 `CLUSTER INFO`、`cluster_state` 不是 ok、`cluster_slots_ok` ≠ 16384、`cluster_known_nodes` ≠ 副本数,退出码 1。
  gate 排空标记写在控制域上,执行 `k8s_gate_drain.ps1` 或滚动 gate 之前可以先用它确认控制集群可用。
- `-Command redis-wipe -ConfirmWipeAllRedis`(`dev_tools.ps1 -Command k8s-redis-wipe -ConfirmWipeAllRedis -InfraNamespace mmorpg-stress-…`):
  AGENTS.md §6.2 压测前清库的 K8s 做法。要求 infra namespace 匹配脚本里写死的 `^mmorpg-stress-`,且显式给 `-ConfirmWipeAllRedis`,缺一即拒绝(DryRun 同样先判)。
  实例按 infra namespace 里**实际存在**的 StatefulSet 列(不按本次参数):核心 `redis`(单实例或高可用,清其中的主)、`redis-match-cluster`、`redis-player`、
  `redis-control`(后三个逐主节点;Cluster 里 FLUSHALL 只清本节点)。每个 Pod `kubectl exec -c redis` 进去先问 `ROLE`,主节点 `FLUSHALL SYNC`,再读 `DBSIZE`;
  口令用 Pod 自己的 `REDIS_PASSWORD` 经 `REDISCLI_AUTH` 交给 redis-cli,不上本机命令行。每个实例至少一个主、每个主 FLUSHALL 回 OK 且 DBSIZE=0
  才算通过,否则退出码 1;从节点的 DBSIZE 只打印。名单外的 StatefulSet(含没清理的旧 queue / ctl 实例)不碰。只清 Redis:MySQL / etcd / Kafka 仍按 AGENTS.md §6.2 另行处理。
- Java 版(`D:\luyuan\xuanming-server-mmo`)没有 K8s 生产形态,不涉及。

### 验证(交 Gemini,未运行)

```powershell
pwsh -NoProfile -File tools/scripts/tests/k8s_redis_split_contract.tests.ps1
pwsh -NoProfile -File tools/scripts/tests/redis_exporter_contract.tests.ps1
pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1
pwsh -NoProfile -File tools/scripts/tests/k8s_client_entry_contract.tests.ps1
```

## 玩家域 Redis Cluster(2026-10-31;未运行,待 Gemini 验证)

设计 [redis-player-store-cluster.md](../../docs/design/redis-player-store-cluster.md) §5.1、§5.6、§6、§7;运维手册(部署、扩缩容、节点故障、中断恢复、核对清单)[redis-player-cluster-runbook.md](../../docs/ops/redis-player-cluster-runbook.md)。

玩家态协调键和登录域放进一个独立的 Redis Cluster,控制域在控制端点(下面「控制 Redis Cluster」;dev 是核心单实例 `redis`)。登录域只有 login 连(chat、friend、guild、match、mail、trade 只认 gate 签名的会话身份原件,不读登录态),缺省和玩家域共用这个集群,Go 配置上能拆开,部署脚本目前只渲染共用形态,要拆时加参数。

### 参数

| 参数 | 类型 | 说明 |
|---|---|---|
| `-PlayerRedisMasters` | int | 主节点数。dev 缺省 0,不建集群。staging、prod 必须显式给,至少 3,否则在任何写操作之前拒绝。1、2 任何档位都拒绝 |
| `-PlayerRedisReplicasPerMaster` | int | 每主副本数,缺省 1(`min-replicas-to-write 0`),可选 2(取 1,节点数 ×1.5) |
| `-PlayerRedisMaxMemory` | string | 每节点 `maxmemory`(`8gb`)。容器内存按 2 倍。只在本次 apply 集群时生效,release 档必须给 |
| `-PlayerRedisStorage` | string | 每节点 PVC(`64Gi`)。创建后不能改,release 档必须给 |
| `MMORPG_PLAYER_REDIS_PASSWORD` | 环境变量 | 集群口令,release 档必须有。进 Secret `redis-player-auth`,不进 ConfigMap。dev 可以不给 |

都不粘滞,`infra-up`、`zone-up`、`all-up` 每次都给同一个 `-PlayerRedisMasters`。`dev_tools.ps1` 与 `k8s_image.ps1` 同名透传。

### 开了之后产物的变化

- **`manifests/infra/redis-cluster.yaml`**(两套集群共用的模板,按集群名 `redis-player` 渲染;`infra-up`、带 infra 的 `all-up` 才 apply):`statefulset/redis-player`(`OnDelete`)、每个节点一个 ClusterIP Service `redis-player-<序号>`(节点用 `cluster-announce-ip` 宣告它的 IP,C++ 路由层只认 IP 字面量)、PDB、建群 Job `redis-player-cluster-init`。Job 只在全部节点空白时 `--cluster create`,否则只核对,重跑幂等。
- **node ConfigMap** 多 `player_redis: {mode: cluster, seeds: [...]}`。scene 的 Pod 模板多环境变量 `PLAYER_REDIS_PASSWORD` 和注解 `mmorpg.io/player-redis-config-hash`(种子或口令变了就滚动)。gate、battle 不连 Redis。
- **Go 服务**:login、player-locator、scene-manager、match、friend、guild、trade、player-inbox、mail 的 `PlayerRedis`,以及 login 自己的 `LoginRedis`,都写 `Addrs`(种子)、`Cluster: true`、`PasswordEnv: PLAYER_REDIS_PASSWORD`、`PoolSizePerNode`。这些服务的容器经 `Add-PlayerRedisSecretEnv` 拿口令;chat 不连 Redis,不拿。
- **scene-manager** 的 `OwnerEpochMint.WaitAOFNumReplicas` 取 1(键在集群上,每主至少 1 副本)。
- **`redis-wipe`** 的遍历多 `redis-player`,逐主节点;**`redis-split-status`** 末尾打这套集群的就绪数与 `CLUSTER INFO`。

种子固定序号 0、1、2,不随主节点数变,扩容不用重发 zone。

不开时(dev 缺省):node ConfigMap 不写 `player_redis`(scene 沿用 `control_redis`);`PlayerRedis` 与 login 的 `LoginRedis` 只写池上限,地址落到各服务的控制域实例(login 落到它的 `Node.RedisClient`),也就是核心单实例。开控制集群必须同时开玩家域集群,所以玩家域不会落到控制集群上。

### 变更闸

`Assert-RedisClusterPreflight`(两套集群各过一次,玩家域在前)排在密钥解析和连接总账之前,非 DryRun 时读线上 `statefulset/redis-player`:

| 线上 → 目标 | 结果 |
|---|---|
| 没有 → 要,本次 apply 集群 | 建 |
| 没有 → 要,本次只有 zone-up | 拒绝,先跑 `infra-up` |
| 有 → 不要(`-PlayerRedisMasters 0`) | 拒绝:服务指回控制域,全员不在线且不报错 |
| 节点数变大 | 只起空节点,警告。入群与迁 slot 按手册 |
| 节点数变小 | 拒绝,按手册「缩容」 |
| PVC 大小变化 | 拒绝,按手册「扩盘」 |

### 连接总账

`Write-RedisConnectionLedger` 在开了集群时多打一行,算的是**每个主节点**的连接数:

```
每主节点连接 = Σ(每服务池上限 × 副本数) + scene 进程数
```

```
Redis player connection ledger: per_master zones=<Z> scene_processes=<N> steady=<稳态> peak=<峰值> maxclients=40000 warn_at=32000 headroom=<余量>; plan zones=... peak=... headroom=...; masters=<M> nodes=<节点数> (...)
```

- 池上限读服务 yaml 的 `PlayerRedis.PoolSizePerNode` 和 login 的 `LoginRedis.PoolSizePerNode`(`Get-RedisPlayerPoolMirror`,不是正整数即 throw)。代码里写死的另算:scene-manager 铸造通道 130(`ownerEpochMintPoolSize`,2026-11-12 按 Little 定律由 32 调大,算式见 docs/design/zone-redis-regression-guard-20261022.md §4.3.3)、guild 摘要池 4。
- `maxclients` 读 `redis-cluster.yaml` 的 `MAXCLIENTS`,只定义一次(两套集群同一个值)。超过 80% 水位告警 `[RedisPlayerConnectionLedger]OverWarnRatio:`,不阻断。
- **加主节点不减少每主连接**:它只取决于客户端进程数。开了集群,核心那一份总账就不再记这些池,只有玩家域句柄的 mail、match 也不再计入核心;chat 不连 Redis,哪份账都没有它。不开集群时这些池记在核心那一份上(核心那份 = 控制域行 + 玩家域行,同一个服务两行)。

### 告警

```bash
kubectl apply -n observability -f deploy/k8s/redis-player-alerts.yaml
kubectl apply -n observability -f deploy/k8s/redis-control-alerts.yaml   # 控制集群,见下一节
```

组 `redis.player-domain`,10 条:`RedisPlayerNodeDown`、`RedisPlayerClusterStateNotOk`、`RedisPlayerSlotsNotCovered`、`RedisPlayerNodesDisagree`、`RedisPlayerReplicaLinkDown`、`RedisPlayerMemoryNearMax`、`RedisPlayerOomRejected`、`RedisPlayerConnectionsRejected`、`RedisPlayerConnectionsNearMax`、`RedisPlayerAofWriteFailed`。指标来自每个 Pod 的 `redis-exporter` sidecar(9121),需要 PodMonitor 或按注解抓取。指标名未在本机核实,部署后对着 `/metrics` 核对。

### 控制 Redis Cluster(2026-11-12,缺口第 34 条第 6a 批;未运行,待 Gemini 验证)

设计 [redis-cluster-all-domains-20261110.md](../../docs/design/redis-cluster-all-domains-20261110.md) §7、§10;手册同上(两套集群共用)。除玩家域、登录域与 match 私有键之外的全部 Redis 用途搬到第二套集群 `redis-control`。它与玩家域是**同一份模板、同一套部署函数**(`k8s_deploy.ps1` 的 `Get-RedisCluster -Kind player|control` 一处写两套的差别),上面「参数」「产物」「变更闸」「连接总账」各节的规则一一适用,只换名字:

| 项 | 控制集群 |
|---|---|
| 参数 | `-ControlRedisMasters`(dev 缺省 0 不建;staging、prod 必须显式给、至少 3)、`-ControlRedisReplicasPerMaster`、`-ControlRedisMaxMemory`、`-ControlRedisStorage`;`dev_tools.ps1`、`k8s_image.ps1` 同名透传 |
| 口令 | 环境变量 `MMORPG_CONTROL_REDIS_PASSWORD`(release 档开了集群必须有)→ Secret `redis-control-auth`,只经 `secretKeyRef` 注入 |
| 对象 | `statefulset/redis-control`、Service `redis-control-<序号>` / `redis-control-headless`、`redis-control-cluster-config`、`redis-control-pdb`、建群 Job `redis-control-cluster-init`,全部在 infra namespace,与玩家域的对象不重名 |
| 部署时打印 | `Redis control cluster: masters=... (manifests/infra/redis-cluster.yaml, name=redis-control)`;总账 `Redis control connection ledger: per_master ...`(客户端行见下文) |
| 清库、状态 | `redis-wipe` 的遍历多 `redis-control`;`redis-split-status` 末尾一行(没部署打 `<absent>`,不算失败) |
| 告警 | `deploy/k8s/redis-control-alerts.yaml`(组 `redis.control-cluster`,与玩家域那份一条对一条) |

**谁连它**(第 6b-1 批,2026-11-19;设计稿 §10.7):控制域只有一个端点 `Get-ControlRedisEndpoint`,开了控制集群就是这三个种子,没开(只有 dev)是核心单实例。
- Go 服务(login、data-service、player-locator、scene-manager、friend、trade、guild、player-inbox)的 `ControlRedis` 段写种子与 `Cluster: true`,口令写空串,
  容器从 Secret `redis-control-auth` 拿 `SHARED_REDIS_PASSWORD`;gateway 的 `spring.data.redis` 写 `cluster.nodes`;scene 的 `control_redis` 写 `mode: cluster`
  与种子,拿 `CONTROL_REDIS_PASSWORD`。zone namespace 里同步一份 `redis-control-auth`,先于引用它的工作负载。gate、battle 不连 Redis。
- `k8s_gate_drain.ps1` 读 login ConfigMap 的 `ControlRedis.Cluster`,集群时 exec 进与种子 Service 同名的 Pod,`redis-cli -c` 跟随 MOVED。
- **开它必须同时开玩家域集群**(`Assert-RedisClusterPairing`,任何写操作之前拒绝):scene-manager 对「ControlRedis 是集群而 PlayerRedis 没写地址」拒启,
  scene 缺 `player_redis` 时会整体沿用控制集群。staging / prod 两套都必须给。
- 两个域都在集群上时(staging / prod),核心那份总账只打一行 `Redis connection ledger: zones=<Z> no clients: …`。
- **成员反亲和**:staging / prod 每套集群的成员两两不同节点(required;主从角色随故障转移互换,只能这样保证主和它的从不在同一台),dev 只是尽量分散。
  所以 staging / prod 每套集群要有不少于节点总数(3 主每主 1 副本 = 6)的可调度节点,两套集群之间不互斥;节点不够时多出的成员 Pending,建群 Job 等不齐。

同批:match 私有集群(`redis-match-cluster.yaml`)的镜像从 `redis:7.2` 升到同一个 `redis:8.10.2` 摘要;遗留的 `redis-rank.yaml` 删除(见本文件「排行」一节)。

### 契约测试

`tools/scripts/tests/redis_player_cluster_contract.tests.ps1`(两套集群)。其余测试在 staging、prod 的 DryRun 由 `tests/lib/deploy_capture.ps1` 的 `Add-PlayerRedisDeployFixture` 给两套集群各补一组合法参数(用例自己给了某一套的主节点数就不动那一套)。

## Loki:单副本与单体模式 3 副本(2026-11-10,批 B;未编译、未在集群上验证)

设计见 [去单点总纲](../../docs/design/no-single-node-horizontal-scaling-20261001.md) §10。集群内 Loki 是 C++ 日志 sidecar 的写入目标,只在 `infra-up`(或不带 `-SkipInfra` 的 `all-up`)、sidecar 开着、没给 `-LokiPushUrl` 时部署。

- **形态**(`-LokiReplicas`,只认 1 和 3;0 = 按档位,判据同 `-KafkaBrokers`:非 dev 或非 custom 取 3,其余取 1):
  - 1:`manifests/infra/loki.yaml`,Deployment 加 PVC 和本地盘,只给 dev、kind。
  - 3:`manifests/infra/loki-ha.yaml`,单体模式(`-target=all`)的 StatefulSet,三个 Pod 同时起(Parallel)。memberlist 经 headless Service `loki-memberlist`(7946,`publishNotReadyAddresses`)组环,`replication_factor: 3`;日志块与 TSDB 索引在共享 S3,每个 Pod 的 WAL 在自己的 PVC;PDB `minAvailable: 2`;反亲和用 preferred,单节点 kind 上照样起得来。
  - 两份的 Service `loki:3100` 与 ConfigMap `loki-config` 同名,同一时刻只 apply 一份;C++ sidecar 与 Grafana 的地址不变。
- **对象存储**(3 副本时必给):`-LokiS3Endpoint host:port`(不带 scheme、不带凭据)、`-LokiS3Bucket`、`-LokiS3Region`(缺省 us-east-1)、`-LokiS3ForcePathStyle`(Ceph RGW 与多数自建存储要开)、`-LokiS3Insecure`(走 http,只在 dev)。
  - 访问密钥经环境变量 `MMORPG_LOKI_S3_ACCESS_KEY_ID`、`MMORPG_LOKI_S3_SECRET_ACCESS_KEY` 注入,写成 Secret `loki-s3`(键 `access-key-id`)与 `loki-s3-secret`(键 `secret-access-key`),经 `-config.expand-env` 进 Loki,不进 ConfigMap、不进 DryRun 输出。Pod 模板带它们的指纹,轮换密钥后自动滚动。
  - 生产只接外部 S3 兼容存储:云上用云厂商的对象存储(可以和 TiDB BR 备份共用一套、另开一个桶),自建机房用平台层的 Rook-Ceph RGW。本仓库不部署生产级对象存储,理由见设计 §10。
  - dev、kind 上验证 3 副本:`-LokiS3DevFixture`,起单进程 SeaweedFS(`manifests/infra/seaweedfs-dev.yaml`,数据在 emptyDir,同一个 Pod 里的容器建桶),Loki 指向 `seaweedfs-s3.<infra>:8333`,按路径寻址、走 http。staging、prod 拒绝。这份夹具没在集群上跑过。
- **形态变更闸**(`Assert-LokiTopologyChangeIsSafe`,在任何写操作之前):1 → 3 要 `-ConfirmLokiTopologyChange`,脚本先删 `deployment/loki`,旧 PVC `loki-data-pvc` 留着(日志不迁移,要导出自己导);3 → 1 拒绝(日志在对象存储里,单副本的本地盘接不住)。
- **参数不生效即拒绝**:本次不部署集群内 Loki 却给了 `-LokiReplicas`、任何 `-LokiS3*` 或 `-ConfirmLokiTopologyChange`,写路径入口拒绝。
- **包装入口**:`dev_tools.ps1`(`k8s-infra-up`、`k8s-all-up`、`k8s-release-all`)与 `k8s_image.ps1` 声明并转传这八个参数(2026-11-12 补上)。此前传不进去,非 dev 档经它们做 infra 部署会被这里的前置检查拦下。
- **改配置要重启**:Loki 只在启动时读一次主配置,改完 ConfigMap 要 `kubectl -n <infra> rollout restart statefulset/loki`(单副本是 `deploy/loki`)。
- **契约测试**:`tools/scripts/tests/loki_ha_deploy_contract.tests.ps1`。其余测试的非 dev infra-up 由 `lib/deploy_capture.ps1` 的 `Add-LokiObjectStoreFixture` 补虚构的对象存储参数。

## Kafka 审计 topic 预建(kafka-topic-init,2026-09-08,node-id-overhaul-plan §2.0c)

data_service 的两条落库消费者(`transaction_log_topic` / `player_snapshot_topic`,C++ scene 生产、key=player_id)的分区数取
`go/data_service/etc/data_service.yaml` 的 `Kafka.TransactionLogPartitions: 6` / `Kafka.SnapshotPartitions: 3`。
**2026-11-06 起这两个 topic 的分区数只许加、可以原地加**(`docs/design/audit-pipeline-horizontal-scale-20261106.md` §2.A):
两张审计表都按主键 / 唯一键去重,落库不依赖消息顺序,原地加分区重映射 key=player_id 的哈希没有害处。`kafkautil.EnsureTopics` 对它们打开
`AllowPartitionGrowth`:broker 上少于配置就 `CreatePartitions` 加到配置值,多于配置照收,也不再建、不再核 `__mmorpg_partition_contract_*` 标记。
其余按分区寻址的 topic(命令、观战、世界频道,以及 go/db 等按玩家有序的 topic)照旧是不可变契约。
**2026-12-11 修订**:broker(compose、调试 compose 与 `manifests/infra/kafka.yaml`)已关掉 `auto.create.topics.enable`,
C++ 客户端也设了 `allow.auto.create.topics=false`(`docs/design/control-plane-topic-partitioning-20260908.md` §10):没预建的 topic 一发就报错,不会被建出来。
在此之前 broker 开着它且 `num.partitions=1`:scene 先于预建发出第一条消息,topic 就被自动建成 1 分区、保留期继承 broker 默认值;
下文「被抢建」「被 auto-create」说的都是那时留下的 topic。审计 topic 的分区数能被 init 或 data-service 原地补上,保留期由 init 每次重新声明;
命令 topic 少了分区就是一批节点永远收不到命令。所以 topic 仍由**部署侧**在任何 scene 起来之前预建:

- **有效 topic 名带代号**:`<基名>_g<Kafka.TopicGeneration>`,当前是 `transaction_log_topic_g1`(6 分区)/ `player_snapshot_topic_g1`(3 分区),
  `retention.ms` = `Kafka.RetentionMs`(30 天)。生产者(C++)与消费者(data-service)必须用同一个有效名。
- **compose**:`deploy/docker-compose.yml` 的 `kafka-topic-init` 一次性容器预建这两个 topic(`create_topic` 现在带分区参数;
  代号来自 `KAFKA_INIT_AUDIT_TOPIC_GENERATION`,默认 1),建完用 `ensure_min_partitions` 核对:少于 6 / 3 就原地加,加完仍少则退出 1
  (`docker compose ps -a` 里能看到);配置调得比 6 / 3 大时,其余分区由 data-service 启动时加。
- **K8s**:`manifests/infra/kafka-topic-init.yaml` 是一个一次性 Job,`infra-up` 在全部 infra manifest(`Apply-Infra` 的 `$infraManifests`)之后、任何 zone 之前 apply 它
  (`Apply-KafkaTopicInitJob`);占位 `__KAFKA_AUDIT_*__` 由脚本从 `go/data_service/etc/data_service.yaml` 填(基名 / 分区数 / 保留期 / 代号,
  与 data-service ConfigMap 同源,manifest 里不写任何数字)。Job 自己等 broker 可达(最多 5 分钟),`kafka-topics.sh --create --if-not-exists`,
  再 `--describe` 核对 `PartitionCount`(审计 topic 带 `grow`:少了先 `--alter --partitions` 原地加,再核「不少于配置」;其余 topic 要求相等),
  不符即失败(`backoffLimit: 6`,不会假装成功)。每次 `infra-up` 都先
  `kubectl delete job kafka-topic-init --ignore-not-found` 再 apply —— Job template 不可变,而且必须能重跑(见下面「Kafka Pod 重启」)。
- **`-WaitReady` 会等它 Complete**(`infra-up` / `all-up`,在 etcd quorum 之后):这样 `all-up` 里的 zone 一定晚于 topic 建好。
  不带 `-WaitReady` 时,`zone-up` 之前自己核对 `kubectl -n mmorpg-infra get job kafka-topic-init`(COMPLETIONS `1/1`)/
  `kubectl -n mmorpg-infra logs job/kafka-topic-init`;`infra-status` 现在会列 `job`。
- **加分区 = 原地加,不换代**(2026-11-06):先按新分区数核一遍 Kafka 盘预算(下面「Kafka 磁盘预算」,`Get-KafkaDiskPlan` 按配置的分区数算),
  再调大 `go/data_service/etc/data_service.yaml` 的 `Kafka.TransactionLogPartitions` / `SnapshotPartitions`,重跑 `infra-kafka-topics -WaitReady`
  (或直接 `zone-up` 滚动 data-service,第一个起来的副本 `EnsureTopics` 会加),最后再加 data-service 副本。C++ 生产者靠 librdkafka 定期刷新元数据
  (缺省 5 分钟)看到新分区,期间照旧写老分区,不丢不乱。
- **减分区 = 代号 +1**(Kafka 不能减分区):**离线换代:停写 → 排空 → 三方同改 → 消费者先起、生产者后起**,
  完整步骤见 [`docs/ops/audit-topic-generation-bump-runbook.md`](../../docs/ops/audit-topic-generation-bump-runbook.md)。
  加分区之后再回滚到 2026-11-06 以前的 data-service 二进制也要先换代或把配置调成 broker 上的实际分区数:旧版 `EnsureTopics` 仍要求相等。
  **(2026-10-13 更正)** 这里以前写的是「建出 `*_g2` → 滚 data-service 与 scene → 老 topic 排空后再 `--delete`」:data-service 一切到 g2
  就不再消费 g1,而 scene 没滚完之前仍在写 g1 —— g1 的尾部无人消费,保留期一到就丢。必须先停掉所有 scene、等 g1 的 lag 归零,再切。
  data-service ConfigMap 里镜像了 `Kafka.TopicGeneration`,当前集群消费第几代一眼可见。
- **什么时候必须重跑预建**:Kafka 已经是 StatefulSet + PVC(见下面「Kafka:StatefulSet + PVC」),**普通的 Pod 重启不再丢 topic**。
  仍然必须重跑的是这三种情况:① 第一次从旧的 `Deployment kafka`(emptyDir)切过来;② `infra-down` 删过 namespace(PVC 跟着删);
  ③ 有人手工删过 topic。这三种情况下 topic 是空的:2026-12-11 起 broker 不自动建,发往这些 topic 的消息全部失败,直到预建补上;
  在此之前是任何在跑的 scene 一发消息就会把 `*_g1` 自动建成 1 分区。
  做法是**在让 scene 产消息之前**跑 `pwsh -File tools/scripts/k8s_deploy.ps1 -Command infra-kafka-topics -WaitReady`
  (止血路径,不过发布门禁;`dev_tools.ps1` 还没透传这个命令),之后再 `rollout restart` 各 zone 的 scene 与 data-service。
  审计 topic 被抢建成 1 分区时 Job 会原地加到配置值,不再失败;**命令 topic**被抢建时 Job 因 `PartitionCount=1` 失败,删掉那个被抢建的 topic 再重跑:
  `kubectl -n mmorpg-infra exec sts/kafka -- /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --delete --topic <名>`。
- **`kubectl exec deploy/kafka` 已失效**:broker 是 StatefulSet,用 `sts/kafka` 或 Pod 名 `kafka-0`。
- 核对 broker 现状:`kubectl -n mmorpg-infra exec sts/kafka -- /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --describe --topic transaction_log_topic_g1`
  (看 `PartitionCount: 6` 与 `Configs: retention.ms=2592000000`)。
- **保留期是声明出来的,不是继承来的**:`--create --config retention.ms=...` 只在**新建那一刻**生效,已存在的 topic
  (被生产者抢先 auto-create 的、或上一代 Job 用别的值建的)会静默吃 broker 默认保留期。所以 Job 与 compose 的 init
  在建完之后都会再用 `kafka-configs.sh --alter --add-config retention.ms=...` 声明一次并读回核对,不一致就失败。
  与分区数不同,`retention.ms` 是可变配置,重设它没有任何寻址风险。规则见下面「Kafka 保留期」。

## 控制面命令 topic:旧的按节点 topic 已退役(2026-09-08 停建,2026-10-30 收口)

同一个 `kafka-topic-init` 现在还预建两个**控制面命令 topic**:`gate-cmd_g<N>` 与 `scene-cmd_g<N>`,
分区数取自 `bin/etc/base_deploy_config.yaml` 的 `Kafka.CommandTopicPartitions`(当前 256)/
`Kafka.CommandTopicGeneration`(当前 2),`retention.ms=3600000`(1 小时)。
Go 服务侧的同一对值由 `k8s_deploy.ps1` 的 `Add-GoSvcCommandTopicEnv` 从同一文件注入(见上面 friend 一节「Kafka 命令 topic 代号」条)。
完整论证见 `docs/design/control-plane-topic-partitioning-20260908.md`。

- **旧的按节点 topic(`gate-{id}` / `scene-{id}` / `centre-{id}`)已退役**:gate / scene 不消费,部署侧不预建,Go 与 C++ 的生产者都只写 `<类型>-cmd_g<N>`。`game-events` 同样退役。
- `Kafka.GroupID` 镜像 bin/etc(空串)。
- **为什么退役**:一个节点一个 topic 在 ~10 万 scene 进程的目标规模下,单集群 10 万 topic 会压垮
  controller 元数据、每分区内存与 rebalance 时间;更要命的是 topic 名和 consumer group 名里都带
  被 `node_allocator` 立刻回收复用的 `node_id`,冻结但仍是 group 成员的前任会和继任者一起待在
  `gate-group-5` 里,Kafka 只把分区判给其中一个 —— 判给前任时,继任者的登录绑定 / 进世界 / 踢人 /
  战斗绑定与结算全部被前任消费掉再按 `target_instance_id` 丢弃,继任者一条也收不到。
  现在按 `partition = node_id % P` 寻址、消费端 `assign` 自己的分区不进 group,这条路径就不存在了。
- **分区数是不可变契约**,与审计 topic 同一条纪律:改分区数 = `Kafka.CommandTopicGeneration` +1
  换一批新 topic,绝不原地 `--alter --partitions`(会把 `node_id % P` 重映射,命令落到没人 assign
  的分区上,静默全丢而且 Kafka 不报错)。改的时候四处必须同拍:`bin/etc/base_deploy_config.yaml`、
  `go/shared/kafkacmd/command_topic.go` 的默认值(或 `KAFKA_COMMAND_TOPIC_PARTITIONS` /
  `KAFKA_COMMAND_TOPIC_GENERATION` 环境变量;K8s 上的 go-svc 由 `Add-GoSvcCommandTopicEnv` 从 base_deploy_config
  自动注入,本机由 `start_game.ps1` 注入,都不用单独改)、`deploy/docker-compose.yml` 的
  `KAFKA_INIT_COMMAND_*`、以及本 Job(值由 `Apply-KafkaTopicInitJob` 从 base_deploy_config 读)。
- **消费端有门禁**:gate/scene 启动时向 broker 核对该 topic 的分区数,不等于契约就**起不来**
  (`KafkaConsumer::init` 的 `partition contract mismatch`)。所以 topic 被生产者抢先 auto-create 成
  1 分区时不会静默降级,而是节点起不来 + Job 失败,两处都能看见。
- **改 node ConfigMap 不会自动滚 Pod**:C++ 节点的 Pod 模板只带 `mmorpg.io/cpp-log-sidecar-config-hash`(只哈希 sidecar 配置)、scene 的 Redis 配置指纹
  (`mmorpg.io/control-redis-config-hash` / `player-redis-config-hash`,只哈希 Redis 的地址与口令,见「C++ 节点的 Redis 口令」)与工作负载密钥指纹,不带整份 node-config 的哈希,`kubectl apply` 之后跑着的 gate / scene / battle 仍是旧配置,要手动 `kubectl rollout restart`
  (Agones 编排的 scene / battle 不吃 rollout restart,要让 Fleet 换一批 GameServer)。重启 Deployment 形态的 battle 会作废正在打的局,挑没有对局的窗口;
  battle 是 infra namespace 里的全局池,`battle-node-config` 只由 `infra-up` / `all-up` 渲染,`zone-up` 不碰它。

## Local Trial on kind (2026-09-03 实跑记录)

`infra-up` 在本机 kind(v0.33.0 / node v1.37.0,Docker Desktop 29 引擎)上跑通 A 档
(etcd / redis / redis-match-cluster / kafka / mysql + 全局 match)时踩到的坑,都是
kind 本地环境特有,不影响真集群:

> **本节混着两个日期的东西,别当成同一次实跑看。** 上面那份 A 档清单是 2026-09-03 实跑时的形态,**里面没有 loki**;
> `loki` 与 C++ 日志 sidecar 是 **2026-09-19 这一轮**才加进来的(`loki` 还是条件部署:sidecar 开着且没给 `-LokiPushUrl` 时才随 `infra-up` apply)。
> 下面凡是标了"2026-09-19 新增"的命令与条目,都不是 2026-09-03 那次观察到的,而是按本轮代码补的;
> 日志 sidecar 的端到端形态与实测结论见 `docs/ops/grafana-loki-local-logs.md` §7。

> **(2026-09-29 更正:建集群的方式已被取代,下面代码块里的 `kind@latest` 与 `kind create cluster --name mmorpg` 两行保留作历史,不要再照抄。)**
> 旧写法没带 `--config`,拿不到集群外入口验证要的端口映射;也没带独立 kubeconfig,会把**默认** kubeconfig 的 current-context 切到 kind-mmorpg
> —— 本机默认 context 是别的项目的集群,集群外入口 D93 明令不碰。现在一律这样建(工作目录 = 仓库根;先跑 `deploy/k8s/kind-config.yaml` 文件头的「宿主机端口预检」):
>
> ```powershell
> go install sigs.k8s.io/kind@v0.33.0                      # 钉版本:kind-config.yaml 钉了 kindest/node:v1.35.8@sha256,只保证与 kind v0.33.0 配套
> $env:KUBECONFIG = "$env:TEMP\kind-mmorpg.kubeconfig"     # 独立 kubeconfig,不改默认文件
> kind create cluster --name mmorpg --config deploy/k8s/kind-config.yaml --kubeconfig $env:KUBECONFIG
> kubectl --context kind-mmorpg get node                   # 通了再动手
> # k8s_deploy.ps1 一律带 -KubeContext kind-mmorpg -KubeConfig "$env:TEMP\kind-mmorpg.kubeconfig"
> # helm 一律带 --kube-context kind-mmorpg --kubeconfig "$env:TEMP\kind-mmorpg.kubeconfig";手工 kubectl 一律带 --context kind-mmorpg
> kind delete cluster --name mmorpg --kubeconfig $env:KUBECONFIG
> ```
>
> - 风险口径:真正的风险是「没设 `$env:KUBECONFIG` 又没带 `--kubeconfig`」(新开窗口、换终端、子进程丢环境变量)—— 这时 kubectl / helm / `k8s_deploy.ps1`
>   会静默落到默认 current-context。每条命令显式点名 `kind-mmorpg` 是 fail-closed 的兜底:默认 kubeconfig 里没有这个 context,环境变量丢了会直接报 context 不存在,
>   而不是部署到别的集群。独立文件丢了用 `kind export kubeconfig --name mmorpg --kubeconfig <同一路径>` 重新导出。`kind load` 按 `--name mmorpg` 找节点容器,不读 kubeconfig。
> - `extraPortMappings` 只能在建集群时指定:按旧命令建出来的同名集群必须 `kind delete` 后按新配置重建,**会丢全部 PVC 数据**(mysql / etcd / kafka),重建前要执行者确认。
> - 用新配置重建后节点从上面记录的 v1.37.0 变成 v1.35.8(Agones 1.58 与 ingress-nginx v1.15.x 只支持到 1.35,原因见 `kind-config.yaml` 注释);
>   Agones 端口段是 7100–7109(避开 redis-cluster 的 7000–7005),20000 / 30000 / 30001 要求先停宿主机上直跑的 C++ 节点。
> - 集群外入口的端到端验收(阶段 A 不装 Agones、阶段 B 装 Agones)见 `docs/design/k8s-client-entry.md` 的「kind 端到端验证」一节;gate / battle 严禁用 port-forward 验证,
>   HTTP 的 gateway 可以。宿主机上跑 robot 不要用默认的 `robot/etc/robot.yaml`(satoken → 127.0.0.1:18080 会打到 ingress 上拿 404),用 password 认证的专用 yaml,
>   并给集群内 login 开 `-LoginDevPasswordAuth`(仅 dev 档)。
> - 节点 / 宿主重启后 kubelet 对 `kind load` 过的镜像去 Docker Hub 校验、Pod 卡 `ErrImagePull`(backlog P2-03)**仍未处理**,照下文 `kubectl delete pod` 重建;
>   P2-03 落地时在已有的 `kind-config.yaml` 上追加 `kubeadmConfigPatches`,不重写该文件、不动 `extraPortMappings`。
> - 以上命令本会话**未运行**(本机未装 kind),待 Gemini / 用户验证。

```powershell
. E:\work\tools\buildenv.ps1                       # GOPROXY / go 工具链
go install sigs.k8s.io/kind@latest                 # 装到 $(go env GOPATH)\bin   ← 2026-09-29 已被取代:改 @v0.33.0,见上方更正
kind create cluster --name mmorpg                  # kubectl context 自动切到 kind-mmorpg   ← 2026-09-29 已被取代:须带 --config 与独立 --kubeconfig
pwsh -File tools/scripts/go_svc_image.ps1 -Command build-all -Registry local -Services match
kind load docker-image local/mmorpg-match:<tag> --name mmorpg
# 2026-09-19 新增(本轮才有,2026-09-03 那次实跑没有这一段):观测栈的两个 Docker Hub 镜像 ——
# infra-up 会条件部署 Loki,battle 池的 C++ Pod 还带一个 Alloy sidecar,两个都要预载进 kind。
# 2026-11-12 起 infra-up 还部署容器日志 DaemonSet pod-log-collector,用的是同一个 Alloy 镜像,不用另载。
# docker save 不会替你去拉:宿主本地没有这个镜像时它直接报 "No such image",所以每条 save 前先 pull。
# Hub 上的多平台镜像必须走 save --platform + image-archive,理由见下面第二条。
docker pull grafana/loki:3.5.8
docker save --platform linux/amd64 -o loki.tar grafana/loki:3.5.8
kind load image-archive loki.tar --name mmorpg
docker pull grafana/alloy:v1.10.0
docker save --platform linux/amd64 -o alloy.tar grafana/alloy:v1.10.0
kind load image-archive alloy.tar --name mmorpg
pwsh -File tools/scripts/k8s_deploy.ps1 -Command infra-up -GoSvcRegistry local -ZoneId 101
```

- **kind 节点不共享宿主 Docker 的镜像缓存/镜像源**,直接从 Docker Hub 拉基础镜像
  (redis / kafka / mysql)极慢,而 kubelet 默认串行拉镜像,一个卡住的拉取会把
  所有 Pod 钉在 `ContainerCreating`。把宿主已有镜像 `kind load` 进去即可解开。
- **Docker 29 的 containerd 镜像存储下 `kind load docker-image` 对 Hub 拉下来的多平台
  镜像会失败**(`ctr: content digest sha256:...: not found`,因为 `docker save` 输出
  的 index 引用了本地没有的其他平台清单)。改用
  `docker save --platform linux/amd64 -o x.tar <image>` + `kind load image-archive x.tar`。
  本地 `docker build` 出来的单平台镜像(Go 服务)不受影响。
- **(2026-09-19 新增)漏预载 `grafana/alloy:v1.10.0` 的症状与"业务坏了"一模一样**:sidecar 是 **k8s 原生 sidecar**
  —— 写在 `initContainers` 里、带 `restartPolicy: Always`,所以**它拉不到镜像时业务容器一次都不会启动**:
  Pod 卡在 `Init:ErrImagePull` / `Init:ImagePullBackOff`,`kubectl describe pod` 的报错在 **Init Containers** 一节
  (不在 Containers 一节,按老习惯只扫 Containers 会看漏);gate Pod 起不来 → `gate-entry` Service 没有后端 →
  **整个 zone 连不进来**,但这**不是业务代码的问题**。只看 `rollout` 超时基本想不到是观测容器拖的。
  临时不想要就加 `-NoCppLogSidecar`,正经做法是按上面那段 pull + save + `kind load` 把镜像预载进 kind。
  (明知这个代价仍选原生 sidecar 的理由见 Optional Flags 的 `-NoCppLogSidecar`:普通容器形态在 Agones 那条路上
  会让日志在 Pod 余生里**静默**断流,而拉不到镜像本来也会让 Pod 不 Ready —— 两种都是故障,原生 sidecar 至少报得直白。)
  漏预载 `grafana/loki:3.5.8` 则是另一种表现:部署一路成功,只是一条 C++ 日志都查不到。
  容器日志 DaemonSet 拉不到 Alloy 镜像时只是它自己的 Pod 卡在 `ImagePullBackOff`,业务不受影响,表现是 Go / Java 的日志查不到。
- `kind load` 之后老 Pod 仍卡在原来的拉取请求上时,直接 `kubectl delete pod`
  让控制器重建,新 Pod 走 `IfNotPresent` 立刻起来。
- `mysql-backup-pvc` 是 ReadWriteMany,kind 自带的 local-path 不支持,会一直 Pending;
  只有备份 CronJob 用它,mysql 本体不受影响。
- go/db 的镜像以前在任何环境都构建不了:`go/db/go.mod` 把 proto2mysql replace 到仓库外
  (`../../../proto2mysql`),以 `go/` 为 build context 带不进去。B 档已修:见下一节。

### B 档:zone-up(2026-09-03 实跑记录)

在 A 档 infra 之上把 `yesterday`(zone_id=1)拉起来:Go 五服务 + Java 网关,C++ 节点用占位镜像。

```powershell
. E:\work\tools\buildenv.ps1
# Go 服务镜像(db 需要宿主上检出 E:\work\proto2mysql;所有服务都会打包 generated/tables)
pwsh -File tools/scripts/go_svc_image.ps1 -Command build-all -Registry local -Tag <tag>
# Java 网关镜像(Dockerfile.java-svc 的 build context 是 java/gateway_node)
pwsh -File tools/scripts/java_svc_image.ps1 -Command build -Registry local -Tag <tag>
# C++ 节点本档不构建:用任意小镜像占位,gate/scene Pod 会 CrashLoop/RunContainerError,属预期
docker tag busybox:1.36 local/mmorpg-node:<tag>
# 2026-09-19 新增(本轮才有,2026-09-03 那次实跑的 zone-up 还没有 sidecar;端到端形态见
# docs/ops/grafana-loki-local-logs.md §7):gate/scene Pod 默认带 Alloy sidecar,这个镜像也要预载
#(Loki 在 A 档已载入)。同样先 pull:宿主没有该镜像时 docker save 直接报 "No such image",它不会去拉。
docker pull grafana/alloy:v1.10.0
docker save --platform linux/amd64 -o alloy.tar grafana/alloy:v1.10.0
kind load image-archive alloy.tar --name mmorpg
# 逐个 docker save --platform linux/amd64 + kind load image-archive(见上节)
pwsh -File tools/scripts/k8s_deploy.ps1 -Command zone-up -ZoneName yesterday -ZoneId 1 `
    -GoSvcRegistry local -JavaSvcRegistry local -NodeImage local/mmorpg-node:<tag> `
    -GateReplicas 1 -SceneReplicas 1
```

- `-NodeImage` 显式给出时 go/java tag **跟随它的 tag**,所以占位镜像的 tag 必须与
  Go/Java 镜像一致(或显式传 `-GoSvcTag/-JavaSvcTag`)。
- 不要带 `-WaitReady`:它先等 gate,占位镜像的 gate 永远不 Ready 会直接超时。
- 实跑修掉的四个真 bug(都不是 kind 特有):
  1. **Go 镜像里没有策划表**:login / player-locator / scene-manager 启动 `LoadTables`
     (TableDir 默认 `../../generated/tables`)直接 `log.Fatalf` CrashLoop。
     `Dockerfile.go-svc` 现在以 `--build-context tables=<仓库>/generated/tables` 带入
     并落到 `/generated/tables`(WORKDIR /app 向上归一化正好命中默认值);同时**文件名转小写**
     —— 生成的 loader 读 `actoractioncombatstate.json`,导表产物却是 `ActorActionCombatState.json`,
     Windows 不分大小写所以本地从没暴露,Linux 一定读不到。根因在导表/生成器命名不一致,镜像里只是兜底。
  2. **db 的 gRPC 服务从未 Start**:`go/db/db.go` 自 fc9377336 起只 `MustNewServer` 没 `Start()`,
     进程打印 STARTED 却不监听 6000、不注册 etcd `db.rpc`;compose 没探针一直没暴露,K8s 的
     grpc readiness/liveness 永远超时 → 0/1 + 反复重启。已补 `go s.Start()`。
  3. **dev 档 login 拒启**:生成器 dev 档回落占位密钥,而 login 的 secrets 门禁只在 go-zero
     `Mode=dev/test` 才降级为 WARN,ConfigMap 里没写 Mode(默认 pro)→ panic
     "HMAC secret configuration invalid; refusing to start"。现在 dev 档 login ConfigMap 写 `Mode: dev`(与 go/login/etc/login.yaml 一致),
     staging/prod 不写,门禁不变。
  4. **`-WaitReady` 会等根本没部署的 auth**:`$JavaSvcCatalogue` 有 auth 条目但
     `manifests/java-svc/auth.yaml` 不存在,Apply 只告警跳过,Wait 却照等 → 必超时。已改为 manifest 不存在则跳过。
- **占位镜像别用节点上 kubelet 已经拉过的镜像 ID 重打 tag**:一开始 `docker tag busybox:1.36 local/mmorpg-node:<tag>`
  再 `kind load`,gate/scene 一直 `ErrImagePull`(kubelet 明明配了 IfNotPresent 还去 Docker Hub 拉
  `docker.io/local/mmorpg-node`)。原因是 k8s 1.33+ 的 `KubeletEnsureSecretPulledImages`:
  `/var/lib/kubelet/image_manager/pulled/` 里有 busybox 那个镜像 ID 的 `ImagePulledRecord`
  (credentialMapping 只有 `busybox`),同一个镜像 ID 换个仓库名引用就必须重新验证拉取权限。
  换一个节点上从未被 kubelet 拉过的镜像(alpine:3.20)做占位就正常了;`crictl inspecti` 能查到不等于 kubelet 会用。
- 镜像构建慢的两个来源:`go mod download` 每个服务重下一遍(Dockerfile 无 cache mount);
  temurin 基础镜像从 Docker Hub 直拉约 100KB/s,`docker.m.daocloud.io` 当日返回 unavailable,
  `docker.1ms.run/library/eclipse-temurin:23-jdk` 可用,拉完 `docker tag` 成官方名即可命中本地缓存。

#### B 档验收清单(2026-09-04 复核通过)

```powershell
# 1. Go 五服务 + Java 网关 Ready;gate/scene(占位镜像)CrashLoop 属预期
kubectl get pods -n mmorpg-zone-yesterday
# 2. login / player-locator / scene-manager 已注册进 etcd(zone/1 前缀)
kubectl exec -n mmorpg-infra etcd-0 -- etcdctl get --prefix --keys-only LoginNodeService.rpc/zone/1
#    → LoginNodeService.rpc/zone/1/node_type/5/node_id/{2,3};另有 db.rpc/ login.rpc/ playerlocator.rpc/
#      dataservice.rpc/ scenemanagerservice.rpc/ 的地址键(<服务名>/<进程 uuid> → Pod IP:端口;2026-12-24 起由服务自己写,与 NodeInfo 同一个租约)
# 3. MySQL 初始化 SQL 生效:zone_config 在 mmorpg 库,本地域的存档库(dev 缺省 player_store_1000000_db)已建;
#    目录各片和 mmorpg_global_ledger(data-service,02_k8s_global_db.sql)已建且 appuser 有权(2026-09-08 起,存量 PVC 需手工补,见上节)
#    mmorpg_trade(聚宝斋 trade 独占库,00_init_zone_dbs.sql 原样带入)已建且 appuser 有权(2026-09-14 起,存量 PVC 需手工补,见「聚宝斋 trade」)
#    mmorpg_friend(好友 friend 独占库,同一个 00_init_zone_dbs.sql)已建且 appuser 有权(2026-09-18 起,存量 PVC 需手工补,见「好友 friend」)
kubectl exec -n mmorpg-infra deploy/mysql -- sh -c 'mysql -uroot -p"$MYSQL_ROOT_PASSWORD" -e "SELECT * FROM mmorpg.zone_config"'
# 4. Java 网关 zone 目录
kubectl port-forward -n mmorpg-zone-yesterday svc/gateway 18081:8081
curl http://127.0.0.1:18081/api/server-list
#    → {"zones":[{"zone_id":1,"name":"zone-1","status":"MAINTENANCE",...}]}
#      status 是 MAINTENANCE 而不是 OPEN:zone_config.manual_status=0 且没有任何 gate 注册
#      (本档 gate 是占位镜像),C 档 C++ 镜像上来后才会变 OPEN,不是网关的 bug。
```

- **login 起得比 player-locator 早会 fatal 重启几次**:`NewServiceContext` 用 `zrpc.MustNewClient` 同步拨
  `playerlocator.rpc`,etcd 里还没有就 `logx.Must` 直接退出。两副本各重启 3~13 次后随 player-locator Ready
  自愈,不是 bug;要消除只能把客户端改成 lazy dial 或给 login 加 initContainer 等依赖。
- **宿主重启后老 Pod 可能卡 `ErrImagePull`**:kind 节点重启时 kubelet 对已 `kind load` 的镜像仍会去 Docker Hub
  校验(`lookup registry-1.docker.io ... server misbehaving` / `EOF`),gateway 两副本卡了 40 分钟;
  `kubectl delete pod -l app=gateway` 让控制器重建就走 IfNotPresent 立刻起来(与 A 档一节同一个坑)。
- 网关日志里 `login.rpc channel up (zone=1): 127.0.0.1:53000` 三行是 `application.yaml` 里给本地 compose 的静态兜底,
  K8s 上真正生效的是随后 `login.rpc discovery routing changed: {1=2}` 那条 etcd 动态发现,可以忽略。

## data_service 按 C++ 约定注册 + IdSegments 号段配置(2026-09-08,node-id-overhaul-plan §6 / §7.5)

- **为什么**:scene 的 item / txlog / snapshot guid 改由 `DataService.AllocateIdSegment` 发号,scene 经 etcd 前缀
  `DataServiceNodeService.rpc` 发现 data_service;以前 data_service 只写 go-zero 自己的 `dataservice.rpc` 键,C++ 看不见,
  scene 永远过不了 DependencyGate("item segment ready")。
- **data_service 现在多写两把 key**(同一把租约、`LeaseTTL` 秒,keepalive 续租;租约丢失走 CAS 重夺 / 重新分配 node_id,
  `go/data_service/internal/noderegistry` 是 scene_manager 同名包的副本):
  - `DataServiceNodeService.rpc/zone/<ZoneId>/node_type/26/node_id/<N>` → protojson `NodeInfo`(Endpoint / GrpcEndpoint = `POD_IP:9000`)
  - `DataServiceNodeService.rpc/allocated/node_type/26/node_id/<N>` → node uuid(node_id 跨 zone 唯一占位)
  注册在 gRPC 端口真正 accept **之后**才发生(旁路拨端口);失败即 panic(CrashLoopBackOff 可见),关停时删 key + Revoke。
- **新配置键**(`go/data_service/etc/data_service.yaml` ↔ `go-svc-data-service-config`):`ZoneId`(写部署 zone,`${CurrentZoneId}`;
  DataServiceNodeService **不是** zone-scoped 类型,C++ 发现侧不按 zone 过滤,任何 zone 的 scene 都能发现任何 zone 的 data_service)、
  `LeaseTTL`(从服务 yaml 取,默认 60)。`manifests/go-svc/data-service.yaml` 加了 Downward API `POD_IP`(与 login.yaml 同)。
- **C++ 节点 ConfigMap**(`base_deploy_config.yaml`)新增:`service_discovery_prefixes` 里的 `DataServiceNodeService.rpc`,
  以及**顶层 `IdSegments:` 列表**。旧的 `ItemIdSegment:` 段不再生成。
  - **键名 / 结构以 C++ 读法为准,不能自己发明**:`cpp/libs/engine/config/config.cpp:126-140`(`readBaseDeployConfig`)
    只认顶层 `IdSegments` 列表,逐项显式读 `Kind` / `Enabled` / `InitialStep` / `MinStep` / `MaxStep` 五个键,
    填进 `IdSegmentConfig{repeated IdSegmentKindConfig kinds}`(`proto/common/base/config.proto:107`)。
    **写错形状不会报错**:缺键 = proto 默认值 0、整块名字不对 = `kinds` 为空,scene 的 Enable 校验拒绝 →
    DependencyGate "id segments ready" 永不放行,玩家进不来;而这份 ConfigMap 是 readOnly 整目录挂到 `/app/bin/etc`、
    **完全遮蔽**镜像里那份的,所以这里错就是线上错。2026-09-08 修正前生成器写的是一个 C++ 根本不读的
    `GuidSegment` 顶层映射(`Enabled` + `Kinds` 列表,键名 `Tag` / `Step`),没有任何一个键被读到。
  - **生成器不再抄常数**:`k8s_deploy.ps1::Get-AuthoritativeYamlBlock` 把 `bin/etc/base_deploy_config.yaml` 里整个
    `IdSegments:` 块(含每个 Kind 的取值说明注释)逐行原样搬运进 ConfigMap。单一真相在那份文件 ——
    改 step / 加种类(pet / guild …)只改那里,ConfigMap 不可能漂移;文件里没有 `IdSegments:` 则生成期直接 throw(fail-closed)。
  - 当前值(来自那份文件):`item` InitialStep 20000 / [1000, 1000000];`txlog` 50000 / [2000, 2000000];`snapshot` 2000 / [200, 100000]。
    `Kind` 名要登记在 data-service 的 `IdSegment.Tags` 里(没登记 = `ErrCodeIdSegmentUnknownTag`)。
- **审计 topic 世代号 `_g<N>`:生产者是 go/db 的审计发件箱转发,世代号写在 db 的 ConfigMap 里(2026-11-12 起)**:
  scene 不再直接发审计 topic。流水与快照请求随存盘交给 go/db,go/db 在提交存档的同一个事务里写进存档库的 `player_audit_outbox`,
  再由转发循环投到 `<基名>_g<世代>`(`docs/design/player-audit-outbox.md`,断线重连 R13)。2026-09-09 起 node ConfigMap 里的 `AuditTopicGeneration:`、
  C++ 的 `BaseDeployConfig.audit_topic_generation`(`proto/common/base/config.proto` 字段 20,已 `reserved`)与 `audit_topic.h` 一并删掉;
  node ConfigMap 与 `bin/etc/base_deploy_config.yaml` 都不该再有这个键,契约用例钉住。
  - **db 的 ConfigMap 的 `AuditOutbox` 段从消费者那份 yaml 取**:`TopicGeneration`、`TransactionLogTopic`、`SnapshotTopic` 由 `k8s_deploy.ps1` 读
    `go/data_service/etc/data_service.yaml` 的 `Kafka` 段渲染,不取 `go/db/etc/db.yaml`。同一组键还喂着 data-service 自己的 ConfigMap
    (`$dsKafkaTopicGeneration` 等)和 `kafka-topic-init` 预建的 topic 名 —— 生产者、消费者、预建 Job 三边同源,不会各说各话。
    `Brokers` 写集群里的 Kafka(`kafka.<infra ns>:9092`),`IntervalMs`(空闲时两轮之间的间隔)从 `go/db/etc/db.yaml` 镜像。
    topic 名的拼法只有一份:`go/shared/kafkautil/audit_topic.go::AuditTopicName`,go/db 与 data_service 共用(世代 0 按第一代 `_g1`)。
  - **本机 / 裸机**:`go/db/etc/db.yaml` 的 `AuditOutbox.{TopicGeneration,TransactionLogTopic,SnapshotTopic}` 要与 data_service.yaml 的 `Kafka` 段
    手工保持相等:go/db 的单测(`go/db/internal/config/audit_outbox_test.go`)、`start_game.ps1` 预建 topic 之前、`prepare_docker_debug.py` 生成调试栈时都会核,不等就拒绝。
    分家的症状是静默的:流水 / 快照进了一个没人消费的 topic,保留期一到就没了。K8s 这一份由契约用例
    「db ConfigMap 的 AuditOutbox 与 data-service 的 Kafka 段同源」(`tools/scripts/tests/k8s_deploy_contract.tests.ps1`)钉住。
  - **换代**:按 `docs/ops/audit-topic-generation-bump-runbook.md`。停写不再是停 scene:`zone-up -AuditOutboxRelay paused` 把 db ConfigMap 的
    `AuditOutbox.Brokers` 渲染成空列表,`kubectl rollout restart statefulset/db` 之后转发停下、发件箱只积不投,玩家照常游戏、照常存盘;
    不带这个参数再部署一次并重启 go/db 即恢复。参数不粘滞,部署输出里有一行 `Audit outbox relay is PAUSED` 警告。
  - **告警**:`deploy/k8s/audit-outbox-alerts.yaml`(积压年龄两级、go/db 跳过记录、转发全停、单位没人负责、转发循环活性、某个存档库一直读写失败,
    以及 scene 一侧丢掉的记录与混版本),与 `owner-epoch-alerts.yaml` 同法安装,抓取前提写在文件头:
    `kubectl apply -n observability -f deploy/k8s/audit-outbox-alerts.yaml`。指标名与阈值依据由 `tools/scripts/tests/audit_outbox_alerts_contract.tests.ps1` 对照源码核对。
- 验收:

```powershell
kubectl exec -n mmorpg-infra etcd-0 -- etcdctl get --prefix --keys-only DataServiceNodeService.rpc
#  → DataServiceNodeService.rpc/zone/<Z>/node_type/26/node_id/1 与 DataServiceNodeService.rpc/allocated/node_type/26/node_id/1
kubectl logs -n mmorpg-zone-<name> statefulset/data-service | grep NodeRegistry
#  → [NodeRegistry] DataService registered: ... endpoint=<POD_IP>:9000 lease_ttl=60s
```

## C++ gRPC 客户端 deadline:GrpcClient 块搬运 + 预算门禁(2026-09-28,grpc-muduo-transport.md §16.4)

C++ 节点(gate / scene / battle)发出的每次 unary gRPC 调用现在都带 deadline,按**目标**节点类型配在
`bin/etc/base_deploy_config.yaml` 的顶层 `GrpcClient.CallDeadlineMs`(键 = `ENodeType` 枚举名,单位毫秒)。
没列出的类型、`0`、不认识的键都落到 C++ 内置默认 10000(`grpc_client_call.h` 的 `kDefaultGrpcCallDeadlineMs`,后两者另记 ERROR)。

- **node ConfigMap 整块搬运**:`node-config` 与 `battle-node-config` 以 readOnly 整目录挂到 `/app/bin/etc`,**完全遮蔽**镜像里那份。
  `New-NodeConfigMapYaml` 用 `Get-AuthoritativeYamlBlock -Key 'GrpcClient'` 把整块(含行尾注释)逐行原样搬进去,与 `IdSegments` 同法;
  文件里没有 `GrpcClient:` 则生成期直接 throw。漏搬的症状是静默的:K8s 上所有目标落回 10000,而号段 `fetchTimeoutSec`
  (= DataService deadline + 1s)、换图在途 TTL(= SceneManager deadline + 1000)都从 deadline 派生,会跟着偏离仓库口径。
- **预算门禁(上游比下游宽)**:`zone-up` / `infra-up` / `all-up` 在任何集群写操作之前调用 `Assert-GrpcClientDeadlineBudget`,
  核对「C++ deadline ≥ 目标 Go 服务 zrpc `Timeout` + 2000」,不满足就拒绝部署并逐项点名;`*-down` / `*-status` 不经过它。

  | 目标(`CallDeadlineMs` 键) | 服务端超时的真源 | 当前 deadline / 服务端 Timeout |
  |---|---|---|
  | `SceneManagerNodeService` | `go/scene_manager/etc/scene_manager_service.yaml` | 10000 / 8000 |
  | `DataServiceNodeService` | `go/data_service/etc/data_service.yaml`(不写 = go-zero 默认 2000) | 4000 / 2000 |
  | `ClientRpcRouterNodeService` | `go/client_rpc_router/etc/client_rpc_router.yaml` | 8000 / 6000 |
  | `MatchNodeService` | `go/match/etc/match_service.yaml`(gate 直连模式) | 7000 / 4000 |
  | `LoginNodeService` | `go/login/etc/login.yaml`(gate 直连模式) | 12000 / 4000 |
  | `PlayerInboxNodeService` | `go/player_inbox/etc/player_inbox.yaml`(scene 调 FetchItems / AckItems;2026-10-15 起,见「玩家收件箱 player-inbox」) | 6000 / 3000 |
  | `PlayerStoreNodeService` | `go/db/etc/db.yaml`(scene 调 LoadAndClaim / SavePlayer,见「go/db:玩家存盘服务」) | 14000 / `MethodTimeouts` 12s |

  判定口径:这七项必须在 `CallDeadlineMs` 里显式写成正整数(缺席 / 0 = 落到隐式默认,不算数);服务 yaml 不写 `Timeout` 按
  go-zero `RpcServerConf.Timeout` 的 `default=2000` 算(go.mod 钉的 v1.9.2 / v1.10.0 相同),写了就必须是正整数(0 = go-zero 不装超时拦截器,
  服务端没有上界);服务 yaml 的 `MethodTimeouts` 逐条核对:每一条都要满足「deadline ≥ 该方法超时 + 2000」,除非该方法登记在 `k8s_deploy.ps1` 的
  `Get-GrpcClientMethodsNotCalledFromCpp`(C++ 节点从不调用的方法;现在只有 data_service 的 GM 回收三个方法,运维直连)。
  这张表只认「顶格不带引号的键 + 缩进的块式列表」,超时只认带单位的写法(`300s`),读不懂一律拒(2026-10-09 起,
  此前是出现即拒;`docs/design/grpc-muduo-transport.md` §16.4)。`Battle` / `Etcd` 没有 Go 服务端超时,不在表里;
  chat / friend / guild / team / trade 不在 C++ 节点白名单里,只经路由服。
- **改服务端超时 = 两处同拍**:调大上表任一服务的 `Timeout` 必须同时调 `CallDeadlineMs` 对应项,否则下一次 `*-up` 被门禁拒绝。
  改完重跑 `zone-up`(以及 `infra-up`,battle 用的是 `battle-node-config`)重新生成 ConfigMap,并滚更 C++ 节点让它们重新读配置。
- **DataService 2500 → 4000(2026-09-28)**:第一批落码时写的是 2500,与该块自己注释的「+2000 余量」不符(data_service 服务端默认 2000);
  改为 4000 后号段 `fetchTimeoutSec` 从 3.5s 变成 5s。login 的 `Timeout` 原为 100000(行尾注释写 10s),
  2026-09-29 确认是笔误,改为 10000,`LoginNodeService` 同步由 102000 改为 12000(`docs/design/grpc-muduo-transport.md` §16.3)。
- **login ConfigMap 的 `Timeout` 改为镜像 `go/login/etc/login.yaml`(2026-09-29)**:以前 `New-GoSvcConfigMapYaml` 在模板里写死 `100000`,
  而预算门禁核对的是 login.yaml,两边一分家,门禁放行的就不是集群里生效的值。现在与 scene-manager / match / 路由服同法镜像,
  读不到或不是正整数时生成期直接 throw。镜像落地时两边都是 100000,行为不变;随后在 2026-09-29 改正为 10000，2026-10-14 再调为 4000，ConfigMap 自动跟随。
  以后再改只需动 login.yaml 与 `LoginNodeService` 两处,生成器不用动。
- 契约测试:`tools/scripts/tests/k8s_deploy_contract.tests.ps1` 的「C++ gRPC 客户端 deadline 预算」一节 —— 两份 node ConfigMap 的块与权威文件逐项相等、
  门禁先于任何 `kubectl` 写操作、K8s 生成物(login 镜像 login.yaml 的 Timeout、data-service 不写 Timeout)同样满足不等式、判定口径自检(含 `MethodTimeouts` 逐条核对、解析器与时长换算)、
  「C++ 不调用」登记表的守护(C++ 不直接调用、gate 不按消息号转发、没有过期项),
  以及把 DataService 改回 2500 的配置副本必须被拒并只点名这一项;login ConfigMap 的 `Timeout` == login.yaml 在「login ConfigMap 关键值」用例的键对表里逐键钉住。

## C++ 节点的 Redis 口令(2026-10-15 P0-A 第二批;2026-11-05 改走 Secret;2026-11-19 只剩 scene,口令跟着控制端点与玩家域集群)

依据:docs/handoff/handoff-global-singletons-p0-20261015.md §8;[全部 Redis 上 Cluster](../../docs/design/redis-cluster-all-domains-20261110.md) §10.5、§10.7。

只有 scene 连 Redis(缺口第 34 条第 3 批):控制域一条(`control_redis`),玩家域一条(`player_redis`)。gate、battle 不连 Redis:
它们的 `node-config` / `battle-node-config` 不写任何 Redis 段,工作负载不注入 Redis 口令、不带 Redis 指纹。

- **地址与口令从哪来**:
  - `control_redis` 取控制端点(`Get-ControlRedisEndpoint`)。开了控制集群(staging / prod 必须开)是 `mode: cluster` 与 `redis-control-{0,1,2}.<InfraNamespace>:6379`
    三个种子,口令出自 Secret `redis-control-auth`(部署输入 `MMORPG_CONTROL_REDIS_PASSWORD`);没开(只有 dev)是 `mode: standalone` 与核心
    `redis.<InfraNamespace>:6379`,口令出自 `redis-auth`(`MMORPG_REDIS_PASSWORD`)。Go 服务与 gateway 的控制域取的是同一个端点、同一个口令。
  - `player_redis` 只在开了玩家域集群时写(种子 `redis-player-{0,1,2}`,口令出自 `redis-player-auth`);不写时 scene 沿用 `control_redis` 的地址与口令,
    仍是一个独立的客户端。开控制集群必须同时开玩家域集群(`Assert-RedisClusterPairing`),所以玩家域不会落到控制集群上。
- **口令怎么到达 C++(Secret + secretKeyRef)**:`node-config` 里两段的 `password` 一律写空串;scene Pod 用 `secretKeyRef` 从**本 namespace** 的 Secret
  拿 `CONTROL_REDIS_PASSWORD`(与 `PLAYER_REDIS_PASSWORD`),`config.cpp` 用它们覆盖 yaml(值不进日志)。`secretKeyRef` 不写 `optional`:Secret 缺失时
  Pod 停在 `CreateContainerConfigError`,不会带着空口令起来。
  - Secret 在 infra namespace 由 `Apply-Infra` 先于 Redis 服务端建好;每个 zone namespace 的同名副本在 `Apply-Zone` 开头建(先于 scene;Secret 不能跨 namespace 引用)。
    值经 `Apply-InjectedSecret` 写入,`-DryRun` 只打一行 `# Secret <名> (key password; value hidden)`。
  - dev 档没设口令时是空串:不注入口令变量,C++ 不发 AUTH。
- **C++ 的行为**:口令非空时每条新连接(含断线重连;集群下是每个主节点一条)先 `AUTH`,回 `+OK` 才对业务可见。被拒、发不出去或超时一律 fail-closed:
  每个重连周期重试一次,打带 `metric=zone_redis_auth_failed` 的 ERROR,进程不退出。成功时打 `Redis AUTH ok to <host:port>`,不打口令。
- **生成期保护**:非 dev 档口令为空,或口令含 `"`、`\`、换行与其它控制字符,在任何 `kubectl` 写操作之前拒绝,报错只点变量名、不回显值。
- **指纹注解**:scene 的 Pod 模板恒带 `mmorpg.io/control-redis-config-hash`(哈希控制端点的形态、种子与口令),开了玩家域集群另带
  `mmorpg.io/player-redis-config-hash`。C++ 只在启动时读这两段与口令,指纹把「换地址或换口令」变成 Pod 模板变化,apply 即滚动:
  Deployment 形态的 scene 迁走玩家;Agones Fleet 新建 GameServerSet,已 Allocated 的实例打完才退,期间一直用启动时拿到的旧口令。
  旧 Pod 用旧口令能不能继续工作,取决于 Redis 是否同时认新旧两个口令,所以换口令按下面的**双口令轮换**做,不要直接替换。
- **首次部署(未上线前的全新集群)**:口令从第一天就在 Secret 里,Redis 带口令起来,scene 第一次启动就拿到它。staging / prod 必须设
  `MMORPG_CONTROL_REDIS_PASSWORD` 与 `MMORPG_PLAYER_REDIS_PASSWORD`,核心单实例还在部署时也要 `MMORPG_REDIS_PASSWORD`。
  已在运行、Redis 还没开口令的旧环境(只剩本机 / dev 的存量)不做在线开口令:`infra-down` 后带口令重建。
- **换口令:双口令轮换**(Redis 6+ 的 ACL 允许一个用户同时有多个口令,`requirepass` 就是 `default` 用户的口令;**未在本仓库实测**,步骤按 Redis 文档写):
  1. 在每个用这个口令的 Redis 进程上**加**新口令,旧口令仍有效。口令经 `REDISCLI_AUTH` 交给 redis-cli,不上命令行参数:`ACL SETUSER default >新口令`。
     - Redis Cluster(`redis-control`、`redis-player`):每个节点 `<集群名>-0..N`,主和从都要;从节点连主用 `masterauth`,每个节点再 `CONFIG SET masterauth 新口令`。
     - 核心 `redis-0`(只有 dev):`ACL SETUSER default >新口令` 即可。
  2. 用新口令跑 `infra-up` 与各 zone 的 `zone-up`:对应的 Secret(infra 与每个 zone)换成新口令,scene 与 Go 服务、gateway 的指纹变化,按各自的方式换上新口令,
     旧 Pod 在退场之前继续用旧口令。集群与核心的 Pod 模板不含口令(Secret 引用),这一步**不重启 Redis**。
  3. 等所有旧 Pod 都退场:Deployment 滚动完成;Agones 的旧一代 GameServerSet 里没有 Allocated 实例(`kubectl -n <ns> get gs -L agones.dev/fleet,agones.dev/gameserverset`)。
  4. 删旧口令,两种做法选一种:
     - **计划内轮换(推荐)**:不手工删,留到下一次 Redis 维护重启。Redis 按 Secret 里的新口令起来,运行时加的旧口令不落盘、自然消失;
       同 Pod 的 `redis-exporter` sidecar 也是启动时读口令的,同一次重启一起换上新口令。
     - **口令泄露,要立刻作废**:在第 1 步的每个进程上 `ACL SETUSER default <旧口令`。代价是 `redis-exporter` 在下一次 Redis 重启之前抓不到指标。
  - 第 1~4 步之间 Redis 进程重启了,它只按 Secret 当时的值起来:第 2 步之前重启 = 只认旧口令(无害,重做第 1 步);第 2 步之后重启 = 只认新口令,
    还没退场的旧 Pod 会 NOAUTH,对它重做第 1 步(加回旧口令)。所以轮换期间不跑会重启 Redis 的变更。
  - 核对:每个 scene 日志 `Redis AUTH ok to <host:port>`,不再有 `metric=zone_redis_auth_failed`;各节点 `INFO errorstats` 的 NOAUTH 计数不再增长。
- **未验证**:Secret 下发、指纹注解与双口令轮换都没有在集群上跑过;部署脚本与契约测试未经 Gemini 运行。
- 契约测试:`tools/scripts/tests/k8s_deploy_contract.tests.ps1` 的 3a 节(C++ 节点的 Redis 口令)与 battle 段(battle 不连 Redis),
  `tools/scripts/tests/redis_player_cluster_contract.tests.ps1` 的「两套都开的 zone-up」,`tools/scripts/tests/k8s_client_entry_contract.tests.ps1` 的
  「库:-PodAnnotations 与 sidecar 配置指纹…」与「库:-SecretEnv 渲染成 secretKeyRef…」。

## Go 服务与 gateway 的共享 Redis 口令(2026-11-06,docs/handoff/handoff-global-singletons-p0-20261015.md §9)

与上一节 C++ 遵循同一条标准:口令不进 ConfigMap,也不进 DryRun 输出。口令来源按服务分(`Get-SharedRedisClientSource`,缺口第 34 条第 6b-1 批):
控制域客户端(`$script:ControlRedisClientServices`:login、data-service、player-locator、scene-manager、friend、trade、guild、player-inbox 与 gateway)取控制端点,
开了控制集群(staging / prod)是 `MMORPG_CONTROL_REDIS_PASSWORD` → Secret `redis-control-auth`,没开(dev)是 `MMORPG_REDIS_PASSWORD` → `redis-auth`;
match 的 `Redis` 段与 mail 的回落段指向核心单实例,取 `redis-auth`。玩家域集群的 `PlayerRedis.PasswordEnv`(`PLAYER_REDIS_PASSWORD`,Secret `redis-player-auth`)
和 match 独占集群不在本节。

- **Go 服务**(`k8s_deploy.ps1` 的 `$script:SharedRedisAuthGoServices`:login、data-service、player-locator、scene-manager、match、trade、friend、player-inbox、guild):
  - ConfigMap 里各 Redis 段的口令一律写空串。涉及的段:各控制域客户端的 `ControlRedis`(`New-ControlRedisConfigYaml` 渲染,地址取控制端点);login 另有本机回落段
    `Node.RedisClient`(写核心地址;dev 没开玩家域集群时玩家域与登录域落在它上面);match 的 `Redis`。口令非空时,配置末尾多一行顶层 `SharedRedisPasswordEnv: SHARED_REDIS_PASSWORD`。
  - 容器经 `secretKeyRef`(不写 `optional`)从本 namespace 的那份 Secret 拿 `SHARED_REDIS_PASSWORD`。全局服务在 infra namespace,Secret 由 `Apply-Infra`
    先建好;zone 级服务在 zone namespace,`Apply-Zone` 开头先建副本。
  - 进程启动时,`go/shared/redisauth` 把这个变量的值填进上面各段。时机是迁移分支之后、建任何 Redis 客户端之前;迁移 Job 不连 Redis,也不注入这个变量。
    配置指名了变量但变量没有值,或某段同时写了口令字面量,进程都拒绝启动,报错只点键名与变量名。本机 `etc/*.yaml` 不写这个键,照旧用字面量。
    guild 的运维工具 `cmd/assetopfix` 在 guild Pod 里跑时,同样从这个变量拿口令。
  - 为什么在配置里写变量名,而不是让程序认一个固定的变量名:这与 `PasswordAuth.DSNEnv`、`PlayerRedis.PasswordEnv`、mail 的 `SharedRedisPasswordEnv` 是同一写法,
    看 ConfigMap 就知道口令从哪来。也不用 go-zero 的 `conf.UseEnv()`:它会展开整份配置里所有的 `$`。
- **gateway**:`spring.data.redis.password` 只写 `"${SHARED_REDIS_PASSWORD}"`,容器同样经 `secretKeyRef` 拿值。引用不带缺省值:变量缺失时 `@Value` 解析失败,
  gateway 拒启,而不是按空口令起来、让限流静默 fail-open。口令为空时不写这一行,与之前相同。
- **mail**:ConfigMap 里早就没有口令(`SharedRedisPasswordEnv: MMORPG_MAIL_REDIS_PASSWORD`,manifest 里对 `redis-auth` 的引用是 `optional: true`)。本批只给它补上指纹注解。
- **换口令自动滚动**:口令非空时,上面这些工作负载的 Pod 模板都带 `mmorpg.io/shared-redis-auth-hash`(只哈希口令,`Add-SharedRedisAuthToManifest`;
  来源是控制集群与核心时用途串不同,所以换来源那一次也滚动)。
  只改 Secret 时 ConfigMap 和 Pod 模板都不变,apply 什么也不做;有了指纹,换口令就变成模板变化,apply 即滚动。
  轮换仍按上一节的双口令步骤做,旧 Pod 退场之前,Redis 两个口令都认。gateway 原有的削峰指纹仍把口令算在输入里(只在限流开着时有),与这条并存。
- **dev 档没设口令**:各段写空串,不写 `SharedRedisPasswordEnv`,不注入变量,不写指纹,产物与改走 Secret 之前逐字相同。
- **上线顺序**:项目未上线,首次部署整批起步即可。已有集群要注意:新脚本给某服务写空口令之后,该服务的镜像必须已经认 `SharedRedisPasswordEnv`,
  否则旧镜像按空口令连 Redis,会全线 NOAUTH。所以先发 Go 镜像,再用新脚本部署。反过来,新镜像配旧脚本不受影响:配置里仍是口令字面量,照常可用。
- **未验证**:Go 代码、部署脚本、契约测试都还没经 Gemini 运行;Secret 注入、指纹滚动、Spring 嵌套占位的解析,都没有在集群上跑过。
- 契约测试:`tools/scripts/tests/k8s_deploy_contract.tests.ps1` 的「Go 服务与 gateway 的共享 Redis 口令」一节,以及 3b 节的两条 gateway 用例
  (`staging / prod 的 gateway 带 spring.data.redis.password…`、`gateway 削峰指纹随 Redis 口令变化…`)。Go 单测在 `go/shared/redisauth` 和各服务的
  `internal/config/shared_redis_password_test.go`。

## C++ 节点的文件描述符上限(2026-10-18,A0-2 / gate 准入 G4 P0-1)

- **做法**:gate / scene / battle 在 `Node::Initialize` 自抬 RLIMIT_NOFILE 软限到 min(硬限, 1048576),只抬不降、不动硬限。实现在 `cpp/libs/engine/core/node/system/node/open_file_limit.h`。
  - 需求 = 客户端面准入上限 + 4096:gate 为 `GateMaxConnections` + 4096(默认 24096),battle 为 `BattleMaxConnections` + 4096(默认 8192),scene 为 4096。
  - 抬完仍不够时缺省拒启:stderr 打 `FATAL open file limit config: …`,Pod 进 CrashLoop。
  - 每次启动 stdout 都有一行 `[open_file_limit] …`(`kubectl logs` 可见)。
- **运行期观测与告警(2026-11-12,已落码、未编译)**:C++ 节点的指标出口(`-CppMetricsPort`)导出 `process_open_fds` / `process_max_fds`、`cpp_node_open_file_limit_required` / `_exempted`、`cpp_node_accept_exhausted_total{reason}`、`cpp_node_accept_paused_total`。
  - 告警在 `deploy/k8s/cpp-node-resource-alerts.yaml`(PrometheusRule,与 `owner-epoch-alerts.yaml` 同法安装),手工 apply:

    ```bash
    kubectl apply -n observability -f deploy/k8s/cpp-node-resource-alerts.yaml
    ```

  - fd 或内存耗尽时 accept 不再让进程崩溃,改为让位排掉连接或暂停监听 100ms;处置见 `docs/ops/gate-kernel-tuning-runbook.md` §3.1。
  - 指标名与规则由 `tools/scripts/tests/cpp_node_resource_alerts_contract.tests.ps1` 对照 C++ 源码钉住。
- **gate 连接准入的指标与告警(2026-11-12,已落码、未编译;gate 准入设计 P1-1 ~ P1-4。2026-11-19 补 P0-2 的未验签预算与 P2-2 的按来源前缀限速,未编译)**:gate 在 accept 处依次判关源、总量(`GateMaxConnections`)、按来源前缀限速、未验签预算、新建速率,被拒的连接当场收到 RST。
  - gate 的指标出口另导出 `gate_connections_current` / `gate_connections_max`、`gate_unauthenticated_connections`、`gate_accepted_total`、`gate_rejected_total{reason}`、`gate_accept_rate_limit_per_second` / `gate_accept_burst`、`gate_handshake_duration_ms`、`gate_preauth_reaped_total`、`gate_preauth_evicted_total`、`gate_preauth_budget` / `gate_preauth_early_drop_start` / `gate_preauth_evictable_age_ms`、`gate_source_*`(按来源限速的参数、是否生效、登记的前缀数、表满放行数)。
  - **覆盖变量的部署参数(2026-11-20,未运行)**:下面几条里 gate 的七个 `GATE_*` 与 battle 的七个 `BATTLE_*` 都经 `k8s_deploy.ps1 -ConnectionAdmissionEnv <名字>=<值>,...` 写进工作负载(`dev_tools.ps1` / `k8s_image.ps1` 同名透传)。`GATE_*` 只进 zone-up 的 gate,`BATTLE_*` 只进 infra-up 的 battle(三种形态都写);名字拼错、值不是规范十进制正整数在入口就拒。不粘滞,下一次部署不带就回到推导缺省。`kubectl set env` 只剩 Deployment 形态等不及部署时的应急用法,Agones Fleet 手改的 env 会被下一次部署覆盖。规则见 `docs/ops/gate-kernel-tuning-runbook.md` §3.2「怎么设」。
  - 未验签预算由 `GateMaxConnections` 推导(上限 2 万时预算 2000、早拒起点 1000、可淘汰年龄 3 秒),要调时设 `GATE_PREAUTH_BUDGET` / `GATE_PREAUTH_EARLY_DROP_START` / `GATE_PREAUTH_EVICTABLE_AGE_MS`(写错拒启)。取值依据见 gate 准入设计 P0-2,校准步骤见同一份设计 §9.7。
  - 按来源前缀限速缺省关闭,只在 external 入口 + `externalTrafficPolicy: Local`(gate 看得到真实源地址)时才该开:给 gate 设 `GATE_SOURCE_RATE_PER_SECOND`(推荐值在启动日志里),开了也只在承压时生效。2026-11-20 起只对公网源地址生效:podip 形态、代理型 LB 后面开了不会误伤,只是不起作用;经 ws-edge 进来的小游戏连接要按来源限,在 infra-up 带 `-WsEdgeSourceRatePerSecond`。
  - 告警在 `deploy/k8s/gate-connection-alerts.yaml`,9 条,手工 apply:

    ```bash
    kubectl apply -n observability -f deploy/k8s/gate-connection-alerts.yaml
    ```

  - 新建速率闸缺省由 `GateMaxConnections` 推导(桶深 = 上限,持续速率 = 上限的 1%/秒,下限 100),要调时设 `GATE_ACCEPT_RATE_PER_SECOND` / `GATE_ACCEPT_BURST`(写错 gate 拒绝启动)。压测要打超过缺省速率的建连时必须先设:部署压测环境时带 `-ConnectionAdmissionEnv GATE_ACCEPT_RATE_PER_SECOND=<n>`。
  - 处置见 `docs/ops/gate-kernel-tuning-runbook.md` §3.2;指标名、拒绝原因与装配由 `tools/scripts/tests/gate_connection_alerts_contract.tests.ps1` 对照 C++ 源码钉住。
- **battle 直连准入的指标与告警(2026-11-19,已落码、未编译;2026-11-20 补按来源前缀限速)**:battle 的客户端直连与 gate 同一套,在 accept 处依次判关源、总量(`BattleMaxConnections`)、按来源前缀限速、未验签预算、新建速率,被拒的连接收到 RST。
  - battle 的指标出口导出同构的 `battle_*` 指标(`battle_connections_current` … `battle_preauth_reaped_total`,加上未验签预算的 `battle_preauth_evicted_total` 与三个参数 gauge,以及 `battle_source_*`)。
  - 未验签预算缺省 4096 时早拒起点 500、预算 1000,`BATTLE_PREAUTH_*` 覆盖(写错拒启)。
  - 按来源前缀限速缺省关闭,`BATTLE_SOURCE_RATE_PER_SECOND` 打开(推荐值在启动日志里),只在承压时、只对公网源地址生效;经 ws-edge 进来的小游戏直连不受它管。
  - 告警在 `deploy/k8s/battle-connection-alerts.yaml`,9 条,手工 apply:

    ```bash
    kubectl apply -n observability -f deploy/k8s/battle-connection-alerts.yaml
    ```

  - 速率闸缺省由 `BattleMaxConnections` 推导(4096 时 100 条/秒、桶深 4096),要调时设 `BATTLE_ACCEPT_RATE_PER_SECOND` / `BATTLE_ACCEPT_BURST`(写错拒启;infra-up 带 `-ConnectionAdmissionEnv`,见上面 gate 一节「覆盖变量的部署参数」)。全服匹配的网络探测按玩家均摊在每个机房的可探测 battle 上(机房里只有一台时全落在它上面),上线和 `match-stress` 压测前按 `docs/ops/gate-kernel-tuning-runbook.md` §3.3 估算,接近缺省就调高。
  - 指标名、拒绝原因与装配由 `tools/scripts/tests/battle_connection_alerts_contract.tests.ps1` 对照 C++ 源码钉住。
- **拒启的影响面按形态不同,不等于「滚动停住」**:C++ Deployment 没写 strategy,按缺省 25% / 25%。
  - scene 缺省 4 副本,滚动时先少一台;
  - battle hostPort 形态(maxUnavailable 1)单副本时整体停服;
  - external gate(OnDelete)一次坏一台;
  - 全新 zone-up 整区起不来。
  - 所以发布前先读各节点池硬限是硬前置。
  - (2026-10-22 更正,已落码、未验证)`New-NodeDeploymentYaml` 现在显式写 `maxUnavailable: 0`(maxSurge 仍取缺省 25%):gate / scene / battle 的 Deployment 拒启时只停在滚动中途,上面「scene 先少一台」不再成立。hostPort battle、external gate、Agones Fleet 的行为不变。
  - (同上)`-WaitReady` 等 gate / scene / battle 失败时,脚本对未就绪 Pod 读 `kubectl logs --previous`(没有上一个实例时读当前实例),把 `FATAL open file limit` 行打印出来。Agones scene 不等待,脚本只打印对应的 logs 命令。
- **运维豁免 `NODE_OPEN_FILE_LIMIT_MODE=warn`**:只打 WARN、继续启动。
  - 代价:客户端连接可能先占满 fd 表,之后重连与日志滚动也会 EMFILE,节点可能被 etcd 摘除或崩溃。
  - gate / battle 的应急首选是把准入上限调到 ≤ 软限 − 4096,这样检查直接通过。
  - 生成器目前**没有接线**这个变量(没有 ConfigMap / env / 参数)。临时手设用 `kubectl set env`;撤销必须显式写 `NODE_OPEN_FILE_LIMIT_MODE-`,因为 set env 加的变量不在 last-applied 里。
  - (2026-10-22 更正,已落码、未验证)生成器已接线:`k8s_deploy.ps1 -NodeOpenFileLimitMode enforce|warn`,见上文 Optional Flags。手设过 `kubectl set env` 的工作负载,撤销仍按上一条显式删。
- **清单不做这件事**:
  - K8s 没有按容器的 ulimit 字段;
  - initContainer 改不了别的进程的限值;
  - 特权 prlimit 已否决;
  - 启动壳里的 `ulimit -n` 与进程自抬是同一件事,不要再加一份。
  - 硬限由节点容器运行时决定:containerd / dockerd 的 systemd `LimitNOFILE`,或 CRI base_runtime_spec 的 rlimits(外部常识,待实测)。
- **上线前置、验收与紧急回退**统一见 [docs/ops/gate-kernel-tuning-runbook.md](../../docs/ops/gate-kernel-tuning-runbook.md) §3.1,这里不重复。要点:
  - 验收要按进程名找 pid 读 limits,不要读 `/proc/1/limits`(gate / scene 的 PID 1 可能是 sh);scene 的容器名是池名。
  - 回退是换回旧镜像 tag,并且在发布提交的检出上执行:dev / kind 用 `k8s-zone-up -NodeImage …:<旧 sha>`;staging / prod 按 release-checklist §4(先核 digest)。
  - external gate 换回模板后,要逐个删除未就绪的 gate Pod,否则 `-WaitReady` 会超时。
  - battle 优先用 `kubectl set image deployment/battle battle=<旧镜像>` 或改 Fleet 模板,不要为它跑整套 `k8s-infra-up`。
- 未编译,未在集群上验证。

## Kafka:StatefulSet + PVC(2026-09-08,routing-identity-audit-20260908.md R06)

`manifests/infra/kafka.yaml` 现在是:ClusterIP Service `kafka`(仍是 `kafka.<InfraNamespace>:9092`,所有 ConfigMap /
`base_deploy_config.yaml` 都不用改)+ headless Service `kafka-headless` + `PodDisruptionBudget minAvailable: 1`
+ StatefulSet `kafka`(**1 个或 ≥3 个 broker**,由 `-KafkaBrokers` 决定,见下面「Kafka:多 broker」)、每个 broker 一块 PVC
(集群默认 StorageClass;大小 2026-10-16 起按盘预算算、线上已有时沿用线上值,见下面「Kafka 磁盘预算」,以前写死 `20Gi`),
数据目录由 `KAFKA_LOG_DIRS=/var/lib/kafka/data` 显式指定。本节其余内容以单 broker(dev 档)为例。

- **为什么**:旧写法是单副本 Deployment + `emptyDir`,broker 一重启(漂移、OOM、升级)**全部 topic、分区元数据与已提交 offset
  一起消失**。消费者随后静默把 topic 自动重建成 1 分区(当时 broker 开着 `auto.create.topics.enable` + `num.partitions=1`;2026-12-11 起已关),
  停机窗口里产出的每一条控制面命令在 librdkafka 的 5 分钟消息超时后直接丢,`kafka-topic-init` 还得手工重跑。
- **顺带修掉的一个真 bug**:旧 manifest 把 `emptyDir` 挂在 `/tmp/kafka-logs`,而 apache/kafka 镜像 combined 模式的默认
  `log.dirs` 是 `/tmp/kraft-combined-logs` —— 那块卷根本不是数据目录,日志一直写在容器可写层上。现在 PVC 的 `mountPath`
  与 `KAFKA_LOG_DIRS` 是同一个路径,离线断言里有一条专门盯这个。
- **⚠️ 第一次切换会丢掉现有的全部 topic 数据**。PVC 是空的,broker 会重新 format 存储目录。`infra-up` 会先
  `kubectl delete deployment kafka --ignore-not-found` 再 apply StatefulSet(两者 kind 不同、名字相同,`apply` 不会回收旧
  Deployment;而 Service `kafka` 的 selector `app=kafka` 会同时命中新旧 Pod,客户端和 controller quorum 会在
  "旧 emptyDir broker" 与 "新 PVC broker" 之间随机落点 —— 两边各有一套 topic 和 offset,等于脑裂)。
  **切完必须重跑 `-Command infra-kafka-topics -WaitReady`**(同一次 `infra-up` 里已经跑了一遍;单独止血时用这条),
  否则审计 topic 与 `gate-cmd_g1` / `scene-cmd_g1` 不存在,发往它们的消息全部失败(2026-12-11 之前是被抢先的生产者 auto-create 成 1 分区,
  gate/scene 的分区契约门禁随即让它们起不来)。
  切换期间 Kafka 短暂不可用,这段时间产出的控制面命令会丢(与任何一次 broker 重启同性质),建议在没有玩家的窗口做。
- **dev 档是单 broker,staging / prod 档默认 3 个**(2026-10-01 起,见下一节)。**不要手工把 `replicas` 改大**:
  多 broker 要同时成立四件事(每个 Pod 广播自己的地址 / 选举组成员表 / 全部 topic 的副本数 / `min.insync.replicas`),
  它们由 `k8s_deploy.ps1 -KafkaBrokers` 一起渲染;只改一个数字 = 没有任何冗余,还会路由错乱。
- **PDB 是 `minAvailable: 1`,也就是不允许自愿驱逐**。整个控制面与审计流水都只有这一个 broker,
  自动化的节点排空 / 集群升级顺手赶走它,停机窗口里的命令就没了。代价是 **`kubectl drain <node>` 会挂在这个 Pod 上**;
  真要腾空节点时用 `kubectl delete pod kafka-0 -n mmorpg-infra`(自愿删除不过 PDB,Pod 随即重建)或
  `kubectl drain --disable-eviction`。PVC 是 `ReadWriteOnce`:用 local-path 之类的本地盘时 Pod 只能回到原节点。
- **探针**:`startupProbe` / `readinessProbe` 是 API 级的 `kafka-broker-api-versions.sh`,`livenessProbe` 才是 TCP。
  原因是 KRaft 启动时 SocketServer 先 bind 9092,要到最后一步才 `enableRequestProcessing` —— **日志恢复期间 TCP 连得上、
  请求不受理**,用 TCP 做 readiness 会让 Service 把还没恢复完的 broker 放进 endpoint。
  两个 exec 探针都在命令里把 `KAFKA_HEAP_OPTS` 覆盖成 `-Xms16m -Xmx64m`:容器 env 里的 `-Xms512m -Xmx1g` 会被
  `/opt/kafka/bin/*.sh` 全部继承,和 broker 自己的堆叠在同一个 memory limit 里必 OOMKilled。**这是这个文件最容易踩的雷**。
  `startupProbe` 给到 5 分钟(30 × 10s),非正常关闭后的日志恢复不会被 liveness 误杀。
- **文件描述符**:K8s 没有声明 ulimit 的字段,容器运行时的 nofile 软限因运行时/版本而异(Docker Desktop 给 1048576,
  不少 containerd 配置只给 1024)。光控制面命令 topic 就有 2×256 个分区,每分区至少 3 个打开文件,再加审计 topic,
  以及每个客户端连接一个 fd —— 1024 是必然 `Too many open files`,而症状是分区离线、
  客户端连不上,不是一条清楚的报错。所以容器的 `command`/`args` 是一层薄壳:先 `ulimit -n <硬限>`(软限升到硬限不需要特权),
  再 `exec /__cacert_entrypoint.sh /etc/kafka/docker/run`。**换镜像版本时要核一遍入口路径**(换版本时把引用换成新的钉版引用,见下面「镜像钉版本」):
  `docker image inspect apache/kafka:4.3.1@sha256:77e3df9054047a88b520d0cc46e16696d3b22022e1d580aeccd2632df6532837 --format '{{json .Config.Entrypoint}} {{json .Config.Cmd}}'`;路径不对会立刻
  CrashLoop 并打出 `not found`,不会静默降级。
- **`CLUSTER_ID` 现在显式钉住**。镜像的 launch 脚本读的是 `CLUSTER_ID`(不是 manifest 里一直写着的 `KAFKA_CLUSTER_ID`),
  它自带的默认值恰好同值,所以以前"碰巧"是对的。换 PVC 之后这件事变要命:`meta.properties` 里记着 format 时用的 cluster id,
  与启动时的值不一致 broker 会拒绝启动。
- **资源**:`requests` 300m / 1Gi,`limits` 2 CPU / **2Gi**(原 1536Mi)。换 PVC 之后 page cache 才真正起作用,
  加上探针 JVM 会短暂再占几十 MB,1536Mi 配 `-Xmx1g` 的非堆余量太薄。堆本身仍由 `-KafkaProfile` 决定(`$KafkaHeapOpts`)。
- **PVC 生命周期**:删 StatefulSet 不删 PVC,删 namespace(`infra-down`)才删。`infra-down` → `infra-up` 之后是一套空 Kafka,
  按上面第三条重跑 `infra-kafka-topics`。
- **kind / minikube**:PVC 要有默认 StorageClass(kind 自带 local-path)。`infra-status` 会列 `sts` / `pvc` / `pdb`;
  kafka 起不来先看 PVC 是否 Pending。`-WaitReady` 下 `infra-up` 会在 etcd quorum 之后、`kafka-topic-init` 之前等
  `sts/kafka` Ready。

### 镜像钉版本(2026-10-15)

- **四处统一钉** `apache/kafka:4.3.1@sha256:77e3df9054047a88b520d0cc46e16696d3b22022e1d580aeccd2632df6532837`:
  `manifests/infra/kafka.yaml`(同时显式设 `imagePullPolicy: IfNotPresent`)、`manifests/infra/kafka-topic-init.yaml`、
  `deploy/docker-compose.yml` 的 `kafka` 与 `kafka-topic-init`。四处的 tag 与 digest 必须完全相同,改一处就是四处同改。
  (2026-12-11 订正:当时漏了 Docker 调试栈 `deploy/debug/compose.game.yml` 的 `kafka` 与 `kafka-init`,缺省一直是浮动的
  `apache/kafka:latest`,当天补成同一个引用,一共六处。只靠文字写「四处同改」没挡住,现在由
  `tools/scripts/tests/infra_image_pin_contract.tests.ps1` 以 K8s 清单为准逐字核对,mysql、单实例 redis、match 私有集群同样在内。)
- **为什么**:以前是浮动 tag `apache/kafka:latest`,且没设 `imagePullPolicy`(`:latest` 缺省 `Always`)。PVC 化之后,
  一次重启就可能让新版本 broker 去读旧版本写下的日志目录与 KRaft 元数据,版本在无人察觉时漂移。另外 group coordinator
  与 OffsetDelete(`kafka-consumer-groups.sh --delete-offsets`)的语义会随镜像变化,`tools/scripts/kafka_offset_reset.ps1` 依赖它们。
- **钉版不改变运行版本的依据**:2026-10-15 查 Docker Hub,`4.3.1`(2026-06-23 推送)与 `latest`(2026-06-24 推送)
  是同一个 index digest。这只是 registry 上的对比:正在跑的 broker 拉的是 Pod 创建时的 `latest`,本机 compose 用的是
  本地缓存的 `latest`,两者都可能更旧。
- **合入前先核对(V0,由负责人或 Gemini 执行,不阻塞落码)**:
  1. 集群(`-n` 换成实际的 `-InfraNamespace`):
     `kubectl get pod -n mmorpg-infra -l app=kafka -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.containerStatuses[0].imageID}{"\n"}{end}'`,
     每个 broker 的 imageID 都要含 `sha256:77e3df9054047a88b520d0cc46e16696d3b22022e1d580aeccd2632df6532837`;
  2. 本机缓存里有该镜像时:`docker image inspect apache/kafka:latest --format '{{json .RepoDigests}}'`,结果要含同一个 digest。

  任一不一致,这次钉版的发布就要按一次 broker 版本升级来评估:KRaft `metadata.version`、日志目录兼容性、能否回退,
  由负责人决定是否另开窗口。本机命名卷 `kafka-data` 可以在下一次压测前按 AGENTS.md §6.2 清掉。
- **apply 之后的影响**:镜像字符串变了,下一次 `infra-up` 会滚动重启 kafka StatefulSet。单 broker 档等于一次 broker 重启:
  数据在 PVC 上、topic 不丢,但重启期间产出的控制面命令会丢(与上面「第一次切换」那条说的同性质),所以在没有玩家的窗口做,
  完成后跑一次 `-Command infra-kafka-topics -WaitReady` 复核分区契约。多 broker 档按 PDB(`minAvailable: N−1`)逐个滚动。
- **升级步骤**(换版本时):
  1. `docker buildx imagetools inspect apache/kafka:<新版本>`,取输出里的 `Digest:` 行(多平台 index 的 digest,
     不是某一个平台的 manifest digest);
  2. 六处同改为 `apache/kafka:<新版本>@<digest>`(上面四处加调试栈两处的缺省值;`infra_image_pin_contract.tests.ps1` 漏一处就红);
  3. 本机 `docker compose -f deploy/docker-compose.yml up -d kafka kafka-topic-init`:`kafka-topic-init` 必须以 0 退出,
     `docker exec kafka /opt/kafka/bin/kafka-topics.sh --version` 显示新版本,并按上面「文件描述符」一条核一遍入口路径;
  4. 在新版本上重新核对运维脚本依赖的 `kafka-consumer-groups.sh` 行为,逐条记下原始输出与退出码:
     对 Stable 组执行 `--reset-offsets --execute`;`--describe` 一个不存在的组(文案是 `does not exist` 还是
     `GroupIdNotFoundException`);对不存在的组执行 `--reset-offsets --to-datetime --execute` 能否建出位点;
     组 Stable 但没有成员订阅该 topic 时执行 `--delete-offsets`;有成员订阅时的输出(预期含 `GROUP_SUBSCRIBED_TO_TOPIC`)。
     完整清单与 4.3.1 上的原始输出记录在 `docs/design/db-consumer-group-per-zone.md` §11;
  5. 跨大版本前先读 Kafka 官方升级说明(KRaft `metadata.version` 的升级与能否回退),再在没有玩家的窗口 `infra-up`。

### 未改、但值得知道的一件事

- 堆仍是 `-Xms512m -Xmx1g`(`prod-like`)。2×256 个命令分区 + 审计在 1G 堆上偏紧,
  真上量前应该按分区总数复核一次。

## Kafka:多 broker(2026-10-01,docs/design/no-single-node-horizontal-scaling-20261001.md §2)

`-KafkaBrokers <n>` 决定 broker 数。缺省 0 = 按档位:`-ReleaseProfile` 不是 dev,或 `-OpsProfile` 不是 custom → **3**;其余 → 1。
只接受 1 或 ≥3。脚本启动时会打一行 `Kafka topology: brokers=… controllers=… replication_factor=… min_insync_replicas=…`。

- **拓扑**:前 3 个 Pod(`kafka-0..2`)兼任 controller,组成 3 票的 KRaft 选举组(挂 1 个仍有多数派);第 4 个起只当 broker。
  topic 副本数 3、`min.insync.replicas` 2:任何一个 broker 倒下,`acks=all` 的生产者仍然写得进去。
  PDB 是 `minAvailable: N−1`(一次最多自愿驱逐一个),Pod 之间带 preferred 反亲和(尽量一台机器一个)。
- **客户端不用改配置**。所有服务仍然只写 `kafka.<InfraNamespace>:9092`:这个 Service 只做 bootstrap 入口,
  之后客户端按每个 broker 自己广播的 `kafka-<n>.kafka-headless.<ns>.svc.cluster.local:9092` 直连。
- **zone-up 与 infra-up 必须用同一套档位参数**(或同一个 `-KafkaBrokers`)。Go 服务建自己的 topic(`match-results` 等)
  用的副本数来自注入的 `KAFKA_TOPIC_REPLICATION_FACTOR`;两边对不上时,3 broker 集群上会建出 1 份副本的 topic,
  随后 `acks=all` 的写入被 broker 以 `NOT_ENOUGH_REPLICAS` 拒掉(有意的 fail-closed)。看启动行的 `replication_factor=` 是否一致。
- **1 → 3 不能原地切换,必须重建**(脚本会拒绝并提示)。原因:单 broker 的选举组只有 kafka-0 一票,把成员表改成三票并扩容时,
  两个空白的新节点可以先凑成多数派、用一份空的元数据日志当选,kafka-0 回来时被截断,全部 topic 元数据消失。
  重建流程(**有停机窗口,Kafka 里的未消费消息全部丢弃**,在没有玩家的窗口做):
  1. 停掉所有 zone(`all-down` 或逐个 `zone-down`)与全局 Go 服务,确认审计 topic 已被 data-service 消费完(否则丢的是流水与快照)。
  2. `kubectl -n <infra> delete statefulset kafka`,再 `kubectl -n <infra> delete pvc -l app=kafka`(PVC 不删,新集群会读到旧的单票元数据)。
  3. `k8s_deploy.ps1 -Command infra-up -KafkaBrokers 3 -WaitReady …`(同一次里会重跑 `kafka-topic-init`,按 3 份副本重建契约 topic)。
  4. 重新 `zone-up`。各服务启动时 `EnsureTopics` 按 3 份副本建自己的 topic。
- **3 → N 是普通扩容**:只改 `replicas`,新 Pod 只当 broker,不动选举组。但**新 broker 不会自动接手已有 topic 的分区**,
  要用 `kafka-reassign-partitions.sh` 把副本挪过去。缩容(N → 更小)脚本一律拒绝:被摘掉的 broker 上还有分区副本。
- **副本数不够的 topic 会被拦下**:`kafka-topic-init` 与 `kafkautil.EnsureTopics` 都读回已存在 topic 的副本数,低于要求即失败。
  修法:topic 是空的就删掉重建;有数据就用 `kafka-reassign-partitions.sh` 补副本(副本数不参与寻址,可以原地改,不需要换代号)。
- **上线前必须在 kind 上实测的一件事**:就绪探针用的 `kafka-broker-api-versions.sh` 会逐个询问集群成员。
  预期是别的 broker 不在时它对那个节点报错、整体仍以 0 退出;若实测发现杀掉一个 broker 会让其余 broker 也变 NotReady,
  说明这个预期不成立,要把就绪探针换成只看本机的判据。步骤:三 broker 起来后 `kubectl -n <infra> delete pod kafka-1`,
  观察 `kafka-0` / `kafka-2` 是否保持 `1/1 Ready`,同时跑一轮 robot login-test。
- **未做**:独立 controller 节点(现在是 combined 模式,Apache 建议关键环境把 controller 拆出去);镜像仍是浮动 tag。

## Kafka 保留期:一条规则(2026-09-08,routing-identity-audit-20260908.md R11)

> **任何"消费者可能落后"的 topic,保留期必须大于消费者可能落后的最长时间,并留足余量;而且必须显式声明,不许继承 broker 默认值。**

落后多久算封顶,取决于消费者:

- C++ 的 gate / scene 消费者把 `max.poll.interval.ms` 钉在 **900000**(15 分钟,
  `cpp/libs/engine/infra/messaging/kafka/kafka_consumer.cpp`)。也就是说 broker 眼里一个消费者"合法地"消失 15 分钟仍然算活着,
  回来时必须还能读到那 15 分钟的消息。保留期低于 900s 时它读不到的不是"旧数据",是 BindSession / RoutePlayer / KickPlayer,
  而且 **Kafka 一个错都不报** —— 表现是玩家卡在登录或进世界。

### 现状表(2026-10-30 按新存盘路径更新)

| topic | 谁建 | 保留期 | 消费者 | 判定 |
|---|---|---|---|---|
| `gate-cmd_g<N>` / `scene-cmd_g<N>` | `kafka-topic-init`(Job + compose) | **显式 1h** | C++ gate / scene(assign) | ✅ 4 × 900s |
| `gate-spectate_g<N>` / `spectate-bcast_g<N>` | 同上 | **显式 10 分钟** | C++ gate(assign) | ✅ 观战帧,过期就没有意义(docs/design/battle-spectate-tiered-fanout.md §15.3) |
| `transaction_log_topic_g<N>` / `player_snapshot_topic_g<N>` | 同上 + data-service `EnsureTopics` | **显式 30d** | data-service | ✅ |
| `match-results` | match `EnsureResultTopic`;guild 的历练结果消费者同样 Ensure | 显式 7d(两边的常量同值) | match、guild(组 `guild-trial`) | ✅ |
| `__mmorpg_partition_contract_*` | `kafkautil.EnsureTopics` | `cleanup.policy=compact`,只是个标记 | 无 | ✅ 不受保留期影响 |

玩家存盘不经 Kafka(见「go/db:玩家存盘服务」),存档的安全不再取决于任何 topic 的保留期。

### 两条配套规则

- **broker 默认保留期**(`$KafkaBrokerRetentionMs` → `KAFKA_LOG_RETENTION_MS`):`dev` **30 分钟**,`prod-like` **1 小时**,`custom/default` **1 小时**。
  它是所有没有自己 `retention.ms` 的 topic 的保留期,被生产者抢先 auto-create 的 topic 都落在这一档,所以不能低于 900s。
  (2026-12-11 起 broker 不再自动建,按契约建的 topic 都声明了自己的保留期,这一档只剩更早留下的 topic;下限照旧保留作兜底。)
  `deploy/env/kafka.dev.env` / `kafka.prod-like.env` 与 `deploy/docker-compose.yml` 的内联默认值同值。
- **保留期改为"声明"而非"创建时附带"**:`kafka-topics.sh --create --config retention.ms=...` 只在新建那一刻生效。
  一个已经存在的 topic(被生产者抢先 auto-create、或上一代 Job 用别的值建的)会静默继承 broker 默认值。
  所以 K8s Job 与 compose 的 init 现在都在建完之后再 `kafka-configs.sh --alter --add-config retention.ms=...`
  并 `--describe` 读回核对,不一致就退出 1。与分区数不同,`retention.ms` 是可变配置,重设没有寻址风险。

### 加新 topic 时

先回答一句话:**这个 topic 的消费者最长可能落后多久?** 然后把保留期设成它的 2 倍以上,并在建 topic 的地方
显式写 `retention.ms`(`kafkautil.TopicSpec.RetentionMs` 或 init 脚本的 `ensure_topic` / `ensure_retention`)。
不要留给 broker 默认值 —— 那个值是给"没有契约的 topic"用的下限,不是给你的 topic 用的。

### 离线校验(本轮改动全部不碰集群)

```powershell
# 1) 语法:0 errors
pwsh -NoProfile -Command "$e=$null;$t=$null;[System.Management.Automation.Language.Parser]::ParseFile('tools/scripts/k8s_deploy.ps1',[ref]$t,[ref]$e)|Out-Null; $e.Count"
# 2) 渲染(bogus context,永不连集群)
pwsh -File tools/scripts/k8s_deploy.ps1 -Command infra-up -DryRun -KubeContext no-such-context-dryrun-only
pwsh -File tools/scripts/k8s_deploy.ps1 -Command zone-up -ZoneName zone-1 -ZoneId 1 -GoSvcRegistry local.test -DryRun -KubeContext no-such-context-dryrun-only
# 3) compose
docker compose -f deploy/docker-compose.yml config
```

再用 PyYAML 断言渲染结果:StatefulSet 有 `volumeClaimTemplates` / 三个探针 / PDB、Service `kafka` 名字与
9092+9093 端口没变、PVC 的 `mountPath` 等于 `KAFKA_LOG_DIRS`、两条 topic-init 路径都对全部契约 topic 显式设了保留期、
渲染后的 broker 默认保留期 > 900000。manifest 里嵌的 shell 可以用
`yaml.safe_load` 抽出来跑 `sh -n`(Job 的 `command[2]`、kafka 的 `args[0]`、compose 的 `entrypoint[2]`)。

## Kafka 磁盘预算(2026-10-30 按新存盘路径改写;未编译、未测试,待 Gemini 验证)

盘预算只算审计 topic 和命令 topic,与 zone 数无关:这些 topic 都是全服一份,玩家存盘不经 Kafka。
`k8s_deploy.ps1` 在写路径入口(zone-up / all-up / infra-up)算一份预算,决定 PVC 大小并打一行账本。

### 公式(`Get-KafkaDiskPlan`)

记 A = 审计 topic 分区数之和(`Kafka.TransactionLogPartitions` + `Kafka.SnapshotPartitions`,现为 6 + 3 = 9),
C = 命令 topic 分区数之和(gate-cmd + scene-cmd = 2 × `Kafka.CommandTopicPartitions`,现为 512),
seg = `-KafkaSegmentBytes`,AuditRetentionBytes = `-AuditKafkaRetentionBytes`(审计 topic 每分区上限,档位缺省见下表),
reserve = `-KafkaOtherTopicsReserveGi`(GiB),Gi = 1073741824:

```text
required    = 1.3 × (A × (AuditRetentionBytes + seg) + C × seg + reserve × Gi)    # 每个 broker 各持有每个分区一份(上界)
RequiredGi  = max(20, ceil(required ÷ Gi ÷ 10) × 10)
EffectiveGi = -KafkaStorageGi(> 0)
            > 线上 StatefulSet kafka 在:min(它的模板, 最小的实际 PVC)                # pvc_source = explicit / live / live-pvc / computed
            > StatefulSet 不在、PVC 在(--cascade=orphan 之后):最小的实际 PVC
            > RequiredGi
```

- 审计 topic 每分区按自己的 topic 级 `retention.bytes`(`-AuditKafkaRetentionBytes`)记,见下面「审计 topic 的 retention.bytes」。
- 命令 topic 每分区按一个 segment 记:保留期 1 小时、控制面流量低、消费者 startAtEnd,按 broker 缺省上限记会高估到几百 GiB。所以它不是硬上限,硬上限仍是 broker 缺省 `retention.bytes`。
- `-KafkaOtherTopicsReserveGi` 是其余 topic 的预留(`match-results`、观战帧、`__consumer_offsets`)。
- 实际盘小于 RequiredGi 只告警(`[KafkaDiskLedger]BelowRequired:`);连每分区一个 segment 加预留都放不下才拒绝部署。
- broker 数与 RF 不进公式:一个 broker 对同一分区至多持有一份副本,每个 broker 的份额按「持有全部分区各一份」取上界。新 broker 不会自动接手已有分区(见「Kafka:多 broker」),
  `kafka-reassign-partitions.sh` 之前老的 broker 仍持有全部分区,所以不按「RF ÷ broker 数」均摊;≥ 4 个 broker 时偏保守。

### 缺省值(`Apply-KafkaProfileDefaults`;参数 0 = 按档位)

| `-KafkaProfile` | segment | broker 缺省 retention.bytes | 审计 topic retention.bytes `-AuditKafkaRetentionBytes` | 其余 topic 预留 `-KafkaOtherTopicsReserveGi` | RequiredGi |
|---|---|---|---|---|---|
| dev | 16MiB | 128MiB | 128MiB(沿用 broker 缺省) | 1 | 20(公式 ≈ 13.3,取下限) |
| prod-like | 32MiB | 512MiB | 4GiB | 2 | 80(≈ 70.6) |
| prod(缺省) | 32MiB | 512MiB | 4GiB | 4 | 80(≈ 73.2) |

(按仓库当前值手算,未运行。2026-11-11 审计 topic 定为 4GiB 之前,prod-like / prod 是 30 / 40。)

### 审计 topic 的 retention.bytes(`-AuditKafkaRetentionBytes`,2026-11-05;2026-11-11 定档位缺省值;都未运行)

审计 topic(transaction_log、player_snapshot)全服一份,保留 30 天,但每分区还受 retention.bytes 限制:积压超过它,没消费的审计消息会被 Kafka 删掉,data_service 只能事后发现(`data_service_kafka_consumer_retention_gap_messages`)。

- `-AuditKafkaRetentionBytes` 是每分区的值,渲染进 data-service 的 `Kafka.TxLogRetentionBytes`、`Kafka.SnapshotRetentionBytes`,data_service 每次启动设到 topic 上(`kafkautil.TopicSpec.RetentionBytes`),盘预算的审计项按它算,账本行的 `audit_retention_bytes` 打出实际用的值。
- **缺省值(2026-11-11 定案,缺口清单第 3 条)**:prod 与 prod-like 4GiB,dev 沿用 broker 缺省 128MiB。
  - 目标:消费端(data_service 或流水库)中断 **2 小时**,未消费的审计消息不被删。2 小时覆盖 TiDB 故障切换与维护窗口、data_service 出错后修复重发;
    `DataServiceAuditLagHigh` 在删除线的 30% 处响(按保守的 300KB 快照算),值班还有一个多小时处理。
  - 推导:每分区至少放得下「单分区进水速率 × 2 小时」。按[容量模型](../../docs/design/capacity-model-hok-scale.md)的估计,一个 45k 在线的 zone 在峰时:
    快照每秒约 100 份(进出场各一份、平均跨节点一次)× 15KB ≈ 1.5MB/s,分到 3 个分区每分区约 0.5MB/s;流水按每 DAU 每天 1000 条的上沿约 1.25 万条/s ×
    约 200 字节 ≈ 2.5MB/s,分到 6 个分区每分区约 0.42MB/s。取 0.5MB/s × 7200 秒 ≈ 3.6GB,定为 4GiB(约 2.4 小时)。
  - 一套 Kafka 服务多个 zone 时:**按 zone 数等比加审计分区**(每多一个 45k 的 zone,`Kafka.TransactionLogPartitions` 加 6、`Kafka.SnapshotPartitions` 加 3;
    审计 topic 只许加、data_service 启动时原地加,见上面「加分区 = 原地加」),单分区进水不变,本值不用改,盘预算随 A 自动变大。
    不加分区就要把本值按 zone 数等比放大,两种做法的盘一样大,加分区还多了消费并行度。
  - 前提都是估计值,没有实测:拿到压测里的 `data_service_kafka_consumer_message_bytes` 与审计写入速率后,按上式复核;
    快照比 15KB 大得多时,先用 `bin/etc/game_config.yaml` 的 `audit_snapshot` 关掉一个触发点或抽样(只影响审计证据,不影响存盘),再考虑放大本值。
  - 改本值要同步改 `deploy/k8s/data-service-audit-alerts.yaml` 的 `DataServiceAuditLagHigh` 阈值(按单分区删除线的 30% 算,注释里有公式);
    prod-like 与 prod 共用一份告警规则,所以两档取同一个值。

### 账本行(每次 zone-up / all-up / infra-up 打一行)

```text
Kafka disk ledger: brokers=3 rf=3 audit_partitions=9 command_partitions=512 segment_bytes=33554432 broker_retention_bytes=536870912 audit_retention_bytes=4294967296 other_topics_reserve_gib=4 pvc_gib=80 pvc_source=computed required_gib=80 live_sts_gib=none live_pvc_min_gib=none
```

(按仓库当前值手算,未运行。)字段:`pvc_gib` / `pvc_source` = 本次用的盘及其来源(explicit / live / live-pvc / computed);`required_gib` = 公式算出的盘;
`live_sts_gib` / `live_pvc_min_gib` = 线上 StatefulSet 模板 / 各块 PVC 实际容量的最小值(`none` = 没有,DryRun 一律 `none`),`pvc_gib` 在 live 时取两者中小的。

- 线上盘同时读两处:StatefulSet 的 `volumeClaimTemplates`,以及每块 `kafka-data-kafka-<i>` 的实际容量(`status.capacity`;
  还没绑定的 PVC 取它的 `requests`)。StatefulSet 在时按两者中小的算,kafka.yaml 照旧渲染线上模板(模板不可变);
  StatefulSet 不在(扩盘 runbook 第 3 步 `--cascade=orphan` 之后)但 PVC 在时按最小的实际 PVC 算并以它为模板(`pvc_source=live-pvc`)。
  同 namespace 里所有名字匹配的 PVC 都算(含已缩容留下的旧序号 PVC,偏保守)。
- 线上大小只认 `<整数>Gi`;读不出、别的单位、kubectl 失败一律拒绝部署(fail-closed)。DryRun 不查集群,一律按「线上没有」算。

### 扩盘 runbook(StatefulSet 的 volumeClaimTemplates 不可变)

显式 `-KafkaStorageGi N` 与线上不同时脚本拒绝:比线上模板大 = `expand-refused`(附本 runbook),比线上小 = `shrink-refused`(PVC 不能缩);
N 大于最小的实际 PVC = `pvc-not-expanded`(某块盘还没扩到 N:先完成第 2 步并确认 CAPACITY),StatefulSet 在不在都判。

1. `kubectl get sc <StorageClass> -o jsonpath={.allowVolumeExpansion}` 必须是 `true`;不支持扩容的 StorageClass 只能按「Kafka:多 broker」的重建流程换盘。
2. 逐个 broker:`kubectl -n <infra> patch pvc kafka-data-kafka-<i> -p '{"spec":{"resources":{"requests":{"storage":"<N>Gi"}}}}'`,
   `kubectl -n <infra> get pvc kafka-data-kafka-<i>` 确认 CAPACITY 已是 `<N>Gi`;需要文件系统扩容的驱动(状态里有 `FileSystemResizePending`)
   逐个重启 broker(`kubectl -n <infra> delete pod kafka-<i>`,等它 Ready),多 broker 时每重启一个都确认 under-replicated 分区为 0:
   `kubectl -n <infra> exec kafka-0 -c kafka -- /bin/sh -c "KAFKA_HEAP_OPTS='-Xms16m -Xmx64m' /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --describe --under-replicated-partitions"` 输出为空。
3. `kubectl -n <infra> delete statefulset kafka --cascade=orphan`:只删 StatefulSet 对象,Pod 与 PVC 保留,broker 不停。
4. `k8s_deploy.ps1 -Command infra-up … -KafkaStorageGi <N>`(脚本核对 N 不大于最小的实际 PVC,否则 `pvc-not-expanded` 拒绝)。新 StatefulSet 收养原有 Pod 与 PVC;之后
   `kubectl -n <infra> get sts kafka -o jsonpath={.spec.volumeClaimTemplates[0].spec.resources.requests.storage}` 应为 `<N>Gi`。

### kind / 本机

缺省 `-KafkaProfile prod`:kind 上的新集群会申请 80Gi 的 PVC(2026-11-11 审计 topic 定为每分区 4GiB 之前是 40Gi)。local-path 不强制容量,高写入压测可能写满宿主盘。
**本机 / kind 建议显式传 `-KafkaProfile dev`**(PVC 20Gi)。

### 验证(交 Gemini,未运行)

`pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1` 里 Kafka 盘预算的用例(纯函数的缺省值与各判定路径、账本行、kafka 清单的 `storage:`、负向参数)。

## go/db:玩家存盘服务(2026-10-30,docs/design/player-save-direct-commit.md;未编译、未在集群上验证)

scene 通过 gRPC 直接调 go/db,在 TiDB 的 `player_store` 表上提交玩家存档。这是唯一路径,没有开关:存档不进 Redis,也不经 Kafka,没有重试队列和死信。

- **形态**:按 zone 部署(`manifests/go-svc/db.yaml`,每个 zone namespace 2 副本 + 同文件 PDB `db-pdb`),gRPC 服务 `playerstore.PlayerStore`(端口 6000):
  `LoadAndClaim` 认领写权并读出完整存档,`SavePlayer` 提交一次存盘,各是一个事务。scene 经 etcd 前缀 `PlayerStoreNodeService.rpc` 发现本 zone 的实例。
- **调用密钥**:环境变量 `MMORPG_PLAYER_STORE_SECRET_SCENE`(至少 32 字节),来自 Secret `domain-service-secrets` 的 `player-store-scene`(由部署补齐,全集群同值,见 Optional Flags 的 `-ResyncDomainServiceSecrets`),go/db 与 scene 两侧同值,都是 `optional: false`:
  Secret 缺这个键时 Pod 起不来。go/db 只认 scene 这一个调用方,验不过回 `PermissionDenied`(`db_player_store_requests_total{result="denied"}`)。
- **启动门禁**:`ServerConfig.Database.Backend` 必须是 `tidb` 或 `mysql`(缺省 tidb),否则拒启;启动不连任何库,库名清单里只许有地域存档库(A17c),每个存档库第一次用到时才打开并核表(表由部署阶段的 `db-migrate` Job 逐库建)。
- **选库**:认领和实体已没的空行释放调 data_service 的 `GetPlayerRoute` 读 `storage_id`,go/db 不连目录。配置 `DataServiceRpc` 必填,两边都要有 `MMORPG_ROLE_FENCE_SECRET_DB`,缺了拒绝启动。没有路由行或 `storage_id` 为 NULL 一律拒绝,不回落 `home_zone`;`storage_id` 不是地域存档库编号同样拒绝。go/db 不连 Redis。
- **C++ deadline**:`GrpcClient.CallDeadlineMs.PlayerStoreNodeService` = 14000 = `MethodTimeouts` 12s + 2000(SQL 锁等待 10s),部署门禁核对,见「C++ gRPC 客户端 deadline」。
- **失败时的行为**(读代码推断,未实测):
  - `SavePlayer` 回 gRPC 错误就是结果未知:scene 用同样的内容、同一个序号退避重试(0.5s 起,封顶 5s),没有次数上限,进度这期间只在 scene 内存里,日志 `metric=player_store_save_retry`。
    scene 停机时还没落定的玩家,最后一次提交之后的进度会丢,日志 `metric=player_store_shutdown_unsettled` 列出他们。
  - `LoadAndClaim` 结果未知,或认领在途时又记下了没确认的存盘序号(带出去的下限没盖住,规格 §3.1),都会重新认领,合计最多 30 秒,之后进场失败(`metric=player_store_claim_budget_exhausted`,ERROR 文案写明这两种原因)。
  - 认领带存盘序号下限(2026-12-05,规格 §3.1,未编译):scene 为这名玩家发出去却没确认提交的存盘(结果未知之后被拒的、没有回音的空行释放),序号随下一次认领带给 go/db,
    go/db 在认领事务里把写权行的序号抬到不低于它,晚到的旧请求不再落库。scene 日志 `metric=player_store_claim_save_seq_floor`(INFO,全进程第一次和此后每 1000 次一条)只作确认,
    平时不出现,一个节点被误判死、玩家成批回来时会连着出现。`metric=player_store_claim_save_seq_floor_ignored`(ERROR,同样节流)说明带了下限而 go/db 没抬(比 scene 旧):
    不丢数据、不拒进场,但晚到的旧请求仍可能落库;把本 zone 的 go/db 升到带这个字段的版本(发布顺序本来就是 go/db 先于 scene)。
    两个标签另有同名计数(加前缀 `scene_`、后缀 `_total`,scene 的 `/metrics`):`scene_player_store_claim_save_seq_floor_ignored_total` 一涨就报
    `ScenePlayerStoreClaimFloorIgnored`(`player-store-alerts.yaml`,warning);`scene_player_store_claim_save_seq_floor_total` 只进看板。
  - 确定性拒绝(旧持有者、迟到序号、超预算等)的判定表见规格 §4,scene 日志 `metric=stale_owner_write_rejected` / `metric=player_store_save_refused`。
- **指标**:`:9160`(db ConfigMap 的 `MetricsListenAddr`,与 manifest 的 metrics 端口、`prometheus.io/port` 注解三处一致):
  `db_player_store_requests_total{op,result}`(op = `save` / `claim`;result = proto 枚举名,如 `SAVE_PLAYER_COMMITTED`、`SAVE_PLAYER_STALE_OWNER`、`LOAD_AND_CLAIM_CLAIMED`,外加 `denied`、`unavailable`、`unknown_outcome`)、
  `db_player_store_seconds{op}`、`db_player_store_row_bytes{kind}`,以及 `db_placement_store_open_total{result}`、`db_placement_open_stores`、`mmorpg_sql_pool_*{sql_client="db"}`。
- **审计发件箱**(`docs/design/player-audit-outbox.md`,断线重连 R13,2026-11-11~12,未在集群上验证):存盘事务把 scene 交来的流水与快照请求
  同事务写进存档库的 `player_audit_outbox`(快照由 go/db 按提交后的行拼,一份上限 4 MiB);转发循环按 (存档库, 片) 在本地域全部 stable go/db 之间分工
  (etcd 前缀 `PlayerStoreNodeService.rpc/zone/`,跨 zone;canary 不转发),每片取命名锁互斥,投 Kafka(acks=all)之后按主键删,
  消费端按 `tx_id` / `snapshot_guid` 去重。配置是 db ConfigMap 的 `AuditOutbox` 段(见上面「审计 topic 世代号」一条);`Brokers` 为空 = 不转发、只积不投。
  表随 `db-migrate` Job 的基线建在每个存档库里,TiDB 上与 `player_store` 一起预切;基线已经跑过的旧库建不出新表,go/db 第一次打开这个库时核表、缺表拒绝
  (项目未上线,清库重建)。指标 `db_audit_outbox_*`:写入、跳过、投出、失败、最老未投记录的年龄、是否在转发、负责的单位数、循环活性。
- **告警**:仓库不部署 Prometheus,规则手工 apply,抓取前提是 `:9160` 有 ServiceMonitor / PodMonitor,否则规则全部是哑的。go/db 相关的是 `player-placement-alerts.yaml`(打不开落点库)、
  `mysql-connection-alerts.yaml`(连接池与 MySQL 连接上限)、`player-store-alerts.yaml`(存盘失败、被拒与延迟)与 `audit-outbox-alerts.yaml`(审计发件箱)。
- **Redis 不撤**,协调用途照用:`player:{id}:handoff_fence` 只有 `handoff_fence`(跨节点交接的围栏),另有 `owner_epoch`、`location`、已落盘标记 `player:<id>:handoff`(键名只差花括号)。存档不在 Redis 上,Redis 丢数据不丢档。
- **`go/db/cmd/maintenance_phase`**:维护排空的阶段动作,必须带 `-authority-phase`,否则以退出码 2 退出。SQL DSN 默认读环境变量 `MAINTENANCE_PHASE_DSN`(`-dsn-env` 可改,`maintenance_drain.ps1` 传 `MMORPG_SQL_MAINTENANCE_DSN`)。

## 玩家持久 schema 世代(2026-10-30 按新存盘路径改写;未在集群上验证)

设计:`docs/design/mixed-version-persist-field-protection.md` §6、§8(文首注明了哪些已随 Redis 存盘删除)与 `docs/design/player-save-direct-commit.md` §2、§4。
`player_store` 每行带世代 `schema_gen`,世代号由 proto 生成器按 `proto/persist_schema_gen.txt` 发放;判定在 go/db 的提交事务里,不再有 Redis 屏障上的判定,也不再有 warn / enforce 模式。

| 情况 | 结果 | 处置 |
|---|---|---|
| 写方世代高于 go/db 认识的世代 | `SAVE_PLAYER_SCHEMA_TOO_NEW` | scene 退避重试,不丢;把 go/db 升到不低于写方的版本,或把滚动发布走完 |
| 带着数据行,写方世代低于库里的世代 | `SAVE_PLAYER_SCHEMA_REGRESSED` | 拒写,库里不变。合法的 scene 存盘世代取 max(自己的, 加载到的),不会触发;出现说明有写方没把加载到的内容和世代带回来(导入工具、手工改库或代码缺陷):按 scene 日志定位玩家与写方,停掉该写方。这名玩家本次在线进度不落盘(在线时保留实体、退出时不存盘丢弃)。不带行的空行释放不判倒退 |
| 库里世代或 scene 世代高于 go/db 认识的世代 | `LOAD_AND_CLAIM_SCHEMA_TOO_NEW` | 不抬代次,进场失败;把 go/db 升到不低于数据与 scene 世代的版本 |
| 库里世代高于 scene 的世代 | 照常认领(2026-11-12 起) | 不用处置。旧版 scene 原样带回不认识的内容:行里的顶层字段由存盘状态机按行保管,更新版本才有的行不读不写。日志 `metric=player_store_claim_carried`(INFO,全进程第一次和此后每 1000 次一条)只作确认。scene 因此可以回滚,金丝雀 zone 的玩家可以去还没升级的 zone |

- **发布顺序**(每次升世代):go/db 全部 zone → scene(可按 zone 金丝雀)。`player_store` 表结构变了才需要先跑 `cmd/migrate -command up`。顺序错了只会重试 / 进场失败,不丢已提交的数据:2026-11-10 起,go/db 遇到不认识的行种也回 `SCHEMA_TOO_NEW`,见数据覆写审计 r2-ps#11。但窗口期内新 scene 进不了人,在线进度只在 scene 内存里,所以仍要守这个顺序。2026-11-12 起 `zone-up` 在 scene 之前先发本 zone 的 go/db(写者回收 CronJob 跟着提前),staging / prod 恒等它滚完再发 scene,dev 只在 `-WaitReady` 下等。scene 只连本 zone 的 go/db,所以逐 zone 跑 `zone-up` 满足本 zone 内的顺序;但玩家会带着新世代的存档跨 zone,要先把全部 zone 的 go/db 升上去再发任何一个 zone 的 scene,否则已升级 zone 的玩家在别的 zone 升级 go/db 之前进不了那些 zone(不丢数据)。升世代的版本分两步:先对每个 zone 跑 `zone-up -ZoneId <z> -NodeImage <线上版本的节点镜像> -GoSvcTag <本版本 tag>`(显式 `-GoSvcTag` 不跟随 `-NodeImage`,只换 Go 服务),全部滚完再逐 zone 跑 `zone-up -ZoneId <z> -NodeImage <本版本节点镜像>`(`docs/ops/release-checklist.md` §2.1 ⑦)。login 不读玩家存档,不参与。
- **观测**:`db_player_store_requests_total{result=~".*SCHEMA.*"}`,告警 `DbPlayerStoreSchemaMismatch`(`deploy/k8s/player-store-alerts.yaml`,与 `owner-epoch-alerts.yaml` 同法安装)。
  scene 侧同一事件 2026-11-27 起导出为 `scene_persist_schema_regression_rejected_total`(`player_ownership_metrics.cpp`),不另加告警:
  go/db 那条已经报这件事,再加只会报两遍。scene 的计数用来看是哪台 scene,PromQL:
  ```promql
  sum by (namespace, instance) (increase(scene_persist_schema_regression_rejected_total[10m])) > 0
  ```
  具体是哪名玩家、哪个 key 看 scene 日志 `metric=persist_schema_regression`。

## player_locator 会话对账告警(PrometheusRule,手工 apply;2026-10-18 登记,未在集群上 apply 过)

- `deploy/k8s/player-locator-alerts.yaml`:会话对账 leader 与 gate 会话索引(组 `player-locator.session-reconciler`),7 条:`PlayerLocatorReconcilerNoLeader` / `PlayerLocatorReconcilerStalled`(critical,都带 absent 分支)、`PlayerLocatorReconcileRoundsFailing`、`PlayerLocatorLegacySessionWriters`、`PlayerLocatorGateIndexNotReady`、`PlayerLocatorGateIndexAuditRepaired`、`PlayerLocatorDeadGatesPending`(warning);2026-10-31 加一条 `PlayerLocatorSlotSegmentsUncovered`(玩家域按 slot 分片后,有 slot 段长期没人负责)。
- `deploy/k8s/scene-manager-alerts.yaml` 2026-10-31 加组 `scene-manager.scene-member-reconcile`,3 条:`SceneManagerSceneMemberReconcileErrors`、`SceneManagerSceneMemberReconcileRemoving`、`SceneManagerSceneMemberReconcileStalled`(成员集合对账,`docs/design/redis-player-store-cluster.md` §5.10)。2026-12-25 起 `SceneManagerSceneMemberReconcileStalled` 与 `SceneManagerLoadRefreshStalled` 按 `namespace` 判:每个 zone 各选各的领导者,全局求和时一个区停了会被别的区盖住。
  ```bash
  kubectl apply -n observability -f deploy/k8s/player-locator-alerts.yaml
  ```
- 抓取前提:player-locator 的 ConfigMap 有 Prometheus 段(Host 0.0.0.0、Port 9190、Path /metrics,k8s_deploy.ps1 的 player-locator heredoc),manifest 带 prometheus.io 注解与名为 metrics 的 9190 端口,集群里有指向它的 ServiceMonitor / PodMonitor(或按注解抓取的 job)。**ConfigMap 的 Prometheus 段与 manifest 的注解 / 端口必须同批发布,或先发前者**:只有注解、进程没在 9190 监听时,按注解抓取的目标是 down,可能误触通用的 TargetDown 类告警。按 is_leader 过滤的规则用 `namespace`、`pod` 标签匹配,改用按注解抓取时 relabel 必须写出这两个标签。
- 聚合口径:leader 是全服一个(选主锁在共用的会话 Redis 上),规则不按 namespace 分组。Stalled 不按 is_leader 过滤(last_success 启动预置 0,对全体副本取 max,「每一任都失败」时持续为真);GateIndexNotReady / LegacySessionWriters 用短子查询抹平换主空档、for 照旧。理由见告警文件头与设计文档 §9。
- 设计、失败模式与处置见 `docs/design/player-locator-gate-session-index.md` §8、§9;单个玩家卡在 ONLINE 的定向补救见 `docs/ops/release-checklist.md` 附录 F.B-1。

## 挑 gate 回落告警(PrometheusRule,手工 apply;2026-11-05 登记,代码与规则都未编译、未在集群上 apply 过)

login 的三处挑 gate 与 scene_manager 的跨 zone 重定向给候选分档:完全合格的(没停写、没排空、没到自报上限 90%)优先,没有时退到连得上的(排空中或到水位),全部停写才退到全部;退档只计 fallback,不拒绝(设计见 `docs/design/gate-load-balancing-design.md`「满载与停写的 gate」;11-06 排空并入分档,告警随之调整)。

- `deploy/k8s/login-alerts.yaml`(组 `login.gate-pick`),2 条:`LoginGatePickFallbackStale`(critical,reason 为 stale:本 zone 的 gate 全部停写,新登录多半连不上)、`LoginGatePickFallbackDegraded`(warning,reason 为 draining / full / mixed:没有完全合格的 gate,在连得上的里挑;draining 多半是整个 zone 被误标排空,full 是有人没经过区级准入:排队关着、重连豁免或人数上报滞后,2026-11-10 起排队开着时区容量已按 gate 承载封顶)。
- 同文件组 `login.queue-capacity`(2026-11-10 起),1 条:`LoginQueueCapacityLimitedByGates`(warning,for 10m:排队实际用的区容量 `login_queue_capacity` 被本 zone 在接客的 gate 到水位的承载压到区服目录的 `zone_config.capacity`(`login_queue_configured_capacity`)以下,gate 副本不够目录里的容量;每台 20000 到水位 18000,区容量 45000 至少要 3 台)。排队关着时没有这两个 gauge,不响。
- 同文件组 `login.queue-length`(2026-11-20 起),1 条:`LoginQueueFull`(critical,for 5m:本 zone 的登录队列到了 `Queue.MaxQueueLength`,`login_queue_assign_total{outcome="queue_full"}` 持续在涨,新玩家拿不到排位、只收到 30~40 秒后重试的提示)。排队关着时没有这个计数,不响。
- 同文件组 `login.queue-dispatcher`(2026-12-25 起),1 条:`LoginQueueDispatcherNotExactlyOne`(critical,for 2m:本 zone 的排队放行者 `login_queue_dispatcher_is_leader` 不是恰好一个。0 个 = 没人放行,排着的玩家一个都进不来;2 个以上 = 同区副本的锁键或 Redis 配得不一样,会多放)。排队关着时没有这个 gauge,不响。
- 同文件组 `login.role-list`(2026-11-19 起),1 条:`LoginRoleListHomeZoneFallbackSustained`(warning,for 10m:login 返回角色列表时补归属的 `BatchGetPlayerHomeZone` 持续整次失败,只能保留建角时的 zone,合服后的角色会显示旧区;data_service 整个连不上时只有这条看得见)。
- `deploy/k8s/scene-manager-alerts.yaml` 加组 `scene-manager.gate-redirect`,1 条:`SceneManagerGateRedirectFallback`(warning,跨 zone 重定向时目标 zone 没有完全合格的 gate;目标 zone 的 gate 全卡住时由 login 那条 critical 呼人,这条不重复呼)。
  ```bash
  kubectl apply -n observability -f deploy/k8s/login-alerts.yaml
  kubectl apply -n observability -f deploy/k8s/scene-manager-alerts.yaml
  ```
- 抓取前提:login 的 ConfigMap Prometheus 段、Pod 模板的 prometheus.io 注解与 9101 容器端口三处一致(`tools/scripts/tests/login_metrics_contract.tests.ps1` 钉住),集群里有按注解抓取的 job 或指向 9101 的 PodMonitor。login 规则按 `namespace` 聚合(一个 zone 一个 namespace),按注解抓取时 relabel 要写出 `namespace`。scene_manager 的前提同 `scene-manager-alerts.yaml` 文件头。
- 口径:两个计数健康时恒 0,任一次即告警(`for: 0m`);都不预置 0 值序列,所以每条规则带 `unless … offset 10m` 的新序列分支。指标名、reason 取值与规则形状由 `tools/scripts/tests/gate_pick_alerts_contract.tests.ps1` 从源码核对。

## 区服健康汇总与告警(PrometheusRule,手工 apply;2026-11-12 登记,代码与规则都未编译、未在集群上 apply 过)

每个 zone 的网关副本只 watch 本 zone 的 gate / scene,把本 zone 的健康汇总(状态、在线人数、负载档分母)写进 etcd 的 `/mmorpg/zone_health/zone/<zone>/publisher/<实例>`,记录挂在进程租约上;所有网关读这些汇总生成区服列表,不再各自 watch 全服 gate / scene(设计见 `docs/design/gateway-zone-health-publish-20261111.md`,服务器缺口清单第 29 条)。

- **部署要求**:每个有 gate 的 zone 都要部署本 zone 的网关(zone-up 带 `-JavaSvcRegistry`、不带 `-SkipJavaSvc`)。网关 ConfigMap 的 `gateway.home-zone-ids` 由部署脚本写成本 zone(契约测试钉住),不用手配。没有网关的 zone:login 还在时,列表把它显示为开放、不带负载档,下面第一条告警一直响;login 也不在时显示维护。
- `deploy/k8s/gateway-zone-health-alerts.yaml`(组 `gateway.zone-health`),2 条,都是 warning、for 5m:`GatewayZoneHealthUnpublished`(有 zone 的 login 登记着、却没有任何健康汇总:这个 zone 的网关副本都不在或都发布不出去)、`GatewayZoneHealthStale`(某个网关 Pod 超过 60 秒读不到汇总:它回的列表全部是开放、不带负载档)。
  ```bash
  kubectl apply -n observability -f deploy/k8s/gateway-zone-health-alerts.yaml
  ```
- 排查:`etcdctl get --prefix /mmorpg/zone_health/zone/<zone>/` 应有本 zone 每个网关副本各一条;网关日志里 `Zone <id> health published`(状态变化)、`health publisher could not`(读本 zone 或写 etcd 失败)、`health record withdrawn`(超过 15 秒核实不了,主动撤回)、`Zones with a registered login but no health record`(读方列出缺汇总的 zone)。记录解码失败时读方整次读按失败处理,日志 `Failed to parse zone health from key=<键>` 给出坏键,删掉它即可恢复。
- 看板:`gateway_zone_health_publish_total{outcome}`(written / withdrawn / failed)。稳态 written 接近 0:只在状态、分母变化或在线人数漂移满分母 1% 时写。
- 抓取前提:gateway 在独立管理端口 8082 的 `/actuator/prometheus` 上导出,抓取配置附加 `namespace`、`pod` 两个目标 label。指标名与日志原文由 `tools/scripts/tests/gateway_zone_health_alerts_contract.tests.ps1` 从源码核对。

## 区服策略发布与本区角色上限告警(PrometheusRule,手工 apply;2026-11-12 登记,代码与规则都未编译、未在集群上 apply 过)

本 zone 的网关副本把区服目录的容量与「暂停创建新角色」开关发布给本区 login(`ZonePolicyPublisher`),并在设了 `zone_config.role_capacity` 时按本区一共建过的角色数自动关上创角开关(`RoleCapacityGuard`,经本区 login 问 data_service;设计见 `docs/design/zone-full-handling.md` §5、§6)。

- `deploy/k8s/gateway-zone-policy-alerts.yaml`(组 `gateway.zone-policy`),3 条。两条 warning、for 10m:`GatewayZonePolicyPublishFailing`(持续写不进 etcd:login 停在旧策略,手工或自动关上的创角开关都到不了 login)、`GatewayRoleCapacityCheckFailing`(持续问不到本区角色数:到了上限也不会自动关,期间要控制导量就手工 `POST /admin/zones/<id>/create-role/close`)。一条 critical、for 5m:`GatewayNoZoneAcceptsNewCharacters`(有开放的区,却没有一个能建角:新玩家进不来,开放预备好的新区或调高上限后再打开;全服维护不响,确实要全服停止建角时静默它)。
  ```bash
  kubectl apply -n observability -f deploy/k8s/gateway-zone-policy-alerts.yaml
  ```
- 看板:`gateway_zone_role_count{zone}` 与 `gateway_zone_role_capacity{zone}`(只有问过的区有;创角开关关着时不问,前者停在关上那一刻;上限置 0 后后者回 0)。区满之后角色数不会回落,「到了上限」不告警。`gateway_zones_open`、`gateway_zones_accepting_new_players` 每个网关副本都导出,数相同。
- 抓取前提同 `gateway-zone-health-alerts.yaml` 文件头。指标名、outcome 与日志原文由 `tools/scripts/tests/gateway_zone_policy_alerts_contract.tests.ps1` 从源码核对。

## 节点时钟告警(PrometheusRule,手工 apply;2026-11-19 登记,未在集群上 apply 过)

比节点时间(node_exporter 的 `node_time_seconds`)和 Prometheus 的抓取时刻(`timestamp()`),运维说明见 `docs/ops/clock-sync-runbook.md`。

- `deploy/k8s/clock-alerts.yaml`(组 `node.clock`),2 条:`NodeClockOffsetDrifting`(warning,差 1 秒以上、for 15m)、`NodeClockOffsetTooLarge`(critical,差 30 秒以上、for 2m,和服务启动时的拒启门槛相同)。
  ```bash
  kubectl apply -n observability -f deploy/k8s/clock-alerts.yaml
  ```
- 抓取前提:每个节点跑 node_exporter 并被抓取(kube-prometheus 默认就有)。形状、门槛和三种语言启动核对的接线由 `tools/scripts/tests/clock_alerts_contract.tests.ps1` 核对。
- 服务启动核对不需要额外部署:靠 Pod 默认挂载的集群 CA 访问 API server 的 `/version`,不要 RBAC 权限。工作负载关掉 ServiceAccount 令牌挂载、或者出口策略挡住 API server 时,核对只告警跳过。

## 玩家归属与合服映射:只在全局库(2026-10-30;未编译、未测试,待 Gemini 验证)

归属和落点只在目录 `player_route` 一份(按玩家分片),data_service 直接 SQL 读写,提交即完成;合服只写 `zone_merged_into` 一条映射,各服务定时重读。没有 Redis 副本、对账 leader、就绪标记,部署脚本也没有路由开关(设计见 `docs/design/player-route-mapping-durability-proposal.md` §15,合服见 `docs/ops/merge-zone-runbook.md`)。

- **data-service ConfigMap**:`RouteStore` 段只有 `MaxOpenConn`、`MaxIdleConn`、`MergedZoneRefreshSec`,都镜像服务 yaml;`ControlRedis` 段必填(名字读缓存与 GM 回收的落地唤醒都在控制域,地址取控制端点),名字缓存只放可丢弃的数据。
- **告警**:`deploy/k8s/data-service-route-alerts.yaml`,与 `owner-epoch-alerts.yaml` 同法安装,抓取前提写在文件头。`DataServiceRouteReadErrors`、`DataServiceRouteRegisterFailures` 是 critical;合服映射刷新失败四个服务各一条 warning:`DataServiceMergedZoneRefreshFailing`、`MatchMergedZoneRefreshFailing`、`GuildMergedZoneRefreshFailing`、`TradeMergedZoneRefreshFailing`。
  ```bash
  kubectl apply -n observability -f deploy/k8s/data-service-route-alerts.yaml
  ```
- **账号目录告警**(2026-11-12):`deploy/k8s/data-service-account-directory-alerts.yaml`,同法安装,抓取前提同上。六条都是 warning:`DataServiceRoleNameBindFailed`(建角提交之后名字没绑上)、`DataServiceRemovedRoleNameReleaseFailed`(删角之后释放名字或删收尾小表失败)、`DataServiceRoleRemovalResumeStuck`(后台删角收尾持续 15 分钟没做完)、`DataServiceRoleRefHeldForReview`(后台判陈旧标了保留、等人处理的建角 ref)、`DataServiceAccountDeletionOverdue`(2026-11-19,冷静期满超过 24 小时还没删完的注销账号,持续 30 分钟才报,见 `docs/design/account-deletion.md` §4.5)、`DataServiceAccountDirectoryBacklogCountStale`(2026-11-26,前两条按的积压计数超过 5 分钟没数成并持续 15 分钟:那两个 gauge 一注册就是 0、数不成时停在旧值,这段时间里它们不响不代表没有积压;维护排空超过 20 分钟时保留 ref 那一支会响,属预期)。处置写在各条 description 里,核账见 `docs/ops/mysql-backup-pitr-runbook.md` §4.1a。指标名与日志原文由 `tools/scripts/tests/data_service_account_directory_alerts_contract.tests.ps1` 从源码核对。
  ```bash
  kubectl apply -n observability -f deploy/k8s/data-service-account-directory-alerts.yaml
  ```
- **合服权限**:合服工具 `tools/merge_zone` 用操作员身份,`zone_merged_into` 的写权限在 `deploy/sql/authority_operator_role.sql`,这张表只在目录第 0 片,`-route-db-dsn` 指那里。真写提交之后还要把映射发布进 etcd 副本 `/mmorpg/merged_zone_copy/<第 0 片库名>`,`-etcd-hosts` 指 infra namespace 的 etcd(先 port-forward;[设计](../../docs/design/merged-zone-etcd-copy.md))。match 读合服映射走 `GetMergedZones`,不连目录。

### route-tool 入口(`tools/scripts/k8s_route_tool.ps1`)

- route-tool 有三个子命令:`tidb-prepare`(路由表预切 Region,MySQL 上跳过)、`freeze` / `unfreeze`(经正式维护原件与票据冻结或解冻映射写者)。
  连库的账号、口令与地址不取 ConfigMap,只取子命令的控制身份(`docs/design/workload-secrets-via-k8s-secret.md` §4.2):`tidb-prepare` 用 schema 身份
  `MMORPG_SQL_SCHEMA_DSN`(真执行另核 `MMORPG_SQL_SCHEMA_PRINCIPAL`),`freeze` / `unfreeze` 用维护身份 `MMORPG_SQL_MAINTENANCE_DSN`
  (另核 `MMORPG_SQL_OPERATOR_PRINCIPAL`、`MMORPG_SQL_PHYSICAL_AUTHORITY_SHA256`)。
- 本脚本只以一次性 Job 跑 `tidb-prepare`,不 `kubectl exec` 进在役 Pod;要先设 `MMORPG_SQL_K8S_BOOT_CATALOG`(与 `k8s_deploy.ps1` 同一份 SQL boot 目录),
  脚本取 `<namespace>/data-service` 条目的 `schemaPermissionSecret` 填进清单(那份 Secret 要有 `dsn` 与 `principal` 两个键,开服手册 §1),取不到就退出码 2、什么都不建:
  ```powershell
  # 预览清单(不调 kubectl、不建报告目录)
  pwsh -NoProfile -Command "& ./tools/scripts/k8s_route_tool.ps1 -ZoneName <zone> -RouteToolArgs @('tidb-prepare', '-zones=1,2') -Image <data-service 镜像> -DryRun"
  # 真跑(镜像缺省取在役 statefulset/data-service 的;kind 上务必带 -KubeContext kind-mmorpg)
  pwsh -NoProfile -Command "& ./tools/scripts/k8s_route_tool.ps1 -ZoneName <zone> -RouteToolArgs @('tidb-prepare', '-zones=1,2', '-dry-run=false') -KubeContext <ctx>"
  ```
  子命令参数里有 `-` 开头的项时用 `-Command` 形式传数组:`pwsh -File` 下 `tidb-prepare,-zones=1` 是一个字符串,脚本会拒绝(退出码 2),不替你切分。
- `freeze` / `unfreeze` 本脚本直接拒绝(退出码 2):维护身份与维护原件、票据都不进集群,和 `maintenance_drain.ps1` 的 freeze / release 阶段一样在运维机上跑
  `data_service -f <data_service.yaml> -route-tool freeze …`(参数见 `go/data_service/internal/routetoolcli/cli.go` 的 usage)。
- 渲染 `deploy/k8s/manifests/go-svc/data-service-route-tool.yaml`:同镜像、同 ConfigMap(`go-svc-data-service-config`,只用库名、后端、映射与分片),
  args = `-f /app/etc/data_service.yaml -route-tool <子命令与参数>`,资源单独设(requests 200m / 256Mi,limits 1 核 / 2Gi),
  `backoffLimit: 0`、`restartPolicy: Never`(不自动重试,重跑由人看过输出再定),`activeDeadlineSeconds` = `-TimeoutSeconds`(缺省 2400,
  要大于子命令自己的 `-timeout` 加启动开销),`ttlSecondsAfterFinished` 一天。Job 名 `data-service-route-tool-<运行号>`,每次新名字,不删上一次的。
- 只读前置:zone namespace 存在;schema 身份的 Secret 在这个 namespace 里、有 `dsn` 与 `principal` 两个键(只读键名,缺了以 2 退出、
  什么都不建;不查的话 Pod 会停在 `CreateContainerConfigError`,要等到 deadline 才判失败);**全部 namespace** 里没有在途的 route-tool Job
  (同一个全局库只许一个在跑,有就拒绝)。
- 结果:报告目录(缺省 `run/route-tool/<zone>-<运行号>/`,不入库)里有 `manifest.yaml`、`stdout.txt`(route-tool 的一行统计)、`stderr.txt`
  (明细与日志;容器里 sh 包了一层,stdout 先落 emptyDir、进程退出后夹在带运行号的标记行之间打印,脚本按标记切回两份)、`summary.txt`。
- 退出码:route-tool 容器的退出码原样返回 —— 0 完成 / 2 失败;脚本自己失败(参数、kubectl、
  已有在途 Job、等不到终态、OOMKilled 137 等其它退出码)一律 2,`summary.txt` 写明是哪一种。等不到终态时 Job 可能还在跑,不要立刻再起一次。
- 口令不进输出:脚本不读 ConfigMap 的内容,Secret 只读键名(`kubectl get secret -o go-template` 只输出键,值不出 kubectl),清单里只有它们的名字;
  DryRun 与 `summary.txt` 都写明用的是哪份 schema 身份 Secret(`schema_secret`)。所以跑脚本的身份要能 `get` 这份 Secret。
- 包装入口:`dev_tools.ps1 -Command k8s-route-tool`。

### 共享 Redis 的启动参数

- 2026-10-19 起显式 `--enable-debug-command no`(`manifests/infra/redis.yaml` 两条 exec、
  `deploy/docker-compose.yml`):改了 redis.yaml 的 Pod 模板,**下一次 `infra-up` 要 `-ConfirmRedisCoreRestart`**(重启 redis-0,放维护窗口)。
