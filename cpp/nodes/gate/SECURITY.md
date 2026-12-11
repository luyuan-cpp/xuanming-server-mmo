# gate 节点安全开关(运维必读)

本文只讲 **cpp/nodes/gate** 这一个进程的安全相关配置项。实现见
`cpp/nodes/gate/gate_security.h`,回归测试见
`cpp/nodes/gate/tests/gate_security_test.cpp`。

## 1. `GATE_RUN_MODE` —— 运行模式(唯一的 dev/prod 判据)

| 取值 | 含义 |
| --- | --- |
| 不设置 | **prod**(默认值就是安全的那一侧) |
| `prod` / `production` / `release` / `live` | 生产 |
| `dev` / `development` / `local` | 开发 |
| `test` / `testing` | 测试 |
| 其他任何值 | 按 **prod** 处理,并在启动时打一条 WARN |

大小写不敏感,前后空白会被去掉。

在此之前 gate **没有任何** dev/prod 判别:`gate_token_secret` 为空就直接把
每条客户端连接标成"已验证"。生产上只要 `GateTokenSecret` 忘配、或 ConfigMap
挂载失败读成空字符串,令牌校验整条链路就静默失效,而日志里一条异常都没有。

现在的行为:

| `GateTokenSecret` | `GATE_RUN_MODE` | 结果 |
| --- | --- | --- |
| 非空 | 任意 | 正常做 HMAC 令牌校验 |
| 空 / 纯空白 | `dev` / `test` | 放行,但启动时和首条连接各打一条 `SECURITY WARNING` |
| 空 / 纯空白 | `prod`(含未设置) | **拒绝启动**(`LOG_FATAL` -> abort);即使绕过启动门禁,连接层也会当场 `forceClose` |

> 本地开发:`bin/etc/base_deploy_config.yaml` 里 `GateTokenSecret` 本来就是
> 非空的占位串,所以默认路径不受影响。只有把它显式清空的场景才需要同时设
> `GATE_RUN_MODE=dev`。

## 2. `GATE_GM_ADMIN_SECRET` —— GM 面调用方鉴权(必配,否则 GM 停机不可用)

`Gate.GmGracefulShutdown` 会把本 gate 上**所有**在线会话 `forceClose` 再排队
停机。旧实现收到请求即执行,唯一的"身份"是请求体里自报的 `operator` 明文字符串
—— 任何能连到本节点 RPC 端口的进程都能停服。

现在必须带 HMAC-SHA256 签名。**未配置 `GATE_GM_ADMIN_SECRET` 时一律拒绝**,
没有"开发模式免签"的口子(开发环境停 gate 用 Ctrl+C / SIGTERM 即可)。

### 签名寄生在 `operator` 字段里(为什么不加 proto 字段)

`GmGracefulShutdownRequest` 只有 `operator` / `reason` 两个字段
(`proto/common/base/gm_admin.proto`),而这条 RPC 走节点间 muduo RPC0 通道(`RpcChannel`,
`cpp/libs/engine/core/network/rpc_channel.h`):handler 拿到的 `controller` 是每次派发在栈上构造的
`RpcController`(只携带本次调用所在的连接),`done` 非空、可经 `RpcDoneCallback::Adopt` 接管延后完成;
两者都不承载调用方身份,信封 `GameRpcMessage` 也只有类型 / 调用号 / 消息号 / 载荷,
**没有任何 metadata 边信道**。改 proto 要连带重生成 C++/Go/Java 三侧产物,
不在本次可验证范围内,因此签名放进 `operator`:

```
operator = "<操作人>|<unix 秒>|<nonce>|<hmac-sha256 hex 小写>"
```

被签名的 canonical 串(字段间 `\n`,一段都不能省):

```
Gate.GmGracefulShutdown\n<目标 node_id>\n<操作人>\n<unix 秒原文>\n<nonce>\n<reason>
```

约束:

* `<目标 node_id>` 是要停的那个 gate 的节点号,**十进制、无前导零**(验证方固定
  用 `std::to_string(gNode->GetNodeId())` 生成)。node_id 在 gate 启动 banner 和
  `[gate_version]` 行里都有;
