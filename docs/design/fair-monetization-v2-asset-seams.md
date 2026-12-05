# 公平商业化 V2 的三处扣真实灵石接缝：帮徽买断、好友赠礼、Steam DLC

> 2026-12-04，数据覆写审计 r2 第 5 轮（`fresh-eyes-asset`）查 11-26 之后新落的发、扣资产代码时写下。
> 玩法与定价见 [fair-monetization-expansion-v2.md](../planning/fair-monetization-expansion-v2.md)；本文只讲「一边扣、另一边加」怎样做到恰好一次。
> 状态：帮徽买断三处都已改代码（在途拦截 12-04，解散后扣款到账 12-05，终结之后告诉全帮 12-05；未编译、未运行）；好友赠礼的 scene 侧已按 §2.3 改成恰好一次（12-05；未生成、未编译、未运行），生产仍未接线，接线之前还差 §2.5 的几件事；Steam DLC 生产还没接线。本文是接线之前必须满足的合同。

## 1. 帮徽买断：同一枚徽记只许一笔在途

### 1.1 查到的问题

帮主用个人真实灵石买断帮徽（180 / 300 灵石）走帮会资产指令通道：预留事务落一条 PENDING 指令 → scene 扣灵石 → 终结事务把指令置 APPLIED，同一事务里给帮会置解锁位（`applyCounterparty`）。

预留时只看解锁位，而解锁位要到扣款到账才置上。第一笔还没有结局时再下一单，两笔都通过检查：

- 换了 `client_request_id` 的重复点击（同一请求号的重放不受影响，按请求号幂等）；
- 扣款卡在途时（帮主离线、scene 忙）重试；
- 交接帮主之后新帮主再买同一枚。

两笔都会扣到真实灵石，解锁位只置一次，第二笔白扣，没有任何退回路径。

### 1.2 做法

预留事务在锁住 guild 行之后、分配 seq 之前，查本帮这枚徽记有没有 PENDING 的买断指令，有就拒绝（`ErrGuildEmblemUnlockPending` → 既有提示码 `kGuildAssetPending`，不新增提示码）。第一笔没扣成（REJECTED 等）之后可以重新买，到账之后再买回「已解锁」。

为什么普通读就够，不用给指令行加锁（事务是 READ COMMITTED）：

1. 买断预留都先在 guild 行上 `FOR UPDATE`，同一个帮的预留彼此串行；
2. 买断的 PENDING 行只由持有 guild 行锁的预留事务插入，前一笔提交之前后一笔连 guild 行都拿不到；
3. READ COMMITTED 下每条语句各取新快照，这条读发生在拿到 guild 行锁之后，前一笔已提交的 PENDING 行一定看得见；
4. 到账的终结先锁 guild 行、再改指令状态并置解锁位，同一事务提交，所以看不到「指令已离开 PENDING 而解锁位还没置上」的中间态；没扣成的终结只会让读到的集合偏大，多拒不多放。

不对指令行加锁读：加锁读经二级索引取锁，与终结路径的主键 CAS 在同一行上反序，会成环（`go/shared/assetop/seq.go` 文件头记过同一个环）。

水平扩展：判断全在数据库事务里、在 guild 行锁之下，guild 服务副本之间不需要任何协调，加减副本不影响结论。

### 1.3 没选的做法

- 给 guild 表加「在途徽记位」一列，预留时置位、终结时清位：判断更直接，但要改 proto 与生成物、终结路径三处（到账、拒绝、放弃、人工终结）都得记得清位，漏一处徽记就永远买不了。查指令表本身是事实源，不会漏。
- 在终结时发现已解锁就退灵石：退款是又一条跨服务发放，自己也要恰好一次；不如一开始就不让第二笔发出去。
- 只在客户端防重复点击：挡不住重试与换帮主。

### 1.4 买断在途时帮会解散（r2-guild#3，2026-12-05 已改，未编译、未运行）

**问题**：买断的扣款还在途，帮会被解散（帮主自己解散、交接后新帮主解散、帮主是最后一人时删角收尾的自动解散）。扣款随后到账，终结事务锁不到 guild 行，原来的代码什么都不做：真实灵石已扣，解锁位无处可置，不计指标、不打日志，事后无从查起。指令行里的徽记编号不在位图范围内时同样无声吞掉。

**做法，两层**：

1. **先不让它扣：解散时把本帮在途的买断提前截止。** 解散事务原本就把全体成员的未决捐献截止提前到当前时刻（理由相同：帮会没了，扣到账也记不上），现在把本帮在途的买断并进同一趟（`accelerateDeadlinesOnDisband`）。截止一到，重投循环下一轮改发中止：scene 还没扣的那一笔不再扣，指令按中止终结，玩家一分不少。
   - 候选按帮会找，不按成员找：下单的帮主可能已经交接并退帮，他那一笔仍绑定本帮。
   - 候选集为什么完整：买断的在途行只由持有 guild 行锁的预留事务插入，解散从头到尾持有同一把锁；提交之后 guild 行不在了，再预留一律回「帮会不存在」。
   - 捐献与买断两类候选合成一个列表，按指令号升序走同一趟「主键点锁 → 点改」。一个事务里多行指令的取锁只有一个方向，不分两趟各自升序，不给以后的改动留成环的口子。
   - 离帮、被踢不提前截止买断：买断绑定的是帮会而不是下单的人，帮会还在就照常解锁。
