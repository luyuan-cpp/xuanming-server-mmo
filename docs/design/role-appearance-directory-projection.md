# 选角目录外观副本：投影一致性设计

> 日期：2026-12-04　来源：r2「数据问题 / 覆盖回档」审计第 5 轮，存盘链换视角查找（`fresh-eyes-save`）
> 状态：C++ / Go 代码与单测已改，**未编译、未跑测**（交 Gemini）；Java 版未做（见 §6.4）
> 2026-12-05 补：登录侧按删除名单拒绝之前先向存档对账（§3.5），原来登记为残余的锁角色场景由此收掉
> 2026-12-07 补（按复核 `review-appearance.json` 改）：data_service 开写事务之前先不加锁比一次，副本已等于存档就不开写事务；最后一次写完也复核；写过之后才失败回 Aborted，scene 收到 Aborted 把载入对账也升级为重试到确认（§3.1、§3.3）。scene 遇到确定性失败不再无限重试（§3.2）。残余 2 收窄并写明收不全的原因（§5）
> 2026-12-07 再补：用词改准。本文与相关注释原来把 login 的删除名单叫「下架名单」，和配表里的「下架」（`enabled` 置 0，已持有的照常展示）撞名，统一改成「删除名单」（定义见 §1）。残余 5 改写成上线清档之后为什么走不到，并加一条单测守住这个前提（§5）
> 相关：玩法策划 [character-appearance-switch.md](../planning/character-appearance-switch.md)；存盘 [player-save-direct-commit.md](player-save-direct-commit.md)

## 1. 需求分析

角色的永久外观有两份：

| 哪一份 | 在哪 | 谁写 | 谁读 |
|---|---|---|---|
| 权威 | 存档库 `player_store` 资料行（kProfile）`profile_component.appearance_id` | scene 存盘（go/db 的 Save 事务） | scene 载入；data_service 读展示资料 |
| 副本 | 账号目录 `account_role.role_proto.appearance_id` | data_service `UpdateRoleAppearance` | go/login |

副本不是只用来展示。go/login 拿它做三件事：

- `buildRoleList`、`appendRoleList`：选角列表里展示外观；外观在删除名单里的角色**不列出**。
- `EnterGame`：外观在删除名单里的角色**不许进**（`removedCharacterAppearance`）。

「删除名单」指 go/login `removedCharacterAppearance` 里的四个外观：`04_mountain_guardian_boy`、`06_thunder_caster_boy`、`08_alchemy_prodigy_boy`、`17_ghost_script_calligrapher_boy`。策划文档 [character-appearance-switch.md](../planning/character-appearance-switch.md) §2.4 称它们「彻底删除」，表行上线前就从 CharacterAppearance 表里删掉了。配表里的「下架」是另一回事：表行还在，`enabled` 置 0，不再开放切换与试用，已经持有的玩家照常展示，不进删除名单。导表器的永久 ID 台账（`tools/data_table_exporter/core/permanent_ids.py`）不许删已发布的表行；login 的单测 `TestDeletedCharacterAppearancesHaveNoTableRow` 断言删除名单里没有表里还在的外观。所以上线之后，要停用一个现役外观只能下架，删除名单不会再加进有人持有的外观。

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

**后果。** 选角列表显示旧外观，直到玩家下一次改外观。若副本里停着的那个旧外观后来被加进删除名单，这个角色在选角列表里消失、也进不了游戏，而它存档里的外观其实是好的；玩家进不去，也就没有机会靠「再改一次外观」触发同步。存档本身没有错，不丢资产、不回档。

**级别。** 低。要先有一次同步失败再赶上下线或进程退出；锁角色还要再赶上那个旧外观被加进删除名单。删除名单是上线前定死的四个，上线前数据会清空，上线后也加不进有人持有的外观（§1），所以撞不上锁角色那一支。§3.5 照样做：这个结论靠的是清档与配表规则，「把人挡在外面」的正确性不该押在它们上面，而 §3.5 平时一次调用都不多。

## 3. 设计分析

四处改动。前三处让副本自己收敛到权威值，第四处保证副本还没收敛时不会把人锁在外面。

### 3.1 data_service 只投影权威里的已提交值

`go/data_service/internal/store/account_role_appearance.go` 的 `UpdateRoleAppearance` 不再写请求带来的值。它自己强读存档库资料行，拿到已提交的外观，再和目录里的副本比，不同才锁住角色行改写。请求里的 `appearance_id` 只剩两个用途：入参校验，以及和实际写入值不同时打一行 Info 日志。

这样一来同步请求变成了一个不带状态的触发：「这名角色的外观可能变了，请对一下」。重发、迟到、从上一个持有节点发来的旧请求、两个节点的请求乱序到达，结果都是把目录刷成处理那一刻的已提交值。调用方也没办法把一个没提交的值写进目录。协议不用改。

读权威和锁目录行不在一个事务里（两个库）。中间可能插进一次新的提交和它自己的投影，这时本次写就把目录写回了旧值。处理办法是**写了之后再读一次权威复核**，变了就按新值再投一轮，最多写三次；第三次写完同样复核，对上就算成。三次写完存档还在变，回「稍后重放」（`ErrRetryLater`，RPC 码 Aborted）。没写（目录已是读到的值）不用复核：没写就没有盖掉任何东西，之后提交的外观有它自己的触发。

**先不加锁比一次（2026-12-07）。** 每次载入都有一次对账（§3.3），绝大多数时候副本已经等于存档。以前每一轮都直接开写事务 `SELECT … FOR UPDATE`，等于每次载入都在目录分片上跑一笔悲观事务；载入洪峰时它和登录、进游戏、入场登记的事务抢目录分片的连接（K8s 档每片每实例约 2 条）。现在开写事务之前，先占目录分片的一个读名额做一次不加锁的强读，副本已等于存档就结束，不开写事务。读完就还名额，不带着它去开写事务。不加锁读之后、锁行之前，副本可能被别的投影改过，所以锁住行之后照旧再比一次，不同才写。

**写过之后才失败，回 Aborted 要求重放（2026-12-07）。** 一旦开过写事务，后面任何一步失败，目录里都可能停着一个没复核上的值。这些失败包括：写本身失败（提交结局未知）、复核读存档失败、下一轮不加锁读目录失败、三次写完存档还在变。这时统一回 `ErrRetryLater`（Aborted），原因留在错误链里；scene 收到 Aborted 就把这个条目升级为重试到确认，载入对账的条目也一样（§3.3）。开写事务之前的失败原样回，scene 按瞬时失败处理：那时本次还没写过，目录里不会有本次留下的旧值。

