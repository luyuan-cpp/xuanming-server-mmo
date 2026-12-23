# 账号注销与 Apple / Google 客户端登录接入

状态:2026-11-19 设计稿;同日负责人定案 §9 四项(Apple 撤销用 B、身份令牌一次性消费、冷静期 7 天、§10 三批都同意动码),按 1 → 2 → 3 批落码,进度见 `docs/PROGRESS.md` 同日条目。项目尚未上线,玩家数据可清空,不做新旧数据兼容。Java 版只在 Java 仓 `PARITY.md` 登记待做。

前置:[第三方登录](third-party-login-end-to-end-design.md) §十二(服务端 Apple / Google 身份令牌校验,2026-11-13 已落码、未编译)、[账号角色目录](account-role-authority.md)、[全层水平扩展规格](horizontal-scale-logical-db.md) §3(角色护栏与删角两阶段)、[双 Token](dual-token-authentication.md)。

## 1. 外部要求

| 来源 | 要求 | 落点 |
|---|---|---|
| App Store 审核指南 5.1.1(v);Apple「Offering account deletion in your app」 | 支持建号就要能在 App 内删号;只停用不算;删账号记录和关联的个人数据;法律要求保留的可以留,要告诉用户留什么;不是立即删完要告诉用户多久,删完给确认;用了 Sign in with Apple 的应调 REST 接口撤销用户令牌 | §4、§6、§8 |
| Apple TN3194「Handling account deletions and revoking tokens for Sign in with Apple」 | 撤销走 `/auth/revoke`,要一个有效的 refresh token 或 access token;建号时把令牌应答(含 refresh token)存下;没存令牌也要照常删号,并引导用户到 Apple 设置里手动撤销 | §8 |
| Google Play 账号删除要求(Play 管理中心帮助 13327111) | App 内有删除入口,**另外**要有不用装 App 的网页入口;关联数据要删;出于安全、防欺诈、合规可以保留部分数据,要披露 | §4.6、§6 |

2026-11-19 核对过的页面:Apple 删号指南、TN3194、Google Credential Manager 实现页、Play 删号帮助页。Apple 的 `/auth/token`、`/auth/revoke` 参考页是前端渲染,没取到正文,§8.2 的参数按 Apple 一直公布的口径写,真渠道联调时复核。

## 2. 现状

- 服务端已能验 Apple / Google 身份令牌(`auth_type` 为 `apple` / `google`,账号 `apple_<sub>` / `google_<sub>`),未编译。
- 客户端(`luhailong-cpp/mmorpg-client`)只有口令登录界面。`LoginAuthTypes.Apple` / `Google` 与 `LoginCredential.ForThirdParty` 已在;没有任何原生插件(`Assets/Plugins` 下只有 protobuf 的 dll)。登录页有「游戏设置」面板(`QdaoServerSelectView.LoginUtilities.cs`),客户端常量在 `Assets/Scripts/Core/ClientSettings.cs`。
- 全仓没有账号注销。可以直接复用的部件:
  - **删角**:`data_service.RemoveAccountRoles`,两阶段(准备令牌 `RemovalToken` → 六个参与者全通过 → 墓碑);墓碑不可逆、修订号加 1;墓碑之后的收尾(`settleRemovedRole`:释放名字、删 `account_role_removal` 小表)失败由后台 `ResumeRemovals` 接着做。现在唯一的生产入口是运维摘孤儿 `LoginAdmin.RemovePlayersFromAccounts`。**删角今天不删玩家数据**:存档、好友、邮件都留着,只是角色再也进不去。
  - **试探**:协调者 `DryRun`(`PrepareRoleFreeze(dry_run=true)`),只跑参与者的挂起判定,不写。
  - **建角 / 过户的互斥点**:账号分片上 `reserveRef` 持账号行(`account_directory`)锁写 PENDING ref。
  - **令牌**:`token.Manager.RevokeAll(account)` 吊销账号的全部令牌家族。
  - **踢线**:EnterGame 顶号用的 `KickSessionOnGate`(经 Kafka 发 `KickPlayerEvent`)。
- 账号目录行只增不删,读路径依赖这一点(`AccountDirectoryStore.Read` 的注释)。本设计改成「只有注销收尾会删,而且在 ref 清空之后」,论证见 §7.3。

## 3. 客户端 Apple / Google 登录

### 3.1 iOS:Sign in with Apple

- 原生插件 `Assets/Plugins/iOS/MmorpgAppleSignIn.mm`(Objective-C,AuthenticationServices):`ASAuthorizationAppleIDProvider` 建请求,**不要 scope**(账号只用 `sub`,不收邮箱和姓名),`ASAuthorizationController` 发起;代理里取 `identityToken`、`authorizationCode`(UTF-8 字节转字符串)回调 Unity。取消、失败各回一个错误码。
- 编辑器后处理脚本给导出的 Xcode 工程加 Sign in with Apple 能力(`ProjectCapabilityManager.AddSignInWithApple`)。
- 登录:`LoginCredential.ForThirdParty("apple", identityToken)`。`authorizationCode` 登录时不送,只在申请注销时随重新授权一起送(§8,负责人定 B)。

### 3.2 安卓:Credential Manager 的 Sign in with Google

- 原生模块 `Assets/Plugins/Android/MmorpgGoogleSignIn.androidlib`(Unity 把 `.androidlib` 当 Gradle 子模块,依赖写在它自己的 `build.gradle`,不改工程的 Gradle 模板):`androidx.credentials:credentials`、`androidx.credentials:credentials-play-services-auth`、`com.google.android.libraries.identity.googleid:googleid`。版本用落码时的最新稳定版(Google 实现页 11-19 的示例是 1.7.0-alpha03,不用 alpha)。
- 用 Java 写,不引入 Kotlin 插件。用户点的是按钮,按 Google 文档用 `GetSignInWithGoogleOption.Builder(serverClientId)`,经 `CredentialManager.getCredentialAsync` 发起;结果是 `CustomCredential` 且类型为 `GoogleIdTokenCredential.TYPE_GOOGLE_ID_TOKEN_CREDENTIAL` 时,`GoogleIdTokenCredential.createFrom(data).getIdToken()` 取令牌。取消、没有账号、解析失败各回一个错误码。
- `serverClientId` 填服务端的 Web 类型 OAuth 客户端 ID,与 `AuthProviders.Google.ClientId` 相同;填安卓客户端 ID 的话 `aud` 对不上,登录一律被拒。它是构建常量,放 `ClientSettings.GoogleServerClientId`。
- 注销申请成功后调 `clearCredentialStateAsync`,免得下次自动选中刚注销的账号。

### 3.3 C# 桥与界面

- `Assets/Scripts/Net/PlatformSignIn.cs`:`RequestApple(onDone)`、`RequestGoogle(onDone)`。`#if UNITY_IOS` 走 `[DllImport("__Internal")]`,`#if UNITY_ANDROID` 走 `AndroidJavaClass`,其它平台(含编辑器)直接回「本平台不支持」。原生侧用 `UnitySendMessage` 发一段 JSON(`token` / `code` / `error`)给常驻接收对象;解析和错误码映射是纯函数,EditMode 测试覆盖。
- 登录页账号面板加按钮:iOS 只显示「通过 Apple 登录」(用 Apple 人机界面指南规定的样式与文案),安卓只显示「Google 登录」。拿到令牌后走现有的 `GameClient.EnterZone(zoneId, credential, …)`,进区流程不改。
- 渠道令牌不落盘、不进 `SessionModel`,重连只用服务端签发的 access / refresh token(现状不变)。网关回凭证无效(`code:401`)时重新拉起 SDK,不重发旧令牌。

### 3.4 服务端配合:身份令牌一次性消费(§9 第 2 项,负责人 11-19 定)

`idtoken.go` 校验通过之后,在登录域 Redis 写 `SET <前缀>:<令牌 SHA-256> 1 NX PX <exp 剩余毫秒>`;已存在按凭证无效拒绝,截获的令牌在合法客户端用过之后就用不了;Redis 故障按渠道故障(fail-closed)。代价:网关把一次其实已成功的登录因超时重发时会被拒,客户端要重新拉起 SDK,这和微信 code 本来就一次性是同一个结果。

## 4. 注销流程

### 4.1 状态

账号目录行(账号分片)加四列。状态只在这一行上变:

```text
ACTIVE(0) ──申请:重新认证 + 预检通过──▶ PENDING(1) ──冷静期满、执行者认领──▶ DELETING(2) ──角色全部墓碑、ref 清空──▶ 删行(留回执)
    ▲                                        │
    └──────────── 本人撤销(冷静期内)──────────┘
```

| 列 | 含义 |
|---|---|
| `deletion_state` | 0 正常、1 冷静期、2 执行中(不可撤销) |
| `deletion_requested_ms` | 申请时刻(数据库时钟) |
| `deletion_execute_after_ms` | 冷静期满的时刻 = 申请时刻 + 冷静期 |
| `deletion_lease_until_ms` | 执行者租约,免得多个副本同时处理同一账号 |

索引 `(deletion_state, deletion_execute_after_ms)` 给执行者扫到期账号。冷静期是 data_service 的一项配置 `AccountDirectory.DeletionCoolingOff`(缺省 7 天,范围 0~30 天、整秒,0 只给测试):只在一处配,各区 login 不各配一份。

### 4.2 申请

1. 客户端「游戏设置 → 注销账号」:先展示注销说明(删什么、留什么、冷静期多久、冷静期内重新登录可以撤销),玩家勾选确认,再**重新认证**:口令账号重输口令,第三方账号重新拉起渠道 SDK 取新凭据(Apple 同时拿到 `authorizationCode`)。重新认证就是敏感操作的二次确认,不另设验证码。
2. `POST /api/account/delete`,正文与 `/api/login` 同形(`auth_type`,`auth_token` 或 `account` + `password`),Apple 多一个 `authorization_code`。网关限流沿用登录那一桶。
3. login `LoginPreGate.RequestAccountDeletion`:用登录同一个 `resolveAccount` 认证(口令配额照算)。目录里没有这个账号(从没登录过)回「账号不存在」。
4. Apple 账号(负责人定 B):先用 `authorization_code` 换票,授权码无效就回「需要重新授权」、什么都不改;换到的令牌只在内存里,第 5 步提交成功之后才撤销,撤销失败只记日志(注销已提交,客户端对 Apple 账号恒提示可到 Apple 设置里手动移除)。这样预检没过不会白白撤掉授权(§8)。
5. data_service `RequestAccountDeletion`:
   - **预检**:按 ref 列出全部角色,逐个读护栏状态;有冻结令牌直接算挂起(`role_listed` / `role_preparing`),否则并行试探全部参与者(`DryRunBlockers`)。有挂起就回清单 `{player_id, blocker}`,什么都不写。blocker 是参与者现有的低基数枚举串,另加 guild 的 `guild_leader`(§6.3)。问不齐回可重试。
     - 试探的状态必须带删角令牌 `RemovalToken(player)`、`FreezeFinal=false`:参与者对没有令牌的 `PrepareRoleFreeze` 按非法参数拒(11-19 落码时漏了这一点,预检因此永远回「稍后重试」,11-20 修正);而且参与者按令牌种类选判据,删角令牌走删角的挂起全集,过户令牌走过户的(要求先离帮),带错就判错。
     - 运维代办(`source=2`)的预检去掉 `guild_leader`,其余照拦(§6.3)。
   - **提交**:账号分片一个事务,锁账号行:0 → 1,写申请时刻与到期时刻;已经是 1 原样回(幂等,不刷新时刻);已经是 2 回「执行中」。
6. 提交之后 login 尽力而为地 `RevokeAll(account)`,并让每名角色下线(§7.2「下线」:gate 踢线带冷静期原因码 2038,再按正常登出结束会话,离线托管的角色也随之离开世界)。失败只记日志:执行时会再做一遍(§4.5);冷静期内进不了游戏靠 §4.3 的检查,不靠踢线。
7. 回 `{state, execute_after}`。客户端清本地令牌、退回登录页,提示「已申请注销,将于 X 完成;冷静期内重新登录可以撤销」。

预检和提交之间,玩家理论上还能制造新的挂起(比如恰好入队)。这只会让执行时那名角色暂时删不掉、执行者重试,不会删错(§7.2)。

### 4.3 冷静期内

