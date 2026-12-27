# tip 码轴：段是发号器的输入

**状态**：已完成。Codex 完成 35.1 全量导表 + 三语言编译；本机完成二次复核并修掉 4 项遗留，导表器 73 passed、Go 全绿。证据见 §6 与 §6.2。
2026-09-05 追加：故障分类收口到 `Tip.xlsx` 的 `fault` 列（§2.9），导表器 129 passed、Go 全绿，证据见 §6.3
2026-10-18 追加：fault 列多生成一份 Java `TipFaults`，两版 Java 网关据此把 login 的 in-band 故障码回 500（§2.10）；2026-10-19 验证进展与尚未通过项见交接文档
2026-12-11 追加（12-18 补 login 两处）：缺中文文案的 61 个码逐个查了产生方，31 个补文案，30 个退役，新增 6 个；导表器缺文案改为失败，Python 版改读生成的 `tip_axis.json`（§2.11）
2026-12-18 追加：match 挂上故障拦截器，回包里 tip 优先于 error_code，补上入队写库结局未知时排空证明不 Hold 的缺口（§2.12）；§5 登记的残留逐条收口
2026-12-22 追加：C++ 返回 tip 码的函数成功只回 `kSuccess`，两种成功码并存的写法清完并有静态守卫（§2.14）
**日期**：2026-09-03（§2.9 / §6.3 为 2026-09-05）
**影响面**：`data/tip/Tip.xlsx`、4 张内嵌 tip ID 的业务表、导表器、三语言生成产物、`go/shared/serverbase`、guild / friend / match 的错误码常量

---

## 1. 问题不是「没分段」，是分段和发号是两拨人

`TipInfoMessage.id` 是**客户端可见的契约**：客户端拿这个数字去查文案。全仓只有一条数轴，所有域共用。改造前，这条轴上有**三拨人各自发号，互相不知道对方存在**：

| | 在哪 | 干什么 | 知道别人吗 |
|---|---|---|---|
| 发号的 | `tools/data_table_exporter/core/generators/enum_gen.py` | 读 Tip.xlsx，给每个名字分配数字 | **不知道「段」是什么**。全文 grep `range/segment/base/domain/lo/hi/overlap` 只命中两处 Python 内置的 `range()` |
| 分段的 | `go/shared/serverbase/tipcode.go` 的 `tipDomains` | 一张 `{域名, 起, 止}` 表 | **不知道号是谁发的**。grep `enum_gen / tip_enum_ids / xlsx` 零命中。它是人照着生成结果**手抄**的 |
| 各自发号的 | 6 个服务的 `constants.go` | 自己手写常量 | guild / friend 知道有这条轴（专门写了 `TipClassifier` 绕开它）；**match 零引用，完全不知道** |

### 后果一：加一个码就破段

改造前 13 个组紧挨着排满 `1..129`，**零余量**。发号规则是：

```python
global_id = max(所有组的所有号) + 1     # 一个跨所有组的全局计数器
```

于是往 `common` 组（段 1-19）加第 20 个码，它拿到的号是 **130**——落在 `cross_server` 后面，不在 common 段里。而 `tipDomains` 里 common 仍写着 `{1, 19}`，没人会发现；运行时客户端收到 130，`TipVerdict` 判 `130 > TipMaxKnownCode(129)` → 返回「未知码」。**全程零报错零告警。**

段只在「已经发出去的这 129 个号」上成立，再加一个就破。它是**事后描述**，不是分配规则。

### 后果二：约定拦不住新来的

`go/match` 从 1 开始重新数了一遍：`ErrInBattle=1` 压在 common 段上，`ErrChallengeSelf=20` 压在 login 段上。共 20 个码全部撞号。没人告诉过它有这条轴，也没有任何机制会告诉它。

guild / friend 早先撞过同样的坑（`ErrGuildNotFound=2` vs `kInvalidTableId=2`），当时的修法是手写一个「私有段」约定 + 手抄的镜像表 + 各自的 `TipClassifier`。**约定不是机制**：违反它不会报错，只会在几个月后以「客户端弹错文案」的形式冒出来。

### 后果三：文案通道从来没通过

`Tip.xlsx` 是两列：A 列码名、B 列中文文案。但 `enum_gen` **只读 A 列**，B 列从来没被任何东西读过，`generated/tables/` 下也没有任何 tip 产物。所以「客户端按 id 查提示表」这条链**本来就是断的**——不是私有码特有的问题，是所有码的问题。129 个码里只有 50 个填了文案。

---

## 2. 改成什么

**段是发号器的输入，不是事后校验的对象。**

### 2.1 段声明进 Tip.xlsx 的组头行

```
//common_error base=1000 width=1000
    Success              成功
    InvalidTableId       表id无效
//login_error  base=2000 width=1000
    ...
```

组头 vs 注释靠「`//` 后面有没有空格」区分：`//common_error ...` 是组头（紧贴），`// 这是一句说明` 是注释（有空格）。不能用「有没有 `base=`」来分——那样旧格式的 `//common_error` 会被当成注释静默跳过，它下面的码全部落进上一组，恰好是这次要消灭的那类静默错误。

### 2.2 发号按段进行

`_assign_tip_ids` 对每个组：已发过的号原样保留，新名字取**本段内最小空位**；段满即 `SystemExit` 并点名是哪个组、哪个码。

### 2.3 state 只增不减

`tip_enum_ids.json` 升到 v2，结构带上 `base/width`：

```json
{
  "schema_version": 2,
  "groups": { "common_error": { "base": 1000, "width": 1000, "ids": { "Success": 1000 } } },
  "legacy_ids": { "1": { "group": "common_error", "name": "Success", "new": 1000 } }
}
```

从 xlsx 删掉一行**不回收它的号**（留在 state 里当墓碑），避免号被复用后老客户端把新含义当旧含义。改造前 `_save_json` 用当前 xlsx 内容整体重写 state，删一行号就没了——`kSceneTransferFailed=130` 就是这么被抹掉的。

整组也不能静默消失：停用一组时必须保留空组头，让段墓碑继续占位；组头被删除或改名而 state 仍有旧组时，导表直接中止。已有 state 若损坏、不是合法 JSON 或无法读取也一律 fail-closed，不能把它当首次运行的空状态重新发号。

state 整个缺失同样默认中止；只有确认码轴从未发布过，才允许显式传
`--tip-axis-bootstrap` 从空初始化。单看当前 JSON 无法发现有人删过墓碑，
所以 CI 还会把 state 与 PR base / push 前一提交比较：已有名字→ID 与
`legacy_ids` 不得删除或改写，已有段不得缩小或平移，只允许增加名字、
新开组或向外扩段。

v1 格式一律拒绝并给出迁移指引，不静默沿用。

### 2.4 生成期自检

- 段两两不重叠
- 每个码都在自己段内（兜住手改 state 的情况）
- **枚举名全局唯一**——生成的 tip proto **没有 package 声明**，protobuf 的 enum 值是 enum 的兄弟而非子成员，所有 tip proto 的枚举值处在同一命名空间，重名会在 protoc 阶段炸，这里提前拦
- 码值全局唯一
- `Tip.xlsx` / state 缺失、损坏或不可读均 fail-closed
- 普通业务表中名字含 `tip` 的整数列，以及显式标了 `tip_ref` 的列，只能引用 0 或 Tip.xlsx 当前仍活动的码；state 墓碑只防复用，不能继续被引用

protoc 与部署也属于同一批事务的闸门：任一编译或任一部署目标失败，导表器
必须以非 0 退出，不再打印 `DONE`。输入 xlsx 解析失败、并行 JSON/proto/PB
生成失败、合法空表和部署源缺失也都不得静默沿用旧文件。C++ / Go / Java 的
根 proto 只编译当前目录，tip/operator 各编译一次；Python 全树只编译一次，
避免 Windows 上同一输出文件被连续覆盖造成半套产物。PB 使用 deterministic
序列化，保证 Windows 本地与 Linux CI 的 map 字段产物可逐字节比较。

Java protobuf 三批输入先全部编译到同一个空 staging 目录，只有
protoc 全部成功且当前输出根没有已删 message 的孤儿类时才同步。
Java Manager/Comp 的生成源文件集也由当前 TableSchema 反推校验；部署目标
中「源树已无、目标仍在」的编译单元从告警升级为失败。三道闸门
都不自动删除文件，避免覆盖并行工作；须审计报告的确切路径后再清理。

### 2.5 镜像改成生成的

`tipcode.go` 里手抄的 `tipDomains` 与 `TipMaxKnownCode` 删除，改为消费生成产物 `shared/generated/tip`（`Segments` / `DomainOf` / `InKnownSegment` / `InAllocatedRange`）。

「未知码」的判据随之细化：段之间有空隙，所以不能再用「大于某个最大值」。现在是 `InAllocatedRange`——落在所有段之外，**或者高于本二进制编译时该段的已分配上界**（说明对端跑的是更新的码表），才算码表漂移。段内低于上界的空洞按业务拒绝处理：域是确定的，只是具体含义未知。

### 2.6 文案有了出口

新增产物 `generated/tables/tip_text.json`（`{"1000": "成功", ...}`）。没填文案的码不编造，导表时按数量告警并列出前 20 个。**2026-12-11 起改为导表失败**：B 列必填，见 §2.11。

### 2.7 「Go 私有段」这个概念删除

guild（9 个）、friend（7 个）、match（20 个）共 36 个码作为普通组进 Tip.xlsx，白拿中文文案和机械保护。三个服务的常量改成引用生成枚举：

```go
ErrAlreadyInGuild = uint32(table.GuildError_kGuildAlreadyInGuild)
```

**符号名一个都没改**，所以这三个服务的 79 处源码调用点一处不动。

### 2.8 普通表里的数字引用也纳入码轴

复核真实消费点后发现，“调用点都用符号”只覆盖源码，并不覆盖表数据：
`SkillPermission.skill_type`、`ActorActionState.state_tip`、
`ActorActionCombatState.state_tip` 与 `MessageLimiter.tip_message` 共 20 个单元格
仍写着旧 `kSuccess=1`。这些值会被 C++ 直接返回，编译完全发现不了错轴。

