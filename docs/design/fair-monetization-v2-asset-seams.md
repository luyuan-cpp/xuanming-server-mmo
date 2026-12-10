# 公平商业化 V2 的三处扣真实灵石接缝：帮徽买断、好友赠礼、Steam DLC

> 2026-12-04，数据覆写审计 r2 第 5 轮（`fresh-eyes-asset`）查 11-26 之后新落的发、扣资产代码时写下。
> 玩法与定价见 [fair-monetization-expansion-v2.md](../planning/fair-monetization-expansion-v2.md)；本文只讲「一边扣、另一边加」怎样做到恰好一次。
> 状态：帮徽买断三处都已改代码（在途拦截 12-04，解散后扣款到账 12-05、12-07 改成自动原额退回，终结之后告诉全帮 12-05；未编译、未运行）；好友赠礼的 scene 侧已按 §2.3 改成恰好一次，收件箱能答「角色已删除」（都是 12-05；生成物已入库，未编译、未运行），生产仍未接线，接线之前还差 §2.5 第 1 条（scene 的入箱入口）；12-07 查出注销会被赠礼卡住、受赠方注销会吞掉欠送礼方的退款，当天改成退款由收件箱事务发件箱产出、赠礼不挡删角（§2.5 第 2 条；未生成、未编译、未运行），同时查出 Battle 结算也会卡住注销，当天另一窗口按同一口径改了（§2.5 第 2 条末尾；未生成、未编译、未运行）；Steam DLC 生产还没接线。本文是接线之前必须满足的合同。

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
   | ① 终结买断 | `go/guild/internal/data/asset_store.go` 的 `terminate` / `applyCounterparty` | 买断 CAS 成已应用 → 对侧账发现帮会不在（或编号越界）→ 记 orphan → 同一事务插待退款行（`insertEmblemRefundOwedTx`） | guild 行（锁不到）→ 指令行 → 待退款表（锁序位置 25，全序末尾） |
   | ② 转换 | `go/guild/internal/logic/guild_emblem_refund.go`（挂在 `trial_background.go` 的待入队循环上，默认 10 秒一轮）→ `go/guild/internal/data/emblem_refund_owed.go` 的 `ConvertEmblemRefundOwed` | 事务外向发号器要一个新指令号 → 事务内：锁下单人的护栏副本 → 墓碑就删行放弃、冻结就留着 → 分 seq（未决满 16 条就留着）→ 复核本行还在 → 插退款指令 → 删本行 | 护栏副本 → seq 行 → 指令行 → 待退款表 |
   | ③ 投递 | 资产重投循环（既有，按玩家分片） | 把原扣款包经 `GUILD_CREDIT` 流退回 | — |
   | ④ 终结退款 | `applyCounterparty` 的 `EMBLEM_REFUND` 分支；`OnAssetFinalized` | 到账：没有对侧账，只推下单人 `DELIVERY_DONE`（客户端对「关于自己的」这一类不看帮会就重拉背包，下单人此时多半已不在帮里）；被拒 / 中止 / 放弃：记 `guild_asset_orphan_total{kind="emblem_refund", what="not_delivered"}`，提交后打 ERROR，转人工补偿（见下面的步骤） | 指令行 |

   - **恰好一次**：同一笔买断至多退一次。幂等键是待退款行的主键（买断指令号），不是退款指令号：终结按买断指令号只成功一次（CAS），所以至多插一行；转换在持着下单人的护栏副本之后读到本行还在才插指令，插完同一事务删本行，所以至多转一次。本行的删除者（转换、删角清理）都先持这把护栏副本锁，持锁之后的普通读就是权威的。退款指令号每次尝试现发，没转成就作废（号段只进不退，不影响正确性）。
   - **为什么先记账、后转换（事务性发件箱）**：插指令要先给下单人分 seq（锁 seq 行），终结事务此时已持买断指令行，seq 行在全序里排在指令行之前，反着取会成环；指令号要在事务外向发号器申请，事务里不调 RPC。帮战待入账行（`guild_war_credit_owed`，r2-gw#5 / #6）是同一套写法，这里照抄，只差指令号：那边在结算事务前预发、存在行里；这边终结之前不知道要不要退，由转换现发。
   - **挡住注销与过户**：有待退款行就挡下单人的过户与删角冻结（`role_fence_pending.go`，与帮战待入账行同一口径），退款要先落到付款的这名角色身上。这一条排在「未决资产指令」那一条之后：买断指令离开未决与插待退款行是同一次提交，先查指令再查本行，冻结与终结怎么交错都至少撞上其中一条，不会从两者之间漏过去，所以终结事务不必再锁护栏副本。删角收尾兜底点删（`PurgeRemovedRole`，正常走不到）。
   - **scene 侧**：`asset_op_system.cpp` 的流白名单在 `GUILD_CREDIT` 一行加 `TX_GUILD_EMBLEM_REFUND`（`kAssetOpMaxTxPerStream` 从 5 提到 6，其余各行补一个 `TX_UNKNOWN`）；应用闸门里紧跟 GUILD_DEBIT 的单币种契约，退款包也必须恰好一种货币、不带物品与宠物，否则判坏包拒绝；`GainBlockService::CountsAsGain` 把它与拍卖退回、追杀令本金退还一样豁免（退回本人被扣的钱不是新增获得，否则被封禁获取的帮主这笔钱就退不回来）。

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
- 自动退款需要的四样东西（入账指令、待退款表、转换循环、锁序位置）全是既有机制的又一个实例，没有新机制：指令走现成的资产通道（收据、重投、按玩家分片、scene 白名单）；待退款表、转换循环、锁序位置、挂起判定照抄帮战待入账行；推送复用 `DELIVERY_DONE`，不加客户端可见的协议值。
- 欠款与终结同一次提交：进程在提交之后、打日志之前崩溃，欠款也还在库里，证据不再只剩那条已应用的买断指令。

