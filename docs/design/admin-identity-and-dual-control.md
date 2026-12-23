# 后台管理员身份与高风险动作双人复核

状态:负责人 2026-11-26 批准「7 批全做」(含新增 `nimbus-jose-jwt` 依赖)。各批落码进度见 §8 表格最后一列与 `docs/PROGRESS.md`;全部未编译,待 Gemini 验证。
来源:`docs/handoff/server-code-completion-20261120.md` §3.2「交易人工判定的审批流」;`docs/design/payment-recharge.md` §5.4 对支付人工动作也要求「双人审批,同一事务写审计,审批 id 随请求传给商城」,同样没有落码,由本设计一并覆盖。

本文用到的四个词:

- **后台**:`java/gm_admin`,基于 JeecgBoot 的独立 GM 管理系统(`docs/design/jeecg-gm-administration.md`)。
- **资源服务**:真正持有数据并执行动作的服务,如 `go/trade`、`go/mail`、`java/mall_game`。
- **发起人**:提出一条高风险动作的管理员。**批准人**:核对后放行它的另一名管理员。
- **流水**:后台管理库里的 `gm_command` 表与它的审计表 `gm_command_audit`。

## 1. 需求分析

| 编号 | 要求 | 判据 |
|---|---|---|
| R1 | 每个动作能追到具体的人 | 人手里不再有共享口令;操作人不由请求方自己填 |
| R2 | 身份由外部身份提供方给出 | 生产环境后台不保存口令,登录走 OIDC |
| R3 | 资源服务知道是谁在操作 | 身份放在带签名的请求里下传,资源服务写进自己的留痕 |
| R4 | 高风险动作分两段 | 发起 → 另一人批准后才执行;「两人不同」在服务端判定;批准的是冻结后的原样载荷;申请会过期 |
| R5 | 全程留痕 | 发起、批准、驳回、执行、结果各记一条,只追加 |
| R6 | 可重放、幂等 | 结果未知时用原请求号重试,不会执行两次 |
| R7 | 守住项目约束 | 不丢数据、强一致、可水平扩展、代码易懂;一库一服务,事务里不调 RPC(AGENTS §7) |
| R8 | 不挡本机开发 | 开发环境一个人能跑通;生产缺配置时拒绝,不放行 |

## 2. 现状

盘点逐条核对过代码(2026-11-26)。结论先说:**除后台之外,没有一个入口分得清是哪个人;后台分得清人,但口令存在自己库里,也没有第二人批准。**

| 入口 | 怎么鉴权 | 操作人从哪来 |
|---|---|---|
| `java/gateway_node` 的 `/admin/**`(区服、白名单、公告、RPC 热关停、配置表指针)与 `/mall-admin` 页 | 全员共用一把 `X-Admin-Key`(`AdminApiKeyFilter`) | 热关停和配置表两处读可选请求头 `X-Admin-Operator`,自由文本;其余不记 |
| `java/mall_game` 的 `/internal/admin/*`(SKU、人工订单 / 退款 / 寄售 / 收入争议) | HMAC,主体固定为 `admin` | 幂等表 `commerce_admin_command(actor, request_id)` 的 actor 就是 `admin` |
| **后台** `java/gm_admin`(邮件、活动发奖、七项玩家 GM) | JeecgBoot 原生登录,账号口令在后台自己的库 | 登录主体的用户名;同一人建草稿、同一人发送(`GmCommandJournal` 目前写的是「仅草稿创建者可发送」) |
| login `LoginAdmin`、player_inbox `PlayerInboxAdmin`、data_service 回收五个入口 | 共享静态口令 `x-admin-token` | 回收请求里有自由文本 `Operator`;其余没有 |
| trade `TradeAdmin`、mail `MailAdmin`、rank `RankAdmin`、match 运营入口 | `ServiceCallAuth`:每个调用方一把 HMAC 密钥,签名覆盖方法名与整个请求 | `caller` 是服务名(如 `ops-commerce`、`admin`);trade 另有自由文本 `operator`;mail 的请求里没有操作人字段 |
| C++ scene / gate 的 GM 管理 RPC | `gm_security.h` 的 HMAC 信封 | 场景玩家命令的签名含操作人;客户端 GM 指令在生产模式一律拒绝 |
| 直连数据库 / etcd 的命令行(`assetopfix`、`password_admin`、`create_residual`、`admission_recover`、`kafka_dlq`、`lexicon` 等) | 所持的数据库或 etcd 凭据 | 不记,或命令行参数自填 |

另有两处事实会影响落码范围:

- `mall_game` 的收入争议接口 `manual/incomes/dispute` 不在网关的命令白名单里,现在没有页面能调到它。
- `payment-recharge.md` §5.4 设计的 `payment_admin.proto` 与 trade 的 `ListManualCommerce` 等四个方法都还不存在。

## 3. 高风险动作分级

| 级别 | 判据 | 动作 | 要求 |
|---|---|---|---|
| **甲** | 改玩家资产、动真钱、销毁账号或角色,或者做完撤不回 | trade `ResolveManualContract` 的 EXECUTE(resume / reissue / refund / partial / redirect / void-auction / close-as-is / seller-violation / seller-violation-revoke / seller-credit-restore);商城人工订单、退款、寄售、收入争议处置,以及 SKU 新建 / 改价 / 调库存;data_service `BatchRecallItems`(非演练)、`ResolveRecallOp`、`CancelRecallBatch`;全部邮件发放(个人、全服、活动发奖);player_inbox `GmSanctionPlayer`、`VoidItem`、`RevokeCosmeticGifts`(2026-12-21 加,演练只读不要批准记录,[fair-monetization-v2-asset-seams.md](fair-monetization-v2-asset-seams.md) §7.3);login `ScheduleAccountDeletion`、`RemovePlayersFromAccounts`、`ResetAccountRealName`;rank `RemoveRankEntry`、`DeleteRankGeneration`;match `ResolveStrandedFormation`;支付人工动作(落码时) | 个人身份 + **双人复核** + 留痕 |
| **乙** | 影响可用性或对外内容,但能撤回 | 区服维护 / 开服 / 创角开关 / 容量、白名单、公告、RPC 热关停、剧本审核、赛事局标记、词库发布、配置表发布与回滚 | 个人身份 + 留痕,单人可做。热关停是应急手段,不能等第二个人 |
| **丙** | 只读,但读的是玩家数据 | 玩家查询、订单查询、人工待办列表、`debug_fetch` 导出 | 个人身份 + 访问留痕 |
| **丁** | 绕开服务直接改库 | §2 最后一行的命令行工具 | 不属于后台;见 §9 |

邮件整体归甲级而不按「带不带附件」拆,是为了让规则只有一句:**凡是进流水的写命令,都要第二个人批准。**全服公告即使没有附件,发错了也收不回。

## 4. 设计分析:三种做法与取舍

