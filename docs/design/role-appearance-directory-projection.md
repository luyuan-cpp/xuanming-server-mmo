# 选角目录外观副本：投影一致性设计

> 日期：2026-12-04　来源：r2「数据问题 / 覆盖回档」审计第 5 轮，存盘链换视角查找（`fresh-eyes-save`）
> 状态：C++ / Go 代码与单测已改，**未编译、未跑测**（交 Gemini）；Java 版未做（见 §6.4）
> 2026-12-05 补：登录侧按「外观已下架」拒绝之前先向存档对账（§3.5），原来登记为残余的锁角色场景由此收掉
> 相关：玩法策划 [character-appearance-switch.md](../planning/character-appearance-switch.md)；存盘 [player-save-direct-commit.md](player-save-direct-commit.md)

## 1. 需求分析

角色的永久外观有两份：

| 哪一份 | 在哪 | 谁写 | 谁读 |
|---|---|---|---|
| 权威 | 存档库 `player_store` 资料行（kProfile）`profile_component.appearance_id` | scene 存盘（go/db 的 Save 事务） | scene 载入；data_service 读展示资料 |
| 副本 | 账号目录 `account_role.role_proto.appearance_id` | data_service `UpdateRoleAppearance` | go/login |

副本不是只用来展示。go/login 拿它做三件事：

- `buildRoleList`、`appendRoleList`：选角列表里展示外观；外观在已下架名单里的角色**不列出**。
- `EnterGame`：外观在已下架名单里的角色**不许进**（`removedCharacterAppearance`）。

所以要求是：

1. 副本最终等于权威里已提交的值，丢了一次同步要能自己改正。
2. 重发、迟到、乱序的同步请求不能把新外观盖回旧的。
3. 存盘链路不能因此多一个同步依赖：存盘不等目录，目录不通时玩家照常玩。
4. 把玩家挡在外面的决定（不列出、不许进）不能只凭副本下：被挡住的角色不会再载入，副本错了就没有机会靠载入改正。

## 2. 问题分析（改之前的事实）

改之前的链路：存盘提交 → `PlayerAppearanceSystem::OnSaveCommitted` 发现永久外观变了 → 在内存表 `tlsDirectorySyncs` 记一条 → 调 `DataService.UpdateRoleAppearance(player_id, appearance_id)` → data_service 把**请求带来的值**写进目录。失败由 1 秒节拍退避重试（2s、4s、8s、16s、30s 封顶）。

三处会让副本停在旧值上，而且此后没有任何路径再补：

**洞一：实体一销毁，待同步条目就删。** `OnPlayerDestroyed` 里有一句 `tlsDirectorySyncs.erase(playerId)`。

```
t0  玩家切换永久外观 A→B，存盘提交，OnSaveCommitted 记条目、发 RPC
t1  RPC 失败（data_service 没有就绪节点 / 超时 / 目录库抖动），条目进退避，2 秒后重试
t2  玩家下线（或跨节点换图、被排空改派）：实体销毁，条目被删
t3  之后再没有人发这次同步。目录副本 = A，存档 = B
t4  下次载入：OnPlayerLoaded 把「已提交外观」记成 B，之后只有外观再变才会发同步
```

最常见的一种：改完外观马上下线，退出存盘的提交回调里刚发出 RPC，实体随即销毁；RPC 只要失败一次就丢。

**洞二：进程退出，内存表整张没了。** 崩溃、被杀、停机时 data_service 不通，都一样。载入时不对账，所以同样永久不一致。

**洞三：写的是调用方带来的值，没有先后。** 节点甲的重试还在路上，玩家已经到了节点乙并又换了一次外观；甲的旧请求晚到，就把乙刚写的新值盖回去。洞一修成「销毁后继续重试」之后，这个洞会更容易撞上，所以必须一起修。

**后果。** 选角列表显示旧外观，直到玩家下一次改外观。若副本里停着的那个旧外观后来被下架，这个角色在选角列表里消失、也进不了游戏，而它存档里的外观其实是好的；玩家进不去，也就没有机会靠「再改一次外观」触发同步。存档本身没有错，不丢资产、不回档。