**代价与边界**（12-07 改成自动退款时重写）：

- 落进窗口的情形没变：「scene 已扣到账、guild 还没终结」这段时间里有人解散（没有故障时只是一次回包加一个终结事务；guild 在 scene 扣款之后、终结之前宕机或回包丢失时，拉长到重投成功为止；下单人在这期间下线，就要等他下次上线）。变的是落进窗口之后的结局：从人工补偿变成自动原额退回。
- 退款可能晚到：下单人的未决指令满 16 条、或角色在寄售 / 过户 / 删角投票中（护栏冻结），这一行就留着，每轮重试，冻结解除后自动退；寄售可能持续几天。退款指令离线时停在离线停放档，上线后退。
- 每次转换现发一个指令号，没转成（仍满、冻结、已被别的副本转走）就作废：冻结几天的下单人每轮（默认 10 秒）废一个号。号段 63 位、按段在本地发，量可以忽略；为省号而在内存里留号或把号预发进行里，都比现在复杂（预发要在终结之前知道要不要退）。
- 混版本滚动：老 scene 的流白名单里没有 `TX_GUILD_EMBLEM_REFUND = 64`，答 UNKNOWN（不记账），这条退款按最大退避反复重排、不终结，并触发 `AssetOpUnknownOutcome`；scene 升级完之后下一次重投就到账。上线前不考虑（游戏未上线，库可以清空）；上线后照交易类型的通用纪律，scene 先于 guild 滚动。
- 客户端只收到 `DELIVERY_DONE`、重拉背包，灵石回来了，但没有一句「买断退款已到账」的提示。这一情形近乎恒为 0，为它加一种客户端可见的推送类型不值；需要时加一个 `GuildChangeKind` 新值，服务端只改 `OnAssetFinalized` 这一个分支。
- 付款的角色已删除：挂起判定挡着有待退款行的角色进删角冻结，正常走不到；绕过护栏删掉的，转换见到墓碑就删行放弃并打 ERROR，钱随角色作废（与帮战待入账行同一结论）。
- 退款本身送不到（见上面「人工补偿步骤」）仍要人工，正常路径走不到。

**没选的做法**：

- **记下来、人工补偿（12-05～07 的做法）**：三个漏洞：要有人看到告警或日志才补，晚补、漏补都是玩家的真实损失；计数与 ERROR 日志都在提交之后才发，进程恰好在提交与打日志之间退出，证据只剩那条已应用的买断指令（终态行只保留 30 天，`AssetOp.TerminalRetentionDays`），而且「已应用的买断关联不到帮会行」分不出是这种情形还是正常到账、日后才解散；告警规则当时也没有部署。
- **经邮件退款**：系统附件邮件要走活动导入加封签（[mail-system.md](mail-system.md)），个人邮件只能带文字；邮件自己的恰好一次也要另做。资产通道本来就是「一边扣、另一边加」恰好一次的通道，退款走它，收据、重投、分片、scene 白名单全是现成的。
- **在终结事务里直接插退款指令**：要先锁 seq 行分 seq，终结事务已持指令行，反序成环；指令号要调发号器（RPC），事务里不调 RPC。
- **复用帮战待入账表 `guild_war_credit_owed`**：名字会误导（这不是帮战入账）；它的指令号是结算前预发、存在行里的，买断终结之前不知道要不要退，预发等于给每一笔买断都多发一个号；按种类区分的分支会让两边的转换都变复杂。单独一张表、照抄同一套写法，读起来最直接。
- **终结事务里先锁下单人的护栏副本**：护栏副本是全序的第一把锁，要锁就得让所有终结者都改取锁顺序；挂起判定「先查未决指令、再查待退款行」的顺序已经让冻结不可能从两者之间漏过去，不需要这把锁。
- **新增推送类型「买断退款已到账」**：见上面「代价与边界」。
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
| 到账，帮会已解散 | 任一 | 只有下单人 | 不推：没有人可以告知；灵石走 §1.4 的自动原额退回（12-07 起），退款到账时只推下单人 `DELIVERY_DONE` |
| 没扣成（拒绝、中止、放弃） | 下单时当场 | 只有下单人 | 不推：结局在回包里（拒绝还带着原因） |
| 没扣成（拒绝、中止、放弃） | 后台循环 | 只有下单人 | 只推下单人 `EMBLEM_UNLOCK_NOT_CHARGED`（12-07 补） |
| 只扣到一部分 | 任一 | 只有下单人 | 不推：「没扣成」对它不成立，徽记不解锁，assetop 记 ERROR、转人工补偿。扣款包只有真实灵石一种货币，scene 正常路径走不到（扣不成时没有改动、回 RETRY），只可能来自人工终结，这一行是防御 |