为什么开过写事务就要重放：目录库有压力时「写成旧值」和「复核读失败」容易一起发生，而存档新值那次提交的触发可能早已被确认，之后没人会再来改。Aborted 只在 data_service 真的处理过请求时才回，data_service 不通时 scene 收到的是别的码，所以不会引起重试风暴。gRPC 对 Aborted 的定义本来就是「整段读-改-写从头再来」。这一招收不全，剩下的边界见 §5 残余 2。

角色已删除（account 为空）、角色行不在（包括不加锁读之后、锁行之前被清掉）、没有存档、存档里没有外观：都不写，回成功。没有角色就没有副本要对，报错只会让调用方重放空转。所以这个 RPC 不回 NotFound。

```
UpdateRoleAppearance(player, 触发值)
  读权威 committed                         ← 一次路由读（目录分片读名额）+ 一次存档库读（存档库读名额）
  循环（最多写 3 次）
       committed 为空 → 结束
       不加锁读目录副本                      ← 目录分片读名额，读完就还
       副本 = committed，或角色行不在 / 已删除 → 结束（不开写事务）
       事务：锁 account_role 这一行；锁内再比，副本 ≠ committed 才改写   ← 从这里起，之后的失败都回 Aborted
       没改写 → 结束
       复核：再读权威 recheck
       recheck = 本次已写的值 → 结束
       committed = recheck，回到循环头
  写满 3 次存档还在变 → Aborted
```

### 3.2 scene 的待同步条目不随实体销毁而删

`PlayerAppearanceSystem::OnPlayerDestroyed` 不再清 `tlsDirectorySyncs`。条目只带玩家 id 和目标值，发送和重试都不碰实体，所以玩家下线、换节点之后，原节点照样退避重试到 data_service 确认为止。

这一条依赖 §3.1：原节点的重试可能比玩家在新节点上的新外观晚到，只有 data_service 不认请求带来的值，这样的重试才无害。

**确定性失败不重试（2026-12-07）。** 以前对任何失败都退避重试。data_service 确定性地拒绝时，条目到进程重启都不结清，每条每 30 秒一次 RPC 加一行日志。确定性拒绝指请求不合法，或调用证明不符（scene 与 data_service 的 `MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE` 不一致）。现在按 gRPC 状态码分两类：

| 类别 | 哪些 | 怎么处理 |
|---|---|---|
| 确定性失败 | InvalidArgument、PermissionDenied；scene 自己签不了名（没配或配错密钥） | 打 ERROR（`metric=directory_appearance_sync_abandoned`），结清条目。在途期间目标换了（又提交了一次永久外观）就改发新目标 |
| 瞬时失败 | 不可达、超时、Unavailable、Aborted、Unimplemented（滚动升级时对端还是旧版）等其余一切 | 变更提交的条目退避重试到确认；载入对账的条目只发这一次，回 Aborted 才升级为重试到确认（§3.3） |

条目被结清之后，这名玩家的目录副本由下一次载入的对账、login 的对账改正；密钥不一致要人处理，ERROR 日志就是告警来源。角色不在目录里时 data_service 回成功，不是失败（§3.1）。

**条目上界与 data_service 长时间不通。** 条目按玩家去重，上界是进程生命周期内「在本节点改过永久外观、而 data_service 还没确认」的不同玩家数，平时接近 0。data_service 长时间不通时，条目数随这段时间里改过外观的人数线性上涨，每条每 30 秒（退避封顶）一次 RPC。重试日志按条目节流（`metric=directory_appearance_sync_retry`，第 1 次和此后每 20 次打一行，约 10 分钟一行），不随人数刷屏。进程退出时条目丢失，由下次载入的对账补（§3.3）。

### 3.3 scene 每次载入对一次账

`PlayerAppearanceSystem::OnPlayerLoaded` 拿刚读出的已提交外观，请 data_service 对一次。目录已是这个值时 data_service 什么都不写。这一次**只发一次、不重试**：发不出去或调用失败就结清条目，等下次载入再对。例外是 data_service 回 Aborted（§3.1：写过，但没复核上），这时条目升级为重试到确认。它补的是洞二，也顺带改正别的原因造成的不一致（人工改库、今后新增的写目录路径出错）。

条目上用 `retryUntilAcked` 区分两种来源：外观变更的提交为真，载入对账为假，data_service 回 Aborted 时也置为真；一旦为真就保持到条目结清。区分的原因是量：载入对账每名玩家每次载入都有，若也重试到确认，data_service 不通时所有在线玩家都会挂一条重试；而变更提交的条目只有「改过外观且没确认」的玩家才有。Aborted 的升级不改变这个量：它只在 data_service 真的处理过请求、又在写过之后失败时才回，data_service 不通时不会出现。

**每次载入的成本（2026-12-07）。** 一次 `UpdateRoleAppearance`。data_service 那边是一次路由读、一次存档库读（写权行与资料行同一条语句）、一次不加锁的目录行读。三次读都在各自连接池的读名额之内：每个池最多一半连接给读，名额只在读的那一刻占着，任何时刻只占一样。副本与存档不同才开写事务。2026-12-07 之前每次都开一笔 `SELECT … FOR UPDATE` 的悲观事务。

**读名额被占满时。** 投影等名额，等到调用方的截止时间就回失败，scene 多半先看到 DeadlineExceeded。载入对账不重试，这次的展示副本照旧，下次载入再对（§5 残余 4）。排队的投影不会反过来挤占登录、进游戏、入场登记要用的连接：读名额就是为此设的。

### 3.4 改完之后的完整流程

```
玩家切换永久外观
  └─ scene 改内存、请求存盘
       └─ go/db Save 提交
            └─ OnSaveCommitted：记条目（重试到确认）→ 发 UpdateRoleAppearance
                 ├─ 成功 → 删条目
                 ├─ 瞬时失败 → 退避重试；实体销毁也不删，重试到成功
                 └─ 确定性失败（参数非法、调用证明不符、签不了名）→ 打 ERROR，删条目（在途期间目标换了就改发新目标）
玩家每次载入（登录、跨节点换图、改派）
  └─ OnPlayerLoaded：发一次 UpdateRoleAppearance（只发一次；回 Aborted 才升级为重试到确认）
login 要按删除名单隐藏角色或拒绝进游戏（§3.5）
  └─ 先发一次 UpdateRoleAppearance，再重读目录，按重读到的值判断
data_service 收到任何一次触发
  └─ 读存档里的已提交外观 → 不加锁比目录副本 → 不同才锁行、锁内再比、写 → 写了就复核；写过之后失败回 Aborted
```

