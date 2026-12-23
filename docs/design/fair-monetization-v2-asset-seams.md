# 公平商业化 V2 的三处扣真实灵石接缝：帮徽买断、好友赠礼、Steam DLC

> 2026-12-04，数据覆写审计 r2 第 5 轮（`fresh-eyes-asset`）查 11-26 之后新落的发、扣资产代码时写下。
> 玩法与定价见 [fair-monetization-expansion-v2.md](../planning/fair-monetization-expansion-v2.md)；本文只讲「一边扣、另一边加」怎样做到恰好一次。
> 状态：帮徽买断三处都已改代码（在途拦截 12-04，解散后扣款到账 12-05、12-07 改成自动原额退回，终结之后告诉全帮 12-05；未编译、未运行）；好友赠礼的 scene 侧已按 §2.3 改成恰好一次，收件箱能答「角色已删除」（都是 12-05；生成物已入库，未编译、未运行），当时生产还没接线，差 §2.5 第 1 条（scene 的入箱入口）；12-07 查出注销会被赠礼卡住、受赠方注销会吞掉欠送礼方的退款，当天改成退款由收件箱事务发件箱产出、赠礼不挡删角（§2.5 第 2 条；未生成、未编译、未运行），同时查出 Battle 结算也会卡住注销，当天另一窗口按同一口径改了（§2.5 第 2 条末尾；未生成、未编译、未运行）；12-21 好友赠礼接上生产：scene 签名直投收件箱、friend 服务核对好友与拉黑、按发行渠道拒收（§6；未生成、未编译、未运行）；同日补上渠道拒付撤回链：收件箱赠礼台账、运维接口 `RevokeCosmeticGifts`、撤回循环，scene 回落形象、广播并寄说明信（§7；未生成、未编译、未运行）；12-22 用 Opus 5.6 Max 独立复核这两批，查出八处、当天改完（§7.12；未生成、未编译、未运行）；同日再从头通读一遍，账没有查出错，补上收到礼物、灵石退回、礼物收回三封通知信（§7.13；未生成、未编译、未运行）；Steam DLC 生产还没接线。§1～§5 是接线之前必须满足的合同，§6 是接线本身，§7 是撤回链。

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

代价与边界（2026-12-07 复核补）：

- 拦的是「本帮的这一枚徽记」，不看是谁下的单：在途那一笔有结局之前，谁来买这一枚都回 `kGuildAssetPending`，交接之后的新帮主也一样；别的徽记照常可买。
- 在途通常只有一次扣款往返。最长要等到这一笔有结局：下单时没有当场到账、帮主随后下线，扣款就挂到他下次上线（离线玩家的 scene 答「不在本节点」，重投循环按玩家停住）。截止（帮会规则 `asset_op_deadline_seconds` = 600 秒）一过，重投只发中止：scene 没见过这一笔就记下拒绝、此后这个序号永远拒绝，所以他上线后这一笔只会落成「没扣」或「之前已扣到」，不会新扣。他一直不上线，就要等 180 天的自动放弃（要有账本证明从未扣到），或者运维用 `assetopfix` 拿账本证据人工终结；这段时间这一枚谁都买不了。
- 接受这个代价：第二笔白扣真实灵石、没有任何退回路径，比一枚徽记暂时买不了严重得多；卡住要求帮主恰好在扣款在途时下线，而且有人工出口。

### 1.3 没选的做法

- 给 guild 表加「在途徽记位」一列，预留时置位、终结时清位：判断更直接，但要改 proto 与生成物、终结路径三处（到账、拒绝、放弃、人工终结）都得记得清位，漏一处徽记就永远买不了。查指令表本身是事实源，不会漏。
- 在终结时发现已解锁就退灵石：退款是又一条跨服务发放，自己也要恰好一次；不如一开始就不让第二笔发出去。
- 只在客户端防重复点击：挡不住重试与换帮主。

### 1.4 买断在途时帮会解散（r2-guild#3；第 1 层 12-05、第 2 层改成自动原额退回 12-07，都未编译、未运行）

**问题**：买断的扣款还在途，帮会被解散（帮主自己解散、交接后新帮主解散、帮主是最后一人时删角收尾的自动解散）。扣款随后到账，终结事务锁不到 guild 行，原来的代码什么都不做：真实灵石已扣，解锁位无处可置，不计指标、不打日志，事后无从查起。指令行里的徽记编号不在位图范围内时同样无声吞掉。

**做法，两层**：

1. **先不让它扣：解散时把本帮在途的买断提前截止。** 解散事务原本就把全体成员的未决捐献截止提前到当前时刻（理由相同：帮会没了，扣到账也记不上），现在把本帮在途的买断并进同一趟（`accelerateDeadlinesOnDisband`）。截止一到，重投循环下一轮改发中止：scene 还没扣的那一笔不再扣，指令按中止终结，玩家一分不少。
   - 候选按帮会找，不按成员找：下单的帮主可能已经交接并退帮，他那一笔仍绑定本帮。
   - 候选集为什么完整：买断的在途行只由持有 guild 行锁的预留事务插入，解散从头到尾持有同一把锁；提交之后 guild 行不在了，再预留一律回「帮会不存在」。
   - 捐献与买断两类候选合成一个列表，按指令号升序走同一趟「主键点锁 → 点改」。一个事务里多行指令的取锁只有一个方向，不分两趟各自升序，不给以后的改动留成环的口子。
   - 离帮、被踢不提前截止买断：买断绑定的是帮会而不是下单的人，帮会还在就照常解锁。
2. **中止没赶上的兜底：同一事务记欠款，自动原额退回**（12-07 起；12-05～07 之间是「记下来、人工补偿」，为什么改见下面「为什么这样选」）。scene 已经把灵石扣到账时中止不掉。终结事务照常把指令终结（在这里报错只会让它永远停在未决、反复重投，灵石也回不来），记 `guild_asset_orphan_total{kind="emblem_unlock", what="guild_gone"}`（编号越界记 `what="emblem_unknown"`），并在**同一事务**里给下单人记一行待退款 `guild_emblem_refund_owed`（主键 = (下单人, 买断指令号)，原扣款包原样存下）。guild 的待入队循环把它转成一条 `GUILD_CREDIT` 退款指令（种类 `GUILD_ASSET_OP_KIND_EMBLEM_REFUND = 9`，交易类型 `TX_GUILD_EMBLEM_REFUND = 64`），资产重投循环把原扣款包退回给下单人。

   同一个指标里捐献那几类只打 INFO、不补偿（帮会二期经济设计的既有决定，[05-economy.md](guild-phase2/05-economy.md) 文首 R5）；买断扣的是真实灵石，买到的东西从来没有生效过，每一次都要退。

   | 步 | 在哪 | 做什么 | 取锁顺序 |
   |---|---|---|---|
   | ① 终结买断 | `go/guild/internal/data/asset_store.go` 的 `terminate` / `applyCounterparty` | 买断 CAS 成已应用 → 对侧账发现帮会不在（或编号越界）→ 记 orphan → 同一事务把没解锁的原因写进指令行（12-22 起，§5.5）、插待退款行（`insertEmblemRefundOwedTx`） | guild 行（锁不到）→ 指令行 → 待退款表（锁序位置 25，全序末尾） |
   | ② 转换 | `go/guild/internal/logic/guild_emblem_refund.go`（挂在 `trial_background.go` 的待入队循环上，默认 10 秒一轮）→ `go/guild/internal/data/emblem_refund_owed.go` 的 `ConvertEmblemRefundOwed` | 事务外向发号器要一个新指令号 → 事务内：锁下单人的护栏副本 → 墓碑就删行放弃、冻结就留着 → 分 seq（未决满 16 条就留着）→ 复核本行还在 → 插退款指令 → 删本行 | 护栏副本 → seq 行 → 指令行 → 待退款表 |
   | ③ 投递 | 资产重投循环（既有，按玩家分片） | 把原扣款包经 `GUILD_CREDIT` 流退回 | — |
   | ④ 终结退款 | `applyCounterparty` 的 `EMBLEM_REFUND` 分支；`OnAssetFinalized` | 到账：没有对侧账，只推下单人 `DELIVERY_DONE`（客户端对「关于自己的」这一类不看帮会就重拉背包，下单人此时多半已不在帮里）；被拒 / 中止 / 放弃：记 `guild_asset_orphan_total{kind="emblem_refund", what="not_delivered"}`，提交后打 ERROR，转人工补偿（见下面的步骤） | 指令行 |

   - **恰好一次**：同一笔买断至多退一次。幂等键是待退款行的主键（买断指令号），不是退款指令号：终结按买断指令号只成功一次（CAS），所以至多插一行；转换在持着下单人的护栏副本之后读到本行还在才插指令，插完同一事务删本行，所以至多转一次。本行的删除者（转换、删角清理）都先持这把护栏副本锁，持锁之后的普通读就是权威的。退款指令号每次尝试现发，没转成就作废（号段只进不退，不影响正确性）。
   - **为什么先记账、后转换（事务性发件箱）**：插指令要先给下单人分 seq（锁 seq 行），终结事务此时已持买断指令行，seq 行在全序里排在指令行之前，反着取会成环；指令号要在事务外向发号器申请，事务里不调 RPC。帮战待入账行（`guild_war_credit_owed`，r2-gw#5 / #6）是同一套写法，这里照抄，只差指令号：那边在结算事务前预发、存在行里；这边终结之前不知道要不要退，由转换现发。
   - **挡住注销与过户**：有待退款行就挡下单人的过户与删角冻结（`role_fence_pending.go`，与帮战待入账行同一口径），退款要先落到付款的这名角色身上。这一条排在「未决资产指令」那一条之后：买断指令离开未决与插待退款行是同一次提交，先查指令再查本行，冻结与终结怎么交错都至少撞上其中一条，不会从两者之间漏过去，所以终结事务不必再锁护栏副本。删角收尾兜底点删（`PurgeRemovedRole`，正常走不到）。
   - **scene 侧**：`asset_op_system.cpp` 的流白名单在 `GUILD_CREDIT` 一行加 `TX_GUILD_EMBLEM_REFUND`（`kAssetOpMaxTxPerStream` 从 5 提到 6，其余各行补一个 `TX_UNKNOWN`）；应用闸门里紧跟 GUILD_DEBIT 的单币种契约，退款包也必须恰好一种货币、不带物品与宠物，否则判坏包拒绝（12-19 起追杀令本金退还 `TX_GUILD_BOUNTY_REFUND` 也过这道校验，§1.7 第 2 条、§5.4 的 F5）；`GainBlockService::CountsAsGain` 把它与拍卖退回、追杀令本金退还一样豁免（退回本人被扣的钱不是新增获得，否则被封禁获取的帮主这笔钱就退不回来）。

   日志（第一、二条是 INFO，第三条是 ERROR）：

   ```text
   [GuildAsset] Player was charged but the purchase has no destination; refund queued kind=emblem_unlock what=guild_gone op_id=<买断指令号> player_id=… guild_id=… ref_id=<徽记编号> status=…
   [GuildEconomy] Owed emblem refund converted purchase_op_id=… refund_op_id=… player_id=… guild_id=… emblem_id=…
   [GuildAsset] Refund was not delivered; manual compensation required kind=emblem_refund what=not_delivered op_id=<退款指令号> player_id=… guild_id=… ref_id=<徽记编号> status=…
   ```

**人工补偿步骤**（只剩「退款指令本身没送到」这一种要人工）：按 ERROR 日志里的 `op_id`（退款指令号）查 `guild_asset_op` 那一行（终态行在保留期 30 天内都在），确认种类是 `EMBLEM_REFUND`、状态是被拒 / 中止 / 放弃；金额就是这一行的 `payload`（原扣款包，灵石 `currency_type = 1`）；经 mail 的管理入口给 `player_id` 发一封带等额灵石附件的定向邮件（系统补偿一律经 mail 投递，[mail-system.md](mail-system.md)），工单写明退款指令号与 `ref_id`（徽记编号）。不要把这条指令改回未决重投：终态不可逆，会与人工补发叠加。同一个退款指令号只补一次：终结按指令号只成功一次，日志也只有一行。付款的角色已删除时无处可补，工单注明即可。

退款为什么几乎不会送不到：退款指令不设截止（退的是玩家自己的钱，离线、背包满都只是等），所以不会中止；scene 对入账的永久拒绝只有坏包与获取封禁两种，包就是 scene 当初接受的扣款包原样，获取封禁已豁免；会被放弃只剩下单人 180 天不上线（落地恢复的自动放弃）。

**告警**（12-07 配上，`deploy/k8s/asset-channel-alerts.yaml` 的 `guild-asset.emblem-refund` 组；三个信号正常都近乎恒为 0）：

- `GuildEmblemRefundNotDelivered`（warning）：`increase(guild_asset_orphan_total{kind="emblem_refund"}[1h]) > 0`，每一次都按上面的步骤人工补发。
- `GuildEmblemRefundOwedStuck`（warning）：待退款行（`guild_asset_emblem_refund_owed_rows`）6 小时没清空：循环没在跑、发号器不可用、写库失败，或下单人的角色在寄售中（合法地等几天，解冻后自动退）。先看 guild 日志「Owed emblem refund round」里的 `still_full` / `frozen` / `failed`。
- `GuildEmblemUnlockChargedWithoutGuild`（info）：`increase(guild_asset_orphan_total{kind="emblem_unlock"}[1d]) > 0`。已经自动退款，只看趋势：持续出现说明第 1 层的提前截止没有生效。

**水平扩展**：两层都在数据库事务里完成：第 1 层靠 guild 行锁排队；第 2 层记账靠买断指令的主键 CAS，转换靠下单人的护栏副本行锁。转换循环在每个 stable 副本上都跑，不选主、不分片、不加分布式锁：多个副本同时转同一行，行锁把它们排成一列，先到的转走，后到的读到行已不在、整笔回滚。副本加减只改变同一行被重复尝试的次数，不改变结论；一轮至多看 500 行，按 `(created_ms, player_id, purchase_op_id)` 键集游标翻页，读到表尾回到表头，排在前面的冻结下单人不会饿死后面的人。退款指令进了资产通道之后，由重投循环按玩家分片投递，与别的指令一样。

**为什么这样选**（12-07 改成自动退款时重写）：

- 第 1 层把绝大多数情形变成「没扣」，不必事后补：截止提前之后重投只发中止，scene 没见过这一笔就记下拒绝、此后这个序号永远拒绝，迟到的同序号扣款也扣不了。它复用解散事务里原有的提前截止，不新增表、状态或跨服务调用。
- 第 2 层只接第 1 层管不到的「scene 已经扣到账」。扣没扣只有 scene 说了算；一旦扣了，钱就要原样回到玩家手里，不能指望有人看到日志。负责人 12-07 定的口径是「查出的问题现在修，按最标准的做法定，数据强一致」：12-05 的人工补偿有三个漏洞（见下面「没选的做法」第一条），自动退款把它们都堵上。
- 自动退款需要的四样东西（入账指令、待退款表、转换循环、锁序位置）全是既有机制的又一个实例，没有新机制：指令走现成的资产通道（收据、重投、按玩家分片、scene 白名单）；待退款表、转换循环、锁序位置、挂起判定照抄帮战待入账行；退款到账的推送复用 `DELIVERY_DONE`（扣了款却没解锁的那一刻，12-22 起另有一条提示，§5.5）。
- 欠款与终结同一次提交：进程在提交之后、打日志之前崩溃，欠款也还在库里，证据不再只剩那条已应用的买断指令。

**代价与边界**（12-07 改成自动退款时重写）：

- 落进窗口的情形没变：「scene 已扣到账、guild 还没终结」这段时间里有人解散（没有故障时只是一次回包加一个终结事务；guild 在 scene 扣款之后、终结之前宕机或回包丢失时，拉长到重投成功为止；下单人在这期间下线，就要等他下次上线）。变的是落进窗口之后的结局：从人工补偿变成自动原额退回。
- 退款可能晚到：下单人的未决指令满 16 条、或角色在寄售 / 过户 / 删角投票中（护栏冻结），这一行就留着，每轮重试，冻结解除后自动退；寄售可能持续几天。退款指令离线时停在离线停放档，上线后退。
- 每次转换现发一个指令号，没转成（仍满、冻结、已被别的副本转走）就作废：冻结几天的下单人每轮（默认 10 秒）废一个号。号段 63 位、按段在本地发，量可以忽略；为省号而在内存里留号或把号预发进行里，都比现在复杂（预发要在终结之前知道要不要退）。
- 混版本滚动：老 scene 的流白名单里没有 `TX_GUILD_EMBLEM_REFUND = 64`，答 UNKNOWN（不记账），这条退款按最大退避反复重排、不终结，并触发 `AssetOpUnknownOutcome`；scene 升级完之后下一次重投就到账。上线前不考虑（游戏未上线，库可以清空）；上线后照交易类型的通用纪律，scene 先于 guild 滚动。
- 退款到账时客户端只收到 `DELIVERY_DONE`、重拉背包，没有单独一句「退款已到账」。下单人在扣款落空的那一刻已经被告知「没能解锁，正在原额退回」（12-22 起，§5.5），到账时看到灵石回来就够了。
- 付款的角色已删除：挂起判定挡着有待退款行的角色进删角冻结，正常走不到；绕过护栏删掉的，转换见到墓碑就删行放弃并打 ERROR，钱随角色作废（与帮战待入账行同一结论）。
- 退款本身送不到（见上面「人工补偿步骤」）仍要人工，正常路径走不到。

**没选的做法**：

- **记下来、人工补偿（12-05～07 的做法）**：三个漏洞：要有人看到告警或日志才补，晚补、漏补都是玩家的真实损失；计数与 ERROR 日志都在提交之后才发，进程恰好在提交与打日志之间退出，证据只剩那条已应用的买断指令（终态行只保留 30 天，`AssetOp.TerminalRetentionDays`），而且「已应用的买断关联不到帮会行」分不出是这种情形还是正常到账、日后才解散；告警规则当时也没有部署。
- **经邮件退款**：系统附件邮件要走活动导入加封签（[mail-system.md](mail-system.md)），个人邮件只能带文字；邮件自己的恰好一次也要另做。资产通道本来就是「一边扣、另一边加」恰好一次的通道，退款走它，收据、重投、分片、scene 白名单全是现成的。
- **在终结事务里直接插退款指令**：要先锁 seq 行分 seq，终结事务已持指令行，反序成环；指令号要调发号器（RPC），事务里不调 RPC。
- **复用帮战待入账表 `guild_war_credit_owed`**：名字会误导（这不是帮战入账）；它的指令号是结算前预发、存在行里的，买断终结之前不知道要不要退，预发等于给每一笔买断都多发一个号；按种类区分的分支会让两边的转换都变复杂。单独一张表、照抄同一套写法，读起来最直接。
- **终结事务里先锁下单人的护栏副本**：护栏副本是全序的第一把锁，要锁就得让所有终结者都改取锁顺序；挂起判定「先查未决指令、再查待退款行」的顺序已经让冻结不可能从两者之间漏过去，不需要这把锁。
- **退款到账时另推一种「买断退款已到账」**：扣款落空的那一刻已经告诉过他会原额退回（§5.5），到账再说一遍没有新信息。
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
- 12-07 复核补：`economy_repo_test.go` 的 `TestEconomyCandidateReadsTakeNoLocks` 把预留时的在途检查 `sqlPendingEmblemUnlock` 也钉成普通读（理由见 §1.2「不对指令行加锁读」），原先只有注释说明，谁补一个 `FOR UPDATE` 都不会红。
- 12-07 自动原额退回（§1.4 第 2 层；未生成、未编译、未运行）：
  - 协议：`proto/guild/guild_db.proto`（`GUILD_ASSET_OP_KIND_EMBLEM_REFUND = 9`；新表 `GuildEmblemRefundOwedRecord` → `guild_emblem_refund_owed`，锁序位置 25）、`proto/common/rollback/transaction_log.proto`（`TX_GUILD_EMBLEM_REFUND = 64`）。客户端可见的协议没有变（`GuildChangeKind` 不加值），客户端不用改。
  - scene：`cpp/libs/services/scene/player/system/asset_op_system.cpp`（流白名单、退款包单币种契约）、`cpp/libs/modules/gain_block/gain_block_service.h`（获取封禁豁免）。
  - guild 数据层：新文件 `go/guild/internal/data/emblem_refund_owed.go`；`asset_store.go`（不可变列多读 `payload`；`emblemRefundOwed` 标记与同一事务插行；`EMBLEM_REFUND` 的对侧账分支；`compensationOwed` 改指「退款没送到」；日志与指标说明）、`tables.go`（登记位置 25）、`role_fence_pending.go`（挂起判定）、`role_fence_purge.go`（删角兜底点删）。
  - guild 逻辑层：新文件 `go/guild/internal/logic/guild_emblem_refund.go`（转换循环、积压 gauge）、`trial_background.go`（挂进待入队循环）、`economy_logic.go`（`OnAssetFinalized` 加分支）、`push.go`（摘要域：与帮战入账同理只有活动页，它在本人 `GUILD_CREDIT` 流上，终结为被拒同样挪动活动页的被拒扫描窗口）。
  - 告警：`deploy/k8s/asset-channel-alerts.yaml` 新组 `guild-asset.emblem-refund`（三条，见 §1.4）。
  - 测试（都未运行）：
    - C++ `cpp/tests/currency_test/asset_op_system_test.cpp` 的 `EmblemRefundIgnoresGainBlockAndCarriesOnlyOneCurrency`（封禁获取时照样到账；带物品的退款包判坏包、余额不动）。
    - 真库 `guild_emblem_repo_test.go` 的 `TestFinalizeEmblemUnlock_ChargedAfterGuildDisbanded` 扩成全链路：终结同一事务记一行、原包原样；重放不记第二行；转换插恰好一条退款指令（`GUILD_CREDIT`、未决、立刻可领、不设截止）并删行；拿旧行再转回 `EmblemRefundGone`、不插第二条、seq 不前进；退款到账不计 orphan。
    - 不连库：`TestApplyCounterparty_EmblemUnlockWithNowhereToLand` 的期望改成 `emblemRefundOwed`；新 `TestApplyCounterparty_EmblemRefund`（到账与部分到账不记；被拒、中止、放弃记 `emblem_refund/not_delivered` 并标人工补偿）。
    - 逻辑层：`economy_logic_test.go`（推送种类、同步投递不推、新 `TestOnAssetFinalizedEmblemRefundNotDeliveredDoesNotPush`）、`sync_digest_test.go`（摘要域两处）；端到端新文件 `guild_emblem_refund_flow_test.go` 的 `TestEconomyFlowEmblemRefundOwedIsRefundedOnce`（真库加替身 scene：转换 → 投递 → 只推下单人一次 → 再跑一轮什么都不做）。
    - 跟着改的：`asset_tables_shape_test.go`（新表的主键与索引）、`economy_repo_test.go`（翻页读与复核读必须是普通读）、`role_fence_tidb_test.go`（有待退款行就挡过户与删角冻结）、两份删表清单（`guild_repo_test.go`、`economy_flow_integration_test.go`）。
  - Java 版：TODO，未做（负责人 12-07 定「java 留到 todo」；对账本是 Java 仓的 `PARITY.md`）。

### 1.6 买断终结之后告诉谁（2026-12-05 已改，12-07 补下单人的「没扣成」提示；编译和单测没有运行记录）

**问题**（不是数据问题，是提示缺口）：买断到账改的是帮会的徽记，全帮每个人看到的帮会信息都跟着变。原来「告诉全帮」写在下单接口里：同步投递回来、回读指令状态是已应用，才推送并给全帮的同步摘要加一。有两条路会漏：

1. 下单那一刻没有当场到账（scene 不可达、同步预算不够、玩家当时扣不了），指令留给后台重投循环。循环终结时走的是资产指令的统一回调 `OnAssetFinalized`，它不认识买断这一种，只打一行「unknown kind」的 ERROR。帮会成员收不到「帮徽变了」；下单人的界面停在「处理中」，要等他因为别的原因重拉帮会信息。
2. 当场到账了，但下单接口回读指令状态失败，或请求已经被取消（客户端断线）。帮徽其实已经换了，全帮没有人被告知。

**做法**：全帮的推送与摘要从下单接口挪到指令终结的提交后回调，两条路共用一处（`afterEmblemUnlockFinalized` → `fanOutEmblemChanged`）。帮会二期经济本来的约定就是「资产终结的提示只有 `OnAssetFinalized` 一个出口」（[landing-recovery-sync-digest.md](landing-recovery-sync-digest.md) §3.3 表第 8 行），买断当初没有照这条做。