* 操作人名 1..64 字节,**不得含 `|`**;
* 时间戳必须是纯十进制数字,**原文**参与签名(不做解析后再格式化);
* nonce 1..128 字节,窗口内不可复用;
* 签名 64 位小写 hex;
* method / node_id / reason 都进 canonical 串 —— 分别防止把 Scene 那条 GM RPC
  的签名搬来调 Gate、把给 gate-17 的签名重放给 gate-18、以及中间人改写审计理由。

### 时间窗与重放

* 允许时钟偏差默认 300s,可用 `GATE_GM_AUTH_SKEW_SECONDS` 调整,**钳制**在
  `[30, 900]`;
* nonce 在 `2 × skew` 秒内去重,进程内表上限 1024 条,满则拒;去重表**不跨
  节点**,跨节点重放由 canonical 串里的 node_id 挡住;
* 校验顺序是**先验签名、后登记 nonce** —— 反过来的话未认证的进程能用垃圾
  nonce 灌满去重表,把合法 GM 请求挤掉,鉴权本身变成 DoS 面。

### 签一条请求(bash + openssl)

```bash
SECRET="$GATE_GM_ADMIN_SECRET"
NODE_ID="17"                 # 目标 gate 的 node_id
OP="gm_alice"
TS="$(date +%s)"
NONCE="$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')"
REASON="maintenance"

CANON=$(printf 'Gate.GmGracefulShutdown\n%s\n%s\n%s\n%s\n%s' \
        "$NODE_ID" "$OP" "$TS" "$NONCE" "$REASON")
SIG=$(printf '%s' "$CANON" | openssl dgst -sha256 -hmac "$SECRET" -hex | awk '{print $NF}')

echo "operator=${OP}|${TS}|${NONCE}|${SIG}"
echo "reason=${REASON}"
```

> `printf` 用 `%s` 拼而不是 `echo`:`echo` 会多加一个尾随换行,canonical 串
> 差一个字节签名就对不上。

拒绝时节点打一条 `GM graceful shutdown REJECTED, reason=<原因>` 的 `LOG_ERROR`,并以
`RPC_ERROR(HANDLER_FAILED)` 回给调用方(2026-10-15 起;线上只带错误码,不回拒绝原因,不给探测者提示)。可能的 `reason`:
`secret_not_configured` / `malformed_envelope` / `timestamp_out_of_window` /
`signature_mismatch` / `replayed_nonce`。

### 应答语义:必须带非 0 调用 id(2026-10 RpcChannel 改造起)

节点间 RPC0 的信封 `GameRpcMessage` 有调用号 `id`(字段 6,见 `docs/design/muduo-rpc-channel.md` §4.1),
是否回包由**调用方**按次声明,不再由响应内容决定:

- `id != 0`:服务端恰好回一帧。handler 同步返回后框架立即回 `RESPONSE`(同 `id`、同 `message_id`),
  **`affected_count` 为 0 也回包**(鉴权通过但没有在线会话 / 玩家时为 0);鉴权被拒回 `RPC_ERROR(HANDLER_FAILED)`。
- `id == 0`:单向调用,服务端**永不回包**。

所以外部 GM 停机工具调用 `Gate.GmGracefulShutdown` 与 `SceneScene.GmGracefulShutdown`(scene 侧的 proto
服务名是 `SceneScene`;canonical 串里的 method 名见下一节)时,**必须带非 0 的调用 id 才能收到应答**,
并按 `id` 认领回包。鉴权被拒(`RPC_ERROR`,error = `HANDLER_FAILED`)与"确实没有可关闭的对象"
(`RESPONSE`,`affected_count == 0`)在应答上可以直接区分;拒绝的具体原因看节点日志里的 `REJECTED` 行。两条 handler 都不接管 `done`,回包先于排队的停机动作发出。
仓库内没有这条 RPC 的发送方,上述约定由外部工具自行遵守。

### scene 节点用同一套机制,但 method 名不同