### 3.5 login 按删除名单拒绝之前先向存档对账

前三处保证副本**最终**等于权威值，但「最终」之前有窗口，而且有一种情况窗口永远关不上：scene 进程死在存盘提交与 data_service 确认之间，待同步条目没了；玩家下次登录前，副本里停着的那个旧外观被加进删除名单。这时 login 按副本把角色从选角列表里拿掉、拒绝它进游戏，角色进不去就不会载入，§3.3 的载入对账跑不到，没有任何东西会再碰这份副本。

所以 login 的两个「挡在外面」的决定改成先对账再下：

| 位置 | 改之前 | 改之后 |
|---|---|---|
| Login 的角色列表（`roleListWithCurrentHomeZone`） | 副本在删除名单里就不列出 | 有这样的角色时，逐个请 data_service 按存档投影；只要有一个副本被改写就重读一次目录，再过滤 |
| `EnterGame` | 副本在删除名单里就回 `kLoginEnterGameGuid` | 先投影，再强读一次归属；后面的检查（账号、注销、删除名单、交易冻结）都落在重读到的那一份上 |

要点：

- **只走冷路径。** 只有副本落在删除名单里才对账，正常登录、正常进游戏一次调用都不多。
- **触发复用 `UpdateRoleAppearance`，协议不改。** data_service 的这个 RPC 原来只认 scene 的调用证明，现在也认 login 的（用 login 自己那把账号目录密钥验，两种调用方各验各的）。放开调用方不等于放开写权限：写进目录的值取自存档，谁来调都只能把副本刷成已提交的那个外观。这是 §3.1 带来的好处 —— 触发既然不带状态，就可以交给任何需要它的内部调用方。
- **失败怎么回。** `EnterGame` 对不上账（投影或重读失败）按目录故障拒绝这一次（`kLoginAccountDataLoadFailed`。2026-12-18 修订：原文写的是当时的 `kLoginDataSerializeFailed`；12-12 的 `3ede93711` 把 login 读账号目录的故障码换成了 `kLoginAccountDataLoadFailed`，登录、建角、进游戏共用，本节的单测跟着改了），玩家重试即可：确认不了就不放行（副本可能是对的），也不把「没对上账」说成「没有这名角色」。角色列表是展示路径，对账失败不拦登录：那名角色这一次照旧不列出，下次登录再对；预算 1 秒（`removedAppearanceRecheckBudget`）。超时不留后患：投影的截止时间跟着这份预算走，到点 data_service 那边也停手（2026-12-07 订正：原来写的「已经发出去的投影会在 data_service 做完」不对，gRPC 会把调用方的截止时间带到服务端）；投影幂等，没做完的那一次不用收拾，副本还落在删除名单里的话下次登录再对一次。
- **进游戏这一次的预算（2026-12-07）。** 不单设：一次投影（目录客户端每次调用封顶 2.5 秒）加一次归属强读，都在这次请求的 ctx 之内（受服务端请求超时约束），与前面的防沉迷账本读、归属读共用。只在副本落在删除名单里才走；调小请求超时，或在它之前再加步骤时，要把这两次调用算进总和（`entergamelogic.go` 调用处有同样的注释，与 `loginlogic.go` 对角色列表那一步的说明对应）。
- **前提：data_service 读得到这名角色的存档库（2026-12-07）。** 投影只读存档库白名单里的库：`AccountDirectory.RoleTradeSQLProof.AllowedStorageIDs`，与 go/db 的 `DB_ALLOWED_DATABASES` 同源。落点不在白名单里就回 Unavailable，这时 login 的对账每次都失败，这名角色一直不列出、进不去，scene 的变更提交条目也一直退避重试。所以白名单要覆盖本地域全部存档库。它与 go/db 同源，部署一致时自然成立；不一致是部署错误，data_service 每次都会打 ERROR（`SQL dependency failed`），这条链路自己修不了。
- **`EnterGame` 投影成功后一定重读**，不看 RPC 回的「是否改写」：同账号另一条连接的 Login 可能刚好抢先把副本改正了，那时这一次回「没改写」，而手里的归属还是旧的。
- **别人账号的角色不替它对账。** `EnterGame` 先看归属账号，对不上直接拒绝。
- **建角应答里的角色列表不对账**（`appendRoleList`）：建角之前同一条连接刚走过 Login，那一次已经对过；它只影响这一份应答，挡不住人。

存档里的外观本身就在删除名单里的角色（副本是对的），每次登录会多一次没有写入的投影调用。上线清档之后这样的角色不存在（三道规则见 §5 残余 5）。2026-12-07 订正：这里原来写「以后要下架一个有人在用的外观，这些角色会全部被挡在外面，按理得先给它们换外观」，把配表的下架和删除名单混成了一件事。下架（`enabled` 置 0）不挡任何人；会把持有者挡在外面的只有删除名单，而上线后它加不进有人持有的外观（§1）。

## 4. 思想分析