| 结局 | 哪条路终结 | 摘要（落地后的提示） | 推送（在线时的提示） |
|---|---|---|---|
| 到账 | 下单时当场 | 全帮的帮会域，含下单人 | 全帮，不含下单人（他手上有回包） |
| 到账 | 后台循环 | 全帮的帮会域，含下单人 | 全帮，含下单人（他在等结局） |
| 到账，但徽记没置上（帮会已解散，或徽记编号无效） | 下单时当场 | 只有下单人 | 不推：回包里 `APPLIED` 带着没解锁的原因（12-22 起，§5.5） |
| 到账，但徽记没置上（同上） | 后台循环 | 只有下单人 | 只推下单人 `EMBLEM_UNLOCK_REFUNDING`（12-22 补，§5.5）。帮会没有变，不告诉全帮（§5.4）。两条路的灵石都走 §1.4 的自动原额退回，退款到账再推下单人 `DELIVERY_DONE` |
| 没扣成（拒绝、中止、放弃） | 下单时当场 | 只有下单人 | 不推：结局在回包里（拒绝还带着原因） |
| 没扣成（拒绝、中止、放弃） | 后台循环 | 只有下单人 | 只推下单人 `EMBLEM_UNLOCK_NOT_CHARGED`（12-07 补） |
| 只扣到一部分 | 任一 | 只有下单人 | 不推：「没扣成」对它不成立，徽记不解锁，assetop 记 ERROR、转人工补偿。扣款包只有真实灵石一种货币，scene 正常路径走不到（扣不成时没有改动、回 RETRY），只可能来自人工终结，这一行是防御 |

- 收件人取终结之后的成员，不用下单那一刻的名单：后台循环可能在下单之后很久才终结，期间有人进出。下单人那时已经不在帮里的，不在收件人里。
- 没扣成不推 `EMBLEM_CHANGED`：客户端收到这种推送会提示「帮徽已更换」，对一笔没成的买断是错的。后台终结的那一笔改推单独一类 `EMBLEM_UNLOCK_NOT_CHARGED`，只给下单人，见下面「已知边界」。
- 下单人自己的摘要域从「未知种类，三个域全加」收成只有帮会域：终结不改捐献页、商店页与活动页的拉取结果。
- 读帮会成员失败只记日志：推送与摘要都是提示，事实源是库里的帮会行，成员下次打开帮会界面时的拉取兜底；回调跑在提交之后，不能把一次已提交的终结报成失败。
- 徽记编号越界的坏行（预留时已校验，正常不会有）到账时不扇出（2026-12-19 修订；此前照样扇出一次，全帮收到一条不属实的「帮徽已更换」）。徽记有没有置上由数据层在终结事务里定，随 `FinalizedOp.EmblemRefundOwed` 带给回调，回调不再靠重读帮会去猜，见 §5.4。

**水平扩展**：指令在哪个 guild 副本上终结，就在哪个副本上发；读成员走既有的帮会缓存，摘要写核心 Redis（每人一个键），推送走既有通道。副本之间不需要协调。

**没选的做法**：

- 只给后台循环那条路补一个分支，下单接口里原来那段不动：两处各管一条路，上面第 2 种漏法还在，以后改收件人口径也要改两处。
- 在终结事务里把成员名单读出来带给回调：为一个提示在持锁期间多读一次全帮成员，不值。
- 没扣成时也推同一种提示让下单人重拉：客户端会显示「帮徽已更换」。

**下单人的「没扣成」提示（2026-12-07 已补）**：原先后台终结而且没扣成（余额不足被拒、超时中止、长期不在线被放弃）时，下单人没有任何提示：他最后看到的是回包里的「正在结算」，重拉帮会信息只能看到徽记还锁着，看不出这一笔已经了结、灵石没扣、可以重新买。现在只给他推 `GUILD_CHANGE_KIND_EMBLEM_UNLOCK_NOT_CHARGED = 17`（`target` = 下单人，`actor` = 0）。客户端（`GuildClient.HandleGuildChanged`）只看 `target` 是不是自己，状态栏写「帮会徽记买断未成交，灵石未扣除，可重新买断。」，**不排帮会重拉**：帮会快照一点没变，重拉只会用「帮会信息已更新」把这句盖掉；也不借被请离 / 解散专用的 `_pendingNotice`。当场终结的不推（结局在回包里）；只扣到一部分的不推（见上表）。

客户端顺带补了两处背包重拉：当场到账的买断回包（`UnlockGuildEmblem` 收到 `APPLIED`）与后台到账时 `target` 是自己的 `EMBLEM_CHANGED`，都触发 `AssetsChanged` 重拉背包（灵石少了，scene 没有余额推送）。

**改动与测试**：`go/guild/internal/logic/guild_emblem_logic.go`（两个新函数；下单接口去掉原来那段；12-07 没扣成分支推 17）、`economy_logic.go`（`OnAssetFinalized` 加分支）、`push.go`（`assetFinalizedSyncDomains` 加一种、`changeKindLabel` 加 `emblem_unlock_not_charged`）。不连库的单测 `guild_emblem_logic_test.go`：`TestFanOutEmblemChanged_*` 四个（后台终结全帮都推、当场到账不推下单人、下单人已离帮、帮会已解散），`TestOnAssetFinalizedEmblemUnlock_NotChargedTellsOnlyTheBuyer`（后台终结只推下单人、同步投递不推）、`..._PartialChargeIsLeftToManualCompensation`（只扣到一部分不推）、`..._AppliedWithoutRepoDoesNotPanic`；`sync_digest_test.go` 的 `TestAssetFinalizedSyncDomains` 加一行。客户端 EditMode：`GuildUiTests` 的 `EmblemUnlockNotChargedPushTellsTheBuyerWithoutRefreshingTheGuild`、`BackgroundEmblemUnlockReloadsOnlyTheBuyersBag`。「当场到账后同帮在线成员收到推送」要读库，没有自动用例，交 Gemini 冒烟时看。

**12-19 补**（§5.4 的 F6）：`go/guild/internal/data/asset_store.go`（`FinalizedOp.EmblemRefundOwed`）、`guild_emblem_logic.go`（到账但徽记没置上时直接返回）。用例：不连库的 `TestOnAssetFinalizedEmblemUnlock_ChargedButNotPlacedTellsNoOne`（12-22 改名为 `..._ChargedButNotPlacedTellsOnlyTheBuyer`），真库的 `TestFinalizeEmblemUnlock_ChargedAfterGuildDisbanded` 加两段断言。

**12-22 补**（§5.5 的 F7）：灵石扣了但徽记没解锁时，回包带原因，后台终结的只推下单人 `EMBLEM_UNLOCK_REFUNDING`（21）。

顺带看到的帮战三种指令（`WAR_REWARD`、`BOUNTY_PAYOUT`、`BOUNTY_ESCROW`）在 `OnAssetFinalized` 里同样没有分支，12-05～07 已一并补齐，见 §1.7。

### 1.7 顺带补齐：帮战三种指令的终结（2026-12-05～07 已改；17～19 的生成物已随 `680740dda` 入库，12-07 追加的部分未生成；编译和单测都没有运行记录）

完整的分析、取舍与没选的做法写在帮会经济设计 [guild-phase2/05-economy.md](guild-phase2/05-economy.md) §5.30.1 与帮战计划 [guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md) 末节「帮战资产指令终结之后的提示（2026-12-05～07）」，这里只列和资产通道直接相关的三条：

1. **追杀令托管只扣到一部分时追杀令作废。** `applyCounterparty` 原先对所有种类的 `APPLIED_PARTIAL` 一律跳过对侧账。托管的对侧不是账，是追杀令自己的状态：跳过的话追杀令永远停在「扣款确认中」，到期收尾与保留期清理都不认这个状态，它还会在 24 小时内占着这个目标「同时只许一张」的名额。现在托管是唯一的例外：`APPLIED_PARTIAL` 与被拒、中止、放弃一样把追杀令改成「扣款未成」（`ESCROW_FAILED`，`resolved_at_ms` = 终结时刻）；已经扣到的那部分与其他部分扣款一样由 assetop 记 ERROR、转人工补偿，这里不退（单币种扣款按 scene 的实现不会只扣一部分，实际只可能来自人工终结）。真库用例 `war_repo_test.go` 的 `TestPostBountyEscrowFinalizeSettlesTheBounty`。
2. **追杀令本金退还发布人改用单独的交易类型 `TX_GUILD_BOUNTY_REFUND = 63`，不判获取封禁。** 到期原路退回与撕单退发布人的那一半，原先复用领赏的 `TX_GUILD_BOUNTY_PAYOUT`，而它算新增获得：发布人被封禁获取银两时，scene 把这笔退款记成终局拒绝（`kAssetBlocked`），对侧账只做 CAS，本金就此消失。拍卖退回（`TX_AUCTION_RETURN`）、江湖战书退费（`TX_JIANGHU_DUEL_REFUND`）、赠礼退回（`TX_COSMETIC_GIFT_REFUND`）早已按「退回本人托管的资产不是新增获得」豁免，这里照同一口径：`GainBlockService::CountsAsGain` 加上它，scene 资产通道只在 `GUILD_CREDIT` 流放行它（`kAssetOpMaxTxPerStream` 从 4 提到 5，其余各行补一个 `TX_UNKNOWN`），这条流的调用方只有 guild 服务，guild 只给追杀令发布人、按托管额插这种指令（`war_repo.go` 的 `bountyTransferOps` 与 `ExpireBounty`）。领赏（给猎手、撕单给目标的那一半）仍是 `TX_GUILD_BOUNTY_PAYOUT`，照常判封禁。**2026-12-19 起 scene 另校验本金退还的包恰好一条货币、不带物品与宝宝**（与帮徽退款同一道包校验）：不判获取封禁的交易只许退回本人付出过的那一种货币；guild 的两处都只装银两，合法的包不受影响，分析见 §5.4 的 F5，C++ 单测 `BountyRefundCarryingAnItemIsRejectedAsAnInvalidBundle`。C++ 单测 `asset_op_system_test.cpp` 的 `BountyRefundOfOwnEscrowIgnoresCurrencyGainBlock`；Go 真库用例按交易类型分别断言领赏与退款（`warOpSilver` 多一个参数）。上线前不考虑存量行：游戏未上线，库可以清空；已经插下去的行按行上存的 `tx_type` 重投，不会和收据摘要对不上。
3. **帮战入账没有全部到账时告诉收款人。** 兑换、活动奖励被拒时，客户端重拉的商店页 / 活动页会列出结局与原因；帮战没有这样的页，只推 `DELIVERY_DONE` 的话玩家重拉背包什么也没多，不知道这笔没到。所以帮战两种入账按结局细分：全部到账推 `DELIVERY_DONE`，被拒 / 中止 / 放弃 / 只到一部分推新类型 `GUILD_CHANGE_KIND_WAR_CREDIT_NOT_DELIVERED = 20`，只给收款人，只在他手上没有回包时发。仍会被拒的只剩新增获得撞上获取封禁（按规则作废）与余额溢出、物品配置缺失这类坏数据（scene 打 ERROR，人工处理）。

## 2. 好友赠礼：接线之前必须满足的恰好一次合同

### 2.1 现状

> 2026-12-21 修订：本节写的是接线之前的状态。两个注入点已接上生产实现，入账由 scene 签名直投收件箱，好友核对问 friend 服务，送礼分成「先受理、后推结果」两段（§6）。撤回的生产者同日另行补上（§7）。

`PlayerAppearanceSystem::SendCosmeticGift` 依赖两个注入点：好友关系核对（`giftSocialCheck`）、赠礼入账投递（`giftCreditDispatch`）。**两个注入点只有单测赋值，生产没有接线**：生产里送礼 RPC 在任何改动之前回「服务不可用」，一分灵石都不扣；受赠方的三个收件箱执行器（入账、退回、撤回）已注册，但没有任何生产者投入账和撤回消息；退回消息只由收件箱自己的退款循环产出（§2.3 第 4 条），没有被拒的到账就没有退款。原来的第三个注入点「退回投递」（`giftRefundDispatch`）已于 2026-12-07 随退款改由收件箱产出删掉。功能没开，没有存量风险。

2026-12-04 审计查到下面四处问题；2026-12-05 已按 §2.3 把 scene 这一侧改成恰好一次（见 §2.3「落地」）。同日收件箱补了「角色已删除」的终局答复，删角收尾改成保留去标识的收据（§2.3「结局映射」）。12-05 的改动与生成物已随 `680740dda` 入库，编译和单测都没有运行记录。2026-12-07 又查出赠礼会卡住注销、受赠方注销会吞掉欠送礼方的退款，当天改成退款由收件箱的事务发件箱产出、赠礼不挡删角（§2.3 第 4 条、§2.5 第 2 条），这部分未生成、未编译、未运行。接线就是给两个注入点赋生产实现、按 §2.3「结局映射」翻译收件箱的答复；接线之前还要先做完 §2.5 第 1 条。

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
4. **退回由收件箱产出（事务发件箱）。** 受赠方执行器发现已拥有、授予不了时只回拒收，不碰存档。收件箱把这条到账确认为拒收的同一个事务里，往本库的退款发件表写一行；后台循环把它投进送礼方的收件箱，请求号是礼单号，幂等，重试到有终局才删行。退款义务和「到账被拒」在同一次提交里落库，不依赖任何一方的存档还在。（12-05 的做法是在受赠方存档里记待退回、由受赠方载入时投，12-07 改掉，原因见 §2.5 第 2 条。）
5. 所有返回值都要判，失败即保留记录等重试。

#### 落地（2026-12-05 scene 一侧；2026-12-07 退款改由收件箱产出，12-07 部分未生成、未编译、未运行）

**送礼方的待投递记录在玩家存档里**（`proto/common/component/player_comp.proto`，字段号只追加）：

- 送礼方 `PlayerProfileComp.cosmetic_gift_pending_deliveries = 24`：`CosmeticGiftPendingDelivery{gift_order_id, target_player_id, target_kind, target_id_u32, target_id_str, paid_diamond, sender_name, issued_at_ms}`。
- 受赠方的待退回（字段 25 `cosmetic_gift_pending_refunds`，类型 `CosmeticGiftPendingRefund`、`CosmeticGiftRefundReason`）2026-12-07 撤掉：`reserved 25` 和字段名，字段号永不复用。存档结构账本由 Gemini 跑 proto-gen 时记一笔 `retired=PlayerProfileComp#25`，载入时退役字段的字节原样带着，不当成版本不符（`IsRetiredField`）。不做数据迁移：项目没上线、数据可清空（负责人 12-07），而且赠礼投递在生产从没接线，字段 25 在任何库里都不会非空。
- 投递载荷每次都由记录逐字段重建，签发时刻也存在记录里：同一张礼单每次重投的字节相同。收件箱的内容摘要是「类型 ‖ 签发时刻 ‖ 载荷」，摘要不变，重投就判成 DUPLICATE。

**第 1 条，礼单号**：`AllocateGiftOrderId` 从发号器 `GuidKind::kTxLog` 号段取号。邮件发件箱的请求号也用这个号源，礼单号就是这笔赠礼的流水号。取不到号就在任何改动之前回「服务不可用」，没有回退号源。请求账本记下礼单号，同一 `client_request_id` 重放时读回同一个号。

**第 2 条，先落盘后投递**：`SendCosmeticGift` 在同一帧里扣灵石、周计数加一、追加待投递记录、记请求账本、请求存盘，不往外发。**运行期投递表（`tlsGiftOutboxes`）只从已提交的数据登记**：`OnPlayerLoaded` 用刚从存档读出的组件，`OnSaveCommitted` 用提交回调带回的快照，都调 `AdoptCommittedGiftRecords`。没登记的记录谁也投不了，所以「提交之前不投」是结构上的保证，不靠调用方记得。投递之前还要核对一次：存档现值的签发时刻必须等于登记时已落盘的签发时刻。对方收下以后删记录、请求存盘（原因 `cosmetic_gift_delivered`）。

**第 3 条，结局未知不退款**：投递注入点通过回调报四种结局（`GiftDispatchOutcome`）：`kAccepted`、`kRejectedTargetGone`、`kRejectedIssueExpired`、`kOutcomeUnknown`。比任务要求的「收下 / 终局拒绝 / 未知」多拆了一种终局，因为退回那一侧要分清「送礼方已不存在（删记录）」和「这一次签发过期（重新签发）」。

- 结局未知：不退、不删，按退避重投（2s、4s、8s、16s、32s，之后 60s 封顶），不设次数上限。
- 在途 30 秒没有回调：按未知处理并排重投。每次投递带一个只增的投递编号，迟到的回调编号对不上，作废。
- 终局拒绝：原数退回真实灵石（`TX_COSMETIC_GIFT_REFUND`），与删记录在同一帧，请求存盘（`cosmetic_gift_undeliverable_refunded`）。退不进去（冻结、余额溢出）就不删记录，重投后对方回同一个终局时再退。周次数不减回，它限的是「送出过几次」。
- 「已过期」只在本节点的钟也认为签发已满 7 天加 1 小时余量时才采信（`IsCosmeticGiftIssueExpiryPlausible`，`kCosmeticGiftIssueExpiryMinAgeMs`），没到就按未知重投。2026-12-18 复核改，之前的门槛是「满 24 小时」，只防得了映射写错。
  - 「已过期」能当终局，靠的是「这个签发时刻从此永远在窗外」。这句话只在同一口钟上成立，而收件箱各副本的钟有偏差。
  - 出事的情形：礼单一直投不进（受赠方挂牌冻结、赠礼域满），拖到签发时刻正好落在 7 天边界上。钟快的副本答过期，送礼方退款；同一张礼单另一次还在途的投递（30 秒没回调就重投，前一次并没有撤回）落到钟慢的副本上，被当成窗内收下。受赠方到账，送礼方又拿回了灵石。
  - 等本节点的钟过了签发窗再加 1 小时才采信：要出同样的事，得副本之间的钟差出 1 小时，或一次投递在途 1 小时。收件箱自己只容忍签发时刻超前 5 分钟，一次投递 30 秒超时。
  - 这一小时里收件箱照旧回过期，送礼方按未知每 60 秒重投一次，到点才退。
  - 签发窗（收件箱的 `IssuedAtMaxPast`）和这个常量跨语言各写一份，两处注释互相指着，改一处要改另一处。
  - 收件箱的退款循环换签发时刻不用等：它重投的是同一个请求号，最多入箱一次，窗口边界上撞车的结果是下一轮得到同号冲突、删行并告警，钱不多退。
  - scene 时钟比收件箱快 5 分钟以上时收件箱也会回过期，这时同样按未知重投，等两边时钟对上。
- 落结局要改存档。玩家此刻不可改（冻结、交接、退出中、没有归属围栏）时一个字都不动，退避后重投，对方按礼单号回同一个结局；不可改期间到点也不发。交接走了的由下一个持有者载入时接着投。
- 回调只带值身份（玩家号、礼单号、投递编号），回来时重新按号查表、查存档。实体已销毁、记录已不在、编号对不上，都作废（AGENTS §11.7）。
- 投递接口不带时刻，回调就按真实时钟（`TimeSystem::NowMillisecondsUTC`）判过期、排重投。

**第 4 条，退回由收件箱产出（2026-12-07 改）**：

- **执行器只回拒收。** 入账执行器 `ApplyCosmeticGiftCredit` 发现受赠方已拥有，或者标的确定授予不了（例如配置里没有这一项），回 `kRejected{tip}`，存档一个字不动：已拥有回 `kCosmeticGiftTargetAlreadyOwned`（33022），授予被拒回授予函数的 tip，载荷坏回 `kPlayerInboxPayloadInvalid`。C++ 消费方把 tip 写进确认的 `reason`。受赠方不可改（冻结、交接、退出中）或实体不在时回 `kDefer`，两道闸都在任何改动之前（执行器契约：回 `kDefer` 不能留半截改动）；否则授予函数回的提示码会被当成终局拒收、白退一次，而这名玩家解冻之后本来收得下这份礼。
- **确认的事务里记欠款。** 收件箱 `Ack` 把到账条目终结成 REJECTED（拒收），或者作废指令下跳过成 VOIDED 时，同一个事务调 `giftRefundOwedTx`，往退款发件表 `player_inbox_gift_refund` 写一行。SETTLED_UNKNOWN 不记：消费方说不清授予过没有，结局未知不退款（第 3 条）。退款原因：拒收原因是 33022 记 `recipient_already_owned`，其余记 `recipient_grant_rejected`，删角收尾记 `recipient_removed`。没付灵石的赠礼不记。载荷解不开、身份不全说明库里的行坏了，回错误让整个确认回滚、下一次再确认：宁可重试，也不能把到账终结了却没记退款。
- **表结构。** 主键 `(shard, sender_player_id, gift_id)`，`shard` 按送礼方算（和条目表同一个 `RowShard`）；另有受赠方、退款额、原因、签发时刻、`next_attempt_ms`、`attempts`、`created_ms`；索引 `(shard, next_attempt_ms)` 供到期扫描。同一礼单号只记一行（`INSERT IGNORE`），撞上说明这张礼单记过，按已记处理并打 ERROR。
- **退款循环。** 维护领导者上的 `player_inbox.gift_refund_relay`，挂在提醒节拍（`NotifyInterval`）上，一轮扫 64 个分片、每片按到期先后最多 100 行，逐行把退款入送礼方的收件箱：生产方 `INBOX_GIFT_REFUND`（4），请求号 = 礼单号，签发时刻 = 行里的签发时刻，载荷由行逐字段确定性序列化，同一行每次投的字节相同。处置由纯函数 `decideGiftRefundRelay` 定（单测 `TestDecideGiftRefundRelay`），见下表；退避 2 秒起翻倍、5 分钟封顶，不设次数上限：欠的钱不能放弃。

| 入箱结局 | 处置 | `gift_refund_relay_total{result}` |
|---|---|---|
| 新建 | 删行 | `delivered` |
| DUPLICATE（同号同摘要） | 删行 | `duplicate` |
| `ErrRoleRemoved`（送礼方已删角） | 删行，无人可退 | `sender_removed` |
| `ErrIdempotencyConflict`（同号不同内容） | 删行并打 ERROR：送礼方已经收过这张礼单的一份退款，再投只会冲突；只可能是缺陷，人工核对两边记录 | `conflict` |
| `ErrIssuedOutOfWindow`，且签发早于 now − 7 天 | 先把行的签发时刻改成现在，下一轮按新时刻投 | `reissued` |
| `ErrFull`（送礼方赠礼域满） | 退避重试 | `full` |
| error 链含 `ErrOriginalRole`（送礼方冻结：过户、删角准备在途） | 退避重试 | `role_unverified` |
| 其余 error（库故障、超时） | 退避重试 | `error` |
| 其余业务码（类型没开、载荷不过、玩家不存在、签发时刻在未来） | 退避重试并打 ERROR：先查 `PlayerInbox.EnqueueTypes` 有没有开 `COSMETIC_GIFT_REFUND`，再查两边时钟 | `rejected` |