- 收件人取终结之后的成员，不用下单那一刻的名单：后台循环可能在下单之后很久才终结，期间有人进出。下单人那时已经不在帮里的，不在收件人里。
- 没扣成不推 `EMBLEM_CHANGED`：客户端收到这种推送会提示「帮徽已更换」，对一笔没成的买断是错的。后台终结的那一笔改推单独一类 `EMBLEM_UNLOCK_NOT_CHARGED`，只给下单人，见下面「已知边界」。
- 下单人自己的摘要域从「未知种类，三个域全加」收成只有帮会域：终结不改捐献页、商店页与活动页的拉取结果。
- 读帮会成员失败只记日志：推送与摘要都是提示，事实源是库里的帮会行，成员下次打开帮会界面时的拉取兜底；回调跑在提交之后，不能把一次已提交的终结报成失败。
- 徽记编号越界的坏行（预留时已校验，正常不会有）到账时照样会扇出一次，帮会其实没变，只是多一次提示与拉取。

**水平扩展**：指令在哪个 guild 副本上终结，就在哪个副本上发；读成员走既有的帮会缓存，摘要写核心 Redis（每人一个键），推送走既有通道。副本之间不需要协调。

**没选的做法**：

- 只给后台循环那条路补一个分支，下单接口里原来那段不动：两处各管一条路，上面第 2 种漏法还在，以后改收件人口径也要改两处。
- 在终结事务里把成员名单读出来带给回调：为一个提示在持锁期间多读一次全帮成员，不值。
- 没扣成时也推同一种提示让下单人重拉：客户端会显示「帮徽已更换」。

**下单人的「没扣成」提示（2026-12-07 已补）**：原先后台终结而且没扣成（余额不足被拒、超时中止、长期不在线被放弃）时，下单人没有任何提示：他最后看到的是回包里的「正在结算」，重拉帮会信息只能看到徽记还锁着，看不出这一笔已经了结、灵石没扣、可以重新买。现在只给他推 `GUILD_CHANGE_KIND_EMBLEM_UNLOCK_NOT_CHARGED = 17`（`target` = 下单人，`actor` = 0）。客户端（`GuildClient.HandleGuildChanged`）只看 `target` 是不是自己，状态栏写「帮会徽记买断未成交，灵石未扣除，可重新买断。」，**不排帮会重拉**：帮会快照一点没变，重拉只会用「帮会信息已更新」把这句盖掉；也不借被请离 / 解散专用的 `_pendingNotice`。当场终结的不推（结局在回包里）；只扣到一部分的不推（见上表）。

客户端顺带补了两处背包重拉：当场到账的买断回包（`UnlockGuildEmblem` 收到 `APPLIED`）与后台到账时 `target` 是自己的 `EMBLEM_CHANGED`，都触发 `AssetsChanged` 重拉背包（灵石少了，scene 没有余额推送）。

**改动与测试**：`go/guild/internal/logic/guild_emblem_logic.go`（两个新函数；下单接口去掉原来那段；12-07 没扣成分支推 17）、`economy_logic.go`（`OnAssetFinalized` 加分支）、`push.go`（`assetFinalizedSyncDomains` 加一种、`changeKindLabel` 加 `emblem_unlock_not_charged`）。不连库的单测 `guild_emblem_logic_test.go`：`TestFanOutEmblemChanged_*` 四个（后台终结全帮都推、当场到账不推下单人、下单人已离帮、帮会已解散），`TestOnAssetFinalizedEmblemUnlock_NotChargedTellsOnlyTheBuyer`（后台终结只推下单人、同步投递不推）、`..._PartialChargeIsLeftToManualCompensation`（只扣到一部分不推）、`..._AppliedWithoutRepoDoesNotPanic`；`sync_digest_test.go` 的 `TestAssetFinalizedSyncDomains` 加一行。客户端 EditMode：`GuildUiTests` 的 `EmblemUnlockNotChargedPushTellsTheBuyerWithoutRefreshingTheGuild`、`BackgroundEmblemUnlockReloadsOnlyTheBuyersBag`。「当场到账后同帮在线成员收到推送」要读库，没有自动用例，交 Gemini 冒烟时看。