- `/api/login` 照常成功、照常发令牌,应答多两项 `account_deletion_state`、`account_deletion_execute_after`。客户端看到 1 只弹「账号注销中,剩余 N 天」和「撤销注销」「退出」两个按钮,不往下走。
- **建角**:data_service `reserveRef` 在账号行锁里看到状态不是 0 就拒绝。它和注销提交是同一把锁,严格互斥。login 回新 tip「账号注销中」。
- **进游戏**:login 的 EnterGame 第一次 `Lookup` 带 `include_account_state`,data_service 顺带点读账号行的状态,不是 0 就拒绝(同一个 tip)。这一读和申请提交不在一个事务里,申请提交前一刻已经过了检查的 EnterGame 会进场。执行时在线的角色只会让删角放弃、执行者先踢线再重试,所以这只影响体验,不影响数据(§7.2)。
- **过户买入**:过户第 1 步同样走 `reserveRef`。买家账号状态不是 0 时,目录回与「买家名额满」同一类的确定性拒绝(`ResourceExhausted`),trade 走现有的先取消再退款出口(`ErrBuyerFull`),不另开分支。
- 冷静期内不吊销刚发的令牌:玩家要靠它撤销注销。

### 4.4 撤销

`POST /api/account/delete/cancel {access_token}` → login `CancelAccountDeletion`:`ValidateAccess` 解出账号 → data_service `CancelAccountDeletion`:锁账号行,1 → 0 并清三个时刻;0 原样回;2 回「已在执行,无法撤销」。

### 4.5 执行与完成

执行者跑在 login(令牌、会话、Apple 密钥都在 login)。每个副本一个后台循环,每 30 秒一轮。执行者自身不存状态,互斥只靠 data_service 账号行上的认领租约,所以加 login 副本就加执行吞吐,不用选主;账号目录按账号分片,认领逐片扫,单片不成瓶颈:

1. data_service `ClaimAccountDeletions(limit=8)`:逐片扫 `deletion_state IN (1,2) AND deletion_execute_after_ms <= now`,逐行条件更新 `SET deletion_state=2, deletion_lease_until_ms=now+120s WHERE … AND deletion_lease_until_ms <= now`,回改成的账号。1 → 2 之后不可撤销。
2. 对每个认领到的账号:`RevokeAll`;读角色(`Read(create=false)`),逐个下线(§7.2:踢 gate 并按正常登出结束会话)、再 `RemoveAccountRoles(account, [{player_id, owner_revision}])`(一次一名,修订号取自 `Lookup`)。删角回挂起(`ErrConflict`,多半是持有节点还在存盘释放)或可重试的,这一轮跳过,下一轮再来。
3. 官方通行证账号(`passport_<sub>`,2026-11-26):角色全部删完之后、收尾之前,login 调 Casdoor 的管理接口删掉通行证里的这名用户(邮箱、手机号、口令哈希都在那边)。排在删账号行之前:账号行还在「执行中」就是待办记录,这一步没成下一轮再来;删除可以重做(用户已不在算成功)。细节见 [官方通行证](official-passport-registration.md) §3.5。别的渠道跳过这一步。
4. 全部删完之后 data_service `FinishAccountDeletion`:先用现有的 `reapRefs` 清掉已能证明陈旧的 ref;再在账号分片一个事务里锁账号行,要求状态是 2 而且一条 ref 都不剩(在途的建角 / 过户 PENDING ref 等它们自己结束,后台 5 分钟内会收),写回执、删行。没删完回「未完成」,下一轮再来;行已不在回完成(幂等)。
5. 状态 2 停留超过 24 小时(预检之后才出现的挂起、ref 被标保留待人工、通行证用户一直删不掉等)由 gauge `data_service_account_deletion_overdue` 告警,运维按挂起原因处理。这个数多久没数成另有告警
   `DataServiceAccountDirectoryBacklogCountStale`(2026-11-26):gauge 数不成时停在旧值,不能读成没有逾期。

回执 `account_deletion_receipt` 在同一账号分片,主键 `account_digest` = SHA-256(账号),列 `requested_ms`、`deleted_ms`、`roles_removed`、`source`(1 本人、2 运维)。这是合规留档,只存摘要、不存原账号。同一个人以后再用同一渠道登录时,目录建新行,data_service 顺带读一次回执,`/api/login` 回 `previous_account_deleted_at`,客户端提示一次「你之前的账号已于 X 注销完成,现在是新账号」。渠道账号我们没有用户邮箱,这是 Apple「删完给确认」唯一的 App 内渠道。官方通行证账号不会出现这条提示:注销时通行证里的用户一并删掉,同一个人重新注册拿到的是新 `sub`,账号串不同;它的确认只有申请时显示的完成时刻。

### 4.6 运维入口(Google Play 要求的网页入口)

网页本身不在本仓:官网放一页说明和客服工单入口。客服核实身份后调 `LoginAdmin.ScheduleAccountDeletion{player_id, operator, reason}`(`x-admin-token`,同摘孤儿),按角色找到账号,走同一个 `RequestAccountDeletion`(预检照做,冷静期照算,`source=2`;只有「要本人先处理」的帮主一项不拦,见 §6.3)。这条路拿不到 Apple 授权码,Apple 账号按 TN3194 引导用户手动撤销(§8.3)。

## 5. 接口

### 5.1 协议与数据

| 位置 | 改动 |
|---|---|
| `proto/common/database/rollback_database_table.proto` | `account_directory` 加字段 3~6(§4.1);新表 `account_deletion_receipt` |
| `proto/data_service/data_service.proto` | 新 RPC `RequestAccountDeletion`、`CancelAccountDeletion`、`ClaimAccountDeletions`、`FinishAccountDeletion`,只认 login 的 `ServiceCallAuth`(同目录其它方法);`AccountDirectoryResponse` 加 `lifecycle = 2`(状态、到期时刻、`previous_deleted_ms`);`LookupAccountRoleRequest.include_account_state = 3`,`AccountRoleOwnership.account_deletion_state = 7` |
| `proto/login/login.proto` | `LoginPreGate` 加 `RequestAccountDeletion`、`CancelAccountDeletion`;`LoginResponse` 加 7~9 三个字段;`LoginAdmin` 加 `ScheduleAccountDeletion` |
| `proto/role_fence/role_fence.proto` | `RoleFenceParticipant` 加 `PurgeRemovedRole`(§6.1) |
| `proto/match/match_authority.proto` | 新表 `match_rank_removal`(删角后待摘榜,§6.2) |
| `data/tip/Tip.xlsx` | login 段加四个码:账号注销中、注销预检未通过、注销已在执行无法撤销、注销需要重新授权;mail 段加 `MailRecipientDeleted`(收件人角色已注销,§6.2) |

新 RPC 的结论一律带内回(状态枚举加挂起清单),gRPC 错误只留给鉴权和非法参数,与 `GetRoleFenceState` 同一口径:它们都幂等,没有结局未知要消歧。

### 5.2 HTTP(本仓 Java 网关,客户端可见契约,两版同批)

| 接口 | 请求 | 应答 |
|---|---|---|
| `POST /api/account/delete` | `zone_id` + 同 `/api/login` 的凭据字段(`auth_type`、`auth_token`,或 `account` + `password`),Apple 另加 `authorization_code` | `code`、`message`、`tip`、`state`、`execute_after`、`blockers[]{player_id, reason}` |
| `POST /api/account/delete/cancel` | `zone_id`、`access_token` | `code`、`message`、`tip`、`state`、`execute_after` |
| `POST /api/login`(改) | 不变 | 加 `account_deletion_state`、`account_deletion_execute_after`、`previous_account_deleted_at` |

- `zone_id` 只用来选路:网关按区找 login(与 `/api/login` 同一个选路器);各区 login 共用同一地域的目录,任一区都能办,客户端填最近登录或当前选中的区。
- `code` 沿用网关现有业务码与映射(成功、认证拒绝、故障按 tip 的 `fault` 列、限流),限流沿用登录那一桶。
- `tip` 是 login 回的 tip 码(0 = 没有),客户端按它分支,不解析 `message`:2000 凭证无效(重新拉起渠道)、2035 渠道不可用(稍后再试)、2038 冷静期中、2039 预检没过(看 `blockers`)、2040 已在执行无法撤销、2041 需要重新授权(Apple 授权码无效)、2061 服务器繁忙(`kLoginAccountDeletionBusy`,标 fault,网关回 500,稍后重试;申请或撤销时内部步骤失败,2026-12-11 前回的是已退役的 2020,见 [tip-code-axis.md](./tip-code-axis.md) §2.11)。
- `blockers[].reason` 是低基数枚举串:`guild_leader`(帮主,只在申请时拦,§6.3)、`role_listed`(角色寄售中)、`team_membership` / `team_invite_index` / `team_application_index` / `team_launch_role`(组队)、`match_authority_ticket` / `match_role_occupancy` / `match_spectator` / `match_challenge_invitation`(匹配、观战、切磋;删角时这张票与整队的 `team_launch_role` 不算已完赛、只等结算执行的那一局,2026-12-07,§6.2)、`match_battle_settlement_source`(个人结算还在路上:只挡过户,删角只在发件行状态为 NULL 或未知时挡,2026-12-07,§6.2)、`trade_commerce`(交易行订单)、`trade_asset_op` / `mail_asset_op` / `guild_asset_op` / `player_inbox_item` / `guild_trial_*` / `guild_war_credit_owed`(物品或奖励还在处理;最后一个是帮战入账排在待入账表里,2026-11-27 登记;`player_inbox_item` 删角时不算好友赠礼域与 Battle 结算域里还在 PENDING 的条目:赠礼由删角收尾作废并退回送礼方,Battle 结算随角色作废,2026-12-07,§6.2);客户端认不出的按「有未完成的游戏内事务」显示。
- 时刻一律 Unix 秒。

## 6. 删除范围

### 6.1 原则

角色墓碑一提交,这名玩家在全部参与者的护栏副本上就是「已删除」,一切业务写入都被拒,入场登记也进不来(§7.2)。所以墓碑之后清数据不用两阶段:数据已经冻住,各服务各删各的,可重试、可重复,没有回滚。清理挂在现有的删角收尾上:`settleRemovedRole` 释放名字之后、删 `account_role_removal` 小表之前,先清 data_service 自己的数据,再并行调六个参与者的新方法 `PurgeRemovedRole`,全部成功才删小表;任何一步失败小表留着,后台 `ResumeRemovals` 接着做。单删一名角色(运维摘孤儿)也走这一条,删角本来就该清数据。

`PurgeRemovedRole` 由 `shared/rolefence` 统一实现:请求里的状态必须是墓碑(账号为空);一批一个事务,事务里按版本合并进本库副本、锁副本、复核是墓碑、调服务注入的 `purge(ctx, tx, player)`。`purge` 回「还有剩」,提交之后马上开下一批,直到回「没有了」才算清完(2026-12-22 起,见下)。不需要清的服务注入 `rolefence.NoPurge`,什么都不注入算装配失败(和 `pending` 一样)。

**数据多的角色分批清,清过的不重来(2026-12-22;未编译、未运行)**:
- 问题:
  - 协调者给每一轮清理 2 秒(`purgeTimeout`),而原来一轮就是一个事务:2 秒清不完就整个回滚,一分钟后从头再来。数据多的角色每一轮都从零开始、每一轮都超时,永远清不完。他的个人数据一直留着,注销等于没做完;小表那一行也一直在,`DataServiceRoleRemovalResumeStuck` 长响。
  - 不是极端角色才会遇到。friend 删一名好友要 7～9 条语句,加满 200 名好友就是约 1800 次往返,每次 1 毫秒也要 1.8 秒。论剑每名交过手的对手一行,原来每名对手一条语句,打满一季有上千名。收件箱的收据永久留着,只增不减;热门残局的闯关记录可以有上万行。