- **为什么恰好一次。** 送礼方收件箱按（玩家, 生产方, 请求号）的收据是永久的，判重又排在时间窗之前：同一张礼单的退款投几次都只入箱一次，scene 再按收件箱 seq 只执行一次。投递和落定是两步，落定失败或进程在两步之间退出时行原样留着，下一轮重投得 DUPLICATE 再删。换签发时刻只在「过了时间窗」时做：这个答复证明送礼方没有这张礼单的收据，而旧时刻从此永远在窗外，不会再有按旧时刻的投递进得去，所以换了不会多退。先落新时刻、下一轮才按新时刻投：反过来的话，进程在两步之间退出，对方已按新时刻收下、行里还是旧时刻，旧时刻永远在窗外，这一行就再也删不掉。
- **换届与并发。** 三种落定写都以读出时的 `issued_at_ms` 作条件，推迟另带读出时的 `next_attempt_ms`：换届前后新旧领导者同时处理同一行，只有一方的写生效，另一方影响 0 行；两边都投了，收件箱也只收一份。
- **删角收尾。** `RolePurge` 在墓碑之后（不可逆）先删他的流行，再调 `voidOpenItemsOfRemovedRole`（同一函数也作废 Battle 结算域，§2.5 第 2 条末尾）：受赠方赠礼域里还在 PENDING 的条目改 VOIDED、`finalized_by = ROLE_REMOVAL`（新终结者，3）；其中的到账同一事务记退款（`recipient_removed`），退给他本人、还没终结的退款条目随账号作废，还没执行的撤回（12-21 起也在赠礼域，§7.6）同样作废、不退款。这一步排在去标识之前，要读载荷算款；重复收尾时条目已是终态，不会再记。欠他的退款发件行（他是送礼方）不在这里删，退款循环投过去得 `ErrRoleRemoved` 删行。
- **挂起判定（`RolePending`）。** 删角（删角令牌，含申请注销时的试探）不看赠礼域里还在 PENDING 的条目（判据 `removalVoidedItemSQL` 与收尾作废同一份，NULL、未知状态照旧挡），也不看欠他的退款行，理由见 §2.5 第 2 条。其余冻结（过户、维护）照旧看全部未终结条目，另外看欠这名玩家的退款行（blocker `player_inbox_gift_refund`）：换主之后才到的退款会落进新主人手里，而灵石是原主人付的。过户时还在途的到账不挡（新礼单入箱不核过户，§2.3「结局映射」的「受赠方过户」），之后被拒产生的退款跟着角色走、到新主人手里：要挡就得跨分片按送礼方查别人收件箱里的到账，代价不值，同 §2.4 第 2 条的取舍。
- **锁序。** 副本 → 流行 → 条目 → 退款发件行。终结到账的事务里退款行排在最后（插入）；退款循环的删改是单语句自动提交，不和别的行锁同持；入箱走送礼方自己的事务，不持退款行锁；加锁读它的只有送礼方的冻结准备，手里只有送礼方自己的行。不会和本库别的事务成环，逐个事务的取锁表见[收件箱](player-inbox-service.md) §10。
- 送礼方执行退回消息：`kAssetFrozen` 回 `kDefer`，因为冻结会自己消失，记成终局拒绝的话这笔灵石就回不来了。其余失败只剩坏数据（缺货币组件、余额溢出），回 `kRejected` 并打 ERROR，人工核对。**`TX_COSMETIC_GIFT_REFUND` 加进了 `GainBlockService::CountsAsGain` 的豁免**：退的是本人付出的灵石，与 `TX_AUCTION_RETURN`、`TX_JIANGHU_DUEL_REFUND` 同一口径。它只由 scene 内部调用，不在资产通道任何一条流的允许表里，别的服务借不到这个豁免。

**第 5 条，返回值都判**：上面每一处发号、扣款、入账、授予的返回值都判了。撤回执行器原来不看任何返回值，一律回「已应用」，现在分三种：找不到标的的拥有位（主键不认识、期次号为 0、新加的标的种类漏了分支）回 `kRejected{kCosmeticGiftInvalidTarget}` 并打 ERROR，不谎报已收回；拥有位认识而本来就没置上，是幂等的空操作，照常回已应用；手记典藏缺持久组件回 `kDefer`。

**上限**：送礼方待投递满 5 笔（`kCosmeticGiftMaxPendingDeliveries`，等于周上限）就不收新单，在扣款之前回「服务不可用」。收件箱长时间不通时，不会越扣越多。受赠方原来的「待退回满 32 笔先延后入账」随待退回一起撤掉（`kCosmeticGiftMaxPendingRefunds` 已删），受赠方这边没有上限要守；退款发件表一张礼单最多一行，行数不超过被拒的到账数。

#### 结局映射

接线时，投递注入点按这张表把收件箱的答复翻译成四种结局。收件箱 `Store.Enqueue`（`go/player_inbox/internal/inbox/store_enqueue.go`）的判定次序是：字段与载荷校验 → 玩家存在（`PlayerExists` 查 data_service 的 `player_route` 有没有归属）→ 锁原角色（冻结回 error `ErrOriginalRole`；已删除先按唯一键查收据，收过照常回 DUPLICATE 或冲突，没收过回 `kPlayerInboxRoleRemoved`；过户不拦赠礼的入箱，见表后「受赠方过户」；只有 Battle 结算核原主）→ **按（玩家, 生产方, 请求号）判重** → 签发时间窗 `[now−7d, now+5min]` → 容量。另有三个事实：终态行是永久收据，不清理（收件箱设计 §9.1）；删角收尾只给收据去标识、不删（同上，2026-12-05 起）；`player_route` 行从不删除（`go/data_service/internal/store/route_store.go`），所以已删除的角色过得了「玩家存在」，由角色护栏答。据此：

| 收件箱的答复 | 映射成 | 理由 |
|---|---|---|
| `Code=0`，`Created=true`（新建） | `kAccepted` | |
| `Code=0`，`Created=false`（DUPLICATE：同键同摘要） | `kAccepted` | 同一张礼单早已收下 |
| `ErrPlayerNotFound` | `kOutcomeUnknown`，打 ERROR | 2026-12-18 复核改，原来映射成 `kRejectedTargetGone`。「玩家存在」排在查收据之前，答的是 data_service 这一刻的路由查询，不是本库的收据。路由读错了库、读到落后的副本时，一张早已收下的礼单重投也会得到这个答复，据此退款就是白送。好友关系只能建在已有归属的角色上，正常流程里送礼对象不会查不到；出现就是缺陷，和同号冲突一样交人工查。退款循环遇到它同样留行重试并打 ERROR |
| `kPlayerInboxRoleRemoved` | `kRejectedTargetGone` | 只在角色护栏是墓碑（删角已提交，不可逆）而且对方没有这条请求的收据时才回。墓碑之后收件箱不再建任何条目，收据也不删，所以「现在没有」就是「永远不会有」 |
| `ErrIssuedOutOfWindow` | `kRejectedIssueExpired` | 判重排在时间窗之前，收据又是永久的：回它就证明对方这一刻没有这张礼单的收据。送礼方另按自己的钟等出签发窗加 1 小时才采信（第 3 条），盖住副本之间的钟差 |
| `ErrFull` | `kOutcomeUnknown` | 对方消费之后会腾出位置 |
| `ErrIdempotencyConflict` | `kOutcomeUnknown`，打 ERROR | 同一礼单号、内容不同：对方可能收过另一份字节。只可能是缺陷，退款可能白送，交人工查 |
| 其余非 0 的 `Code`（字段、载荷校验） | `kOutcomeUnknown`，打 ERROR | 只说明「这份字节现在过不了校验」。校验规则跨版本变过时，同一张礼单可能早已收下，退款不安全 |
| error 链含 `ErrOriginalRole`（冻结，或副本自愈之后仍判不了） | `kOutcomeUnknown` | 冻结会恢复。删角准备期的删角令牌也是冻结，删角可能被撤销 |
| 其余 error（库故障、超时、传输失败、服务不可用） | `kOutcomeUnknown` | |

**受赠方过户（2026-12-18 复核改）。** 过户之后才第一次到的礼单照常入箱，记在新主人名下（礼跟着角色走）。过户之前已经收下的礼单重投，按收据答 DUPLICATE，正文不同答冲突，不给新主人再建条目（`role_authority.go` 的 `giftReceiptOfEarlierOwner`，入箱两处判重都用它）。

- 原来的行为：入箱对已有收据也核原主，修订号对不上回 `ErrOriginalRole`。送礼方按上表当未知重投，而过户不可逆，这个答复永远不变。
- 出事的情形：第一次投递已入箱、回包丢了，送礼方随后长时间不在线；这期间受赠方执行完这条到账（挂起全集挡过户，条目必须先终结），把角色卖掉。送礼方回来重投，永远得到 `ErrOriginalRole`，待投递记录删不掉，5 个名额被占死一个。钱没有多扣也没有多退，但没有任何办法解围。
- 为什么按收据答是对的：「这张礼单这名角色收过」不随换主改变；被拒的到账早在终结那一刻记了退款发件行，和重投无关。只答不写，新主人拿不到任何东西。
- 只放宽赠礼域、只认更早的修订号。副本没冻结时归属不会落后于目录（过户先冻结本库副本），收据的修订号反而更大、修订号相同而账号不同都是坏数据，照旧回 `ErrOriginalRole`。GM 处置的旧请求过户之后照旧回 `ErrOriginalRole`：操作者要知道那条处置是给原主的，不能当成已经对新主生效。
- 退款这一侧碰不到：欠送礼方的退款发件行挡送礼方过户，行要等入箱有了终局才删，所以退款重投时送礼方不会已经换主。

**收件箱答「角色已删除」（2026-12-05 已补）。** 原先删角之后入箱一律回 `ErrOriginalRole`，和冻结分不开。发给已删角色的赠礼，以及退给已删送礼方的退回，会永远按未知重投：送礼方的 5 笔额度被占住，灵石退不回来。现在的做法（收件箱设计 §6.2「已删除的角色」、§9.1）：

1. **只认墓碑。** `FenceRoleAuthority.LockCurrent` 改成 `rolefence.Lock` 加 `rolefence.Check`（单名角色的 `LockAll` 就是这两步），在 Check 之前认出墓碑，回 `ErrRoleRemoved`。墓碑是账号为空且令牌为 0，`rolefence.ValidState` 保证账号为空的合法状态令牌一定是 0。墓碑之后不会再有版本更大的非墓碑状态，本库副本见到就是终局，不必先自愈。冻结（包括删角准备期的删角令牌）照旧自愈后重跑，仍冻结就回 `ErrOriginalRole`。删角冷静期里护栏没有变化，赠礼照常入箱。
2. **先查收据再答。** 入箱（非 Battle）遇到 `ErrRoleRemoved`，先按（玩家, 生产方, 请求号）查收据：收过就照常回 DUPLICATE，正文不同回冲突；没收过才回业务码 `kPlayerInboxRoleRemoved`（tip 29015，非故障）。不能跳过这一步：删角之前已经入箱、回包丢了的赠礼，重投时若直接回「已删除」，送礼方会把已送达的灵石再退一次。墓碑之后护栏拒绝一切新条目，收据集合不再变，所以这次读是事务外的普通读。
3. **删角收尾不删收据。** `PurgeRemovedRole` 原来整行删 `player_inbox_item`。删了以后，生产方在墓碑之后重投就分不清收过没收过，上一条说的重复退款又会出现。现在只删 `player_inbox_stream`，条目留下唯一键、seq、摘要、状态与签发时刻，载荷、操作者、备注、原账号清空（去标识），`updated_ms` 不动，同 `match_rating_applied`、`guild_jianghu_grudge_applied` 的先例（[account-deletion.md](account-deletion.md) §6.2）。收尾时赠礼域之外的条目都已是终态（还有待处理的会被 `RolePending` 挡在删角准备之前）；赠礼域还没终结的条目由收尾先作废、记退款，再去标识（§2.3 第 4 条「删角收尾」，2026-12-07）。
4. **只认 `ErrOriginalRole` 的路径行为不变。** `ErrRoleRemoved` 包着 `ErrOriginalRole`：消费、运维、Battle 结算照旧按「角色核不过」处理（Battle 有 Match 的原件核对，不走第 2 条）。GM 处置已删除的角色现在回 `kPlayerInboxRoleRemoved`，原来是让人一直重试的 `kPlayerInboxStaleOwner`。
5. **运维不能作废赠礼条目。** 入账、退回条目带着送礼方已扣的真实灵石。到账条目作废了，礼没送到，送礼方的待投递记录早已删掉，钱没人退；退款条目作废了，送礼方的灵石回不来。现在运维作废 `PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT` 域一律回 `kPlayerInboxItemStateConflict`，和 Battle 结算域同一处理。撤回条目原来在 GM 域、不受影响，2026-12-21 挪进赠礼域之后同样不能作废（§7.6）。原来的代价是注销被赠礼卡住时没有人工解围的办法；2026-12-07 起删角不看赠礼域（§2.5 第 2 条），这一条代价没有了，拒绝作废只剩「毒消息要修代码」一种代价，和 Battle 域一样。

#### 水平扩展

赠礼在 scene 一侧没有跨节点状态。待投递在送礼方存档里，跟着玩家走。运行期投递表每个 scene 线程各持一份，只装本线程已载入的玩家；谁持有玩家谁投，换节点、重启之后由载入对账接着投。收件箱按玩家分片，幂等键是礼单号。交接之前旧节点发出、还在途的那一次，和新节点载入之后的重投都到了收件箱，也只收一份；交接期间旧节点不可改，不再投，结局也落不了盘，归属围栏还挡住它的存盘。重试挂在主 EventLoop 的 1 秒节拍上（`PlayerAppearanceSystem::Tick` 第 3 段，表空时 O(1)），不开新线程。加减 scene 副本不需要任何协调。

退款在收件箱一侧（2026-12-07）：发件行在收件箱本库，按送礼方分片，和条目表同一个 `RowShard`。退款循环只在维护领导者上跑，工作量和「被拒的到账」成正比，不和在线人数、送礼量成正比：绝大多数赠礼被收下，表常空，一轮就是 64 次走 `(shard, next_attempt_ms)` 索引的空扫描；一轮最多 64 × 100 行，挂在既有的提醒节拍上，不开新线程。以后真要多副本分担，按片做 HRW 归属、把条件加在扫描的 `LIMIT` 之前即可（同 match 终局发件箱的 `WorkShardScan`，2026-12-13 前叫 `WorkShardFilter`），主键和索引都已按片开头，不改表；互斥照旧靠条件写，分工只省重复劳动。收件箱副本本身无状态，按 CPU 加减。

### 2.4 没选的做法

- 经 trade 的托管合同做第三方托管（扣送礼方一条腿、发受赠方一条腿）：恰好一次是现成的，但外观是位图位而不是资产包里的物品，要给合同引擎加新的腿类型；赠礼也不需要合同引擎的撮合、人工处置那一套。
- 由 friend 服务编排、走资产指令通道（预留指令 → scene 扣款 → 终结事务里投递入账）：好处是好友关系就在 friend 本库、不用跨服务核对，角色护栏的挂起全集也自动把在途赠礼算进去；代价是 friend 现在没有资产指令的任何设施（seq 行、租约、重投循环、人工终结工具都要新建）。如果以后赠礼品类扩大、要挡「赠礼在途时过户角色」，改走这一条。
- 保留现状、只把礼单号换成唯一号：解决不了第 2、3 条。
- 投递超时就退款：超时的时候收件箱可能已经收下，退了就是白送。只有收件箱证明自己没收过才退。
- 执行器里当场投退回（改造前的做法）：投递结果被丢弃，没投出去就再也没人补发；执行器契约也不允许执行器发请求。
- 在 `SendCosmeticGift` 里就登记运行期投递表，靠调用方记得等存盘提交再投：一处疏忽就是提交之前投递。只从已提交的快照登记，把这条变成结构上的保证。
- 退款签发过期时先按新时刻投、之后再落行：中间进程一退出，行里还是旧时刻，对方已按新时刻收下，这一行永远删不掉（§2.3 第 4 条）。
- 送礼方遇到「已过期」时重新签发，而不是退款：送礼时做的好友关系、已拥有核对都已过时（可能已拉黑、已从别处拿到），退款才是干净的终局。
- 退款时把周次数减回去：周次数限的是送出次数（防刷），退款不改变「送过」这件事。
- 在受赠方存档里记待退回、由受赠方载入时投（12-05 的做法）：受赠方申请注销被踢下线之后不会再载入，存档在执行时整份删除，欠送礼方的钱跟着没了；送礼方收件箱长期不通时还要在受赠方这边设上限、延后入账（§2.5 第 2 条）。
- 在确认（Ack）的事务里直接入送礼方的收件箱：一个事务要同时锁两名玩家的流，锁序要跨玩家定；送礼方冻结、满箱、签发过期时受赠方的确认跟着失败，一个人的状态拖住另一个人的消费。发件行把两边拆成两个事务，中间靠永久收据保证恰好一次。
- 交给独立服务或 Kafka 主题投退款：多一跳就多一处「库写了、消息没发出去」的缝，那一跳还得再做一层发件箱；收件箱本库的事务发件箱一步就够。
- 所有副本并发认领（`FOR UPDATE SKIP LOCKED` 或租约列）：量和被拒的到账成正比，表常空，一个领导者绰绰有余；真要分担时按片做 HRW 归属更简单，不加租约列（§2.3「水平扩展」）。
- 删角时也挡「欠他的退款」行：等它投进他的收件箱也没用，他赠礼域的条目在收尾时随账号作废；挡住只会白白推迟注销，他的赠礼域满了（冷静期里好友送的礼没人收）时退款永远投不进，注销就永远卡住。
- 收件箱见到墓碑直接回「已删除」、不先查收据：删角之前已入箱、回包丢了的赠礼，重投时会被当成没收过，送礼方再退一次。
- 删角收尾照旧整行删条目：删完之后重投同样分不清收过没收过，结果同上。
- 冷静期或删角准备期就回「已删除」：两者都还能撤回（冷静期本人可撤销，准备可能被别的参与者否决）。按终局退款之后角色回来，对方手里有礼，送礼方又拿回了钱。
- 允许运维作废赠礼条目：作废之后礼没送到，送礼方的待投递记录早已删掉，钱没人退。

### 2.5 接线还缺的

1. **scene 没有通用的入箱入口。**（2026-12-21 已做：收件箱开 `EnqueueCosmeticGiftCredit`，scene 签名直投，回执由收件箱签名；选这条路而不经 Go 服务代投的理由见 §6.2。）收件箱的 `Enqueue` 原来没有给 scene 用的 RPC：要么给 scene 开一个按生产方鉴权的入箱接口，要么由某个 Go 服务代投。三个注入点的生产实现在这之后写，按 §2.3「结局映射」翻译答复。请求号用礼单号，签发时刻用记录里的 `issued_at_ms`。入账和退回发给的不是同一个人，可以共用 scene 生产方。
2. **赠礼与账号注销（2026-12-07 查出，同日已改，未生成、未编译、未运行）。** 收件箱答「角色已删除」已于 12-05 补上（§2.3「结局映射」末段），但注销还有两处会出错：
   - **赠礼会把注销卡住。** 收件箱的删角挂起判定 `RolePending` 原来把任何未终结的条目都算挂起，挡住删角准备。冷静期里玩家进不了游戏（[account-deletion.md](account-deletion.md) §4.3），好友却照样能给他送礼，到账条目一直待处理，执行期每一轮都被挡。原来运维还能作废「从没投递过」的条目解围，代价是送礼方的灵石不退；12-05 起赠礼域不许运维作废（§2.3「结局映射」末段第 5 条），这条路也没了，注销会一直卡住。好友连着送礼，就能拖住别人的注销，触碰「账号真注销」红线（AGENTS §9）。
   - **受赠方注销会吞掉欠送礼方的退款。** 待退回原来记在受赠方自己的存档里，只在受赠方载入时投。受赠方申请注销被踢下线时，还没投进去的退回留在存档里（送礼方收件箱不通、送礼方冻结或收件箱满时会这样）。冷静期里他不会再载入，执行时存档整份删除（[account-deletion.md](account-deletion.md) §6.2），送礼方的灵石就没了。这是欠第三方的钱，不该随欠款人的账号一起删。

   改法（一笔改动，细节见 §2.3 第 4 条）：
   - **退款改由收件箱产出（事务发件箱）。** 受赠方执行器回拒收，收件箱确认拒收的同一事务写退款发件行，退款循环投进送礼方的收件箱，按礼单号幂等。退款义务和「到账被拒」同一次提交落库，不依赖任何一方的存档还在。受赠方存档的待退回（字段 25 与它的类型）撤掉，字段号 `reserved`；scene 的退回投递注入点删掉。
   - **赠礼域条目不挡删角。** `RolePending` 删角时不看赠礼域里还在 PENDING 的条目，也不看欠他的退款行。删角收尾在墓碑之后（不可逆）作废他还没终结的赠礼条目：到账记退款、退回送礼方；欠他的退款随账号作废，那是他自己的钱。冷静期被撤销时收尾从没发生，条目原样留着，他回来照常收下。
   - **为什么退回送礼方，而不是随受赠方账号作废**：没拆的礼是别的玩家花真实灵石买的，送不到就退回，是付费赠礼的通行做法。邮件随账号删除的先例针对系统发放的奖励，不是别的玩家付的钱。
   - **接受的边界**：受赠方已经执行过（授予了外观）、只是确认丢了的到账，收尾时也按未终结退回：送礼方拿回灵石，外观随受赠方账号删除，没有产生可流通的价值。结局未知（SETTLED_UNKNOWN）的到账不退（第 3 条）。过户时还在途的到账之后被拒，退款到新主人手里（§2.3 第 4 条「挂起判定」）。运维仍不能作废赠礼条目，毒消息要修代码。
   - **没选的做法**：恢复运维作废（要人工处理，又会烧掉送礼方的钱，好友还能反复送）；要求受赠方先上线处理（冷静期里进不了游戏）；注销预检时看存档（存档不是护栏参与者，data_service 不解析存档）；Ack 等退款收下之后才确认（要改所有域共用的消费流程，冷静期里新到的赠礼照样卡住）。另见 §2.4 末尾五条。
   - **别的域会不会同样卡住注销（2026-12-07 一并核）**：
     - GM 处置：只有 GM 产出。冷静期里玩家进不了游戏，这期间到的条目从没投递（`delivery_count = 0`），运维直接作废（ADMIN）；冷静期之前已投递、没确认的，普通作废只挂指令、要消费方裁决（他上不了线），走带账本证明的强制作废（`FORCE_MISMATCH`，收件箱设计 §7.9）。注销执行超过 24 小时没完成有告警（`data_service_account_deletion_overdue`），运维按 blocker 处理。别的玩家制造不了，挡删角是有意的 fail-closed：处置要么落地，要么留下作废的审计。保持不变。
     - Battle 结算：**已改（12-07，另一窗口；未生成、未编译、未运行）。** 问题：match 的个人结算发件箱只认 APPLIED，这名玩家的匹配票停在 state 3（当时整队开战也停在 4），收件箱的 Battle 条目挡删角，运维作废对 Battle 域两种模式都拒；冷静期里他进不了游戏，注销永远完不成（战斗中掉线之后再没上线、执行期踢线落在战斗结束与结算执行之间都会这样）。修法与赠礼同一口径：删角（含申请时的试探）不等「已完赛、只等结算执行」的这一局——票 state 3 且有 COMPLETE 终局、Battle 条目还在 PENDING；进行中的战斗、NULL 与未知状态照旧挡，过户照旧挡。墓碑之后各自收尾、不互相等：收件箱作废 Battle 条目（`ROLE_REMOVAL`，不退给任何人），match 释放他的票，match 发件箱查到 VOIDED 或「角色已删除」就销成 `dispatch_state=3`、不再重查。细节见 [account-deletion.md](account-deletion.md) §6.2「已完赛、只等结算的一局」、[收件箱](player-inbox-service.md) §6.2「已完赛、只等结算的 Battle 条目不挡删角」与 [cross-zone-matchmaking.md](cross-zone-matchmaking.md) 文末 2026-12-07 一节。（2026-12-13 修订：这里原来还写着整队的两处——删角放行「整队 launch 与成员行都是 4 且有 COMPLETE」、墓碑之后「整队关单认他的墓碑」。建房成功就关整队单之后两处都删了，整队不再停在 4；见同一文档文末 2026-12-13 一节。）
3. **撤回（渠道拒付回收）**：（2026-12-21 查过：拒付的来源有，是 trade 的官方合同扣回 `TX_PAYMENT_REVERSAL`，但灵石花掉之后只转人工，从被撤销的付款找不到礼单。缺的台账、生产方与执行器遗留，各自归谁、在哪个阶段之前接上，见 §6.6。同日已补上，做法见 §7，下面三处已知问题的结论各自标在条末。）策划文档写的赠礼流水表（`player_cosmetic_gift_log`）仓库里没有，也没有任何服务生产撤回消息。接线时要定：谁从一笔被撤销的付款找到要撤回的礼单、流水放在哪个库。另有三处已知问题，接撤回时一起定：
   - **幂等键会撞**：撤回和入账发给同一个受赠方。如果撤回也用 scene 生产方 + 礼单号作请求号，收件箱会判成内容冲突。撤回要另取请求号（新取一个永久 ID，礼单号放进载荷），或者另用一个生产方。（12-21 定：另设生产方 `INBOX_GIFT_REVOKE`，请求号沿用礼单号，§7.4。）
   - 撤回角色形象、而受赠方没有别的已拥有形象可换时，拥有位清了但人还穿着；当前永久形象一律视为已拥有（`player_appearance::IsOwned` 的旧角色兼容），这次撤回实际没有生效。原来打 ERROR `metric=cosmetic_gift_revoke_no_fallback_appearance`，要定回落到哪个默认形象。（12-21 已改：没有别的已拥有形象就换成第一个开放的初始形象，并记一次永久形象切换，§7.5 第 1 条。）
   - 撤回换掉了穿戴中的形象时原来不调 `BroadcastAppearanceChanged`，周围玩家要等重新进入视野才看到；选角目录照常由存盘提交回调同步。（12-21 已改：永久形象换了、又不在试用中就广播，§7.5 第 2 条。）

   撤回执行器本身按标的清拥有位，重复执行无害（§2.3 第 5 条）。