顺带看到的帮战三种指令（`WAR_REWARD`、`BOUNTY_PAYOUT`、`BOUNTY_ESCROW`）在 `OnAssetFinalized` 里同样没有分支，12-05～07 已一并补齐，见 §1.7。

### 1.7 顺带补齐：帮战三种指令的终结（2026-12-05～07 已改；17～19 的生成物已随 `680740dda` 入库，12-07 追加的部分未生成；编译和单测都没有运行记录）

完整的分析、取舍与没选的做法写在帮会经济设计 [guild-phase2/05-economy.md](guild-phase2/05-economy.md) §5.30.1 与帮战计划 [guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md) 末节「帮战资产指令终结之后的提示（2026-12-05～07）」，这里只列和资产通道直接相关的三条：

1. **追杀令托管只扣到一部分时追杀令作废。** `applyCounterparty` 原先对所有种类的 `APPLIED_PARTIAL` 一律跳过对侧账。托管的对侧不是账，是追杀令自己的状态：跳过的话追杀令永远停在「扣款确认中」，到期收尾与保留期清理都不认这个状态，它还会在 24 小时内占着这个目标「同时只许一张」的名额。现在托管是唯一的例外：`APPLIED_PARTIAL` 与被拒、中止、放弃一样把追杀令改成「扣款未成」（`ESCROW_FAILED`，`resolved_at_ms` = 终结时刻）；已经扣到的那部分与其他部分扣款一样由 assetop 记 ERROR、转人工补偿，这里不退（单币种扣款按 scene 的实现不会只扣一部分，实际只可能来自人工终结）。真库用例 `war_repo_test.go` 的 `TestPostBountyEscrowFinalizeSettlesTheBounty`。
2. **追杀令本金退还发布人改用单独的交易类型 `TX_GUILD_BOUNTY_REFUND = 63`，不判获取封禁。** 到期原路退回与撕单退发布人的那一半，原先复用领赏的 `TX_GUILD_BOUNTY_PAYOUT`，而它算新增获得：发布人被封禁获取银两时，scene 把这笔退款记成终局拒绝（`kAssetBlocked`），对侧账只做 CAS，本金就此消失。拍卖退回（`TX_AUCTION_RETURN`）、江湖战书退费（`TX_JIANGHU_DUEL_REFUND`）、赠礼退回（`TX_COSMETIC_GIFT_REFUND`）早已按「退回本人托管的资产不是新增获得」豁免，这里照同一口径：`GainBlockService::CountsAsGain` 加上它，scene 资产通道只在 `GUILD_CREDIT` 流放行它（`kAssetOpMaxTxPerStream` 从 4 提到 5，其余各行补一个 `TX_UNKNOWN`），这条流的调用方只有 guild 服务，guild 只给追杀令发布人、按托管额插这种指令（`war_repo.go` 的 `bountyTransferOps` 与 `ExpireBounty`）。领赏（给猎手、撕单给目标的那一半）仍是 `TX_GUILD_BOUNTY_PAYOUT`，照常判封禁。C++ 单测 `asset_op_system_test.cpp` 的 `BountyRefundOfOwnEscrowIgnoresCurrencyGainBlock`；Go 真库用例按交易类型分别断言领赏与退款（`warOpSilver` 多一个参数）。上线前不考虑存量行：游戏未上线，库可以清空；已经插下去的行按行上存的 `tx_type` 重投，不会和收据摘要对不上。
3. **帮战入账没有全部到账时告诉收款人。** 兑换、活动奖励被拒时，客户端重拉的商店页 / 活动页会列出结局与原因；帮战没有这样的页，只推 `DELIVERY_DONE` 的话玩家重拉背包什么也没多，不知道这笔没到。所以帮战两种入账按结局细分：全部到账推 `DELIVERY_DONE`，被拒 / 中止 / 放弃 / 只到一部分推新类型 `GUILD_CHANGE_KIND_WAR_CREDIT_NOT_DELIVERED = 20`，只给收款人，只在他手上没有回包时发。仍会被拒的只剩新增获得撞上获取封禁（按规则作废）与余额溢出、物品配置缺失这类坏数据（scene 打 ERROR，人工处理）。

## 2. 好友赠礼：接线之前必须满足的恰好一次合同