2. **中止没赶上的兜底：记下来，人工补偿。** scene 已经把灵石扣到账时中止不掉。终结事务照常把指令终结（在这里报错只会让它永远停在未决、反复重投，灵石也回不来），同时记 `guild_asset_orphan_total{kind="emblem_unlock", what="guild_gone"}`（编号越界记 `what="emblem_unknown"`），提交后打一行 ERROR：

   ```text
   [GuildAsset] Player was charged but the purchase has no destination; manual compensation required kind=emblem_unlock what=guild_gone op_id=… player_id=… guild_id=… ref_id=<徽记编号> status=…
   ```

   同一个指标里捐献那几类只打 INFO、不补偿（帮会二期经济设计的既有决定，[05-economy.md](guild-phase2/05-economy.md) 文首 R5）；买断扣的是真实灵石，买到的东西从来没有生效过，每一次都要补。

**人工补偿步骤**：按日志里的 `op_id` 查 `guild_asset_op` 那一行（终态行在保留期内都在），确认状态是已应用、种类是徽记买断；金额按 `ref_id` 查徽记售价（指令行 `payload` 里也有）；经 mail 的管理入口给 `player_id` 发一封带等额灵石附件的定向邮件（系统补偿一律经 mail 投递，[mail-system.md](mail-system.md)），工单写明 `op_id`。同一个 `op_id` 只补一次：终结按指令号只成功一次，日志也只有一行。付款的角色已删除时无处可补，工单注明即可。

**告警**：`increase(guild_asset_orphan_total{kind="emblem_unlock"}[1h]) > 0` 即要人工处理。有了第 1 层，它应当恒为 0；出现说明扣款与解散在毫秒级窗口里相撞，或中止晚于扣款。

**水平扩展**：两层都在数据库事务里完成，靠 guild 行锁排队；guild 服务副本之间不需要协调，重投循环按玩家分片照旧。

**没选的做法**：

- **自动退灵石**：退款是又一条跨服务发放，自己也要恰好一次。要新增一种入账指令、一张待退表（终结事务里不能调发号器，指令号只能先记账后补发）、一个转换循环和它在表间锁序里的位置。有了第 1 层之后剩下的窗口是毫秒级的，为它加这一整套不值；以后若买断品类扩大、这条指标真的在涨，再照帮战待入账行（`guild_war_credit_owed`）的做法补。
- **买断在途时不许解散**：帮主是最后一人时的删角收尾会自动解散，那条路径拒绝不了，兜底仍然要有；而且会让帮主因为一笔卡住的扣款解散不了帮会。
- **解散时直接把在途买断终结成中止**：指令是不是已经在 scene 扣到账，只有 scene 的答复说了算；guild 自己终结会把「其实已扣」的那一笔记成没扣。
- **只在客户端提示「有买断在途，稍后再解散」**：挡不住自动解散和换帮主。

### 1.5 改动与测试

- 在途拦截（12-04）：`go/guild/internal/data/guild_repo.go`（哨兵错误）、`guild_emblem_repo.go`（`emblemUnlockPendingTx`）、`go/guild/internal/logic/guild_emblem_logic.go`（映射成提示码）。
- 解散后扣款到账（12-05）：`go/guild/internal/data/economy_repo.go`（`accelerateDeadlinesOnDisband`；点改循环抽成 `accelerateOpDeadlines`，离帮、被踢、解散共用；点改语句改名 `sqlAccelerateOpDeadline`，它本来就不看指令种类）、`guild_emblem_repo.go`（候选读 `selectEmblemUnlockAccelerateCandidates`）、`guild_manage_repo.go`（解散调用点）、`asset_store.go`（`applyCounterparty` 的买断分支、orphan 常量、`compensationOwed` 与 ERROR 日志、指标说明）。
- 真库回归 `go/guild/internal/data/guild_emblem_repo_test.go`（未运行）：
  - `TestReserveGuildEmblemUnlock_OnePendingUnlockPerEmblem`：同一枚徽记在途时第二单被拒、不落指令、seq 不前进；别的徽记不受影响；没扣成可以重买；到账置位后再买回「已解锁」。
  - `TestDisbandGuild_AcceleratesPendingEmblemUnlocks`：解散把本帮在途买断的截止与下次重投时刻拉到当前、不抢租约；下单的人已不在帮里的那一笔一样提前；别的帮的买断不动；中止落定后正常终结、不记 orphan。
  - `TestFinalizeEmblemUnlock_ChargedAfterGuildDisbanded`：解散后扣款到账，指令照常终结并记 `emblem_unlock/guild_gone`；同一结局重放不再计第二次。