### 2.6 归属与测试

- 代码：`cpp/libs/services/scene/player/system/player_appearance.{h,cpp}`（发件箱、送礼入口、三个执行器、生命周期钩子与节拍）、`appearance_rules.h`（上限、超时、退避、过期可信判定）、`cpp/libs/modules/gain_block/gain_block_service.h`（退款不算新增获得）、`proto/common/component/player_comp.proto`（待投递记录；受赠方待退回字段 25 于 12-07 退役）。顺带改正了 `go/player_inbox/internal/constants/constants.go` 一句过期注释（它还写着「终态行保留 30 天」，实际上收据是永久的），「已过期」能证明没收过，正依赖这一点。
- 单测 `cpp/tests/bag_test/player_appearance_test.cpp` 的 `CosmeticGiftExactlyOnceTest`，14 个，未运行（12-07 按退款改由收件箱产出重写了受赠方一侧的用例）。原来的 `FriendCosmeticGiftRealDiamondOnlyInboxCreditRaceRefundAndChargebackRevokeM4` 按旧接口写，已删除，它的断言都搬进了下面这些用例：
  - 存盘提交之前不投递：`GiftIsDispatchedOnlyAfterTheSaveCommitsAndIsDeletedOnceAccepted`。
  - 结局未知不退款，载入后重发：`UnknownOutcomeNeverRefundsAndTheGiftIsRedeliveredAfterReload`、`DispatchWithoutAnAnswerTimesOutAsUnknownAndTheLateAnswerIsIgnored`、`PendingRecordsWaitWhileTheDispatcherIsNotWired`（2026-12-21 改写成 `ProductionDispatcherThatCannotSendKeepsTheGiftPending`，12-21 新增的用例见 §6.8）。
  - 终局拒绝才退，且只退一次：`TerminalRejectionRefundsExactlyOnce`、`TerminalRejectionWhileTheSenderIsFrozenIsRefundedOnceAfterTheFreezeEnds`、`IssueExpiredRefundsOnlyWhenTheGiftWasIssuedLongAgo`。
  - 礼单号跨重启不重复：`GiftOrderIdsComeFromTheIdIssuerAndNeverRepeatAcrossRestart`（含号源不通时在改动之前拒绝）。
  - 受赠方拒收只回 tip、存档不动，冻结只延后：`AlreadyOwnedCreditIsRejectedWithTheOwnedReasonAndLeavesTheRecipientUntouched`、`RejectedGrantReportsItsTipButATransientFreezeOnlyDefers`。
  - 其余：`RefusedSendsDeductNothingAndLeaveNoPendingDelivery`、`PendingDeliveriesAreBounded`、`AnswerArrivingAfterThePlayerEntityIsDestroyedIsIgnored`、`RefundAndRevokeExecutorsReportWhatActuallyHappened`。
- 收件箱答「角色已删除」（2026-12-05，§2.3「结局映射」末段）：
  - 代码在 `go/player_inbox/internal/` 下：`inbox/role_authority.go`（`ErrRoleRemoved`、`LockCurrent` 认墓碑）、`inbox/store_enqueue.go`（`resultForRemovedRole` 先查收据、指标标签 `role_removed`）、`inbox/role_fence_purge.go`（删流、条目去标识）、`inbox/store_admin.go`（运维作废拒绝赠礼域）、`constants/constants.go`（`ErrRoleRemoved`）、`metrics/metrics.go`（help 文案）。
  - tip：`data/tip/Tip.xlsx` 的 `player_inbox_error` 组加 `PlayerInboxRoleRemoved`（目标角色已注销，非故障），英文在 `data/localization/TipText.xlsx`；两行由 `tools/scripts/player_inbox_xlsx_patch.py tip-role-removed` 写入，脚本写完逐格回读核对，重跑报已是最新。导出分到 29015，服务端 C++、Go、Java、Python 的生成物已随 `680740dda` 入库；客户端的 `PlayerInboxErrorTip.cs` 里也已有这一项（客户端仓库的提交状态没有核）。
  - 用例：`role_authority_integration_test.go` 的 `TestIntegrationInboxRemovedRoleAnswersFromReceiptOrRoleRemoved`（删角准备期仍回 `ErrOriginalRole`；墓碑之后收过的回 DUPLICATE、正文不同回冲突、没收过的回新业务码且不建条目；删角收尾之后结论不变）、`role_fence_purge_integration_test.go` 的 `TestIntegrationInboxPurgeRemovedRoleDeidentifiesItemsDeletesStreamsKeepsAudit`（条目数、唯一键、摘要、状态、签发时刻、`updated_ms` 不变，载荷等四列清空，流删掉，审计留下，别的玩家不动，重复收尾幂等），两项都要 `-tags integration` 和测试库；`registry_test.go` 的 `TestCosmeticGiftDomainCannotBeVoidedByOps`；`decide_test.go`（指标标签）、`player_inbox_server_test.go`（Battle 与消费路径照旧按核不过处理）、`gm_sanction_logic_test.go`（GM 处置回新业务码、不算故障）各补一条。
- 退款由收件箱产出（2026-12-07，§2.3 第 4 条、§2.5 第 2 条）：
  - 代码在 `go/player_inbox/internal/` 下：`inbox/gift_refund.go`（发件表、`giftRefundOwedTx`、到期扫描、投递与落定）、`inbox/loops.go`（`player_inbox.gift_refund_relay`）、`inbox/store_consume.go`（Ack 记欠款）、`inbox/role_authority.go`（`RolePending`）、`inbox/role_fence_purge.go`（`voidOpenItemsOfRemovedRole`）、`inbox/store.go` 与 `inbox/store_admin.go`（锁序、拒绝作废的理由）、`metrics/metrics.go`（`gift_refund_relay_total{result}`，标签预注册）、`data/tables.go`（发件行登记进建表清单，`-migrate` 建表）。proto：`proto/player_inbox/player_inbox.proto`（生产方 `INBOX_GIFT_REFUND = 4`、终结者 `ROLE_REMOVAL = 3`）、`player_inbox_table.proto`（`player_inbox_gift_refund_row`，表名 `player_inbox_gift_refund`）。告警：`deploy/k8s/player-inbox-alerts.yaml` 的 `PlayerInboxGiftRefundConflict`、`PlayerInboxGiftRefundRejected`，处置见运维手册「好友赠礼退款」。C++：`player_appearance.{h,cpp}` 删掉受赠方待退回与退回投递，`appearance_rules.h` 删掉待退回上限。
  - 用例：`gift_refund_test.go`（`TestDecideGiftRefundRelay` 决策表、`TestGiftRefundBackoffDoublesAndCaps`、`TestGiftRefundReasonAndTrigger`、`TestGiftRefundRelayLabelsArePreregistered`）、`loops_test.go` 的 `TestGiftRefundRoundScansAllShards`、`role_fence_purge_test.go` 的 `TestRolePurgeWritesInLockOrderAndStopsAtFirstFailure`（删角收尾的写次序、五种条目里只退付过灵石的到账、任何一步失败当场报错；2026-12-22）；真库用例在 `gift_refund_integration_test.go`：`TestIntegrationGiftRefundIsOwedInTheAckTxAndRelayedExactlyOnce`、`TestIntegrationGiftRefundRelayDropsRetriesAndReissues`、`TestIntegrationRemovalPurgeSettlesOpenGiftItems`、`TestIntegrationGiftItemsAndOwedRefundsBlockTransferButNotRemoval`（要 `-tags integration` 和测试库）。
- 没有自动用例的一环：C++ 消费方把执行器的拒收 tip 写进确认的 `reason`、收件箱据它选退款原因，两头各有单测（`AlreadyOwnedCreditIsRejected…` 断言执行器回的 tip，`TestGiftRefundReasonAndTrigger` 断言原因映射），中间「拉取 → 执行器 → 记账 → 存盘 → 确认」整条链没有端到端用例；「收件箱在含结局的存盘提交之后才确认」是 `PlayerInboxSystem` 的既有规矩，有它自己的测试。
- 生产接线：2026-12-21 已接（§6，未生成、未编译、未运行）；撤回链同日补上（§7，同样未生成、未编译、未运行），用例见 §7.9；Java 版对齐记 TODO（`PARITY.md`）。

## 3. Steam DLC 核验：接线时要注意的两点

`go/payment/internal/channel/steam_dlc.go` 目前只是一个核验库，生产没有调用方。接线时：

1. 交易号是 `steam-dlc:<dlc_app_id>:<steam_id>`，一个 Steam 账号一份 DLC 只有一个号，而订单号里另带了 `player_id`。发放的幂等键必须是交易号，不能是订单号，否则同一个 Steam 账号换角色可以各领一次。
2. 退款之后重新购买，交易号与第一次相同。按交易号幂等的话，第二次购买会被当成已发放；撤回与重新发放要像付款修订那样带一个只增的修订号（[payment-recharge.md](payment-recharge.md) §22.5），不能只靠交易号。

## 4. 待办汇总

| 项 | 状态 |
|---|---|
| 帮徽买断在途拦截 | 已改，未编译、未运行 |
| 帮徽扣款到账而帮会已解散：解散时提前截止在途买断，到账的记 orphan 并自动原额退回（12-05 时是人工补偿） | 已改（12-05，12-07 改成自动退款，§1.4），未编译、未运行 |
| 告警规则 `guild_asset_orphan_total{kind="emblem_unlock"}` 等三条 | 已配（12-07）：`deploy/k8s/asset-channel-alerts.yaml` 的 `guild-asset.emblem-refund` 组（§1.4「告警」） |
| 买断终结之后告诉全帮：后台循环终结时不推、当场到账而回读失败时不推（§1.6） | 已改（12-05），未编译、未运行 |
| 后台终结且没扣成时下单人没有提示（§1.6） | 已改（12-05 服务端、12-07 客户端）：只推下单人 `EMBLEM_UNLOCK_NOT_CHARGED`；客户端文案待 Gemini 导表 |
| `OnAssetFinalized` 对帮战三种指令走「未知种类」：打 ERROR、不推 | 已改（12-05～07）：入账推 `DELIVERY_DONE` / `WAR_CREDIT_NOT_DELIVERED`，托管推 `WAR_BOUNTY_ACTIVATED` / `WAR_BOUNTY_ESCROW_FAILED`（§1.7） |
| 追杀令托管只扣到一部分时追杀令卡在「扣款确认中」 | 已改（12-05），作废（§1.7 第 1 条） |
| 追杀令本金退还复用 `TX_GUILD_BOUNTY_PAYOUT`，被封禁的发布人退款被记成终局拒绝 | 已改（12-07）：新交易类型 `TX_GUILD_BOUNTY_REFUND` 豁免获取封禁（§1.7 第 2 条）；待 Gemini 生成协议 |
| 好友赠礼按 §2.3 改造（礼单号、发件箱、退回、返回值），收件箱答「角色已删除」；退款改由收件箱事务发件箱产出、赠礼不挡注销（§2.3 第 4 条、§2.5 第 2 条） | 12-05 部分已随 `680740dda` 入库，编译和单测没有运行记录；12-07 部分已改，未生成、未编译、未运行，待 Gemini 生成协议、建表、编译与单测（`docs/PROGRESS.md` 12-07 条目）；生产接线 12-21 已改，见下一行（2026-12-22 修订，原写「仍是 TODO」） |
| 好友赠礼生产接线：scene 入箱入口、入账投递与结局映射、friend 好友核对（两段式送礼）、发行渠道合规闸、客户端等结果推送 | 已改（12-21），12-22 已独立复核（§7.12）；未生成、未编译、未运行，待 Gemini（§6.9） |
| 好友赠礼的区服发行开关与客户端可见位（策划 M-8 的另一半）；客户端放弃等待之后才成交的，补一条成交提示 | 已改（12-22，§6.11），未生成、未编译、未运行，待 Gemini（§6.11 末尾） |
| 赠礼第二遍自查的七处：区服闸挪到查账之后；赠礼价与可售判定和自己买看同一份配置；认不出本区时部署告警等 | 已改（12-22，§6.12），未生成、未编译、未运行，待 Gemini（§6.12 末尾） |
| 好友赠礼撤回：按送礼方查礼单的台账（player_inbox）、撤回生产方（gm-admin + player_inbox）、执行器回落与广播（scene） | 12-21 已改（§7；未生成、未编译、未运行）；12-22 已用最高档模型独立复核，查出的问题当天改完（§7.12）。**开放赠礼的渠道开始真钱收款之前**，§7.10 的生成、编译、用例与冒烟必须跑通，否则先关这三个渠道的赠礼。Java 版记 TODO。送礼扣款流水的关联号已改成礼单号（12-21） |
| 赠礼的三封通知信：受赠方知道谁送了什么，送礼方知道灵石为什么退回，收回时写明是哪一件 | 已改（12-22，§7.13），未生成、未编译、未运行，待 Gemini（§7.13 末尾） |
| 赠礼的紧急停用 | 已有手段：RPC 热关停关 `SceneAppearanceClientPlayer/SendCosmeticGift`；不要撤 `EnqueueTypes`（§6.2 末条） |
| Steam DLC 幂等键与修订号 | TODO，接线时定 |
| 2026-12-18 独立复核（§5）：赠礼换主后按收据答、`ErrPlayerNotFound` 不再映射成退款、「已过期」门槛改 7 天加 1 小时 | 已改，未编译、未运行，待 Gemini（§5 末尾） |
| 2026-12-19 补改（§5.4）：追杀令本金退还在 scene 端限定恰好一条货币；灵石扣了但徽记没置上时不再向全帮推「帮徽已更换」 | 已改，未编译、未运行，待 Gemini（§5.4 末尾） |
| 2026-12-22 补改（§5.5）：灵石扣了但徽记没解锁时，回包不再让客户端显示「已解锁」，后台终结的告诉下单人「没能解锁，正在原额退回」 | 已改，未生成、未编译、未运行，待 Gemini（§5.5 末尾） |
| Java 版仓库对齐 | TODO（`PARITY.md`） |

## 5. 独立复核（2026-12-18，Fable 5.2 Max；改动未编译、未运行）

§1、§2 的代码是 12-05～07 在 Opus 5.5 上写的，`docs/PROGRESS.md` 里每条都标了要用最高档模型独立复核。12-18 按当前代码（不是旧 diff）重读了一遍。同一轮还复核了帮战结算与 match 的两项，结论分别写在 [guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md)「灵脉易主与追杀令播报」§10 与 [account-deletion.md](account-deletion.md) §6.2 漏洞分析末条。

### 5.1 查出并当场修的三处（都在好友赠礼）

| 编号 | 问题 | 修法 | 写在哪 |
|---|---|---|---|
| F1 | 受赠方过户之后，重投一张过户前已收下的礼单，永远得到 `ErrOriginalRole`：送礼方的待投递记录删不掉，5 个名额占死一个 | 赠礼域的收据换主之后照旧按收据答（DUPLICATE 或冲突），只答不写；只放宽赠礼域、只认更早的修订号 | §2.3「受赠方过户」；收件箱设计「换主之后的赠礼收据」 |
| F2 | 结局映射把 `ErrPlayerNotFound` 当成终局拒绝去退款。「玩家存在」排在查收据之前，这个答复证明不了「没收过」 | 映射改成结局未知并打 ERROR。只改了文档：映射还没有接线，接线时照表写 | §2.3「结局映射」 |
| F3 | 送礼方采信「已过期」的门槛是签发满 24 小时，而收件箱的签发窗是 7 天。两边的钟只要差一点，就可能一边刚好入箱、另一边已经退款 | 门槛改成 7 天加 1 小时（`kCosmeticGiftIssueExpiryMinAgeMs`） | §2.3 第 3 条 |

### 5.2 确认没问题的

**帮徽买断与退款（§1）**

- 同一笔买断至多退一次：幂等键是待退款行的主键（下单人、买断指令号）。终结靠指令行的状态 CAS，只成功一次，所以至多插一行；转换事务末尾按主键点删本行，影响 0 行就整笔回滚，即使前面的普通读读到了旧值也挡得住。
- 事务里不调 RPC：退款指令号在事务外现发，没转成就作废。
- 锁序：终结事务持买断指令行之后只在全序末尾插待退款行；转换事务按护栏副本 → seq 行 → 指令行 → 待退款表取锁，都合全序。
- 挂起判定先查未决指令、再查待退款行，买断离开未决与插待退款行是同一次提交，冻结与终结怎么交错都至少撞上一条。
- 转换循环每个 stable 副本都跑、不选主：正确性靠护栏副本行锁与末尾的点删，不靠谁在跑。与帮战待入账行是同一套成文写法，代价只是多发几个作废的号。
- 全帮通知（`afterEmblemUnlockFinalized`、`fanOutEmblemChanged`）：只由终结 CAS 的赢家在提交之后发，至多一次；帮会已解散时不扇出（12-19 起徽记编号无效的那一笔也不扇出，§5.4 的 F6）。
- scene 端：`TX_GUILD_EMBLEM_REFUND` 在 GUILD_CREDIT 白名单里，限定恰好一种货币、不带物品；`CountsAsGain` 豁免，有单测。

**12-18 记为「看过、决定不改」的两点（2026-12-19 修订：都已改，见 §5.4）**

- 徽记编号越界（`emblem_unknown`）时也推了「帮徽变了」。12-18 不改的理由：只有指令行被改坏，或 `MaxGuildEmblemID` 在买断途中被调小才走得到；后果是一次多余的重拉和一句不准的提示，退款照常送回；不为走不到的情形加字段。
- `TX_GUILD_BOUNTY_REFUND` 没有像帮徽退款那样在 scene 端限定「恰好一种货币」。12-18 不改的理由：这个包只由 guild 的 `buildSilverItemBundle` 构造，调用方是验签的内部服务，scene 对入账包另有通用校验（条目数、金额范围、币种不重复）；加限定换不来任何今天挡得住的东西。

这两条理由说的都是「今天不会出事」，没有说「不改的做法更对」。12-19 按「查出的问题当场修，登记成不改也算留到以后」重看，两点都改了。

**帮战三种指令的终结提示（§1.7）**

- `OnAssetFinalized` 是唯一出口；`warCreditFinalizedKind` 把已应用映射成 `DELIVERY_DONE`、其余映射成 `WAR_CREDIT_NOT_DELIVERED`；`assetFinalizedSyncDomains` 各种类要重拉的域与文档一致。
- 追杀令托管：同步投递成功的那一次不重复推，只给发布人；`deliverWarOpNow` 带插行时的租约令牌，回读由 `postedBountyStatus` 做。
- 推送只从终结 CAS 的赢家副本发出，至多一次；丢了的话事实在库里，客户端打开界面会重拉。
- `TX_GUILD_BOUNTY_REFUND = 63` 在 `GainBlockService::CountsAsGain` 里豁免，有单测；scene 的 GUILD_CREDIT 白名单 6 项，与 `kAssetOpMaxTxPerStream = 6` 一致。12-19 起另限定恰好一条货币（§5.4 的 F5）。
- 客户端 `GuildClient.cs`：种类 17～20（12-22 起加 21，§5.5）都有处理，「关于自己的」这一类不看当前帮会（下单人、发布人可能已离帮），文案号都有定义。

**好友赠礼（§2）**

- 收件箱答「角色已删除」只认墓碑，先查收据再答；删角收尾不删收据。
- 被拒到账的退款发件行与条目终结同一事务写入；退款循环只在维护领导者上跑，入箱唯一键保证送礼方只收一份。
- 删角作废赠礼到账：先改条目、后记退款发件行（12-18 另一窗口调的次序），两步同一事务，次序只影响锁序，不影响结果。
- 有欠款发件行就挡送礼方过户，不挡注销（欠他的退款随账号作废）。

### 5.3 改动、用例与交给 Gemini 的步骤

- 代码：`go/player_inbox/internal/inbox/role_authority.go`（`giftReceiptOfEarlierOwner`）、`store_enqueue.go`（入箱两处判重）、`internal/constants/constants.go`（一处注释）；`cpp/libs/services/scene/player/system/appearance_rules.h`（门槛常量）、`player_appearance.cpp`（一行注释）。
- 用例：`gift_refund_test.go` 的 `TestGiftReceiptOfEarlierOwner`（不连库，7 种情形）；`gift_refund_integration_test.go` 的 `TestIntegrationGiftRedeliveryAfterRecipientTransferAnswersFromReceipt`（`-tags integration`，要测试库）；`cpp/tests/bag_test/player_appearance_test.cpp` 的 `IssueExpiredRefundsOnlyWhenTheGiftWasIssuedLongAgo` 加一段「签发 6 天前答已过期，不退款」。
- Gemini（提交前跑一次；红了把第一条报错原文交回 Claude Code；跳过不算通过）：
  1. `cd go/player_inbox; go build ./...; go vet ./...; go test ./... -count=1`。
  2. 带 `PLAYER_INBOX_TEST_MYSQL_DSN`（一次性库）与 `PLAYER_INBOX_REQUIRE_MYSQL_TESTS=1`：`go test -tags integration ./internal/inbox/... -count=1`。
  3. 编 `bag_test`，跑 `CosmeticGiftExactlyOnceTest.*`。
  4. 本轮没有协议、导表改动，不用跑生成。
- Java 版：待做，记在 Java 仓 `PARITY.md`「2026-12-18 独立复核」一条与 `docs/notes/todo_zh.md`。

### 5.4 12-19 补改的两处（12-18 记为「看过、决定不改」；改动未编译、未运行）

负责人 12-19 重申「查出的问题现在修，按最标准的做法定」。§5.2 里登记成不改的两点，理由是「今天走不到」和「今天挡不住什么」。这类理由说的是出事的概率，不是做法对不对，所以两点都改了。编号接着 §5.1 与帮战计划里的 F4。

**F5 追杀令本金退还在 scene 端限定恰好一条货币**

- 问题：scene 对「不判获取封禁的退款类交易」写明的原则是只许退回本人付出过的东西、不能夹带别的，但这道包校验只判了帮徽退款（`TX_GUILD_EMBLEM_REFUND`）。追杀令本金退还（`TX_GUILD_BOUNTY_REFUND`）同样走 `GUILD_CREDIT` 流、同样不判获取封禁，却没有这道校验。
- 后果：今天没有。guild 的两处（结算撕单退发布人 `bountyTransferOps`、到期收尾 `ExpireBounty`）都用 `buildSilverItemBundle(silver)` 只装银两，金额为 0 时不插指令。缺的是防线：获取封禁（货币、物品两种）按交易类型整类豁免，一个不判封禁的类型如果能带物品，哪天 guild 侧改错了包，被封禁获取某件物品的玩家就能从这条路拿到它，scene 这边没有别的检查会拦。
- 修法：应用闸门里那道包校验从只判帮徽退款改成两种退款都判：恰好 1 条货币，不带物品、物品实例、宝宝，否则记终局拒绝 `kAssetInvalidBundle`，一分不发。它是纯包校验，排在背包加载之前，坏包不会被当成「暂不可用」反复重投。
- 没选的做法：
  - 把「免获取封禁就只许单币种」做成全部五种退款类的通用规则。拍卖退回、赠礼退回退的就是物品，这条规则对它们不成立；只有帮会流上的两种退的是当初经 `GUILD_DEBIT`（单币种契约）扣走的钱。
  - 在 scene 端核对退款额不超过原托管额。scene 不存托管记录，金额的权威在 guild 的追杀令行，scene 能判的只有包的形状。
- 代价：guild 侧以后若要给本金退还加物品，scene 会把整包判成终局拒绝，本金转人工。这是有意的 fail-closed，`war_repo.go` 两处输入字段的注释写明了这条合同。
- 水平扩展：纯函数校验，不读任何跨实例状态。

**F6 灵石扣了但徽记没置上时，不再向全帮推「帮徽已更换」**

- 问题：买断到账后，回调重读帮会，读得到就向全帮扇出 `EMBLEM_CHANGED`。徽记有没有置上是终结事务里才知道的事（`applyCounterparty`：帮会已解散或编号无效时不置，记待退款行），回调却靠「重读帮会读不读得到」去猜。
  - 编号无效时帮会还在：全帮每人收到一条「帮徽已更换」并重拉一次帮会信息，而帮会一个字段都没变。
  - 帮会已解散时多数情况猜对了，但帮会缓存是解散提交之后才失效的（失效失败还要等后台重试）。买断正好在这中间终结，就会读到旧缓存，把「帮徽已更换」发给已经解散的那些人。