四张表已迁到 `kSuccess=1000`。字段名能表达语义的 `*_tip` 自动识别；
`SkillPermission.skill_type` 与 `MessageLimiter.tip_message` 在 options 行显式标
`tip_ref`。导表器在任何产物落盘前扫描全部业务表，本批实际检查 46 个非空
引用。CI 还会重建并比较全部表的 JSON、PB 与 manifest，防止只改 xlsx 却漏交
运行时数据产物，或者从一个合法码改到另一个合法码后仍部署旧 PB。

### 2.9 故障分类也在表里（2026-09-05）

「这个码算不算服务端内部故障」是码的属性。它决定 `serverbase.UnaryInterceptor` 对一个 in-band 失败是**打 Error 日志 + 计数 + 告警**（故障），还是**只计数**（业务拒绝）。此前它散在两处手写：`serverbase/tipcode.go` 的 `tipFaultCodes`（33 条）与 guild 的本地 `faultCodes`（1 条）——加码的人不知道要去另一个文件登记，与 §1 的「段和发号分家」是同一类病。（match 的 `kMatchInternal` 两张表都没登记；本次复核后**刻意仍不标**，原因见下面的清单。2026-10-24 起已标 fault，同见清单。）

现在 `Tip.xlsx` 多一列 **`fault`**：

```
name                      commen          fault
//common_error base=1000 width=1000
Success                   成功
ServiceUnavailable        服务不可用      1
```

- **按第 1 行表头名定位，不按列位**。策划在中间插列不会改变它的含义。
- **表头必须存在**。列被删/改名时导表器中止，而不是静默变成「没有任何码是故障」——那会让所有 in-band 故障告警一起消失且零报错。
- **取值是闭集**：`1 / true / yes / 是` 为故障，空 / `0 / false / no / 否` 为不是，其他任何值（`TODO`、`故障`、`2`）都点名单元格中止。不猜：把一个业务拒绝误判成故障会刷出满屏假告警，比漏报更糟。
- 组头行 / 注释行 / 没有码名的行标了 fault 也中止——多半是行错位。
- **不进 state**：fault 是分类不是号，翻转一个码的分类不需要任何迁移。
- **墓碑不进故障表**：已删行只占号，没有定义也就没有分类。

产物是 Go 侧的 `shared/generated/tip/faults.go`（`tip.Faults` 切片 + `tip.IsFault`），与段表同一目录同一部署链。`serverbase.TipVerdict` 的顺序是：`0/kSuccess` → OK；`!InAllocatedRange` → Unknown；`IsFault` → Fault；否则 BizReject。手写的 `tipFaultCodes` 与 guild 的 `faultCodes` 已删除；guild / friend 的 `TipClassifier()` 都直接返回 `serverbase.TipVerdict`，只是本服务固定下来的注入接缝，**不要再在服务里包一层本地 map**——那就是把分家重新制造出来。要改分类，改表。

只生成 Go 产物：只有 Go 的 `serverbase` 按故障 / 拒绝定性；C++ 的 `PlayerTipSystem` 只把 tipId 发给客户端，`tip_text.json` 是客户端契约，都不需要这个属性。所以本次**没有**动三语言 proto 产物。（2026-10-18 起多了第二个消费者：Java 网关，产物多一份同源的 Java `TipFaults`，见 §2.10；三语言 proto 产物仍不动。2026-12-11 起多了第三个消费者：Python 版，导表器另出一份 `generated/tables/tip_axis.json`，段表和故障码与 Go、Java 产物出自同一份数据，见 §2.11。2026-12-19 起多了第四个消费者：C++ 场景节点，产物多一份同源的 C++ 头文件 `tip/tip_faults.h`，见 §2.13；本段开头「C++ 的 `PlayerTipSystem` 只把 tipId 发给客户端、不需要这个属性」的说法从那天起不成立。三语言 proto 产物仍不动。）

**判定原则**（改 `fault` 列时照着这条线，别凭感觉）：

| | 例 |
|---|---|
| **是故障**：码明确指向服务端自身或其依赖出错 | 存储 / 序列化失败、状态机走死、超时、服务端会话 / 组件 / 场景状态缺失、无可用节点、发号器被 fence |
| **不是故障**：客户端传错参数、协议层拒绝、一切游戏规则拒绝 | 满、重复、冷却、权限、已领取、限流、功能未开放。**容量满是规则拒绝** |

拿不准的一律**不标**。当前 34 个故障码（= 原 `tipFaultCodes` 33 + guild 本地 map 1，逐符号对照过，无漏迁无误标），按组：

| 组 | 故障码 |
|---|---|
| common（9） | InvalidTableData, ServiceUnavailable, EntityIsNull, IndexOutOfRange, ThisEntityIsInvalid, SessionNotFound, PlayerNotFoundInSession, ResponseMessageParseError, FailedToRegisterTheNode |
| login（14） | LoginUnknownError, LoginSessionIdNotFound, LoginSessionNotFound, LoginFsmFailed, LoginFSMLoadFailed, LoginFSMEventFailed, LoginFsmInvalidEvent, LoginDataSerializeFailed, LoginDataParseFailed, LoginRedisError, LoginRedisSetFailed, LoginAccountDataLoadFaile（拼写错的历史码，数值真实存在；**2026-12-11 已退役**：删行，号 2027 留在 state 当墓碑不复用，见 §5 第 2 条）, LoginAccountDataLoadFailed, LoginTimeout |
| scene（7） | EnterNodeUnavailable, EnterSceneGsInfoNull, EnterSceneYourSceneIsNull, ChangeScenePlayerQueueNotFound, ChangeScenePlayerQueueComponentGsNull, ChangeScenePlayerQueueComponentEmpty, EnterSceneFailed |
| mission / bag / entity（各 1） | PlayerMissionComponentNotFound, BagAddItemHasNotBaseComponent, EntityTransformNotFound |
| guild（1） | GuildIdGenUnavailable（原 guild 本地 map 迁入） |

（2026-10-18 追加）login 组新增两个故障码：`LoginAuthProviderUnavailable`（微信 / QQ 渠道或本服务渠道配置故障，含拿不到必需的 unionid）、`LoginTokenIssueFailed`（HTTP 登录路径 token 签发失败）。判定依据：都指向服务端依赖或配置，不是玩家凭证问题；玩家凭证无效仍回 `LoginAccountNotFound`（不标）。见 [third-party-login-end-to-end-design.md](./third-party-login-end-to-end-design.md) §三。上表数量是 2026-09-05 的快照，没有随之改动。

（2026-12-11 追加）上表里有 15 个码已退役（§2.11）：login 的 LoginFsmFailed、LoginDataSerializeFailed、LoginDataParseFailed、LoginFSMLoadFailed、LoginFSMEventFailed、LoginAccountDataLoadFaile、LoginFsmInvalidEvent、LoginTimeout，scene 的 EnterSceneGsInfoNull、EnterSceneYourSceneIsNull、ChangeScenePlayerQueueNotFound、ChangeScenePlayerQueueComponentGsNull、ChangeScenePlayerQueueComponentEmpty，mission 的 PlayerMissionComponentNotFound，bag 的 BagAddItemHasNotBaseComponent。下面「刻意不算故障」清单里的 LoginSessionDisconnect、EnterSceneGsFull、ChangeScenePlayerQueueFull、InvalidEnterSceneParameters 也已退役。login 新增 LoginCreatePlayerBusy、LoginAccountDeletionBusy 两个故障码。现行故障码以生成的 `generated/tables/tip_axis.json` 的 `faults` 为准（2026-12-18 为 54 个）。

**刻意不算故障**的，记在这里免得下个人反复纠结：

- common：`InvalidTableId / InvalidParameter`（请求参数不合法）、`FeatureUnavailable`（功能未开放，产品行为）、`RateLimitExceeded`（限流是保护生效）、`MessageSizeExceeded / MessageIdNotFound / RequestMessageParseError / ArraySizeTooLargeInMessage / NegativeValueInMessage`（全是客户端上行侧的问题）
- login：`LoginAccountNotFound / LoginAccountPlayerFull / LoginInProgress / LoginEnteringGame / LoginPlaying / TooManyDevices / LoginBeKickByAnOtherAccount / LoginSessionDisconnect`（正常的登录态与业务规则）
- scene：`EnterSceneSceneFull / EnterSceneMainFull / EnterSceneGsFull / ChangeScenePlayerQueueFull`（容量拒绝）、`EnterSceneYouInCurrentScene / EnterSceneChangingScene`（状态拒绝）、`InvalidEnterSceneParameters / EnterSceneParamError`（参数问题）
- attribute（25000 段，2026-09-05 由他人新增的 15 个码）：全部按名字是规则拒绝（池未解锁、点数不足、冷却、金币不足……）；`AttributePoolNotFound / DimensionNotFound / SchemeNotFound` 既可能是配置缺失也可能是客户端传错 id，拿不准，不标
- match：`MatchInternal` **2026-10-24 起已标 fault**（[global-match-hierarchical-pools.md](./global-match-hierarchical-pools.md) D8：16004 只留给权威库不可用）。下面说的 `playerId == 0` 出口还在，但在线域入口准入 `roleidentity.EntryInterceptor` 已经挡掉没有玩家身份的客户端请求，客户端走不到，走到就是内部调用的缺陷，算故障没有问题。以下是 2026-09-05 的原判断，留作历史：`MatchInternal` **拿不准，不标**。它的注释说是 Redis / snowflake 内部错误，但 match 同时把它当「缺少玩家身份」的参数校验出口（`joinqueuelogic.go` 的 `playerId == 0` 分支，`challengelogic.go` / `watchbattlelogic.go` 同形），一码两用；标了会把参数拒绝刷成故障告警。要标，先拆成两个码。另外两件事接手人必须知道：**match 至今没挂 `serverbase.UnaryInterceptor`**（`match_service.go` 只挂了 session 与 grpcstats 两层），所以 match 的任何 tip 码目前都没有运行时的故障定性消费者，标不标都不会产生一条 `rpc_inband_fault`；而且 `JoinQueueResponse` 同时带 `error_code` 与 `TipInfoMessage`，拦截器对非 0 `error_code` 走 `ErrorCodeClassifier`（见 `bizcode.go`），接拦截器时要把 `ErrorCodeClassifier` 也指到 tip 轴上，否则 fault 列对 JoinQueue 仍不生效。**2026-12-18 已挂**，取码改为 tip 优先，并补上了入队写库结局未知时排空证明不 Hold 的缺口，见 §2.12
- login（2026-12-18 追加）：`LoginLegacyGateLoginDisabled`（按配置关掉的旧 gate 凭据登录）、`LoginGateTicketAccountMismatch`（gate 票据发给了别的账号，只有改过的客户端会走到）。两处原先回标了 fault 的 `LoginUnknownError`，见 §2.11