- 不连库的单测：`TestApplyCounterparty_EmblemUnlockWithNowhereToLand`（帮会已解散、编号为 0、编号越界三种都记 orphan 并标要补偿，且一条语句都不发；没扣成的结局不记）、`TestAccelerateRequiresNonZeroNow`（解散那一条同样拒绝 0 时刻）。
- 跟着改的静态回归：`point_lock_order_test.go`（点锁先于点改的判据改指 `accelerateOpDeadlines`，并钉住解散先读完两类候选、排序去重之后才点改）、`activity_repo_static_test.go`（解散各步的先后）、`economy_repo_test.go`（新候选读必须是普通读）、`economy_lock_plan_mysql_test.go`（语句改名）。

### 1.6 买断终结之后告诉谁（2026-12-05 已改，未编译、未运行）

**问题**（不是数据问题，是提示缺口）：买断到账改的是帮会的徽记，全帮每个人看到的帮会信息都跟着变。原来「告诉全帮」写在下单接口里：同步投递回来、回读指令状态是已应用，才推送并给全帮的同步摘要加一。有两条路会漏：

1. 下单那一刻没有当场到账（scene 不可达、同步预算不够、玩家当时扣不了），指令留给后台重投循环。循环终结时走的是资产指令的统一回调 `OnAssetFinalized`，它不认识买断这一种，只打一行「unknown kind」的 ERROR。帮会成员收不到「帮徽变了」；下单人的界面停在「处理中」，要等他因为别的原因重拉帮会信息。
2. 当场到账了，但下单接口回读指令状态失败，或请求已经被取消（客户端断线）。帮徽其实已经换了，全帮没有人被告知。

**做法**：全帮的推送与摘要从下单接口挪到指令终结的提交后回调，两条路共用一处（`afterEmblemUnlockFinalized` → `fanOutEmblemChanged`）。帮会二期经济本来的约定就是「资产终结的提示只有 `OnAssetFinalized` 一个出口」（[landing-recovery-sync-digest.md](landing-recovery-sync-digest.md) §3.3 表第 8 行），买断当初没有照这条做。

| 结局 | 哪条路终结 | 摘要（落地后的提示） | 推送（在线时的提示） |
|---|---|---|---|
| 到账 | 下单时当场 | 全帮的帮会域，含下单人 | 全帮，不含下单人（他手上有回包） |
| 到账 | 后台循环 | 全帮的帮会域，含下单人 | 全帮，含下单人（他在等结局） |
| 到账，帮会已解散 | 任一 | 只有下单人 | 不推：没有人可以告知，这一笔走 §1.4 的人工补偿 |
| 没扣成（拒绝、中止、放弃） | 任一 | 只有下单人 | 不推 |

- 收件人取终结之后的成员，不用下单那一刻的名单：后台循环可能在下单之后很久才终结，期间有人进出。下单人那时已经不在帮里的，不在收件人里。
- 没扣成不推：客户端收到这种推送会提示「帮徽已更换」，对一笔没成的买断是错的。
- 下单人自己的摘要域从「未知种类，三个域全加」收成只有帮会域：终结不改捐献页、商店页与活动页的拉取结果。
- 读帮会成员失败只记日志：推送与摘要都是提示，事实源是库里的帮会行，成员下次打开帮会界面时的拉取兜底；回调跑在提交之后，不能把一次已提交的终结报成失败。
- 徽记编号越界的坏行（预留时已校验，正常不会有）到账时照样会扇出一次，帮会其实没变，只是多一次提示与拉取。

**水平扩展**：指令在哪个 guild 副本上终结，就在哪个副本上发；读成员走既有的帮会缓存，摘要写核心 Redis（每人一个键），推送走既有通道。副本之间不需要协调。

**没选的做法**：

- 只给后台循环那条路补一个分支，下单接口里原来那段不动：两处各管一条路，上面第 2 种漏法还在，以后改收件人口径也要改两处。
- 在终结事务里把成员名单读出来带给回调：为一个提示在持锁期间多读一次全帮成员，不值。
- 没扣成时也推同一种提示让下单人重拉：客户端会显示「帮徽已更换」。

**已知边界**：后台终结而且没扣成（余额不足被拒、超时中止）时，下单人没有任何提示，界面要等他下次拉帮会信息才从「处理中」恢复。灵石没有扣，可以重买。要补得加一种推送类型和一条界面文案（要导表），记在 §4。

