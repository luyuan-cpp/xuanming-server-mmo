# 组队实时语音通道技术设计方案（`ITeamVoiceChannel` 多端分流标准架构）

> **日期**：2026-12-07  
> **适用仓库**：`xuanming-server-mmo-cpp`（权威协议源 + Go `match/team` 签发与退队踢麦）、`mmorpg-client`（Unity 双形态客户端抽象、多端适配桥与出包门禁）、`xuanming-server-mmo`（Java `game-team` 契约对账）、`xuanming-server-mmo-python`（Python `match/team_service` 契约对账）  
> **上位规范**：`AGENTS.md`（总仓红线）、`xuanming-server-mmo-cpp/AGENTS.md`（§3/§4/§7/§9/§11/§12）、`mmorpg-client/Docs/rules/minigame-and-app-platforms.md`（小游戏 + App 双形态合规红线）

---

## 1. 需求分析

### 1.1 业务目标
玩家在 MMORPG 组队（`Team` 系统，最多 5 人）时，需要一键开启队内实时语音开黑、切换静音/关闭听筒，并在离队、被踢、解散、掉线、换角或切后台时自动断麦退出。

### 1.2 核心架构约束与分流边界
项目同时面向 **iOS / Android / PC App + 标准浏览器 WebGL + 微信小游戏 + 抖音小游戏**，且**不要求“微信/抖音小游戏 ↔ App”跨端组队连麦互通**。按“成本最低、延迟最稳、商店/平台零拒审”原则采用**统一接口 + 按端分流**：

| 客户端运行形态 | 底层语音传输方案 | 跨端互通范围 | 服务端职责 |
|---|---|---|---|
| **PC / iOS / Android 原生 App** | **LiveKit**（`livekit/livekit` Go SFU + `livekit/client-sdk-unity`） | PC / iOS / Android / 标准 WebGL 全端互通 | 校验队伍成员关系 → 签发短期 HS256 JWT；退队/踢人/解散时异步 Twirp `RemoveParticipant`/`DeleteRoom` |
| **标准浏览器 WebGL**（Chrome/Safari/H5/Poki 等） | **LiveKit**（`livekit/client-sdk-unity-web`） | 同上，与 App/PC 直接互通 | 同上 |
| **微信小游戏**（Unity WebGL 转包） | 微信官方原生 **`wx.joinVoIPChat`**（经 `MinigameVoice.jslib`） | 微信小游戏同端队内互通 | 接收当次 `wx.login()` 一次性 `code` → `jscode2session` 现换现弃 `session_key` → `HMAC-SHA256` 签发 `signature` |
| **抖音小游戏**（Unity WebGL 转包） | 抖音官方 **`tt.getRtcEngine()`**（火山引擎 RTC，经 `MinigameVoice.jslib`） | 抖音小游戏同端队内互通 | 校验队伍成员关系 → 使用火山 RTC `AppID`/`AppKey` 签发短期 `001` 版本 `AccessToken` |

### 1.3 首审零拒审与体验红线
1. **首审默认关闭（Fail-Closed）**：`Team.Voice.Enabled` 默认 `false`；服务端向客户端下发 `TeamView.voice_supported = false`，未开放或当前宿主无可用语音桥时，客户端整块隐藏语音入口（杜绝 App Store 2.1 空按钮拒审）。
2. **原生 SDK 与权限零残留门禁**：App 端 LiveKit SDK 严格隔离在 `#if MMORPG_ENABLE_LIVEKIT_SDK`（WebGL 标准版隔离在 `#if MMORPG_ENABLE_LIVEKIT_WEBGL_SDK`），未开启宏时默认使用 `NullTeamVoiceChannel`；配套 `TeamVoiceBuildGuard` 在构建期拦截残留的 `NSMicrophoneUsageDescription` / `RECORD_AUDIO` / `LiveKit` 符号，开启宏时强检麦克风隐私声明非空。
3. **无“上班打卡”与零诱导**：纯按需点击开启，绝不自动静默开麦（同时满足浏览器 WebGL User-Gesture 与隐私合规）。