**级别。** 低。要先有一次同步失败再赶上下线或进程退出；锁角色还要再赶上一次下架。当前下架名单是上线前定死的四个，上线前数据会清空，现在撞不上锁角色那一支。

## 3. 设计分析

四处改动。前三处让副本自己收敛到权威值，第四处保证副本还没收敛时不会把人锁在外面。

### 3.1 data_service 只投影权威里的已提交值

`go/data_service/internal/store/account_role_appearance.go` 的 `UpdateRoleAppearance` 不再写请求带来的值。它自己强读存档库资料行，拿到已提交的外观，再锁目录里的角色行，不同就改写。请求里的 `appearance_id` 只剩两个用途：入参校验，以及和实际写入值不同时打一行 Info 日志。

这样一来同步请求变成了一个不带状态的触发：「这名角色的外观可能变了，请对一下」。重发、迟到、从上一个持有节点发来的旧请求、两个节点的请求乱序到达，结果都是把目录刷成处理那一刻的已提交值。调用方也没办法把一个没提交的值写进目录。协议不用改。

读权威和锁目录行不在一个事务里（两个库）。中间可能插进一次新的提交和它自己的投影，这时本次写就把目录写回了旧值。处理办法是**写了之后再读一次权威复核**，变了就再投一轮，最多三轮；三轮都撞上新提交就回「稍后重放」（`ErrRetryLater`，RPC 码 Aborted），scene 那边照常退避重试。没写（目录已是读到的值）不用复核：没写就没有盖掉任何东西，之后提交的外观有它自己的触发。

```
UpdateRoleAppearance(player, 触发值)
  └─ 循环（最多 3 轮）
       读权威 committed            ← 强读 player_store 资料行，不占目录事务
       committed 为空 或 等于本次已写的值 → 结束
       事务：锁 account_role 这一行；副本 ≠ committed 才改写
       没改写 → 结束
       记下「本次已写 = committed」，回到循环头复核
```

### 3.2 scene 的待同步条目不随实体销毁而删

`PlayerAppearanceSystem::OnPlayerDestroyed` 不再清 `tlsDirectorySyncs`。条目只带玩家 id 和目标值，发送和重试都不碰实体，所以玩家下线、换节点之后，原节点照样退避重试到 data_service 确认为止。

这一条依赖 §3.1：原节点的重试可能比玩家在新节点上的新外观晚到，只有 data_service 不认请求带来的值，这样的重试才无害。

### 3.3 scene 每次载入对一次账

`PlayerAppearanceSystem::OnPlayerLoaded` 拿刚读出的已提交外观，请 data_service 对一次。目录已是这个值时 data_service 什么都不写。这一次**只发一次、不重试**：发不出去或调用失败就结清条目，等下次载入再对。它补的是洞二，也顺带改正别的原因造成的不一致（人工改库、今后新增的写目录路径出错）。

条目上用 `retryUntilAcked` 区分两种来源：外观变更的提交为真，载入对账为假；一旦为真就保持到条目结清。区分的原因是量：载入对账每名玩家每次载入都有，若也重试到确认，data_service 不通时所有在线玩家都会挂一条重试；而变更提交的条目只有「改过外观且没确认」的玩家才有。

### 3.4 改完之后的完整流程

```
玩家切换永久外观
  └─ scene 改内存、请求存盘
       └─ go/db Save 提交
            └─ OnSaveCommitted：记条目（重试到确认）→ 发 UpdateRoleAppearance
                 ├─ 成功 → 删条目
                 └─ 失败 → 退避重试；实体销毁也不删，重试到成功
玩家每次载入（登录、跨节点换图、改派）
  └─ OnPlayerLoaded：发一次 UpdateRoleAppearance（只发一次）
login 要按「外观已下架」隐藏角色或拒绝进游戏（§3.5）
  └─ 先发一次 UpdateRoleAppearance，再重读目录，按重读到的值判断
data_service 收到任何一次触发
  └─ 读存档里的已提交外观 → 与目录副本不同才写 → 写了就复核
```