- 方案:
  1. `PurgeFunc` 多回一个 `more`(还有没有剩)。框架一批一个事务,提交之后还有剩就接着下一批。2 秒用完时只回滚正在跑的那一批,已提交的留着,回 `retry`;下一轮从剩下的接着清。
  2. 不另存进度,剩下的行就是进度。所以清过的行下一次不能再被选中:要么删掉,要么把「还没清」写进 `WHERE`(只清名字、只去标识的表)。
  3. 一批多大:逐行清的表最多 200 条语句(`PurgeBatchStatements`),一个事务只清一张表的一批,清过就提交;一条语句清多行的表最多 500 行(`PurgeBatchRows`),满了才算还有剩,没满就接着清下一张。库慢到每条语句 5 毫秒,200 条也只要 1 秒,每一轮至少提交得了一批,清理一定往前走。
  4. 每一批自己是完整的:同时动两处的改动总在同一个事务里。停在任何两批之间,留下的数据都对得上。
  5. 提交之后的动作(`OnCommit`)跟着登记它的那一批跑。

  | 服务 | 一批清多少 | 必须在同一个事务里的 |
  |---|---|---|
  | friend | 好友 40 名(每名 5 条语句);申请 200 行;拉黑 200 行;他的好友数行最后删 | 两个方向的好友边和双方的好友数 |
  | guild | 离帮(或让位、解散)、他的申请和守旗槽位单独一批,先提交;之后 seq、每日计数、幂等键、帮战待入账、帮徽待退款,每批一张表 200 行 | 成员行、状态行、帮主之位和守旗槽位,与退帮一样。第二批起他已不在帮,缓存失效和推送只做一次 |
  | mail | 个人邮件、状态、seq、活动名单,每批一张表 200 行;邮箱行最后删 | 每一批都先锁邮箱行 |
  | trade | 他写过的评价 500 行,只挑还带着账号的(写评价时账号必填,空的就是抹过的)。角色过户时抹前任的评价也是这样一批一批抹(`ForgetFormerBuyer`) | — |
  | player_inbox | 没终结的条目每批作废 100 条(每条最多两条语句);都作废之后,去标识每批 500 行,只挑还有内容的 | 一条到账的作废和它的退款发件行。没作废完不去标识:退款要读载荷 |
  | match | 战报列表 66 行(每行 3 条语句);论剑宿敌 500 名;恩怨录里别人那一侧 200 行;残局闯关记录 500 行。这四张清完才做其余的,其中整行删的表每张 500 行 | 战报列表行和正文引用数;宿敌行和对手那一行上他的名字;待摘榜和评分行 |
- 前台「作者删自己的残局」(`DeleteTacticalPuzzle`)是同一个问题,一起改了:闯关记录上万行时一个事务删不完,请求一超时就全部回滚,作者怎么点都删不掉。现在每个事务删一批;没删完的先退回草稿,别人看不到、不能再闯和点赞,不会对着只剩一半的记录;最后一个事务才删残局行、释放录像引用。中途超时,作者再点一次接着删。
- 整帮解散也有同一个问题,2026-12-22 复核时补改(未编译、未运行)。帮主注销而帮里只剩他,和前台「解散帮会」走同一段(`disbandLockedGuild`):
  - 问题:帮会活动进度只增不减,历练每天一行,最多每天 3 行,解散时一行一条语句删。开了几年的帮会要上千条,库慢一点就超过前台的 2.5 秒和收尾的 2 秒,整个事务回滚,下一次还是一样多:帮会解散不掉,帮主的数据也清不完。
  - 改法:平时就清。写出新一期进度的那笔事务顺手删同一活动里 8 天没人写过的旧期(`deleteExpiredActivityProgress`),每个活动至多留十来行,解散照旧逐行删也删得完。怎么选要清的行、为什么不会死锁,见 `guild-phase2/92-handoff.md` §12.2 末尾。
  - 解散不能像别的表那样分几次提交:成员、申请和帮会行要一起消失,删到一半的帮会不能让人看见。所以只能让要删的行数本身有上限。
  - 解散的其余几步行数都有上限:成员最多 100 人,待审申请最多 200 条(见下一条),历练只删进行中的对局,灵脉和守旗各几行。
- 离帮单独提交一批,待审申请的上限收到一批以内(2026-12-22 核对上一条时查出,同日改;未编译、未运行):
  - 问题:方案第 3 条说「每一轮至少提交得了一批」,帮会的第一批保证不了。原来离帮之后,同一个事务接着删 200 行 seq 或计数。帮主注销而帮里只剩他时,这个事务还要逐行删完本帮的待审申请,配表校验又允许配到 500 条。加起来近八百条语句,平均每条 2.5 毫秒就到 2 秒:第一批提交不了,后面的永远轮不到。现在配的是 50 条,共三百多条语句,每条慢到 6 毫秒左右才会碰到。
  - 改法:离帮(连同让位、解散)和他的申请做完就提交,下一批才删他自己的其余行。他的守旗槽位也挪进离帮这一批:踢人、退帮都是和成员行在一个事务里删的,分批之后它却落到了最后一批,中间帮里会留着一个已经不在的人守旗、占着名额,别人还打得到他。待审申请的校验上限从 500 收到 200,和一批用同一个常量(`maxPendingPerGuild = rolefence.PurgeBatchStatements`)。最重的一批约三百条语句,每条 5 毫秒是 1.5 秒。前台解散帮会也跟着有了同一个上限。
  - 还有一个好处:离帮那一批锁着全帮共用的帮会行,现在不捎上他自己的几百行,帮里其他人少等一会。
  - 否决的做法:解散之前先分几次删申请。那时帮会还在,边删边有人申请,申请人会看到自己的申请莫名消失;为一个没人会配的值多写一段循环,不值得。
- 为什么这样选:
  - 根子是「一轮没做完就全部作废」。改成做多少算多少之后,数据再多也只是多花几轮,不会卡死。
  - 上限按语句数定,不按行数:耗时由往返次数决定,而一行要几条语句各表不同。
  - 逐行清的表清过就提交,不等满一批:几张表都差一点满的时候,等满一批会把几百条语句连进一个事务,又回到超时。收件箱的作废例外,它后面只剩一条去标识语句,满了才提交。
  - 没有新表、新线程、新的后台任务,进程之间也不共享进度:下一轮落到哪个副本都一样,加减副本不用改任何东西。
- 漏洞分析:
  - 两批之间不会长出新行:写他的数据都要先锁护栏副本,看到墓碑就拒绝;每一批开头也重新锁副本、复核是墓碑。残局的闯关记录是别人写的,不看他的副本,所以先锁残局行再删记录;全删完的那个事务里接着删残局行。
  - 两个副本同时清同一个角色:在副本行锁上一批一批排队,后来的只看到剩下的行。
  - 两名互为宿敌的角色同时清:可能互等,数据库让一方回滚那一批,下一轮重来。
  - 清到一半进程崩溃:小表那一行还在,后台接着清。
  - 帮会离帮那一批提交了、后面的没做完:缓存失效和推送跟着离帮那一批已经跑过,下一轮他不在帮,从他自己的行接着清,不会再推一次。
  - 问道赛按赛季逐季清(`purgeTournamentTx`),不用分批:每季没参加过的 4 条语句,参加过的约 7 条;56 天一季,开五年约 33 季,每季都参加过也就两百多条。
- 被否决的做法:
  - 把 2 秒加长:总有更大的角色超过它;事务越长,占着锁挡别人的时间也越长。
  - 另存一张进度表或游标:剩下的行已经说明了进度,多记一份就多一处要对齐。
  - 一条大语句删完:几万行的大事务占锁、占内存;要同时动两张表的也写不成一条。
  - 各服务自己看还剩多少时间、快到点就提交:六个服务各写一遍,漏一个就又卡住。放在共用框架里只写一次。
  - 各服务另起后台清理任务:删角收尾已经有一个会重试的后台循环,不用再加六个。
- 代价与边界:
  - 数据多的角色会有几秒到几分钟处在「清了一半」的状态。他已经是墓碑,没有人再用他的数据;别人看到的是他的痕迹分几次消失。
  - 一轮没清完照样记一次收尾失败,告警可能响一次。看参与者日志 `[role-fence] purge failed` 的 `committed_batches`:大于 0 是在往前走,一直是 0 才是卡住。
  - 上面的耗时是按语句数和往返时间估的,没有实测。
- 用例(都没运行):
  - 框架 `TestPurgeRemovedRoleCommitsBatchByBatch`:中途失败只丢正在跑的那一批,下一轮接着清;一直有剩时到点就停。
  - 六个服务各一条「行数超过一批,一次调用清得完」。好友、邮件、match 三条还先只提交第一批,核对停在那里数据也对得上;帮会那条核对离帮单独一批、只发生一次、守旗槽位跟着一起没了:`TestTiDBFriendPurgeRemovedRoleWorksInBatches`、`TestTiDBRoleFencePurgeWorksInBatches`、`TestTiDBMailPurgeRemovedRoleWorksInBatches`、`TestTiDBRolePurgeClearsReviewsInBatches`、`TestIntegrationInboxPurgeRemovedRoleWorksInBatches`、`TestPurgeTiDBRemovedRoleWorksInBatches`。
  - 帮会最重的一批:待审申请排满 200 条时帮主注销、整帮解散 `TestTiDBRoleFencePurgeDisbandsSoloGuild`;配到 201 条拒绝启动 `TestValidateGuildTables`。
  - 作者删热门残局 `TestPurgeTiDBAuthorDeletesPopularPuzzleInBatches`;原来这个前台删除没有真库用例。
  - 活动进度的旧期:`TestActivityIT_NewPeriodClearsOldPeriods`(该清的清掉、一次最多 10 行、别的活动和别帮不动)、`TestActivityIT_LongEventKeepsItsProgress`(档期还没结束的不清)、`TestActivityIT_TrialLateResultKeepsItsDayCap`(迟到的历练结算不会多发资金)。

### 6.2 清单

清单是这一节的两张表合起来:主表按服务写做法和理由,后面「按表名补登」补上主表没点名的表。凡有玩家号、账号、名字、第三方标识、IP 或设备号这类列的表,表名都要出现在这一节,由 `tools/scripts/check_account_deletion_inventory.py` 守着(CI 每次提交跑;谁加表谁归类)。