**改动与测试**：`go/guild/internal/logic/guild_emblem_logic.go`（两个新函数；下单接口去掉原来那段）、`economy_logic.go`（`OnAssetFinalized` 加分支）、`push.go`（`assetFinalizedSyncDomains` 加一种）。不连库的单测 `guild_emblem_logic_test.go`：`TestFanOutEmblemChanged_*` 四个（后台终结全帮都推、当场到账不推下单人、下单人已离帮、帮会已解散），`TestOnAssetFinalizedEmblemUnlock_*` 两个（没扣成谁也不告诉、读不了帮会时不 panic）；`sync_digest_test.go` 的 `TestAssetFinalizedSyncDomains` 加一行。「当场到账后同帮在线成员收到推送」要读库，没有自动用例，交 Gemini 冒烟时看。

顺带看到、没有改的一处：`OnAssetFinalized` 对帮战的三种指令（`WAR_REWARD`、`BOUNTY_PAYOUT`、`BOUNTY_ESCROW`）同样没有分支，后台终结时打同一行「unknown kind」的 ERROR、给本人三个域的摘要都加一、不推。该推哪一种取决于帮战页面怎么刷新，不属于这份文档，没有猜着改，记入 §4。

## 2. 好友赠礼：接线之前必须满足的恰好一次合同

### 2.1 现状

`PlayerAppearanceSystem::SendCosmeticGift` 依赖三个注入点：好友关系核对（`giftSocialCheck`）、赠礼入账投递（`giftCreditDispatch`）、退回投递（`giftRefundDispatch`）。**三个注入点只有单测赋值，生产没有接线**：生产里送礼 RPC 在任何改动之前回「服务不可用」，一分灵石都不扣；受赠方的三个收件箱执行器（入账、退回、撤回）已注册，但没有任何生产者投这三类消息。功能没开，没有存量风险。

2026-12-04 审计查到下面四处问题；2026-12-05 已按 §2.3 把 scene 这一侧改成恰好一次（见 §2.3「落地」，未生成、未编译、未运行）。接线就是给三个注入点赋生产实现、按 §2.3「结局映射」翻译收件箱的答复；接线之前还要先做完 §2.5 列的几件事。

### 2.2 改造前的四处问题（2026-12-04 审计）

1. **礼单号不唯一。** 礼单号取自线程局部计数器，从 1 起，进程重启归 1，多个 scene 节点各数各的。收件箱、退回防双退、撤回都按礼单号认单：撞号时后一笔赠礼会被当成重放丢掉（送礼方已扣，受赠方没收到），退回会被吞，撤回会撤到别人的赠礼上。
2. **扣灵石、投递、存盘没有先后保证。** 现在是内存里扣 → 立刻投递 → 再请求存盘。
   - 投递成功到存盘提交之间进程退出：受赠方拿到外观，送礼方的灵石回到扣之前，白送；
   - 投递超时而收件箱其实已收下：这边当失败立刻退灵石，受赠方照样到账，同样白送。
3. **受赠方「已拥有」的退回会丢。** 退回只在注入点赋过值时才发，发的结果被丢弃，执行器随即回「已应用」，收件箱把这条赠礼确认掉。退回没投出去就再也没有人补发，送礼方白扣。
4. 投递失败后给送礼方退灵石的返回值被丢弃，退不进去也当成功。

### 2.3 标准做法：送礼方发件箱随存档落盘，收件箱按礼单号幂等

1. **礼单号用发号器永久 ID**（不变量 §7.1），在扣灵石的同一次变更里写进待投递记录；同一 `client_request_id` 的重放从请求账本读回同一个礼单号。
2. **先落盘，后投递。** 送礼方在同一次存盘里提交三件事：扣灵石、周计数加一、一条「待投递赠礼」记录（礼单号、受赠方、标的、金额）。存盘提交之后才向收件箱投递；收件箱确认收下后删掉待投递记录（随下一次存盘）；玩家载入时对还在的待投递记录重发。收件箱按礼单号幂等，重发无害。
3. **结局未知不退款。** 投递超时、失败一律重试到有结局。只有收件箱明确的终局拒绝（受赠方已删除等）才退灵石，退灵石与删待投递记录在同一次存盘里。
4. **退回走同一套。** 受赠方执行器发现已拥有时，把「待退回」记录和收件箱游标的推进放在同一次存盘里提交；提交之后向送礼方的收件箱投退回消息，按礼单号幂等，重试到收下。退回记录落盘之前，不能让收件箱确认这条赠礼。
5. 所有返回值都要判，失败即保留记录等重试。

#### 落地（2026-12-05，未生成、未编译、未运行）

**两份记录在玩家存档里**（`proto/common/component/player_comp.proto`，字段号只追加）：

- 送礼方 `PlayerProfileComp.cosmetic_gift_pending_deliveries = 24`：`CosmeticGiftPendingDelivery{gift_order_id, target_player_id, target_kind, target_id_u32, target_id_str, paid_diamond, sender_name, issued_at_ms}`。
- 受赠方 `PlayerProfileComp.cosmetic_gift_pending_refunds = 25`：`CosmeticGiftPendingRefund{gift_order_id, sender_player_id, refund_diamond, issued_at_ms, reason}`，`reason` 是 `CosmeticGiftRefundReason`（已拥有 / 授予被拒）。
- 投递载荷每次都由记录逐字段重建，签发时刻也存在记录里：同一张礼单每次重投的字节相同。收件箱的内容摘要是「类型 ‖ 签发时刻 ‖ 载荷」，摘要不变，重投就判成 DUPLICATE。