### 2.1 现状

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
- 「已过期」只在签发满 24 小时后才采信（`IsCosmeticGiftIssueExpiryPlausible`），不满 24 小时按未知处理。收件箱的签发窗是 7 天，刚签发就说过期，只可能是映射写错或两边时钟差得离谱。scene 时钟比收件箱快 5 分钟以上时收件箱也会回过期，这时同样按未知重投，等两边时钟对上。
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
- **删角收尾。** `RolePurge` 在墓碑之后（不可逆）先调 `voidOpenItemsOfRemovedRole`（同一函数也作废 Battle 结算域，§2.5 第 2 条末尾）：受赠方赠礼域里还在 PENDING 的条目改 VOIDED、`finalized_by = ROLE_REMOVAL`（新终结者，3）；其中的到账同一事务记退款（`recipient_removed`），退给他本人、还没终结的退款条目随账号作废。这一步排在去标识之前，要读载荷算款；重复收尾时条目已是终态，不会再记。欠他的退款发件行（他是送礼方）不在这里删，退款循环投过去得 `ErrRoleRemoved` 删行。
- **挂起判定（`RolePending`）。** 删角（删角令牌，含申请注销时的试探）不看赠礼域里还在 PENDING 的条目（判据 `removalVoidedItemSQL` 与收尾作废同一份，NULL、未知状态照旧挡），也不看欠他的退款行，理由见 §2.5 第 2 条。其余冻结（过户、维护）照旧看全部未终结条目，另外看欠这名玩家的退款行（blocker `player_inbox_gift_refund`）：换主之后才到的退款会落进新主人手里，而灵石是原主人付的。过户时还在途的到账不挡（入箱不核过户，§2.3「结局映射」），之后被拒产生的退款跟着角色走、到新主人手里：要挡就得跨分片按送礼方查别人收件箱里的到账，代价不值，同 §2.4 第 2 条的取舍。
- **锁序。** 副本 → 流行 → 条目 → 退款发件行。终结到账的事务里退款行排在最后（插入）；退款循环的删改是单语句自动提交，不和别的行锁同持；入箱走送礼方自己的事务，不持退款行锁。不会和本库别的事务成环。
- 送礼方执行退回消息：`kAssetFrozen` 回 `kDefer`，因为冻结会自己消失，记成终局拒绝的话这笔灵石就回不来了。其余失败只剩坏数据（缺货币组件、余额溢出），回 `kRejected` 并打 ERROR，人工核对。**`TX_COSMETIC_GIFT_REFUND` 加进了 `GainBlockService::CountsAsGain` 的豁免**：退的是本人付出的灵石，与 `TX_AUCTION_RETURN`、`TX_JIANGHU_DUEL_REFUND` 同一口径。它只由 scene 内部调用，不在资产通道任何一条流的允许表里，别的服务借不到这个豁免。

**第 5 条，返回值都判**：上面每一处发号、扣款、入账、授予的返回值都判了。撤回执行器原来不看任何返回值，一律回「已应用」，现在分三种：找不到标的的拥有位（主键不认识、期次号为 0、新加的标的种类漏了分支）回 `kRejected{kCosmeticGiftInvalidTarget}` 并打 ERROR，不谎报已收回；拥有位认识而本来就没置上，是幂等的空操作，照常回已应用；手记典藏缺持久组件回 `kDefer`。

**上限**：送礼方待投递满 5 笔（`kCosmeticGiftMaxPendingDeliveries`，等于周上限）就不收新单，在扣款之前回「服务不可用」。收件箱长时间不通时，不会越扣越多。受赠方原来的「待退回满 32 笔先延后入账」随待退回一起撤掉（`kCosmeticGiftMaxPendingRefunds` 已删），受赠方这边没有上限要守；退款发件表一张礼单最多一行，行数不超过被拒的到账数。

#### 结局映射

接线时，投递注入点按这张表把收件箱的答复翻译成四种结局。收件箱 `Store.Enqueue`（`go/player_inbox/internal/inbox/store_enqueue.go`）的判定次序是：字段与载荷校验 → 玩家存在（`PlayerExists` 查 data_service 的 `player_route` 有没有归属）→ 锁原角色（冻结回 error `ErrOriginalRole`；已删除先按唯一键查收据，收过照常回 DUPLICATE 或冲突，没收过回 `kPlayerInboxRoleRemoved`；过户不拦赠礼的入箱，只有 Battle 结算核原主）→ **按（玩家, 生产方, 请求号）判重** → 签发时间窗 `[now−7d, now+5min]` → 容量。另有三个事实：终态行是永久收据，不清理（收件箱设计 §9.1）；删角收尾只给收据去标识、不删（同上，2026-12-05 起）；`player_route` 行从不删除（`go/data_service/internal/store/route_store.go`），所以已删除的角色过得了「玩家存在」，由角色护栏答。据此：