- 修法：数据层把这次事务的结论带出来。`FinalizedOp` 加 `EmblemRefundOwed`（取自 `counterpartyOutcome.emblemRefundOwed`，只有买断的 APPLIED 可能为真）。`afterEmblemUnlockFinalized` 见到它就不读帮会、不扇出，也不推「没扣成」（灵石此刻确实扣走了，那句话同样是错的）。下单人的摘要照常加一；退款到账时他收到 `DELIVERY_DONE`，客户端据此重拉背包。12-22 起这里另给下单人推一条「没能解锁，正在原额退回」（§5.5）。
- 可以照搬的原则：提交之后发的提示只陈述这次提交造成的事实，事实由提交它的那一层带出来，提示层不事后重读去推断。重读拿到的是「现在的状态」，不是「这次提交改了什么」；两者在并发下不是一回事。
- 没选的做法：
  - 新增一种变更类型告诉下单人「已扣款、正在原额退回」（**2026-12-22 修订：已加，理由见 §5.5**；下面是 12-19 当时的理由）。要加协议值、客户端文案与导表。编号无效只有行被改坏或位图上限被调小才会出现（策划删表 ID 红线已经禁止后者）；帮会已解散的那一种，下单人已经不在任何帮会界面里。退款通常在下一轮退款循环就到，到账的 `DELIVERY_DONE` 已经是一条准确的提示。
  - 在回调里按徽记编号重读帮会、核对解锁位。`FinalizedOp` 不带编号，要多带一个字段再多读一次库，得到的仍是现在的状态。
- 水平扩展：标记随回调在终结它的那个副本上用完，不落任何跨实例状态。

**改动**

- `cpp/libs/services/scene/player/system/asset_op_system.cpp`（包校验加一种交易类型、白名单注释）、`cpp/libs/modules/gain_block/gain_block_service.h`（一行注释）。
- `go/guild/internal/data/asset_store.go`（`FinalizedOp.EmblemRefundOwed` 与回调处赋值）、`go/guild/internal/logic/guild_emblem_logic.go`（到账但没置上时返回、两段注释）、`go/guild/internal/data/war_repo.go`（两处输入字段的合同注释）。
- 没有协议、导表、建表改动。客户端不用改：它对 `DELIVERY_DONE` 的处理不看帮会。

**用例**

- `cpp/tests/currency_test/asset_op_system_test.cpp` 的 `BountyRefundCarryingAnItemIsRejectedAsAnInvalidBundle`：本金退还夹带一件物品，终局拒绝 `kAssetInvalidBundle`，银两不变。既有的 `BountyRefundOfOwnEscrowIgnoresCurrencyGainBlock` 仍证明合法的单币种退款照常到账。
- `go/guild/internal/logic/guild_emblem_logic_test.go` 的 `TestOnAssetFinalizedEmblemUnlock_ChargedButNotPlacedTellsNoOne`（不连库；12-22 改名为 `..._ChargedButNotPlacedTellsOnlyTheBuyer`，后台终结时多一条只给下单人的推送）：帮会留在缓存里，带标记的那一笔只给下单人加摘要、一条不推；同一份缓存下不带标记的那一笔照常扇出给全帮，证明前面的「不推」不是因为读不到帮会。修复前第一段会多出一次全帮摘要和一条 `EMBLEM_CHANGED`。
- `go/guild/internal/data/guild_emblem_repo_test.go` 的 `TestFinalizeEmblemUnlock_ChargedAfterGuildDisbanded`（真库）加两段断言：买断终结的回调带 `EmblemRefundOwed = true`；重放不再回调，退款终结的回调不带这个标记。

**交给 Gemini**（提交前跑一次；红了把第一条报错原文交回 Claude Code；跳过不算通过）

1. 编 `currency_test`，跑 `--gtest_filter=AssetOpSystemTest.BountyRefund*:AssetOpSystemTest.EmblemRefund*`。
2. `cd go/guild; go build ./...; go vet ./...; go test ./internal/logic/... -run "TestOnAssetFinalized|TestFanOutEmblemChanged" -count=1`。
3. 带 `GUILD_TEST_MYSQL_DSN`：`go test ./internal/data/... -run "TestFinalizeEmblemUnlock|TestApplyCounterparty" -count=1`，`TestFinalizeEmblemUnlock_ChargedAfterGuildDisbanded` 必须是 PASS，不能是 SKIP。

**Java 版**：待做，两条都记在 Java 仓 `PARITY.md`「2026-12-19 补改」一条与 `docs/notes/todo_zh.md`。

### 5.5 12-22 补改的一处：灵石扣了但徽记没解锁时，回包和提示都说真话（F7；Opus 5.6 Max；未生成、未编译、未运行）

**问题**：F6 只管住了「不对全帮说假话」，下单人自己这一边还有两个缺口。

1. 当场终结的那条路（和同一请求号的重放），回包只带指令状态。灵石扣到了账、徽记却没置上时，指令同样是「已应用」，客户端照此显示「已为本帮解锁并佩戴新徽记。」，这是假话。
2. 后台终结的那条路，从扣款到退款到账之间下单人没有任何提示：界面停在「正在结算」，灵石显示的还是扣款前的数。12-19 把补提示列成「没选的做法」，理由是几乎不会发生、退款通常很快就到。那说的仍是概率，不是不提示更对；退款也不总是很快，下单人的未决指令满 16 条，或角色在寄售中，都要一直等到能转换为止。

**修法**

- 事实落库：终结事务在记待退款行的同一次提交里，把没解锁的原因写进买断指令行的 `reason_tip_id`（帮会已解散是 `kGuildNotFound`，编号无效是 `kGuildEmblemInvalid`）。这一列原来只有被拒时非 0，别的指令种类不变。
- 回包：不加字段。`UnlockGuildEmblemResponse.reason_tip_id` 本来就照指令行回，约定写进协议注释：`APPLIED` 且原因为 0 才是「已解锁并佩戴」；非 0 是「灵石已扣，徽记没能解锁，正在原额退回」。首次回包和重放读同一列，结论一致。
- 推送：新增 `GUILD_CHANGE_KIND_EMBLEM_UNLOCK_REFUNDING = 21`，后台终结时只推下单人；当场终结的不推，他手上有回包。它和「没扣成」的 17 走同一个函数 `tellEmblemBuyer`。
- 客户端：回包和推送用同一句文案 `GAME_GUILD_0341`「帮会徽记未能解锁，扣除的灵石正在原额退回。」，并重拉背包，不排帮会重拉。推送只看是不是发给自己的，不看当前帮会：这时本人多半已经没有帮会。

**为什么把原因写在指令行上**：它是这笔买断的结局，要跟着指令一起保留 30 天。待退款行转成退款指令之后就删了，靠它判断的话，转换之后重放又会答成「已解锁」。看帮会的解锁位也不行，帮会可能是解锁成功之后才解散的。

**锁序与恰好一次**：新增的是对同一行的第二次写。本事务已经点锁并改过这一行，`reason_tip_id` 不在任何索引里，不新增锁；它排在插待退款行（锁序末尾）之前。没抢到终结的一方走不到这里。

**没选的做法**

- 把「没解锁」当错误放进 `error_message`。客户端遇到错误码只显示那一句（「帮会不存在」）就返回，既不重拉背包，也没说钱扣了、正在退。
- 新增一种订单状态。这个枚举是捐献、兑换、活动奖励共用的，为买断的一种情形加值，每个界面都要跟着判。
- 回包另加一个布尔字段。它和「APPLIED 带原因」说的是同一件事，而且要在指令表也加一列，重放时才答得对。
- 新增一个 tip 码兼作文案。tip 是四端共用的单轴，现有两个码已经说得清原因。

**水平扩展**：原因随终结事务落库，哪个副本来答都一样；推送由抢到终结的那个副本在提交之后发一次。没有进程内状态。

**改动**

- 协议：`proto/guild/guild.proto`（枚举值 21、回包 `reason_tip_id` 的约定）、`proto/guild/guild_db.proto`（`reason_tip_id` 注释）。没有建表改动。
- 服务端：`go/guild/internal/data/asset_store.go`（`counterpartyOutcome.emblemNotPlacedReason`、`sqlSetEmblemNotPlacedReason`、`terminate`）、`go/guild/internal/logic/guild_emblem_logic.go`（`tellEmblemBuyer`）、`go/guild/internal/logic/push.go`（指标标签 `emblem_unlock_refunding`）、`go/guild/internal/logic/economy_logic.go`（两处注释）。
- 客户端：`GuildClient.cs` 的买断回包与推送处理。
- 文案：`data/localization/UiText_Game.xlsx` 加 304065，由 `tools/scripts/guild_emblem_refunding_text_xlsx_patch.py` 写入（已执行，可重跑）。

**用例**

- `go/guild/internal/data/guild_emblem_repo_test.go`：真库的 `TestFinalizeEmblemUnlock_ChargedAfterGuildDisbanded` 断言终结后读得到原因、转成退款指令之后原因还在；真库的 `TestReserveGuildEmblemUnlock_OnePendingUnlockPerEmblem` 断言真的解锁时原因为 0；不连库的 `TestApplyCounterparty_EmblemUnlockWithNowhereToLand` 断言三种没置上的情形各带哪个原因。
- `go/guild/internal/data/point_lock_order_test.go` 与 `economy_lock_plan_mysql_test.go`：新语句排在点锁与 CAS 之后、插待退款行之前，执行计划走主键。
- `go/guild/internal/logic/guild_emblem_logic_test.go` 的 `TestOnAssetFinalizedEmblemUnlock_ChargedButNotPlacedTellsOnlyTheBuyer`：后台终结只推下单人一条 21，当场终结不推，全帮都不推；`guild_manage_logic_test.go` 的 `TestChangeKindLabelIsBounded` 加新标签。
- 客户端 `GuildUiTests.cs`：`EmblemUnlockRefundingPushReachesTheBuyerEvenAfterTheGuildIsGone`；`EmblemUnlockReplySaysUnlockedOnlyWhenItWasPlaced`（到账、到账但没解锁、结算中三组）。

**交给 Gemini**（提交前跑一次；红了把第一条报错原文交回 Claude Code；跳过不算通过）

1. 先生成：服务端跑协议生成（`dev_tools.ps1 -Command proto-gen-run`）与导表（`dev.bat gen`）。没生成之前 `go/guild` 编不过，缺的是枚举值 21。
2. `cd go/guild; go build ./...; go vet ./...; go test ./internal/... -count=1`。
3. 带 `GUILD_TEST_MYSQL_DSN`：`go test ./internal/data/... -run "TestFinalizeEmblemUnlock|TestReserveGuildEmblemUnlock|TestApplyCounterparty|TestEconomyLockingStatements|TestPointLock" -count=1`，必须是 PASS，不能是 SKIP。
4. 同级 `mmorpg-client` 仓跑它的协议生成、消息号生成与编译检查三个脚本（步骤见 [proto-and-tables.md](../rules/proto-and-tables.md) §2），再跑 EditMode 的 `GuildClientTests`。
5. 提交前在 `robot` 目录跑 `go mod vendor`。

**Java 版**：待做，记在 Java 仓 `PARITY.md`「2026-12-22 补改」一条与 `docs/notes/todo_zh.md`。

## 6. 生产接线（2026-12-21；未生成、未编译、未运行）

任务是把 §2.5 第 1 条（scene 的入箱入口）做完，给两个注入点接上生产实现，赠礼入口挂发行渠道合规闸，再查渠道拒付撤回有没有来源。改动都在 main 上，没有提交。

### 6.1 需求与结论

| 需求 | 结论 |
|---|---|
| scene 把已落盘的入账投进受赠方收件箱 | 收件箱新开 `PlayerInbox.EnqueueCosmeticGiftCredit`，scene 签名直投（§6.2） |
| 入账答复按 §2.3「结局映射」翻译 | `cosmetic_gift_remote::ClassifyCreditReply`，表见 §6.3，有单测 |
| 好友核对：7 天互为好友、双方没有拉黑 | 问 friend 服务的 `BatchCheckSocialRelations`。送礼改成两段：先回「已受理」，结果再推送（§6.4） |
| 无版号国内小游戏不开放赠礼（策划 M-8） | 客户端不显示入口，调用前再挡一次；请求带发行渠道，scene 用同一张表拒收（§6.5）。12-22 又加了按区的发行开关，缺省关（§6.11） |
| 能不能送、卖多少钱 | 和自己买看同一份配置，价由服务端算好下发；自己现在买不到的也不能送（12-22，§6.12） |
| 渠道拒付之后撤回赠礼 | 拒付的来源有，但从一笔被撤销的付款找不到礼单。缺口、归属与阶段见 §6.6；同日补上，见 §7 |

### 6.2 入账：scene 签名直投收件箱

- **方法**：`PlayerInbox.EnqueueCosmeticGiftCredit`。请求里有受赠方、签发时刻（记录里的 `issued_at_ms`）、载荷的原始字节（`CosmeticGiftCreditPayload`，由待投递记录逐字段重建）和 scene 签名。生产方是 SCENE，请求号是载荷里的礼单号。入账发给受赠方、退款发给送礼方，两者共用 SCENE 生产方也不会撞号。
- **鉴权**：与 `FetchItems` / `AckItems` 是同一个 scene 主体、同一把密钥（`MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE`）。签名绑定方法名，拿 Fetch 的签名调它会被拒。带玩家会话元数据的调用一律拒：这是服务间接口，客户端调不到。
- **回执**：收件箱用同一把密钥、以 `inbox` 的身份签 `方法名 + "/reply"`，回执里带请求摘要。scene 只认摘要对得上、签名验得过的回执。理由是「角色已删除」「签发已过期」会让送礼方退款，能伪造一条就能凭空铸出灵石。
- **做不出结论时**：角色归属核不了、存储出错，收件箱一律回 gRPC Unavailable，不带回执。scene 记结局未知，退避后重投，不退款。
  **2026-12-22 修订**：角色归属这一次核不了（冻结、目录读不到）改回 `Aborted`；存储出错、超时仍回 `Unavailable`。scene 对两种的处置不变。原因见 §7.12 第 1 条。
- **为什么不由某个 Go 服务代投**：代投方要么只转发，多一跳，也多一处要签名、要核回执，恰好一次的合同一点没变；要么自己再落一份发件箱，和送礼方存档里的待投递记录重复，两份还要对账。scene 本来就是收件箱的已鉴权调用方，直投最短。
- **配置**：`go/player_inbox/etc/player_inbox.yaml` 的 `EnqueueTypes` 加上 `COSMETIC_GIFT_CREDIT` 与 `COSMETIC_GIFT_REFUND`。两者必须一起开：只开入账的话，被拒的到账就退不了款，所以白名单解析（`config.ParseEnqueueTypes`，启动校验与装配都经它）对「有入账、没退款」直接拒启（2026-12-21 复核时补上，此前只写在注释里）。`COSMETIC_GIFT_REVOKE` 当时没有生产者、没开；同日补上撤回链之后也开了，并且有入账就必须有撤回，否则拒启（§7.3）。`IgnoreContentMethods` 加了这个方法：正文是礼单和送礼方名字，签名也不该进日志。
- **紧急停赠礼用 RPC 热关停，不要撤 `EnqueueTypes`**：撤掉之后收件箱回 `kPlayerInboxDisabled`，scene 记结局未知并告警，礼单留在送礼方存档里一直重投，灵石既到不了对方也退不回来。要停就关送礼方法本身，目标 `SceneAppearanceClientPlayer/SendCosmeticGift`（键格式与写法见 [rpc-kill-switch.md](rpc-kill-switch.md) §4、§6）：新单进不来，已扣的礼单照常投完。

### 6.3 结局映射的落码

`ClassifyCreditReply(callOk, reply, 请求摘要, 密钥, 现在)` 是纯函数，表与 §2.3「结局映射」逐行一致：

| 收到的 | 结局 | 告警 |
|---|---|---|
| 调用失败、超时，或收件箱回 gRPC 错误（不带回执；2026-12-22 起角色核不过回 `Aborted`，存储出错回 `Unavailable`） | 未知 | 否 |
| 回执摘要对不上、签名验不过、密钥为空 | 未知 | 是 |
| tip 0（新建或 DUPLICATE，含过户之后按收据答的） | 已收下，删记录 | 否 |
| `kPlayerInboxRoleRemoved`（29015） | 终局拒绝：对方角色没了，退款 | 否 |
| `kPlayerInboxIssuedOutOfWindow`（29006） | 签发已过期；scene 另按 7 天加 1 小时复核才退款（§2.3 第 3 条） | 否 |
| `kPlayerInboxFull`（29007） | 未知，退避重投 | 否 |
| `kPlayerInboxPlayerNotFound`（29002） | 未知：「玩家存在」排在查收据之前，证明不了没收过（§5.1 F2） | 是 |
| `kPlayerInboxIdempotencyConflict`（29008） | 未知：同号不同正文，只能是代码错 | 是 |
| `kPlayerInboxDisabled`（29000） | 未知：`EnqueueTypes` 没开 | 是 |
| 其他 tip | 未知 | 是 |

告警打 ERROR `metric=cosmetic_gift_credit_reply_alarm reason=…`；不告警的未知打 INFO。scene 签不了名（没配密钥）或挑不到收件箱节点时，当场回结局未知，分别打 ERROR `reason=cannot_sign` 与 WARN `reason=no_sendable_inbox_node`。

### 6.4 好友核对：送礼分两段

1. **送礼请求**：参数 → 请求账本（重放直接回原结果）→ 渠道与区服闸（12-22 从查账之前挪过来，§6.12 第 1 条）→ 在途检查 → 预检（标的、报价、本周次数、发件箱名额、余额）→ 登记在途 → 问 friend → 回 `pending = true`。这一段**一分不扣**。
2. **friend 的答复**回到 scene 主线程，回调只按值带玩家号和令牌：
   - 令牌对不上（人走了，或已被新请求顶替）就丢弃；
   - 查不通回 `kCosmeticGiftServiceUnavailable`，有拉黑或不满 7 天回 `kCosmeticGiftNotFriend7Days`；
   - 查过了就**重跑账本与预检**（等的这几秒里余额、本周次数、报价都可能变），然后扣灵石、写待投递记录、记账本、请求存盘，与改造后的同步版本同一帧完成。
3. **结果推送** `NotifyCosmeticGiftSendResult`：成交带礼单号、扣了多少、余额、本周次数；失败带 tip。

- **在途**：每名玩家同时只有一次，存在 scene 线程局部的表里（按玩家号）。同一请求号重发回 `pending`，同号换了内容回参数错，别的请求号回 `kRateLimitExceeded`。实体销毁时丢掉。30 秒还没回调就当它丢了，下一次送礼不再被它挡住（`kCosmeticGiftSocialCheckStaleSec`）；friend 的调用截止是 6.5 秒，正常走不到这一步。
- **客户端**：收到 `pending` 就保持「正在发送」，推送按请求号认单。10 秒没等到，用同一个请求号重发（服务端按账本重放或再回 `pending`，不会扣两次）。重发 6 次还没结果就放开按钮、提示稍后再试，之后才到的成交推送会补一条成交提示并重拉快照（12-22 起，§6.11）。
- **「对方已拥有」不再在送礼前查**：要读受赠方的存档，而他可能在别的节点或不在线。改由受赠方执行器判，拒收之后收件箱退款（§2.3 第 4 条），`GiftSocialVerdict.targetAlreadyOwned` 删了。
- **为什么不同步等 friend**：scene 主线程不能阻塞，RPC 处理函数同步回不了异步结果。**为什么先查后扣**：查不通、查不过都不该动钱；先扣后查就要多一条退款路径。
- **水平扩展**：在途表存在玩家所在的 scene 节点上，玩家同一时刻只在一个节点。friend 是全服一个池，随机挑实例，这是只读查询，没有状态。
- **部署**：scene 的发现集合加 `FriendNodeService.rpc`（`bin/etc/base_deploy_config.yaml`、`k8s_deploy.ps1` 生成的 node-config、`cpp/nodes/scene/main.cpp`）。`GrpcClient.CallDeadlineMs.FriendNodeService = 6500`，即 friend 的 zrpc Timeout 4000 + 2000 + 500，部署门禁 `Assert-GrpcClientDeadlineBudget` 会核对。friend 的 gRPC 准入名单加上 scene 的三种 app。它是弱依赖，不进 DependencyGate：friend 不在时送礼回「服务不可用」，一分不扣。

### 6.5 发行渠道合规闸（策划 M-8）

- **一张表，三处实现**：开放的是海外 iOS、海外 Android、Steam PC；不开放的是微信、抖音无版号小游戏，以及没声明渠道（0）。三处是客户端 `ClientDistributionPolicy.Resolve` 的 `GiftingEnabled`、Go `go/payment/internal/channel/steam_dlc.go` 的 `ResolveDistributionPolicy`、scene 的 `IsCosmeticGiftClientChannelOpen`。改一处要三处一起改；客户端用例 `CosmeticGiftChannel_MatchesTheDistributionPolicyGiftingSwitch` 对照了客户端与 scene 两张表。
- **客户端**：入口按 `GiftingEnabled` 隐藏（原来就有；12-22 起还要本区开放，§6.11）；`AppearanceClient.SendCosmeticGift` 调用前再挡一次（文案 `GAME_APPEARANCE_0160`）；请求带上 `client_channel`。
- **服务端**：`client_channel` 不开放就回 `kFeatureUnavailable`（12-22 起本区没开放也一样，§6.11），打 WARN `metric=cosmetic_gift_channel_refused`。这道闸排在查账之后、好友校验之前：新的送礼不发校验、不扣（12-22 从查账之前挪过来，§6.12 第 1 条）。旧包不带这个字段，读出来是 0，同样拒。没有新加 tip：合规的包走不到这里。
- **边界**：渠道是客户端自报的，与激励视频的 `client_platform` 同一做法，改过的包可以冒充 Steam。M-8 要防的是上架的包露出赠礼入口，这一层由客户端保证；服务端这道闸挡的是旧包和配错渠道的包。12-21 时把更硬的一层（策划 M-8 的「区服发行模式开关」）记成不在本轮范围；**2026-12-22 修订：已补上**，按区配置、缺省关，不靠客户端自报，见 §6.11。

### 6.6 撤回（渠道拒付）：来源与缺口

> 2026-12-21 修订：下面「缺的三样」同日已补上，做法见 §7。本节保留当时的查证。

**查到的来源。** 渠道撤销付款之后，payment 的修订号变成奇数，商城写扣回待办，trade 的官方合同扣回发放（`TX_PAYMENT_REVERSAL`，[payment-recharge.md](payment-recharge.md) §22.5～22.6）。灵石充值包发的是货币，扣回扣的是买家**现在**的灵石；扣不到（已经花掉，比如拿去送了礼）就转人工、不透支。人工按渠道拒付流程处置原账号，合同用 `close-as-is` 核销。

**断在哪。** 灵石可以互相替代，扣回只知道「这个人欠了多少灵石」，不知道哪几张礼单花的是这笔钱。要从送礼方找到他送出的礼单和受赠方，今天没有地方可查：

- 送礼方存档里的待投递记录，在对方收下之后就删了；
- 流水（Kafka → data_service → MySQL）记了送礼扣款，但没有受赠方。它的关联号原来是客户端请求号，和退款流水（礼单号）对不上。这一处本轮已改：送礼扣款流水的关联号改成礼单号（`player_appearance.cpp` 的 `CommitCosmeticGift`），送礼、退款、撤回三种流水按同一个号对得上；
- 受赠方收件箱里有永久收据，载荷里也有送礼方，但表按受赠方分片，没有按送礼方的索引（TiDB 约束：索引都以 shard 开头）。

**缺的三样，归属与阶段。**

1. **按送礼方查礼单的台账**（策划写的 `player_cosmetic_gift_log`）。建议放在收件箱库，由入账事务同一次提交写一行：送礼方分片、礼单号、受赠方、标的、金额、签发时刻。收件箱是唯一同时知道「收下了」和「谁送给谁」的地方，同一事务写就不会漏写、也不会多写。归 player_inbox。
2. **撤回的生产方**。运维或客服在 gm-admin 按台账挑礼单（某个送礼方、某个时刻之后），经收件箱运维接口入箱 `COSMETIC_GIFT_REVOKE`。它的请求号要另取永久 ID（礼单号放进载荷），或者另用一个生产方，否则会和入账的（受赠方, SCENE, 礼单号）撞成内容冲突（§2.5 第 3 条）。归 gm-admin 与 player_inbox。触发是人工的：策划 M-4 写的就是「风控 / 客服撤销链」，拒付之后要先由人确认是黑卡还是误判。
3. **执行器的两处遗留**：撤回形象时没有别的形象可回落，该落到哪个默认形象；撤回穿戴中的形象时要广播（§2.5 第 3 条）。归 scene。