| 做法 | 审批记录放哪 | 优点 | 缺点 |
|---|---|---|---|
| A. **后台集中** | 后台管理库的流水 | 规则只有一处;流水已经有冻结草稿、过期、行锁单飞、审计轨迹;改动最小 | 后台进程被攻破就能伪造两个人 |
| B. 各资源服务自管 | 每个服务自己的库 | 批准与执行在同一事务 | 八个以上服务各写一套表和接口,规则散开 |
| C. 独立审批服务 | 新服务自己的库,签发带签名的批准凭据,资源服务验签 | 后台被攻破也伪造不了批准 | 新增一个服务:在本仓约 40~60 个文件,多一个要部署和轮换密钥的组件 |

**定案:A。**理由:

1. 后台的流水已经完成了八成:草稿冻结后不能改,发送只接受草稿号,`FOR UPDATE` 下单飞,结果未知时保留原请求号重试。双人复核只是把「谁可以发送」从「创建者本人」改成「另一个人」。
2. 按负责人 11-05 定的口径,安全方案先做减法、规则收一处。B 把同一条规则抄八遍。
3. C 防的是后台进程被攻破。这个风险真实存在(JeecgBoot 历史漏洞多),但现在后台已经持有邮件密钥、单人就能给任意玩家发附件,信任边界本来就在后台。本设计先用 §5.2 的办法把后台暴露面收到最小,并把资源服务侧的核对收在一个共享函数里(§5.5):以后要升到 C,只改这个函数和密钥配置,各服务的调用点不动。
4. 升级到 C 的触发条件写明:后台需要暴露到办公网之外,或者运营人数多到无法逐人背景可信时。

A 仍然满足「在服务端判定」:判定在后台服务端的数据库事务里做,浏览器不参与;资源服务再独立核对一次。

## 5. 方案

### 5.1 总体

```
浏览器 ──登录──> 身份提供方(OIDC)
   │                 │ 授权码
   ▼                 ▼
 后台(java/gm_admin):验 ID Token → 会话;流水记发起人、批准人
   │  ServiceCallAuth 签名的请求,里面带 AdminApproval{批准号, 发起人, 批准人}
   ▼
 资源服务:验调用方签名 → 核对两人不同 → 按批准号幂等执行 → 写自己的留痕
```

人只面对后台一个入口。网关的 `/admin/**`、各服务的管理 RPC 都变成后台的下游,它们的密钥只发给后台这个工作负载,不再发给人。命令行工具在生产只用于诊断和应急(§5.7)。

### 5.2 管理员身份:OIDC 登录

- **流程**:授权码 + PKCE(S256),带 `state` 与 `nonce`。后台是机密客户端,身份提供方返回的令牌只到后台服务端,不进浏览器;浏览器拿到的仍是后台自己的会话令牌(JeecgBoot 现有机制,与上游 `ThirdLoginController.saveToken` 同一写法)。
- **接口**:`GET /gm/sso/config` 告诉登录页当前是哪种模式;`GET /gm/sso/authorize` 生成 `state`、`nonce`、PKCE 校验串并存下(5 分钟内有效,只能用一次),返回跳转地址;`POST /gm/sso/token` 收 `code` 与 `state`,到令牌端点换 ID Token,校验通过后签发后台会话。回调地址就是后台前端的登录页:登录页带着授权码回来后把它交给后台,并立即从地址栏拿掉。
- **ID Token 校验**:签名(JWKS,算法只认非对称的 RS256 / ES256 / PS256,拒绝 `none` 与 HS*)、`iss` 逐字相等、`aud` 含本客户端号、`exp` / `iat`(容差 60 秒)、`nonce` 相等、主体声明非空。
- **操作人标识 = 身份提供方的主体声明**(缺省 `sub`,可用 `gm.oidc.subject-claim` 换成别的稳定声明),必须匹配 `^[A-Za-z0-9._@-]{1,64}$`,原样用作后台用户名。不另建「外部身份 ↔ 本地账号」绑定表:绑定表可以被本地管理员改绑,改绑之后同一个人就能以两个本地账号出现。姓名声明只进显示名。
- **角色来自身份提供方**:`groups` 声明(可配)按 `gm.oidc.role-mapping` 映射成后台角色,**每次登录整体替换**。角色到权限串的关系由 `GmInstallation` 的迁移写死在代码里。首个管理员也靠这张映射产生,不需要初始口令。
- **会话上限**:签发会话时把它在 Redis 里的键的过期直接设成 12 小时(`gm.oidc.session-hours`)。上游只在令牌自身过期(84 小时)时才给这把键续期,12 小时内不会发生,所以这个过期就是硬上限,不需要另建会话表,也不用每次请求多查一次。身份提供方停用某人后,他在后台最多再留 12 小时。(原生模式签发的会话能续到七天,所以从 `native` 切到 `oidc` 前要清掉旧会话键。)
- **登录中间态放管理库,不放 Redis**:`state`、`nonce` 与 PKCE 校验串存在表 `gm_oidc_attempt`,换码时先查后删,以「删到一行」为准,并发的第二个请求删不到就被拒绝。这样多副本之间天然一致,单测用内存库就能覆盖,扩展模块也不必引入 Redis 客户端依赖。发起授权不需要登录,所以未完成的行数设了上限(一万),过期的行在下一次发起时清掉。
- **两种模式,一个开关** `gm.identity.mode`:
  - `oidc`:生产用。原生口令登录、验证码、改密接口全部拒绝;**JeecgBoot 原生的 `/sys/**` 管理页(用户、角色、菜单等)整体关闭**,只留会话读取和登出。角色不在本地管,这些页面就没有存在的必要,关掉之后 JeecgBoot 的大部分历史漏洞面也一起没了。
  - `native`:本机开发用,行为与现在相同。**只在监听地址是回环时允许启动**,否则拒绝启动。
- **依赖**:JDK 没有 OIDC 实现。JWT 验签与 JWKS 拉取用 `com.nimbusds:nimbus-jose-jwt`(Spring Security 底层用的就是它,自带 JWKS 缓存、换钥重取与限速);换码是一次表单 POST,用 JDK `HttpClient`。不引 Spring Security(会与现有 Shiro 的自动装配冲突),不用上游的 JustAuth 第三方登录(它不验 ID Token、没有 `nonce` 与 PKCE,并且会自动建号)。**新增这一个依赖需要负责人点头**(AGENTS §11)。
- **身份提供方选哪家由负责人定**。代码只要求标准 OIDC(发现文档 + JWKS + ID Token)。企业微信、钉钉这类不是标准 OIDC 的,前面架一个 Keycloak 或 Dex 做转接。

### 5.3 两段式流水

在现有 `gm_command` 上加两列:`approver_name`、`approved_ms`。状态:

```
DRAFT(待批准) ──另一人批准──> SENDING ──> EXECUTED / DELIVERED
     │                           └──> REJECTED / UNKNOWN(可用原请求号重试)
     └──驳回或发起人撤回──> DECLINED
```