| 服务 / 库 | 删除 | 保留(去标识)与理由 |
|---|---|---|
| login | 令牌家族、登录态、设备集(`RevokeAll`、下线、TTL);会话记录(`player_locator.MarkOffline`,§7.2) | 口令凭据 `user_accounts`:口令账号由运维开通,App 内不能注册,login 只读这张表;要删走运维工单 |
| 官方通行证(Casdoor,只对 `passport_` 账号) | 通行证里的用户整行:邮箱、手机号、口令哈希、口令历史、第三方绑定;它在通行证的令牌与会话同时作废(§4.5 第 3 步,[官方通行证](official-passport-registration.md) §3.5) | Casdoor 的 `verification_record`(发过的验证码,含收件地址)与 `record`(接口审计日志)不随用户删除,按隐私政策写明的保留期定期清理(通行证生产清单) |
| data_service 目录 | 账号行(§4.5)、全部 ref;角色行变墓碑(`account` 置空,`player_id` 永不复用);名字登记(现有收尾) | 墓碑行;`player_route`(路由与「区里建过多少角色」的计数要它);回执(只有摘要) |
| data_service 存档库 | 这名玩家的全部 `player_store` 行(含写权行) | — |
| data_service 流水库 | — | `player_snapshot`(存档快照,审计保留期缺省 30 天)、`transaction_log`(缺省 180 天)由现有的 `RunAuditRetention` 按期删;`gm_recall_*`、`rollback_audit*`、`player_debt`:回收审计。都是防欺诈、回档举证用,只有 `player_id`,账号已无法还原;隐私政策写明保留期 |
| friend | `friend`、`friend_request`、`friend_block` 里这名玩家在任一侧的行;`friend_capacity` | — |
| guild | `guild_member`、`guild_player_state`、`guild_application`、`guild_daily_counter`、`guild_player_op_seq`、`guild_client_request` 里这名玩家的行;他还是帮主时自动让位,帮里只剩他就解散帮会(§6.3)。帮战个人数据一起删(2026-11-27 补):`guild_war_garrison` 他那一格守旗快照(含名字与战斗快照)、`guild_war_player_state`、`guild_war_credit_owed`(给他的帮战待入账,钱随角色作废,与转换循环见到墓碑时放弃同一结论);删角触发的解散与 `DisbandGuild` 一样,提交之后释放该帮占领的灵脉 | 终态的 `guild_asset_op` 与历练记录:资产审计,也是其他成员的活动历史(2026-12-22:历练结束 101 天后整组清掉,帮战对局与恩怨墙入账闸门同样只留 101 天,见[横向扩展设计](horizontal-scale-logical-db.md) §8.7「只增不减的表要有保留期」);`guild_jianghu_grudge_applied`:按对局记「这一局恩怨墙只入账一次」,只有对局 id 与时刻,删了重放会给对手帮再算一次(2026-11-26);`guild_war_battle` 对局记录(双方多名玩家共有)与 `guild_war_bounty` 追杀令(只有 player_id,终态行到期 30 天后由保留期清理删掉,`PurgeTerminalBounties`);帮派恩怨墙 `guild_jianghu_grudge_record`(每帮最近 20 场,含双方队长名):两个帮会共有的对局历史,同 `guild_war_battle` 保留,随新战绩滚出;`guild_jianghu_rival_summary` 只有帮会级统计与帮名,不含玩家(2026-11-30) |
| mail | `mail_box`、收件人是他的 `mail_message`、`mail_state`、`mail_player_op_seq`、已封存活动(state=2)里的 `mail_campaign_recipient`;清理之后再寄给他的个人邮件在发件事务里锁他的副本复核,拒收(`kMailRecipientDeleted`,发件方按终态处理,理由见 §6.4) | 终态的 `mail_asset_op`:资产审计;**还在导入的活动名单里他那一行**:封存要核收件人行数等于导入人数,删了整份名单封不上,别人的奖励也发不出去 |
| player_inbox | `player_inbox_stream`;`player_inbox_item` 的载荷、操作者、备注与原账号(去标识,2026-12-05 起不再整行删除);赠礼域与 Battle 结算域还在 PENDING 的条目先作废(`finalized_by=ROLE_REMOVAL`):赠礼到账同一事务记退款发件行、由退款循环退回送礼方,欠他的退款随账号作废;Battle 结算随角色作废,不退给任何人(2026-12-07,[收件箱](player-inbox-service.md) §6.2「好友赠礼退款发件表」、下文「已完赛、只等结算的一局」) | `player_inbox_audit`;`player_inbox_gift_ledger`(好友赠礼台账,2026-12-21:只有编号、金额和标的,不存名字;付款可能在注销之后才被撤销,撤回要按送礼方查,[资产接缝](fair-monetization-v2-asset-seams.md) §7.2);`player_inbox_item` 去标识后的收据(唯一键、seq、摘要、终态):同 `match_rating_applied`,删了生产方在墓碑之后重投就分不清收过没收过,凭「没收过」退款的好友赠礼会把已送达的再退一次;墓碑之后入箱对没收过的请求回 `kPlayerInboxRoleRemoved`([收件箱](player-inbox-service.md) §6.2、§9.1) |
| trade | `trade_favorite`;卖家信用档案 `trade_seller_credit`(账号、最近的来源地址、常用设备与常用网段,被清 0 时留的底也在这一行);他作为买家写过的评价 `trade_seller_review` 抹掉账号、IP、设备与评语,订单号与评分留着(2026-12-22 补) | 核实过的违约与拒付凭证 `trade_seller_violation`(2026-12-22 归类;撤销过的也留着,撤销的依据记在同一行)、终态的 `trade_listing`、`trade_commerce`、`trade_asset_op`:与交易对手共有的成交记录,防欺诈与对账;合同里原身份的账号串一并保留,隐私政策写明;**`trade_player_op_seq`**:模块以「seq 行永不删除」做锁分析,`TestSeqTableRowsAreNeverDeleted` 守着,只是按玩家的计数 |
| match(含组队) | `match_rating`、`match_network_profile`、`match_player_battle_report`(随之用 `releaseBattleReportsTx` 给共享战报减引用)、已到期的 `match_role_occupancy`、终态的观战与意图行(`match_spectator_head` 只在他已没有观战意图时删)、终态的 `match_join_intent`、`team_action_receipt`、他写的战斗剧本 `match_battle_script` 与选用 `match_battle_script_loadout`(选用只指向本人剧本或官方剧本,没有别人的引用)、论剑个人表 `match_ranked_player_prefs` / `match_ranked_player_season` / `match_ranked_reward` / `match_ranked_battle` / 本人侧 `match_ranked_rivalry`(利用宿敌对称性按精确主键清空对端镜像行 `opponent_name`、并清空 `match_ranked_featured_build.featured_player_name`,零全表扫描);天墉生死状个人数据(2026-11-30 补):本人的恩怨录 `match_grudge_relation` 与交手摘要 `match_grudge_log`、他发起的同目标冷却与每日计数 `match_jianghu_duel_cooldown` | 对局报告、结算、匹配票原件:多名玩家共有;他已完赛、只等结算执行的票在收尾里释放成 4(行保留),这一局他本人的结算随角色作废,发件箱销成 `dispatch_state=3`(2026-12-07,下文「已完赛、只等结算的一局」);**`match_rating_applied`**:按对局记「这一局评分只入账一次」,不是按玩家,删了重放会给同局其他人再算一次分;`match_grudge_applied` 同理,按对局记「这一局恩怨录只入账一次」(2026-11-26);`match_ranked_featured_build` 全局流派统计行保留(已清空被删角色展示名);`team_membership` 离队墓碑(组队 epoch 不能回退);`match_battle_script_review` 剧本审核流水:审核留痕(谁审了哪一版正文),按审计保留 180 天后删(按审核时刻算,配置 `BattleScript.ReviewRetentionDays`,`docs/design/battle-script.md` §6.4);别人恩怨录里指向他的镜像行(`match_grudge_relation` 里 `peer_player_id` 是他的行)只清名字 `peer_name`,胜负、连胜与对方的交手摘要是对方自己的历史,照留(按 `peer_player_id` 索引找全,2026-11-30);别人对他的生死状冷却行只有双方 id 与时刻,是对方的数据;生死状战书 `match_jianghu_duel_invitation`:两边共有的成局原件(含双方账号串与成员快照),同匹配票原件保留;隐私政策写明保留期 |
| payment | — | 订单与支付流水:法定保留(税务、退款争议);未成年人额度行 `payment_spend` 只有身份摘要,随订单的合规保留 |
| chat | — | 世界频道与私聊原件按现有 TTL 30 天过期;滥用举证要用,隐私政策写明 |
| rank | 评级榜(match 是唯一的玩家榜生产者)上他的条目:match 的清理在删评分行的同一事务里,按他有评分的计分模式各写一行 `match_rank_removal`(事务发件箱);投榜循环调 `RemoveRankEntry`(rank 同一事务删分并立墓碑,迟到的旧批次带不回他),确认后删行;榜已封、已隐藏或不存在按摘完处理。发给他的榜单奖励邮件被拒收(`kMailRecipientDeleted`)时直接转放弃,不重投、不报人工(步骤与理由见 §6.4) | 已封榜的快照:是当期结算的凭证 |
| 玩家域 Redis | 会话键(`MarkOffline`)、位置与位置修订(`LeaveScene`;墓碑先写下、场景后放完也收得了尾,见 [location-release-binding.md](location-release-binding.md) §20);名字、展示缓存由删角收尾失效;挂机月卡投影到期自动消失(`EXAT`),同步摘要 30 天、已确认位点 7 天、交接标记 5 分钟、持有者租约 15 秒按 TTL 消失 | 永久的单调计数:`login_generation`、`location_revision_floor`、`owner_epoch`、`handoff_fence`。它们只有 player_id 和一个计数,保证同一 id 的代次永不倒退,与目录里永久保留的角色墓碑、`player_route` 同类 |
| Kafka、日志 | — | 按 topic 保留期与日志保留期滚动删除;日志里账号只记掩码(`MaskAccount`) |

表名取自 `proto/*/` 下的现有表声明,落码时逐表核对过主键与按玩家的列(2026-11-19,各服务的 `role_fence_purge.go`)。friend 删关系时同一事务给对端的 `friend_count` 减数;guild 的人数是锁内 COUNT,没有计数列;guild、mail 里「状态行 / seq 行建出后永不删除」的前提只对在役角色成立也够用:用到它们的事务都先锁这名玩家的护栏副本,墓碑之后一律被拒,`player_id` 又不复用。

**按表名补登(2026-12-22)**:主表没点名的表。「删」都在那个服务的删角收尾(或账号收尾)里做;角色收尾分批,一批一个事务(§6.1)。

| 服务 / 库 | 处置 | 表与理由 |
|---|---|---|
| data_service 目录 | 删 | 账号收尾 `FinishDeletion`:账号行 `account_directory`、可交易额度 `account_role_tradable_quota`、第三方渠道与 open_id `account_channel_identity`。角色收尾:`account_role_ref`、名字登记 `player_name` 与 `player_name_owner`、改名过程 `account_role_rename`、删角过程 `account_role_removal` |
| data_service 目录、各参与者库 | 变墓碑 | `account_role`,以及每个参与者库里的护栏副本 `role_fence`:账号置空,行永久留着挡迟到的写 |
| data_service 目录 | 保留 | 入场登记水位 `account_role_admission`:只有 player_id、代次与场景实例,删了旧登记能复活。角色买卖收据 `account_role_trade`、`account_role_transfer_receipt`:含双方账号串与过户当时的角色原件,同 `trade_commerce`(成交双方共有,纠纷与防欺诈凭证,隐私政策写明) |
| scene_manager 归属库 | 保留 | `owner_record`:归属代次永不倒退,只有 player_id 与节点名;`owner_transition_log`:切换流水,90 天 TTL |
| guild | 删 | `guild_emblem_refund_owed`:帮徽买断的待退款,钱随角色作废 |
| guild | 保留 | `guild`:帮主让位或解散(§6.3);历练的大厅与开局原件 `guild_trial_lobby`、`guild_trial_lobby_slot`、`guild_trial_launch_role`(含成员账号串)、`guild_trial_battle`:别的成员共有的活动历史,结束 101 天后整组清(占位表一人一行,只有玩家号和大厅号,不清);`guild_trial_reward_owed`:有行就挡住删角,走到收尾时已经没有;`guild_war_weekly_progress`:帮会每周战功,功臣只记 player_id,开新一周时删掉本帮往周的 |
| match(含组队) | 删 | 终态的 `match_spectator`、`match_spectator_intent`;本人的试炼约战帖 `match_trial_challenge_card`;本人出的残局 `match_tactical_puzzle`(连同别人在上面的闯关记录)与本人的闯关记录 `match_tactical_puzzle_clear`;问道赛里本人的助威 `match_tournament_cheer`、竞猜 `match_tournament_prediction` 与 `match_tournament_predictor`、奖励 `match_tournament_reward`、收到的邀请 `match_tournament_invite` |
| match | 只清名字 | 问道赛的本场 MVP `match_tournament_match`、队员行 `match_tournament_member`、决赛 MVP 与冠军名单 `match_tournament_season`;论剑赛季榜首 `match_ranked_season`。战绩是全队、全场共有的,player_id 留着 |
| match(含组队) | 保留 | `match_tournament_squad`:队名是全队的,队长只记 player_id;他在的草稿队按退队处理,已报名的队把队长交给队友(2026-12-22 补,见下文「问道赛与论剑」);整队、点名开局、切磋的原件 `team_launch`、`match_direct_intent`、`match_challenge_invitation`:双方共有,含账号串,同匹配票原件;`match_manual_resolution`:人工处置的审计,带当时的成局原件;`team_invite_index`、`team_application_index`:没过期就挡住删角,过期行只有两个编号 |
| player_inbox | 退完就删 | `player_inbox_gift_refund`:欠他的随收尾删;他是受赠方的,退给送礼方之后删。只有双方 player_id 与金额 |
| payment | 保留 | `payment_intent`、`payment_txn`:法定保留 |
| rank | 摘榜 | `rank_score` 删分,`rank_removed_entry` 立墓碑挡迟到的批次;`rank_snapshot`、`rank_mail_reward` 是封榜结算的凭证,只有 player_id 与名次,保留 |
| chat | 30 天 TTL | `chat_send_authority`(发言原件,含账号串)、`chat_world_retraction`、`chat_report`、`chat_repeat_event`、`chat_private_daily_target`、`chat_platform_recheck`、`chat_platform_recheck_claim`、`chat_platform_recheck_done` |

**清单补齐,查出三处真漏删(2026-12-22,清点读量时顺带核的;未生成、未编译、未运行)**:
- 问题:
  - 没有机制保证新表会归类。补查时光 proto 里就有 41 张带玩家信息的表不在清单里,其中三处真的没删:卖家信用与评价(账号、IP、设备、评语);第三方登录标识 `account_channel_identity`(open_id);群仙问道赛的九张表和论剑榜首(他的名字、助威、竞猜、奖励)。
  - 有两处就算删了也会被写回来:买家在墓碑之后 7 天内评价、或挂着的合同这时结案,旧代码会拿合同里的旧账号给他重建信用档案;一次登录读过账号行、还没写渠道身份时账号收尾提交,随后那次写会给已注销的人留下一行没有主人的 open_id。