- **触发不带状态，投影方自己读权威。** 派生副本最怕的是「写的人各说各的、到达顺序说了算」。让唯一的写入方每次都去读权威，写入就变成幂等的、与顺序无关的；重试、对账、多节点同时触发都不用再各自证明安全。这条是另外两处改动能成立的前提。
- **尽力而为的触发，加一道对账兜底。** 提交后的触发保证平时秒级生效；载入对账保证触发丢了也会在下一次载入时改正。两道都不在存盘的关键路径上。
- **把人挡在外面的决定不凭副本下。** 副本用来展示可以容忍一时陈旧，用来拒绝就不行：拒绝会切断「载入时对账」这条自愈的路，错了就一直错。做法是在拒绝的那一刻向权威确认一次（读修复只挂在拒绝路径上），放行的路径照旧只读副本，所以正常流量零开销。反过来「副本说不在删除名单里、存档其实在」不处理：上线清档之后存档不会落在删除名单里（§5 残余 5）；就算落在，那一次放行之后角色照常载入，载入对账把副本改正，下次登录起就被挡住，不会一直错下去。
- **放开调用方不等于放开写权限。** 触发不带状态之后，「谁可以触发」和「能写进什么」就分开了：login 获准触发投影，但它和 scene 一样写不进任何自己说的值。这让读修复不需要新协议、新权限模型。
- **不同时占两样资源。** 读权威占存档库的读名额，比副本占目录分片的读名额，锁目录行占目录库的事务连接。先读、再比、再开事务、写后再读，任何时刻只占一样；代价是多一次复核读，换来的是连接池不会因为相互等待而卡死。
- **常态是空操作，空操作就不该付锁的代价（2026-12-07）。** 对账绝大多数时候发现副本已经对了。先用一次不加锁的读确认这一点，只有真要写才锁行，锁内再比一次保证正确。不加锁的读只决定「要不要开写事务」，不决定写什么。
- **结局不明的写，由处理过它的一方要求重放（2026-12-07）。** 调用失败（不可达、超时）时，scene 分不清 data_service 写没写过；按原设计，载入对账在这种时候不重试，免得 data_service 不通时所有在线玩家都挂一条重试。但 data_service 自己知道它开过写事务，于是用 Aborted 明说「请重放」。重放由真正知道情况的一方要求，量受 data_service 实际处理过的请求约束，不会因为 data_service 不通而膨胀。
- **水平扩展。** data_service 的投影每次自洽，不依赖副本自己的内存，随便加副本。scene 的待同步表是每个节点自己的，条目数上限是「在本节点改过永久外观而还没被确认」的玩家数。
- **与仓库里已有的做法一致。** 挂机月卡投影也是「只写已提交的值、载入时按库里的值重建」（[afk-monthly-card.md](afk-monthly-card.md) §5.2）。

## 5. 漏洞分析

| 场景 | 结果 |
|---|---|
| 同步失败后玩家下线 / 换节点 / 被排空 | 原节点继续重试到确认（§3.2） |
| 进程在提交与确认之间退出 | 下次载入对账改正（§3.3） |
| 旧节点的重试晚于新节点的新外观到达 | 写入的是当时的已提交值，不会盖回（§3.1） |
| 同一请求被重发多次 | 第二次起目录已是该值，不写 |
| 副本已等于存档（载入对账的常态） | 不加锁比一次就结束，不开写事务、不等行锁（§3.1） |
| 读权威与锁目录行之间插进一次新提交 | 写后复核发现不同，再投一轮；最后一次写完也复核（§3.1） |
| 角色已删除、没建完、存档里没有外观（含不加锁读之后、锁行之前这一行被清掉） | 不写，回成功，不让重试空转 |
| 开写事务之前读失败（存档库或目录库，含读名额等到截止时间） | 原样回错误：变更提交的条目退避重试；载入对账那一次不重试，下次载入再对 |
| 开过写事务之后失败（写本身、复核读、下一轮目录读，或写满三次存档还在变） | 回 Aborted：两种条目都退避重放到确认（§3.1、§3.3） |
| data_service 确定性拒绝（参数非法、调用证明不符），或 scene 签不了名 | 打 ERROR 结清条目，不再重试；在途期间目标换了就改发新目标；副本由下次载入、login 的对账改正，密钥不一致要人处理（§3.2） |
| data_service 长时间不通 | 变更提交的条目随这段时间改过外观的人数线性增长，每条每 30 秒一次 RPC，日志按条目节流；载入对账不挂条目（§3.2） |
| 落点不在 data_service 的存档库白名单里（部署错误） | 回 Unavailable；login 的对账每次失败，scene 的变更提交条目一直重试；改正配置后恢复（§3.5） |
| 调用方带一个没提交的外观 | 不会被写进目录 |
| 载入对账还在途时提交了新外观 | 同一条目升级为重试到确认，对账那一次回来后补发新目标 |
| 进程死在提交与确认之间，副本里的旧外观随后被加进删除名单 | login 隐藏或拒绝之前先对账，副本被改正，角色照常列出、照常进（§3.5） |
| 上一条里 data_service 暂时不通 | 角色这一次不列出 / 这一次进游戏回目录故障；恢复后下一次登录对上 |
| 存档里的外观确实在删除名单里（上线清档之后不会出现，见残余 5） | 对账不改写，照旧不列出、不许进 |
| login 带着别人账号的角色 id 来进游戏 | 归属检查先拒绝，不触发投影 |
| login 的密钥泄露或 login 被攻破后乱发触发 | 只能让副本等于存档里的值，写不进别的 |

**残余（已知、接受）：**

1. ~~进程死在提交与确认之间，并且玩家下次登录前副本里的旧外观被加进删除名单：角色进不去，载入对账也跑不到。~~ 2026-12-05 由 §3.5 收掉。
2. 写下旧值之后、复核确认之前，scene 先看到了别的结局：调用方的截止时间先到（scene 收到 DeadlineExceeded，data_service 随后回的 Aborted 没人收），或 data_service 恰好在这一刻退出（调用失败）。变更提交的条目照样重放，能自己改正；载入对账的条目不重放，副本停在旧值，由下一次触发改正（下次载入的对账、下一次改外观；旧值恰好在删除名单里时是 login 的对账）。要先撞上 §3.1 说的那个毫秒级交叠，再赶上这一刻超时或退出。只影响选角界面的展示，挡人的两个决定由 §3.5 兜底。2026-12-07 用 Aborted 收掉了 data_service 自己察觉得到的那一部分（§3.1），剩下这一部分收不全，原因有三：
   - Aborted 只盖得住 data_service 自己察觉到失败的情形：写满轮数、写失败、复核读很快失败。目录库或存档库有压力时，更常见的是等读名额等到截止时间，scene 收到的是 DeadlineExceeded，不是 Aborted。
   - 要收干净，载入对账就得在结局不明（超时、不可达）时也重试到确认。data_service 不通时每次载入都会挂一条重试，正是 §3.3 要避开的重试风暴。
   - 换成按版本号条件写接不进回档；锁着目录行去读存档，又同时占了两样资源（§4）。两条都见下面「考虑过、没采用的做法」。