### 3.5 login 按「外观已下架」拒绝之前先向存档对账

前三处保证副本**最终**等于权威值，但「最终」之前有窗口，而且有一种情况窗口永远关不上：scene 进程死在存盘提交与 data_service 确认之间，待同步条目没了；玩家下次登录前，副本里停着的那个旧外观被下架。这时 login 按副本把角色从选角列表里拿掉、拒绝它进游戏，角色进不去就不会载入，§3.3 的载入对账跑不到，没有任何东西会再碰这份副本。

所以 login 的两个「挡在外面」的决定改成先对账再下：

| 位置 | 改之前 | 改之后 |
|---|---|---|
| Login 的角色列表（`roleListWithCurrentHomeZone`） | 副本在下架名单里就不列出 | 有这样的角色时，逐个请 data_service 按存档投影；只要有一个副本被改写就重读一次目录，再过滤 |
| `EnterGame` | 副本在下架名单里就回 `kLoginEnterGameGuid` | 先投影，再强读一次归属；后面的检查（账号、注销、下架、交易冻结）都落在重读到的那一份上 |

要点：

- **只走冷路径。** 只有副本落在下架名单里才对账，正常登录、正常进游戏一次调用都不多。
- **触发复用 `UpdateRoleAppearance`，协议不改。** data_service 的这个 RPC 原来只认 scene 的调用证明，现在也认 login 的（用 login 自己那把账号目录密钥验，两种调用方各验各的）。放开调用方不等于放开写权限：写进目录的值取自存档，谁来调都只能把副本刷成已提交的那个外观。这是 §3.1 带来的好处 —— 触发既然不带状态，就可以交给任何需要它的内部调用方。
- **失败怎么回。** `EnterGame` 对不上账（投影或重读失败）按目录故障拒绝这一次（`kLoginDataSerializeFailed`），玩家重试即可：确认不了就不放行（副本可能是对的），也不把「没对上账」说成「没有这名角色」。角色列表是展示路径，对账失败不拦登录：那名角色这一次照旧不列出，下次登录再对；预算 1 秒（`removedAppearanceRecheckBudget`），超时不留后患，已经发出去的投影会在 data_service 做完。
- **`EnterGame` 投影成功后一定重读**，不看 RPC 回的「是否改写」：同账号另一条连接的 Login 可能刚好抢先把副本改正了，那时这一次回「没改写」，而手里的归属还是旧的。
- **别人账号的角色不替它对账。** `EnterGame` 先看归属账号，对不上直接拒绝。
- **建角应答里的角色列表不对账**（`appendRoleList`）：建角之前同一条连接刚走过 Login，那一次已经对过；它只影响这一份应答，挡不住人。

存档里的外观本身就在下架名单里的角色（副本是对的），每次登录多一次没有写入的投影调用。现在的下架名单是上线前定死的四个，上线前清档，这样的角色不存在。以后要下架一个有人在用的外观，这些角色会全部被挡在外面，按理得先给它们换外观；若哪次不换就下架，这一批角色每次登录的这一次调用就是要算进去的成本。

## 4. 思想分析