### 2.10 Java 网关也按 fault 列定性（2026-10-18）

**状态**：已落码并随 `e611b5d8d` 入库；正式服务端导表与导表器 147 项测试已有通过证据，Go 本轮验收和主仓 Java 网关测试通过。主仓示例 starter 在 Surefire 加载前失败，尚未执行该测试，后续验收已停止；不代表全部完成。补丁版本、输入 SHA 条件、两版 Java 结果与未验证项见 交接文档（原 `docs/handoff/handoff-tip-fault-gateway-500-20261018.md`，已清理，见 `ccf2840b2`）。

**问题**：2026-10-18 的第三方登录缺口修复（[third-party-login-end-to-end-design.md](./third-party-login-end-to-end-design.md) §三）让 login 对渠道故障、令牌签发失败、账号目录读 Redis 失败都回 in-band 故障码（`LoginAuthProviderUnavailable` / `LoginTokenIssueFailed` / `LoginRedisError` 等，fault=1）。login 侧的 `serverbase` 已经按 fault 列告警，但 Java 网关不认识码表，把所有 in-band 错误都回 `CODE_AUTH_REJECTED`(401) + `upstream_err=<tip>`：客户端拿到的是「凭证被拒、请重新认证」，而真实情况是「服务端出错、稍后重试」——微信挂了时让玩家反复重走 OAuth 毫无意义。

**约束**：故障分类只能来自 fault 列（AGENTS.md §4.4、§7.5），网关里不许手写一份 `{2035, 2036, …}`。`/api/login`、`/api/refresh-token` 的应答形状是两版共享的客户端契约（AGENTS.md §12），两版同批改。

**方案比较**：

| 方案 | 做法 | 结论 |
|---|---|---|
| (a) 导表器加 Java 模板 | 与 `faults.go` 同一份 rows 生成只依赖 JDK 的 `TipFaults.java`，网关按它定性 | **选**。Java 版的 login 也是 Java：无论分类放网关还是放 login，Java 版都需要一份 fault 列的 Java 产物，(a) 一份产物两版共用；不改任何 proto |
| (b) LoginResponse 加故障标志 | login 用 `tip.IsFault` 填一个 bool，网关只读标志 | 不选。`LoginResponse` 也经 gate TCP 回客户端，是客户端可见 proto，要两版加客户端同批改；Java 版 login 照样需要 Java 故障表，省不掉 (a)；还把服务端内部分类漏进了客户端协议 |
| (c) gRPC trailer 带定性结果 | `serverbase` 拦截器写 trailer，网关读 | 不选。隐式契约，网关的手编 gRPC 客户端要另抓 trailer，Java 版走 Dubbo 要另做 attachment，两版机制各异；为一个消费者给所有服务的拦截器加副作用 |

(a) 的代价是**版本偏斜**：网关编译进去的是它构建时的表，而 login 回的码来自 login 构建时的表。方向与后果见下文「边界」。

**做法**：

- **产物**：`generated/code/java/tip/TipFaults.java`（`com.game.table.tip.TipFaults`：`FAULTS` 列表 + `isFault(int)`），由 `enum_gen._generate_tip_faults` 与 `faults.go` 从同一份 rows 生成，两边的码集合不可能分叉。整棵 Java 代码树照旧部署进 `java/config_node`；`tip/` 另部署到 `java/gateway_node/src/main/java/com/game/table/tip/`（`exporter_config.yaml`）。CI `exporter-tests.yml` 把 `generated/code/java/tip` 纳入漂移检查，并 `cmp` 两份部署副本。
- **本仓网关**：`LoginService.httpCodeForUpstreamTip` —— `TipFaults.isFault(tip)` 回 `CODE_INTERNAL`(500)，否则 `CODE_AUTH_REJECTED`(401)；`RefreshTokenService` 用同一映射。in-band 故障打一条 warn（不带凭证）。
- **Java 版**：`tools/ContractSync.java` 把同一个文件原样复制到 `game-table/src/main/java/com/game/table/tip/TipFaults.java`（受管路径，`--check` 覆盖），复制前核对每个故障码的码名 / 码值与同批 tip proto 一致；`game-gateway` 依赖 `game-table`（只用 `TipFaults`），`LoginHttpService.codeForUpstreamTip` 登录与刷新共用。

**客户端契约变化**（两版同批，HTTP 状态都仍是 200，变的只是 JSON `code`）：

| login 回 | 以前 | 现在 |
|---|---|---|
| in-band 业务拒绝（如 `LoginAccountNotFound` 2000） | `401`，`upstream_err=2000` | 不变 |
| in-band 故障码（fault=1） | `401`，`upstream_err=<tip>` | **`500`**，`upstream_err=<tip>` |
| 没有码、只有 message；本二进制不认识的码 | `401` | 不变 |

message 的取法没有变：上游只填 tip 码、没有参数文案时，通常为 `upstream_err=<tip>`；上游填了 `TipInfoMessage.parameters` 时，沿用各版网关既有的参数解析或拼接结果，并不保证始终是该字符串。客户端此前见到的 500 只有 `login_unavailable` / `internal_error` / `unknown_zone` 几种 message，现在 500 的 message 也可能是 `upstream_err=<tip>`。客户端应把 500 当「服务端出错、稍后重试」；保留 tip 码用于排障，当前客户端没有通用 tip 文案表，登录路径不解析该字符串。robot 把非 0、非排队一律当失败，不区分 401 / 500，不受影响。

**客户端核对结果**（2026-10-18，只读，客户端仓 HEAD `5e2d4561`，未改客户端）：

- 只按 JSON `code` 分支（`GatewayHttpClient.cs`、`GameClient.DescribeLoginCode`），全仓没有按 message 精确匹配 `login_unavailable` / `upstream_err` 的地方，500 的 message 变成 `upstream_err=<tip>` 不会落进错误分支。
- HTTP 登录失败不清 token、不自动重试。当前客户端只走口令登录，没有接微信 / QQ；也不调用 `/api/refresh-token`（刷新走 gate TCP 消息）。所以这次改动对现有客户端只有一个效果：fault 码不再显示成「账号或密码错误」。
- 剩余：500 的文案是「登录失败(upstream_err=2035)」这类技术串，没有「稍后重试」。补这一句文案的可选补丁已备好，打它需要客户端任务授权（AGENTS.md §9）。

**第三方登录的「稍后重试」= 重新拉起渠道授权**：微信 code 一次性，2036 时 code 已被消费，2035 时也不能确定没被消费。第三方登录失败后的恢复流程统一重新拉起渠道：微信重新授权拿新 code，QQ 重新拉起渠道取得新凭据，再发起登录；不把旧 `auth_token` 原样重发作为恢复流程。这里约定的是客户端恢复策略，不表示 QQ access_token 也只能使用一次。口令登录不消耗渠道一次性凭证，可以用原凭证重试。

**边界**：

- **版本偏斜**：login 新增一个故障码而网关没重新构建 → 这个码回 401，即改造前的行为，不会更糟；把一个码从 fault 改成非 fault 而网关没重新构建 → 旧网关仍回 500。所以**改 login 会回的码的 fault 列，要与两版网关同批发布**。
- **fault 列多了一层客户端可见语义**：对 `/api/login`、`/api/refresh-token` 会回的码，翻转 fault 就是把客户端行为从「重新认证」改成「稍后重试」（或反过来）。判定原则不变（上面的表），但改 login 组时要知会客户端。
- **本二进制不认识的码按 401**，刻意不按 500：新加的码更可能是业务拒绝（例如将来的封禁），回 500 会让客户端对一个永远不会好的结果无限重试。
- **不涉及**：gate TCP 上的 Login（客户端直接拿 `TipInfoMessage`，自己按码处理）；`/api/assign-gate` 等不回 tip 的接口；login 以 gRPC status 失败的映射（第三方登录缺口修复已改为只有 UNAUTHENTICATED / PERMISSION_DENIED 回 401）。

### 2.11 缺文案的 61 个码：补文案、退役、换码（2026-12-11；12-18 补 login 两处）

**起因**：导表器对 B 列为空的码只告警，`81189e208` 的导表 CI 报 61 个。这些码到了客户端只能显示裸编号或客户端自己的兜底文案。同日第一轮把 60 个全部补上文案、只退役了错拼的 2027；复查时逐个码去找「谁在发它」，发现一半没有任何产生方，还有几个名字说的不是实际发生的事，于是重做成下面的三类处理（第一轮的逐码记录在 [PROGRESS.md](../PROGRESS.md) 同日「Tip.xlsx 补齐 60 个码的中文文案」条目，已被这一节取代）。

**怎么查产生方**：本仓 C++ / Go / robot、Java 版、Python 版、客户端四处都要搜，各语言的写法不同：Go `LoginError_kXxx`，C++ `kXxx`，Java `kXxx_VALUE`，C# `KXxx`。Python 版直接写数字，只能按号搜。搜到了也不等于有产生方：2022 的唯一出处是 login 的哨兵错误 `errAccountDirectoryCorrupt`，可没有任何函数返回它，那条分支走不到（分支与哨兵已一起删掉）。

**分三类处理**：

| 类 | 个数 | 处理 |
|---|---|---|
| 有产生方，只是没写文案 | 31 | 补中文文案，`data/localization/TipText.xlsx` 补英文 |
| 没有任何产生方（死码） | 27 | 删行退役，号留在 state 当墓碑，永不复用（§2.3） |
| 有产生方，但名字说的不是实际发生的事 | 3 | 产生方改发准确的码，旧码退役 |