3. 载入对账给每次载入加了一次 data_service 调用：一次路由读、一次存档库读、一次不加锁的目录行读，都在各自连接池的读名额之内，副本与存档不同才开写事务（§3.3）。读名额被占满时这次对账失败、不重试，下次载入再对。
4. 触发丢了之后、下一次载入之前，选角界面显示的是旧外观（两个外观都不在删除名单里时 login 不对账）。玩家进一次游戏就改正，下次回到选角界面看到的是新的。
5. 副本说不在删除名单里、存档里其实是删除名单里的外观：login 这一次放行，角色载入之后副本被改正，下次登录起被挡住。上线清档之后不会有这样的存档，靠的是三道规则：删除名单里的四个外观表行上线前已删；建角白名单只收两个初始外观；scene 切换外观按表校验，表里没有的 ID 回 `kAppearanceInvalid`。上线后导表器的永久 ID 台账不许删已发布的表行，单测 `TestDeletedCharacterAppearancesHaveNoTableRow` 断言删除名单里没有表里还在的外观，所以名单加不进有人持有的外观，scene 载入时也就不用再判删除名单。将来若要让某个现役外观的持有者进不了游戏，那是新的玩法决定：先给持有它的角色定迁移，再改这条单测与本节，不能只往名单里加 ID。（2026-12-07 改写：原来写的是「scene 载入一个已下架外观的角色会怎样不在这份设计里」。）

**考虑过、没采用的做法：**

| 做法 | 没采用的原因 |
|---|---|
| 在存档里记一个「已同步到目录的外观」水位，载入时两者不同才发 | 稳态零开销，是载入对账量上来之后的优化方向。现在不做：要加持久字段和协议生成，每次改外观多一次存盘 |
| 选角列表和进游戏直接读存档里的外观，不要副本 | 一致性最强，但登录关键路径多一次存档库读，存档库不可用时登录跟着受影响；改动落在登录主路径上 |
| 请求带 `(owner_epoch, save_seq)`，目录只接受更大的版本 | 要改协议，目录要多存一个版本；而投影方读权威已经解决了先后问题 |
| 在 go/db 的 Save 事务里写一张发件箱 | 存盘层不该认识外观；为一个展示字段加一条可靠投递链路过重 |
| 锁着目录行去读权威，省掉复核 | 持着目录事务等存档库的读名额，两种资源的占用顺序与别的路径相反，压力下会相互等待 |
| 发版删除外观之前全量对一遍目录与存档 | 12-04 曾作为残余 1 的处置登记过。它靠发版流程记得去做，漏一次就有角色被锁在外面；§3.5 的读修复不靠人，所以改用后者，这一条不再需要 |
| login 每次进游戏都读存档里的外观来判删除名单（不止在副本说在名单里时） | 能连残余 5 一起消掉，但进游戏主路径每次多一次存档库读，存档库抖动时进游戏跟着受影响；残余 5 上线清档之后走不到，走到了也会自己改正，不值这个代价 |
| 给 login 的对账单开一个新 RPC | 要改协议、生成、加一套鉴权；而现有 RPC 的语义（按存档投影）正好就是需要的动作 |
| 按版本号条件写，代替写后复核，收掉残余 2（2026-12-07） | 版本号取哪个都不成立。取存档写权行的 `save_seq`：每次载入换持有者都要抬它，目录「只接受更大的版本」就等于每次载入都开写事务，§3.1 的不加锁比较白做。取外观专用的版本号、放在存档载荷里：回档会把它倒回去，目录就再也接不进回档后的值。两者混用只能缩小边界，请求里还得区分触发种类 |
| 投影 RPC 的应答带回存档里的已提交外观，scene 拿它对照自己的目标（2026-12-07） | 要加 proto 字段、重新生成。scene 拿到的也只是那一刻的值，复核仍得在 data_service 这边做；现在的「是否改写」加上 Aborted 已经够调用方决定要不要重放 |
| data_service 在写过之后失败时，自己在后台再投一次，不靠调用方重放（2026-12-07） | 能盖住残余 2 的超时那一支，但目录库有压力时，后台再投正是最容易失败、最添乱的时候。要做就得有上界的队列和去重，等于在 data_service 里再造一张 scene 已有的待同步表；进程退出那一支照样盖不住 |
| 载入对账在结局不明（超时、不可达）时也重试到确认（2026-12-07） | 能盖住残余 2，但 data_service 不通时每名载入的玩家都挂一条重试，重试量随在线人数走，正是 §3.3 要避开的 |
| data_service 不通时 scene 把 Unavailable 也当成确定性失败结清（2026-12-07） | Unavailable 绝大多数是短暂的依赖故障，结清就丢了变更提交的同步；白名单配错这种不会自己好的 Unavailable 靠 ERROR 日志找人处理 |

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

2026-12-07（按复核 `docs/handoff/data-overwrite-audit-r2-round5-20261204/` 下的 `review-appearance.json` 改）：

| 文件 | 改了什么 |
|---|---|
| `go/data_service/internal/store/account_role_appearance.go` | 读写循环抽成 `roleAppearanceProjection.run`（三步以函数注入）；开写事务之前不加锁比一次（`roleAppearanceReplicaDiffers`）；最后一次写完也复核；写过之后失败回 `ErrRetryLater`；锁内发现行已不在按「没写」回成功 |
| `go/data_service/internal/store/account_role_appearance_test.go`（新增） | 投影循环的表驱动用例 12 条与锁内再比一条，不连库 |
| `go/data_service/internal/store/account_role_appearance_tidb_test.go` | 新增 `TestTiDBUpdateRoleAppearanceEqualReplicaTakesNoLock`：另一个事务锁着这一行，副本已相等时对账不等锁 |
| `go/data_service/internal/server/account_directory.go` | `directoryError`、`directoryRPCResult` 里 `ErrRetryLater` 的注释（外观投影写过之后失败也回它） |
| `cpp/libs/engine/core/network/grpc_client_call.h` | 加 `kGrpcStatusInvalidArgument`、`kGrpcStatusPermissionDenied`、`kGrpcStatusAborted` |
| `cpp/libs/services/scene/player/system/player_appearance.h` | 文件头说明；`DirectorySyncDone` 改带 `GrpcCallOutcome`（与生成客户端的 `GrpcDone` 同一约定） |
| `cpp/libs/services/scene/player/system/player_appearance.cpp` | `SendUpdateRoleAppearanceRpc` 回 `DirectorySyncSend`；新增 `IsDirectorySyncRejected`、`OnDirectorySyncRejected`；`OnDirectorySyncAttemptFailed` 收到 Aborted 升级为重试到确认；重试日志按条目节流 |
| `cpp/tests/bag_test/player_appearance_test.cpp` | `CompleteDirectorySync` 按状态码回掉；新增三个用例 |
| `go/login/internal/logic/clientplayerlogin/entergamelogic.go` | 对账那一步的预算注释 |
| `go/login/internal/logic/clientplayerlogin/removed_appearance_recheck.go` | 「超时不留后患」的注释订正（§3.5） |
| `go/data_service/internal/store/player_store_access.go` | 文件头「data_service 读存档做什么」补上外观投影与展示资料读 |
| `docs/design/horizontal-scale-logical-db.md` | §1 逻辑库清单里 data_service 对存档库的用途补同样两项 |
| `proto/data_service/data_service.proto` | `UpdateRoleAppearanceRequest` 的 4–6 号字段改成 `reserved`（曾是 `chat_bubble_skin_id`、`share_card_skin_id`、`sync_showcase_skins`：没有调用方，服务端也不读；聊天气泡与分享卡底纹由 `GetPlayerChannelIdentity` 直接读存档资料行）。这一处是 r2 第 5 轮复核窗口改的 |