`Scene.GmGracefulShutdown`(`cpp/nodes/scene/handler/rpc/scene_admin_handler.cpp`)
走的是引擎核心层同一份 `cpp/libs/engine/core/security/gm_security.h`（`gate_security.h` 通过 `using` 别名再导出）、同一个 `GATE_GM_ADMIN_SECRET`、同一套信封与时间
窗。**唯一的差别是 canonical 串第一行的 method 名**:

```
Scene.GmGracefulShutdown\n<目标 node_id>\n<操作人>\n<unix 秒原文>\n<nonce>\n<reason>
```

拿 `Gate.GmGracefulShutdown` 签出来的串去调 scene 会得到 `signature_mismatch`
—— 这是刻意的,method 进 canonical 串就是为了防止两条 GM RPC 的签名互相搬运。
上面那段 bash 配方把第一行换成 `Scene.GmGracefulShutdown`、`NODE_ID` 换成目标
scene 的节点号即可。

> 历史:鉴权原语、本文档与单测在做 gate 那一侧时就已经按"两条 RPC 都要签"设计
> (单测里就有 `Scene.GmGracefulShutdown` 的跨方法重放用例),但 scene 侧的接线
> 当时漏了 —— 在补上之前,任何能连到 scene RPC 端口的进程都能停掉持有玩家权威
> 数据的场景节点。

## 3. GM 客户端指令闸 —— `GATE_RUN_MODE` / `SCENE_RUN_MODE` / `MATCH_RUN_MODE`(默认关闭)

有九条 **GM 指令挂在客户端协议服务上**,也就是说它们和 `GetBag`、`MoveStart`
走的是同一条路径、同一个端口、同一份会话:

| message_id | RPC | 被滥用的后果 |
| --- | --- | --- |
| 37 | `SceneCurrencyClientPlayer.GmAddCurrency` | 自己给自己加任意货币 |
| 49 | `SceneCurrencyClientPlayer.GmDeductCurrency` | 扣任意货币 |
| 94 / 95 | `SceneCurrencyClientPlayer.GmBlock/UnblockCurrency` | 自己解除货币封禁 |
| 175 | `SceneAttributeClientPlayer.GmSetPlayerLevel` | 一秒满级(上限 85) |
| 187 | `ScenePetClientPlayer.GmGrantPet` | 自己发任意宝宝 |
| 247 | `SceneBagClientPlayer.GmGrantItem` | 自己发任意物品 / 装备(单次至多 99 个;装备照常掷随机属性) |
| 432 | `SceneAfkPassClientPlayer.GmSetAfkPass` | 自己设挂机月卡剩余时长(本表 2026-12-11 补登;闸内清单早已收录) |
| 生成器发号 | `MatchService.GmAdvanceTournamentStage` | 把《群仙问道赛》全服赛季推进到下一阶段(2026-12-11,冒烟与联调用) |

前六条在 2026-09-18 收口之前**没有任何鉴权** —— 会话过了令牌校验之后,普通玩家发一个包就能
执行。聚宝斋要用人民币寄售(`docs/design/jubaozhai-market.md` §12 P0-a),这条口子
等于把印钞机接到交易所上,是上线阻塞级漏洞。第七条 `GmGrantItem`(2026-10-07,
`docs/design/equipment-attributes.md` §4.6)落地时就登记在闸内,从未裸奔过;之后的 `GmSetAfkPass`、
`GmAdvanceTournamentStage` 同样落地即登记。`GmAdvanceTournamentStage` 不在 scene 上,落在 match(Go):
它动的是全服赛季,一次调用影响所有报名战队,线上绝不能开(设计见 `docs/design/smoke-only-defect-gates.md` 第 7 节 B 第 5 条)。

**这道闸是「prod 关闭」,不是鉴权。** 它只回答"这个环境开不开 GM 指令",不回答"这个人有没有
资格用":`dev` / `test` 下,任何过了会话校验的客户端都能调这九条。所以它们只能出现在
本机与测试环境;要在线上给玩家发东西,走下面"运维须知"里那条带签名与审计的运维面。