死码为什么退役而不是补一句笼统的文案：留着的码会被下一个人当正规码引用（2027 就是 2029 的错拼重复）；项目还没上线，没有已发布的客户端、存档或队列消息引用它们，现在退役没有兼容代价。

**退役的 27 个死码**（f = 原先标了 fault）：

- login：2013 `LoginCreateConnectionAccountEmpty`、2014 `LoginEnterGameConnectionAccountEmpty`、2016 `LoginSessionDisconnect`、2019 `LoginFsmFailed`(f)、2022 `LoginDataParseFailed`(f)、2025 `LoginFSMLoadFailed`(f)、2026 `LoginFSMEventFailed`(f)、2027 `LoginAccountDataLoadFaile`(f，2029 的错拼重复)、2030 `LoginFsmInvalidEvent`(f)、2031 `LoginTimeout`(f)
- scene：3001 `EnterSceneNotFull`、3009 `EnterSceneEnterCrossRoomScene`、3010 `EnterSceneGsInfoNull`(f)、3011 `EnterSceneGsFull`、3012 `EnterSceneYourSceneIsNull`(f)、3013 `EnterSceneChangeSceneOffLine`、3015 `EnterSceneChangingGs`、3016 `ChangeScenePlayerQueueNotFound`(f)、3017 `ChangeScenePlayerQueueFull`、3018 `ChangeScenePlayerQueueComponentGsNull`(f)、3019 `ChangeScenePlayerQueueComponentEmpty`(f)、3020 `ChangeSceneEnQueueNotSameGs`、3021 `InvalidEnterSceneParameters`
- mission：5003 `PlayerMissionComponentNotFound`(f)、5005 `ConditionIdOutOfRange`、5006 `MissionNotInProgress`
- bag：6002 `BagAddItemHasNotBaseComponent`(f)

**换码的 3 个**：

| 旧码 | 实际发生的事 | 改发 |
|---|---|---|
| 2020 `LoginDataSerializeFailed`(f) | login 建角、申请或撤销注销时内部步骤失败（Redis、账号目录、发号、名字登记），以及读账号目录失败。都和「序列化」无关 | 建角：新码 2060 `LoginCreatePlayerBusy`(f)；注销：新码 2061 `LoginAccountDeletionBusy`(f)；读账号目录失败：2029 `LoginAccountDataLoadFailed`(f)，登录、建角、进游戏三处统一 |
| 3022 `CheckEnterSceneCreator` | 只有 Python 版单机模式在发：进别人的私有场景 | 3007 `EnterSceneSceneNotFound`：按「不存在」回，不透露它在 |
| 6006 `BagItemNotStacked` | 批量入包整批放不下，和「没叠起来」无关 | 6014 `BagInsufficientBagSpace`（C++ 22 个文件 43 处） |

**同批修的产生方**（码本身不退役）：

- **建角时客户端传错参数**（职业不存在、性别越界、外观不合法或已退役）原先回标了 fault 的 2015 `LoginUnknownError`，客户端一传错就记一次服务端故障。改回 1005 `InvalidParameter`，不标 fault：客户端传错参数不算故障（§2.9 判定原则）。
- **切线被 scene_manager 拒绝**原先一律翻成笼统的 3023 `EnterSceneFailed`，玩家看不出该换线还是该等。改为 22（线不可用）→ 新码 3029 `SceneChannelUnavailable`，23（线满）→ 3006 `EnterSceneSceneFull`，24（切线冷却）→ 新码 3030 `SceneChannelSwitchCooldown`，其余仍是 3023。为什么不复用 3007、1008，见 [world-channel-switch.md](./world-channel-switch.md) §3.3。三处实现：C++ `PlayerLifecycleSystem::SceneChangeRejectionTip`、Python 版 `nodes/scene_travel.py` 的 `_CHANNEL_REJECTION_TIPS`、客户端 `SceneChannelClient`；三处各有单测钉住号值。
- **login 两处客户端侧的拒绝**（2026-12-18）原先回 2015 `LoginUnknownError`(f)：开关 `LegacyGateLoginEnabled` 关掉以后 gate 上的口令 / 第三方凭据首认证，以及这条连接的 gate 票据是发给别的账号的。这两处都只有老客户端或改过的客户端会走到，回故障码的后果是开关一关，老客户端每重试一次就记一次服务端故障、打一次告警。改发两个不标 fault 的新码：2062 `LoginLegacyGateLoginDisabled`「当前客户端的登录方式已停用，请更新客户端」、2063 `LoginGateTicketAccountMismatch`「连接凭证与当前账号不符，请重新登录」。看旧路径还剩多少尾巴用 `login_auth_path_total{path="legacy"}`，本来就不靠故障计数。代码里原先写着「等弃用遥测显示尾巴不收敛、下一轮导表时再加专用码」：没上线就没有老客户端要兼容，这一轮正好导表，不再等。

改完以后本仓 C++ / Go 与 Python 版都不再发 2015。它暂不退役：Java 版还有 5 处在发（票据不符 1 处、建角参数非法 4 处，见 Java TODO），Java 改完以后按上面的办法退役。

**文案口径**：文案按产生方的真实场景写，一个码有几个产生方，文案要对每一个都成立。例如 2029 在登录、建角、进游戏三处都发，文案只说「账号数据加载失败，请稍后重试」，不提具体步骤；3006 现在只有切线满员一个产生方，文案从「该场景人数已满」改成「该线路人数已满，请选择其他线路」。

**数量**：现行码 687 → 663（退役 30、新增 6），故障码 67 → 54（退役 15、新增 2）。

**防止再犯**：

1. **缺文案导表失败**。`enum_gen.py` 的 `_check_tip_axis` 把 B 列为空从告警改成失败，导表器单测钉住。加码时必须同时写文案。
2. **Python 版不再手抄码表**。导表器多出一份 `generated/tables/tip_axis.json`：`segments` 是各组的段（含只剩墓碑的组），`faults` 是故障码，和 Go 的 `segments.go` / `faults.go`、Java 的 `TipFaults` 出自同一份数据。Python 版 `src/xuanming/tip_axis.py` 读它，portal 登录和排行奖励原先各手抄一份，已删除。手抄的那两份早已漂移：段表 29 段（现在 36 段），12 段的上界过时（例如 login 2056→2061、appearance 33009→33027），34000–40000 共 7 段整段缺失；两份故障码集合互相也不一致（portal 有 34011，排行奖励没有）；12 个现行故障码两份都没有（2058、14071、16078、33027、35000、36001、36013、37000、38000、39000、39011、40013）。
3. **Python 版扫退役码**。Python 版按数字发码，退役一个码不会编译失败。`tests/test_tip_axis.py` 用 AST 扫 `src/xuanming` 的全部整数，等于「已分配但已退役」的号就失败（物品 id 3001 这类同号不同义的列在例外里）。
4. **Python 版配表要整目录同步**。2026-12-13 那次同步只拷了一部分：漏了新文件 `tip_axis.json`，`tip_text.json` 停在 625 个码。`tip_axis.py` 在导入时读这个文件，缺了 portal 和排行奖励起不来。12-18 已从本仓 `generated/tables` 补齐；Python 版没有 CI，这类问题只有跑它的 pytest 才看得见，所以每次导表后的同步与 pytest 都写进了给 Gemini 的步骤（**2026-12-21 起有了 CI**：Python 仓 `.github/workflows/python-tests.yml` 在推到 main、往 main 提 PR 时于 Linux + Python 3.13 跑全量 pytest，取舍写在该文件头部）。12-18 又在 `tests/test_tip_axis.py` 加了两条：`tip_text.json` 和 `tip_axis.json` 必须出自同一次导表（一份新一份旧就失败），`login/tips.py` 里起了名字的码必须在随包的 `tip_text.json` 里（代码先于配表改了码就失败）。

### 2.12 match 挂上故障拦截器；回包里 tip 优先于 error_code（2026-12-18）

**起因**：§5 第 1 条登记的残留——match 没挂 `serverbase.UnaryInterceptor`，它的 tip 码没有运行时的故障定性，`kMatchInternal`（匹配权威库、Redis、发号器出错）出多少次都不打 `rpc_inband_fault`、不计故障。按「登记成残留也算留」的口径当天收口。

**查的过程里多出一个数据一致性缺口**。全仓只有一个回包同时带两个错误字段：match 的 `JoinQueueResponse` 有 `uint32 error_code = 1` 和 `TipInfoMessage error_message = 3`，入队代码的每个失败出口都把同一个 tip 码填进两个字段。`serverbase.ExtractBizCode` 原来是 error_code 非 0 就用它，并把它当成「本服务的私有码表」：

- 故障拦截器：没传 `ErrorCodeClassifier` 时私有码一律算业务拒绝。这是 §2.9 记过的「接拦截器时要把 ErrorCodeClassifier 也指到 tip 轴」。
- **排空证明**：`PublicationAdmission` 判「这次请求结局是否未知」用的是零值 `Options`，同样把入队的 `kMatchInternal` 定性成业务拒绝，**不 Hold**。入队失败的出口里有写匹配权威库失败（`Authority.Join` / `PrepareJoin`，提交结局可能未知），排空证明却照样通过。match 别的方法只填 tip，同一个码会 Hold；只有入队漏了。

**改法**：

1. `ExtractBizCode` 改成 tip 优先：`error_message.id` 非 0 就用它，否则才用 `error_code`；两个都为 0 时照旧记 `error_code`。理由：`TipInfoMessage` 这个类型本身把码表钉死了，`error_code` 是哪套码表要看服务。这条规则只影响两个字段都有的回包（全仓只有入队这一个），data_service、scene_manager 只有 `error_code`，不受影响。故障拦截器和排空证明都读这个函数，一处改完两处都对。
2. match 的拦截链最内层由 `serverbase.WriterFrozenInterceptor()` 换成 `serverbase.UnaryInterceptor(serverbase.Options{ErrorCodeClassifier: serverbase.TipVerdict})`。写者闸门冻结的处理两者相同（都走 `retryableWriterFailure`），新的一层多出故障定性。`ErrorCodeClassifier` 也用 tip 轴：match 的 `error_code` 填的就是 tip 码，万一将来有出口只填了 `error_code`，定性也不会错。
3. `WriterFrozenInterceptor` 只有 match 在用，换掉后删除，它的单测改测 `UnaryInterceptor`（`writer_frozen_test.go`、`publication_admission_test.go`）。
4. 单测：`bizcode_test.go` 钉住新优先级（两个都非 0 以 tip 为准；tip 没填用 error_code）；`publication_admission_test.go` 加入队形状的两例（故障码 Hold、业务拒绝不 Hold，改前第一例不 Hold）；`go/match/match_service_inband_test.go` 按源码结构核对 main 挂了这一层且 `ErrorCodeClassifier` 是 `TipVerdict`——删掉它别的测试照样全绿，match 的故障却不再告警，所以要单独钉住。