- 方案:
  - 卖家信用:`RolePurge` 删档案、给他写过的评价去标识;改信用的写者都先锁护栏行,见到墓碑就拒绝([聚宝斋](jubaozhai-market.md) §15.12)。
  - 第三方登录标识:`FinishDeletion` 同一事务里删;`UpsertChannelIdentity` 要写时先锁账号行,行不在就不写,没变化时只做一次无锁读,登录路径照旧不碰行锁。
  - 问道赛与论剑:`purgeTournamentTx`(`go/match/internal/authority/tournament_purge.go`)删本人的行、清共有战绩里的名字。(2026-12-22 补)只清名字不够:草稿队里留着一个不在了的人白占名额,他要是队长,这队再没人能邀人、报名;已报名的队走了队长,没人能按开始、换阵。所以草稿队按退队处理(成员行删掉、队长交给队友、最后一人就解散并放出队名),已报名的队名单不动、队长交给还有名字的队友,和帮主注销交给继任者(§6.3)是同一个规矩。锁序是赛季 → 战队 → 其余,问道赛的写入口全部先锁本人的护栏行,扫源码的单测 `TestTournamentPlayerWritesLockTheFenceFirst` 守着,见 [smoke-only-defect-gates.md](smoke-only-defect-gates.md) 第 7 节 B「锦标赛第四次复读」。决赛落定与收尾都先锁赛季行;定论剑榜首要先锁他的赛季行,收尾先删掉那一行再清榜首名。按 MVP 找对局走新加的索引 `match_tournament_match(mvp_player_id)`,列入启动核对。
  - 静态检查 `tools/scripts/check_account_deletion_inventory.py`:列名像玩家身份的表没写进本节就红。
- 为什么这样选:沿用已有口径,本人的行整删,和别人共有的只去掉名字。「清掉之后不会写回来」靠写者与清理锁同一行(护栏行、账号行、赛季行),不靠先后次序,也不靠等一段时间。检查只认列名:多报一张表只是多写一句理由,漏报一张就是漏删。
- 被否决的做法:
  - 让检查去核 purge 代码里有没有对应的 `DELETE`:各服务拼语句的写法不一,核不准。删没删由各服务的真库用例证明,检查只管归没归类。
  - 信用档案只抹账号、IP、设备,分数留下:分数只有这名卖家自己用,角色没了就没有读者。
  - 他写过的评价整行删:对方的好评数会和明细对不上;留下的订单号与评分指不到人。
  - 登录写渠道身份时先看账号行在不在、不加锁:看到行在、随后行被删,照样写回来。
- 代价与边界:
  - 第三方登录第一次记渠道身份时多锁一次账号行;之后没变化只有一次点读,省掉了原来每次登录都做的一次写。
  - 问道赛本季还没结算时删角,之后结算会再写一行只有 player_id 的奖励;战果死信人工重放可能把 MVP 名写回。7 天冷静期远长于正常的结算与重投,同论剑的口径,接受。
  - 用例:`TestTiDBRolePurgeDeletesFavoritesAndKeepsTradeRecords`、`TestTiDBSellerCreditRejectsRemovedRoles`、`TestTiDBAccountDeletionLifecycle`、match `role_fence_purge_native_test.go`、`tools/scripts/tests/test_account_deletion_inventory.py`。

**帮战个人数据补进 guild 清单(2026-11-27,数据覆写审计 r2 第 4 轮顺带发现,未编译)**:
- 问题:guild 的删角收尾只删帮会六张表。帮战的守旗快照 `guild_war_garrison`(他的名字、等级、外观、宠物名与战斗快照)、个人帮战状态 `guild_war_player_state`、帮战待入账 `guild_war_credit_owed` 都留着;删角触发的解散也不释放该帮占领的灵脉,已解散的帮会一直占着旗。
- 方案:`PurgeRemovedRole` 在删完幂等键之后按锁序 14 → 16 → 24 删这三张表里他的行(`purgeWarRowsOfPlayer`,只按他自己的键;2026-12-22 起守旗槽位随离帮那一批先删,这里兜底,见 §6.1);logic 的提交后动作在解散时调 `CleanupGuildWarOnDisband`,与 `DisbandGuild` 同一处理。用例:`TestTiDBRoleFencePurgeDeletesPlayerRowsAndKeepsHistory` 补三张表(他的删光、别人的不动)。
- 为什么这样选:三张表都只属于他,写它们的入口要么先锁他的护栏副本(墓碑之后被拒),要么先锁成员行(他已离帮),按锁序排在帮会表之后点删不会成环;待入账行本来就会被转换循环按墓碑放弃,收尾里直接删只是不留到下一轮。
- 被否决的做法:离帮时那样在提交之后另调 `RemovePlayerGarrison`。那是尽力而为,失败了快照里的名字就留下,不满足注销「真删」。释放灵脉仍放在提交之后,是与正常解散一致、不在清理事务里按非索引列扫灵脉表。
- 代价与边界:释放灵脉失败只丢日志,与 `DisbandGuild` 相同,灵脉要等下一次被打下才换主;有人恰在收尾同时给他发追杀令,`PostBounty` 会给他重建一行空的个人帮战状态(只有计数,没有名字),不影响注销。

**天墉生死状恩怨数据补进清单(2026-11-30,换电脑交接单 `claude-session-leftovers` §1.1,数据覆写审计 r2 第 4 轮顺带发现,未编译)**:
- 问题:match 的删角收尾不碰 `match_grudge_relation`(宿敌名单,存对端名字)、`match_grudge_log`(交手摘要)与 `match_jianghu_duel_cooldown`(他发起的冷却与每日计数);别人的恩怨录里还以他的名字列着他;guild 的恩怨墙 `guild_jianghu_grudge_record` 存了双方队长名;本节清单没给这几张表归类。
- 方案(`go/match/internal/authority/role_fence_purge.go` 的 `purgeJianghuGrudgesTx`,在 `PurgeRemovedRole` 同一事务里):
  - 本人的宿敌行、交手摘要整删;他发起的冷却与每日计数行(主键以他开头)进整删清单;
  - 别人恩怨录里指向他的镜像行只把 `peer_name` 置空(客户端已对空名字显示「道友 <id>」),胜负、连胜与对方的交手摘要照留;
  - 镜像行按新加的二级索引 `match_grudge_relation(peer_player_id)` 普通读出完整主键,再按 (player_id, owner_revision) 升序逐行主键点更新;启动核对 `CheckCandidateIndexes` 登记这条索引,旧库缺它拒绝接流;
  - 按局记的 `match_grudge_applied` 保留(同 `match_rating_applied`);
  - guild 恩怨墙保留:两个帮会共有的对局历史,同 `guild_war_battle`。
  - 用例:`TestPurgeTiDBRemovedRoleDeletesGrudgesAndClearsHisNameInOtherLists`(含「他已裁掉、对方还留着」的那一行)、`TestTiDBCandidateIndexesRequireGrudgePeerIndex`。
- 为什么这样选:恩怨录是玩家个人的数据,别人恩怨录里他的那一行是对方自己的交手历史,只去掉他的名字 —— 与论剑宿敌账本同一口径(本人侧删、对端镜像行清名字)。镜像行不按他自己的宿敌行回查:两边各自只留最近 50 位宿敌,他裁掉的对手可能还留着他,回查会漏;加一条单列索引,写入成本只是每局两行的一个索引项。读用普通读、改用主键点操作,守本库「锁定语句只做完整主键点操作」;墓碑之后他不会再成局,写这些镜像行的只剩对方的「一笔勾销」与入账裁剪,都是单行,按同向升序加锁不会成环。
- 被否决的做法:
  - 只按他自己的宿敌行回查对端(Java 版 `purgePlayerData` 的做法):裁剪之后不对称的那几行会漏掉,他的名字留在别人的名单里。
  - 镜像行整删:那是对方的交手历史,删了对方的恩怨录少一位宿敌、连胜统计也断。
  - 恩怨墙的队长名换成占位名:墙上只存名字、不存队长的 player_id,按人找不到这些行;要补两个玩家号列与两条索引,而同类的 `guild_war_battle` 对局记录(汇总里也有双方名字)已定为保留,两处口径一致;墙每帮只留最近 20 场,会随新战绩滚出。
- 代价与边界:
  - 旧库(本地、Docker 调试栈)的 `match_grudge_relation` 已存在时,迁移不补索引,match 启动核对会拒绝接流:要按迁移计划补这条索引或重建该表(项目未上线,可清表)。
  - 他的名字在帮派恩怨墙上留到被新战绩挤出;生死状战书原件里的账号串与成员快照按共有原件保留,隐私政策写明。终态战书目前没有保留期清理(与注销无关的数据生命周期问题,另记)。
  - 删角之后若有人手工重放很早以前的对局结果(死信重放),入账会给他重建恩怨行:入账不看护栏副本;按局闸门挡住的是同一局的重复入账,挡不住从没入过账的旧局。正常情况下 7 天冷静期远长于结果消息的重投窗口。
  - Java 版 `purgePlayerData` 只按本人宿敌行回查对端,已在 Java 仓 `PARITY.md` 登记待做。

**已完赛、只等结算的一局不再挡注销(2026-12-07,好友赠礼退款窗口一并查出,另一窗口当天修;未生成、未编译、未运行)**:
- **2026-12-13 修订**:整队那一半已改掉——建房成功就把整队单关成 5(`FinishTeamLaunchTx`),不再有「整队停在 4、等全员结算才关单」,也就不需要给删角开整队例外、让关单认墓碑。下面涉及整队的几处已就地改成现在的做法,旧做法各留一句;票、收件箱与发件箱的做法没变。分析见 [cross-zone-matchmaking.md](cross-zone-matchmaking.md) 文末「2026-12-13：建房成功就关整队单，上一局的票当场释放」。
- 问题:参与者的票在建房成功时就置 3;一局打完,Match 在 COMPLETE 终局的同一事务给每人写一行个人结算发件行(`match_battle_settlement_source`,`dispatch_state=1`);票要等他本人的 Battle 结算条目被 scene 执行(收件箱 APPLIED)、发件箱确认之后才释放成 4。冷静期和执行期他进不了游戏(§4.3),这条结算永远执行不了:收件箱的 Battle 条目与他的票(3)一直算挂起,预检与执行都被 `player_inbox_item` / `match_authority_ticket` 挡住;Battle 域运维作废两种模式都拒,运维没有解围办法,24 小时后只剩逾期告警(§4.5 第 5 步),触碰「账号真注销」红线。战斗中掉线之后再没上线的玩家走客服注销,执行期踢线落在战斗结束与结算执行之间,都会这样。(12-07 原文还有整队一半:当时整队开战建房后停在 4,要全队的票都到 4 才关成 5,所以 `team_launch_role` 也挡注销,还连累队友的入队与历练;12-13 起建房成功就关单,这一半不存在了。原文说「COMPLETE 的同一事务把票置 3」不准:票在建房时就是 3,COMPLETE 只在抢先到达时补 2 → 3。)
- 方案(各自看墓碑收尾,不互相等):
  1. 准备删角(删角令牌,含申请时的试探)放行「已完赛、只等结算」的这一局,别的照旧:
     - match `RoleFencePending`(`go/match/internal/authority/role_fence_pending.go`):票 `state=3` 且这一局(`formation_id`)有 COMPLETE 终局(`match_battle_completion.decision=1`),不算挂起。两个条件缺一不可:票在建房成功时就是 3,只看状态分不出还在打还是已经打完,加上 COMPLETE 终局才是「已完赛、只等结算」。票 1/2、没关单的整队、NULL 与未知状态照旧挡。(12-13 修订:原来还放行「整队 launch 与成员行都是 4 且有 COMPLETE」,已随建房成功就关单删掉;原文的理由「只有 COMPLETE 提交把票置 3,只有成局 COMPLETE 之后的收尾把 launch 置 4」写错了,判据本身一直带着 COMPLETE 条件,结论不受影响。)
     - 收件箱 `RolePending`:Battle 结算域里还在 PENDING 的条目不算挂起,与赠礼域同一份判据 `removalVoidedItemSQL`(也是收尾作废的范围);NULL、未知状态照旧挡,GM 处置域照旧挡。
     - 过户(非删角令牌)全部照旧挡:结算属于原主人,要先执行。过户还要挡在途的个人结算(同日复核时补上):match 个人结算发件行 `match_battle_settlement_source` 的 `dispatch_state=1`(还没入箱,或已入箱、发件箱还没确认 APPLIED)算挂起,blocker `match_battle_settlement_source`。ABORT 的作废结算在 ABORT 里就把票放回 4,票挡不住这一段;过户之后原件带着的旧主人核不过,这一行就永远投不出去、也销不了账。删角不挡它(墓碑之后发件箱销成 3);0 旧归档、2、3 不挡,NULL 与未知状态两边都挡。按玩家查走新加的 `(player_id,dispatch_state,battle_id)` 索引,列入 match 启动核对的必需索引(`CheckCandidateIndexes`)。
  2. 墓碑之后的收尾(各自的 `PurgeRemovedRole`,2026-12-22 起分批,§6.1):收件箱把这些条目改 VOIDED、`finalized_by=ROLE_REMOVAL`(`voidOpenItemsOfRemovedRole`),再照常去标识;match 把他的票 3 → 4(`RoleFencePurge`,行保留),同局别人的票、结算发件行与整局原件不动。
  3. match 个人结算发件箱(`outcome_outbox.go`):收件箱答 VOIDED,或答「角色已删除、从没入箱」(`kPlayerInboxRoleRemoved`、seq 0),都销成 `dispatch_state=3`、不再投,计数 `outcome=role_removed`。后一种答复只在这一行从没入过箱(`inbox_seq=0`)时才合法;已入箱的行得到它,或答复带着 seq / 状态,按收据不符处理、留着重投。
  4. 收件箱在墓碑之后答 Battle 原件(Enqueue 与 Lookup 同答):有永久收据按收据答 seq 与状态(收尾之前 PENDING、之后 VOIDED),核原件只核玩家、原修订号与内容(去标识后原账号为空);没有收据回 `kPlayerInboxRoleRemoved`,不建条目([收件箱](player-inbox-service.md) §6.2「已完赛、只等结算的 Battle 条目不挡删角」)。
  5. (12-13 已删)match 关闭已完赛整队时认删角成员的墓碑:当时的关单循环 `closeCompletedTeamLaunchOnce` 要等全员的票到 4,所以给它开了认墓碑的口子(`rolefence.Expect.AllowRemoved`)。12-13 起建房成功就关单,这个循环和这个口子都不在代码里了;队友从建房那一刻起就只看自己的票,与他注销不注销无关。