### 现在的行为

| `GATE_RUN_MODE` | 客户端发这九条(37/49/94/95/175/187/247/432 与 `GmAdvanceTournamentStage`) |
| --- | --- |
| 不设置(默认)/ `prod` / 拼错的值 | **拒绝**:回 `kFeatureUnavailable` tip,计一次非法包(阈值 `GATE_ILLEGAL_PACKET_THRESHOLD` 默认 50 才踢线),gate 打一条 `GM client message refused` WARN |
| `dev` / `test` | 放行(本地联调与 robot 冒烟) |

> **(2026-10-30 更正)** 上表「gate 打一条 `GM client message refused` WARN」不对:逐条明细 `GM client message refused: GATE_RUN_MODE=… message_id=… session_id=…` 是 **`LOG_DEBUG`**(`client_session_handler.cpp` 的 GM 拒绝分支),默认 `LogLevel: 2`(INFO)下看不到。本机与 K8s 现在都是 2;K8s 的 node-config 2026-10-22 前写死 1(DEBUG),那时才搜得到。
> 默认级别下可用的证据:
> - 采样 WARN `Unauthenticated client traffic rejected (sampled), reason=gm_client_message_refused_in_prod`。它与另外几种未认证拒绝共用一个计数,每 1024 次只打 1 条,单次 GM 拒绝不一定留痕;
> - 客户端收到的 `kFeatureUnavailable` 回执;
> - 达到非法包阈值踢线时的 WARN `Session illegal-packet threshold exceeded (GM message in prod) — forceClose.`。
>
> 要逐条明细就临时把 `LogLevel` 调到 1,方法见 [演练手册](../../../docs/ops/cross-zone-failure-test-runbook.md) §3.1 第 7 条。逐条 DEBUG 加采样 WARN 是有意的防日志放大设计,不要改成逐条 WARN。

scene 侧有**第二道锁**,判据是它自己的 `SCENE_RUN_MODE`(同样默认 prod = 拒绝),
拦的是绕开 gate 直连 scene RPC 端口的调用 —— 集群网络里 scene 的端口对其它 Pod
是通的,gate 的闸对那条路不存在。被拒时 scene 打一条
`<RpcName> rejected: GM client RPC is disabled outside dev/test` 并回同一个 tip。

match 上的 `GmAdvanceTournamentStage` 由 match 自己做第二道锁,判据是 `MATCH_RUN_MODE`,解析规则与 C++ 的
`ParseRunMode` 相同(`go/match/internal/svc/run_mode.go`,单测 `run_mode_test.go`):没设、`prod`、拼错都拒绝。
match 启动时打一行 `[match] GM client RPCs allowed=… (MATCH_RUN_MODE=…)`;被拒时打一条
`[tournament] GmAdvanceTournamentStage refused player=…` 并回同一个 tip。刻意不用 go-zero 配置里的 `Mode`:
K8s 的 dev 档也写 `Mode: dev`,能被配置打开的闸不算闸。

实现:清单 `cpp/nodes/gate/gate_gm_client_messages.h`(用生成常量,不写字面量
消息号)、策略 `gate_security.h` 的 `ClassifyGmClientMessage`、接线
`handler/rpc/client_session_handler.cpp`、scene 侧
`cpp/nodes/scene/handler/rpc/player/player_gm_guard.h`、match 侧
`go/match/internal/logic/tournament_gm_logic.go`。

### 运维须知

- **部署链从不注入这三个变量**(`tools/scripts/k8s_deploy.ps1`),所以线上恒为
  prod、恒关闭。要关掉它们不需要做任何事;**要打开才需要动手**,而线上没有任何
  正当理由打开 —— 线上改玩家数据走 `scene_admin` / `data_service` 那条带 HMAC
  签名与审计日志的运维面(见本文 §2 与 `go/data_service` 的 `x-admin-token`)。