**第 1 条，礼单号**：`AllocateGiftOrderId` 从发号器 `GuidKind::kTxLog` 号段取号。邮件发件箱的请求号也用这个号源，礼单号就是这笔赠礼的流水号。取不到号就在任何改动之前回「服务不可用」，没有回退号源。请求账本记下礼单号，同一 `client_request_id` 重放时读回同一个号。

**第 2 条，先落盘后投递**：`SendCosmeticGift` 在同一帧里扣灵石、周计数加一、追加待投递记录、记请求账本、请求存盘，不往外发。**运行期投递表（`tlsGiftOutboxes`）只从已提交的数据登记**：`OnPlayerLoaded` 用刚从存档读出的组件，`OnSaveCommitted` 用提交回调带回的快照，都调 `AdoptCommittedGiftRecords`。没登记的记录谁也投不了，所以「提交之前不投」是结构上的保证，不靠调用方记得。投递之前还要核对一次：存档现值的签发时刻必须等于登记时已落盘的签发时刻。对方收下以后删记录、请求存盘（原因 `cosmetic_gift_delivered`）。

**第 3 条，结局未知不退款**：投递注入点通过回调报四种结局（`GiftDispatchOutcome`）：`kAccepted`、`kRejectedTargetGone`、`kRejectedIssueExpired`、`kOutcomeUnknown`。比任务要求的「收下 / 终局拒绝 / 未知」多拆了一种终局，因为退回那一侧要分清「送礼方已不存在（删记录）」和「这一次签发过期（重新签发）」。

- 结局未知：不退、不删，按退避重投（2s、4s、8s、16s、32s，之后 60s 封顶），不设次数上限。
- 在途 30 秒没有回调：按未知处理并排重投。每次投递带一个只增的投递编号，迟到的回调编号对不上，作废。
- 终局拒绝：原数退回真实灵石（`TX_COSMETIC_GIFT_REFUND`），与删记录在同一帧，请求存盘（`cosmetic_gift_undeliverable_refunded`）。退不进去（冻结、余额溢出）就不删记录，重投后对方回同一个终局时再退。周次数不减回，它限的是「送出过几次」。
- 「已过期」只在签发满 24 小时后才采信（`IsCosmeticGiftIssueExpiryPlausible`），不满 24 小时按未知处理。收件箱的签发窗是 7 天，刚签发就说过期，只可能是映射写错或两边时钟差得离谱。scene 时钟比收件箱快 5 分钟以上时收件箱也会回过期，这时同样按未知重投，等两边时钟对上。
- 落结局要改存档。玩家此刻不可改（冻结、交接、退出中、没有归属围栏）时一个字都不动，退避后重投，对方按礼单号回同一个结局；不可改期间到点也不发。交接走了的由下一个持有者载入时接着投。
- 回调只带值身份（玩家号、礼单号、投递编号），回来时重新按号查表、查存档。实体已销毁、记录已不在、编号对不上，都作废（AGENTS §11.7）。
- 投递接口不带时刻，回调就按真实时钟（`TimeSystem::NowMillisecondsUTC`）判过期、排重投。

**第 4 条，退回走同一套**：入账执行器发现受赠方已拥有，或者标的确定授予不了（例如配置里没有这一项）时，在同一帧往受赠方存档追加一条待退回，原因分别记「已拥有」「授予被拒」。执行器自己不投、不请求存盘。这条记录和收件箱系统随后记下的这条赠礼的结局随同一次存盘提交（`inbox_ledger` 与 `profile_component` 同在 `player_database_data`）。收件箱的既有规矩是「含结局的存盘提交之后才确认（Ack）」，所以退回记录落盘之前，收件箱不会确认这条赠礼。提交之后由 `OnSaveCommitted` 登记、向送礼方投退回，按礼单号幂等，重投到对方收下（`cosmetic_gift_refund_delivered`）。