---

## 2. 思想分析

1. **适配器 + 策略模式隔离平台变化轴（GoF Adapter / Strategy）**：
   - 服务端定义 `teamVoiceIssuer` / `teamVoiceRevoker` 内部端口，将 LiveKit JWT/Twirp、微信 `jscode2session` + HMAC、火山 RTC `001` Token 三个变化轴彻底拆成独立策略实现，主流程 `Service.RequestTeamVoiceToken` 只做“鉴权 → 查队 → 派生房间号 → 分发策略”。
   - 客户端定义极薄的 `ITeamVoiceChannel` 抽象接口与 `TeamVoiceChannelFactory`，业务协调层 `TeamVoiceClient` 完全不依赖 `UnityEngine` 或具体 SDK，所有状态流转与生命周期边界均可在 EditMode 纯 C# 单测中 100% 确定性验证。
2. **零数据库 Schema 变更与单真相源**：
   - 不在 SQL `TeamRecord` 中存储语音房间或临时状态；语音房间标识由权威队伍原件 `(team_id, created_at_ms)` 经服务端 `HMAC-SHA256(room_salt, ...)` 确定性派生（`tv_<team_id>_<hmac12>`），同队任意副本算出完全一致的房间号，且外部无法靠 `team_id` 猜测他队房间号。
3. **成员关系权威与代次围栏**：
   - 凭证下发附带 `team_id` 与 `membership_epoch`；客户端每次收到新的 `TeamSnapshot`、断线、换角、切 Gate 或离队/被踢（`TeamId == 0` 或 `TeamId`/`MembershipEpoch` 变更），立即强制 `Leave()` 清理音频连接。
   - 异步 RPC / JS 回调均做 `(PlayerId, ConnectionIdentity, Generation)` 三重校验，杜绝迟到回包误入已离队的语音房间。
4. **零新增第三方 Go 依赖**：
   - LiveKit JWT（RFC 7519 HS256）、LiveKit Twirp HTTP 踢人、微信 `jscode2session` + `wx.joinVoIPChat` HMAC-SHA256、火山引擎 RTC `001` AccessToken 二进制打包与 HMAC-SHA256 全部使用 Go 标准库实现，零外部依赖树扩张风险。

---

## 3. 设计分析

### 3.1 协议契约（`proto/team/team.proto`，纯追加向后兼容）
1. `TeamView` 末尾追加字段：
   - `bool voice_supported = 23;`（旧版服务端或未开启语音时默认 `false`）。
2. `ClientPlayerTeam` 末尾追加 RPC：
   - `rpc RequestTeamVoiceToken(RequestTeamVoiceTokenRequest) returns (RequestTeamVoiceTokenResponse) {}`
3. 新增类型：
   - `enum TeamVoicePlatform`：`UNSPECIFIED = 0`、`LIVEKIT = 1`、`WECHAT_MINIGAME = 2`、`DOUYIN_MINIGAME = 3`
   - `message RequestTeamVoiceTokenRequest`：`expected_team_id`（绑定当前队伍防跨队误签）、`platform`、`minigame_login_code`（仅微信小游戏必填，当次 `wx.login()` 一次性 `code`）
   - `message RequestTeamVoiceTokenResponse`：`error_message`（复用 `TipInfoMessage`）、`platform`、`team_id`、`membership_epoch`、`expire_at_ms`、`oneof credentials { TeamVoiceLiveKitCredentials livekit = 6; TeamVoiceWechatCredentials wechat = 7; TeamVoiceDouyinCredentials douyin = 8; }`