**阶段：开放赠礼的渠道开始真钱收款之前，必须接上。** 今天开放赠礼的三个渠道（海外 iOS、海外 Android、Steam）都属批次 B5，收款还没接（Steam DLC 核验也还没有生产调用方，§3）。项目没上线，没有存量风险。到了 B5 开收款时如果还没接上，先把 §6.5 那张表里这三个渠道的赠礼关掉（三处一起改、重新发包），不能带着这个缺口开收款。否则就是策划 M-4 的情形：黑卡充值、送礼给大号、再拒付，钱追不回来。

### 6.7 漏洞分析（这次改动本身）

| 风险 | 怎样挡住 |
|---|---|
| 伪造「角色已删除」或「已过期」回执，骗送礼方退款 | 回执签名加请求摘要（§6.2） |
| 签名有效期内重放入账请求 | 收件箱按（受赠方, SCENE, 礼单号）判重，回 DUPLICATE；签名绑定方法，跨方法重放被拒 |
| 同一请求号扣两次 | 账本重放；在途时回 `pending`；校验回来先重跑账本再扣 |
| friend 或收件箱的回调丢了 | friend：30 秒放行（§6.4）；收件箱：原有的 30 秒记结局未知（`kCosmeticGiftDispatchTimeoutMs`） |
| 回调到时玩家实体已经销毁 | 两个回调都只按值带玩家号、礼单号、令牌，回来时重新查实体；有单测 |
| 密钥没配 | scene 签不了名：入账记结局未知、打 ERROR、不退款。收件箱没配 scene 密钥：这个方法回 Unavailable |
| 截止时间预算 | 收件箱 6000 毫秒 < 投递超时 30 秒；friend 6500 毫秒 < 在途期限 30 秒 |

### 6.8 改动与用例

- **proto**：`proto/player_inbox/player_inbox.proto`（方法与请求、应答）；`proto/scene/player_appearance.proto`（`CosmeticGiftClientChannel`、`SendCosmeticGiftRequest.client_channel = 7`、`SendCosmeticGiftResponse.pending = 8`、`CosmeticGiftSendResultNotify` 与推送方法 `NotifyCosmeticGiftSendResult`）。
- **Go**：`go/player_inbox/internal/server/player_inbox_server.go`（`SceneCaller`、`EnqueueCosmeticGiftCredit`）、`internal/inbox/store_enqueue.go`（`Store.EnqueueCosmeticGiftCredit`）、`player_inbox.go`（装配）、`etc/player_inbox.yaml`（`EnqueueTypes`、`IgnoreContentMethods`）。
- **C++**：新文件 `cpp/libs/services/scene/player/system/cosmetic_gift_remote.{h,cpp}`（入账投递、friend 查询、两个答复分类函数）；`player_appearance.{h,cpp}`（两段式送礼、渠道闸、生产注入、流水关联号）；`appearance_rules.h`（`kCosmeticGiftSocialCheckStaleSec`）；`cpp/nodes/scene/main.cpp`（发现 friend）；scene 的 `CMakeLists.txt`、`scene.vcxproj`、`scene.vcxproj.filters`。
- **部署**：`bin/etc/base_deploy_config.yaml`、`tools/scripts/k8s_deploy.ps1`（前缀、截止门禁、准入名单）。
- **客户端**（`mmorpg-client`，没有动它的 git）：`Assets/Scripts/Game/Appearance/AppearanceClient.cs`。
- **用例**：
  - C++ `CosmeticGiftExactlyOnceTest`：新增 `SocialCheckRunsBeforeAnyDeductionAndTheResultIsPushed`、`StateChangedDuringTheSocialCheckIsRecheckedBeforeDeducting`、`SocialCheckAnswerAfterThePlayerLeftIsIgnored`、`LostSocialCheckAnswerStopsBlockingAfterTheStaleLimit`、`UnlicensedOrUndeclaredClientChannelsCannotGift`；`PendingRecordsWaitWhileTheDispatcherIsNotWired` 改写成 `ProductionDispatcherThatCannotSendKeepsTheGiftPending`；`RefusedSendsDeductNothingAndLeaveNoPendingDelivery` 补了拉黑、查不通、发不出三种情形。新增 `CosmeticGiftRemoteTest` 的三条：`CreditReceiptsAreTrustedOnlyWhenSignedByTheInboxForThisRequest`、`CreditReceiptTipsMapToTheDesignOutcomes`、`SocialRepliesAreUsableOnlyWithoutAnError`。`cross_zone_test` 的 `discovery_set_test.cpp` 跟着改了 scene 的发现集合。
  - Go：`player_inbox_server_test.go` 的 `TestGiftCreditRequiresSceneProofAndSignsTheReceipt`、`TestGiftCreditFailuresCarryNoReceipt`、`TestGiftCreditUnavailableWithoutSceneKey`；`gift_refund_test.go` 的 `TestEnqueueCosmeticGiftCreditRejectsPayloadWithoutGiftID`；`config_test.go`（`EnqueueTypes`、`IgnoreContentMethods`）。
  - 部署契约：`k8s_deploy_contract.tests.ps1` 新增「好友：node-config 与 bin/etc 都含 FriendNodeService.rpc…」一条，截止门禁的夹具补上 friend 的服务 yaml，friend 准入名单那一行加上 scene。
  - 客户端 EditMode：`AppearanceClientTests` 的 `CosmeticGift_PendingWaitsForThePushedResultAndUnlicensedPackagesNeverSend`、`CosmeticGiftChannel_MatchesTheDistributionPolicyGiftingSwitch`；原来的端到端用例补了推送消息号。

### 6.9 交给 Gemini 的步骤

提交前跑一遍。红了把第一条报错原文交回 Claude Code；跳过不算通过。

1. 生成：`pwsh tools/scripts/dev_tools.ps1 -Command proto-gen-run`。生成器会给 `player_appearance_handler` 补 `NotifyCosmeticGiftSendResult` 的空处理函数。之后跑 `python tools/scripts/check_commit_completeness.py`；`robot/vendor` 报过期就在 `robot` 目录跑 `go mod vendor`。
2. 客户端（同级 `mmorpg-client`）：`tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`tools/client_compile_check.ps1`，再跑 EditMode 的 `AppearanceClientTests`。
3. Go：`cd go/player_inbox; go build ./...; go vet ./...; go test ./... -count=1`。再带 `PLAYER_INBOX_TEST_MYSQL_DSN`（一次性库）和 `PLAYER_INBOX_REQUIRE_MYSQL_TESTS=1` 跑 `go test -tags integration ./internal/inbox/... -count=1`。
4. C++：编 scene、`bag_test`、`cross_zone_test`。跑 `bag_test --gtest_filter=CosmeticGiftExactlyOnceTest.*:CosmeticGiftRemoteTest.*` 和 `cross_zone_test --gtest_filter=DiscoverySetTest.*`。
5. 部署契约：`pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`。
6. 冒烟（本地栈起 friend、player_inbox、scene）：两名玩家互为好友满 7 天（好友关系的建立时间要往前造），客户端渠道用 Steam 或海外 Android，送一份外观：
   - 先回「已受理」，几秒内收到成交推送，余额和本周次数对上；
   - 受赠方收到外观，送礼方存档里的待投递记录随后删掉；
   - 收件箱 `EnqueueCosmeticGiftCredit` 有调用，scene 日志有 `metric=cosmetic_gift_sent`，没有 `cosmetic_gift_credit_reply_alarm`；
   - 把客户端渠道切成微信小游戏：界面不显示入口；直接调用时服务端回 `kFeatureUnavailable`，日志有 `cosmetic_gift_channel_refused`；
   - 停掉 friend 再送：回「服务不可用」，一分不扣。

### 6.10 Java 版

待做，记在 Java 仓 `PARITY.md`「2026-12-21 好友赠礼生产接线」一条。

### 6.11 区服发行开关与客户端可见位（策划 M-8 的另一半；2026-12-22；未生成、未编译、未运行）

**需求。** 策划 M-8 写的是「服务端按客户端渠道 + 区服发行模式开关下发功能可见位」。12-21 只做了渠道那一半（§6.5）。缺了另一半有两个后果：

- 渠道是客户端自报的，改过的包说自己是 Steam，在无版号的区也能送礼；
- 要关掉一个区的赠礼，只能改三处渠道表再重新发包，或者用热关停，而热关停没有「按区」的范围。

**做法。** 每个区一个布尔值，缺省关。

| 环节 | 怎么取 |
|---|---|
| K8s 区服清单（`-ZonesConfigPath`，缺省 `deploy/k8s/zones.json`） | 每个区可以写 `cosmeticGiftSendEnabled: true`，不写就是关。`all-up` 和 `zone-up` 读同一份文件，`zone-up` 按区名加区号认本区，认不出就按关并告警 |
| node-config 里的 `game_config.yaml` | 部署脚本给每个区写明 `cosmetic_gift.send_enabled`，不从仓库的 `bin/etc/game_config.yaml` 复制 |
| scene | 启动时读进 `GameConfig.cosmetic_gift.send_enabled`；缺段、缺键都是 false |
| 送礼请求 | 本区关着，或者客户端渠道不开放，新的送礼都回 `kFeatureUnavailable`：不问好友、不扣灵石。这道闸排在查账之后，已经成交的那一单重发仍回成交。两种原因看日志里的 `zone_send_enabled` 与 `client_channel` |
| 角色形象快照 | `PlayerAppearanceInfo.cosmetic_gift_send_enabled`（字段 36）告诉客户端本区开不开 |
| 客户端 | `AppearanceClient.CosmeticGiftAvailable`：协议齐全、本包渠道开放、快照说本区开放，三样都满足才为真。衣柜的两个按钮、游历手记的按钮、赠礼弹窗、发请求之前都用这一个判断。没拿到快照时不显示入口，已经点到的提示稍后再试，不说没开放 |
| 本机 | `bin/etc/game_config.yaml` 写 `true`，冒烟能走送礼；Docker 调试栈（`prepare_docker_debug.py`）从这份文件生成，也是开。正式环境只有 K8s 一条路，不读它的这个值 |

三条规矩：

1. **只挡新的送礼。** 已成交那一单的重发、发件箱投递、入账、退款、撤回都不看这个开关。已经扣了灵石的单照样走到终点，否则关一次开关就把玩家的钱卡在半路。
2. **按玩家当时所在的 scene 节点那个区判**，不按归属区。跨区会换 gate，客户端重连并重拉快照，入口跟着新区走。收礼不看开关：它不是付款入口。
3. **改了要滚动 scene 才生效**（C++ 节点只在启动时读配置）。要立刻停，用热关停关 `SceneAppearanceClientPlayer/SendCosmeticGift`（§6.2 末条），再改清单、滚动，然后撤掉热关停规则。

**水平扩展。** 它是启动时读入的只读配置：同区所有 scene 副本挂同一份 ConfigMap，请求路径上不读共享状态、不发 RPC，加减副本什么都不用改。滚动期间新旧副本取值不同，最坏是多收或少收几单送礼；收下的每一单仍按 §2.3 走完，不会错账。

**没选的做法。**

| 做法 | 为什么不选 |
|---|---|
| 拿热关停当这个开关 | 没有按区的范围；规则写坏、读不到时是放行；它的设计就是止血阀，不是资格判定（[rpc-kill-switch.md](rpc-kill-switch.md)） |
| 从登录会话认渠道，代替客户端自报 | 微信、抖音登录认得出，账号密码和开发登录认不出，还要改登录会话与进场的协议。运维真正掌握的事实是「这个区按什么资质发行」，按区配就够 |
| 做成命令行参数 | 参数不粘滞。例行发 C++ 包（`k8s-release-zone` 也走 `zone-up`）漏传一次，就把开着的区悄悄关掉。收件箱消费端开关原来就是这么被关掉的 |
| 像 `player_inbox` 段那样从 `bin/etc/game_config.yaml` 整段复制 | 所有区只能有一个值；本机要 `true`，照抄就成了缺省开 |
| 用「每周上限 = 0」表示关 | 一个字段两种意思，客户端分不清「本区不开」和「本周送满了」 |
| 定一个「发行模式」枚举，各功能自己推 | 今天只有赠礼读它。真钱充值在 payment 有自己的开关（部署不给 `-PaymentConfigPath` 就没有收款渠道）。以后再有功能要按区关，照这样加一个布尔值 |

**漏洞分析。**

| 风险 | 怎样挡住 |
|---|---|
| 新开的区忘了配 | 缺省关。部署输出里每个区有一行 `Cosmetic gift sending: zone=… enabled=…` |
| 把「关」写成字符串 `"false"` | PowerShell 把它转成布尔会得到真。脚本不做转换，只收真正的布尔值，别的写法在任何写操作之前拒绝；有契约用例 |
| `zone-up` 的区名对、区号不对，或者漏带 `-ZonesConfigPath`、用了不含本区的清单 | 认不出本区就按关，并打 `[CosmeticGift]ZoneNotListed:` 告警，写明带上哪份清单重跑 |
| 改过的包冒充开放的渠道 | 无版号的区开关是关的，冒充也送不了。开放的区里仍按客户端自报判 |
| 客户端还显示着入口，服务端已经关了 | 只在滚动期间短暂出现；服务端拒收，一分不扣 |
| 关了开关，已付款的单没人管 | 开关只在送礼入口判，投递与退款不受影响；有单测 |

**顺带修的一处：已经成交，客户端却没说。** 客户端重发到上限还等不到结果，会放开按钮、提示「稍后再试」。成交推送如果在那之后才到（或者断线重连之后才到），原来只悄悄重拉快照，玩家以为没送成，很可能再付一次。现在补一条成交提示，写明花了多少灵石、本周送了几次，再重拉快照。

**改动与用例。**

- 协议：`proto/common/base/config.proto`（`GameConfig.cosmetic_gift = 13`）、`proto/scene/player_appearance.proto`（字段 36）。
- C++：`cpp/libs/engine/config/config.cpp`（`readGameConfig`）、`cpp/libs/services/scene/player/system/player_appearance.cpp`（`FillInfo`、`SendCosmeticGift` 开头的闸）。
- 配置与部署：`bin/etc/game_config.yaml`、`tools/scripts/k8s_deploy.ps1`（`Get-ZonesFromJson`、`Get-ZoneUpCosmeticGiftSendEnabled`、`New-NodeConfigMapYaml`、`Apply-Zone`）、`deploy/k8s` 的样例与 README。
- 客户端：`AppearanceClient.cs`、`AppearanceUiRoot.CelebrationAndGift.cs`、`TravelPassUiRoot.cs`、`TravelPassWindow.cs`。
- 用例：
  - `bag_test` 的 `CosmeticGiftExactlyOnceTest.ClosedZoneRefusesNewGiftsButStillSettlesPaidOnes`；
  - `configuration_table_test` 的 `GameConfigCosmeticGift.*` 两条；
  - `k8s_deploy_contract.tests.ps1`「好友外观赠礼按区开放…」一条：缺省关、两个区各取各的、`zone-up` 按区名加区号取、带引号的值被拒；
  - 客户端 `AppearanceClientTests.CosmeticGift_PendingWaitsForThePushedResultAndUnlicensedPackagesNeverSend` 补了三段：本区没开放、本区开放之后入口出现、放弃等待之后才成交要提示。

**交给 Gemini**（和 §6.9 一起跑，红了把第一条报错原文交回 Claude Code，跳过不算通过）：

1. `pwsh tools/scripts/dev_tools.ps1 -Command proto-gen-run`；客户端跑 `tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`tools/client_compile_check.ps1`，再跑 EditMode 的 `AppearanceClientTests`。
2. 编 scene、`bag_test`、`configuration_table_test`；跑 `bag_test --gtest_filter=CosmeticGiftExactlyOnceTest.*` 与 `configuration_table_test --gtest_filter=GameConfigCosmeticGift.*`。
3. `pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`。
4. 冒烟加一步：把本机 `bin/etc/game_config.yaml` 的 `send_enabled` 改成 `false`、重启 scene，衣柜与游历手记都不显示赠礼按钮；改回 `true` 再重启，按钮回来。改完要还原，别提交成 `false`。

**Java 版**：待做，记在 Java 仓 `PARITY.md`「2026-12-22 好友赠礼区服发行开关」一条。

### 6.12 第二遍自查：能不能送、卖多少钱，和自己买看同一份配置（2026-12-22；未生成、未编译、未运行）

12-21、12-22 的赠礼改动从头又查了一遍：把「自己买」和「送人」两条路的条件逐项对照，再看每个失败分支客户端说了什么。查出七处，当天改完。

| # | 问题 | 后果 | 改法 |
|---|---|---|---|
| 1 | 渠道与区服那道闸排在查账之前 | 灵石已扣、成交推送丢了，这期间本区关了赠礼：客户端用同一个请求号重发，得到「没开放」，玩家以为没送成 | 闸挪到查账之后、好友校验之前。已成交的重发照账本回成交，新的送礼照样拒 |
| 2 | 断线重连之后快照还没到，点赠礼提示「当前平台没开放」 | 说法是错的，玩家以为永远不能送 | 没有快照时提示稍后再试；有快照且没开放，才说没开放 |
| 3 | 手记窗口开着时，赠礼按钮不跟着快照变 | 没开过衣柜、直接开手记的玩家一直看不到按钮；本区关了之后按钮也不消失 | 开窗口时没有快照就去拉；能不能送变了就重画 |
| 4 | `zone-up` 用了不含本区的区服清单，不声不响按关渲染 | 一次例行发包就把开着的区关掉，没人知道 | 仍然按关（缺省安全），同时打 `[CosmeticGift]ZoneNotListed:` 告警，写明带上哪份清单重跑 |
| 5 | 手记典藏不看售卖期 | 过了售卖期、自己买不到的那一期，还能买来送人 | 送礼和自己解锁用同一个售卖期判断 |
| 6 | 外观的赠礼价写在三处：C++ 常量、客户端字面量、百宝阁配置 | 策划在百宝阁改价或下架，送礼仍按旧价收。就算同时改了 C++ 常量，客户端还在用旧价下单，每次都被拒成「标价已更新」，要等客户端发版 | 价只记在百宝阁一处，服务端算好随快照下发，客户端照着显示、下单原样回传 |
| 7 | 送不了的也显示赠礼按钮：不能用卡解锁的形象、收绑定灵石的手记、停用了但自己解锁过的手记 | 选完好友、点了确认才被拒 | 快照里的赠礼价为 0 就不显示按钮 |

第 5、6、7 条今天还没有玩家碰得到（六期手记都不限售卖期、都收真实灵石，百宝阁的价和原来的常量相同），策划第一次改价或给手记排期就会碰到。

**一条规矩：自己现在买不到的，也不能送；价只有一处，由服务端算。**

| 标的 | 能送的条件 | 价 |
|---|---|---|
| 永久形象 | 启用，且能用卡解锁（`card_unlockable = 1`） | 百宝阁单卖角色形象卡的现价 × 解锁要的张数（`AppearanceRule`） |
| 灵宠幻化、技能特效、排面装饰 | 启用，且有解锁卡（专属获取的没有） | 百宝阁单卖这张卡的现价 × 这一行要的张数 |
| 手记典藏 | 这一期启用、在售卖期内、收真实灵石 | 这一期的典藏售价 |

- **「百宝阁单卖」只认人人随时买得到的那一行**：在售、在售卖期内、收真实灵石、一份只有一张这种卡、不限购、不限等级。几行都符合取最低，一行都没有就是 0，不能送。
- **限购、限等级的特价不算。** 送礼不走限购计数，算进来就变成人人每周都能照特价送；低等级玩家也能借别人的赠礼绕过等级限制。
- **五个快照字段，0 都表示现在不能送**：`PlayerAppearanceInfo.character_gift_price_diamond`（37），`ShowcaseCosmeticEntry`（15）、`PetCosmeticEntry`（16）、`SkillVfxCosmeticEntry`（18）的 `gift_price_diamond`，`TravelPassSnapshot.premium_gift_price_diamond`（35）。填快照和判能不能送用同一个函数：外观是 `player_appearance.cpp` 的 `CosmeticGiftPriceDiamond`，手记是 `PlayerTravelPassSystem::PremiumGiftPriceDiamond`。
- **玩家看到的价过期了**：服务端回「标价已更新」，客户端重拉快照，再点就是新价；已经下架的回「不支持当前目标」，重拉之后按钮消失。手记的价在重新打开窗口时更新。等好友校验的几秒里改了价也一样：回来会重算，对不上就拒，不会按另一个价扣。
- **受赠方那一侧只看启用，不看售卖期和价。** 灵石是在能买的时候付的，受赠方离线几天才上线，不该因为过期被拒。整个停用的才拒收并退款（§7.12）。
- **战斗中可以送。** 送礼只扣灵石，不动背包；战斗快照里没有货币，结算按差额加减、不整份回写，两边碰不到同一份数据。月卡开通是同一口径（[afk-monthly-card.md](afk-monthly-card.md)）。手记窗口在战斗中把按钮都置灰，那是那个窗口自己的做法。

**水平扩展。** 价只由配置表决定，每个 scene 副本读自己内存里的那一份，不读共享状态、不发 RPC，加减副本什么都不用改。热更期间各副本可能差几秒，玩家换到另一个副本报价对不上，只会被要求重新确认。

**没选的做法。**

| 做法 | 为什么不选 |
|---|---|
| 保留 C++ 常量，启动时核对它和百宝阁相等 | 策划改一次价，scene 就起不来 |
| 客户端按本地的百宝阁表算价 | 服务端热更改价时客户端的表还是旧的，算出来永远对不上，每次都被拒 |
| 客户端拿百宝阁的商品快照算价 | 「认哪一行」的规则要在两端各写一遍，迟早写得不一样 |
| 手记由客户端按币种、起止时间自己判 | 先这样写过。规则成了两份，而且停用了但自己解锁过的那一期判不出来：快照里没有启用位。改成服务端直接给价，客户端那段判断整个删了 |
| 每件外观配一个对应的商品号 | 形象卡是通用卡，和商品不是一一对应；还多一处要策划维护的引用 |
| 外观表里加一列赠礼价 | 又多一处价，正是这次要消掉的问题 |

**漏洞分析。**

| 风险 | 怎样挡住 |
|---|---|
| 策划上了一个限购的低价行 | 不算数，赠礼价不变 |
| 热更把解锁卡下架 | 价变 0：按钮消失，硬发回「不支持当前目标」，一分不扣 |
| 客户端报一个更低的价 | 报价只用来核对，扣多少由服务端算；对不上就拒 |
| 乘出来的价溢出 | 单价上限 10 亿，张数上限 99，够不到 64 位的边；入账那一侧只收 0 到 `INT64_MAX` 之间的金额 |
| 快照变大 | 每行多一个整数，一份快照多不到 1 KB |
| 礼单在途时价变了 | 待投递记录在扣款那一刻就写死了金额，退款退的是实付 |

**改动与用例。**

- 协议：`proto/scene/player_appearance.proto`（37、15、16、18）、`proto/scene/player_activity.proto`（35）。
- C++：`player_appearance.cpp`（`CosmeticGiftPriceDiamond`、`FillInfo`、送礼预检、闸的次序）、`player_travel_pass.{h,cpp}`（`PremiumGiftPriceDiamond`、`FillSnapshot`）、`appearance_rules.h`（四个价格常量删掉）。
- 部署：`tools/scripts/k8s_deploy.ps1` 的 `Get-ZoneUpCosmeticGiftSendEnabled`。
- 客户端：`AppearanceClient.cs`、`WardrobeCosmeticModels.cs`、`AppearanceUiRoot.CelebrationAndGift.cs`、`TravelPassUiRoot.cs`、`TravelPassWindow.cs`。
- 用例：
  - `bag_test` 的 `CosmeticGiftExactlyOnceTest`：新增 `GiftPriceAndAvailabilityFollowTheShop`（四类外观取价、改价、下架、限购、限等级、过期、绑定灵石）和 `TravelPassIsGiftableOnlyForRealDiamondsInsideItsSaleWindow`（送礼人自己先解锁，再逐项比对快照与送礼判定）；`ClosedZoneRefusesNewGiftsButStillSettlesPaidOnes` 补了关区之后重发已成交的那一单。夹具把 307 号商品的价钉在 80，策划改价不会弄红用例。
  - `k8s_deploy_contract.tests.ps1`：认不出本区时有告警，认得出时没有。
  - 客户端 `AppearanceClientTests`：新增 `GiftPrices_ComeFromTheServerSnapshotAndZeroMeansNotGiftable`；没有快照与没开放是两种提示。

**交给 Gemini**（接着 §6.11 的步骤，红了把第一条报错原文交回 Claude Code，跳过不算通过）：