- 为什么这样选:
  - 这一局他本人的结算只改他自己的存档,角色删了存档就删了,执行与否不影响任何别人;同局别人的结算各自照常执行。等它执行,注销就永远完不成。
  - 两处(收件箱、match 票)都只看「护栏副本是墓碑」这一个不可逆的事实,收尾先后与重试不改变结论,不需要跨服务协调(12-07 原文是三处,第三处整队关单已删,见方案第 5 条)。match 收尾不碰结算发件行:发件箱从收件箱的签名答复得到终局,与正常 APPLIED 销账走同一条路,发件行只有发件箱一个写者。
  - 只放行已完赛的:进行中的这一局还会写他的结果,删角不能抢在它前面;它自己会结束,结束之后就落进放行的那一种。判据只认确切状态加 COMPLETE 终局,NULL 与未知状态照旧挡,与现有挂起判定同一口径。
- 漏洞分析(逐条核过):
  - 收尾先后:收件箱先作废、match 后释放票,或反过来,结论一样。发件箱在收件箱收尾之前查到 PENDING 按退避重查,收尾之后查到 VOIDED 销账。
  - 墓碑之后第一次投递:收件箱没有收据回「角色已删除」,墓碑永久,之后不可能再建条目,销账就是终局。首投其实已经入箱、只是 match 没记下 seq 就崩溃的那一行,重投时收件箱按收据答 seq 与状态,不会误判成「从没入箱」。
  - 删角准备与提交之间(副本冻结):收件箱对原件回可重试的错误,发件箱留着重投;没有一处提前作废。冷静期里副本不冻结(执行时才冻结)。(12-13 修订:原文还写了关单在冻结时回错误、冷静期里按票 3 等着;那个关单循环已删。)
  - 撤销注销(申请时试探放行,之后撤销):试探什么都不改,票仍是 3、条目仍是 PENDING,他再上线照常执行结算、释放票。
  - 过户:令牌不是删角令牌,票、整队与收件箱条目的判据没变;不会出现过户之后的角色身上挂着作废的结算。复核时另查出一段原来就漏挡的:ABORT 的作废结算票已放回 4、只剩发件行在路上时可以过户,之后这一行永远核不过原主;已补上发件行挡点(见上文方案第 1 条)。
  - 第二个过户漏挡的变体同样补上:作废条目已在收件箱 APPLIED、发件箱还没查到(按退避最多 5 分钟)时过户,之后 Lookup 同样核不过原主;发件行 `dispatch_state` 仍是 1,同一个挡点挡住。(12-18 补:「最多 5 分钟」只在发件箱的等待页没有积压时成立,不再上线的玩家留下的行积多了会远超这个数。过户冻结现在遇到这个挡点会当场按玩家向收件箱确认、已执行的销账,不等发件箱;见 [cross-zone-matchmaking.md](cross-zone-matchmaking.md) 文末 12-13 一节「代价与边界」。)
  - Battle 条目终结成 REJECTED / SETTLED_UNKNOWN 让发件箱重查到永远:走不到。scene 执行器对 Battle 结算从不回拒收(坏载荷只延后或停用该域),收件箱 Ack 对 Battle 只认 APPLIED,运维作废对 Battle 一律拒;发件箱见到别的状态按收据不符重投并计 `failed`,只会来自坏数据,由积压告警交人工。
  - 过户或删角冻结中的队友挡整队关单:走不到。关单(建房成功时,`endMatchOnce`)要锁全员护栏,但冻结要先过挂起判定,整队没关(`team_launch_role` 不是 5)时谁也冻结不了;冻结之后也进不了新的整队。(12-13 修订:原文说的是等全员结算的那个关单循环,它已删;结论对现在建房时的关单同样成立。)
  - 运维作废:Battle 域照旧两种模式都拒;VOIDED 只来自删角收尾,所以 Match 把 VOIDED 当「随角色作废」不会误伤在役角色。
  - 独立复核(2026-12-18,Fable 5.2 Max,只读,这一段没有改动):12-07 的两条(删角不等已完赛的一局、过户挡在途的个人结算)当时在 Opus 5.5 上写成,按当前代码重新核了一遍,成立。
    1. 发件行 `dispatch_state` 的写者与挡点取值一一对应:写 1 的只有 COMPLETE 与 ABORT 两处插入;写 2 的是发件箱与按需确认见到签名的 APPLIED;写 3 的是发件箱见到 VOIDED 或「角色已删除」;没有代码写 0。过户挡「NULL 或不在 (0,2,3)」,删角挡「NULL 或不在 (0,1,2,3)」。
    2. 挂起判定先查票、后查发件行,ABORT 在同一事务里放票并插发件行,两条都是锁定读(读已提交的最新值),怎么交错都至少撞上一条。COMPLETE 的票要等发件行到 2 才放(`ReleaseCompletedReady` 的连接条件),票挡着的那一段不会漏。次序不能反:先查发件行、后查票,ABORT 夹在两次查询之间提交就两条都撞不上。
    3. 删角放行 1 之后一定走到终态(2 或 3),依赖的两件事都核过:入箱第 2 步「玩家存在」查的是 `player_route`,删角之后保留(§6.2 清单),不会抢在认墓碑之前回「玩家不存在」;收件箱不删条目行(只删流水位行与退款发件行),已入箱的发件行不会得到「角色已删除」。
    4. 按玩家的索引 `(player_id,dispatch_state,battle_id)`:proto 里声明、Go 生成物已带、`CheckCandidateIndexes` 要求,缺了拒绝接流。
    5. 发件箱每个副本都跑,靠认领(按 `next_retry_ms` 条件更新)与落定时的条件更新保证一行一个写者,不看副本内存。
- 被否决的做法:
  - 删角时放行所有状态的票与条目:进行中的战斗还会写他的结果;NULL、未知状态的行收尾不知道怎么终结,放行之后就在墓碑之后永远挂着。
  - match 收尾直接把他的结算发件行标成已终结:收件箱那边的条目照样要有人终结,两处写同一个结论还要对齐先后;发件行的结论应当来自收件箱的签名答复,只留发件箱一个写者。
  - 放开 Battle 域的运维作废、人工解围:每个这样的注销都要人工,作废之后发件箱仍按「只认 APPLIED」重查到永远。
  - (12-13 改判,现在就是这样做的,而且不限于删角成员)关单不等成员的票:12-07 否决它,理由是「他的票还在 3 时关单,之后再没有入口核他的票」。12-13 复核:票停在 3 本身就是「这名玩家还有一局没结清」的完整记录,不需要整队单再记一遍;他的票由他自己的删角收尾释放,或在他再上线、走到任何入口时当场释放。整队单建房成功就关,不注销、只是不上线的队友也不再连累别人。
- 代价与边界:这一局他本人的结算不执行;审计里留下 `finalized_by=ROLE_REMOVAL` 的 VOIDED 收据与 `dispatch_state=3` 的发件行。发件箱计数多一个低基数取值 `role_removed`。用例:match `role_removal_settlement_test.go`(删角放行与过户照挡、NULL 状态照挡、收尾释放票、建房成功关单后各人只看自己的票、发件箱销账;12-13 换掉了原来的「关单认墓碑」用例),收件箱 `battle_removal_integration_test.go`。Java 版同样要改,已在 Java 仓 `PARITY.md` 登记待做。

提交之后才能做的副作用(缓存失效、摘榜、推送)由清理函数用 `rolefence.OnCommit` 登记,`PurgeRemovedRole` 在登记它的那一批提交成功之后按登记顺序跑(回滚不跑,与调用方的取消脱钩,3 秒预算)。它们可丢:失败只记日志,缓存按 TTL 过期、帮会榜启动时重建、客户端打开界面时重新拉取。guild 用它在提交后失效帮会快照与成员映射、解散时摘帮会榜、给留下的成员推送变化。

### 6.3 帮主

帮主不能离帮(`ErrLeaderCantLeave`),直接删帮主的成员行会留下没有帮主的帮会。分两处处理:

- **申请时让玩家自己处理**:注销预检(`PrepareRoleFreeze` 的 dry_run)里 guild 对帮主回 `guild_leader`,客户端提示「请先转让帮主或解散帮会」,由他自己决定交给谁。判据是 `rolefence.Probing(ctx)`:只有试探带这个标记。运维代办(§4.6,`source=2`)没有玩家可以去转让,data_service 对它去掉 `guild_leader` 这一项(`selfServiceBlockers`),其余挂起照拦。
- **执行时由收尾代为处理**:真正冻结(冷静期满的执行者、运维摘孤儿)不再拦帮主。执行时他已经无法操作,冷静期里也可能被别人转成帮主,拦住只会让删角卡死。墓碑之后的清理里(锁序同退帮:副本 → guild → 状态行 → 成员行),他若还是帮主(`role=3` 或 `guild.leader_id` 是他):
  - 帮里还有别人:持 guild 行锁时成员与职位不变,按职位(长老先于成员)、累计帮贡降序、入帮时刻升序、`player_id` 升序选继任,改 `guild.leader_id`、继任的 `role`,删他的成员行,断言恰好一个帮主;提交后推送「帮主变更」给留下的成员。
  - 帮里只剩他:解散帮会,与 `DisbandGuild` 共用同一段事务内逻辑(删成员、申请、活动进度、在途历练行、帮会行);提交后摘帮会榜(在合服组立墓碑)。
- **转让帮主锁目标的护栏副本**:`TransferLeader` 把目标纳入事务前缀的副本锁(`withRoleTargets`),目标冻结或已删除就拒绝(回「稍后重试」),不会把帮主交给正在删除的人。

这不是替玩家改帮会结构的新规则:帮主角色已经不存在,帮会必须有帮主,规则与按职位、帮贡排序的常见做法一致。