- **批准即执行**,沿用现有两步:第一步事务里锁行、核对、把状态改成 SENDING 并写入批准人;第二步在事务外调 RPC;第三步事务里写结果与审计。
- **「两人不同」写两遍**:Java 里先比较并给出明确报错(「发起人不能批准自己的申请」),UPDATE 的条件里再带 `operator_name <> ?`。用户名列是二进制比较,不受库的大小写规则影响。
- **批准人只记第一次**。结果未知后的重试不改批准人,任何有批准权限的人都能重试,因为这条命令已经过了双人。
- **申请过期**:创建后 24 小时内没人批准就不能再批(`gm.dual-control.approval-ttl`)。玩家 GM 仍是 5 分钟,邮件另受自身 `expireMs` 约束。
- **驳回**:每类命令一个 `…/decline` 接口,原因必填,命令进 `DECLINED`(与游戏服务拒绝执行的 `REJECTED` 区分开)。有放行权限的人可以驳回任何人的待批申请;只有发起权限的人只能撤回自己发起的那一条。驳回后同一个幂等号重放拿回的是被驳回的那一条,要再做同一件事必须换号重新发起。已经放行(进了 SENDING / UNKNOWN)的命令不能驳回。
- **权限**:发起与批准是两个权限串。邮件类沿用现有的 `…:prepare`(发起)与 `…:send`(批准并执行),不改名;新接入的类别用 `…:prepare` 与 `…:approve`。一个人可以两种权限都有,规则只看这一条命令上两人是否不同。七项玩家 GM 例外:每项只有一个权限串,发起和放行共用,所以发起人与批准人都持有它,区分全靠「两人不同」这一条。
- **标准角色由迁移建好**:`oidc` 模式下原生角色管理页关着,角色只能由 `GmInstallation` 的迁移(版本 7)写死三个:`gm_operator`(发起)、`gm_approver`(批准)、`gm_auditor`(只读)。身份提供方的分组经 `gm.oidc.role-mapping` 映射到这些角色编码(或全权的 `admin`)。
- **开关**:`gm.dual-control.enforce`。`oidc` 模式下恒为开,显式设成关则拒绝启动;`native` 模式缺省关(一个人跑通),可以显式打开用两个本地账号测。关着时流水的行为与引入双人复核之前相同:只有草稿创建者可以发送。
- **页面只做提示**:后台在总览与玩家命令目录里返回 `dualControl`,页面据此把按钮改成「批准并发送」,并把自己发起、尚未批准的申请标成「需要另一名管理员批准」、不显示放行按钮。真正的判定只在流水里,页面绕不过去。
- **审计双写**:审计行写进 `gm_command_audit`(新增事件 `APPROVED`、`DECLINED`),同一事务提交之后再打一行英文结构化日志进日志系统;事务回滚不打。库里的行以后若被改动,可以和日志对出来。

### 5.4 把身份传给资源服务

新增公共消息 `proto/common/base/admin_approval.proto`:

```proto
// 双人复核的批准记录。后台在批准时生成,随高风险管理请求下传,被 ServiceCallAuth 的请求摘要覆盖。
message AdminApproval {
  string approval_id = 1;    // 后台流水号;资源服务拿它做幂等键与留痕关联
  string proposer = 2;       // 发起人:身份提供方的主体
  string approver = 3;       // 批准人:必须与 proposer 不同
  uint64 approved_at_ms = 4;
}
```

- 甲级方法的请求各加一个 `AdminApproval approval` 字段。它在请求体里,所以现有 `ServiceCallAuth` 的签名天然覆盖它,不需要新的签名格式和新的密钥。
- 重试时后台按流水里存的批准人和批准时刻重建同一份 `AdminApproval`,请求摘要不变,资源服务按原请求号判重(mail 的判重本来就核全文摘要)。
- 乙级、丙级只传操作人:有 `operator` 字段的用它;网关 `/admin/**` 用现有的 `X-Admin-Operator` 头,由后台从会话里填。
- **不下传角色**。「谁能做什么」只在后台判一次;把角色传下去,等于在每个资源服务再养一份权限矩阵,两边迟早不一致。资源服务只需要知道:调用方是后台、两个人是谁、批准号是什么。

### 5.5 资源服务侧的核对

新增 `go/shared/dualcontrol`,一个函数:

```go
// Require 核对一条甲级请求带了合格的批准记录:批准号非空、两人都是合法主体且不相同、发起人与请求里的操作人一致。
func Require(approval *basepb.AdminApproval, operator string) error
```

- 每个甲级入口在执行前调一次。它防的是后台的缺陷和误配置,不是后台被攻破(§6 第 2 条)。
- 各服务一个配置项,**缺省开**;只有开发配置显式关。它与后台的开关互相独立:后台配错了,资源服务照样拒绝。
- `java/mall_game` 用同样的四条判断,十几行,不为它建公共库。

### 5.6 第一个接入的动作:交易人工判定

- `ResolveManualContractRequest` 加 `approval` 字段;`TradeCommerceManualAction`(合同上的人工处置留痕)加 `approval_id`、`proposer`、`approver`。
- EXECUTE 在配置为开时必须带批准记录,且 `approval.proposer` 等于请求的 `operator`。SHOW 与 DRY_RUN 不要求。
- **幂等**:先看留痕里有没有同一个 `approval_id`,有就回「已执行」和那条留痕(回包 `already_executed=true`),不再比较版本。这一步**排在版本比较之前**,而且锁外读、锁内各做一次:执行成功后版本已经加一,结果未知的重放若先比版本,只会得到「版本已变」,看不出是不是自己做的;锁外读之后、加锁之前,同一个批准号的另一次请求也可能刚提交。留痕只追加,看到就是已提交,所以锁外看到也能直接回。带同一个批准号的 DRY_RUN 同样报「已执行」,批准人据此知道不用再批。
- **放行的结果怎么记**:trade 回 OK(含重放)→ 流水记 `EXECUTED`;拒绝、合同不存在、版本已变 → `REJECTED`(要重新发起);读库失败(`RETRY`)、提交结果未知(gRPC `UNAVAILABLE`)、超时或断连 → `UNKNOWN`,可在原申请上「沿用原申请重试」,批准记录原样复用、请求摘要不变,trade 按批准号判重。交易人工处置因此与邮件一样属于「可重试」的命令;在线玩家的直接 GM 下游没有判重,仍然不能重试。
- **调用方与密钥**:后台以 `ops-commerce` 调用方签名(与 `commercefix` 同一个调用方,trade 只认它),密钥与 trade 的 `Commerce.ManualResolutionSecretEnv` 指名的同值,只挂给后台工作负载(K8s 上是工作负载密钥目录 `trade-manual-resolution`,§11.4)。本机调试栈里没有 trade,本机转发定为不做,`run_local.py` 不放行 `GM_TRADE_TARGET` / `GM_TRADE_ADMIN_SECRET`,交易页在本机只读不可用(§11.4 末节)。
- **不带批准记录的应急出口**:trade 配置 `Commerce.ManualResolutionAllowUnapproved`(缺省 false)。打开时启动打一行 ERROR;之后每一次不带记录的 EXECUTE 都打 ERROR 并计入 `trade_manual_resolution_unapproved_execute_total`(批 7 据此加告警)。打开是一次走部署流程的配置变更,本身有记录。
- **两人以外的信息不下传**:批准记录只有批准号、发起人、批准人、批准时刻;角色与权限不下传(§5.4)。trade 的留痕 `TradeCommerceManualAction` 加 `approval_id`、`approver` 两个字段;发起人就是原有的 `operator`,不重复存。
- 后台新增「交易人工处置」页:列表(`ListManualContracts`)→ 详情(SHOW)→ 发起人选动作、填参数、原因和环境名,后台先跑一次 DRY_RUN,通过才冻结成草稿 → 批准人看到冻结的参数和当场重跑的 DRY_RUN 结果 → 批准后 EXECUTE。执行的结果由「合同在版本 V 的状态 + 动作 + 参数」决定,版本一变 EXECUTE 就拒绝,所以批准人看到的就是会执行的。
- 环境名 `expect_target` 仍由发起人手填(沿用现在防连错环境的做法),不由后台代填。
- (2026-12-22 补)另有三个动作改的是合同卖家的店铺信用:登记违约 `seller-violation`、撤销违约 `seller-violation-revoke`、补回误清 `seller-credit-restore`。流程同上,只有留痕放的地方不同:它们不改合同行,批准号、发起人、批准人写在被改的那一行上(违约的登记与撤销在 `trade_seller_violation`,补回在 `trade_seller_credit`),判重也看那一行。合同没转人工也能做,后台页面因此加了「按合同号查看」。补回还要带上发起人在 SHOW 里看到的清 0 次数,批准之前又被清过一次就拒绝。为什么见[聚宝斋](jubaozhai-market.md) §15.13、§15.14。