- **触发不带状态，投影方自己读权威。** 派生副本最怕的是「写的人各说各的、到达顺序说了算」。让唯一的写入方每次都去读权威，写入就变成幂等的、与顺序无关的；重试、对账、多节点同时触发都不用再各自证明安全。这条是另外两处改动能成立的前提。
- **尽力而为的触发，加一道对账兜底。** 提交后的触发保证平时秒级生效；载入对账保证触发丢了也会在下一次载入时改正。两道都不在存盘的关键路径上。
- **把人挡在外面的决定不凭副本下。** 副本用来展示可以容忍一时陈旧，用来拒绝就不行：拒绝会切断「载入时对账」这条自愈的路，错了就一直错。做法是在拒绝的那一刻向权威确认一次（读修复只挂在拒绝路径上），放行的路径照旧只读副本，所以正常流量零开销。反过来「副本说没下架、存档其实已下架」不处理：那一次放行之后角色照常载入，载入对账把副本改正，下次登录起就被挡住，不会一直错下去。
- **放开调用方不等于放开写权限。** 触发不带状态之后，「谁可以触发」和「能写进什么」就分开了：login 获准触发投影，但它和 scene 一样写不进任何自己说的值。这让读修复不需要新协议、新权限模型。
- **不同时占两样资源。** 读权威占存档库的读名额，锁目录行占目录库的事务连接。先读、再开事务、写后再读，任何时刻只占一样；代价是多一次复核读，换来的是连接池不会因为相互等待而卡死。
- **水平扩展。** data_service 的投影每次自洽，不依赖副本自己的内存，随便加副本。scene 的待同步表是每个节点自己的，条目数上限是「在本节点改过永久外观而还没被确认」的玩家数。
- **与仓库里已有的做法一致。** 挂机月卡投影也是「只写已提交的值、载入时按库里的值重建」（[afk-monthly-card.md](afk-monthly-card.md) §5.2）。

## 5. 漏洞分析

| 场景 | 结果 |
|---|---|
| 同步失败后玩家下线 / 换节点 / 被排空 | 原节点继续重试到确认（§3.2） |
| 进程在提交与确认之间退出 | 下次载入对账改正（§3.3） |
| 旧节点的重试晚于新节点的新外观到达 | 写入的是当时的已提交值，不会盖回（§3.1） |
| 同一请求被重发多次 | 第二次起目录已是该值，不写 |
| 读权威与锁目录行之间插进一次新提交 | 写后复核发现不同，再投一轮（§3.1） |
| 角色已删除、没建完、存档里没有外观 | 不写，回成功，不让重试空转 |
| 存档库或目录库读写失败 | 回错误，scene 退避重试（载入对账那一次不重试） |
| 调用方带一个没提交的外观 | 不会被写进目录 |
| 载入对账还在途时提交了新外观 | 同一条目升级为重试到确认，对账那一次回来后补发新目标 |
| 进程死在提交与确认之间，副本里的旧外观随后被下架 | login 隐藏或拒绝之前先对账，副本被改正，角色照常列出、照常进（§3.5） |
| 上一条里 data_service 暂时不通 | 角色这一次不列出 / 这一次进游戏回目录故障；恢复后下一次登录对上 |
| 存档里的外观确实已下架 | 对账不改写，照旧不列出、不许进 |
| login 带着别人账号的角色 id 来进游戏 | 归属检查先拒绝，不触发投影 |
| login 的密钥泄露或 login 被攻破后乱发触发 | 只能让副本等于存档里的值，写不进别的 |

**残余（已知、接受）：**

1. ~~进程死在提交与确认之间，并且玩家下次登录前副本里的旧外观被下架：角色进不去，载入对账也跑不到。~~ 2026-12-05 由 §3.5 收掉。
2. data_service 进程死在「写回旧值」与复核之间：副本停在旧值，下一次触发改正（下次载入的对账、下一次改外观；旧值恰好被下架时是 login 的对账）。要先撞上 §3.1 说的那个毫秒级交叠，再在那一刻死掉。
3. 载入对账给每次载入加了一次 data_service 调用（一次存档库强读、一次目录行加锁读，通常不写）。
4. 触发丢了之后、下一次载入之前，选角界面显示的是旧外观（两个外观都没下架时不对账）。玩家进一次游戏就改正，下次回到选角界面看到的是新的。
5. 副本说没下架、存档里其实是已下架的外观：这一次放行。角色载入之后副本被改正，下次登录起被挡住。scene 载入一个已下架外观的角色会怎样不在这份设计里（现在的四个下架外观上线前清档，不存在这样的存档）。

**考虑过、没采用的做法：**

