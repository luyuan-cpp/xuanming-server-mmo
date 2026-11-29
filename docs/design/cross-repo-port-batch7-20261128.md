# 跨仓库方案对比与第七批双向移植设计（Batch 7 — 2026-11-28）

> 关联前序批次：`docs/design/cross-repo-port-comparison-20261123.md`（Batch 1–3）、`cross-repo-port-batch4-20261127.md`（Batch 4）、`cross-repo-port-batch5-20261127.md`（Batch 5）、`cross-repo-port-batch6-20261127.md`（Batch 6）。
> 对比双方：`D:\luyuan\xuanming-server`（Pandora Go/Kratos/UE DS）与 `D:\luyuan\xuanming-server-mmo-cpp`（MMORPG C++/go-zero）。

---

## 1. 需求分析

在前六批完成核心基础设施（建连熔断器、双时钟自栅栏、低基数连接池指标、严格 TLS、优雅停机、Schema 校验、`ctxdetach`）落地后，深入审计两仓真实业务调用链，仍存在 6 处高价值生产防线尚未闭环：

### 方向一：`xuanming-server-mmo-cpp` → `xuanming-server`（B29–B31）

1. **B29 — 全量可构建 SQL 服务 MySQL 建连熔断覆盖（12 服务 / 13 处调用点）**：此前 `xuanming-server` 仅 `login` 与 `auction` 分片模式启用了 `mysqlx` 建连三态熔断，其余 12 个可构建 SQL 服务（`player`、`battle_result`、`auction` 单库回落、`inventory` 交易库+背包库、`leaderboard`、`owner`、`push` 持久收件箱、`chat`、`friend`、`guild`、`mail`、`mission`）仍直接调用裸 `mysqlx.MustNewClient`，单库故障时会在拨号/连接池排队上持续放大雪崩。
2. **B30 — `writerlease` 与 `etcdleader` 双时钟（单调钟 + `Round(0)` 墙钟）VM 挂起自栅栏加固**：
   - `pkg/dsauthfence/writerlease` 虽具备服务端 `RemainingTTL` 证明与本地过期检查，但此前仅依赖纯单调时钟 `time.Since(processStart)`；Linux/Windows 发生 VM 挂起、宿主机休眠或容器 freeze 时 `CLOCK_MONOTONIC` 停走，恢复后的首笔 `Current()` 仍可能返回陈旧 `held=true`。
   - `pkg/leader/etcdleader`（`matchmaker` 单写者撮合循环）此前仅等待 `<-session.Done()`，既受 `clientv3` keepalive 滞后影响，又缺乏 `TimeToLive` 服务端实证与双时钟自栅栏。
3. **B31 — `DB_ALLOWED_DATABASES` 逻辑库名白名单启动护栏（源自 `mmo-cpp/go/db/internal/dbguard/allowlist.go`）**：`xuanming-server/pkg/mysqlx` 缺少部署面数据库白名单校验，若 K8s ConfigMap/模板渲染将错分片或测试库 DSN 注入生产 Deployment，服务会在 `Ping` 通过后静默写入错误库。

### 方向二：`xuanming-server` → `xuanming-server-mmo-cpp`（A24–A26）

4. **A24 — `shared/dbguard` 补齐 `AssertStrictModeStartup` 与 `ReportPending`/`ReportDeleted` 并接入生产路径**：`mmo-cpp/go/shared/dbguard` 缺少启动期便捷 5s 严格模式探测函数，也未导出多表保留期清理统一上报接口（`mmorpg_db_retention_pending_rows` / `mmorpg_db_retention_deleted_rows_total`），导致 `friend`、`mail`、`player_inbox`、`scene_manager` 未在建连后断言 `STRICT_TRANS_TABLES` 且跨服务清理指标口径未对齐。
5. **A25 — `shared/leader` 接入双时钟本地自过期 `IsLeader()`/`Token()` 与无撕裂 `Health()`/`Degraded()`（源自 `xuanming-server/pkg/dsauthfence/writerlease`）**：`mmo-cpp/go/shared/leader` 此前 `IsLeader()` 仅读原子布尔值、心跳续期失败仅查单调 `time.Since(lastOK)`，进程长暂停或 VM 挂起恢复后需等待心跳 goroutine 唤醒才会退位；且竞选/续期持续失败无结构化健康快照，运维探针无法区分“健康热备”与“长期无主降级”。
6. **A26 — 异步脱离 goroutine OTel Trace 保留（`ctxdetach.Detach` 推广至 `scene_manager` 与 `match` 热路径）**：`scene_manager` 的 `dispatchReleasePlayer`（`EnterScene` 跨节点交接第 7b 步）与 `dispatchSessionEndedRelease`（`LeaveScene` 清理），以及 `match` 的 `claimImmediately`（单人档入队即刻成局）均用 `context.Background()` 派生异步任务，虽防止父请求取消打断后台动作，却彻底截断了 OTel 分布式链路追踪。