### 5.7 命令行工具与应急

- `commercefix` 等命令行在生产只做 SHOW 和 DRY_RUN。EXECUTE 不带批准记录,配置为开时被拒绝。
- 不给命令行加「批准人」参数:一个人在命令行里敲两个名字没有意义。
- 应急出口是把资源服务的那个配置项关掉。这是一次走部署流程的配置变更,本身有记录;关闭期间每一次不带批准记录的 EXECUTE 都触发告警。
- 生产环境里,管理调用方的密钥只挂给后台这个工作负载(部署契约测试守住)。

### 5.8 留痕

- 后台:流水表与审计表,只追加。每条审计事件同时打一行结构化日志(英文),进日志系统。库里的行被改了,可以和日志对出来。
- 资源服务:各写各的。trade 写合同上的留痕与 `[CommerceManual]` 日志行;商城写 `commerce_admin_command`(加发起人、批准人两列);mail 写在邮件行上。
- 下传的只有主体标识,不带姓名和邮箱,员工个人信息不进游戏服务的日志。

### 5.9 五条标准逐条对照

| 标准 | 怎么满足 |
|---|---|
| 不丢数据 | 草稿、批准、结果都先落库再继续;发送意图先于 RPC 落库;结果落盘失败保持 SENDING,不报成功 |
| 强一致 | 「两人不同」与状态迁移在同一条带条件的 UPDATE 里;后台与资源服务之间不做分布式事务,靠批准号幂等,未知结果用原号重试收敛 |
| 可水平扩展 | 后台多副本:流水靠行锁与条件更新,登录中间态与会话在 Redis;资源服务侧没有新增状态 |
| 代码易懂 | 规则在流水一处;资源服务一个函数;不加新服务、新签名格式、新密钥 |
| 性能 | 管理面请求量很小,不涉及热路径;登录热路径零改动 |

## 6. 漏洞分析

| # | 威胁 | 处置 | 残余 |
|---|---|---|---|
| 1 | 一人两号,自己批自己 | 生产只有 OIDC 登录;操作人就是身份提供方的主体,本地无法改绑;原生账号在 `oidc` 模式下登不进来 | 一个人在身份提供方有两个账号:归身份提供方的账号治理 |
| 2 | 后台进程被攻破(漏洞利用、直接改管理库) | `oidc` 模式关掉全部原生 `/sys/**` 管理页;后台不对公网开放;上游版本钉死并跟进补丁;资源服务侧留痕与告警独立于后台 | **能伪造两个人。**这是做法 A 明知的边界,升级路径是做法 C(§4) |
| 3 | 管理调用方密钥泄漏,绕过后台直接调资源服务 | 密钥只挂给后台工作负载;各服务密钥互不相同;NetworkPolicy 只放行后台访问管理端口 | 能读 K8s Secret 的人本来就能直接动库,由集群权限管;集群内服务之间是明文,`x-admin-token` 与网关 `X-Admin-Key` 原样过网(HMAC 签名的几路不露密钥),能在节点上抓包的人拿得到,与能读 Secret 同一个边界,要防就上服务网格 mTLS(§11.4) |
| 4 | 发起之后、批准之前换载荷 | 草稿创建后不可改,没有编辑接口;批准只接受草稿号;批准人看到的载荷由服务端从库里读出 | 无 |
| 5 | 重放 | `ServiceCallAuth` 的 5 分钟时间窗;批准号在资源服务侧幂等 | 无 |
| 6 | 批准时情况已经变了 | 申请 24 小时过期;trade 的 `expect_version`;邮件的 `expireMs` | 无 |
| 7 | OIDC 流程攻击(伪造回调、授权码注入、令牌重放、换发行方、降级算法) | `state`、PKCE、`nonce`、`iss` 逐字比对、算法白名单、`aud` 校验;`state` 取出即删 | 无 |
| 8 | 库的大小写不敏感规则让两个主体落到同一个账号 | 按用户名取到账号后,在 Java 里按字节再比一次,不等就拒绝登录 | 无 |
| 9 | 离职或调岗后权限没收回 | 角色每次登录从身份提供方重取;会话 12 小时硬上限 | 最长 12 小时的滞后 |
| 10 | 两个人串通 | 双人复核挡不住串通;留痕完整,可事后抽查 | 存在 |
| 11 | 应急出口被滥用 | 关闭核对是走部署的配置变更;关闭期间的 EXECUTE 逐条告警;命令行密钥缺省不下发 | 存在,靠告警发现 |
| 12 | 开关配错,生产没开双人 | 后台在 `oidc` 模式下不允许关;资源服务的开关缺省开且独立 | 无 |
| 13 | 借「未知结果重试」绕过批准 | 批准人在第一次进入 SENDING 时写入且不再改;重试的命令必然已有批准人 | 无 |
| 14 | 浏览器端脚本注入偷会话令牌 | 会话硬上限;令牌走请求头,不受跨站请求伪造影响;偷到令牌也只是一个人,批不了自己发起的申请 | 存在(JeecgBoot 把令牌放在浏览器本地存储;后台页面有没有内容安全策略响应头,批 1 落码时核对) |
| 15 | 审计被改 | 审计只追加;同步打日志 | 后台库账号仍能改表;日志可对账 |
| 16 | 批准人不在,动作卡住 | 有意如此(宁可不做);确属紧急走 §5.7 | 存在 |