- 本机启动器(`tools/scripts/cpp_nodes.ps1`、`start_game.ps1`)在这几个变量**没设**
  时兜底成 `dev`(`MATCH_RUN_MODE` 只由 `start_game.ps1` 兜底;本机调试 compose
  `deploy/debug/compose.game.yml` 给 gate / scene / match 写死 `dev`),不覆盖显式值 —— 所以做收口验收时
  `$env:GATE_RUN_MODE='prod'` 再拉一次即可复现"被拒"。
- ⚠️ 顺带影响:`GATE_RUN_MODE=dev` 同时打开 §1 的"空 `GateTokenSecret` 放行"降级
  路径。本机 `bin/etc/base_deploy_config.yaml` 的 `GateTokenSecret` 是非空占位串,
  所以令牌校验照常做;只有把它显式清空才会真的降级(且会打 `SECURITY WARNING`)。
- **新增任何 `Gm*` / `Debug*` / `Test*` 客户端 RPC**:正解是**不要**给它所在的
  service 标 `OptionIsClientProtocolService`(参照 `proto/trade/trade_admin.proto`
  与 `go/guild/internal/session/session.go` 的 `ClientMethods` 白名单);实在要挂在
  客户端服务上,必须同时登记进 `gate_gm_client_messages.h`,否则它就是裸奔的。

## 4. 启动版本行

gate 启动会打两条 `[gate_version]` 单行记录(直写 stdout,不受 `LogLevel` 影响):

```
[gate_version] version=... commit=... build_time=... node_type=GATE node_id=pending zone_id=pending
[gate_version] version=... commit=... build_time=... node_type=GATE node_id=17 zone_id=1
```

第一条在 `main()` 第一句 —— 此时 `node_id` 还没做 etcd CAS、`zone_id` 还没读
配置,所以是 `pending`;哪怕进程在 etcd 阶段就崩了,版本三元组也已经落进容器
日志。第二条在 `SetAfterStart` 里,`node_id` / `zone_id` 都是终值。

版本三元组来源(逐级回落):

| 字段 | 来源 |
| --- | --- |
| `build_time` | `__DATE__ " " __TIME__`,编译器内建,一定有 |
| `commit` | 编译期宏 `BUILD_GIT_SHA` -> 环境变量 `GATE_BUILD_COMMIT` -> `unknown` |
| `version` | 环境变量 `GATE_BUILD_VERSION` -> 编译期宏 `GATE_BUILD_VERSION` -> `unknown` |

**为什么把环境变量排在编译期宏前面**:`cpp/nodes/gate/CMakeLists.txt` 是
`tools/archived/vcxproj2cmake.py` 从 `gate.vcxproj` **无条件重新生成**的
(`tools/scripts/build_linux.sh` 第 2 步),往里手加 `-D` 会在下一次构建时被抹掉。
所以能在部署侧一定生效的通道是环境变量(K8s 用镜像 tag / git sha 注入即可);
编译期宏留作构建流水线以后接入的入口 —— 真要接,得改
`tools/archived/vcxproj2cmake.py`,不能改生成出来的 `CMakeLists.txt`。

## 5. `GateMaxConnections` —— 客户端连接硬上限

`bin/etc/base_deploy_config.yaml` 的 `GateMaxConnections` 限制单个 gate 同时持有的
客户端 TCP 会话。

**(2026-11-12,未编译;2026-11-19 补未验签预算,未编译)闸门在 accept 处**:muduo `Acceptor` 的准入回调(`handler/rpc/connection_admission.h`,
`main.cpp` 经 `TcpServer::setAdmissionCallback` 装上)在 accept 成功之后、`TcpConnection` 建出来之前依次判
关源、总量、未验签预算、新建速率;被拒的连接当场以 RST 关闭,gate 不为它建任何对象,内核不留 TIME_WAIT,也不会有断开回调。
新建速率是一个全局令牌桶:缺省桶深等于连接上限、持续速率是上限的 1%/秒(下限 100),
用 `GATE_ACCEPT_RATE_PER_SECOND` / `GATE_ACCEPT_BURST` 覆盖,写错拒绝启动。
连接回调里原来那道总量判定(登记未验签记录之前)留作第二道;走到它的连接直接关闭,
不向 Login 发送断线 RPC。拒绝日志每 1024 条汇总一次,无会话的断开回调不逐条写日志。
接纳、拒绝(按原因)、未验签连接数与握手耗时都有指标,见设计文档 P1-4 与运维手册 §3.2。