**为什么不删 `JoinQueueResponse.error_code`**：改了优先级之后它不再影响任何定性，留着没有行为上的代价；删它是协议整理，要同时改客户端 `BattleClient.cs`、robot 的冒烟场景与单测、Python 版、Java 版里读它的地方，没有行为收益。当时另有窗口正在改 match 的入队代码（`global_match.go` 等），删字段会和它冲突。决定保留，入队的失败出口继续两个字段填同一个码。

**别的服务的排空判定核过一遍**：用 `PublicationAdmission` / `RootAdmission` 的有 chat、friend、guild、trade、player_inbox、data_service、match 和 domainhost（mail、payment、rank）。只有 data_service 的回包用私有 `error_code`，它另有 `holdDataServiceFaults` 按自己的故障码 Hold；其余回包只带 tip，零值 `Options` 定性正确。scene_manager 不在排空准入上。

**哪些服务挂了故障拦截器**：chat、data_service、db、friend、guild、login、player_inbox、player_locator、scene_manager、trade、match，以及 domainhost 承载的 mail、payment、rank。没挂的两个是有意的：client_rpc_router 只转发，转发失败回的 `kServiceUnavailable` 由它自己的转发结果指标和抽样日志覆盖，再挂一层会在下游故障时逐条刷 ERROR；content_guard 的回包不带 tip 码。C++ 场景节点没有 gRPC 服务端拦截器这一层，等价的定性 2026-12-19 起做在玩家消息的派发入口，见 §2.13。

### 2.13 C++ 场景节点也按 fault 列定性（2026-12-19）

**起因**：§5 第 3 条 2026-12-18 复核出的缺口。Go 服务回的 in-band 故障码由 `serverbase.UnaryInterceptor` 打日志、计数；场景节点回给玩家的故障码（如 `kServiceUnavailable`）既不计数，也没有统一的日志，只靠各出口自己打。

**做法**（与 Go 同一口径，分类只来自 fault 列，C++ 不另写码表）：

- **产物**：导表器加模板 `templates/tip_faults.h.j2`，`enum_gen._generate_tip_faults_cpp` 与 `faults.go`、`TipFaults.java` 用同一份 rows 生成 `generated/code/cpp/tip/tip_faults.h`：按码升序的 `kFaultTipIds`（`std::array<uint32_t, N>`）和 `constexpr bool IsFaultTip(uint32_t)`（二分查找），只有头文件。`exporter_config.yaml` 把 `tip/` 部署到 `cpp/generated/table/code/tip/`；CI `exporter-tests.yml` 把两处纳入漂移检查，并 `cmp` 部署副本。
- **回包**：玩家请求都经 `scene_handler.cpp` 的 `ProcessClientPlayerMessage` 派发。`CallMethod` 之后、序列化之前调 `PlayerTipSystem::ObserveReplyTip(method, response)`，按反射读非 Empty 应答的 `error_message.id`（生成层编译期断言保证非 Empty 应答都有这个字段）。handler 写的码，与退出闸、GM 闸用 `WriteRejectTip` 写的码都读。
- **推送**：`PlayerTipSystem::SendToPlayer` 推送前做同样的定性，方法记推送方法本身 `SceneClientPlayerCommon/SendTipToClient`。回包和推送是两次下发，各计各的。
- **是故障码时**：打一行 ERROR `rpc_inband_fault method=<服务短名/方法> code=<码>`，事件名与 Go 的 `serverbase.EventInbandFault` 相同（派发里打的日志由 `tracing::ScopedPlayerId` 带上 player_id）；指标 `rpc_inband_fault_total{method, code}` 加一，与 Go 同名，一条查询覆盖两边。标签只有方法和码：没有 Go 的 `source`（这里只有 tip 一套码），`player_id` 不进标签。业务拒绝和码 0 不打日志、不计数。采集器由 `nodes/scene/main.cpp` 调 `PlayerTipSystem::RegisterMetrics()` 登记。
- **单测**：`cpp/tests/cross_zone_test/player_tip_fault_test.cpp` 五例——故障表严格升序且 1003 是故障、1006 不是；回包的故障码计数；业务拒绝不计；码 0 不计（未填、显式写 0、Empty 应答）；推送与回包同口径。导表器 `tests/test_tip_axis.py` 加三例——C++ 表与 Go 表码集合相同；故障表为空时也生成合法的 C++；关掉 C++ 输出时不生成。

**热关停回的 1003 刻意不读**。§5 第 3 条复核原文提到热关停闸，说的是它也在这个派发入口里；实现时核对了 Go 的口径，定为不读：

- 热关停是运维主动关掉某个方法，不是服务端出错；被拒的次数已由 `killswitch_blocked_total{method}` 计。
- Go 的热关停是拦截器链外层，回 gRPC 状态，从不进 `rpc_inband_fault`；client_rpc_router 按目标方法热关停，记在自己的转发结果指标里，也不进。两边口径一致。
- 关停期间每条被拒的请求都会走到这里，逐条打 ERROR 会让止血阀本身成为日志放大面。[rpc-kill-switch.md](./rpc-kill-switch.md) §11 要求逐条明细只打 DEBUG。

交接在途、换路由过期两条分支在派发入口直接返回，由 gate 回码，本来就不经过定性。

**没做的**（不在这一条的范围里）：

- 不区分「不在轴上的码」：Go 的 Unknown 判定要用段表，`tip.Segments` 仍只有 Go 版。C++ 把不认识的码当作非故障。
- 业务拒绝不计数，没有 Go 的 `rpc_inband_reject_total` 和耗时直方图。
- 序列在第一次出现时才创建，所以同一个（方法, 码）的第一次在 `increase()` 上看不到，这一点与 Go 的同名指标相同。

**边界**：scene 节点编译进去的是它构建时的故障表。改 scene 会回的码的 fault 列，要和 scene 节点同批发布（与 §2.10 网关的版本偏斜同理），否则新标的故障码回给玩家时不会打 `rpc_inband_fault`。

**顺带修的导表器单测问题（2026-12-19）**：核对这一条的导表器单测时发现，公共配置 `tests/conftest.py` 的 `make_config` 打开了 C++、Go，却没给各语言的输出目录；`LangConfig` 的目录缺省是 `Path()`，也就是跑 pytest 时的当前目录。

- `test_manifest.py` 的 `test_generated_loaders_embed_schema_digest_and_hot_reload_list` 又打开 Java，再调 `generate_config_classes`，会把 `table_loader.h`、`table_loader.go`、`TableLoader.java` 等写进当前目录。CI 和 readme 都在 `tools/data_table_exporter` 下跑，留下的未跟踪文件没人认领，容易被顺手提交。
- 还有一处更坏的潜在情况：Go 打开且 `go.deploy` 为空时，`_deploy` 会扫 `grpc_service_scan_dir` 的每个子目录，把 `code_dir` 的上一级拷进去。两者都留在当前目录，就是把整个目录拷进它自己的子目录。现有用例都显式给了部署项，没有触发。

改法：`make_config` 用 `_lang_config` 把三门语言的所有输出目录都指进 `tmp_path`；gRPC 扫描目录指向一个不存在的目录，扫描就是空操作。`test_tip_axis.py` 里为这件事单独设的两处覆盖和说明随之删掉。这和 §6.2 第 4 条修 `schema_dir` 是同一类问题：测试绕过 `load_config` 直接构造配置时，凡是缺省为 `Path()` 的目录都要显式指进 `tmp_path`。

### 2.14 成功码只有一个（2026-12-18 ～ 12-25）

**起因**：C++ 里返回 tip 码的函数有两种成功值并存。绝大多数回 `kSuccess`（1000），战斗引擎四个（`SetActorAuto`、`SubmitSurrenderVote`、`UpdateBattlePrep`、`SubmitBattlePing`）、场景技能一个（`CheckSkillWritable`）、gate 换角闸一条链（`EnterGameRoleSwitchRejectTip` → `LoginTransitionRejectTip` → 路由 lane 的发出钩子）、跨服旅行两个（`StartTravelHandoff`，`RequestZoneTravel` 转发它的结果）回 0；技能修习的四个应答收尾 lambda 也按 0 判成功。12-10 新写的投降用例按 `kSuccess` 断言，实际回 0，12-15 接进 CI 才发现。

跨服旅行这处最后才找到（12-22）：0 写成了具名常量 `kTravelAccepted`，按字面 0 找的扫描和守卫都看不见它。它的注释说「返回值会原样当成 tip id 回给客户端，所以不用 `kSuccess`」，实际上三个调用方都只在被拒时才用它（客户端请求写进 `error_message`，换图应答推一条 tip，组队跟随只记日志），已受理时返回值不出进程。常量已删，改回 `kSuccess`。**教训：不要给成功另起名字**，「已受理、不代表已到达」这种含义写在函数注释里。

**为什么不能两种并存**：

- 0 不在码轴上：`common_error` 从 1000 起发号，各枚举里值为 0 的 `k*_errorOK` 只是 proto 要求的占位。
- 类型帮不上忙：都是 `uint32_t`，比错了照样编过。拿 `err != 0` 去判一个回 `kSuccess` 的函数，每次成功都按失败处理，还会把 1000 写进 `error_message`；反过来也一样。两种错都要走到成功路径才暴露，而 gate、场景的 gtest 当时都不在 CI 里。

**方案比较**：