## 7. 思想分析:为什么是这样

- **认人靠外部,认动作靠流水。**「这是谁」交给身份提供方,「这件事谁提的、谁批的」交给流水。两件事各只有一个权威。
- **规则只写一处,核对可以多处。**判定只在流水;资源服务的核对是同一条规则的只读复查,不产生自己的状态。
- **批准的是事实,不是意图。**批准对象是一份冻结的载荷加一个批准号。之后的执行、重试、对账都指向同一个号。
- **缺配置就拒绝。**没配身份提供方、没带批准记录、开关没写,结果都是拒绝。
- **不为还没出现的问题加组件。**独立审批服务留成升级路径,并把以后要改的地方收在一个函数里。

## 8. 步骤分析与执行步骤

文件数是按现有代码逐个点出来估的,生成物(`go/proto/**`、`cpp/generated/**`)不计。每批都是:Claude 写代码与单测,Gemini 生成协议、编译、跑测与冒烟。

| 批 | 内容 | 约多少文件 | 做完之后 | 状态 |
|---|---|---|---|---|
| **1** | OIDC 登录:`GmOidcLogin`、ID Token 校验、两种模式与启动检查、会话上限、角色映射、登录页补丁(`prepare.py`)、回调页、单测 | 16 | 后台能用外部身份登录;生产模式下原生管理页关闭 | 11-26 落码,未编译 |
| **2** | 流水改两段式:两列、规则、驳回、过期;三个现有页面加「待我批准」与驳回;单测 | 11(另有 6 个与批 1 是同一文件) | 邮件、活动发奖、玩家 GM 都要第二人批准 | 11-26 落码,未编译 |
| **3** | `AdminApproval` 协议、`go/shared/dualcontrol`、trade 接入与按批准号幂等、后台「交易人工处置」页、运维手册、Java 仓 `PARITY.md` 登记待做 | 29 | **交接 §3.2 这一条闭环** | 11-26 落码,未生成未编译 |
| 4 | 商城人工单与 SKU 管理迁进后台;`mall_game` 加发起人 / 批准人与核对;把漏掉的收入争议接上;删网关的商城代理与 `/mall-admin` 页 | 25 | 退款、没收、改价都过双人 | 11-26 落码,未编译(做法见 §11.1) |
| 5 | mail 请求带批准记录并落库;回收、收件箱处置、账号类(注销、摘角色、重置实名)、rank 两个删除、match 滞留阵容接入后台 | 35~40 | 甲级动作全部接入 | 11-26 落码,未生成未编译(§11.2) |
| 6 | 网关 `/admin/**` 收口:操作人由后台填、各控制器补留痕、配置表发布用单独的机器口令、公网入口不再路由 `/admin` | 18 | 乙级动作有个人身份 | 11-26 落码,未编译(§11.3) |
| 7 | 后台上 K8s:清单、密钥、契约测试、告警(不带批准记录的 EXECUTE、应急开关被关) | 10~12 | 可以按生产方式部署(含本机后台到 trade 的转发) | 告警 11-26、K8s 部署与密钥接线 11-27 落码,未运行;本机到 trade 的转发定为这次不做(调试栈里没有 trade,理由见 §11.4 末节) |

合计约 145~155 个文件。**批 1~3 共约 56 个,超过 30,需要负责人批准后再动手**(AGENTS §10.2)。建议先批 1~3:做完之后任务点名的这一条就闭环了,4~7 可以看完效果再定。

批 3 的本机联调还要给后台加一路到 trade 的转发(现有 `deploy/gm-admin/rpc-bridge.py` 只转 data_service 与 player_locator),约 3 个文件,不在上面的数里。

每批的验证(交 Gemini,命令在落码时写进 PROGRESS):

- 批 1:`java/gm_admin` 单测。ID Token 校验的用例用测试里现生成的 RSA 密钥和回环 HTTP 服务充当身份提供方,覆盖:签名错、`iss` 错、`aud` 错、过期、`nonce` 错、算法为 `none`、`state` 重用、主体不合规、大小写碰撞、`native` 模式监听非回环地址时拒绝启动。
- 批 2:流水单测。发起人自批被拒(Java 判断与 SQL 条件各一条)、另一人批准成功、重试不改批准人、过期不能批、驳回后不能批、并发两人同时批只有一人成功。
- 批 3:`go/shared/dualcontrol` 单测;trade 单测(EXECUTE 不带批准记录被拒、发起人与操作人不一致被拒、同一批准号重放回原结果、配置为关时旧行为不变);后台到 trade 的回环 gRPC 测试;真库上跑一条 resume。

## 9. 不在本设计落码范围内

- **直连数据库的命令行(丁级)**:它们的权限是基础设施凭据,应用层的双人复核管不到。原则是:生产凭据不长期发给个人,由 K8s Job 以 ServiceAccount 身份运行,发起 Job 走带审批的发布流程。属于运维流程与集群权限,另行安排。
- **支付人工面**(`payment_admin.proto`):落码时直接按本设计接入后台流水,不再单独设计审批。
- **独立审批服务**(做法 C)、登出时通知身份提供方、批准时强制重新认证:都留作以后的加固,触发条件见 §4。
- **Java 独立仓**:只在其 `PARITY.md` 登记待做(随批 3)。

## 10. 需要负责人定的

1. 是否批准按批落码,先做批 1~3(约 56 个文件)。**已定**:负责人 11-26 在原会话说「7 批全做」(父会话转来的话只批了 1~3,两处不一致,按负责人原话做,已在 PROGRESS 报告)。
2. 后台新增依赖 `com.nimbusds:nimbus-jose-jwt` 是否同意(§5.2)。
3. 生产用哪家身份提供方(外部资源,不卡代码;开发环境用 `native` 模式)。

## 11. 批 4~7 落码记录(2026-11-26)

批 1~3 的落法见 `docs/PROGRESS.md` 标题带「后台管理员身份与双人复核·批」的三条;本节记批 4~7 的做法、取舍与当场发现的问题。全部未编译、未运行,验证交 Gemini,命令在 PROGRESS 对应条目里。

### 11.1 批 4:商城人工单与 SKU 迁进后台

- **一个通用的「运营处置」类别 `OPS`,不按命令各建一类。**流水里只加一个类别,冻结 `{target, command, body, retryable}`,流水再补顶层 `requestId`(就是流水号,也就是批准号)。下游与命令的白名单只在 `GmOpsController.COMMANDS` 一处:发起人能填的字段、服务端填的字段(操作人、原因、冻结时刻、固定模式)、请求号字段、能否沿用原申请重试、有没有预览。
  - 为什么:批 4 的 7 条商城命令加批 5 的 12 条 gRPC 命令,按「一类一套」要抄 19 遍校验、列表、驳回与页面;规则还是那一条「凡是进流水的写命令都要第二个人批准」。
  - 权限按下游分:`gm:<target>:read / prepare / approve`(迁移 9 建商城的,迁移 10 建其余五个);标准角色照迁移 8 的分法。