2026-12-07 再补（用词与残余 5）：

| 文件 | 改了什么 |
|---|---|
| `go/login/internal/logic/clientplayerlogin/character_appearance_test.go` | 新增 `TestDeletedCharacterAppearancesHaveNoTableRow`：读导表产物，断言删除名单里没有表里还在的外观 |
| `go/login/internal/logic/clientplayerlogin/` 下的 `removed_appearance_recheck.go`、`entergamelogic.go`、`loginlogic.go`、`createplayerlogic.go`、`removed_appearance_test.go`；`go/login/internal/svc/servicecontext.go`；`go/data_service/internal/server/account_role_appearance.go` 与它的单测；`go/data_service/internal/store/account_role_appearance.go`；`cpp/libs/services/scene/player/system/player_appearance.h`、`.cpp` | 注释里的「已下架 / 下架名单」改成「删除名单」，行为不变 |
| 本文 | §1 加删除名单的定义；§2、§3.4、§3.5、§4、§5、§6 用词改准；残余 5 改写 |

2026-12-08 核对（本链没有新改代码）：
- 本链的改动在 F: 上都还在。和 12-07 备份不一样的地方都是别的窗口改的，和本链无关：login 入场链的线程池改名（`PreloadPool` → `EnterChainPool`）、主城庆典改成零绑银、data_service 的错误值改成英文、发号源改名（`IdSegmentStore` → `IdSegmentSource`）、`horizontal-scale-logical-db.md` 的别的章节。
- 别的窗口把 `player_appearance.cpp` 里目录同步的三行日志（`OnDirectorySyncAttemptFailed` 两行、`OnDirectorySyncRejected` 一行）从 `<< reason` 改成了 `<< std::string(reason)`。原因是 `reason` 的类型是 `std::string_view`，而 muduo 的 `LogStream` 没有 `std::string_view` 的重载，原写法编不过。这个改法是对的，行为不变。以后往 muduo 日志里输出 `std::string_view`，都要这样包一层。

2026-12-10 核对（本链没有新改代码）：
- 本链 12-04～12-08 的改动已随 `17b25fe83` 提交，提交进去的就是 12-08 的样子。之后变的只有别的窗口的两处：login 两条中文错误值已由错误值英文化窗口改成英文；`entergamelogic.go` 里一段讲客户端行为的注释被订正了。
- `17b25fe83` 里的玩家数据瘦身第一批（[player-data-capacity-and-slimming-audit.md](player-data-capacity-and-slimming-audit.md)）没动存档资料行的 `appearance_id`，也没动目录的 `account_role.role_proto`。本链读写的两份数据形状不变。
- scene 侧挂钩都还在原位：
  - `OnSaveCommitted` 仍在存盘结局回调里调用，只在已提交 / 无需写时调，排在可能销毁实体的退出收尾之前；
  - `OnPlayerLoaded`、`OnPlayerDestroyed` 仍在载入、销毁出口调用；
  - `Tick` 仍挂在 1s 的重试定时器上。
- 顺带改准了跨节点交接冻结上限的过期说法（本链结果 JSON 排除项第 27 条记过它）。2026-12-05 起，冻结满 70s 时「标记未发出」那一支已不解冻，改为等存盘落定之后不存盘销毁（交接资格的撤销没确认，不能解冻）。但有 9 处还写着那一支会解冻，都已改准，行为不变：
  - `player_lifecycle.cpp` 4 处注释、`player_lifecycle.h` 1 处注释；
  - [cross-zone-scene-travel.md](cross-zone-scene-travel.md) 判定表 A1 行、「与定稿规格的偏离与残余」第 1 条，都用 2026-12-10 更正的形式写，原文保留；
  - [cross-zone-failure-test-runbook.md](../ops/cross-zone-failure-test-runbook.md) 两行。
  - 另有 `player_lifecycle.cpp` 1 处注释说 `BeginTravelHandoff` 的失败分支「会同步解冻」。现在要等撤销确认之后才解冻，也一并改准。
- 结果 JSON 排除项里带行号的 13 条，逐条在提交 `2209dc302` 上重核：
  - 结论都还成立；
  - 行号改成了该提交上的位置。提交不会再变，这些行号就不会再漂移；
  - 第 11 条的迟到变种 12-05 已被存盘直连窗口关掉（同一玩家的空行释放至多一笔在途），那半句已改写。

2026-12-18 核对（本链没有新改代码）：
- 12-10 的改动已随 `81189e208`（12-11）提交。拿 12-10 改完时的备份逐个比过：
  - `player_lifecycle.cpp/.h`、运行手册、结果 JSON，提交进去的就是那时的样子；
  - `cross-zone-scene-travel.md` 和本文另有别的窗口的改动，本链改的那几处都还在。