4. 错误码复用既有单轴 `Tip.xlsx`（不新增魔法数字）：
   - 缺会话 → `kTeamPlayerId`
   - 未开语音或目标端未配置 → `kFeatureUnavailable`
   - 无队伍或 `expected_team_id` 不匹配 → `kTeamHasNotTeamId`
   - 参数非法（未知平台、微信缺 `code`）→ `kInvalidParameter`
   - 下游签发/外部 HTTP/存储故障 → `kTeamInternal`

### 3.2 服务端配置与密钥治理（`go/match/internal/config/config.go`）
在 `TeamConf` 下新增 `Voice TeamVoiceConf`（零值安全，`Enabled` 默认 `false`）：
- `Enabled bool`（`default=false`）
- `TokenTTLSeconds int64`（`default=600`，有效范围 `[60, 3600]`）
- `RoomPrefix string`（`default=tv`）
- `RoomSalt` / `RoomSaltEnv`（派生防猜房间号的 HMAC 密钥，生产要求 ≥ 16 字节或从环境变量注入）
- `LiveKit`: `ServerURL`（`wss://` / `ws://`，非 dev/test 强制 `wss://`）、`HttpURL`（可选，缺省由 `ServerURL` 协议替换派生，用于 Twirp `RemoveParticipant`/`DeleteRoom`）、`ApiKey`、`ApiSecret`、`ApiSecretEnv`
- `Wechat`: `AppID`、`AppSecret`、`AppSecretEnv`、`APIBase`（默认 `https://api.weixin.qq.com`，测试可指向 `httptest`）
- `Douyin`: `AppID`（固定 24 字符）、`AppKey`、`AppKeyEnv`
- 启动期在 `match_service.go` 调用 `c.ResolveTeamVoiceSecrets(os.LookupEnv)`（同 `ResolveSpectateSecrets` 模式，不触碰 `-migrate` 入口）。

### 3.3 三端签名与撤权精确规范
1. **LiveKit（PC / iOS / Android / 标准 WebGL）**：
   - JWT Header：`{"alg":"HS256","typ":"JWT"}`
   - Claims：`iss=ApiKey`、`sub="p_<player_id>"`、`jti=<randomHex>`、`nbf=now-5`、`exp=now+ttl`、`name=<displayName>`、`video={room, roomJoin:true, canPublish:true, canSubscribe:true, canPublishData:false, canPublishSources:["microphone"]}`（禁止发布视频与数据通道，严格限纯语音）。
   - 退队 / 被踢 / 解散实时撤权：复用 `notify.go` 现有异步 `publish` 接力上下文（**不新开后台线程/常驻 goroutine**），对 `c.Decision.Left` 发起最佳努力 `POST /twirp/livekit.RoomService/RemoveParticipant`；队伍解散时额外调用 `DeleteRoom`。
2. **微信小游戏（`wx.joinVoIPChat`）**：
   - `GET <APIBase>/sns/jscode2session?appid=...&secret=...&js_code=...&grant_type=authorization_code` 换取 `session_key`，严禁落库、落盘或打日志。
   - 按微信官方规则：`parts := sort.Strings([]string{appId, groupId, nonceStr, strconv.FormatInt(timeStamp, 10)})`，`signature = hex(HMAC-SHA256(session_key, strings.Join(parts, "")))`。
   - 单测以微信官方文档标准向量验证逐字节一致。
3. **抖音小游戏（`tt.getRtcEngine()` / 火山引擎 RTC）**：
   - 按火山引擎 RTC `AccessToken` `001` 格式打包小端二进制消息体：`nonce(u32)` + `issuedAt(u32)` + `expireAt(u32)` + `packString(roomID)` + `packString(userID)` + `packMapUint32({0: exp, 1: exp, 4: exp})`（授权音频推流与订阅，不授视频推流）。
   - `sig = HMAC-SHA256(AppKey, msg)`，`content = packBytes(msg) + packBytes(sig)`，输出 `"001" + AppID + base64.StdEncoding.EncodeToString(content)`。