- **商城侧的核对是「请求号就是批准号」**:商城请求里没有操作人字段,与 trade 的「发起人就是请求里的操作人」对应的约束换成这一条,一次批准只能执行一次,商城按 (主体, 请求号) 的既有判重自然做到。这条后来抽成 `go/shared/dualcontrol.RequireForRequest`,批 5 的 mail、rank、回收批次、收件箱处罚共用。
- 商城 `commerce_admin_command` 加 `proposer` / `approver` 两列,与处置同一事务落库;请求摘要覆盖整份请求(含批准记录),重试原样复用、摘要不变。合同戳换成 `mall-game-official-sku-v5-admin-approval`(项目未上线,清库重装)。开关 `commerce.admin-allow-unapproved` 只给本机开发,打开时启动和每次放行都打 ERROR 并计入 `mall_admin_unapproved_command_total`;带了记录就必须合格,开关开着也一样。
- 后台的商城客户端 `GameMallAdmin`:签名照商城 HMAC v1;确定的拒绝(400/401/403/404/409/413)记 REJECTED,其余一律记结果未知(商城判重,用原申请重试安全)。地址只收 HTTPS 或回环 HTTP,与后台访问网关同一条规则。
- 删掉网关的 `MallAdminController` / `MallAdminClient` / `MallAdminProperties`、`mall-admin.{html,js,css}` 与两份测试、`mall-admin.*` 配置键,以及本机 SQL 启动目录(`sql_boot_catalog_local.ps1`)里网关计划的 `mallAdminUrl` 字段。
- 当场发现的:
  - 收入争议接口从前只有商城有、网关不转,页面调不到;现在随目录接上。
  - 同晚「数据覆写审计 r2 第 4 轮」给寄售人工单新增了 `RETRY_DELIVERY`,加在了要删的网关页面上;已搬进后台运营处置页的选项。
  - 后台没有接分布式追踪,后台到商城这一跳不带 `traceparent`,对账靠批准号(`docs/design/distributed-tracing.md` 已改)。

### 11.2 批 5:邮件、回收、收件箱、账号类、榜单、滞留阵容

- **邮件不改任何方法签名**:流水在放行时把批准记录放进交给发送方的冻结请求(`SendMailRequest.approval`;活动邮件放在建活动的那份请求里),`GameServices` 原样转成协议。草稿里不许自带 `approval`(冻结字段名单加了它)。
  - mail 按调用方要求:缺省只有 `admin`(后台与 `mailadmin`)要求带,系统生产方(rank 奖励、battle 掉落、match 赛事)不要求;带了就必须合格。导入名单与封存活动不要求:它们只能往已经批准创建的活动里按冻结的名单摘要导入与封存。
  - **部署顺序**:mail 的 `validateContent` 拒绝未知字段,所以 mail 要先于后台升级,否则后台带批准记录的发信会被旧 mail 拒绝。
- **账号类协议拆文件**:`LoginAdmin` 与只给它用的消息搬到 `proto/login/login_admin.proto`(同包、字段号不变,消息号按服务名+方法名取,也不变)。原因:`login.proto` 有客户端可见服务,客户端按 import 闭包生成,往里 import `admin_approval.proto` 会把批准记录带进 Unity。客户端可见的 `login.proto` 少了这几条服务端消息,要按 AGENTS §4 跑客户端三步脚本。
- **rank 只对调用方 `admin` 要求批准记录**:match 删除角色时会以 `match` 自动调 `RemoveRankEntry`,一刀切会让清理停摆。
- **能否重试按命令冻结**(`retryable` 随申请冻结,不随目录以后的改动漂移):下游按批准号判重或者重放天然收敛的命令可以沿用原申请重试;重放会被当成「已是终态」拒绝的两条——收件箱强制作废、滞留阵容终结——不能重试,未知结果停在 UNKNOWN,要人去下游核对后再决定是否重新发起。否则重试回来的「已是终态」会把一条其实已执行的命令记成 REJECTED。
- **预览不进流水**:回收批次与滞留阵容要先演练拿计划摘要(`expected_plan_digest` / `expect_digest`),摘要随申请冻结,批准时下游按它做比较,批准人看到的就是会执行的(与 trade 的版本比较同一思路)。预览只要查看权限。
- **原因按字节限长**:下游里最严的是 191 字节(match、trade),发起时就按 UTF-8 191 字节挡住(约 63 个汉字),不等到批准时才被下游拒绝。
- 收件箱作废的 `reason` 是作废原因枚举,申请原因写进 `note`(强制模式必填,进审计)。
- 下游的调用方证明:login、player_inbox、data_service 回收认共享口令 `x-admin-token`,rank(调用方 admin)与 match(调用方 `ops-formation`,不是交接单写的 `ops`)认 ServiceCallAuth。口令与密钥只挂给后台工作负载(§6 第 3 条)。
- 当场发现的:data_service 的 `AdminToken` 在 K8s 配置模板里没有渲染,回收五个入口在集群里是关的。批 7 已接上(`AdminTokenEnv` + 工作负载密钥目录 `data-service-admin-token`,§11.4)。
- **各服务落码时定下的做法**(子任务回报后逐条核过):
  - **核对函数收紧**:`RequireForRequest` 起初把空操作人当成「请求没有操作人字段」,有操作人字段的请求带空操作人会先被当成已核过、再被业务校验拒掉(收件箱会先打一行「已核过」)。改成严格比对:请求里确实没有操作人字段的 mail、rank 显式传 `approval.GetProposer()`。
  - **回收的「登记已人工处置」(`RegisterRecallReviewHandled`)也按甲级**:登记之后这些流水永久按已消费处理、以后的回收都跳过,属于「做完撤不回」;§3 的清单原来漏了它。请求加 `approval = 10`,核「发起人就是操作人」,进运营处置目录(重放回「早已登记」,可以重试)。
  - **rank:后台经批准可以删任意榜上的单个条目**。原来只许开榜方删,而榜都是 match 开的,后台的删除永远被拒。整代隐藏仍只许开榜方(系统榜被整代隐藏后开榜方的提交会一直失败),所以目录里不放 `DeleteRankGeneration`。判重键 (榜, 代, 请求号) 不含调用方,后台批准号与 match 摘角色用的玩家号理论上可能撞号,两边都是 63 位打散值、概率可以忽略;真要杜绝就把调用方并进 `rank_mutation` 的主键(代码里记了 shortcut 注释)。
  - **mail:`admin` 恒在「要求批准记录的调用方」名单里**,配置只能往上加:能把 `admin` 拿掉,就能绕开应急开关打开时的逐条 ERROR 与计数。
  - **留痕落在哪**:商城、mail、收件箱、match 有表就加列;data_service 的批次与审计没有合适的列,批准号与批准人写进理由文本(`[approval_id=… approver=…]`),人工终结回收行只进日志行(理由落库有 191 字上限)。
  - **残余**:login 三个方法没有请求号,批准记录只绑定了操作人,拿到 `x-admin-token` 的人可以拿同一份记录去改别的角色——与 §6 第 3 条同一个信任边界。个人邮件行到期会被清理,所以批准记录同时记在不随邮件行清理的发件判重收据 `mail_request_receipt` 上(11-27 补),长期可查。