| 方案 | 结论 |
|---|---|
| 成功一律回 `kSuccess` | **采用**。C++ 产品代码 243 个返回 tip 码的函数（12-22 用守卫的判据数的），要改的只有上面 9 个；忘了赋值得到的 0 会被当成失败，是 fail-closed |
| 成功一律回 0 | 不用。要反过来改 230 多个函数和它们的调用方；0 又是协议里「没有提示」的取值，看不出是成功还是漏填 |
| `std::optional<uint32_t>` 或强类型错误码 | 不用。类型上最稳，但要改全部函数、调用方和 lane 的钩子类型，换来的保证静态守卫已经能给 |

**约定**：

| 在哪 | 成功怎么表示 |
|---|---|
| C++ 返回 tip 码的函数、lambda | 回 `kSuccess`；调用方与用例只与 `kSuccess` 比较，不与 0 比、不当布尔用 |
| 应答 | 不设 `error_message`。客户端把「没设」和「id 为 0」当成功，其余一律当失败，所以 1000 绝不能写进去。收尾 lambda 成功传 `kSuccess`，它自己判断要不要写 |
| 协议里可选的 tip 字段（`stop_tip_id`、`upgrade_block_tip_id`、资产指令的 `reason_tip_id`） | 0 = 没有提示，是客户端契约。用返回 tip 码的函数填它时要显式换算：`tip == kSuccess ? 0 : tip` |
| 配置表的 tip 格子 | 放行填 `kSuccess`（§2.8 的闸门管）。0 = 没填，按坏表回 `kInvalidTableData`，不许原样返回 |
| Go 服务 | 一律回零值 0，没有混用，不改。`serverbase.TipVerdict` 把 0 与 1000 都判成 OK |
| Python 版 | 一律回 0、按真值判（`if err:`），这是它从头到尾的写法，不照搬 C++。唯一混用的 `SceneBuffs.add` 12-22 改回 0，约定写进它的 `docs/rules/naming-and-boundaries.md` |
| Java 版 | 与 C++ 同向，未做，登记在 Java 仓 `PARITY.md`。跨服旅行不用改：它用枚举表示已受理，拼应答时才换成 id 0 |

各语言内部用什么值不要求相同：返回值不出进程，出进程的只有应答，而应答的约定是同一个。要避免的是**同一个仓里**两种并存。

**配置表格子这条路（12-22 补）**：表里的 tip 格子会直接当返回值用，没填就是 0，导表器允许 0（表示不引用任何码）。场景这边有三处没判：技能权限（`CanUseSkillInCurrentState`）、行为互斥、战斗状态互斥。填漏一格，技能没放出来，应答里的错误码 id 却是 0，客户端当成功。战斗引擎和 Java、Python 版早就按坏表拒绝。

「互斥」行的 tip 填 `kSuccess` 是另一种坑：C++ 会拦住动作、不进目标状态，却返回成功；Java、Python 版当放行。现在三版同一口径，C++ 的两张互斥表共用一处归一化 `StateMutexMatrix::SetTableRule`，没填的行装载时打 ERROR、照样拦住。当前表里两种行都没有，是先补上。没有放到导表期去拦：「允许」「打断」行的 tip 本来就不用，导表器按列查引用，分不出哪一行必须填。

**gate 错误信封这条路（12-25 补）**：路由 lane 与直连模式把发出钩子的拒绝码原样写进错误信封（`gate_lane::SendEnvelope`）。钩子误回 0 时请求确实不转发，但信封里的 0 会被客户端当成功（`mmorpg-client` `OutstandingCalls.cs`：`tip != 0` 才算失败），玩家看到「成功了」却什么也没发生，比报错更难查。现在 `SendEnvelope` 先过 `RejectionEnvelopeTip`：误传的 0 或 `kSuccess` 换成 `kServiceUnavailable`（确定未执行，可重试），并逐次记 ERROR（调用方缺陷，冒烟里没人认领即判红）。别的调用方都传具名错误码，守卫第 1 条也已挡住钩子回 0；这一层是出进程前的最后一道，信封的含义从此不依赖每个调用方都写对。用例 `routing_identity_test` 的 `ClientRequestLane.BeforeSendReturningZeroIsRejectedNotSent`、`ClientRequestLaneEnvelope.RejectionEnvelopeNeverCarriesASuccessTip`。Java（`ClientDispatcher.envelopeError`、`failRequest`）与 Python（`protocol.content(error=...)`）的错误信封调用方全传具名常量，没有算出来的码，不用改。

`MessageLimiter.tip_message` 也存 tip 码，但没有代码读它（限流固定回 `kRateLimitExceeded`），149 行里 146 行填的是 1000。谁以后直接返回它，超限就成了成功，下面第 4 条会判红。

**守卫**：`tools/scripts/tests/test_cpp_tip_success_code.py`，随 CI「C++ 构建门禁」的 `test_cpp*` 跑。值为 0 的 `k*_errorOK` 和具名整数常量先换成字面 0，再查四件事：

1. 返回 tip 码的函数和 lambda 不许回 0，只转发别人结果的函数也算；
2. 调用方（连同用例）不许拿它们的结果，或接住结果的变量，与 0 比较或当布尔用；
3. 不许按「形参 != 0」决定写不写应答的 `error_message`；
4. 返回 tip 码的函数不许把配置表的 tip 格子（`data/schema` 里标了 `cfg_tip_ref` 的列）原样返回。

第 2 条是关键：把函数改对、却漏改一个调用方，比两边都没改更糟，每次成功都会变成失败。核对办法是把改过的文件换回改前的内容（HEAD `fe2e71d89`）再跑：回 0 的 13 处、按 0 判的收尾 4 处全部报出，手工改过的 90 处用例断言（战斗 83 处、跨服旅行 7 处）一处不漏；只换回调用方，也照样判红；第 4 条换回改前的 `skill.cpp`，报出技能权限那一处。对现状零误报，两处登记的例外（`StopTipOf` 是协议字段的取值，`ValidateActorAction` 是防配置表填 0 的兜底）写明了原因。

---

## 3. 一次性重排

现有 13 组紧挨着排满、零余量，不重排就等于「老组永远加不了码」。既然 Tip.xlsx 可以完全改动、而且文案通道本来就没通（说明这套东西还没真正被客户端依赖），现在是最便宜的时候。

| | 旧 | 新 |
|---|---|---|
| common | 1-19 | 1000-1018 |
| login | 20-51 | 2000-2031 |
| scene | 52-75 | 3000-3023 |
| team | 76-93 | 4000-4017 |
| mission | 94-100 | 5000-5006 |
| bag | 101-115 | 6000-6014 |
| skill | 116-122 | 7000-7006 |
| buff | 123-124 | 8000-8001 |
| entity / actor_action / mount / reward / cross_server | 125-129 | 9000 / 10000 / 11000 / 12000 / 13000 |
| **guild**（原手写私有段 200-208） | — | 14000-14008 |
| **friend**（原手写私有段 220-226） | — | 15000-15006 |
| **match**（原从 1 开始撞号） | — | 16000-16019 |
| **mail**（2026-10-15 新建组，移植批次 M1） | — | 17000-17007 |

每组段宽 1000，当前余量 ≈980。`17000` 起为移植域预留（mail / chat / auction / trade / rank / dialogue / battle_result / grant），在 Tip.xlsx 末尾以注释占位；其中 mail 已于 2026-10-15 建组 `//mail_error base=17000 width=1000`（追加在表尾，见 [mail-system.md](./mail-system.md) §5.6 / §12.1），其余仍是注释占位。

**重排对源码调用点是符号安全的**：源码调用点引用的是 `kSuccess` 这样的符号而不是字面量；表内的 20 个数字引用则已显式迁移并加生成前闸门。三语言产物一起重新生成，旧号→新号的 129 条映射记在 state 的 `legacy_ids` 里，供排查历史日志。

但 `legacy_ids` **不是运行时翻译层**。如果旧数字已经进入已发布客户端、持久化数据、
队列消息或跨版本 RPC，单靠符号重编译并不兼容；必须协调客户端与全部生产者/消费者
同批升级，不能让旧轴与新轴滚动混跑。本次重排成立的发布前提是旧数字尚未形成这类
外部兼容承诺。客户端目录按仓库规则未由本次服务器侧变更读取，因此发布负责人必须
在上线前单独确认该前提。

---

## 4. 怎么加一个新码

1. 在 `data/tip/Tip.xlsx` 的对应 `//xxx_error` 组下加一行：A 列码名（**全局唯一**，建议带域前缀）、B 列中文文案（必填，空着导表失败）；`data/localization/TipText.xlsx` 加同名一行英文；若它是**服务端内部故障**（依赖挂了 / 状态缺失 / 序列化 / 超时，见 §2.9 的判定原则），`fault` 列填 `1`，否则留空
2. 跑导表器
3. 在服务的 `constants.go` 里加一行 `ErrX = uint32(table.XxxError_kXxxX)`。**不要**在服务里再写 fault map——分类由 `fault` 列生成到 `tip.Faults`，`serverbase.TipVerdict` 直接认得

**不要手写数字。** 三个服务的常量测试会逐个检查 `Err*` 右值，只接受
`uint32(table.<本域>Error_k...)`，并要求扫描到的常量集合与测试清单完全一致；
手写数字、包一层转换、别名或引用其他码轴都会失败。

新开一个域：在 Tip.xlsx 加一行组头 `//mail_error base=17000 width=1000`，其余同上。新组会生成新的 `.proto` 文件，需要同步 `cpp/generated/table/CMakeLists.txt` 与 `table.vcxproj`。

**退役或改名一个码**（§2.11）：

1. 先找全产生方：本仓 C++ / Go / robot、Java 版、Python 版、客户端。各语言写法不同（Go `LoginError_kXxx`，C++ `kXxx`，Java `kXxx_VALUE`，C# `KXxx`），Python 版写的是数字，要按号搜。搜到的出处要确认真走得到。
2. 有产生方，先让它改发准确的码（没有合适的就按上面加一个），再从 `Tip.xlsx` 和 `TipText.xlsx` 删行。号留在 state 当墓碑，永不复用（§2.3）。改名等于退役旧码、新发一个号。
3. 导表后：客户端按 `docs/rules/proto-and-tables.md` 第 2 节重新生成；`generated/tables` 整目录同步到 Python 版；Java 版跑 `ContractSync`，还引用旧码的地方会编译失败，照着改。