| 收件箱的答复 | 映射成 | 理由 |
|---|---|---|
| `Code=0`，`Created=true`（新建） | `kAccepted` | |
| `Code=0`，`Created=false`（DUPLICATE：同键同摘要） | `kAccepted` | 同一张礼单早已收下 |
| `ErrPlayerNotFound` | `kRejectedTargetGone` | 路由行从不删除，查不到说明这个号从来没有归属：以前没存过，以后也存不了 |
| `kPlayerInboxRoleRemoved` | `kRejectedTargetGone` | 只在角色护栏是墓碑（删角已提交，不可逆）而且对方没有这条请求的收据时才回。墓碑之后收件箱不再建任何条目，收据也不删，所以「现在没有」就是「永远不会有」 |
| `ErrIssuedOutOfWindow` | `kRejectedIssueExpired` | 判重排在时间窗之前，收据又是永久的：回它就证明对方没有这张礼单的收据 |
| `ErrFull` | `kOutcomeUnknown` | 对方消费之后会腾出位置 |
| `ErrIdempotencyConflict` | `kOutcomeUnknown`，打 ERROR | 同一礼单号、内容不同：对方可能收过另一份字节。只可能是缺陷，退款可能白送，交人工查 |
| 其余非 0 的 `Code`（字段、载荷校验） | `kOutcomeUnknown`，打 ERROR | 只说明「这份字节现在过不了校验」。校验规则跨版本变过时，同一张礼单可能早已收下，退款不安全 |
| error 链含 `ErrOriginalRole`（冻结，或副本自愈之后仍判不了） | `kOutcomeUnknown` | 冻结会恢复。删角准备期的删角令牌也是冻结，删角可能被撤销 |
| 其余 error（库故障、超时、传输失败、服务不可用） | `kOutcomeUnknown` | |

**收件箱答「角色已删除」（2026-12-05 已补）。** 原先删角之后入箱一律回 `ErrOriginalRole`，和冻结分不开。发给已删角色的赠礼，以及退给已删送礼方的退回，会永远按未知重投：送礼方的 5 笔额度被占住，灵石退不回来。现在的做法（收件箱设计 §6.2「已删除的角色」、§9.1）：

1. **只认墓碑。** `FenceRoleAuthority.LockCurrent` 改成 `rolefence.Lock` 加 `rolefence.Check`（单名角色的 `LockAll` 就是这两步），在 Check 之前认出墓碑，回 `ErrRoleRemoved`。墓碑是账号为空且令牌为 0，`rolefence.ValidState` 保证账号为空的合法状态令牌一定是 0。墓碑之后不会再有版本更大的非墓碑状态，本库副本见到就是终局，不必先自愈。冻结（包括删角准备期的删角令牌）照旧自愈后重跑，仍冻结就回 `ErrOriginalRole`。删角冷静期里护栏没有变化，赠礼照常入箱。
2. **先查收据再答。** 入箱（非 Battle）遇到 `ErrRoleRemoved`，先按（玩家, 生产方, 请求号）查收据：收过就照常回 DUPLICATE，正文不同回冲突；没收过才回业务码 `kPlayerInboxRoleRemoved`（tip 29015，非故障）。不能跳过这一步：删角之前已经入箱、回包丢了的赠礼，重投时若直接回「已删除」，送礼方会把已送达的灵石再退一次。墓碑之后护栏拒绝一切新条目，收据集合不再变，所以这次读是事务外的普通读。
3. **删角收尾不删收据。** `PurgeRemovedRole` 原来整行删 `player_inbox_item`。删了以后，生产方在墓碑之后重投就分不清收过没收过，上一条说的重复退款又会出现。现在只删 `player_inbox_stream`，条目留下唯一键、seq、摘要、状态与签发时刻，载荷、操作者、备注、原账号清空（去标识），`updated_ms` 不动，同 `match_rating_applied`、`guild_jianghu_grudge_applied` 的先例（[account-deletion.md](account-deletion.md) §6.2）。收尾时赠礼域之外的条目都已是终态（还有待处理的会被 `RolePending` 挡在删角准备之前）；赠礼域还没终结的条目由收尾先作废、记退款，再去标识（§2.3 第 4 条「删角收尾」，2026-12-07）。
4. **只认 `ErrOriginalRole` 的路径行为不变。** `ErrRoleRemoved` 包着 `ErrOriginalRole`：消费、运维、Battle 结算照旧按「角色核不过」处理（Battle 有 Match 的原件核对，不走第 2 条）。GM 处置已删除的角色现在回 `kPlayerInboxRoleRemoved`，原来是让人一直重试的 `kPlayerInboxStaleOwner`。
5. **运维不能作废赠礼条目。** 入账、退回条目带着送礼方已扣的真实灵石。到账条目作废了，礼没送到，送礼方的待投递记录早已删掉，钱没人退；退款条目作废了，送礼方的灵石回不来。现在运维作废 `PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT` 域一律回 `kPlayerInboxItemStateConflict`，和 Battle 结算域同一处理。撤回条目在 GM 域，不受影响。原来的代价是注销被赠礼卡住时没有人工解围的办法；2026-12-07 起删角不看赠礼域（§2.5 第 2 条），这一条代价没有了，拒绝作废只剩「毒消息要修代码」一种代价，和 Battle 域一样。