### 11.3 批 6:网关 `/admin/**` 收口

- **规则收在口令闸 `AdminApiKeyFilter` 一处,不在各控制器里各写一遍**:写操作(POST / PUT / PATCH / DELETE)必须带且只带一个合规的 `X-Admin-Operator`(与身份提供方主体同一字符集),否则 400;每次写操作在响应之后打一行 `AUDIT gateway admin write`(方法、路径、状态、操作人、口令种类、来源地址)。新加的管理控制器不会漏;热关停与配置表两个控制器原有的业务细节 AUDIT 行照旧。
- **机器口令** `admin.machine-key`:只能访问 `/admin/tables/**`(规范化路径与原始 URI 都要落在下面,不带 `..`),操作人必须是 `table-bundle`;人用的口令不能冒用 `table-bundle`。不配就没有这条路;两把口令相同或机器口令短于 32 字节拒绝启动。`table-bundle` 命令行的缺省操作人就是 `table-bundle`(11-27 补),用机器口令不用再传 `-operator`;用人用口令要传自己的名字。
- **人用入口在后台**:`POST /gm/gateway/admin` 只转发白名单里的方法与路径(区服、白名单、公告、热关停),网关口令留在服务端,`X-Admin-Operator` 取登录会话;权限 `gm:gateway:write`(乙级,单人可做,给发起人与批准人两个标准角色)。页面是控制台里的「网关管理」卡片。
- 公网入口:`k8s_client_entry.ps1` 生成的 gateway Ingress 只路由 `/api`,契约测试已经钉着(`k8s_client_entry_contract.tests.ps1` 的 D91 两条),这次只核对、没改。

### 11.4 批 7:告警、K8s 清单与本机转发

- 告警:`deploy/k8s/dual-control-alerts.yaml`,每个资源服务一条「不带批准记录而被接受」的规则(trade 是 `TradeManualResolutionUnapprovedExecute`,与 trade 配置注释一致),5 分钟内有增长就响;契约测试 `tools/scripts/tests/dual_control_alerts_contract.tests.ps1` 钉住规则名单、指标名来自代码。集群里这些计数应当恒为 0。

#### 后台上 K8s(2026-11-27 落码,未运行)

部署说明在 `deploy/k8s/README.md`「GM 后台 gm-admin」,契约测试 `tools/scripts/tests/k8s_gm_admin_deploy_contract.tests.ps1`。

- **放在哪**:infra namespace 一份,与商城同一步、排在它之后(`Apply-GmAdminWorkload`)。部署全局 Go 与 Java 服务并给了 `-GmAdminOidcIssuer` 等四项 OIDC 设置才部署;别的命令给了在写之前拒绝。后台不是游戏的 SQL 写者(管理库独立),所以是 Deployment,不进写者名册。
- **一个镜像、两个容器**:后端 JeecgBoot(18090)与前端 nginx(3101,发静态页、把 `/jeecgboot/` 反代到同 Pod 的后端)。Service 只暴露 3101、ClusterIP、不建 Ingress;管理员经 `kubectl port-forward` 打开,回调地址填 `http://127.0.0.1:3101/login`(后台只许回环地址走明文回调,§5.2)。
  - 为什么用 nginx 而不让后端发静态页:JeecgBoot 官方的部署形态就是前端 nginx + 后端,单页应用的路由回落与 `/jeecgboot` → `/jeecg-boot` 的前缀映射都在 nginx 一处;后端发静态页要改上游的 Shiro 放行表与前端的基础路径。
  - 为什么镜像只打包、不在 Docker 里编译:仓库里没有钉 digest 的 node 镜像,前端只能在宿主机构建;后端与它保持同一套产物来源(`java/gm_admin/README.md`「K8s 镜像」)。打包脚本核对产物比源码新,旧产物拒绝打包。
  - 也核协议:jar 内嵌的协议描述 `gm-contracts.pb` 是 `prepare.py` 那一刻按 `proto/` 生成的。只核 jar 比后台源码新,拦不住「改了管理协议却没重跑 `prepare.py`」——后台会按旧字段号编请求(比如没有批准记录字段),下游拒绝或读错字段。所以要求描述比 `proto/` 下每个 `.proto` 都新、jar 比描述新;代价是任何协议改动都要重建后台,换来的是镜像里的协议一定是当前的。
  - 只读根文件系统上只留几块有上限的临时卷:`/tmp`、`/app/uploads`,以及 `/app/config`——上游 `CodeTemplateInitListener` 在 jar 启动时往「工作目录/config」拷内嵌的代码生成模板,只读时每次启动打一次异常栈;配置模板因此改挂 `/app/k8s-config`,不和它抢目录。
  - 前端 nginx 用自己看到的对端覆盖 `X-Forwarded-For` / `X-Real-IP`,不追加:上游取 `X-Forwarded-For` 的第一个地址进日志与审计,追加写法下浏览器自带一个头就能伪造来源。前面没有可信代理(经 port-forward 进来);以后加内部入口时改成只信那个入口给的头。
  - profile `prod,gm,k8s`:用上游 prod 档(关掉在线开发与接口文档),k8s 档写在部署脚本渲染的 `application-k8s.yaml` 里,把 prod 档的上传方式 alioss 改回本地、日志只打控制台(`logback-console.xml`,上游那份往 `../logs` 写文件,根文件系统只读)。