---

## 5. 已知残留

按「不假装做完」的口径列出来：

1. ~~**故障分类还是散的。**~~ **已收口（2026-09-05，见 §2.9）**：`Tip.xlsx` 加了 `fault` 列，`serverbase.tipFaultCodes`（33 条手写）与 guild 本地 map 删除，改消费生成产物 `tip.Faults`（34 条 = 33 + 1，迁移保真）。`kMatchInternal` 一码两用，刻意不标（§2.9；2026-10-24 起已标 fault）。只动了 Go 产物，没动三语言 proto。**仍散着的是消费侧**：match 没挂 in-band 拦截器，它的码没有运行时定性消费者（§2.9 末条）。**2026-12-18 已挂，见 §2.12。**
2. ~~**79 个码没有中文文案**~~ **已收口（2026-12-11）**：team 组 18 个此前已补齐；剩下的 61 个逐个查了产生方，31 个补文案、30 个退役（含拼错的重复码 2027），由 `tools/scripts/tip_missing_text_xlsx_patch.py` 一次改完，详见 §2.11；导表器已把缺文案改为失败。（同日第一轮曾把其中 60 个全部补上文案、只退役 2027，见 [PROGRESS.md](../PROGRESS.md)「Tip.xlsx 补齐 60 个码的中文文案」条目；复查发现一半是死码，改成了现在的做法。）以下是 2026-09-05 的原记录，留作历史：**79 个码没有中文文案**（165 个里有 86 个有）。导表时会告警列出。这是策划的活——直接打开 `Tip.xlsx` 填 B 列的空格即可，代码侧通道已经通了。按组分布：

   | 组 | 缺 / 共 | 例 |
   |---|---|---|
   | login_error | 18 / 32 | LoginSessionDisconnect … |
   | scene_error | 20 / 24 | EnterSceneSceneFull … |
   | team_error | **18 / 18** | TeamMembersFull … |
   | mission_error | **7 / 7** | MissionAlreadyCompleted … |
   | bag_error | **15 / 15** | BagAddItemBagFull … |
   | cross_server_error | **1 / 1** | SceneTransferInProgress |

   注意 team / mission / bag / cross_server 四组是**整组都没有文案**——这几个域的错误今天在客户端一个字都显示不出来。本次新加的 guild / friend / match 三组文案已写全。
3. ~~**C++ 侧没有段表。**~~ **已收口（2026-12-19，见 §2.13）**：按下面 2026-12-18 复核的三点做完。导表器从 fault 列生成 C++ 故障表 `tip/tip_faults.h`（`kFaultTipIds` + `IsFaultTip`）；场景节点在派发入口 `CallMethod` 之后、序列化之前读应答的 `error_message.id`，`PlayerTipSystem::SendToPlayer` 推送前同样定性；是故障码就打 `rpc_inband_fault` 的 ERROR，并给 `rpc_inband_fault_total{method, code}` 加一。与复核原文有一处不同：热关停回的 1003 不做定性，理由见 §2.13。段表仍只有 Go 版，C++ 没有用到它的地方，不生成。以下是原记录。`tip.Segments` 只生成了 Go 版，因为只有 Go 的 `serverbase` 需要按段定性；C++ 的 `PlayerTipSystem` 只负责把 tipId 发给客户端，不做分类。真需要时照 `tip_segments.go.j2` 加一个 C++ 模板即可。
   **2026-12-18 复核**：真正缺的不是段表，是 C++ 场景节点回包的故障定性——Go 服务有 `serverbase.UnaryInterceptor`，场景节点回给玩家的 `kServiceUnavailable` 这类故障码既不计数也不统一打日志，只靠各出口自己的日志。标准做法与 Go 同构，分类只来自 `Tip.xlsx` 的 fault 列，C++ 不另起一份：
   - 导表器照 `tip_faults.go.j2` 加一个 C++ 模板，生成有序的故障码数组和 `IsFaultTip(uint32_t)`；
   - 场景节点所有玩家请求都经 `scene_handler.cpp` 的 `ProcessClientPlayerMessage` 派发（GM 闸、热关停闸的 `WriteRejectTip` 也在这里），在 `CallMethod` 之后、序列化之前读应答的 `error_message.id`（非 Empty 应答都有这个字段，生成层编译期断言保证），是故障码就打稳定事件名 `rpc_inband_fault` 的 ERROR 日志（带方法名和码）并计数，`player_id` 不进指标标签；
   - `PlayerTipSystem::SendToPlayer` 主动推送的故障码同样计数。
   当天这个派发文件正被别的窗口修改，所以另开会话做，不在本轮动它。（2026-12-19 已另开会话做完，见 §2.13。）
4. ~~**客户端消费 `tip_text.json` 的那一半没做。**~~ **已收口**：客户端不读 `tip_text.json`，tip 文案随语种包走：导表器的 `localization_gen.py` 把 `Tip.xlsx` 的中文和 `TipText.xlsx` 的译文打进 `LocalePack.tip_texts`，客户端 `UiText.GetTip` / `FormatTip` 按码取（`UiLocalizationStore.TryGetTipText`）。以下是原记录：产物已经出了，客户端仓怎么读、什么时候读，属于客户端排期。
5. **`data_service` 与 `scene_manager` 有各自独立的 `error_code` 轴**（0..17 / 0..16），不在本次范围。它们不经 `TipInfoMessage`，与本轴无关，但同样是「三套码表并存」的一部分，见 `serverbase/doc.go`。
   **2026-12-18 定为保留，不算残留**：两套都是服务之间的内部码，不给客户端看；两个服务都用 `FaultCodeSet` 给出自己的故障码，data_service 还有 `holdDataServiceFaults` 按私有码 Hold 排空证明，scene_manager 不在排空准入上。`ExtractBizCode` 按字段类型分辨码表，两个字段都有时 tip 优先（§2.12），不会混。并进 tip 轴要改两份内部协议和全部调用方，没有行为收益。
6. **导表器下有 3 份 v1 旧状态文件副本，全是陷阱。**（本条初稿只写了 1 份，是漏查——`find . -name tip_enum_ids.json` 实际 4 份命中。）

   | 路径 | 格式 | 说明 |
   |---|---|---|
   | `state/mapping/tip_enum_ids/tip_enum_ids.json` | **v2** | **唯一活的**（配置 `state_dir: ./state`） |
   | `mapping/tip_enum_ids/tip_enum_ids.json` | v1 | `core/_old/` 旧实现遗留，仍被 git 跟踪，2026-06-03 后没动过 |
   | `core/mapping/tip_enum_ids/tip_enum_ids.json` | v1 | 同上 |
   | `core/state/mapping/tip_enum_ids/tip_enum_ids.json` | v1 | 同上 |

   `core/_old/` 已确认零 import（死代码）。三份 v1 副本里的号还是旧的 `1..129`，
   下一个人很可能改错文件、然后疑惑为什么不生效——或者更糟，照着旧号去排查线上问题。
   建议连同 `core/_old/`、`templates/_old/` 一起清理；删的是被跟踪的文件，留给你拍板。
   （`mapping/table_index_mapping/` 下两份与 state 里内容相同，同理。）
   **2026-12-18 已删**（负责人要求查出的问题当场修）：`mapping/`、`core/mapping/`、`core/state/`（多一份 `operator/id_pool.json` 旧副本）、`templates/_old/` 共 19 个被跟踪的文件。`core/_old/` 此前已不在。删前核过：导表器只认 `exporter_config.yaml` 的 `state_dir: ./state`，`enum_gen.py` 的发号状态、操作符号池都从 `cfg.state_dir` 拼路径，没有代码、测试、CI 或脚本按这几个路径读写。
7. **`tip_text.json` 不在运行时批次清单里**（2026-12-11 新增的 `tip_axis.json` 同理）。**2026-12-18 定为有意如此，不加**：这两份跟代码走，不跟热更的表批次走——代码里写的码要和随包的码轴一致，热更配表不能改它（Python 版 `tip_axis.py` 的说明同此）；放进批次清单反而会让它们跟着热更替换。完整性另有守护：本仓 CI 重新生成并检查工作区漂移；Python 版 `tests/test_tip_axis.py` 查两份出自同一次导表、代码里起了名字的码都在表里（§2.11 第 4 条）。以下是原记录。`generate_manifest` 按 `tables` 列表遍历、不扫目录，所以只覆盖表的 json/pb 产物——`generated/code/**` 下的三语言代码与 tip proto 本来也都不在。CI 已通过重新生成 + 工作区漂移检查覆盖 state、tip proto、段表、文案表及全部业务表 JSON/PB/manifest，并静态核对 Go/C++/Java protobuf 枚举、Java 部署副本及 C++ 工程 wiring；但运行时若也要校验文案表批次完整性，仍需给 manifest 增加 extras 概念。

---

## 6. 验证记录（Gemini）

2026-09-03 在 Windows live checkout 依次执行；导表器使用
`protoc 35.1`、Python 3.14.7 / protobuf 7.36.0，C++ 使用 VS 18 MSBuild
`Debug|x64` 且始终 `/m:1`。

- 导表器：`pytest tests/ -q` 为 **73 passed**。覆盖分段发号、墓碑、
  真表 tip 引用、异常传播、deterministic PB、Java staging 及生成源/部署
  孤儿 fail-closed。
- 全量导表：exit 0；16 组 / 165 码自检通过，扫描 46 个业务表内
  tip 引用，三语言 protobuf 生成成功，`Deploy: 10 OK, 0 failed`。
  同一受控产物集再跑一次：**1158 个文件，added/deleted/changed 均为 0**。
- Go：`shared`、`guild`、`friend`、`match` 均 `go build ./...` exit 0；
  `serverbase` 及三个服务的 constants 测试均 exit 0。
- C++：`game.sln` 全解决方案串行构建 exit 0；`table.vcxproj` Rebuild
  exit 0，新增 guild / friend / match 三份 `pb.cc` 已编译进 `table.lib`。
  `turn_battle_engine_test` 运行 **24/24 PASS**，`configuration_table_test` 读取真实
  PB 运行 **37/37 PASS**。