- 送礼方角色不存在：删记录（`cosmetic_gift_refund_dropped_sender_gone`）。
- 这一次签发过期（且满 24 小时）：欠款还在。把记录的签发时刻换成现在、请求存盘（`cosmetic_gift_refund_reissued`）、删掉运行期状态，**等新时刻落盘之后**由提交回调重新登记再投。如果先投后落盘，进程在两步之间退出，存档里还是旧时刻，对方却已按新时刻收下；此后按旧时刻重投会被判成内容冲突，永远没有结局。
- 入账执行器有两道闸，都在任何改动之前（执行器契约：回 `kDefer` 时不能留半截改动）。受赠方不可改时回 `kDefer`：否则授予函数回的提示码会被当成终局拒绝、白退一次，而这名玩家解冻之后本来收得下这份礼。带金额的入账遇到待退回已满 32 条时也回 `kDefer`，因为要退回的话没处记。`kDefer` 由收件箱按退避续做，不会卡死。
- 送礼方执行退回消息：`kAssetFrozen` 回 `kDefer`，因为冻结会自己消失，记成终局拒绝的话这笔灵石就回不来了。其余失败只剩坏数据（缺货币组件、余额溢出），回 `kRejected` 并打 ERROR，人工核对。**`TX_COSMETIC_GIFT_REFUND` 加进了 `GainBlockService::CountsAsGain` 的豁免**：退的是本人付出的灵石，与 `TX_AUCTION_RETURN`、`TX_JIANGHU_DUEL_REFUND` 同一口径。它只由 scene 内部调用，不在资产通道任何一条流的允许表里，别的服务借不到这个豁免。

**第 5 条，返回值都判**：上面每一处发号、扣款、入账、授予的返回值都判了。撤回执行器原来不看任何返回值，一律回「已应用」，现在分三种：找不到标的的拥有位（主键不认识、期次号为 0、新加的标的种类漏了分支）回 `kRejected{kCosmeticGiftInvalidTarget}` 并打 ERROR，不谎报已收回；拥有位认识而本来就没置上，是幂等的空操作，照常回已应用；手记典藏缺持久组件回 `kDefer`。

**两个上限**：

- 送礼方待投递满 5 笔（`kCosmeticGiftMaxPendingDeliveries`，等于周上限）就不收新单，在扣款之前回「服务不可用」。收件箱长时间不通时，不会越扣越多。
- 受赠方待退回满 32 笔（`kCosmeticGiftMaxPendingRefunds`）时，带金额的入账先 `kDefer`。只有送礼方们的收件箱长期投不进，才会积到这里。

#### 结局映射

接线时，投递注入点按这张表把收件箱的答复翻译成四种结局。收件箱 `Store.Enqueue`（`go/player_inbox/internal/inbox/store_enqueue.go`）的判定次序是：字段与载荷校验 → 玩家存在（`PlayerExists` 查 data_service 的 `player_route` 有没有归属）→ 锁原角色（冻结、已删除、已换主都回 error `ErrOriginalRole`）→ **按（玩家, 生产方, 请求号）判重** → 签发时间窗 `[now−7d, now+5min]` → 容量。另有两个事实：终态行是永久收据，不清理（收件箱设计 §9.1）；`player_route` 行从不删除（`go/data_service/internal/store/route_store.go`）。据此：

| 收件箱的答复 | 映射成 | 理由 |
|---|---|---|
| `Code=0`，`Created=true`（新建） | `kAccepted` | |
| `Code=0`，`Created=false`（DUPLICATE：同键同摘要） | `kAccepted` | 同一张礼单早已收下 |
| `ErrPlayerNotFound` | `kRejectedTargetGone` | 路由行从不删除，查不到说明这个号从来没有归属：以前没存过，以后也存不了 |
| `ErrIssuedOutOfWindow` | `kRejectedIssueExpired` | 判重排在时间窗之前，收据又是永久的：回它就证明对方没有这张礼单的收据 |
| `ErrFull` | `kOutcomeUnknown` | 对方消费之后会腾出位置 |
| `ErrIdempotencyConflict` | `kOutcomeUnknown`，打 ERROR | 同一礼单号、内容不同：对方可能收过另一份字节。只可能是缺陷，退款可能白送，交人工查 |
| 其余非 0 的 `Code`（字段、载荷校验） | `kOutcomeUnknown`，打 ERROR | 只说明「这份字节现在过不了校验」。校验规则跨版本变过时，同一张礼单可能早已收下，退款不安全 |
| error 链含 `ErrOriginalRole`（冻结、已删除、已换主） | `kOutcomeUnknown` | 冻结会恢复；收件箱现在分不出「已删除」，见下 |
| 其余 error（库故障、超时、传输失败、服务不可用） | `kOutcomeUnknown` | |

**接线前置：收件箱要先能答出「角色已删除」。** 角色删除之后入箱一律回 `ErrOriginalRole`，和冻结分不开。发给已删角色的赠礼（以及退给已删送礼方的退回）就会永远按未知重投：送礼方的 5 笔额度被占住，灵石永远退不回来。标准做法：收件箱在角色护栏报「已删除、收尾完成、不可恢复」时回一个独立的业务码（例如新增 tip `kPlayerInboxRoleRemoved`，要导表），scene 把它映射成 `kRejectedTargetGone`；冻结和换主仍回 error。只有不可恢复的删除才能映射成终局：删角冷静期里还能恢复的角色如果按终局退款，恢复之后对方手里有礼，送礼方又拿回了钱。

#### 水平扩展