- 12-11 00:44 F: 掉过一次线，掉线时丢写的路径里有 `cross-zone-scene-travel.md`。它里面本链 12-10 改的那几处都还在，和备份不同的地方逐段看过，都是别的窗口后来的改动。本链文件连同 12-10 改过的文件，共 29 个，都扫过：没有缺失，没有 0 字节、NUL 或 CR。
- 之后别的窗口在本链文件上的改动逐个看过，本链的结论都不变：
  - scene 挑 data_service 节点改走 `SendableGrpcNodes`（`3ede93711`）：有 READY 只挑 READY，没有 READY 再挑 IDLE / CONNECTING。
    - 为什么改：Go 服务端按连接寿命换连接（15 分钟左右），通道随即回 IDLE，没有排队的调用就不重连。只认 READY 的话，换连接之后的第一次同步发不出去。
    - 对本链的影响：调用先排在通道上，连上即发。连不上的以 UNAVAILABLE 结束；等到截止时间的以 DEADLINE_EXCEEDED 结束，生成的客户端没指定截止时间就用默认值。
    - 回调恰好一次，也不会在发起调用时同步执行。这两种失败都不在 `IsDirectorySyncRejected` 里，照旧退避重试，条目不会卡在「在途」。§6.2「自查过的两点」第一条仍成立。
    - 日志里的原因改名为 `no_sendable_data_service_node`，§6.3 第 3 条已由那个窗口 12-11 订正。
  - 同一文件里 `FillInfo` 去掉了文字字段，`SendCosmeticGift`、`RevokePremiumFromChargeback` 也有改动。这些属于客户端文字瘦身与签名调整，不经过目录同步。
  - login 换了回码（`3ede93711`）：
    - 读账号目录失败改成 `kLoginAccountDataLoadFailed`，§3.5「失败怎么回」已改准；
    - 建角时拒退役外观改成 `CommonError_kInvalidParameter`（客户端传的参数不合法，不算服务端故障）；
    - §3.5 的对账代码 `removed_appearance_recheck.go` 没动，`EnterGame` 仍是先投影、强读归属，再做后面的检查。
  - `EnterGame` 新加了两处等待：等上一条会话清理完，以及 scene_manager 回可重试的拒绝时重发。两处都在对账之后，不影响对账。
  - data_service 的 `servicecontext.go` 去掉了启动迁移的时限，不碰投影。
  - 工作区里还有别的窗口没提交的改动：`player_lifecycle.cpp`、`player_store_client.*`。内容是换客户端复用时，压着等认领的那一笔存盘随实体一起作废。没有碰本链的挂钩，本链没动它们。
- 12-10 写的「仍是整份 CRLF」不对，这几个文件一直是 LF。已在 §6.2 就地更正，结果 JSON 和状态说明里的同一句一并更正。

### 6.2 已做的检查

只读预检两项通过：`tools/scripts/tests/test_cpp_no_raw_pointer_member.py`、`tools/scripts/tests/test_cpp_async_callback_capture.py`（各 13 项）。Go 文件 `gofmt -l` 无输出，`git diff --check` 无输出。

2026-12-07 改完之后重跑：两项只读预检各 13 项通过；本次改过的 7 个 Go 文件 `gofmt -l` 无输出；本次改过的文件 `git diff --check` 无输出，新增的 `account_role_appearance_test.go`（未跟踪）另查过没有行尾空白、没有 CR；全部文件没有 0 字节。没有编译、没有跑测试。

2026-12-07 再补（用词与残余 5）之后：
- 两项只读预检通过；改过的 Go 文件 `gofmt -l` 无输出，`git diff --check` 无输出。
- 拿导表产物 `generated/tables/characterappearance.json` 核过新单测的前提：共 41 行，删除名单里的四个外观都不在表里。
- 没有编译，没有跑测试。

2026-12-08 核对：
- 用 12-07 两份备份的 sha256 清单，逐个比对 F: 上的 26 个文件：18 个一致。不一致的 8 个逐行看过，差异都是 §6.1「2026-12-08 核对」里列的别的窗口的改动，本链的改动都在。没有 0 字节文件。
- 负责人 12-07 定了新规：Go 的错误值也用英文（AGENTS.md §2）。按新规跑了 `tools/scripts/check_log_text_english.py`（只做静态扫描）：本链写的错误值和日志都是英文。
  - 本链改过注释的两个 login 文件里各有一条中文错误值：`createplayerlogic.go` 记名字孤儿那条、`servicecontext.go` 号段预取那条。这两条都不是本链写的。
  - go/login 由错误值英文化窗口负责，正在改：守卫报的 go/login 条数 12-07 是 40，12-08 是 6。
  - 为免两边同时改同一行，本链没动这两条。
- 没有编译，没有跑测试。

2026-12-10 核对：
- 用 12-07、12-08 三份备份的 sha256 清单逐个比对本链 26 个文件：
  - 17 个一致；
  - 6 个的差异段与 12-08 记下的逐段相同，大小也没变；
  - login 的 3 个只多了上一节说的别的窗口的改动。
- 全部文件已提交，没有 0 字节，也没有 NUL。
- `check_log_text_english.py` 主会话 12-09 全仓复跑通过（exit 0）；复核窗口 12-09 19:40 也复核过本链，结论一致。
- 交接冻结那 10 处改的是注释和文档，同时有别的窗口在改 `player_lifecycle.cpp/.h` 的认领部分。改前改后都核过，两边的改动并存，没有互相覆盖。
- 两项 C++ 只读预检各 13 项通过；改过的 4 个文件 `git diff --check` 无输出，~~仍是整份 CRLF~~，没有 NUL。（2026-12-18 更正：这 4 个文件一直是整份 LF，`git ls-files --eol` 为 `i/lf w/lf`，CR 字节数是 0，换行符没被改动。当时在 Git Bash 里用 `grep -c $'\r'` 数 CR，这个数法在本机会把 LF 文件的每一行也算进去，结论就写反了。以后按字节数数。）
- 没有编译，没有跑测试。

2026-12-18 核对：
- 本链文件自 `2209dc302` 起的改动逐个看过，结论见 §6.1「2026-12-18 核对」。
- 生成的 data_service 客户端没指定截止时间就用默认值（`data_service_grpc_client.cpp` 的 `DefaultCallDeadline()`）。排队、截止与「回调恰好一次」的约定见 [grpc-muduo-transport.md](grpc-muduo-transport.md)。
- 换行符按字节数重核：本链 12-10 改过的 6 个文件，CR 字节数都是 0，`git ls-files --eol` 都是 `i/lf w/lf`。
- CI 在 main 的 `fe2e71d89`（12-17）上替本链跑过下面这些，都通过：
  - 「Go 全模块门禁」对 `go/data_service`、`go/login`、`go/shared` 各跑 `go build ./...` 与 `go test -count=1 ./...`。本链的 `internal/store`、`internal/server`、`internal/kafka`、`clientplayerlogin`、`accountdirectory` 都在里面。
  - `TestDeletedCharacterAppearancesHaveNoTableRow` 读仓库里提交的导表产物，读不到直接判失败，所以它也真跑过。
  - 同一次的「protobuf 生成物与源一致」：拿 proto 源比对 Go 与 C++ 生成物内嵌的描述符。12-07 改成 reserved 的字段已经重新生成并提交。
  - 「C++ 构建门禁」在 Linux 真编译了 gate、scene、battle 三个节点。它只跑战斗引擎的 gtest，不跑 `bag_test`、`cross_zone_test`。