---

## 2. 设计分析

- **B29（`xuanming-server/pkg/mysqlx` + 12 服务）**：
  - 在 `pkg/mysqlx/connect_gate.go` 新增常量 `DefaultConnectBreakerFailureThreshold = 5`、`DefaultConnectBreakerOpenDuration = 10 * time.Second` 及 `MustNewClientWithCircuitBreaker(c, threshold, openDuration)`（非正入参自动回落默认值，失败 panic 保持既有 `MustNewClient` 启动语义）。
  - 12 个可构建服务全部 13 处调用点统一切换至 `MustNewClientWithCircuitBreaker`；保留原 `MustNewClient` 签名不破坏外部调用方与工具测试；`data_service` 因上游 `proto2mysql@v0.0.28` 失效暂跳过。
- **B30（`pkg/dsauthfence/writerlease` + `pkg/leader/etcdleader`）**：
  - `writerlease.holdState` 新增 `validUntilWallUnixNano atomic.Int64`，`Lease` 增加可选实例级测试时钟字段 `monoNow`/`wallNow`（零全局可变状态，`-race` 安全）；`applyTTLProofDual` 在发出 `RemainingTTL` 前同时锚定单调与 `Round(0)` 墙钟，`Current()` 与 `deadlinePassed()` 任一口径超期即置 `selfFenced = true` 永不复活；保留原 `applyTTLProof` 签名兼容既有内部单测。
  - `etcdleader` 引入 `leaseProber` 接口与自包含 `leaseGuard`（安全余量 `min(3s, ttl/3)`，双时钟截止 + 周期 `TimeToLive` 实证），`campaignAndServe` 当选后先做首次 proof 再启动 `run(leaderCtx)`，运行期由 `monitorLease` 同时监听 `session.Done()` 与双时钟截止；瞬时探测失败只要仍在本地安全截止内允许下一拍重试，越界或 `RemainingTTL <= margin` 立刻取消 `leaderCtx`。
- **B31（`xuanming-server/pkg/mysqlx/allowlist.go`）**：
  - 移植 `AllowlistSpec` / `Allowlist` / `AssertDatabaseAllowlist` / `WithAllowedDatabases`，解析严格遵循 `env > file > inline` 短路覆盖（绝不合并），库名大小写精确匹配。
  - 在 `mysqlx.NewClientWithOptions` 的 `PingContext` 成功后自动调用 `checkStartupAllowlist`：若 Deployment 设置了 `DB_ALLOWED_DATABASES`（或显式传入 `WithAllowedDatabases`），立即查询 `SELECT DATABASE()` 校验期望库名与白名单，失败即关闭连接池并拒启；未设置时零额外查询，完全向后兼容。
- **A24（`mmo-cpp/go/shared/dbguard` + `friend` / `mail` / `player_inbox` / `scene_manager`）**：
  - 在 `shared/dbguard/dbguard.go` 增加 `AssertStrictModeStartup(db *sql.DB) error`（5s 有界探测）；在 `shared/dbguard/sweep.go` 增加 `ReportPending` 与 `ReportDeleted`（统一注册并更新 `mmorpg_db_retention_pending_rows`、`mmorpg_db_retention_deleted_rows_total`，英文结构化日志）。
  - 启动期在 `friend/internal/svc/servicecontext.go:openMySQL`、`player_inbox/internal/svc/servicecontext.go:openMySQL` 与 `scene_manager/internal/svc/servicecontext.go:initOwnerAuthority` 接入严格模式断言。
  - 保留期清理在 `friend/internal/logic/sweep.go`（`friend_request`、`friend_capacity`）与 `mail/internal/maintenance/sweep.go`（`personal_mail`、`system_mail`、`player_system_mail_state`，同时改用 `dbguard.SweepCutoffMs` 替换 `time.Duration(days)*24*time.Hour` 纳秒乘法防溢出，并加 `clampInt64` 防止 `uint64→int64` 溢出）接入统一指标上报。