公网拒绝路径遵守同一口径:未认证消息、无效 token、未知 protobuf 和 codec 解析错误
都只做采样日志。handler 一旦拒绝,codec 会停止分发当前 read 中剩余的 pipeline 帧;
需要回错误应答的 token 路径最多留 100ms flush 窗口,随后强制关闭连接。

生产值必须在 `1..131071` 内。缺键或配置为 0 时 proto3 会得到 0,生产 gate 将
`LOG_FATAL` 拒绝启动;只有显式 `GATE_RUN_MODE=dev|test` 才允许 0,其含义是关闭运维
配置阈值,session-id 的 131071 硬上限仍生效。上界为所有 node id 保留
`UINT32_MAX` 无会话哨兵,并防止 session-id 空间占满后碰撞循环永久自旋。

仓库默认 20000 只是保守占位,必须按单 gate 压测结果、进程 fd 上限和节点间连接余量
重新定容。该上限只约束资源总量,不替代握手超时、每来源限速或 L4 防护。

**(2026-11-06,未编译)握手期限已加**:建连 10 秒内不验签就关,判据是距建连的时长,不看期间有没有发字节;
验签之后 30 秒收不到任何一帧也关(客户端心跳,见 `docs/design/gate-client-heartbeat.md`)。所以未认证连接每条最多占
10 秒,不再能长期占槽。

**(2026-11-12,未编译)新建速率闸给「持续高速建连」加了上界**:稳态下只建连不验签的来源最多占住上限的 10%(速率 × 握手期限)。

**(2026-11-19,未编译)未认证连接有了独立预算**(设计文档 P0-2):未认证连接最多占到上限的 10%,突发也占不满全部槽位,
已验签的会话总有九成位置。未认证连接过了上限的 5% 就算承压:建连满 3 秒还没验签的最老一条给新连接让位
(先摘它的未验签记录,再经记录里的 weak 连接 `forceClose`);池里全是刚建的连接时,新连接按 sshd `MaxStartups` 的方式按概率拒,
到预算全拒(`gate_rejected_total{reason="preauth_early_drop|preauth_budget"}`,淘汰记在 `gate_preauth_evicted_total`)。
正常客户端毫秒级验签,不会被淘汰;gate 自己的 loop 刚卡过时也不淘汰(验签请求可能还在接收缓冲里没读)。

**(2026-11-26,未编译)票据先行**(设计文档 P2-4):验签成功之前 gate 不发 session id、不建 `SessionInfo`,一条连接只有
一条未验签记录(weak 连接、建连时刻、代次),会话表与发号器都挡在票据之后。总量上限按「会话数 + 未验签连接数」判;
未验签连接断开只摘记录,不通知 login / scene;握手期限与承压淘汰都按这张按建连先后有序的表做,关之前先摘记录。
etcd 上报的人数只数验签过的会话。battle 直连同一做法:握手或探测授权验过之前不建 `DirectSession`。
预算、起点与可淘汰年龄可用 `GATE_PREAUTH_BUDGET` / `GATE_PREAUTH_EARLY_DROP_START` / `GATE_PREAUTH_EVICTABLE_AGE_MS` 覆盖,写错拒启。