- **管理库与 Redis**:运维预置 Secret `gm-admin-runtime`(六个键),部署脚本只核对键、不读值,与「部署脚本不经手任何数据库口令」同一条规矩。管理库的上游表结构(`prepare.py` 产出的 `001-jeecg.sql`)首次部署前由运维导入;`oidc` 模式不需要初始口令。
- **集群内明文**:后台原来只许回环地址走明文 gRPC / HTTP(`GameServices.createChannel`、商城与网关的地址校验),放进集群一个下游都连不上。集群里服务之间本来都是明文,保护靠 NetworkPolicy 名单与各调用方的密钥,没有服务间 TLS。定案:在回环之外再放行恰好两种形状的集群 Service 名 `<服务>.<命名空间>.svc` 与 `.svc.cluster.local`(规则只写一处 `GameServices.isLoopbackOrClusterServiceHost`),其余照旧拒绝;发行方与场景发现的 etcd 地址规则不放宽。残余写进 §6 第 3 条。
- **下游与 zone**:login、gateway、data-service、player-locator 按 zone 部署,后台指向 data-service 已就绪的那个 zone:它们的管理入口操作的都是全服数据(账号目录、区服目录、全局池)。场景玩家命令只限 dev / test 服,集群里不开。
- **密钥**(全部只给后台与资源服务本身,§6 第 3 条;契约测试按目录表与全部清单钉住消费者):
  - 新进工作负载密钥目录:OIDC 客户端密钥 `gm-admin-oidc`;trade / match 人工处置 `trade-manual-resolution`、`match-manual-resolution`;data-service、login 运维口令 `data-service-admin-token`、`login-admin-token`;gateway 机器口令 `gateway-admin-machine-key`。商城 admin 角色 `commerce-admin` 的消费者加上后台。
  - 沿用已有的:网关管理口令(脚本在 infra namespace 另建同名 Secret 给后台)、收件箱运维口令(同 namespace 共用)、邮件 / 榜单 admin 生产者密钥(清单直接引用运维预置的 `domain-service-secrets`,与资源服务读同一把)。
  - 全部可空:没设 = 不建 Secret、不注入,资源服务那一侧的入口保持关闭,后台那一路不可用。资源服务的配置**只在注入时**写变量名:data_service 与 match 对「指名了变量却没有值」拒启,trade 的两项不注入时保持服务 yaml 的空串。环境名按档位写 `<档位>-global`,发起人逐字填它防连错环境。
  - 形状各档位都查:至少 32 字节(OIDC 客户端密钥 16);不含空白、引号、反斜杠、控制字符与 `${`(后台与 gateway 经 Spring 占位读,值里的占位会被再解析一遍;首尾空白还会让后台去掉、资源服务不去,永远对不上);各入口之间、与已有密钥互不相同。
  - login 的运维口令以前读 `domain-service-secrets` 的 `login-admin-token`(zone namespace,运维预置),后台在 infra namespace 引用不到,改走部署输入;清单里那条引用删掉。
  - 同一把在 `infra-up`(后台、trade、match)与 `zone-up`(login、data-service、gateway)之间要保持同值;不同值的后果是那一路一律被拒,不会改错数据,所以不另做跨命令核对。
  - Pod 模板带每把密钥与配置模板的指纹:换密钥、改 OIDC 设置或下游地址都会自动滚动。
- **准入**:后台调到的 login、trade、mail、rank、match、mall 的准入名单加 `gm-admin`。管理入口与业务方法共用一个口,准入只能按来源放行,方法级的拒绝靠各自的调用方证明。后台自己另有一份策略 `gm-admin-ingress-deny`:选中后台、不列任何 ingress 规则,拒绝其它 Pod 连它;port-forward 与 kubelet 探针不受影响。理由:后台持有全部管理口令,JeecgBoot 历史漏洞多(§6 第 2 条),集群里任何一个被攻破的 Pod 都不该能直接摸到它的接口。
- **应急开关的部署守卫**:mail / rank 的 ConfigMap 由服务 yaml 整份复制,trade 的 Commerce 段、match 的 GlobalMatch 段照抄,有人把应急开关提交成 true 会原样上集群。staging / prod 在任何写操作之前核对这几份来源与商城 jar 的缺省值、商城清单(`Assert-DualControlEmergencySwitchesOff`),任何一处不是 false 就拒绝;dev 放行。
- **当场发现、已处理的**:data_service 的 `AdminToken` 以前只能写字面量,K8s 里回收入口一直是关的;子任务给它加了 `AdminTokenEnv`(常驻启动时由 `secretenv` 填,与 player_inbox 不同的是变量缺失即拒启),部署脚本只在注入时写这个键。

#### 本机后台到 trade 的转发:这次不做(2026-11-27 定案)

交接单假设本机 Docker 调试栈(`deploy/debug/compose.game.yml`,项目 `xuanming-debug-current`)里有 trade 容器,实际没有。`rpc-bridge` 的第三路要先有一个在调试网络里的 trade,所以这一项不做。理由:

1. **两个世界不混**:trade 只在宿主机 `start_game.ps1` 那套里跑,和后台连的 Docker 世界不是同一套库。后台直连宿主机的 trade,一个页面上就会混着两个世界的数据。
2. **单起一个 trade 验不出东西**:照「独立 mail 节点」的先例(`deploy/gm-admin/mail-*`)另起独立 trade 节点,不只是起一个进程。trade 的人工处置入口要求合同引擎开着(`AssetOp.Enabled`),还要资产通道的上下游;单起一个也没有可处置的合同。代价远大于交接单估的 3 个文件,收益是零。
3. **交易这条路现在靠这些验**:trade 的 `TestManualContractOps*`、真库的 `TestRealDBManual*`、后台 `GameTradeAdmin` 的回环 gRPC 用例;集群里在 K8s 部署之后冒烟。
4. **`run_local.py` 维持现状**:`GM_TRADE_TARGET` / `GM_TRADE_ADMIN_SECRET` 一律不放行,交易人工处置页在本机只读不可用。
5. **以后要本机全链路联调时**,走「独立 trade 节点」那条路(照 `mail-*`,不改 `compose.game.yml`,免得作废现有 Scene 提升回执),并且同时起资产通道的依赖(合同引擎 `AssetOp.Enabled`、scene 侧验签、商城等上下游),否则同样没有可处置的合同。

### 11.5 负责人没想到、这次定下的做法

1. 带请求号的下游用「请求号就是批准号」代替「发起人就是操作人」(§11.1),一次批准只执行一次由下游已有的判重保证,不加新表。
2. 运营处置一个类别 + 一张目录(§11.1),规则、白名单、权限、重试性都在一处。
3. 能否重试随申请冻结(§11.2),重放会被判成终态的命令宁可停在 UNKNOWN 也不记错成 REJECTED。
4. 邮件经冻结请求带批准记录,不改发送方签名(§11.2)。
5. 网关的操作人与留痕收在口令闸一处,机器口令限定路径并固定操作人名(§11.3)。
6. 原因在发起时按下游最严的字节上限挡住(§11.2)。
7. 落码时补上清单漏掉的甲级动作:回收的「登记已人工处置」做完撤不回,同样要第二个人批准(§11.2)。
8. rank 的后台删除原来对系统开的榜一律被拒,放开成「经批准可删任意榜上的单个条目、整代隐藏仍只许开榜方」(§11.2)。
9. 后台在集群里只多放行一种明文目标:恰好两种形状的集群 Service 名,规则一处;发行方与场景发现地址不放宽(§11.4)。
10. 后台自己加一份「谁都不放行」的入站策略,只经 port-forward 打开,回调地址用回环地址,不建 Ingress 也能走 OIDC(§11.4)。
11. 应急开关在部署侧再拦一道:staging / prod 拒绝任何一处会进集群的配置把它提交成 true(§11.4)。
12. 资源服务的密钥变量名只在真注入时才写进配置:data_service、match 对「指名了却没值」拒启,不写就是入口关闭,不会因为少设一个变量把服务拖垮(§11.4)。
13. login 的运维口令从运维预置的 zone 级键改走部署输入,后台与 login 读同一把;本来要在两个 namespace 各手工维护一份(§11.4)。
14. 后台镜像打包前连协议描述一起核:描述比 `proto/` 新、jar 比描述新,杜绝「镜像里是旧协议」(§11.4)。
15. 后台前面的 nginx 覆盖来源地址头而不是追加,审计里的来源地址伪造不了(§11.4)。