实现上的四个取舍(`go/guild/internal/data/role_fence_purge.go`):

- **怎么区分申请与执行**:参与者的挂起判定(`PendingFunc`)签名不变,`rolefence.Probing(ctx)` 告诉它这一次是不是试探。只有「要玩家自己先处理、执行时由收尾代为处理」的挂起看它,目前只有帮主;其余挂起两种情况一律同样判。不改签名,六个参与者的挂起判定一个都不用动。
- **提交后的副作用**:让位、解散之后要失效帮会缓存、摘帮会榜、给留下的成员推送。这些是 Redis 与 Kafka 的写,不能放进清理事务。清理函数用 `rolefence.OnCommit` 登记,参与者在事务提交成功之后才跑;回滚不跑,失败只记日志,缓存按 TTL 过期、帮会榜启动时重建、客户端打开界面时重新拉取。
- **锁序**:清理照退帮的锁序:副本 → guild → 状态行 → 成员行(多行按主键升序)→ 申请 → 守旗槽位,到这里先提交(2026-12-22 起,§6.1);之后各批按 seq → 每日计数 → 幂等键 → 帮战各表删他自己的行。解散那一支碰过捐献指令、活动进度、在途历练行之后,不再在同一个事务里回头删他的 seq、计数与幂等键;他的申请已随解散一起删掉。他自己的行不会成环:墓碑之后能写它们的入口都先锁他的副本,而副本锁在清理手里;剩下的只有一次只持一行、不等别的锁的后台清理。只剩他一个人的帮会解散时,要在事务里补建他的状态行(共用的解散逻辑缺状态行就拒)。这破了「事务内只对已存在的行点锁」的规矩,但他已是墓碑,别的入口都在他的副本上被拒,补建不会和别人抢。
- **选继任者不看对方的副本**:持着 guild 行锁再去锁别人的副本会违反「副本在最前」的锁序,所以只按成员行选。代价是可能选中同样在删除中的成员;轮到他收尾时会再让一次,成员有限,最终收敛。

### 6.4 评级榜与邮件:删角之后别人还会碰到他的两处

**评级榜**:榜在 rank 服务,match 是唯一的玩家榜生产者(每个计分模式一张永久榜,代次 1)。删角收尾不能在事务里调 rank 的 RPC(事务里不调 RPC),所以用事务发件箱:

1. match 清理删评分行的同一事务里,按他有评分的计分模式各写一行 `match_rank_removal(mode, player_id)`。有评分行才可能上榜,不计分的模式没有榜,不写。
2. 投榜循环每轮最多取 16 行,对本模式已绑定的榜调 `RemoveRankEntry`:代次 1,请求号就是 `player_id`(一名玩家在一张榜上只摘一次,重放同号同载荷,rank 回成功)。
3. rank 在同一事务里删分并立墓碑,所以摘榜与旧批次谁先到都对:摘榜之前产出、还没投出去的旧批次里有他,迟到时被墓碑拒掉。
4. 榜回成功删行;榜已封、已隐藏或不存在,都没有可摘的了,同样删行;其余拒绝与调用失败留行,下一轮重投。
5. 各副本都处理、不按片分工:只有删角会写这张表,量很小;rank 按请求号幂等、删行按主键,两个副本同摘一行只多一次调用。

**邮件**:删角收尾删了他的邮箱与个人邮件;之后系统发件方(榜单奖励、交易、战斗)若再寄个人邮件,要明确拒收,不能照收后留在库里等过期:

- 发件事务先锁收件人的护栏副本再锁邮箱(锁序 副本 → `mail_box`,与领取、删角收尾同序),副本是墓碑就回 `ErrRecipientDeleted`(tip `kMailRecipientDeleted`)。收尾先提交,发件读到墓碑拒收;发件先提交,那一封随收尾一起删掉。
- 建邮箱行之前另做一次不加锁的预检,避免给已删除的角色建空邮箱。唯一的缝是收尾恰好提交在预检与建行之间:会留一行只有 `player_id` 的空邮箱行,没有邮件。
- 发件方按终态处理:rank 的奖励投递见到这个码直接转放弃,只记 Info,不重投、不报人工,也不挂起排空证明。scene 的待寄队列只在角色还在场景里时投,而删角要求先离场,碰不到这个码,不用改。

## 7. 一致性

### 7.1 提交点

| 动作 | 提交点 | 提交前失败 | 提交后失败 |
|---|---|---|---|
| 申请 | 账号行 0 → 1 | 什么都没写(B 方案里 Apple 若已撤销,只是解除了 Apple 授权,下次登录重新授权即可) | 吊销、踢线是尽力而为,执行时重做 |
| 撤销 | 账号行 1 → 0 | — | — |
| 执行 | 账号行 1 → 2,不可撤销 | — | 之后每一步都是幂等前滚:吊销、踢线、删角(两阶段、可重放)、清数据(墓碑之后)、删行(条件删)。没有补偿,只有重试 |
| 单名角色 | 角色行墓碑(现有) | 有挂起就放弃、清令牌 | 清数据由小表驱动重试 |

### 7.2 并发

- **建角 / 过户与注销**:都在账号行锁里判状态(`reserveRef` 与申请、认领、删行同一把锁)。状态一旦不是 0,就不会再有新 ref;之前写下的 PENDING ref,删行前必须等它结束。
- **进场与删角**:删角的墓碑事务持角色行锁复核入场登记全部关闭(现有),在线角色只会让这一名删角放弃,不会被删掉。执行者每轮先吊销令牌、踢线,EnterGame 又拒绝非 0 状态,角色迟早离线。
- **墓碑之后没有写者**:墓碑让各服务副本拒绝一切业务写入;scene 写盘以入场登记为前提,删角要求这名角色的全部登记已关闭(关闭意味着该实例的实体与迟到回调都已结束),墓碑之后修订号变了,旧世代的登记进不来。所以清掉 `player_store`(含写权行)之后,不会有迟到的写把它写回来。
- **多副本执行者**:租约挡住大部分重复;租约过期后两个副本同时处理同一账号也安全,每一步都幂等,都按版本或条件写。
- **下线**:申请成功之后与执行时,login 对账号的每名角色做同一件事(`deletionSessions.KickPlayer`):先经 gate 踢掉连着的设备(`KickPlayerEvent.reason_tip`:申请时带冷静期码 2038、执行时带执行中码 2040,客户端显示原因、不自动重连),再按正常登出的终点结束会话(`sessionmanager.DeleteSession` → `player_locator.MarkOffline`:删会话,`LeaveScene` 让持有节点按会话结束释放角色)。只踢 gate 不够:那等于断线,有挂机月卡的角色会转成离线托管、留在世界里直到月卡到期([断线保留](player-connection-lost-hold.md) §4.1),删角要等他离场,就会一直等下去。会话在这期间变了(踢线引起的断线上报、重连),这一次登出被 locator 当迟到请求忽略,执行者下一轮按新会话再来一次。
- **跨区的在线会话**:同一地域所有区共用玩家域 Redis 与 Kafka:会话键不带区号,gate 命令 topic 按 gate 实例 uuid 过滤。所以任一区的 login 经本区 `player_locator` 查得到、踢得到本地域任何一个区的会话,不需要各区 login 互相转发。

### 7.3 删行与重新注册

账号行以前只增不删,读路径(行和 ref 分两条语句读)靠这一点。改成只在「状态 2 且 ref 为空」时删,之后不会再有 ref 指向这个账号串:新 ref 要先拿账号行锁,行不在时 `lockDirectory(create=true)` 建出来的是状态 0 的新行。读路径看到的只有「旧行 + 0 条 ref」和「没有行」两种,都是空列表。

整库恢复(灾备 PITR)按恢复到的时间点算:恢复点之前完成的注销都在(账号行已删、回执在);恢复点之后才申请或才完成的,回到恢复点当时的状态。还在 1、2 状态的,执行者照常认领重做;恢复点时还是 0 的,要按运维记录(工单、执行者日志的时间)通知玩家重新申请。备份本身随轮换过期,恢复出来的旧数据同样按本节处理,不另做外部删除日志。

删行之后同一个人再登录,建出的是新账号,角色列表为空。旧令牌:执行时已经 `RevokeAll`;另外 `auth_type=access_token` 的登录(HTTP 与 gate 两条路径)改为 `Read(create=false)`:令牌只会发给已有账号行的账号,行不在就是已注销,按凭证无效拒绝,不会凭旧令牌把账号建回来。这样不依赖登录域 Redis 的部署形态。

### 7.4 多地域

账号目录、玩家域 Redis、Kafka 都按地域各一套([第三方登录](third-party-login-end-to-end-design.md) §四:目录「同一地域所有区共用一份,跨地域各一份」)。同一个渠道身份在两个地域是两个互不相干的账号,各有各的角色与存档,所以注销的范围就是请求所在地域的那个账号:申请、冷静期、执行、删行都只发生在这一地域的目录上,别的地域的同名账号不受影响,要在那个地域的客户端里各自注销。这是数据分地域部署的直接结果,不是遗漏:地域之间没有共用的账号库,也不该为注销造一个。首发单地域。

## 8. Apple 令牌撤销

### 8.1 三种做法(§9 第 1 项)

| | A:首次登录换票并保存(TN3194 的通行做法) | B:申请注销时当场换票并撤销(推荐) | C:不撤销,只引导手动撤销 |
|---|---|---|---|
| 做法 | Apple 登录时客户端多送 `authorization_code`;这个账号还没存过令牌时 login 换票,refresh token 用 login 持有的密钥加密后存进账号目录行(随删行一起消失);执行注销时解密并撤销 | 注销本来就要求重新认证,Apple 重新认证时客户端同时拿到新的 `authorization_code`,随申请送上;login 先换票(授权码无效即停),冷静期提交成功后立刻撤销,令牌只在这次请求的内存里 | 注销说明里写「到 设置 › Apple ID › 使用 Apple 登录 里移除本游戏」 |
| 密钥 | Sign in with Apple 私钥(.p8)+ 令牌加密密钥 | .p8 | 无 |
| 撤销时机 | 执行时(审核员当场看不到;要在申请时也撤一次) | 申请时 | 不撤 |
| 运维入口(§4.6)的 Apple 账号 | 能撤 | 不能撤,按 C 提示 | 不能撤 |
| 登录路径 | 首登多一次对 Apple 的同步调用(失败不挡登录,下次再换) | 不变 | 不变 |
| 代价与风险 | 多一份要加密、轮换的长期第三方凭据;文件最多 | 冷静期内撤销又反悔的,下次 Apple 登录会再弹一次授权(`sub` 不变,还是同一个账号) | Apple 删号指南写的是「应调 REST 接口撤销」,审核可能不认 |

推荐 B:撤销效果和 A 一样,又不用长期保存第三方凭据、不动登录路径;B 做不到的只有运维入口一种场景,TN3194 的手动撤销本来就是给它兜底的。

### 8.2 接口(A、B 共用)

- `client_secret`:ES256 签名的 JWT。头部 `kid` 为私钥的 Key ID;声明 `iss` 为 Team ID、`iat`、`exp`(Apple 上限 15777000 秒即 6 个月;我们每次现签、5 分钟有效)、`aud` 为 `https://appleid.apple.com`、`sub` 为 `client_id`(即 `AuthProviders.Apple.ClientId`)。只用标准库。
- 换票:`POST https://appleid.apple.com/auth/token`,表单 `client_id`、`client_secret`、`code`、`grant_type=authorization_code`(原生 App 不带 `redirect_uri`)。授权码一次性,约 5 分钟有效。
- 撤销:`POST https://appleid.apple.com/auth/revoke`,表单 `client_id`、`client_secret`、`token`(刚换到的 refresh token)、`token_type_hint=refresh_token`。200 即成功。
- 失败分类沿用第三方登录 §12.2 的口径:授权码无效或已用(`invalid_grant`)回「需要重新授权」,客户端重新拉起 Apple;网络、超时、非 2xx 回渠道故障,稍后重试。错误和日志不带授权码、令牌、`client_secret`。
- 配置:`AuthProviders.Apple` 加 `TeamId`、`KeyId`、`PrivateKeyEnv`(.p8 PEM 所在的环境变量名;生产不收内联值,门禁同 `AppSecretEnv`)。K8s 新建单键 Secret `login-apple-signin`(键 `private-key`),经工作负载密钥目录的 `secretKeyRef` 注入成容器环境变量 `MMORPG_LOGIN_APPLE_SIGNIN_PRIVATE_KEY`(与部署机上的输入同名,`deploy/k8s/AGENTS.md`),`PrivateKeyEnv` 写这个名字;`k8s_deploy.ps1` 加 `-LoginAppleTeamId`、`-LoginAppleKeyId`(10 位大写字母或数字,两个都给或都不给,只能和 `-LoginAppleClientId` 一起),不粘滞、防误关同 ClientId。login 的配置来自运维预置的 `runtimeConfigSecret`,撤销要等运维把这三行加进去才生效(沙盒手册 §I.4)。三项都没配时 Apple 登录照常,Apple 账号的注销按 C 提示(启动日志写明)。
- 沙箱:`go/login/cmd/sandbox_mock` 加 `/auth/token`、`/auth/revoke`,核对 `client_secret` 的签名与声明后回固定应答。