赠礼没有跨节点状态。待投递、待退回在玩家存档里，跟着玩家走。运行期投递表每个 scene 线程各持一份，只装本线程已载入的玩家；谁持有玩家谁投，换节点、重启之后由载入对账接着投。收件箱按玩家分片，幂等键是礼单号。交接之前旧节点发出、还在途的那一次，和新节点载入之后的重投都到了收件箱，也只收一份；交接期间旧节点不可改，不再投，结局也落不了盘，归属围栏还挡住它的存盘。重试挂在主 EventLoop 的 1 秒节拍上（`PlayerAppearanceSystem::Tick` 第 3 段，表空时 O(1)），不开新线程。加减 scene 副本不需要任何协调。

### 2.4 没选的做法

- 经 trade 的托管合同做第三方托管（扣送礼方一条腿、发受赠方一条腿）：恰好一次是现成的，但外观是位图位而不是资产包里的物品，要给合同引擎加新的腿类型；赠礼也不需要合同引擎的撮合、人工处置那一套。
- 由 friend 服务编排、走资产指令通道（预留指令 → scene 扣款 → 终结事务里投递入账）：好处是好友关系就在 friend 本库、不用跨服务核对，角色护栏的挂起全集也自动把在途赠礼算进去；代价是 friend 现在没有资产指令的任何设施（seq 行、租约、重投循环、人工终结工具都要新建）。如果以后赠礼品类扩大、要挡「赠礼在途时过户角色」，改走这一条。
- 保留现状、只把礼单号换成唯一号：解决不了第 2、3 条。
- 投递超时就退款：超时的时候收件箱可能已经收下，退了就是白送。只有收件箱证明自己没收过才退。
- 执行器里当场投退回（改造前的做法）：投递结果被丢弃，没投出去就再也没人补发；执行器契约也不允许执行器发请求。
- 在 `SendCosmeticGift` 里就登记运行期投递表，靠调用方记得等存盘提交再投：一处疏忽就是提交之前投递。只从已提交的快照登记，把这条变成结构上的保证。
- 退回过期时先按新时刻投、之后再落盘：中间进程一退出，就永远卡在内容冲突上（§2.3 第 4 条）。
- 送礼方遇到「已过期」时重新签发，而不是退款：送礼时做的好友关系、已拥有核对都已过时（可能已拉黑、已从别处拿到），退款才是干净的终局。
- 退款时把周次数减回去：周次数限的是送出次数（防刷），退款不改变「送过」这件事。
- 待退回满额时只延后「会产生退回」的那几条：要在改动之前预判授予结果，复杂。满额只会出现在送礼方的收件箱长期不通时，统一延后带金额的入账就够，钱不会丢。

### 2.5 接线还缺的

1. **scene 没有通用的入箱入口。** 收件箱的 `Enqueue` 现在没有给 scene 用的 RPC：要么给 scene 开一个按生产方鉴权的入箱接口，要么由某个 Go 服务代投。三个注入点的生产实现在这之后写，按 §2.3「结局映射」翻译答复。请求号用礼单号，签发时刻用记录里的 `issued_at_ms`。入账和退回发给的不是同一个人，可以共用 scene 生产方。
2. **收件箱补「角色已删除」业务码**（§2.3「结局映射」末段）。不补的话，发给已删角色的赠礼永远退不回来。
3. **撤回（渠道拒付回收）**：策划文档写的赠礼流水表（`player_cosmetic_gift_log`）仓库里没有，也没有任何服务生产撤回消息。接线时要定：谁从一笔被撤销的付款找到要撤回的礼单、流水放在哪个库。另有三处已知问题，接撤回时一起定：
   - **幂等键会撞**：撤回和入账发给同一个受赠方。如果撤回也用 scene 生产方 + 礼单号作请求号，收件箱会判成内容冲突。撤回要另取请求号（新取一个永久 ID，礼单号放进载荷），或者另用一个生产方。
   - 撤回角色形象、而受赠方没有别的已拥有形象可换时，拥有位清了但人还穿着；当前永久形象一律视为已拥有（`player_appearance::IsOwned` 的旧角色兼容），这次撤回实际没有生效。现在打 ERROR `metric=cosmetic_gift_revoke_no_fallback_appearance`，要定回落到哪个默认形象。
   - 撤回换掉了穿戴中的形象时不调 `BroadcastAppearanceChanged`，周围玩家要等重新进入视野才看到；选角目录照常由存盘提交回调同步。

   撤回执行器本身按标的清拥有位，重复执行无害（§2.3 第 5 条）。

### 2.6 归属与测试