| 做法 | 没采用的原因 |
|---|---|
| 在存档里记一个「已同步到目录的外观」水位，载入时两者不同才发 | 稳态零开销，是载入对账量上来之后的优化方向。现在不做：要加持久字段和协议生成，每次改外观多一次存盘 |
| 选角列表和进游戏直接读存档里的外观，不要副本 | 一致性最强，但登录关键路径多一次存档库读，存档库不可用时登录跟着受影响；改动落在登录主路径上 |
| 请求带 `(owner_epoch, save_seq)`，目录只接受更大的版本 | 要改协议，目录要多存一个版本；而投影方读权威已经解决了先后问题 |
| 在 go/db 的 Save 事务里写一张发件箱 | 存盘层不该认识外观；为一个展示字段加一条可靠投递链路过重 |
| 锁着目录行去读权威，省掉复核 | 持着目录事务等存档库的读名额，两种资源的占用顺序与别的路径相反，压力下会相互等待 |
| 发版下架外观之前全量对一遍目录与存档 | 12-04 曾作为残余 1 的处置登记过。它靠发版流程记得去做，漏一次就有角色被锁在外面；§3.5 的读修复不靠人，所以改用后者，这一条不再需要 |
| login 每次进游戏都读存档里的外观来判下架（不止在副本说已下架时） | 能连残余 5 一起消掉，但进游戏主路径每次多一次存档库读，存档库抖动时进游戏跟着受影响；残余 5 自己会改正，不值这个代价 |
| 给 login 的对账单开一个新 RPC | 要改协议、生成、加一套鉴权；而现有 RPC 的语义（按存档投影）正好就是需要的动作 |

## 6. 步骤分析与执行步骤

### 6.1 已改的文件

| 文件 | 改了什么 |
|---|---|
| `cpp/libs/services/scene/player/system/player_appearance.cpp` | `DirectorySyncState` 加 `retryUntilAcked`；抽出 `RequestDirectorySync`、`OnDirectorySyncAttemptFailed`；`OnPlayerLoaded` 发载入对账；`OnPlayerDestroyed` 不再清同步表 |
| `cpp/libs/services/scene/player/system/player_appearance.h` | 文件头说明 |
| `go/data_service/internal/store/account_role_appearance.go` | 投影权威已提交值、写后复核；拆出 `committedRoleAppearance`、`writeRoleAppearance` |
| `go/data_service/internal/svc/role_fence.go`、`go/data_service/internal/server/account_role_appearance.go` | 接口参数名与注释 |
| `cpp/tests/bag_test/player_appearance_test.cpp` | 夹具确认掉载入对账；新增三个用例 |
| `go/data_service/internal/store/account_role_appearance_tidb_test.go` | 新增真库用例 |

§3.5（2026-12-05）：

| 文件 | 改了什么 |
|---|---|
| `go/shared/accountdirectory/role_appearance.go`（新增） | `RoleAppearanceProjector` 接口与 `Client.ProjectRoleAppearance`：以 login 的调用证明调 `UpdateRoleAppearance` |
| `go/data_service/internal/server/account_role_appearance.go` | `roleAppearanceCallerAdmitted`：认 scene（`RoleAdmissionAuth`）与 login（`AccountDirectoryAuth`）两种调用证明，各验各的密钥 |
| `go/data_service/internal/svc/servicecontext.go` | `RoleAppearances` 字段注释 |
| `go/data_service/internal/store/account_role_appearance.go` | 入参非法回 `ErrInvalid`（原来是无类别的错误，映射成 Unavailable） |
| `go/login/internal/svc/servicecontext.go` | `RoleAppearances` 字段，装配成目录客户端 |
| `go/login/internal/logic/clientplayerlogin/removed_appearance_recheck.go`（新增） | `rolesAfterRemovedAppearanceRecheck`（角色列表）、`recheckRemovedAppearance`（进游戏） |
| `go/login/internal/logic/clientplayerlogin/loginlogic.go`、`entergamelogic.go` | 接上两处对账 |
| `go/login/internal/logic/clientplayerlogin/createplayerlogic.go` | `appendRoleList` 注释（说明为什么这里不对账） |
| `go/shared/accountdirectory/role_appearance_test.go`（新增） | 调用证明、截止时间、各种失败都回错误 |
| `go/data_service/internal/server/account_role_appearance_test.go` | login 的调用证明获准；两把密钥互签不认；只配了一把时的行为 |
| `go/login/internal/logic/clientplayerlogin/removed_appearance_test.go` | 进游戏四种情形、角色列表六种情形 |