#### 水平扩展

赠礼在 scene 一侧没有跨节点状态。待投递在送礼方存档里，跟着玩家走。运行期投递表每个 scene 线程各持一份，只装本线程已载入的玩家；谁持有玩家谁投，换节点、重启之后由载入对账接着投。收件箱按玩家分片，幂等键是礼单号。交接之前旧节点发出、还在途的那一次，和新节点载入之后的重投都到了收件箱，也只收一份；交接期间旧节点不可改，不再投，结局也落不了盘，归属围栏还挡住它的存盘。重试挂在主 EventLoop 的 1 秒节拍上（`PlayerAppearanceSystem::Tick` 第 3 段，表空时 O(1)），不开新线程。加减 scene 副本不需要任何协调。

退款在收件箱一侧（2026-12-07）：发件行在收件箱本库，按送礼方分片，和条目表同一个 `RowShard`。退款循环只在维护领导者上跑，工作量和「被拒的到账」成正比，不和在线人数、送礼量成正比：绝大多数赠礼被收下，表常空，一轮就是 64 次走 `(shard, next_attempt_ms)` 索引的空扫描；一轮最多 64 × 100 行，挂在既有的提醒节拍上，不开新线程。以后真要多副本分担，按片做 HRW 归属、把条件加在扫描的 `LIMIT` 之前即可（同 match 终局发件箱的 `WorkShardFilter`），主键和索引都已按片开头，不改表；互斥照旧靠条件写，分工只省重复劳动。收件箱副本本身无状态，按 CPU 加减。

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

1. **scene 没有通用的入箱入口。** 收件箱的 `Enqueue` 现在没有给 scene 用的 RPC：要么给 scene 开一个按生产方鉴权的入箱接口，要么由某个 Go 服务代投。三个注入点的生产实现在这之后写，按 §2.3「结局映射」翻译答复。请求号用礼单号，签发时刻用记录里的 `issued_at_ms`。入账和退回发给的不是同一个人，可以共用 scene 生产方。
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
     - Battle 结算：**已改（12-07，另一窗口；未生成、未编译、未运行）。** 问题：match 的个人结算发件箱只认 APPLIED，这名玩家的匹配票停在 state 3、整队开战停在 4，收件箱的 Battle 条目挡删角，运维作废对 Battle 域两种模式都拒；冷静期里他进不了游戏，注销永远完不成（战斗中掉线之后再没上线、执行期踢线落在战斗结束与结算执行之间都会这样）。修法与赠礼同一口径：删角（含申请时的试探）不等「已完赛、只等结算执行」的这一局——票 state 3 且有 COMPLETE 终局、整队 launch 与成员行都是 4 且有 COMPLETE、Battle 条目还在 PENDING；进行中的战斗、NULL 与未知状态照旧挡，过户照旧挡。墓碑之后各自收尾、不互相等：收件箱作废 Battle 条目（`ROLE_REMOVAL`，不退给任何人），match 释放他的票，整队关单认他的墓碑，match 发件箱查到 VOIDED 或「角色已删除」就销成 `dispatch_state=3`、不再重查。细节见 [account-deletion.md](account-deletion.md) §6.2「已完赛、只等结算的一局」、[收件箱](player-inbox-service.md) §6.2「已完赛、只等结算的 Battle 条目不挡删角」与 [cross-zone-matchmaking.md](cross-zone-matchmaking.md) 文末 2026-12-07 一节。
3. **撤回（渠道拒付回收）**：策划文档写的赠礼流水表（`player_cosmetic_gift_log`）仓库里没有，也没有任何服务生产撤回消息。接线时要定：谁从一笔被撤销的付款找到要撤回的礼单、流水放在哪个库。另有三处已知问题，接撤回时一起定：
   - **幂等键会撞**：撤回和入账发给同一个受赠方。如果撤回也用 scene 生产方 + 礼单号作请求号，收件箱会判成内容冲突。撤回要另取请求号（新取一个永久 ID，礼单号放进载荷），或者另用一个生产方。
   - 撤回角色形象、而受赠方没有别的已拥有形象可换时，拥有位清了但人还穿着；当前永久形象一律视为已拥有（`player_appearance::IsOwned` 的旧角色兼容），这次撤回实际没有生效。现在打 ERROR `metric=cosmetic_gift_revoke_no_fallback_appearance`，要定回落到哪个默认形象。
   - 撤回换掉了穿戴中的形象时不调 `BroadcastAppearanceChanged`，周围玩家要等重新进入视野才看到；选角目录照常由存盘提交回调同步。

   撤回执行器本身按标的清拥有位，重复执行无害（§2.3 第 5 条）。

### 2.6 归属与测试