1. **服务端和客户端的协议都要重新生成。** 12-22 07:44 那一次只含字段 36，不含这五个；不重新生成，scene、`bag_test` 和客户端都编不过。
2. 客户端 EditMode 跑 `AppearanceClientTests` 和 `TravelPassClientTests`。
3. 冒烟加两步，做完都要还原配置：
   - 把百宝阁 307 号「排面装饰券」的价改掉并热更，衣柜里排面装饰的赠礼价跟着变，按新价扣；再把它下架，排面装饰的赠礼按钮消失，别的外观还在。
   - 用一个已经解锁某期手记的号，把那一期的结束时间改到过去并热更，重新打开手记，赠礼按钮消失。

**Java 版**：待做，补在 Java 仓 `PARITY.md` 同一条里。**Python 版**停在更早的移植：快照不带字段 36，客户端不显示赠礼入口，等于关着；对齐时按 §6.11 和这一节一起做。

## 7. 渠道拒付撤回链（2026-12-21；未生成、未编译、未运行）

负责人 12-21 要求当天补上 §6.6 列的缺口。做法沿用策划 M-4：风控或客服确认是黑卡、恶意退款之后，按送礼方挑礼单发起撤回，收件箱把撤回投给受赠方，scene 清掉受赠方的拥有位并寄一封说明信。撤回由人发起，付款撤销不会自动触发它（§7.7 第 1 条）。代码在 Opus 5.5 上写，要用最高档模型独立复核。（2026-12-22 已复核，查出的问题已改，见 §7.12；下文有改动的地方就地标了「修订」。）

### 7.1 需求与结论

| 需求 | 结论 |
|---|---|
| 从送礼方找到他送出的礼单和受赠方 | 收件箱库新表 `player_inbox_gift_ledger`（赠礼台账），与到账条目同一事务写一行，按送礼方分片（§7.2） |
| 人工确认之后发起撤回 | 收件箱运维接口 `RevokeCosmeticGifts`。先演练，列出礼单、算出计划摘要；再带双人复核批准记录按摘要发起。后台目录加这条命令（§7.3） |
| 只撤真到了受赠方手里的礼 | 撤回循环先看到账条目的终局。收下了（APPLIED）才投撤回；被拒收或作废的礼已经退了款，不用撤；结局未知转人工（§7.4） |
| 撤回不和入账撞号 | 新生产方 `INBOX_GIFT_REVOKE = 5`，请求号 = 礼单号（§7.4） |
| 撤回不挡受赠方注销，并且排在到账之后 | `COSMETIC_GIFT_REVOKE` 从 GM 处置域挪到赠礼域（§7.6） |
| 穿着被撤的形象，又没有别的形象可换 | 回落到第一个开放的初始形象（§7.5） |
| 周围玩家看到外观变化 | 永久形象变了、又没有试用中的形象时广播（§7.5） |
| 受赠方知道为什么被收回 | 说明信与撤回同一次存盘写进待寄邮件，存盘提交之后寄出（§7.5） |

### 7.2 赠礼台账

- **一行一张礼单**。主键是（送礼方分片, 送礼方, 礼单号）。列有：
  - 受赠方、标的（种类与编号）、付的灵石；
  - 到账条目的签发时刻（送礼方扣款的时刻）、入箱时刻；
  - 撤回状态那一组列（§7.4）。
- **写在哪**：`Store.EnqueueCosmeticGiftCredit` 经 `Enqueue` 的事务钩子 `inTx` 写，和到账条目同一个事务提交。
  - 钩子只在新建条目时调用。DUPLICATE、角色已删除、满箱这些不建条目的结局都不写。
  - 用 `INSERT IGNORE`。撞上已有的行，只可能是同一礼单号到了两个受赠方（礼单号来自发号器，正常不会）。这时记 ERROR、保留第一行，不回滚到账。
- **为什么放在收件箱库**：收件箱是唯一同时知道「这张礼单收下了」和「谁送给谁」的地方，同一事务写就不会漏写，也不会多写。scene 端写不了：送礼方存档里的待投递记录收下就删；流水（Kafka → data_service）没有受赠方，也不在同一个事务里。
- **按送礼方分片**：
  - 查询按送礼方走主键前缀，落在一个分片里的一段。
  - 和退款发件表一样，在受赠方的事务里插一行送礼方分片的行。同一个库，不跨库。
  - 锁序是副本 → 流行 → 条目 → 台账；台账行是新插的行，不和别的事务成环。
- **不删**：这是付费记录，和流水一样长期保留。
  - 只存编号、金额和标的，不存送礼方名字。
  - 删角收尾不动它：送礼方注销之后付款照样可能被撤；受赠方注销之后，撤回循环答「已删除」就结了。
  - 量只随赠礼增长（每人每周有次数上限），不预切；容量巡检加一项。

### 7.3 发起撤回：`RevokeCosmeticGifts`

- **请求**：
  - 送礼方；
  - 签发时间窗（起止，止为 0 表示不设上限）；
  - 可选的礼单号列表（只在这几张里选）；
  - 演练开关、计划摘要、请求号；
  - 原因、操作人、批准记录。
- **选中的礼单**：这名送礼方在时间窗里的台账行，给了礼单号就再按它筛。
  - 超过 200 张回 `kInvalidParameter`，要缩小时间窗。
  - 每张回：受赠方、标的、灵石、签发时刻；到账条目的状态；撤回状态、发起它的请求号、撤回条目的状态。
- **计划与摘要**：
  - 计划是选中的行里还没发起过撤回的，加上由这一个请求号发起的。
    **2026-12-22 修订**：两者不再相加。这个请求号已经发起过的，计划恒是它第一次发起的那几行；没发起过的，才是选中的行里还没发起过撤回的。原因见 §7.12 第 2 条。
  - 摘要是十六进制 sha256，算的是固定前缀、送礼方和升序的礼单号。
  - 演练（`dry_run = true`）只读，回选中的礼单与摘要，不要批准记录。后台的预览不进流水，与 `BatchRecallItems` 相同。
- **发起**（`dry_run = false`），按顺序：
  1. 按 `RequireForRequest` 核批准记录，请求号就是批准号。
  2. `EnqueueTypes` 没开 `COSMETIC_GIFT_REVOKE` 的，回 `kPlayerInboxDisabled`，一行不写。
     启动时的白名单解析（`config.ParseEnqueueTypes`）对「开了入账、没开撤回」直接拒启，和「有入账、没退款」是同一处检查。所以只有连赠礼都没开的部署会走到这一步。
  3. 在一个事务里按主键锁住这名送礼方的台账行（`FOR UPDATE`），重算计划。摘要对不上回 `kPlayerInboxItemStateConflict`，要重新演练。对不上有两种原因：演练之后又有新礼单进窗，或者别人先发起了。
     计划为空（一张可撤的都没有）回 `kInvalidParameter`（2026-12-22 补）。
  4. 把计划里还没发起的行改成「已发起」，记下请求号、原因、操作人、批准人、对端地址和发起时刻。撤回的签发时刻与到期时刻都取现在。
- **重放**：同一请求号重放时，这些行已经是它发起的，计划和摘要不变，一行不改、回成功。所以后台可以把这条命令当作可重试。
  2026-12-22 修订之后，这句话在「发起之后又送出新礼单」时也成立；拿同一请求号去撤别的礼单，摘要对不上，回 `kPlayerInboxItemStateConflict`。
- **后台目录**：`java/gm_admin` 的 `GmOpsController.COMMANDS` 加 `inbox/RevokeCosmeticGifts`。
  - 发起人填送礼方、时间窗、礼单号与计划摘要。
  - 后台填操作人、原因、`dryRun=false`，请求号填批准号。
  - 可预览（`dryRun=true`），可重试。

### 7.4 撤回循环

维护领导者上的 `player_inbox.gift_revoke_relay` 和退款循环同节拍（`NotifyInterval`）。它按分片扫 `revoke_due_ms` 到期的行，每片每轮至多 100 行。每一行分两步。

**第 1 步：读到账条目**（受赠方, SCENE, 礼单号），按它的状态决定：

| 到账条目 | 处置 | `result` | 告警 |
|---|---|---|---|
| 读不出来（库故障） | 退避重试 | `error` | 否 |
| 没有这一条 | 转人工 | `credit_missing` | 是 |
| PENDING（受赠方还没上线处理） | 退避重试 | `waiting_credit` | 否 |
| REJECTED / VOIDED | 不用撤：礼没到他手里，退款循环已把灵石退回送礼方 | `not_needed` | 否 |
| SETTLED_UNKNOWN | 转人工：说不清他拿没拿到 | `credit_unknown` | 是 |
| APPLIED | 投撤回，见第 2 步 | | |

**第 2 步：投撤回。**
- 生产方 `INBOX_GIFT_REVOKE`，请求号 = 礼单号，签发时刻取行里记下的。
- 载荷由行逐字段确定性重建：礼单号、送礼方、标的、原因 `payment_reversed`。
- 条目的操作人和备注取发起人和原因。

按入箱结局落定，规则与退款循环相同：

| 入箱结局 | 处置 | `result` | 告警 |
|---|---|---|---|
| 新建 | 已投出 | `delivered` | 否 |
| DUPLICATE | 已投出 | `duplicate` | 否 |
| `kPlayerInboxRoleRemoved` | 不用撤：受赠方已注销，外观随账号删了 | `recipient_removed` | 否 |
| 同号不同正文 | 转人工 | `conflict` | 是 |
| 签发早于 7 天且没有收据 | 先把签发时刻换成现在，下一轮按新时刻投 | `reissued` | 否 |
| 满箱 | 退避重试 | `full` | 否 |
| 归属这一次核不过（过户、删角准备在途） | 退避重试 | `role_unverified` | 否 |
| 故障 | 退避重试 | `error` | 否 |
| 其余业务码（类型没开、签发时刻在未来） | 退避重试 | `rejected` | 是 |

- **为什么等到账终局**：到账还没执行时就投撤回，撤回会排在到账后面，表面上没问题。可到账要是因为「已拥有」被拒收，撤回就会清掉受赠方本来就有的那件。只撤收下了的礼，代价是：受赠方离线期间到账还没执行，撤回要等他上线、到账执行之后一两轮才投出去，中间几分钟里他能看到这件外观。
- **为什么不作废还没执行的到账**：作废到账会按「礼没送到」给送礼方退款（§2.3 第 4 条），钱退回黑卡账号，正好反了。
- **状态**：0 没发起，1 已发起（等到账终局或重试中），2 已投出（结局看撤回条目），3 不用撤，4 转人工。
  - 到期时刻只在状态 1 时非 0。
  - 落定是带条件的单行写：请求号、签发时刻、到期时刻都对上才改。换届前后两个副本同时处理同一行，只有一方生效。
- **退避**：2 秒起翻倍，5 分钟封顶，不设次数上限（与退款循环共用一个函数）。
- **指标与告警**：`player_inbox_gift_revoke_relay_total{result}`，取值预注册。
  - `credit_missing`、`credit_unknown`、`conflict` 一有增长就报 critical（`PlayerInboxGiftRevokeManual`）；
  - `rejected` 持续 15 分钟报 warning（`PlayerInboxGiftRevokeRejected`）。
  - 处置见运维手册「好友赠礼撤回」。

### 7.5 受赠方执行（scene）

执行器 `PlayerAppearanceSystem::ApplyCosmeticGiftRevoke` 原来已经会：按标的清拥有位，卸下穿戴中的特效与排面装饰，回退手记典藏；重复执行无害。这次补三处。

回退手记典藏只关掉那一期的典藏解锁，已经领走的典藏奖励不追回（口径与依据见 §7.12「手记典藏的口径」）。

1. **回落形象**：撤的是正穿着的角色形象时，按顺序找：
   - 别的已拥有、开放中的形象；
   - 没有的话，换成配置表里第一个开放的初始形象（`starter_creatable = 1`）。初始形象是建角时免费选的，换上它不算白送；
   - 连初始形象都没有（配置坏了），才照旧打 ERROR `cosmetic_gift_revoke_no_fallback_appearance`。

   两种回落都记一次永久形象切换（`appearance_switch_seq` 加一，与 `SwitchAppearance` 同口径），账号角色目录在存盘提交之后据此同步。

   正常建角的玩家用不到初始形象这一步：换上受赠形象时，原来的形象已经记成拥有。只有建角时没选形象（机器人、无界面路径），或原来的形象已下架，才会用到。
2. **广播**：永久形象换了、又没有试用中的形象时，调 `BroadcastAppearanceChanged`。试用中时周围看到的是试用形象，没有变。选角目录照常由存盘提交回调同步。灵宠幻化不广播：它只出现在本人的灵宠面板和战斗快照里，穿戴时本来也不广播。
3. **说明信**：撤回生效时，往受赠方的待寄邮件里加一封通知信（来源 `cosmetic_gift_revoked = 3`，标题 201010，正文 201011，带礼物名和礼单号；礼物名是 2026-12-22 补的，§7.13）。「标的不认识」拒收时不寄。
   - 信和撤回、收件箱账本同一次存盘提交，提交之后由待寄邮件系统寄出：撤回落盘了才有信，崩溃重来不会多寄（邮件按请求号判重）。
   - 信的请求号在改动之前取（发号器 txlog 段）。取不到号回暂缓，这时什么都还没改。
   - 以下三种情况照常撤回、不寄信，各打一行日志，因为信只是通知，不能为它挡住撤回：没配发件密钥（没有部署 mail 的调试栈）、待寄已有 16 封（2026-12-22 修订，原来是队列满 32 封，理由见 §7.13）、缺待寄组件。
   - 通知信不带附件。待寄邮件的校验只对通知信的来源（现有三种，§7.13）放开「附件不能为空」，通知信带了附件反而不收；邮件服务本来就收没有附件的信。

文案写在 `data/localization/ServerText.xlsx`，由 `tools/scripts/cosmetic_gift_notice_xlsx_patch.py` 写入（另外两封信的五行见 §7.13）：

- 201010 `SERVER_MAIL_COSMETIC_GIFT_REVOKED_TITLE`：「赠礼收回通知」，英文 "Gift Revoked"。
- 201011 `SERVER_MAIL_COSMETIC_GIFT_REVOKED_BODY_FMT`：「好友赠送给您的礼物「{0}」，因赠礼方的付款被支付渠道撤销，已按规则收回。礼单号：{1}。如有疑问请联系客服。」英文 ""{0}", a gift from a friend, has been revoked because the sender's payment was reversed by the payment channel. Gift order: {1}. Please contact customer support if you have any questions."（2026-12-22 修订，原来写「一件外观」、没有名字）

### 7.6 撤回挪到赠礼域

`COSMETIC_GIFT_REVOKE` 原来在 GM 处置域。挪到赠礼域的理由：

- GM 处置域里还没执行的条目会挡住删角：处置要么落地，要么留下作废审计（§2.5 第 2 条末尾）。撤回的受赠方没有过错，不该因此注销不了。赠礼域的条目不挡删角，删角收尾作废它们；作废撤回不产生退款（`giftRefundOwedTx` 只认到账）。
- 撤回和到账在同一条有序流里按 seq 执行，撤回总排在被撤的那条到账后面。
- 两个域的上限和「战斗中延后」的规格相同；scene 的执行器按类型查表，不看域。
- 运维不能作废赠礼域的条目（§2.3「结局映射」末段第 5 条），撤回也一样：卡住的撤回要修代码。

撤回此前没有生产者，`EnqueueTypes` 也没开，库里不会有按旧域写的撤回条目；项目没上线，不用迁移。

### 7.7 没选的做法

1. **付款撤销时自动撤回**：trade 的扣回只知道欠多少灵石，不知道花在哪几张礼单上（§6.6）。按时间窗自动撤，会撤到正常充值买的礼。策划 M-4 写的就是人工确认。
2. **撤回另取一个永久 ID 作请求号**：要多存一个号，还要保证重投时用同一个。另设生产方、请求号沿用礼单号，就能直接按礼单号判重，与退款的做法相同。
3. **台账放在 data_service 或 trade**：入账的事实在收件箱库里，放到别处就要跨库对账，或者写两次。
4. **到账还没执行时作废它**：会给送礼方退款（§7.4）。
5. **发起时让运维抄礼单号，不算计划摘要**：抄号容易抄错；按时间窗选，演练和发起之间又可能进来新礼单。有了摘要，批准人批的就是演练看到的那一批，与回收批次同一个做法。
6. **撤回时一并扣回送礼方的灵石，或者封号**：扣回走 trade 的官方合同（§6.6）。封号由客服按渠道拒付流程手工做（运维手册），不进这条链。

### 7.8 漏洞分析

| 风险 | 怎样挡住 |
|---|---|
| 无关的人调接口撤别人的礼 | 运维口令加双人复核批准记录，请求号就是批准号；演练只读 |
| 批准之后有新礼单进了时间窗，被一并撤掉 | 发起时按锁住的行重算计划摘要，对不上就拒 |
| 拿用过的批准号再去撤别的礼单（2026-12-22 补） | 请求号发起过一次之后，计划恒是第一次那几行，换了礼单摘要就对不上（§7.12 第 2 条） |
| scene 拒收了撤回或退款，没有人知道（2026-12-22 补） | 收件箱确认拒收的那一刻计数并报 critical（§7.12 第 3 条） |
| 撤到受赠方本来就有的外观 | 只在到账条目 APPLIED 之后投撤回 |
| 撤回把钱退给黑卡账号 | 不作废到账；撤回本身不退任何钱 |
| 同一张礼单撤两次 | 台账行只从「没发起」改一次；收件箱按（受赠方, INBOX_GIFT_REVOKE, 礼单号）判重；scene 按收件箱 seq 只执行一次，执行器本身也幂等 |
| 撤回和入账撞号 | 生产方不同 |
| 换届前后两个副本同时投同一行 | 入箱幂等；落定带条件，只有一方生效 |
| 受赠方在撤回期间注销 | 撤回不挡注销；墓碑之后入箱答「已删除」，记成不用撤 |
| 签发过期 | 没有收据时才换签发时刻，并且先落行再投 |
| 回落的形象不在拥有位里 | 当前永久形象一律视为已拥有（`IsOwned`），之后换走时照常补位 |
| 说明信多寄或少寄 | 与撤回同一次存盘；邮件按请求号判重；没配密钥、待寄已有 16 封时不寄并打日志 |
| 撤回已发起、还没投出时，受赠方过户 | 台账行不挡过户（挡过户的是收件箱里没终结的条目和欠款）。撤回按角色投，过户之后照样撤：外观是这个角色身上来路不正的资产，跟着角色走才收得回。过户在途时角色冻结，入箱回「角色归属待核」（`role_unverified`），按退避重试 |

### 7.9 改动与用例

改动都在 main 上，没有提交。

- proto：
  - `proto/player_inbox/player_inbox.proto`：生产方 `PLAYER_INBOX_PRODUCER_INBOX_GIFT_REVOKE = 5`；`COSMETIC_GIFT_REVOKE` 的域改成 `SCENE_COSMETIC_GIFT`（§7.6）；新枚举 `PlayerInboxGiftRevokeState`。
  - `player_inbox_table.proto`：`player_inbox_gift_ledger_row`，表 `player_inbox_gift_ledger`。
  - `player_inbox_admin.proto`：`RevokeCosmeticGifts` 及其请求、回包、礼单视图三个消息。
  - `proto/common/component/player_mail_outbox_comp.proto`：来源注释加 3（12-22 又加 4、5，§7.13）。
- Go（`go/player_inbox/`）：
  - `internal/inbox/gift_ledger.go`（新）：写台账、`RevokeGifts`、到期扫描、撤回循环的两张决策表与带条件的落定。
  - `internal/inbox/store_enqueue.go`：到账入箱的事务里写台账。
  - `internal/inbox/loops.go`：`player_inbox.gift_revoke_relay`；台账的容量预算。
  - `internal/inbox/presplit.go`：注明台账不预切分。
  - `internal/data/tables.go`：建表清单。
  - `internal/config/config.go`：有入账就必须有撤回。
  - `internal/server/player_inbox_admin_server.go`：接口；演练不要批准记录。
  - `internal/metrics/metrics.go`：`gift_revoke_relay_total{result}` 预注册，运维方法名。
  - `etc/player_inbox.yaml`：`EnqueueTypes` 加 `COSMETIC_GIFT_REVOKE`。
- C++（scene）：
  - `player_appearance.cpp` 的 `ApplyCosmeticGiftRevoke`：回落、切换序号、广播、说明信。
  - `player_mail_outbox.{h,cpp}`：`PrepareNotice`（12-22 改成三封信共用，原名 `PrepareCosmeticGiftRevokedNotice`，§7.13）、`CommitPreparedNotice`。
  - `mail_outbox_rules.h`：来源 `kCosmeticGiftRevoked`，只许不带附件。
- 后台：`java/gm_admin` 的 `GmOpsController.COMMANDS` 加 `inbox/RevokeCosmeticGifts`。
- 告警与手册：`deploy/k8s/player-inbox-alerts.yaml` 的 `PlayerInboxGiftRevokeManual`、`PlayerInboxGiftRevokeRejected`；运维手册 §5.5「好友赠礼撤回」。
- 文案：`data/localization/ServerText.xlsx` 的 201010、201011（12-22 起共七行，201010～201016，§7.13）。由 `tools/scripts/cosmetic_gift_notice_xlsx_patch.py` 写入；脚本可重跑，编号或名字已被别的行占用就拒绝写。
- 顺带修的旧断言：`cpp/tests/currency_test/gm_sanction_inbox_executor_test.cpp` 有两处早已过期。类型总数原来钉 6，改成 9；消费域原来缺赠礼域，改成三个域。

用例（都没运行）：

- Go 单测：
  - `gift_ledger_test.go`：`TestDecideGiftRevokeCredit`、`TestDecideGiftRevokeRelay`（两张决策表）、`TestGiftRevokeRelayLabelsArePreregistered`、`TestGiftRevokePlan`、`TestValidateRevokeGifts`、`TestRevokeGiftsRefusesWhenRevokeTypeDisabled`；
  - `loops_test.go`：`TestGiftRevokeRoundScansAllShards`；
  - `config_test.go`：白名单的几种组合；
  - `admin_dual_control_test.go`：撤回的批准记录用例，以及 `TestAdminRevokeDryRunNeedsNoApproval`；
  - `player_inbox_admin_server_test.go`：库故障折叠成「服务不可用」。
- Go 真库（`-tags integration`），在 `gift_ledger_integration_test.go`：
  - `TestIntegrationGiftLedgerRecordsCreditsAndRevokeIsRelayedExactlyOnce`：台账与到账同一事务、重放不重写、不付费的礼不记；演练、过期摘要、发起与重放；等到账终结、按退避重试、APPLIED 之后投出并核载荷、重复投递；礼单视图。
  - `TestIntegrationGiftRevokeSettlesRejectedAndMissingCredits`。
- C++：
  - `player_appearance_test.cpp` 的 `RevokingTheWornAppearanceFallsBackBroadcastsAndMailsANotice`：回落到初始形象、切换序号加一、广播、说明信入队；试用中不广播；号段暂缺时整条暂缓、什么都不改。
  - `mail_outbox_test.cpp` 的 `GiftNoticesCarryNoAttachment`（12-22 改名，三种来源都测）。
- Java：`GmOpsControllerTest.permissionsArePerTargetAndPreviewNeedsOnlyRead` 加了撤回的预览。
- 告警文件里的指标名由 `metrics_test.go` 的 `TestAlertRulesReferenceRegisteredMetrics` 核对。

没有自动用例的一环：收件箱投出撤回、scene 执行、存盘、寄信这整条链没有端到端用例，两头各有单测，由 §7.10 的冒烟补。

### 7.10 交给 Gemini 的步骤

提交前跑一遍。红了把第一条报错原文交回 Claude Code；跳过不算通过。