### 3.4 Unity 客户端分层架构（`mmorpg-client`）
严格遵循 SRP + 双形态单线程 + AOT 防裁剪规范：
- `Assets/Scripts/Game/Team/Voice/ITeamVoiceChannel.cs`：极薄抽象接口 + 不可变状态快照 / 凭证模型（零 `UnityEngine` 依赖）。
- `Assets/Scripts/Game/Team/Voice/NullTeamVoiceChannel.cs`：默认不可用空实现。
- `Assets/Scripts/Game/Team/Voice/LiveKitTeamVoiceChannel.cs`：原生 App（`#if MMORPG_ENABLE_LIVEKIT_SDK && !UNITY_WEBGL`）与标准浏览器 WebGL（`#if UNITY_WEBGL && !UNITY_EDITOR && MMORPG_ENABLE_LIVEKIT_WEBGL_SDK`）双路径适配，默认宏关闭时安全降级为不支持，不阻断编译。
- `Assets/Scripts/Game/Team/Voice/MinigameVoiceBridges.cs`（`#if UNITY_WEBGL && !UNITY_EDITOR`）：包含 `WechatMinigameVoiceChannel` 与 `DouyinMinigameVoiceChannel`，经 `Assets/Plugins/WebGL/MinigameVoice.jslib` 直调 `tt` / `wx`（**强制先判 `tt` 再判 `wx`**），全部回调使用非泛型委托 + `[MonoPInvokeCallback]`，禁止线程与阻塞调用。
- `Assets/Scripts/Game/Team/Voice/TeamVoiceChannelFactory.cs`：运行期按平台选择唯一实现（WebGL：`tt` → 抖音、`wx` → 微信、普通浏览器 → LiveKit WebGL / Null；原生：LiveKit Native / Null）。
- `Assets/Scripts/Game/Team/Voice/TeamVoiceClient.cs`：纯 C# 状态机与会话协调器（持有 `TeamClient` 只读快照订阅、`IBattleTransport`、`ITeamVoiceChannel`），管理 `Idle / Preparing / Joining / Connected / Leaving / Failed` 状态、点击触发进房、麦克风/扬声器静音、换队/离队/断线/切后台自动退房与迟到回调代次拦截。
- `Assets/Editor/TeamVoiceBuildGuard.cs`：出包期 iOS/Android 权限与 SDK 泄漏门禁。
- UI 接入（`TeamUiRoot` + `TeamHudPanel`）：仅当 `TeamVoiceClient.CanShowEntry == true` 时显示紧凑语音控制条（加入/退出语音、开/关麦、开/关听筒、说话状态提示）；关闭或不支持时整块 `SetActive(false)`，不影响任何既有高保真 UI 像素验收。

---

## 4. 漏洞分析与防护措施