- 代码：`cpp/libs/services/scene/player/system/player_appearance.{h,cpp}`（发件箱、送礼入口、三个执行器、生命周期钩子与节拍）、`appearance_rules.h`（上限、超时、退避、过期可信判定）、`cpp/libs/modules/gain_block/gain_block_service.h`（退款不算新增获得）、`proto/common/component/player_comp.proto`（待投递记录；受赠方待退回字段 25 于 12-07 退役）。顺带改正了 `go/player_inbox/internal/constants/constants.go` 一句过期注释（它还写着「终态行保留 30 天」，实际上收据是永久的），「已过期」能证明没收过，正依赖这一点。
- 单测 `cpp/tests/bag_test/player_appearance_test.cpp` 的 `CosmeticGiftExactlyOnceTest`，14 个，未运行（12-07 按退款改由收件箱产出重写了受赠方一侧的用例）。原来的 `FriendCosmeticGiftRealDiamondOnlyInboxCreditRaceRefundAndChargebackRevokeM4` 按旧接口写，已删除，它的断言都搬进了下面这些用例：
  - 存盘提交之前不投递：`GiftIsDispatchedOnlyAfterTheSaveCommitsAndIsDeletedOnceAccepted`。
  - 结局未知不退款，载入后重发：`UnknownOutcomeNeverRefundsAndTheGiftIsRedeliveredAfterReload`、`DispatchWithoutAnAnswerTimesOutAsUnknownAndTheLateAnswerIsIgnored`、`PendingRecordsWaitWhileTheDispatcherIsNotWired`。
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
  - 用例：`gift_refund_test.go`（`TestDecideGiftRefundRelay` 决策表、`TestGiftRefundBackoffDoublesAndCaps`、`TestGiftRefundReasonAndTrigger`、`TestGiftRefundRelayLabelsArePreregistered`）、`loops_test.go` 的 `TestGiftRefundRoundScansAllShards`；真库用例在 `gift_refund_integration_test.go`：`TestIntegrationGiftRefundIsOwedInTheAckTxAndRelayedExactlyOnce`、`TestIntegrationGiftRefundRelayDropsRetriesAndReissues`、`TestIntegrationRemovalPurgeSettlesOpenGiftItems`、`TestIntegrationGiftItemsAndOwedRefundsBlockTransferButNotRemoval`（要 `-tags integration` 和测试库）。
- 没有自动用例的一环：C++ 消费方把执行器的拒收 tip 写进确认的 `reason`、收件箱据它选退款原因，两头各有单测（`AlreadyOwnedCreditIsRejected…` 断言执行器回的 tip，`TestGiftRefundReasonAndTrigger` 断言原因映射），中间「拉取 → 执行器 → 记账 → 存盘 → 确认」整条链没有端到端用例；「收件箱在含结局的存盘提交之后才确认」是 `PlayerInboxSystem` 的既有规矩，有它自己的测试。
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
| 后台终结且没扣成时下单人没有提示（§1.6） | 已改（12-05 服务端、12-07 客户端）：只推下单人 `EMBLEM_UNLOCK_NOT_CHARGED`；客户端文案待 Gemini 导表 |
| `OnAssetFinalized` 对帮战三种指令走「未知种类」：打 ERROR、不推 | 已改（12-05～07）：入账推 `DELIVERY_DONE` / `WAR_CREDIT_NOT_DELIVERED`，托管推 `WAR_BOUNTY_ACTIVATED` / `WAR_BOUNTY_ESCROW_FAILED`（§1.7） |
| 追杀令托管只扣到一部分时追杀令卡在「扣款确认中」 | 已改（12-05），作废（§1.7 第 1 条） |
| 追杀令本金退还复用 `TX_GUILD_BOUNTY_PAYOUT`，被封禁的发布人退款被记成终局拒绝 | 已改（12-07）：新交易类型 `TX_GUILD_BOUNTY_REFUND` 豁免获取封禁（§1.7 第 2 条）；待 Gemini 生成协议 |
| 好友赠礼按 §2.3 改造（礼单号、发件箱、退回、返回值），收件箱答「角色已删除」；退款改由收件箱事务发件箱产出、赠礼不挡注销（§2.3 第 4 条、§2.5 第 2 条） | 12-05 部分已随 `680740dda` 入库，编译和单测没有运行记录；12-07 部分已改，未生成、未编译、未运行，待 Gemini 生成协议、建表、编译与单测（`docs/PROGRESS.md` 12-07 条目）；生产接线仍是 TODO，接线之前要先有 scene 的入箱入口（§2.5 第 1 条） |
| 好友赠礼撤回的流水表与生产者 | TODO，接线时定；撤回的请求号不能与入账相同，撤回形象的回落与广播一起定（§2.5 第 3 条） |
| Steam DLC 幂等键与修订号 | TODO，接线时定 |
| Java 版仓库对齐 | TODO（`PARITY.md`） |