- Java：`config_node/mvnw.cmd -B test` exit 0，编译 196 个源文件，
  `BUILD SUCCESS`。该工程当前没有 Java 测试（Surefire: `No tests to run`），
  因此这条只是编译门禁证据。
- CI 定义：YAML 解析通过；真实 Tip/业务表闸门与 16 组三语言
  protobuf/C++ wiring 脚本均在本地按 workflow 正文执行通过；workflow
  还会直接编译 Java `config_node` 消费端。

未计为 PASS 的边界：本机缺 `no_raw_ptr_check.exe` / `clang-query`，所以 C++
`no-raw-pointer-member` 检查显示 **SKIP**；本次遵守仓库规则没有读取或运行客户端，
发布前仍必须按 §3 确认旧码未形成外部兼容承诺。

### 6.1 复核发现的遗留项与处置（2026-09-03）

产物对拍与工程 wiring 复核又查出 4 项，其中 2 项是本次改造自己的漏项：

| # | 项 | 性质 | 处置 |
|---|---|---|---|
| 1 | `table.vcxproj.filters` 漏了 friend/guild/match 六项 | **本次漏项**：只改了 `table.vcxproj`（编译清单），忘了配套的 `.filters`（VS 分组视图）。不影响编译，但新文件在 VS 里会散落在工程根下 | **已补**。并做了三方对拍：CMakeLists 16 项 / vcxproj 16+16 / filters 16+16，集合完全一致，且每个列出的文件都存在；两份 XML 经解析器验证良构 |
| 2 | 文档只登记 1 份旧 v1 state，实际 3 份 | **本次漏项**：只 `ls` 了一层就下结论 | **已改**，见 §5 第 6 条的完整表格 |
| 3 | `generated/code/cpp/constants/globalvariable_table_id_constants.h` 陈旧 | **不是本次回归**：来自 2026-03-14 的提交，工作区未修改。它是旧生成器行为的遗留——当年会给没有 `constants_name` 的行按 id 兜底生成 `kGlobalVariable_2..16`，现在只生成具名的 `kGlobalVariable_Abnormal_logout`。两者符号不重叠，不是重定义冲突，纯粹是死文件 | **已删**（源树 + 部署树两份），并清掉工程引用。见下方 §6.2 的证明 |
| 4 | 本机缺 pytest，73 条导表器测试无法重跑 | 环境缺失，非代码问题 | **已解决**：建隔离 venv 装 `requirements-dev.txt`，**73 passed**。刻意不装进 `D:/luyuan/Pandora-Server/run/localinfra` 那套 3.14t —— 那是另一个项目的运行时 |

### 6.2 二次复核（本机自行执行，2026-09-03）

Codex 额度耗尽后由本机接手完成，工具链：隔离 venv（pytest 9.1.1 / openpyxl 3.1.5 /
jinja2 3.1.6 / protobuf 7.36.1）、go1.26.5。

**修掉的 4 项**

1. **`table.vcxproj.filters` 补齐 friend/guild/match 六项。** 三方清单对拍：
   `CMakeLists.txt` 16 / `table.vcxproj` 16 头 + 16 源 / `.filters` 16 头 + 16 源，
   集合完全一致，每个列出的文件都存在，两份 XML 经解析器验证良构。
2. **删除陈旧产物 `globalvariable_table_id_constants.h`**（源树与部署树各一份）。
   **证明**：单独运行 `generate_constants`（纯 Python，不需要 protoc）到临时目录，
   当前生成器对 C++ / Go **各产出 3 个文件**，均不含它；且两语言文件数从此一致
   —— 此前 C++ 4 个 / Go 3 个的不对称，差的正好就是这个孤儿。
3. **清掉 10 条悬空工程引用**（此前就存在，与 tip 无关）：
   `cpp_table_id_constants_name\`（该目录在部署树里根本不存在）4 条 +
   `cpp_table_id_bit_index\` 2 条，及其 filters 对应块。这些都是更早一代生成器
   留下的重复条目——正确的 `code\constants\` 与 `code\bit_index\` 条目一直都在。
   现在 `table.vcxproj` / `.filters` 里**所有 ClInclude/ClCompile 指向的文件均存在（悬空 0 条）**。
4. **修 `tests/conftest.py` 的 `make_config` 漏设 `schema_dir`。** 它直接构造
   `ExporterConfig` 绕过了 `load_config`，于是拿到 dataclass 默认值 `Path()` == `.`
   （= 跑 pytest 时的 CWD），而 `index_schema_protos` 对「目录存在但没有
   `cfg_options.proto`」是 fail-closed 的，导致两条编排门禁用例误报。
   按 `load_config` 的推导补成 `data_dir/schema`。**生产侧不受影响**
   （实测 `schema_dir` 解析到 `data/schema`，22 个 proto 齐全），
   那条 fail-closed 是要保留的：schema_dir 配错必须立刻炸。

**通过项**

- 导表器：`pytest tests/ -q` → **73 passed**（修 conftest 前是 71 passed / 2 failed）。
- Go：`shared` build + vet + `go test ./serverbase/...` 通过；
  `guild` / `friend` / `match` 各自 `go build ./...` 与 `./internal/constants/...` 测试全部通过。

**仍未覆盖（诚实列出）**

- **没跑全量导表**。仓库自带 `third_party/grpc/install_vs2026/bin/protoc.exe` 是 **31.1**，
  而本管线要求恰好 **35.1**（签入 gencode 为 7.35.1，跨大版本运行时拒绝加载）。
  用 31.1 跑会产生大量与本次无关的 diff，因此刻意不跑。
  Codex 已用 35.1 完成过一次全量导表 + 二次跑零差异，本轮的改动
  （filters/文档/删孤儿/conftest）不影响导表产物。
- **没跑 C++ / Java 构建**。本轮对 C++ 侧只动了工程文件的条目增删，未触碰任何 `.h/.cc`；
  已用 XML 解析 + 悬空引用归零替代编译验证。真正的 `msbuild` 由 Gemini 上一轮完成
  （0 warning / 0 error，表测试 24/24 与 37/37）。
- `no-raw-pointer-member` 仍 **SKIP**（缺 `no_raw_ptr_check.exe` / `clang-query`），与本次改动无关。

**顺带发现（非本次引入，未处理）**：`GlobalVariable.xlsx` 的 `to_uint32/to_int32/to_string/
to_float/to_double` 五列 owner 为空，导表器会警告「整列丢弃」；其中 `to_double`
**确实有 1 个数据单元格**，正在被静默丢掉。属策划表的数据问题，留给表的负责人。
〔2026-12-25 处理：没有代码读这张表，整张删除，见 `tools/scripts/config_audit_cleanup_xlsx_patch.py --drop-globalvariable`。〕

关于「工作区不干净（484 项）」：其中绝大多数是**并发编辑者**的改动（`go/proto/**` 等在本次工作开始前 14 小时就已存在）。
本次改造开工前逐目录确认过要动的路径是干净的。「新增产物与 workflow 未跟踪」是预期状态——
按仓库规则 `git add` / `git commit` 须由人明确发话。

### 6.3 故障分类收口（本机，2026-09-05）

工具链：隔离 venv（pytest / openpyxl / jinja2 / PyYAML / protobuf 7.36）、go1.26.5；**本机仍无 protoc 35.1**。

**通过项**

- 导表器：`pytest tests/ -q` → **129 passed**（含本轮新增的「红线 7：故障分类在表里」用例：表头按名定位、表头缺失中止、闭集取值、非法值点名单元格、组头/注释行标 fault 中止、墓碑不进表、fault 不进 state、空故障表仍是合法 Go、产物末尾有换行）。
- 四视角独立评审（导表器 / Go / CI 与文档 / 分类数据保真，每条发现 2 个反驳者复核，20 个 agent）：分类数据逐符号对照**无漏迁无误标**；确认 4 条 P2 全是文案与交接一致性（match 没挂拦截器却把 `MatchInternal` 写成「已收口」、`Options.TipClassifier` 注释仍邀请按服务微调、handoff 并发编辑者清单不全、handoff 仍写 73 passed），已全部修掉；驳回 4 条（非码行填 `0` 也中止是 fail-closed 而非缺陷；空故障表的 `[]Fault{\n}` 形状顺手改成 `[]Fault{}`；CI 对 `generated/code/go` 的 `git status` 因 `.gitignore` 永远安静、闸门是 `cmp`，已把死条目删掉并注明）。评审后把 `MatchInternal` 的标记撤回（一码两用）。
- 生成：用纯 Python 路径跑 `generate_tip_enums(load_config())`（不需要 protoc）：17 段、**34 个故障码**；`state` / 17 份 tip proto / `tip_text.json` / `segments.go` **零变化**；`faults.go` 生成后手动部署到 `go/shared/generated/tip/`，与 `generated/code/go/generated/tip/` 两份 `cmp` 一致；`gofmt -l` 干净（`faultSet` 改为从 `Faults` 派生，是因为 4 位码与 5 位码混排时 gofmt 会重排 map 字面量对齐；Jinja 吃掉的末尾换行由生成器补回）。
- Go：`go/shared` build + vet + `serverbase` 测试；`guild` build + constants + server（in-band 观测）测试；`friend` build + constants + server 测试；`match` build + constants 测试，全部通过（`-count=1` 复跑一次）。

**顺带修的既有红**：`go/match/internal/constants/errors_test.go` 的 `tipCodes` 清单缺 `ErrNotInScene`（`71edf77f7` 合并上游时 `errors.go` 加了码但清单没跟上），HEAD 上 `TestNoHandWrittenTipCodes` 就红。补了一行。

**仍未覆盖**

- 没跑全量导表（同 §6.2 的原因）。本改动对全量导表的影响只有 `_generate_tip_faults` 多写一个 Go 文件；`_deploy` 会把 `generated/code/go/generated` 整目录同步到 `go/shared/generated`，`faults.go` 会自然到位。
- 没跑 C++ / Java 构建：本改动没碰它们的任何输入（proto 产物零变化）。