1. 生成：`pwsh tools/scripts/dev_tools.ps1 -Command proto-gen-run`，之后跑 `python tools/scripts/check_commit_completeness.py`。
2. 导表：`ServerText.xlsx` 新加了七行（201010～201016），跑导表器（`tools/data_table_exporter`）重新生成 C++ 的 `server_text_ids.h`、Go 的 `server_text_ids.go`、Java 的 `ServerTextIds.java` 和各语种的 `.pb`。`player_appearance.cpp` 直接用这几行的编号常量：没导表，C++ 就编不过。
3. 客户端（同级 `mmorpg-client`）：这次改的 proto 都是服务端内部消息，客户端只多了七行文案和一处邮件归类（§7.13 第 4 条）。照 AGENTS §4 跑 `tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`tools/client_compile_check.ps1`，再核客户端的本地化包里有 201010～201016。例如收回信的标题是 `@@i18n:201010`，正文是 201011 的编码。EditMode 跑 `MailClientTests` 和 `LocalizationTests`。
4. Go：`cd go/player_inbox; go build ./...; go vet ./...; go test ./... -count=1`。再带 `PLAYER_INBOX_TEST_MYSQL_DSN`（一次性库）和 `PLAYER_INBOX_REQUIRE_MYSQL_TESTS=1` 跑 `go test -tags integration ./internal/inbox/... -count=1`。
5. C++：编 scene、`bag_test`、`currency_test`。跑 `bag_test --gtest_filter=CosmeticGiftExactlyOnceTest.*:MailOutboxRules.*:MailOutboxPlayerTest.*:PlayerAppearanceSystemTest.*` 和 `currency_test --gtest_filter=GmSanctionInboxExecutorTest.*`。
6. gm_admin：`python java/gm_admin/prepare.py` 重新生成 `gm-contracts.pb`，再在 `java/gm_admin` 下跑 `mvn test`。
7. 部署契约：`pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`；告警语法按运维手册 §15 用 promtool 验。
8. 冒烟：本地栈起 friend、player_inbox、scene 和 mail。
   - A 送 B 一件角色形象，B 换上。B 的邮箱里有「收到好友赠礼」，写着 A 的名字和这件形象的名字，寄件人是「系统来信」。
   - A 再送 B 同一件：A 先被扣灵石，几秒内原数退回，并收到「赠礼退款通知」，正文写对方已经拥有；B 没有新信。
   - 在 gm-admin 用 A 和覆盖这次签发时刻的时间范围预览 `RevokeCosmeticGifts`：能看到这张礼单，到账状态是 APPLIED。
   - 填上摘要发起，由第二个人批准。
   - 几秒内 B 的这件形象没了，换成了别的形象；站在 B 旁边的第三个客户端看到 B 的形象变了。B 收到「赠礼收回通知」，写着这件形象的名字。
   - 台账这一行 `revoke_state = 2`，`gift_revoke_relay_total{result="delivered"}` 加 1。
   - 同一申请再放行一次：`newlyRequested = 0`，B 不会收到第二封信。

### 7.11 Java 版与上线前

- Java 版待做，记在 Java 仓 `PARITY.md`「2026-12-21 好友赠礼渠道拒付撤回链」一条。
- 撤回链和赠礼入账一起开。开放赠礼的渠道开始真钱收款之前，§7.10 必须全绿（§4 待办）。

### 7.12 独立复核（2026-12-22，Opus 5.6 Max；覆盖 §6 与 §7；改动未生成、未编译、未运行）

§6、§7 的代码是 12-21 在 Opus 5.5 上写的，AGENTS §10.3 要求最高档，所以把代码从头读了一遍。主链没有查出错：恰好一次、只撤收下的礼、换届、删角、过户、存盘先后都对。另外查出八处问题，都在 `main` 上改了，没有提交。

#### 查出并改掉的

| # | 问题 | 后果 | 改法 | 代码 |
|---|---|---|---|---|
| 1 | 受赠方角色这一次核不过时，入账接口回 `Unavailable` | 停机排空按状态码判，`Unavailable` 算「结局未知」，这个收件箱副本的排空证明从此停在 Hold，不会自己清零。受赠方挂着寄售、在过户、在删角时，平时就会走到。go-zero 的熔断器也把它计成失败 | 改回 `Aborted`。存储出错、超时仍回 `Unavailable`，照旧 Hold | `player_inbox_server.go` 的 `EnqueueCosmeticGiftCredit` |
| 2 | 撤回的计划是「选中的里还没发起的，加上本请求号发起的」 | 发起之后送礼方又送出一张，同号重放的计划就多出这张，成功的重放变成冲突；照新摘要再发一次，同一张批准就撤了没批过的礼单。空计划也能发起，留不下任何行，以后认不出它来过 | 请求号发起过之后，计划恒是它第一次发起的那几行。空计划回 `kInvalidParameter`。发起时锁住这名送礼方的全部台账行（原来只锁选中的），同号的两次并发发起要排队 | `gift_ledger.go` 的 `giftRevokePlan`、`giftLedgerOfSender`、`RevokeGifts` |
| 3 | scene 拒收退款或撤回时没有告警 | 拒收是终局，不会重投。退款被拒，灵石没回到送礼方；撤回被拒，外观还在受赠方身上，台账却显示已投出。原来只有 scene 的 ERROR 日志，而 Loki 规则没有接线 | 收件箱确认拒收、事务提交之后，计 `player_inbox_gift_item_rejected_by_scene_total{type}` 并打 ERROR；critical 告警 `PlayerInboxGiftItemRejectedByScene`。到账被拒收是正常业务，不计 | `store_consume.go` 的 `reportRejectedGiftItems`、`metrics.go`、`player-inbox-alerts.yaml` |
| 4 | 赠礼域条目投递多次没确认时，ERROR 建议 `VoidItem` | 这个域不许作废，值班照做只会碰壁 | 提示改成修 scene、看手册 §5.4 与 §5.5 | `store_consume.go` 的 `deliveryWarnAdvice` |
| 5 | 台账表没有登记进几份清单 | 启动核表不核它；库表巡检把两张赠礼表当成未登记；真库用例和运维清表 SQL 都不清它，清表之后留下旧台账 | 四处都补上 | `store.go` 的 `VerifySchema`、`tools/dbcheck/main.go`、`store_integration_test.go`、手册 §2.2 |
| 6 | 授予排面装饰时没看标的是否已停用，也没判置位的返回值 | 送出之后才停用的排面照样到账，而另外四种标的这时都是拒收并退款。置位失败会当成功：礼没到账，也不退款 | 两处都判，与另外四种标的一致。授予角色形象的置位返回值也没判（前面查过位号，正常不会失败），一并补上 | `player_appearance.cpp` 的 `GrantShowcaseCosmetic`、`GrantAppearance` |
| 7 | 手记典藏撤回之后，已领的奖励怎么算，文档没写 | 客服没有口径 | 见下面「手记典藏的口径」，代码不改 | `player_travel_pass.cpp` 的 `RevokePremiumFromChargeback` |
| 8 | 运维手册 §5.5：撤回循环的间隔写成不存在的配置键；没写要先封送礼方；没写撤回条目被拒收怎么办 | 照手册做会漏掉还没进收件箱的礼单 | 已改 | `docs/ops/player-inbox-runbook.md` |

**第 1 条为什么能回 `Aborted`**：[horizontal-scale-logical-db.md](horizontal-scale-logical-db.md) §3.6 要求 handler 先证明这次请求没有结局未知的写。逐个核过：

- `ErrOriginalRole` 只出在事务开始之前，或者已经回滚的事务里（`role_authority.go` 的 `withPlayerTx`、`requireItemOriginal`、`requirePendingOriginalsTx`）。
- `rolefence.ErrUnavailable` 是读权威目录失败，事务已经回滚。写本库护栏副本失败时回的是原来的 SQL 错误，不会归进这一类。
- 事务重跑只针对确定已回滚的错误码（1213、1205、9007）。
- 提交之后只剩一次在线提醒，它失败不回错误。

#### 手记典藏的口径

- 撤回只关掉那一期的典藏解锁。已经领走的不追回：绑定物品、第 2 档的 10000 银两、典藏头像框与称谓。
- 依据是策划 M-4「回退未领手记典藏态」（[fair-monetization-expansion-v2.md](../planning/fair-monetization-expansion-v2.md)）。物品和银两可能已经用掉，追回就要给受赠方记欠账，而他没有过错。
- 已领档位的记录不清（`premium_claimed_mask`），同一期以后再解锁也不会重复领。
- 损失有上限：每名送礼方每周至多送 5 笔，每名受赠方每期只能解锁一次。

#### 核过、没有问题的

- **恰好一次**：
  - 台账与到账同一事务。`Store.EnqueueCosmeticGiftCredit` 经 `enqueue` 的 `inTx` 钩子调 `giftLedgerRecordTx`，钩子只在新建条目时调；`INSERT IGNORE`，事务重跑不会多写。
  - 请求号都是礼单号，判重键是（玩家, 生产方, 请求号）。入账用 `SCENE`，退款用 `INBOX_GIFT_REFUND`，撤回用 `INBOX_GIFT_REVOKE`，互不相撞。
  - 落定是带条件的单行写（`settleGiftRevoke`）：状态、请求号、签发时刻都对上才改，推迟的还要到期时刻对上。
  - 换届前后两个副本同时处理一行：入箱第二次得 DUPLICATE，落定只有一方改得动。
  - 换签发时刻先落行，下一轮才按新时刻投，不会拿两个时刻各投一次。
- **只撤收下的礼**：`decideGiftRevokeCredit` 只放行 APPLIED。全链没有作废未执行到账的地方：`Store.Void` 对赠礼域一律拒绝；只有删角收尾会作废，那时照样记下欠送礼方的退款。
- **删角与过户**：
  - 赠礼域不挡删角（`removalVoidedItemSQL`）；作废撤回不产生退款（`giftRefundOwedTx` 只认到账）。
  - 没终结的撤回条目照旧挡过户；换主之后按收据答（`giftReceiptOfEarlierOwner`）。
- **scene 执行**（`ApplyCosmeticGiftRevoke`）：
  - 说明信的请求号在任何改动之前取。号段暂缺、缺手记组件时回暂缓，什么都没改。
  - 清拥有位的返回值每个都判。找不到位回拒收，打 ERROR `cosmetic_gift_revoke_target_unknown`。
  - 清位、回落、说明信入队、收件箱账本在同一帧完成，由同一次存盘提交。给收件箱的确认，只在存盘提交之后才发。
  - 广播在存盘提交之前发，和平时换形象同一做法：周围玩家看的是内存里的当前形象。存盘没成、进程崩溃时重新加载的是旧存档，这条撤回会重新投递、再执行一次。
- **送礼两段与回执**：扣款前重跑账本与预检，答复按令牌认（§6.4）；`ClassifyCreditReply` 与 §6.3 的表逐行一致，回执验签并核请求摘要。
- **开关**：有入账就必须有退款和撤回，否则拒启（`config.ParseEnqueueTypes`）。区服发行开关（§6.11）只挡新的送礼，投递、退款、撤回都不看它。

#### 没选的做法

1. **把第一次的回包另存一份，重放时照回**：台账行上本来就记着请求号，计划能从库里原样算回来，不用多一张表。
2. **只锁选中的行，把「同号、不同礼单并发」登记成残余**：一名送礼方一年几百行，全锁住也只占几毫秒，换来没有残余。
3. **入账撞上冻结时带内回一个新提示码**：这条接口客户端看不到，多一个码就多一处映射。`Aborted` 本来就是「这次没写成，原样重试」的约定写法。
4. **撤回被拒收之后自动重投**：收据永久有效，同一礼单号投不进第二份。拒收都是确定性的（标的不认识、载荷坏），重投结果也一样。
5. **撤回时追回已领的典藏奖励**：理由见「手记典藏的口径」。

#### 已知的边界（没有改）

- **一个批准号只在同一名送礼方名下算「一次」。** 拿它换一名送礼方去发起，收件箱不拦。批准记录按全仓口径不绑定请求内容，正文由后台流水冻结（[admin-identity-and-dual-control.md](admin-identity-and-dual-control.md) §5.5），GM 处置也是这样。
- **演练逐张读到账和撤回条目的状态**，每张两次点查，一次至多 200 张。每周至多送 5 笔，正常一次只有几张到几十张，没有改成批量读。
- **`EnqueueBattleSettlement` 撞上角色冻结仍回 `Unavailable`**：这是 [horizontal-scale-logical-db.md](horizontal-scale-logical-db.md) §3.6 登记过的保守取舍，不属于赠礼，这次没动。

#### 值得照搬的做法

- **一次批准的范围记在数据行上，不记在进程里。** 任何副本收到重放，都从库里算回同一份计划，加减副本不影响。
- **平时就会遇到的「这次不行、稍后再来」不回 `Unavailable`。** 它在排空和熔断两处都当故障算。能证明没有写过，就回 `Aborted`。
- **收据永久、不会重投的环节，被拒收必须有计数和告警。** 计数要预建零值序列，否则第一次发生时 `increase()` 看不见。
- **新加一张业务表，四处清单一起改**：启动核表、`tools/dbcheck` 的登记、真库用例的清表、运维手册的清表 SQL。

#### 改动与用例

- Go（`go/player_inbox/`）：`internal/server/player_inbox_server.go`、`internal/inbox/{gift_ledger,store_consume,store_admin,store}.go`、`internal/metrics/metrics.go`、`internal/svc/servicecontext.go` 与 `player_inbox.go`（只改注释）；`tools/dbcheck/main.go`。
- C++：`player_appearance.cpp` 的 `GrantShowcaseCosmetic`、`GrantAppearance`；`cosmetic_gift_remote.cpp`（只改注释）。
- proto：`player_inbox.proto`、`player_inbox_admin.proto`，只改注释。
- 用例（都没运行）：
  - `player_inbox_server_test.go`：`TestGiftCreditFailuresCarryNoReceipt` 四种失败各核状态码，以及排空证明该不该 Hold。
  - `gift_ledger_test.go`：`TestGiftRevokePlan`（重放只认第一次的计划）、`TestSelectGifts`、`TestRejectedGiftItemLabel`。
  - `battle_settlement_test.go`：`TestDeliveryWarnAdviceNeverSuggestsRefusedVoid`（原来只管 Battle 域，改名并加上赠礼域）。
  - `metrics_test.go`：`TestRegisterExposesEveryMetric` 加赠礼的三个指标与预建序列。
  - `gift_ledger_integration_test.go`（真库）：`TestIntegrationGiftRevokeReplayKeepsItsFirstPlan`、`TestIntegrationConcurrentGiftRevokesOfOneRequestQueueUp`。
  - `player_appearance_test.cpp`：`RejectedGrantReportsItsTipButATransientFreezeOnlyDefers` 加「送出之后才停用的排面」。

#### 交给 Gemini 的步骤

和 §6.9、§6.11、§7.10 一起跑，命令不变，另加两条。红了把第一条报错原文交回 Claude Code；跳过不算通过。

1. `cd tools/dbcheck; go vet ./...; go test ./... -count=1`。
2. 告警文件多了一条规则，照运维手册 §15 用 promtool 验。

冒烟在 §7.10 第 8 步之后加一段：A 再送 B 一件，然后把第一次那个申请原样再放行一次，应回成功、`newlyRequested = 0`，新送的这件还在 B 身上。

**Java 版**：待做，记在 Java 仓 `PARITY.md`「2026-12-22 好友赠礼独立复核」一条。

### 7.13 赠礼的三封通知信（2026-12-22，Opus 5.6 Max；改动未生成、未编译、未运行）

这一遍从头通读 §2、§6、§7 的两边代码，灵石和外观的账没有查出错。查出的是另一类问题：账是对的，玩家却不知道发生了什么。五处都在 `main` 上改了，没有提交。

#### 查出并改掉的

| # | 问题 | 后果 | 改法 |
|---|---|---|---|
| 1 | 受赠方收到礼物没有任何提示。投递载荷里一直填着送礼方的名字（`sender_name`），没有地方用 | 礼物悄悄进了衣柜，他不知道多了东西，更不知道是谁送的 | 到账时寄「收到好友赠礼」：谁送的、礼物名、礼单号、在哪里看 |
| 2 | 灵石退回来时送礼方没有任何提示。客户端只在送出时显示「赠礼已发出」；收件箱写进退款载荷的原因（`reason`）没有地方用 | 他以为送到了，后来发现余额变了，又对不上是哪一笔 | 退款时寄「赠礼退款通知」：退了多少、礼单号；对方已经拥有时写明 |
| 3 | 收回的信只写「一件外观」，没有名字；收回的是手记典藏时，这个说法还是错的 | 受赠方不知道少了什么 | 正文带礼物名 |
| 4 | 客户端把个人邮件一律当奖励：寄件人写「奖励来信」，归在「奖励」页签 | 「赠礼收回通知」挂着「奖励来信」 | 没有附件的个人邮件归到「系统」，寄件人写「系统来信」。后台单发给玩家的说明信也没有附件，一起改正 |
| 5 | 主城庆典福气达标送的三件排面装饰（`CosmeticShowcase` 14～16 号）没有检查守着「不卖、不能送」 | 现在的配置没有错。以后要是改成能买能送，撤回一份赠礼就会收走玩家自己挣来的那一件 | 加一条用例，谁改成可卖就变红 |

#### 三封信

| 信 | 寄给谁 | 什么时候寄 | 来源号 | 文案 |
|---|---|---|---|---|
| 收到好友赠礼 | 受赠方 | 到账执行成功 | 4 | 标题 201012，正文 201013 |
| 赠礼退款通知 | 送礼方 | 灵石退回：收件箱投回来的退款，或者投递被终局拒绝时本地直接退的 | 5 | 标题 201014，正文 201015（对方已经拥有）或 201016（没能送达） |
| 赠礼收回通知 | 受赠方 | 撤回执行成功 | 3 | 标题 201010，正文 201011 |

两种情况不寄：到账被拒收时，受赠方那边什么都没变；礼物送到了，送礼方在送出时已经看过提示。

#### 怎样保证信和账一致

1. **先备信**（`PlayerMailOutboxSystem::PrepareNotice`）。在任何改动之前，核能不能寄，取好请求号。结果有三种：
   - 备好了（`kReady`）。
   - 这一封寄不了（`kSkip`）：没配发件密钥、缺待寄组件、待寄已有 16 封。打一行日志，改动照做。
   - 请求号暂时取不到（`kDefer`）：整笔暂缓，什么都没改，稍后重来。
2. **再改账**：授予外观、退灵石、清拥有位。没改成，备好的信就丢掉。
3. **同一帧入队**（`CommitPreparedNotice`）：信写进这名玩家存档里的待寄队列，和改动、收件箱账本由同一次存盘提交。
4. **存盘提交之后才寄**（`PlayerMailOutboxSystem::Tick`）。mail 服务按（发件方, 请求号）判重，重寄多少次都只有一封。

存盘之前崩溃，改动和信一起丢，收件箱重投时一起重做；存盘之后崩溃，下次载入接着寄。所以除了 `kSkip` 的三种情况，改动生效就有信，没生效就没有信。

几处取舍的理由：

- **退款也要等请求号。** 请求号和货币流水取自同一个号段（txlog）。号段暂缺时硬退，灵石加得上，流水却记不下来（日志 `metric=txlog_refused_no_id`）。等号段回来再退，钱、流水、信都齐；等的时候欠款记录一直在，丢不了。
- **通知最多占待寄队列的一半**（`kMaxEntriesForNotice` = 16，队列上限 32）。这条队列主要给带东西的信用：战斗掉落、代工费。玩家的个人邮件满 200 封之后信寄不走，全堵在队列里，而队列一满，战斗结算就要整笔延后。通知单独设上限，堵住了也挤不掉那些信。
- **退款正文是两条，不是一条加「原因」参数。** 客户端 `UiText.ResolveServerText` 认得参数里的配置表引用，认不得参数里再套一条文案；直接放中文原因，别的语种就显示不对。
- **礼物名用配置表引用**（`localization::EncodeTable`），由客户端按自己的语种显示。
- **退款原因是 Go 和 C++ 约定的字面量。** 收件箱写 `recipient_already_owned`，scene 用常量 `kCosmeticGiftRefundReasonAlreadyOwned` 认，Go 用例读 C++ 头文件核对两边一致。就算对不上，也只是正文写成「没能送达」，不影响退款。
- **策划要求不打扰收礼的人**（[fair-monetization-expansion-v2.md](../planning/fair-monetization-expansion-v2.md) B2-3 四重硬闸第 4 条）。邮件不弹窗，什么时候看由玩家定，离线也收得到。

#### 水平扩展

- 没有新服务、新表、新线程，进程之间也不共享状态。信写在玩家自己的存档里，玩家在哪个 scene，就由哪个 scene 寄；加减 scene 副本不用改任何东西。
- 玩家换 scene、scene 崩溃，信都跟着存档走，由下一个载入他的 scene 接着寄。上一次其实寄到了也没关系，mail 服务按请求号挡掉重复的。
- 量很小：一笔赠礼至多两封信（到账一封、收回再一封，或者只有退款一封），一名送礼方一周至多送 5 笔。

#### 值得照搬的做法

- **要告诉玩家「你的东西变了」，就走这条路**：改动之前 `PrepareNotice`，改动之后同一帧 `CommitPreparedNotice`。离线也收得到，不用新协议。要加一种信：给 `MailOutboxSource` 加一个来源号和名字，登记进 `IsNoticeSource`，再往 `ServerText.xlsx` 加标题和正文。
- **几种用途共用一条有上限的队列时，给不要紧的那一类单独设一个更低的上限。**
- **两种语言之间约定的字面量，要有一条用例同时读两边。**
- **「靠玩得到的」和「能买能送的」不许重叠，要有检查守着。** 拥有位只有一位，分不清是怎么来的；一重叠，撤回就会收错东西。

#### 没选的做法

1. **收到礼物时弹提示或飘字**：离线时收不到，要加协议和界面，也违背「不打扰」。
2. **退款信写上对方名字和礼物名**：退款载荷里只有对方的玩家号，要加字段，收件箱也要多存一份。凭礼单号就查得到。
3. **把待寄队列加长**：玩家的邮箱满了，多长都会堵，只是晚一点，存档还变大。
4. **信寄不了就先不退款、不收回**：通知不能挡住账。

#### 通读核过、没有问题的

- **撤回不会收走玩家自己挣来或买来的东西**：
  - 历练手记的专属外观必须是不卖的：载入配置表时查一次，领取时再查一次（`player_trial_journal.cpp` 的 `IsValidExclusive*`）。
  - 福气达标送的三件没有解锁卡，百宝阁不卖，也就不能送（上表第 5 条）。
  - 受赠方本来就有的，到账时拒收。收到之后再去解锁同一件，要么提示已经拥有，要么直接免费换上，不会再花钱。所以同一位不会既是礼物置的、又是他自己花钱置的。
- **三个收件箱执行器回「暂缓」之前都没有改过任何东西**，包括这次加的备信那一步。
- **收件箱一侧**：台账、退款发件表、撤回循环、收据的先后，与 §7.12 的结论一致。
- **客户端送礼、等结果、断线重发**（`AppearanceClient.cs` 的 `FinishGift` 一带）：同一请求号只扣一次、只提示一次。

#### 改动与用例

- C++（`cpp/libs/services/scene/player/system/`）：
  - `mail_outbox_rules.h`：来源 4、5，`IsNoticeSource`，`kMaxEntriesForNotice`。
  - `player_mail_outbox.{h,cpp}`：`PrepareNotice` 替掉只管收回信的 `PrepareCosmeticGiftRevokedNotice`。
  - `player_appearance.cpp`：三封信的内容，接进三个收件箱执行器和本地退款（`OnGiftDeliveryDispatchDone`）。`appearance_rules.h`：退款原因常量。
- proto：`player_mail_outbox_comp.proto`、`player_inbox.proto`，只改注释。
- 文案：`data/localization/ServerText.xlsx` 的 201010～201016，由 `tools/scripts/cosmetic_gift_notice_xlsx_patch.py` 写入。脚本可重跑，编号或名字已被别的行占用就拒绝写。
- 客户端（同级 `mmorpg-client`）：`Assets/Scripts/Game/Mail/MailClient.cs` 的 `Map`。
- 用例（都没运行）：
  - `player_appearance_test.cpp`：
    - `ReceivedGiftMailsWhoSentWhat`：五种礼物各一封；号段暂缺整条暂缓；已经拥有不寄；没有名字时写玩家号；待寄已有 16 封时礼物照收、不寄信。
    - `RefundMailsTheSenderWhy`：两种正文、两个退款来路；号段暂缺时不退，补上之后退一次、寄一封。
    - `RevokingTheWornAppearanceFallsBackBroadcastsAndMailsANotice`：改成核新正文。
    - `FortuneMilestoneShowcasesAreNeitherSoldNorGiftable`：上表第 5 条。
  - `mail_outbox_test.cpp`：`GiftNoticesCarryNoAttachment`。
  - `go/player_inbox/internal/inbox/gift_refund_test.go`：`TestGiftRefundReasonMatchesSceneNotice`。
  - 客户端 EditMode：`MailClientTests.PersonalMailWithoutAttachmentsIsFiledAsSystemNotice`。

#### 交给 Gemini 的步骤

没有新增的命令，和 §7.10 一起跑：那里的编号、用例和冒烟已经按这一节改过。红了把第一条报错原文交回 Claude Code；跳过不算通过。

**Java 版**：待做，记在 Java 仓 `PARITY.md`「2026-12-22 好友赠礼通知信」一条。