### 8.3 兜底

拿不到可撤销的令牌时(运维入口,或 A 方案里一直没换到票),按 TN3194 照常完成删除,注销说明里写明手动撤销的位置。Apple 的服务器到服务器通知(用户在 Apple 侧撤销授权或删 Apple ID)和客户端的凭据状态检查不在本批(§11)。

## 9. 负责人定案(2026-11-19)

四项都按推荐定:Apple 撤销用 B;身份令牌一次性消费,不做挑战式 nonce;冷静期 7 天;§10 三批都同意动码。下面保留当时的选项与理由。

1. **Apple 撤销**:A / B / C(§8.1),推荐 B。
2. **nonce**:推荐不做挑战式 nonce,改做身份令牌一次性消费(§3.4)。nonce 的作用是把令牌绑到「发出挑战的那次会话」,而 `/api/login` 之前没有会话可绑:截获令牌的人连令牌里的 nonce 一起拿到,服务端只能核「发过、没用过」,效果和一次性消费一样,却要多一个网关接口、一次往返和两端客户端改动。要做完整的挑战式(服务端发 nonce → 客户端带进 SDK 请求 → login 核对并消费),两版服务端和客户端同批改。
3. **冷静期**:推荐 7 天,可配(§4.1)。
4. **同意动码**:§10 三批,可以一起同意,也可以分批。

## 10. 文件清单

> 实际落码的文件与给 Gemini 的命令见 `docs/PROGRESS.md` 2026-11-19「账号注销三批落码」条目;下面是动码前报给负责人的预估。tip 码最终是 2038~2041(实名会话的 8 个码排在其后,2042~2049)。

只列手写文件。`.meta`、协议生成物、goctl 包装、导表输出不算(由 Gemini 生成)。按 §9 推荐项(B、一次性消费)计:选 A 多约 5 个(加密存取、密钥配置与 Secret),选 C 少约 11 个(撤销客户端、Apple 密钥配置、mock、部署);nonce 改做挑战式多约 8 个(网关接口、login RPC、两端客户端)。

### 第 1 批:客户端 Apple / Google 登录(15 个)

| 仓 | 文件 |
|---|---|
| 客户端(新增) | `Assets/Plugins/iOS/MmorpgAppleSignIn.mm`;`Assets/Plugins/Android/MmorpgGoogleSignIn.androidlib/` 下 `build.gradle`、`AndroidManifest.xml`、`src/main/java/com/mmorpg/signin/GoogleSignInBridge.java`;`Assets/Editor/AppleSignInBuildPostProcess.cs`;`Assets/Scripts/Net/PlatformSignIn.cs`;`Assets/Tests/EditMode/Net/PlatformSignInTests.cs` |
| 客户端(修改) | `Assets/Scripts/UI/Ugui/QdaoServerSelectView.cs`、`QdaoServerSelectView.Visuals.cs`;`Assets/Scripts/Core/ClientSettings.cs` |
| 服务端(一次性消费) | `go/login/internal/logic/pkg/auth/idtoken.go`、`idtoken_test.go`;`go/login/internal/svc/auth_init.go` |
| 文档 | `docs/design/third-party-login-end-to-end-design.md`;`docs/ops/wechat-qq-sandbox-runbook.md` |

### 第 2 批:注销主流程(约 60 个)

| 范围 | 文件 |
|---|---|
| 协议 / 表 | `proto/common/database/rollback_database_table.proto`、`proto/data_service/data_service.proto`、`proto/login/login.proto`、`data/tip/Tip.xlsx` |
| data_service | 修改 `internal/store/account_directory_store.go`、`account_directory_steps.go`、`account_role_ref.go`、`internal/server/account_directory.go`、`internal/config/config.go`、`internal/metrics/account_directory.go`、新表登记处(建表与形状核对的表清单);新增 `internal/store/account_deletion.go`、`account_deletion_test.go`、`account_deletion_tidb_test.go`、`internal/server/account_deletion.go`;`go/shared/accountdirectory/client.go` |
| login | 新增 `internal/logic/loginpregate/accountdeletionlogic.go` 与测试、`internal/logic/pkg/accountdeletion/executor.go` 与测试、`internal/logic/loginadmin/scheduleaccountdeletionlogic.go` 与测试、`internal/logic/pkg/auth/apple_revoke.go` 与测试;修改 `internal/logic/clientplayerlogin/loginlogic.go`、`entergamelogic.go`、`createplayerlogic.go`、`internal/svc/servicecontext.go`、`internal/config/auth_providers.go` 与其测试、`etc/login.yaml`、`cmd/sandbox_mock/idtoken.go` 与其测试 |
| Java 网关 | 新增 `controller/AccountDeletionController.java`、`service/AccountDeletionService.java`、`dto/AccountDeletionRequest.java`、`dto/AccountDeletionResponse.java`、`dto/CancelAccountDeletionRequest.java`、两个对应测试;修改 `grpc/LoginRpcClient.java`、`dto/LoginResponse.java`、`service/LoginService.java`、限流配置 |
| 部署 | `tools/scripts/k8s_deploy.ps1`、`tools/scripts/dev_tools.ps1`、`tools/scripts/tests/k8s_login_auth_provider_guard.tests.ps1`、`k8s_deploy_contract.tests.ps1`、工作负载密钥目录、告警规则文件 |
| 客户端 | `Assets/Scripts/UI/Ugui/QdaoServerSelectView.LoginUtilities.cs`、`Assets/Scripts/Net/GatewayHttpClient.cs`、`Assets/Scripts/Game/GameClient.cs`、新增 `Assets/Tests/EditMode/Net/AccountDeletionTests.cs` |
| 文档 | 本文、`account-role-authority.md`(目录行可删)、`horizontal-scale-logical-db.md`(`ResourceExhausted` 多一个来源)、`docs/README.md`、`docs/PROGRESS.md`、Java 仓 `PARITY.md` |

### 第 3 批:删角收尾清数据(约 29 个)

| 范围 | 文件 |
|---|---|
| 协议与框架 | `proto/role_fence/role_fence.proto`;`go/shared/rolefence/participant.go` 与测试 |
| data_service | `internal/rolefencecoord/coordinator.go` 与测试;`internal/store/account_role_name.go`(`settleRemovedRole`);新增 `internal/store/player_purge.go` 与真库测试;`internal/svc/recall_channel.go`(本地参与者注入 `NoPurge`) |
| 六个参与者 | friend、guild、mail、match、player_inbox、trade 各:与 `pending` 同包新增 `role_fence_purge.go` 与测试,装配处(`friend/friend.go`、`guild/guild.go`、`mail/mail.go`、`match/match_service.go`、`player_inbox/player_inbox.go`、`trade/trade.go`)传入 purge;guild 的挂起判定加 `guild_leader` |
| 文档 | `horizontal-scale-logical-db.md` §3.4、§3.5(参与者接口与删角收尾) |

合计约 104 个手写文件,跨本仓、客户端仓与 Java 仓 `PARITY.md`。三批可以按 1 → 2 → 3 顺序各自落码、各自验证;第 3 批不依赖第 2 批的接口,但上架前三批都要做完(只删账号不删数据过不了两家的审核要求)。

### 收尾批(2026-11-20,负责人「查出的问题现在修」)

三批落码后自查出的缺口一次修完,命令见 `docs/PROGRESS.md` 2026-11-20 同名条目:

| 缺口 | 改法 | 文件 |
|---|---|---|
| 注销预检的试探不带删角令牌,参与者按非法参数拒、预检永远回「稍后重试」 | 试探状态带 `RemovalToken`,`FreezeFinal=false` | `data_service/internal/store/account_deletion.go`、`account_deletion_tidb_test.go` |
| 帮主挡执行(冷静期里被转成帮主、管理员摘孤儿会永远卡住);转让帮主不锁目标;运维代办也被帮主挡住 | §6.3:只在本人申请的试探里拦;收尾自动让位或解散;`TransferLeader` 锁目标副本 | `shared/rolefence/participant.go`(`Probing`、`OnCommit`、`ValidateCoordinatorSecret`)与测试;guild 的挂起判定、清理、转让、装配与测试;data_service `account_deletion.go`(`selfServiceBlockers`) |
| 只踢 gate,有挂机月卡的角色转成离线托管、删角一直等;没有注销专用的下线原因 | §7.2「下线」:踢线带原因码,再 `MarkOffline` 结束会话;客户端认这两个原因码 | `login/internal/svc/account_deletion.go`、`internal/logic/pkg/accountdeletion/*`;客户端 `GameClient.cs`、`AntiAddictionTests.cs` |
| 跨区踢线 | 核实同地域本来就踢得到(§7.2),改文档,不改代码 | 本文 |
| 评级榜上留着已删角色 | §6.2 rank 行:`match_rank_removal` 发件箱 + 投榜循环摘榜 | `proto/match/match_authority.proto`、match 的 `schema.go`、`role_fence_purge.go`、`rank_publisher.go` 与测试 |
| 玩家写的战斗剧本没清 | §6.2 match 行 | match 的 `role_fence_purge.go` 与测试 |
| 清理之后系统邮件照收、留空邮箱 | §6.2 mail 行:锁收件人副本复核,拒收码 `kMailRecipientDeleted`;rank 奖励见到它直接放弃 | `data/tip/Tip.xlsx`;mail 的 `repo.go`、`role_identity.go`、`role_fence_purge.go`、`server.go` 与测试;rank 的 `reward/policy.go`、`worker.go` 与测试 |
| 多地域 | §7.4 定范围:注销的是本地域的账号 | 本文 |

## 11. 不做

- Apple 服务器到服务器通知、客户端凭据状态检查(`getCredentialState` / `credentialRevokedNotification`)。
- 删口令凭据(§6.2)。
- 删号前导出个人数据。

## 12. 验证计划(落码后由 Gemini 执行,命令写进 PROGRESS)

- data_service 真 TiDB:申请、撤销、认领、删行的状态机;`reserveRef` 在 1、2 状态下拒绝建角与过户;删行后读为空、再登录建新行并读到回执;两个执行者并发认领同一账号。
- `shared/rolefence`:非墓碑的 `PurgeRemovedRole` 拒绝;试探带 `Probing` 标记、真正冻结不带;提交后动作只在提交成功后跑;六个参与者各自的清理真库用例(删掉的表无行、保留的表不动、重复调用幂等;行数超过一批时一次调用也清得完,§6.1)。
- guild:帮主只在试探里拦;收尾时长老接任、只剩他时解散;转让给冻结中的目标被拒。match:待摘榜行的写入与投榜循环的摘榜(成功删行、被拒留行、已封榜删行);剧本与选用随角色删、审核流水留着。mail:清理之后寄给他的个人邮件拒收、不建邮箱。rank:收件人已注销的奖励直接放弃。
- 冒烟:有挂机月卡的角色在线时申请注销 → 设备收到「冷静期」下线原因,角色离开世界(别的玩家看到他消失);冷静期满执行时删角不再卡在「还在场景里」。
- login:口令与第三方的申请、撤销;执行者对假 data_service 的各种回答(挂起、可重试、完成);`access_token` 登录在行不在时拒绝;Apple `client_secret` 签名与 mock 换票、撤销;一次性消费的重放拒绝与 Redis 故障。
- Java 网关:两个新接口的控制器与服务测试,`/api/login` 新字段的序列化。
- 客户端:EditMode 覆盖回调解析、错误映射、注销界面状态;真机(iOS、安卓)需要 Apple 与 Google 开发者账号,现在没有,只能等账号到位。