| 漏洞 / 风险场景 | 危害 | 防护机制 |
|---|---|---|
| **非队员或已被踢玩家重放旧请求蹭房偷听** | 隐私泄露、恶意骚扰 | 1) 签发前强查 SQL 队伍成员权威；2) `expected_team_id` 严格绑定；3) 房间名加服务端 `RoomSalt` HMAC 后缀防枚举；4) 短期 TTL（默认 600s）；5) 离队/被踢/解散时客户端立即 `Leave()` 且 LiveKit 侧服务端 Twirp 强踢 `RemoveParticipant`/`DeleteRoom`。 |
| **微信 `session_key` 泄露** | 账号会话密钥泄露，违反微信安全红线 | `code` 仅在服务端一次性调 `jscode2session` 换取 `session_key`，签完 `wx.joinVoIPChat` 即刻丢弃，绝不落盘、绝不进日志、绝不下发客户端。 |
| **客户端伪造 LiveKit 身份或滥发视频/数据流** | 带宽爆炸、冒充他人说话 | 服务端强制 `sub = "p_<player_id>"`（取自验签 session，不信请求体），且 JWT `video` 声明锁死 `canPublishData: false`、`canPublishSources: ["microphone"]`。 |
| **抖音小游戏宿主同时暴露 `wx` 导致错选微信桥** | 抖音端调 `wx.joinVoIPChat` 崩溃或静音 | `MinigameVoice.jslib` 与工厂函数严格**先判 `tt.getRtcEngine` 再判 `wx.joinVoIPChat`**，与 `MinigamePay.jslib`/`MinigameAd.jslib` 一致。 |
| **首审 App 误带麦克风权限或裸露空语音按钮** | App Store 2.1 / 5.1.1 拒审 | `Team.Voice.Enabled` 默认 `false`（`TeamView.voice_supported = false`），前端三条件（有队 + 服务端开启 + 本机桥支持）缺一即整块 `SetActive(false)`；`TeamVoiceBuildGuard` 在未开宏时阻断含 `NSMicrophoneUsageDescription`/`RECORD_AUDIO`/`LiveKit` 的包。 |
| **标准 WebGL 未经用户手势自动开麦** | 浏览器策略静默拦截 `getUserMedia` 与 `AudioContext` | 绝不在进队时自动开麦；仅允许玩家显式点击“开启语音”按钮触发 `JoinVoice()`。 |
| **迟到 RPC / JS 回调污染新队伍或已退出会话** | 换队/退队后声音串房 | `TeamVoiceClient` 维护 `_generation`、`PlayerId`、`ConnectionIdentity`、`TeamId`、`MembershipEpoch` 五重校验；过期回调直接丢弃并补发 `Leave()`。 |
| **小游戏单线程禁忌误用 `Task.Run` / 锁** | 微信/抖音小游戏页面永久卡死 | 客户端全链路纯主线程回调驱动，零 `Task.Run`/`Thread`/`HttpClient`。 |

---

## 5. 步骤分析

1. 落盘本技术设计文档并纳入文档索引。
2. 修改 `xuanming-server-mmo-cpp/proto/team/team.proto` 追加 `voice_supported`、`RequestTeamVoiceToken` 与凭证消息，运行 `proto-gen-run` 更新 C++/Go/Unity 生成物，并在 `mmorpg-client` 跑 `gen_proto.ps1` + `gen_messageids.ps1` + `RpcGuard.cs` 限流注册。
3. 在 `xuanming-server-mmo-cpp/go/match` 实现 `TeamVoiceConf`、三端签发器（LiveKit / 微信 / 抖音）、`Service.RequestTeamVoiceToken`、LiveKit 离队踢人钩子与全覆盖 Go 单测。
4. 同步契约至 Java（`xuanming-server-mmo/game-team`）与 Python（`xuanming-server-mmo-python/src/xuanming/match/team_service.py`），更新 `PARITY.md`。
5. 在 `mmorpg-client` 落地 `ITeamVoiceChannel`、多端适配器、`MinigameVoice.jslib`、`TeamVoiceClient`、`TeamVoiceBuildGuard`、UI 紧凑语音条（默认关闭零侵入）及 EditMode 单测。
6. 执行全量验证：Go 单测、Java/Python 编译单测、客户端 Roslyn 编译检查与 EditMode 测试，核验零回归并留存实际命令输出。

---

## 6. 执行步骤（交付验证口径）

- **Go 服务端**：`cd xuanming-server-mmo-cpp/go/match && go test ./internal/config/... ./internal/team/...`
- **协议与客户端生成**：`dev_tools.ps1 -Command proto-gen-run` → `mmorpg-client/tools/gen_proto.ps1` → `mmorpg-client/tools/gen_messageids.ps1`
- **客户端编译与单测**：`mmorpg-client/tools/client_compile_check.ps1` + Unity / NUnit 校验（或如实记录本机 Unity 编辑器锁定情况）
- **Java / Python 对账**：`mvn -pl game-proto,game-team test`（如本机具备 Maven/JDK）与 `pytest`（Python 仓）