**(2026-11-19,未编译)按来源前缀限速**(设计文档 P2-2):缺省关闭,设了 `GATE_SOURCE_RATE_PER_SECOND` 才开,开了也只在承压时生效
(未验签池过了早拒起点,或全局速率闸最近 10 秒内拒过连接)。按 IPv4 /24、IPv6 /64 聚合,每个前缀一个小令牌桶,
承压期间单个前缀最多拿到全局速率的一成(`gate_rejected_total{reason="source_rate"}`)。限速率不限总量、不封来源。
只在 gate 看得到玩家真实源地址的部署形态里有用(external 入口 + `externalTrafficPolicy: Local`)。
2026-11-20 起只对公网源地址生效:私网、回环、链路本地、100.64/10 与 IPv6 唯一本地 / 链路本地的来源不按来源限速。
这类地址是代理、LB 或集群内调用方的,在 accept 时认不出后面的真实玩家;podip 形态、代理型 LB 后面开了也不会误伤,只是不起作用。
**经 ws-edge 进来的小游戏连接不受 gate 这一道管**:gate 看到的是边缘 Pod 的内网地址。要按来源限它们,就在 infra-up 时带
`-WsEdgeSourceRatePerSecond`,由边缘 nginx 按 /24 `limit_req`。前缀表满(65536)时新前缀不登记、直接放行(fail-open,计数并告警),
全局各道照常生效。

> **这最后一句是一个已知的、成建制的缺口，不是措辞上的保留。** 它的完整分析、业界对照
> （nginx / HAProxy / Envoy / sshd / Redis / PostgreSQL 的对应机制）、两条拒绝路线的取舍，
> 以及按 P0/P1/P2 排序的落地清单，见
> [`docs/design/gate-connection-admission-control.md`](../../../docs/design/gate-connection-admission-control.md)。
>
> 其中三条与本文档直接相关、且**会让本节描述的闸门失效**的结论：
> ① 进程从不 `setrlimit`、k8s 也没有对应字段，真正先生效的上限很可能是 `RLIMIT_NOFILE` soft=1024，
> 那样 `GateMaxConnections` 这条分支永远执行不到；
> **（2026-10-18 更正 ①，未编译、未验证）** 节点启动时已在引擎 `Node::Initialize` 里把软限自抬到 min(硬限, 1048576)，
> 抬完仍低于 `GateMaxConnections` + 4096 就拒绝启动（运维豁免只认 `NODE_OPEN_FILE_LIMIT_MODE=warn`）；
> k8s 仍没有对应字段，硬限取决于节点上的容器运行时，上线前要先读一次各节点池的硬限。
> 见设计文档 G4 / P0-1 的 2026-10-18 落码说明与 `docs/ops/gate-kernel-tuning-runbook.md` §3.1。
> **（2026-10-18 补充）** 开了 warn 豁免而 `GateMaxConnections` 没调到 ≤ 软限 − 4096 时，本节的闸门回到 ① 所说的失效状态：
> 客户端连接先把 fd 表占满，此后节点间 / Redis / Kafka / etcd 重连与日志滚动都会 EMFILE，gate 可能被摘除或崩溃；
> 应急首选是调低上限（检查直接通过），不是开豁免。
> ② `LogLevel: 2` 在 muduo 枚举里是 **INFO 而非注释所写的 WARN**，而 `TcpServer` 对每条连接的
> 建立与移除各有一行无条件 `LOG_INFO`——本节称道的采样纪律被上游抵消；
> （2026-11-10 状态：已修。注释已按 muduo 枚举改正，生产值定为 2 = INFO；K8s 的 node-config 原先写死 1 = DEBUG，2026-10-22 起从 `bin/etc` 镜像。
> 这两行连接日志两个平台都已降为 `LOG_TRACE`：Windows 构建自 `52ebf9e5d`，Linux 构建（`third_party/muduo-linux`，即 K8s）经
> `tools/archived/muduo_linux_overlay/muduo/net/TcpServer.cc`，2026-11-10 落码、未编译。② 所说的抵消随之消除，详见设计文档 P0-3。）
> ③ 补上「未认证连接独立预算 + 死线」约 20 行、不需要改 muduo，是投入产出比最高的一条。
> **（2026-11-19）** 两半都已落码、未编译:死线 10 秒(2026-11-06);独立预算、LRU 淘汰与按概率早拒(2026-11-19,在 accept 处的准入回调里)。
> 预算没有等重连风暴实测,按推导先定:起点高于合法洪峰估计的两倍,只淘汰建连满 3 秒的连接,推导见设计文档 P0-2。