- **A25（`mmo-cpp/go/shared/leader`）**：
  - 用 `active atomic.Pointer[termState]` 原子发布 `token + validUntilMono + validUntilWall + selfFenced`，消除 `IsLeader()` 与 `Token()` 跨任期 ABA 混读。
  - 本地自栅栏窗口 `localHoldWindow() = ttl - min(2s, ttl/8)`（严格小于 `ttl` 且大于 `2*ttl/3`），既不破坏心跳对单次瞬时抖动的容忍（`FenceAfter = 2*interval`），又保证 VM 挂起/长暂停恢复后的首次 `IsLeader()` / `Token()` 立即就地自栅栏并返回 `false` / `""`。
  - 心跳续期报错判定改取 `max(monoSince, wallSince) >= fenceAfter`，并新增 `Health() HealthSnapshot`、`Degraded() bool` 与无撕裂 `atomicTally`（CAS 替换不可变 `{count, reason}`），连续失败达 `DefaultEscalateAfter=15` 输出升级日志。
- **A26（`mmo-cpp/go/scene_manager` + `go/match`）**：
  - `scene_manager/internal/logic/scene_node_client.go` 的 `dispatchReleasePlayer` 与 `dispatchSessionEndedRelease` 接收调用方 `parentCtx` 并使用 `tracing.Detach(parentCtx)` 构造后台重试/单发上下文及带上下文日志；同步更新 `enterscenelogic.go`、`leavescenelogic.go` 及两处测试桩。
  - `match/internal/logic/global_pool_matcher.go` 的 `claimImmediately` 接收 `parentCtx` 并经 `ctxdetach.Detach(parentCtx)` 派生 `immediateClaimBudget` 超时上下文，同步更新唯一调用点 `global_match.go:135`。

---

## 3. 思想分析

1. **双时钟防御边界互补（单调钟 × 去单调墙钟）**：单调时钟防 NTP 回拨延长租期，去单调墙钟（`time.Now().Round(0)`）防 VM 挂起/容器 freeze 冻结 `CLOCK_MONOTONIC`；两者取更保守者（任一超期即自栅栏）才能同时覆盖虚拟化与时钟同步两类真实生产故障。
2. **原子快照消除读撕裂与 ABA**：无论是 `writerlease`/`shared/leader` 的任期状态还是健康错误计数，都用不可变值 + `atomic.Pointer` 一次发布/读取，避免高并发/CPU 超订下的跨字段撕裂或旧 token 混读。
3. **防御默认生效、零侵入下沉基础设施**：`DB_ALLOWED_DATABASES` 白名单下沉到 `mysqlx.NewClientWithOptions`、建连熔断下沉到全量服务入口、`AssertStrictModeStartup` 下沉到各服务 `openMySQL`，避免业务代码散落重复样板；同时保持零新增外部 Go 依赖。

---

## 4. 漏洞分析与规避

| 潜在风险 | 规避措施 |
|---|---|
| `shared/leader` 本地窗口设得过短导致单次 Redis 瞬时抖动被误自栅栏 | 窗口精确取 `ttl - min(2s, ttl/8)`（严格位于 `(2*ttl/3, ttl)` 区间），保留 `FenceAfter` 的单次抖动容忍，并通过原有全部 `leader_test.go` 用例验证 |
| `writerlease` 测试依赖 `state.validUntilUnixNano` 与旧 `applyTTLProof` 签名 | 保留原字段与方法签名，新增 `validUntilWallUnixNano` 与 `applyTTLProofDual`，100% 兼容既有测试 |
| `mail/internal/maintenance/sweep.go` 的 `SweepStats` 字段为 `uint64`，强转 `int64` 在极端异常值下可能变负 | 增加 `clampInt64` 封顶 `math.MaxInt64`，且用 `dbguard.SweepCutoffMs` 规避 `time.Duration` 纳秒溢出 |
| `mmo-cpp` 任意新增日志含中文会触发 `check_log_text_english.py` 门禁失败 | `shared/dbguard`、`shared/leader` 及所有改动日志全部使用英文，实测脚本输出 0 违规 |
| `xuanming-server/go.work` 受上游已下架 `proto2mysql@v0.0.28` 阻断 | 沿用临时排除 `data_service` 的 `scratch/pandora.work` 与 `-tags=http2legacy`（Go 1.27.2 兼容）验证，不改动仓库 `go.work`/`go.mod` |