- CI 没跑到的：真库 TiDB 用例（没配 `ACCOUNT_DIRECTORY_TEST_DSN` 时跳过）、本链的 C++ 用例、冒烟。仍交给 Gemini，见 §6.3 第 7 条。
- 本窗口没有编译，没有跑测试。

自查过的两点（12-05）：
- 不随实体销毁而删的条目会不会永久卡在「在途」：不会。生成的 gRPC 客户端每次调用都带截止时间（没指定就用默认值），本地失败（序列化失败、通道不在）也会排队回调，回调一定会来。
- 退出存盘提交时条目建不建得出来：建得出来。`OnPlayerStoreSaveDone` 里三个提交钩子排在可能销毁实体的退出收尾之前。回执到达时实体已经不在的情形（没有实体就不知道上一次已提交的外观，钩子直接返回）由下次载入的对账补。

### 6.3 交给 Gemini

1. 编译 scene 与 `bag_test`，跑 `PlayerAppearanceSystemTest.*`。新增用例：`LoadReconcilesDirectoryOnceWithoutRetry`、`CommittedSwitchKeepsSyncingDirectoryAfterPlayerDestroyed`、`SwitchCommittedDuringLoadReconcileIsRetriedUntilAcked`。
2. `go build ./...` 与 `go test ./internal/store/ -run TestTiDBUpdateRoleAppearance`、`go test ./internal/server/ -run TestUpdateRoleAppearance`（在 `go/data_service` 下；真库用例要 TiDB）。
   §3.5 另加：`go/shared` 下 `go test ./accountdirectory/ -run TestProjectRoleAppearance`；`go/login` 下 `go build ./...` 与 `go test ./internal/logic/clientplayerlogin/ -run "RemovedAppearance|RoleListRechecks"`，再把这个包的全部用例跑一遍（`roleListWithCurrentHomeZone` 与 `EnterGame` 都动了）。
3. 别的测试二进制凡是走完整载入的，现在每次载入会多一行 `failed to sign UpdateRoleAppearance` 或 `no_sendable_data_service_node` 日志（没配密钥、没有 data_service 节点时），不影响结果；若有用例断言日志为空要放开这一行。（2026-12-11 修订：原文写 `no ready data_service node`；选点改经 `SendableGrpcNodes`、不再只认 READY 后，失败原因改为 `no_sendable_data_service_node`，见 [grpc-muduo-transport.md](grpc-muduo-transport.md) §19。）
4. 冒烟：改外观后立刻下线，停掉 data_service 再拉起，确认目录副本最终变成新外观；改外观后杀掉 scene，重登，确认载入后副本被改正。
   §3.5 的冒烟要造一个「副本落在删除名单里、存档是现役外观」的角色：直接把某个角色 `account_role.role_proto` 里的 `appearance_id` 改成 `04_mountain_guardian_boy`，登录确认选角列表里仍有这名角色、能进游戏，且目录里的值被改回存档里的外观。
5. 跑 `python tools/scripts/gen_docs_index.py` 更新文档索引。
6. 2026-12-07 的改动：
   - 先重新生成协议（`dev_tools.ps1 -Command proto-gen-run`）：`UpdateRoleAppearanceRequest` 的 4–6 号字段改成了 reserved。这是内部协议，客户端不用同步。
   - `go/data_service` 下：`go test ./internal/store/ -run RoleAppearanceProjection -v`（不连库）；真库用例 `ACCOUNT_DIRECTORY_REQUIRE_TIDB=1`（并配 `ACCOUNT_DIRECTORY_TEST_DSN`）`go test ./internal/store/ -run TestTiDBUpdateRoleAppearance -v`，新增的是 `TestTiDBUpdateRoleAppearanceEqualReplicaTakesNoLock`；`go test ./internal/server/ -run TestUpdateRoleAppearance`。
   - 编译 scene 与 `bag_test`，跑 `PlayerAppearanceSystemTest.*`。新增用例：`DirectorySyncRejectedByDataServiceIsAbandoned`、`LoadReconcileAbortedByDataServiceIsRetriedUntilAcked`、`RejectedInFlightSyncStillSendsTheNewerTarget`。`DirectorySyncDone` 的签名改了，别处若直接调它编不过，照 `CompleteDirectorySync` 的写法改。
   - `go/login` 下 `go build ./...`；新增单测 `go test ./internal/logic/clientplayerlogin/ -run TestDeletedCharacterAppearancesHaveNoTableRow`（读导表产物 `generated/tables/characterappearance.json`，要先导过表）。
   - 冒烟：把 scene 的 `MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE` 配成和 data_service 不一致，改一次外观，确认只打一行 `directory_appearance_sync_abandoned` 的 ERROR，之后不再重试。
7. 2026-12-18：上面不连库的 Go 构建与单测、scene 的编译，12-17 的 CI 都已跑过并通过；协议生成物也已核过与源一致；第 5 条的文档索引已有人更新过。还要跑的只剩三项：
   - 真库 TiDB 用例：第 2 条和第 6 条里的 `TestTiDBUpdateRoleAppearance*`，要配 `ACCOUNT_DIRECTORY_TEST_DSN` 和 `ACCOUNT_DIRECTORY_REQUIRE_TIDB=1`。
   - C++ 用例：编译 `bag_test`，跑 `PlayerAppearanceSystemTest.*`。第 1 条和第 6 条的新增用例都在里面。
   - 冒烟：第 4 条和第 6 条。

### 6.4 待办

- **Java 版**：`AppearanceService` 的目录同步若是同样的「提交后带值写、内存重试」结构，要按 §3 对齐（含 §3.5 登录侧的对账），并在 Java 仓 `PARITY.md` 登记。本次没有看 Java 仓。2026-12-07 的几处也要一起对齐：先不加锁比、写过之后失败回 Aborted 且调用方据此升级重放、确定性失败不重试、重试日志节流。
- ~~发版删除形象之前，全量对一遍目录副本与存档。~~ 2026-12-05 改由 §3.5 的读修复承担，不再需要。