- 代码：`cpp/libs/services/scene/player/system/player_appearance.{h,cpp}`（发件箱、送礼入口、三个执行器、生命周期钩子与节拍）、`appearance_rules.h`（上限、超时、退避、过期可信判定）、`cpp/libs/modules/gain_block/gain_block_service.h`（退款不算新增获得）、`proto/common/component/player_comp.proto`（两份记录）。顺带改正了 `go/player_inbox/internal/constants/constants.go` 一句过期注释（它还写着「终态行保留 30 天」，实际上收据是永久的），「已过期」能证明没收过，正依赖这一点。
- 单测 `cpp/tests/bag_test/player_appearance_test.cpp` 的 `CosmeticGiftExactlyOnceTest`，15 个，未运行。原来的 `FriendCosmeticGiftRealDiamondOnlyInboxCreditRaceRefundAndChargebackRevokeM4` 按旧接口写，已删除，它的断言都搬进了下面这些用例：
  - 存盘提交之前不投递：`GiftIsDispatchedOnlyAfterTheSaveCommitsAndIsDeletedOnceAccepted`（退回一侧见 `AlreadyOwnedRefundIs…`）。
  - 结局未知不退款，载入后重发：`UnknownOutcomeNeverRefundsAndTheGiftIsRedeliveredAfterReload`、`DispatchWithoutAnAnswerTimesOutAsUnknownAndTheLateAnswerIsIgnored`、`PendingRecordsWaitWhileTheDispatcherIsNotWired`。
  - 终局拒绝才退，且只退一次：`TerminalRejectionRefundsExactlyOnce`、`TerminalRejectionWhileTheSenderIsFrozenIsRefundedOnceAfterTheFreezeEnds`、`IssueExpiredRefundsOnlyWhenTheGiftWasIssuedLongAgo`。
  - 礼单号跨重启不重复：`GiftOrderIdsComeFromTheIdIssuerAndNeverRepeatAcrossRestart`（含号源不通时在改动之前拒绝）。
  - 已拥有的退回在退回记录落盘之前不投、投递失败后重发：`AlreadyOwnedRefundIsPersistedBeforeItIsDispatchedAndRedeliveredUntilAccepted`、`ExpiredRefundIsReissuedOnlyAfterTheNewIssueTimeIsPersistedAndDroppedWhenTheSenderIsGone`。
  - 其余：`RefusedSendsDeductNothingAndLeaveNoPendingDelivery`、`RejectedGrantIsRefundedButATransientFreezeOnlyDefers`、`PendingRecordsAreBoundedOnBothSides`、`AnswerArrivingAfterThePlayerEntityIsDestroyedIsIgnored`、`RefundAndRevokeExecutorsReportWhatActuallyHappened`。
- 没有自动用例的一环：「收件箱在含结局的存盘提交之后才确认」是 `PlayerInboxSystem` 的既有规矩，有它自己的测试，这里没有再走一遍「拉取 → 执行器 → 记账 → 存盘 → 确认」的整条链。
- **生产接线仍是 TODO（§2.5）**；Java 版对齐记 TODO（`PARITY.md`）。

## 3. Steam DLC 核验：接线时要注意的两点

`go/payment/internal/channel/steam_dlc.go` 目前只是一个核验库，生产没有调用方。接线时：

1. 交易号是 `steam-dlc:<dlc_app_id>:<steam_id>`，一个 Steam 账号一份 DLC 只有一个号，而订单号里另带了 `player_id`。发放的幂等键必须是交易号，不能是订单号，否则同一个 Steam 账号换角色可以各领一次。
2. 退款之后重新购买，交易号与第一次相同。按交易号幂等的话，第二次购买会被当成已发放；撤回与重新发放要像付款修订那样带一个只增的修订号（[payment-recharge.md](payment-recharge.md) §22.5），不能只靠交易号。

## 4. 待办汇总

| 项 | 状态 |
|---|---|
| 帮徽买断在途拦截 | 已改，未编译、未运行 |
| 帮徽扣款到账而帮会已解散：解散时提前截止在途买断，到账的记 orphan、打 ERROR、人工补偿 | 已改（12-05），未编译、未运行 |
| 告警规则 `guild_asset_orphan_total{kind="emblem_unlock"}` 落到部署仓 | TODO（运维） |
| 买断终结之后告诉全帮：后台循环终结时不推、当场到账而回读失败时不推（§1.6） | 已改（12-05），未编译、未运行 |
| 后台终结且没扣成时下单人没有提示（§1.6 已知边界） | TODO（低）：要新推送类型与界面文案 |
| `OnAssetFinalized` 对帮战三种指令走「未知种类」：打 ERROR、不推（§1.6 末） | TODO（帮战模块定该推哪一种） |
| 好友赠礼按 §2.3 改造（礼单号、发件箱、退回、返回值） | 已改（12-05），未生成、未编译、未运行；生产接线仍是 TODO，接线之前要先有 scene 的入箱入口、收件箱的「角色已删除」业务码（§2.5 第 1、2 条） |
| 好友赠礼撤回的流水表与生产者 | TODO，接线时定；撤回的请求号不能与入账相同，撤回形象的回落与广播一起定（§2.5 第 3 条） |
| Steam DLC 幂等键与修订号 | TODO，接线时定 |
| Java 版仓库对齐 | TODO（`PARITY.md`） |
