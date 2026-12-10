# r2 第 5 轮·独立复核任务说明（2026-12-04）

> 第 5 轮四路查找共 8 条发现（medium 3、low 5），其中 6 条由查找窗口当场改了代码。写的人与复核的人要分开，所以另开窗口复核。
> 本文是各复核窗口共用的说明；你负责哪一块，看开窗口时给你的那句话，再读 §5 里对应的小节。

## 1. 身份与约束

- 仓库 `F:\work\xuanming-ai-workspace\xuanming-server-mmo-cpp`〔2026-12-08 更正：即本仓 `luyuan-cpp/xuanming-server-mmo` 在本机的共用检出（AGENTS §9 按 GitHub 地址定位，不写死盘符）〕，分支 `main`。第 5 轮的基线是 `067cc18fe`。**2026-12-07 更正**：第 5 轮的改动已经在 12-05 的提交 `680740dda` 及之后的提交里，`git diff HEAD` 看不到。看改动用 `git diff 067cc18fe -- <文件>`，再用 `git log --oneline 067cc18fe..HEAD -- <文件>` 分清哪些是第 5 轮的（之后的提交还带着导航、配表、装备强化等别的改动）；新增文件直接读。
- 只在 `main` 上干，不开分支、不开 worktree，不 `git commit` / `push` / `stash` / `checkout` / `reset`。
- 不跑构建、测试、协议生成、导表（AGENTS §10.1，交 Gemini）。两个只读预检可以跑：`python tools/scripts/test_cpp_no_raw_pointer_member.py`、`python tools/scripts/test_cpp_async_callback_capture.py`（路径以仓库里实际位置为准）。
- 不开子代理、不开新窗口、不联网。
- 同一个检出里还有别的窗口在干活。**只碰 §5 里写给你的文件**；`docs/PROGRESS.md`、`docs/design/data-overwrite-rollback-audit-r2-20261019.md`、`docs/handoff/` 下的交接单、`docs/README.md` 都不要动，由主会话统一汇总。
- F: 盘今天掉线过三次。读文件或 git 莫名失败时先看 `Get-Disk` 里还有没有 KIOXIA 那块盘；掉线了就停止往 F: 写，把进度写到 `C:\Users\luyua\AppData\Roaming\Claude\side-session-notes\local_d31c9002-70c1-474c-ae5c-e7e953446882\`，然后停下说明。
- 把力气花在这一块的改动和它的直接调用方上，不重查整条链路。（12-07：本周 Fable 额度已用完，12-10 重置；负责人把三个复核窗口换成 Opus 5.5 Max 跑。）

## 2. 要回答的三个问题

1. **发现成立吗。** 先读结果原件里的那一条（`trigger`、`reachability`、`refute_attempt`），再自己读代码试着推翻：触发时序每一步是否真能发生、有没有它没看到的保护、可达性与级别定得对不对。
2. **修得对吗。** 逐处读 diff 和周围代码：
   - 原问题的每条触发时序是否都被关掉，有没有只关了一半的；
   - 有没有引入新的数据问题：重复扣或重复发、丢资产、卡死不可恢复的状态、别的调用方被误伤、事务边界与加锁顺序、重放与重投是否幂等、旧数据（修复前落库的行）遇到新代码怎么走；
   - 新增的单测是否真的咬得住：去掉修复它会不会红；真库用例是否会被 Skip 混过去；
   - 设计文档里这次修复是否写全五项：问题、方案、为什么这样选、被否决的做法、代价与边界；
   - 是否守了仓库规矩：命名准确（AGENTS §8）、日志英文而注释中文（§2）、提示码只走 `Tip.xlsx`（§4）、proto 字段号不复用（§7.3）、一库一服务且事务里不调 RPC（§7.6）、Prometheus 不用 `player_id` 当 label（§9）、C++ 无裸指针成员与异步回调捕获规则（§11）、不开新线程（§9）。
3. **还剩什么。** 查找窗口记成 TODO 或「残余」的，按负责人 12-04 的话「查出的问题不要等以后，现在修」「先按最标准的定」处理：能在这一块里收掉的就收掉，收不掉的写清为什么、卡在哪。

## 3. 能不能改代码

- **甲、乙两块可以改**（写这些代码的窗口已经收工）：复核查出的必修项当场改，§5 里点名的遗留项也在这里补。改了代码就补单测、更新所属设计文档的五项。你写的新代码没有人复核过，在结果文件里单列出来，主会话会再看。
- **丁、戊两块只读代码，不改**（写这些代码的窗口还要接着改相邻的文件，两边同时改会互相冲掉）：把必修项写进结果文件，写到对方照着就能改的程度（文件、函数、改成什么、为什么）。设计文档也不改。

## 4. 输出

写一个文件：`docs/handoff/data-overwrite-audit-r2-round5-20261204/review-<key>.json`（UTF-8 无 BOM，一个 JSON 对象），写完在上面那个 C: 目录里留一份同名副本。字段：

```json
{
  "piece": "甲|乙|丁|戊 与一句话范围",
  "verdicts": [
    {"finding_title": "结果原件里的标题", "holds": "成立|部分成立|不成立", "severity": "同意原级别，或改成什么、为什么", "notes": "推翻尝试与结论"}
  ],
  "fix_review": [
    {"level": "必修|建议|提示", "location": "文件:行", "problem": "哪里不对", "trigger": "什么时序下出事", "suggested_fix": "改成什么", "fixed_here": true}
  ],
  "new_findings": [
    {"title": "", "severity": "high|medium|low", "kind": "新问题|已登记变种", "related": "", "locations": [], "trigger": "", "reachability": "", "registered": "", "fix": "", "confidence": "", "refute_attempt": ""}
  ],
  "leftovers": [{"item": "遗留项", "status": "已补|没补", "detail": ""}],
  "changes_made": ["你改过或新建的文件"],
  "for_gemini": ["要 Gemini 跑的命令"],
  "unread": ["该读没读的"],
  "coverage": "读了什么、怎么读的"
}
```

`fix_review` 没有必修项就明说「复核通过」。最后给负责人一段简短的中文汇报：每条发现成立与否、必修几条改了几条、遗留项收了哪些、这个窗口能不能关。

## 5. 各块

### 甲（key = `trade-mall`）：官方订单合同与商城人工单

- 发现：结果原件 `fresh-eyes-asset.json` 第 1 条（medium，官方订单合同转人工后没有出口并卡住现任主人的角色）与第 4 条（low，线索 1：商城 `CREATE_REFUND`、`MARK_DELIVERED` 不问 trade）。
- 设计：`docs/design/jubaozhai-market.md` §15.7.2；`docs/ops/trade-commerce-quarantine-runbook.md` §4.2、§6；`docs/design/account-role-authority.md` 与 `docs/design/horizontal-scale-logical-db.md` 里挂起全集第三条例外；`docs/design/payment-recharge.md` §22.6。
- 代码：`go/trade/internal/commerce/` 的 `engine.go`、`official_reversal.go`、`tick_isolation.go`、`manual_plan.go`、`manual.go`、`role_authority.go`、`mall.go`、`schedule.go`，测试 `manual_test.go`、`manual_db_test.go`、`role_fence_tidb_test.go`；`java/mall_game/src/main/java/com/game/mall/ManualAdminStore.java`、`ManualAdminApi.java`，测试 `ManualAdminStoreTest.java`；`java/gm_admin/frontend/src/api/gm/ops.ts`，测试 `java/gm_admin/src/test/java/org/jeecg/modules/gm/GmDualControlJournalTest.java`。
- 要特别想清的：
  - `official_refund`（状态 8）改成引擎不推进的停靠态。人民币寄售的 `rmb_refunding` 也靠状态 8 推进，停靠是否只落在官方合同上；停靠之后退款待办由谁建、什么时候建，会不会有订单从此退不出款。
  - 挂起全集的第三条例外「前任主人的官方合同不算现任主人的挂起」：放开过户、出售、删角之后，这张合同名下还在途的发放指令会不会发到新主人身上；「在途指令仍由 `trade_asset_op` 挡」这句话在代码里是否成立。
  - 官方合同放开人工 `refund`（`planOfficialRefund`，不加腿）：前置条件能否保证不会「退了款又发了货」；与商城新增的 `RETRY_DELIVERY` 交错时各种先后（先 trade 后商城、先商城后 trade、两边各做一半）结局是否都对。
  - 商城删掉 `CREATE_REFUND` 之后，后台前端、双人复核流水、手册里有没有残留的入口或说法；`MARK_DELIVERED` 只核销偶数修订号扣回人工单的判定是否写对。
- 遗留项（在这里补）：① 已交付后角色换主再被渠道撤销的合同，现在留在人工队列当墓碑，trade 侧没有「核销结案」动作；② 停靠在 `official_refund` 的合同名下被拒的发放指令不会被标成业务已消费（`engine.go` 的阶段列表不含它），是慢速存储泄漏。
  - **2026-12-05 更新：这两项查找窗口已经补了代码（未编译、未运行），复核窗口不要重做，改成复核。** 设计在 `docs/design/jubaozhai-market.md` §15.7.3，手册在 `trade-commerce-quarantine-runbook.md` §4.2「就地结案」一段。多出来的代码：`official_reversal.go`（`stageOfficialWrittenOff`、`officialHeldBy`、`planOfficialCloseAsIs`、两个回执函数）、`manual.go`（`ManualCloseAsIs`、`settlingFor`、存盘前按 `opsConsumedStage` 标消费）、`manual_plan.go`、`engine.go`（`opsConsumedStage`）、`go/trade/cmd/commercefix/main.go`、`java/gm_admin/.../GmTradeController.java` 的动作白名单、前端 `tradeManual.ts`；测试 `manual_test.go` 的三个 `TestOfficialCloseAsIs*`、`official_reversal_test.go` 的 `TestOpsConsumedStageCoversEveryStageTheEngineStopsAt`、`manual_db_test.go` 的两个 `TestRealDBOfficialCloseAsIs*`。
  - 这一段要特别想清的：`close-as-is` 的终局判定表（买家是否持有 × 付款是否有效）有没有漏格或判反；核销终局记成已取消之后，到期集合、挂起全集、两个回执函数、付款修订重开这四处是否都按设计表现；「加了没发出的腿」标成被取代会不会丢证据或让引擎之后重发；对买家仍是原主的合同也开放这个动作，有没有被滥用来绕过扣回的口子（现在靠双人复核与手册的操作顺序）；人工路径上标消费与引擎路径的锁序是否一致。商城侧缺「扣回人工单转退款」的动作，记了 Java TODO，评一下在它补上之前手册写的「线下退款、不要标已交付」够不够。

### 乙（key = `guild-match`）：帮徽买断与生死状归属冻结

两件互不相干的小改动，放在一个窗口里。

- **帮徽买断**。发现：`fresh-eyes-asset.json` 第 2 条（medium，第一笔扣款没结局时可再下一单，两笔都扣真实灵石）与第 6 条（low，扣款到账时帮会已解散，没改）。设计：`docs/design/fair-monetization-v2-asset-seams.md` §1。代码：`go/guild/internal/data/guild_emblem_repo.go`、`guild_repo.go`、`asset_store.go`（没改，终结事务在这里），`go/guild/internal/logic/guild_emblem_logic.go`，测试 `go/guild/internal/data/guild_emblem_repo_test.go`。
  - 要想清的：预留事务里 `emblemUnlockPendingTx` 查在途买断指令，注释说「READ COMMITTED 下普通读即可」，在 guild 行 `FOR UPDATE` 之后这句话是否成立（TiDB 悲观事务、两笔并发预留）；「在途」的集合是否包含结局未知的指令、是否漏掉某个中间状态；终结事务里置解锁位与指令置 `APPLIED` 是否同一事务；帮主离线时在途窗口最长多久，这段时间新帮主被挡是否写进了代价。
  - 遗留项（在这里补）：第 6 条。帮会解散时买断指令还在途，扣款到账后解锁位无处可置，真实灵石白扣。先核对解散路径是否等在途资产指令结束，再按最标准的做法定（挡住解散，或到账时记 orphan 并原路退回），五项写进同一份设计文档 §1.4。
    - **2026-12-05 更新：查找窗口已经补了代码（未编译、未运行），复核窗口不要重做，改成复核。** 做法是两层：解散事务把本帮在途的买断截止提前（与未决捐献合成一趟、按指令号升序点改），没扣的改发中止；已经扣到账的照常终结，记 orphan、打 ERROR、人工补偿。没有做自动退款，理由与没选的做法在设计文档 §1.4。多出来的代码：`economy_repo.go`（`accelerateDeadlinesOnDisband`、`accelerateOpDeadlines`，点改语句改名 `sqlAccelerateOpDeadline`）、`guild_emblem_repo.go`（候选读）、`guild_manage_repo.go`（解散调用点）、`asset_store.go`（`applyCounterparty` 的买断分支、`compensationOwed`、ERROR 日志）；测试 `guild_emblem_repo_test.go` 新增三个用例，另有四个静态与计划回归跟着改（`point_lock_order_test.go`、`activity_repo_static_test.go`、`economy_repo_test.go`、`economy_lock_plan_mysql_test.go`）。
    - 这一段要特别想清的：买断候选集「只由持有 guild 行锁的预留事务插入」是否成立（有没有别的路径插这种指令行）；两类候选合成一趟升序之后，解散事务与离帮、被踢、终结、重排、清理在同一批指令行上有没有新的取锁反序（TiDB 悲观事务）；提前截止之后重投循环是否真的对这一流改发中止、scene 对已扣的那一笔答复什么；不做自动退款而走人工补偿，对真实灵石是否够（设计文档写了要补自动退款需要的三样东西）；跟着改了判据的静态回归是否还守得住原来那条纪律。
  - **12-05 又补了一处，一并复核**（提示缺口，不是数据问题；设计同一份文档 §1.6）：买断到账后「告诉全帮」从下单接口挪到指令终结的提交后回调，下单当场到账与后台循环补到账共用一处。代码：`go/guild/internal/logic/guild_emblem_logic.go`（`afterEmblemUnlockFinalized`、`fanOutEmblemChanged`，下单接口去掉原来那段）、`economy_logic.go`（`OnAssetFinalized` 加分支）、`push.go`（`assetFinalizedSyncDomains` 加一种）；测试 `guild_emblem_logic_test.go`、`sync_digest_test.go`。
    - 这一段要特别想清的：挪走之后当场到账那条路有没有少发（原来用下单前的成员快照，现在在回调里重读帮会，读失败就不发）；回调拿到的上下文在两条路上各是什么、够不够读一次帮会；没扣成不推、只给下单人加摘要，客户端的「处理中」会不会一直不恢复（文档记了已知边界）；下单人的摘要域从三个收成一个有没有漏掉会变的页面；帮战三种指令仍走「未知种类」分支，记了 TODO 没改，评一下该不该在这一轮定。
    - **2026-12-07 更新：上面最后两问已补了代码（未编译、未运行），复核窗口改成复核。** 后台终结且没扣成时只给下单人推 `EMBLEM_UNLOCK_NOT_CHARGED`（17），客户端只提示、不重拉帮会；帮战三种指令补了分支：入账推 `DELIVERY_DONE` 或 `WAR_CREDIT_NOT_DELIVERED`（20），托管推 `WAR_BOUNTY_ACTIVATED` / `WAR_BOUNTY_ESCROW_FAILED`（18 / 19）。顺带改了：帮战当场投递带插行令牌、回包只在真终结时报终态、帮战结算不打同步投递标记、发追杀令回包回读追杀令、托管只扣到一部分时追杀令作废、本金退还改用新交易类型 `TX_GUILD_BOUNTY_REFUND = 63`（不判获取封禁）、帮战窗口关着时记「总览已过时」。设计 `docs/design/fair-monetization-v2-asset-seams.md` §1.6～§1.7、`docs/design/guild-phase2/05-economy.md` §5.30.1；代码 `economy_logic.go`、`war_logic.go`、`guild_emblem_logic.go`、`push.go`、`data/asset_store.go`、`data/war_repo.go`、C++ `gain_block_service.h`、`asset_op_system.cpp`，客户端 `GuildClient.cs`、`GuildWarClient.cs`、`GuildUiRoot.cs`、`GuildWarWindow.cs`。
    - 这一段要特别想清的：「一行只有一个终结者、推送至多一次」在当场与后台两条路上是否都成立；结算不打标记之后，当场终结的那几笔是否恰好推一次；发单回包与后台推送先后到达时客户端是否总停在终态；托管只扣到一部分时作废、扣掉的那部分转人工是否够；63 的获取封禁豁免会不会被用到真正的获取上（只有撕单退发布人那一半和到期退回用它）。scene 每流白名单上限 4 改 5、其余各流补的 `TX_UNKNOWN` 不会被放行：`IsTxAllowed` 只比前 `txCount` 项（已读代码核对）。
- **生死状归属冻结**。发现：`fresh-eyes-asset.json` 第 5 条（low，线索 2：恩怨录入账用结果到达时刻的归属修订号，查不到按 0 记）。设计：`docs/planning/battle-jianghu-grudge-duel-bounty-v1.md` §9。代码：`go/match/internal/logic/global_match.go`、`jianghu_duel_logic.go`、`jianghu_duel_logic_test.go`，`go/match/internal/authority/jianghu_grudge.go`，`proto/battle/battle_data.proto`（`JianghuDuelBattleContext` 新字段 13、14）。
  - 要想清的：13、14 两个字段号此前是否用过或被 `reserved`；冻结值从成局提交点到结果入账的每条路径（正常结算、重投、弃赛、超时 ABORT）是否都带得到；冻结时取的修订号来源是否就是入场事务里核对过的那一份；读恩怨录与一笔勾销用的「调用者本次会话的归属修订号」从哪来、客户端能否伪造；没有冻结值的遗留对局跳过入账并打 ERROR 是否合适（项目未上线，数据可清）。

### 丁（key = `appearance`）：选角目录外观副本投影（只读代码）

- 发现：结果原件 `fresh-eyes-save.json` 唯一一条（low，永久外观的选角目录副本丢了同步不自愈，迟到的旧同步能把新外观盖回去）。
- 设计：`docs/design/role-appearance-directory-projection.md`。
- 代码：`cpp/libs/services/scene/player/system/player_appearance.cpp`、`player_appearance.h`，测试 `cpp/tests/bag_test/player_appearance_test.cpp`；`go/data_service/internal/store/account_role_appearance.go`、`internal/svc/role_fence.go`、`internal/server/account_role_appearance.go`，测试 `go/data_service/internal/store/account_role_appearance_tidb_test.go`。
- 要特别想清的：
  - data_service 现在自己强读存档资料行再写目录。存档库归 go/db，这次读走的是不是仓库里已有的、被允许的访问路径（对照 `docs/rules/invariants.md` 的逻辑库自治与 `go/data_service/internal/store/player_store_access.go` 的先例）；读与写不在一个事务里，「写后复核最多三轮」能否保证最终写进去的不是旧值，三轮都在变时调用方怎么收场。
  - scene 的待同步条目不再随实体销毁而删：条目表会不会无界增长（data_service 长时间不通、大量玩家进出）；玩家换到别的节点后旧节点的条目一直重试是否无害；回调捕获与线程归属是否守规矩。
  - 每次载入多发一次对账：登录洪峰时对 data_service 的压力在设计里有没有交代。
  - 设计文档 §5 的残余 1（进程死在存盘提交与目录确认之间，那个旧外观随后被下架，角色从选角列表消失且进不去）。写这段代码的窗口打算这样收：登录侧在因「外观已下架」隐藏角色或拒绝进游戏之前，先请 data_service 按存档投影一次、重读目录再判断，为此让 login 也能触发 `UpdateRoleAppearance`（现在只认 scene 的调用证明）。评一下这个做法有没有洞，有没有更标准的做法。
- 同一个文件里的好友赠礼（`SendCosmeticGift` 等）不在这一块，别的窗口负责。

### 戊（key = `own-zone`）：本区判死接管的 etcd 复核（只读代码）

- 发现：结果原件 `partition-core.json` 唯一一条（low，已登记变种：本区判死接管只看本副本的注册表镜像，镜像停住期间重新注册的活节点被判死）。
- 设计：`docs/design/cross-zone-scene-travel.md` §11.5、§11.6；`docs/design/scene-owner-reentry-barrier.md` §3.5。
- 代码：新增 `go/scene_manager/internal/logic/own_zone_gone_recheck.go`、`own_zone_gone_recheck_test.go`；改 `enterscenelogic.go`、`owner_replaced.go`、`owner_replaced_test.go`、`load_reporter.go`、`leader_gate.go`，`go/scene_manager/internal/metrics/metrics.go`。（12-07 补：同一窗口 12-05～12-07 又加了 `world_channel_owner_gone.go`、`leader_candidacy.go` 及各自的 `_test.go`，`load_reporter_full_sync_test.go`，改了 `world_init.go`、`world_rebalance.go`、`world_autoscale.go`、`foreign_zone_registry.go` 与 `deploy/k8s/scene-manager-alerts.yaml`；设计 §11.7、§11.8 与 §11.6「同批订正」。）
- 要特别想清的：
  - `registryRecheck` 改成泛型之后，原来的 GO-3 顶替判定行为是否一点没变；合并读「只复用调用者到达之后才发出的那一轮」是否真的做到，有没有可能复用到一份更早的读结果。
  - 复核是在什么锁里做的（玩家锁、zone 锁），最多等 500ms 会不会拖住别的请求；etcd 不通时真死节点名下的玩家接管不了，这个代价与同族别处的复核是否一致、写没写进文档。
  - 「还在册」时请 load reporter 重跑全量同步、同一节点 30 秒最多一次：有没有可能因此一直修不好镜像。
  - 新指标 `scene_manager_own_zone_gone_recheck_total{zone_id,scope,result}` 的 label 基数。
  - 同族里还只看镜像或领导者负载集就动手的路径：世界频道死节点改派（`world_init.go` 两处）、均衡搬迁（`migrateWorldChannel`）、`resolveScene` 的死节点自愈、懒改派。（12-07 更正：这几条连同缩容排空的死属主收尾共五处，12-05 已由分区推演窗口加了复核，见 `cross-zone-scene-travel.md` §11.7；这一项改为复核已写的代码。）逐条读清它们判死凭的是什么、镜像停住时会不会把活节点上的东西改派走、后果涉不涉及存档写权，核对已加的复核是否到位。这一项只出结论，不改代码。