协议、配表、生成物都没有动。login 用的还是它已有的那把账号目录密钥（`MMORPG_ACCOUNT_DIRECTORY_SECRET_LOGIN`），部署上不多配东西。

### 6.2 已做的检查

只读预检两项通过：`tools/scripts/tests/test_cpp_no_raw_pointer_member.py`、`tools/scripts/tests/test_cpp_async_callback_capture.py`（各 13 项）。Go 文件 `gofmt -l` 无输出，`git diff --check` 无输出。

自查过的两点（12-05）：
- 不随实体销毁而删的条目会不会永久卡在「在途」：不会。生成的 gRPC 客户端每次调用都带截止时间（没指定就用默认值），本地失败（序列化失败、通道不在）也会排队回调，回调一定会来。
- 退出存盘提交时条目建不建得出来：建得出来。`OnPlayerStoreSaveDone` 里三个提交钩子排在可能销毁实体的退出收尾之前。回执到达时实体已经不在的情形（没有实体就不知道上一次已提交的外观，钩子直接返回）由下次载入的对账补。

### 6.3 交给 Gemini

1. 编译 scene 与 `bag_test`，跑 `PlayerAppearanceSystemTest.*`。新增用例：`LoadReconcilesDirectoryOnceWithoutRetry`、`CommittedSwitchKeepsSyncingDirectoryAfterPlayerDestroyed`、`SwitchCommittedDuringLoadReconcileIsRetriedUntilAcked`。
2. `go build ./...` 与 `go test ./internal/store/ -run TestTiDBUpdateRoleAppearance`、`go test ./internal/server/ -run TestUpdateRoleAppearance`（在 `go/data_service` 下；真库用例要 TiDB）。
   §3.5 另加：`go/shared` 下 `go test ./accountdirectory/ -run TestProjectRoleAppearance`；`go/login` 下 `go build ./...` 与 `go test ./internal/logic/clientplayerlogin/ -run "RemovedAppearance|RoleListRechecks"`，再把这个包的全部用例跑一遍（`roleListWithCurrentHomeZone` 与 `EnterGame` 都动了）。
3. 别的测试二进制凡是走完整载入的，现在每次载入会多一行 `failed to sign UpdateRoleAppearance` 或 `no ready data_service node` 日志（没配密钥、没有 data_service 节点时），不影响结果；若有用例断言日志为空要放开这一行。
4. 冒烟：改外观后立刻下线，停掉 data_service 再拉起，确认目录副本最终变成新外观；改外观后杀掉 scene，重登，确认载入后副本被改正。
   §3.5 的冒烟要造一个「副本落在下架名单里、存档是现役外观」的角色：直接把某个角色 `account_role.role_proto` 里的 `appearance_id` 改成 `04_mountain_guardian_boy`，登录确认选角列表里仍有这名角色、能进游戏，且目录里的值被改回存档里的外观。
5. 跑 `python tools/scripts/gen_docs_index.py` 更新文档索引。

### 6.4 待办

- **Java 版**：`AppearanceService` 的目录同步若是同样的「提交后带值写、内存重试」结构，要按 §3 对齐（含 §3.5 登录侧的对账），并在 Java 仓 `PARITY.md` 登记。本次没有看 Java 仓。
- ~~发版下架形象之前，全量对一遍目录副本与存档。~~ 2026-12-05 改由 §3.5 的读修复承担，不再需要。