---

## 5. 步骤分析与执行记录

1. **B29**：扩展 `xuanming-server/pkg/mysqlx/connect_gate.go` 与 `connect_gate_test.go`；完成 12 个可构建服务 13 处调用点切换。
2. **B30**：加固 `xuanming-server/pkg/dsauthfence/writerlease/writerlease.go`（+双时钟测试）与 `pkg/leader/etcdleader/etcdleader.go`（+新建 `etcdleader_test.go`）。
3. **B31**：新增 `xuanming-server/pkg/mysqlx/allowlist.go` 与 `allowlist_test.go`，接入 `mysqlx.NewClientWithOptions`。
4. **A24**：扩展 `mmo-cpp/go/shared/dbguard/{dbguard.go,sweep.go,dbguard_test.go}`，接入 `friend`、`player_inbox`、`scene_manager` 启动严格模式断言及 `friend`/`mail` 保留期清理统一指标。
5. **A25**：升级 `mmo-cpp/go/shared/leader/leader.go` 并新增 `health_fence_test.go`。
6. **A26**：改造 `mmo-cpp/go/scene_manager/internal/logic/{scene_node_client.go,enterscenelogic.go,leavescenelogic.go}`（及测试桩）与 `go/match/internal/logic/{global_pool_matcher.go,global_match.go}` 保留 OTel Trace。

### 实测验证结果

- **`xuanming-server`**（`GOWORK=<scratch/pandora.work>`，`-tags=http2legacy`）：
  - `go test -tags=http2legacy -count=1 ./mysqlx/...` → **PASS**（`0.072s`）
  - `go test -tags=http2legacy -count=1 ./...`（`pkg/dsauthfence` 含 `writerlease`）→ **PASS**（`19.629s`）
  - `go test -tags=http2legacy -count=1 ./...`（`pkg/leader/etcdleader`）→ **PASS**（`0.295s`）
  - 14 个服务 `go build -tags=http2legacy ./...`（`player`、`battle_result`、`matchmaker`、`auction`、`inventory`、`hub_allocator`、`leaderboard`、`owner`、`push`、`chat`、`friend`、`guild`、`mail`、`mission`）→ **14/14 BUILD OK**
- **`xuanming-server-mmo-cpp`**（清除 `GOWORK`）：
  - `go test -count=1 ./dbguard/... ./leader/... ./tracing/ctxdetach/...` → **PASS**（`dbguard 0.056s`, `leader 11.065s`）
  - `go/friend`：`go test -count=1 ./internal/logic/... ./internal/svc/...` + `go build ./...` → **PASS**
  - `go/mail`：`go test -count=1 ./internal/maintenance/...` + `go build ./...` → **PASS**（`0.049s`）
  - `go/player_inbox`：`go test -count=1 ./internal/svc/...` + `go build ./...` → **PASS**（`0.147s`）
  - `go/scene_manager`：`go test -count=1 ./internal/svc/...` + `go test -count=1 -run 'TestDispatchReleasePlayer|TestLeaveScene_.*Release' ./internal/logic/...` + `go build ./...` → **PASS**
  - `go/match`：`go test -count=1 ./internal/logic/...` + `go build ./...` → **PASS**（`0.680s`）
  - `python tools/scripts/check_log_text_english.py` → **`log text check passed: no CJK literals in log/console calls`**

---

## 6. Java 独立版对账说明（`xuanming-server-mmo`）

本批改动全部属于 Go 服务端内部可靠性、连接池自保护、租约双时钟自栅栏与 OTel Trace 上下文传播增强，**未修改任何客户端/跨服 Proto 协议、Redis Key 结构、Kafka 消息格式或数据库表结构**；Java 21 服务端（`xuanming-server-mmo`）无需同步协议变更，可在后续运维对齐中按需复用同口径 Prometheus 指标名（`mmorpg_db_retention_pending_rows` / `mmorpg_db_retention_deleted_rows_total`）与 `STRICT_TRANS_TABLES` 启动断言。
