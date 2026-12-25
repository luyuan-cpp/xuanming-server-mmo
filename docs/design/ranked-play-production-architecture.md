# 《论剑 / 人宠会武》生产级强一致性与水平扩展架构设计

> **2026-12-25 修订**：§2.1 的锁序最前面加了参战者的护栏行，§2.6 补上「人注销以后不再被写回来」（代码写完，在工作区，没编译、没运行）。
>
> **2026-12-22 修订**：§2.1、§2.2 的流派汇总改成后台成批合并，§2.5 换季整段重做（代码写完，在工作区，没编译、没运行）。这几节写的是现状，旧做法只在「问题分析」里提到。
>
> 本文记录《论剑 / 人宠会武》（V1–V7）在 **数据强一致性、无死锁锁序、多副本水平扩展、Redis Cluster 分片防热点、大事务拆分与真注销合规** 上的核心工程设计、根因分析与落地实现，作为长期维护与 Java 双版对齐的架构事实源。

## 1. 总体拓扑与无状态水平扩展原则

`go/match` 与 C++ `battle` 节点均为**无状态多副本水平扩展架构**（按 CPU / 房间负载扩缩容，禁止任何单机权威状态）：

| 层级 | 权威/协调介质 | 水平扩展与防热点策略 |
|---|---|---|
| 排位赛季、积分、宿敌、名局、换季状态机 | TiDB / MySQL（`mmorpg_match` 权威库） | 全副本直连权威库，状态迁移由行锁 + CAS 保护；后台任务按 etcd 成员表 HRW（`OwnsWork`）分工 |
| 排行榜投递（`match_rank_source` / `match_rank_outbox`） | SQL 64 分片发件箱 | 按 `battle_id % 64` 拆成 64 片，多 `match` 副本按片并发投递，彻底消除单游标写热点 |
| 高段排位实时直播索引（V7 擂台直播） | Match 私有 Redis Cluster（16 桶分片） | 独立 16 桶 ZSET `spectate:ranked:active:{srk:0..15}`，hash tag 分散到 16 个不同 slot + 单副本 1s `SingleFlight` 读缓存 |
| 问道名局 Top 5 热门流派读路径（V6） | 单副本 5s `SingleFlight` 缓存 + 只读快照事务 | 将万级并发大厅读压成每副本每 5 秒最多 1 次 TiDB 查询（`N/5 QPS`），且按 `season_id` 自动失效 |
| 赛季换季与收尾（§2.5，2026-12-22 重做） | SQL 状态机，每个事务至多 500 行，断点落库可续跑 | 自成一个循环，不和投榜共用；排位只关到在途的局打完，名次与荣誉在新赛季开了以后后台发；所有外部 RPC 严禁放入 SQL 事务内 |
| 名局流派汇总（§2.1，2026-12-22 改） | 每局只写自己的待了结行，负责的副本每 5 秒成批合并 | 入账事务不再碰全服共享的流派行，加副本能加快入账 |

---

## 2. 问题诊断与核心工程方案（非显而易见的生产级解法）

### 2.1 评分入账的锁序,与名局流派的增量合并(2026-12-22 改成后台合并)
- **问题分析**:
  1. **死锁(已解决,做法保留)。** 早期在玩家循环里逐个锁 `match_ranked_featured_build` 的流派行,两局会以相反的次序拿锁。后来改成先在内存里把同一局、同一流派的出场数、胜场合并成一条,循环结束后再按次序写。
  2. **热点(2026-12-22 解决)。** 死锁没了,热点还在:高分段答案集中,最热门的那几个流派几乎每局都出现,每一局的入账事务都要锁住同一行直到提交(约 20~30 毫秒),一行每秒只过得去 30~50 局。按 DAU 1 亿、一千万人打排位、每人每天 5 局、一局 10 人估,平均约 58 局/秒,峰值 200~300 局/秒。对局结果的消费是所有模式共用的一条流,排位在这一行上排队,别的模式的结算跟着慢。
  3. **第一次出现的流派会丢计数。** 汇总行还不存在时锁不住(读已提交,见[水平扩展](./horizontal-scale-logical-db.md) §8.7「锁不存在的行等于没锁」),两局都当成第一次,后写的盖掉先写的。
- **做法:入账事务只留增量,负责的副本成批合并。**
  1. 入账时在内存里合并出本局的流派汇总(`collectFeaturedBuild`、`featuredBuildsOfBattle`),写在这一局的待了结行 `match_ranked_unsettled.featured_builds` 上(`settleRankedBattleTx`)。这一行按打散的对局号落位,和评分同一个事务提交:评分算了,增量就一定在。
  2. 赛季后台每 5 秒跑一轮 `mergeFeaturedBuilds`:一批 200 局,把同一流派的增量加在一起,每个流派只写一次汇总行,再删掉这批待了结行。加和删同事务,不会丢也不会并两遍。一批约 50 毫秒,约合每秒 4,000 局。
  3. 合并前先锁最新的赛季行。平时只有一个副本在合并(`OwnsWork`);归属换手的几秒里两个副本可能同时进来,靠这把锁排队。
  4. 榜面(Top 5)因此最多晚 5 秒,和它本来就有的 5 秒缓存同一个量级。
- **锁序(加锁时照此)。** 入账一笔:
  ```
  role_fence(player_id ASC,参战者每人一行;2026-12-25 加)
    → match_rating_applied(battle_id)
    → match_rank_source(source_epoch, mode, shard)
    → match_rating(player_id ASC, mode)
    → match_ranked_player_season(season_id, player_id ASC)
    → match_ranked_battle(写本局每人一行,顺手删本人 30 天前的;2026-12-22 加,本人评分行已锁着,不会互等)
    → match_ranked_rivalry(本局每对对手两行,一条语句写完;2026-12-25 改,原来排在上一行前面,逐对锁、逐对写)
    → match_ranked_unsettled(battle_id)
  ```
  合并一批:最新赛季行 → 这批待了结行 → 流派汇总行(主键升序)→ `match_battle_report`(battle_id 升序)。入账不再碰流派汇总行,也不碰战报正文,两条链路只在待了结行上相遇。

  护栏行从头锁到提交,5 对 5 一笔约 90 条语句。2026-12-25 第二人复核以前约 190 条,其中 100 条是逐对读、逐对写宿敌行;现在一条语句读完(`loadRivalryRecordsTx`)、一条语句写完(`writeRivalryRecordsTx`),成局那一步读宿敌也用同一个读函数。护栏行排在计分分片前面,等分片的时候已经在手里;别的改分片行的地方都不碰护栏行,不会互等。删角收尾清汇总表上的名字,次序和合并相同:最新赛季行 → 流派汇总行 → 战报正文。为什么要锁、影响多大、否决了什么,见 [account-deletion.md](./account-deletion.md) §6.2「迟到的战果」。
- **否决的做法**:
  - 把流派行拆成多片计数:代表战报要跨片比高低,战报正文的引用数更难做对,读前五还得先合并。
  - 流派计数挪到事务外,或者攒在副本内存里定时刷:崩一次丢一批。
  - 不加锁直接 `SET 出场数 = 出场数 + 1`:仍然要持有那一行的写锁到提交,热点没变。
  - 另建一张增量表:待了结行本来就要写、要删,放它上面少一张表、少一次写。
- 代码落点:`go/match/internal/authority/ranked.go`。用例:`TestCollectFeaturedBuildAggregatesOneBattle`、`TestFoldFeaturedBuildsCountsEveryBattleAndPinsTheBestReport`、`TestRankedTiDBFeaturedBuildsMergeAcrossBatches`、`TestRankedTiDBTeamBattleKeepsEveryRivalry`、`TestPurgeTiDBFindsSeasonRowsByPrimaryKey`(一次查多行宿敌走不走主键)。

### 2.2 「问道名局」代表战报的引用护航与换季释放
- **问题分析**:玩家个人战报列表 `match_player_battle_report` 按每人最近 100 场淘汰(`evictBattleReportsTx`),每次挤出都会对 `match_battle_report.ref_count` 减一,归零就删正文;战斗没录播、回放被合法丢弃时也没有正文。早期换代表战报时既不核正文在不在、也不加引用,高段选手再打满 100 场或删角之后,全服点「观摩名局」一律报 `ErrBattleReportNotFound`。
- **做法**(2026-12-22 起都在合并那一步做,原来在入账事务末尾):
  1. 本局确有战报正文,才允许成为某个流派的代表战报(`foldFeaturedBuilds` 的 `reports`)。这里不锁正文:正文要是在这之后被删,加引用时那一行不在,点开会提示没有战报,下一局高分的会顶上。
  2. 换上的加一份引用,换下的减一份,最后由 `adjustBattleReportRefCountsTx`(`battle_report.go`)按 `battle_id` 升序一次改完,归零的删正文。`CommitBattleOutcome` 也在事务末尾按同样的次序碰这张表,不成环。
  3. 换季收尾的最后一步(`rolloverReleaseReplays`)一批 500 个流派放掉旧季的引用。原来是一个事务放完全季,流派多了会超时。

### 2.3 V7「擂台直播」高段排位抗 PVE 稀释：16 桶 Redis Cluster 独立索引 + 单飞缓存
- **问题分析**：通用观战活跃索引 `spectate:battles:active:{sba:0..15}` 按 `created_at_ms` 倒序混放全服 PVE、帮战、生死状与高段排位。上线后高频 PVE 副本几秒钟内就会把正在激战的高段排位局挤出前 20 甚至前 100，导致「擂台直播」横幅长期显示空态。如果把所有高段排位塞进单个 Redis Key，又会在 Redis Cluster 上形成单分片热点。
- **解决办法（水平扩展 16 桶分片 + 1 秒 SingleFlight + 优先配额窗）**：
  1. **16 桶分片键**：新增 `spectate:ranked:active:{srk:0..15}`（按 `battle_id % 16` 落 16 个不同 hash slot，天然满足 `clusterredis.MatchPrivateKeys` 守卫前缀 `spectate:` + hash tag，加 Redis 主节点即可线性分摊写压）；
  2. **分数与生命周期设计**：ZSET score 采用 `created_at_ms` 而非评分，与 `spectateActiveIndex` 复用完全相同的 TTL 过期分界（`cleanupExpiredSpectateIndex` 定期 16 桶 pipeline `ZREMRANGEBYSCORE` 兜底清扫），杜绝进程崩溃导致的死键永久泄漏；
  3. **读路径抗冲击**：`SpectateLobbyCache` 将 `Featured` / `Ranked` / `Active` 三路 16 桶 pipeline 合并结果统一纳入每副本 **1 秒 `SingleFlight` 缓存**，无论大厅 QPS 多高，每个 `match` 副本每秒最多回源 Redis 一次；
  4. **防稀释优先配额**：`ListWatchableBattles` 按「运营赛事局 → 高段排位直播（优先占 `min(remaining, max(limit/2, 10))` 席，按 `ranked_peak_rating_centi DESC` 排序）→ 通用活跃局去重补齐」三段组装，既保证高段排位永不被万级 PVE 稀释，又不饿死普通观战大厅。
  5. 代码落点：`go/match/internal/svc/spectate_lobby_cache.go`、`go/match/internal/logic/{spectate_index,spectate,gather,listwatchablebattleslogic}.go`。

### 2.4 论剑大厅高并发读压降：5 秒 `SingleFlight` 流派缓存 + 无写事务快读
- **问题分析**：每场论剑结算确认后客户端会自动刷新 `GetRankedProfile`，叠加大厅切页流量，此前每次调用都开读写事务 `BeginTx` 并实时跑 `match_ranked_featured_build` 的 `ORDER BY ... LIMIT 5`。
- **解决办法**：
  1. 当前赛季走无事务快读 `readCurrentSeasonFast`（仅首次空表冷启 S1 时回落写事务）；
  2. 全服 Top 5 热门流派经 `Store.featuredCache`（5 秒 TTL + `syncx.SingleFlight` + 返回深拷贝防污染）按 `season_id` 缓存，换季提交点主动 `Invalidate()`，将全服并发读压到每副本常数级 `0.2 QPS`；
  3. 玩家个人进度、权益、宿敌账本都在事务外逐条普通读，不加锁（`LoadRankedProfile`）。这里原来写的是「在只读快照事务内一次取齐」，2026-12-10 起已经不是：这个连接池上开的事务进来先要占写者槽位、改一行，声明只读会被数据库拒绝。几段读因此不是同一刻的，只供大厅展示，段与段之间没有要守的关系；
  4. `CheckCandidateIndexes`（`schema.go`）在启动与迁移后强制核验 `match_ranked_battle`、`match_ranked_featured_build`、`match_ranked_rivalry`、`match_ranked_player_season(season_id,standing_key,player_id)` 全部热路径索引，缺索引直接拒绝接流。（2026-12-22：`match_formation` 上按赛季的那条索引删了，换季不再扫对局表。宿敌账本的索引换成 `(season_id, player_id, decided_battles, updated_ms)`：大厅只要交手最多的前几位，原来按「胜 + 负」现算现排，要把这名玩家本季碰到过的对手全读一遍；现在把这个数存成一列，和胜、负同一条语句写，沿索引倒着读前几行就停。）

### 2.5 赛季换季与收尾(2026-12-22 整段重做,取代原「8 阶段状态机」)
- **问题分析(旧实现)**:
  1. **读写量跟着参赛人数涨。** 停招在一个事务里关掉全服的票和整队单;两步「排空」每一拍把整季的对局读一遍;发荣誉把整季玩家读进内存排名次,续跑时又从头读;最后一个事务放掉全季的战报引用。人一多必然超时,而且重来还是超时,换季永远卡在那一步。
  2. **荣誉发完才开新季。** 排位关着的时间跟着参赛人数走,一千万人就是几个小时。
  3. **和投榜共用一个循环。** 换季一步 20 秒,投榜就停 20 秒。
  4. **停招和正在提交的成局没有互斥。** 停招先翻赛季状态、再数还有没有在打的局,正在提交的那一局这时还看不见,停招之后又冒出一局旧季的。
  5. **向 `rank` 核对榜首从来没成功过。** 用的是给玩家看榜的接口,后台调用没有玩家会话,一律被 rank 的入口护栏拒绝;代码把错误吞掉,静默退回本地排序。旧文写的「事务外向 `rank` 核对榜首」实际没有发生。
  6. **卡住没有告警。** 赛季到期之后停在哪一步、停了多久,没有任何读数。
- **做法:分成两段,排位只在前一段里关着。** 负责的副本(`OwnsWork("ranked-season")`)每 5 秒一轮,依次做三件事:合并流派增量(§2.1)、推进当前赛季、给旧季收尾,各自 10 秒期限,一件失败不耽误另两件(`MaintainRankedSeasons`)。只有关旧季的排队票由全部副本分着做。

  | 阶段(值 = 已经做完的事) | 这一步做什么 | 一个事务碰多少 | 排位 |
  |---|---|---|---|
  | 0 → 1 停招 | 锁赛季行、改全部成局闸、赛季转「结算中」,同事务 | 固定 256 行 | 从这里关上 |
  | 1 → 2 对局了结 | 每个副本关自己那几片还在排的旧季票:一次读 500 张,一张一笔事务(`closeEndedSeasonTickets`)。负责的副本先看待了结表里还有没有本季的局,再看旧季的票关完没有 | 一张票;之后是两次取一行的读 | 关 |
  | 2 → 3 停投榜 | 停掉本季的投榜来源,记下该投到哪 | 固定 64 片 | 关 |
  | 3 → 4 投完 | 等投榜循环把 64 片投完 | 固定 64 片 | 关 |
  | 4 → 5 封榜 | 调 `rank` 封榜(在事务外;重复封回「已经关了」,按封好算) | 1 行 | 关 |
  | 5 → 6 开新季 | 插新赛季行 | 2 行 | **重新打开** |
  | 6 → 7 排名次 | 按玩家号一批批算出名次排序键写进索引;写完定榜首 | 500 人 | 开着 |
  | 7 → 8 发荣誉 | 顺着排序键一批批写最终名次、发徽章、称号、题名 | 500 人 | 开着 |
  | 8 → 9 关季 | 一批批放掉名局占着的战报正文,放完赛季转「已关闭」 | 500 个流派 | 开着 |

  - **断点落库。** 做到哪一步记在 `rollover_stage`,翻到哪一行记在同一行的 `rollover_cursor_high/low`,和那一批的改动同事务提交。重启、换副本都接着做,重做一遍也不会多发(荣誉行按主键只插一次)。
  - **时间用完不算失败。** 一段的期限只剩 5 秒就不再开下一批,回 nil 等下一轮;回错误会让进程一直排空不了。事务冲突是确定没写,记一行日志,下一轮重做。
  - **关着的时间只剩「等在途的局打完」。** 正常是到期前最后一批局的时长。收尾每秒约 3,300~5,000 人(一批 500 人约 0.1~0.15 秒),要走两遍:一百万人几分钟,一千万人约 1.4 小时,都在后台,一季 56 天。这些是推的,没有实测。
  - **关票分给全部副本(同日复核补)。** 停招那一刻还在排的票,张数随在线人数涨。按平均排 10 秒推:同时在线 100 万约 4,500 张,2,000 万约 9 万张。一张约 5~7 毫秒,一个副本挨个关,前者半分钟,后者约 9 分钟:玩家一直看着「匹配中」,在途的局要是先打完,新季还得等关票。现在按玩家号分 64 片,和别的后台工作一样分给全部副本(键 `ranked-ticket-close`):每个副本只占一条连接,8 个副本关 9 万张约一分钟,加副本就更快。这些也是推的,没有实测。
- **停招为什么要一组闸、一张小表。** 要回答的是「本季还有没有没了结的局」,而且停招之后答案不能再变多:
  - **成局闸** `match_ranked_admission_gate`,256 条真实的行。成局事务最后锁自己那一条(对局号取模)、核对本季没停招,再登记(`trackRankedFormationTx`);停招一次改全部闸条,要等每一条上还没提交的成局。所以停招提交之后,不会再有旧季的局冒出来,之前的也都看得见。同一条上的成局要排队,300 局/秒摊到 256 条,每条每秒一两次。
  - **待了结表** `match_ranked_unsettled`,一局一行。成局时插;作废、发房前失败时删;评分入账时换成流派增量,并进汇总之后删。换季只看它空不空,读量只随在途对局数,不随历史。对局表只增不删,按它数会越来越慢。
  - 了结登记不会漏:所有成局都走 `claimTx`,所有作废都走 `commitAbortTx`,打完的排位局一定走到 `ApplyRankedRating`,三处都在各自的事务里销掉这一行。`TestRankedTiDBEveryExitSettlesItsBattle` 把每条出口走一遍。
- **名次怎么排。** 「分高的在前,同分先达到的在前,再按玩家号」压成一个升序整数 `standing_key`(`rankedStandingKey`),和 `rank` 榜的次序同一口径,`TestRankedStandingKeyOrdersByScoreThenTime` 钉着。赛季进行中它恒为 0,打一局不用改这条索引;换季时才成批算出来,下一步顺着索引 `(season_id, standing_key, player_id)` 走就是名次,不把整季读进内存。达成时刻新存一列 `rank_achieved_ms`,和投榜时报给 `rank` 的是同一个值。
- **榜首由本库排出的第 1 名决定**,终分到无双才题名,没到就空缺。展示名在事务外查 `data_service`(查不到用空串,不阻断换季)。写榜首之前锁住他的赛季行:他正好被删了角色就重选;我们先写,删角随后会清掉名字(§2.6)。
- **玩家看到什么。** 开新季之后旧季显示「结算中」,关季之后才显示榜首或空缺(客户端 `RankedSharedDrawer.cs` 本来就这样写,不用改)。
- **漏洞分析**:

  | 可能出的错 | 会怎样 | 靠什么挡 |
  |---|---|---|
  | 停招时有票刚核过「赛季开着」、还没入池 | 这张票留到新季成局,算新季的 | 可以接受;票进入可匹配状态时会再核一次赛季 |
  | 换季关票、整队单没人管 | 整队的单挂着成不了局 | 整队维护看到成员的票关了,就关整单(`MaintainQueuedTeam`) |
  | 关票的时候撮合还在拿这些票去试 | 一条语句关一批,和逐张锁票的成局互等,死锁,整批白关 | 一张票一笔事务([横向扩展设计](./horizontal-scale-logical-db.md) §8.7「一条语句改一批行」) |
  | 先看票、再看局 | 刚看完票,有一局发房前失败,把票退回了队里;再看局已经没有了,新季就开了,这张票带着旧季的分去成新季的局 | 先看局、再看票:局都没有了,就不会再有票退回来 |
  | 有副本读到的赛季行过时了,新季其实已经开了 | 把新季刚排上的票关掉 | 只关入队时刻早于旧季结束的;新季的开始就是旧季的结束 |
  | 有副本没把自己那几片关完 | 新季开不出来 | 副本退出以后,片自动归别的副本;还停着就由 `MatchRankedSeasonNotOpened` 报出来 |
  | 收尾翻页时有人删角,一页变短 | 按「不够一页就是完了」会提前收工,后面的人没有名次 | 读到空页才算完 |
  | 收尾和删角互相等 | 偶发死锁 | 数据库检出后回滚一方,下一轮重做 |
  | 赛季到期后停在某一步 | 全服排位关着没人知道 | 告警 `MatchRankedSeasonNotOpened`(到期 90 分钟还没开新季,最坏一局合计 75 分钟)、`MatchRankedSeasonNotFinished`(到期一天旧季还没关),说明里写着每一步卡住查什么 |
  | 关掉排位评分(`RatingEnabled=false`) | 换季不推进 | 和旧实现相同,评分关着本来就没有排位 |

- **否决的做法**:
  - 每次成局 `FOR UPDATE` 赛季行:全服的成局在一行上排队。`FOR SHARE`:TiDB 没有真正的共享锁。
  - 停招之后等几秒宽限代替闸:宽限多长都是猜,一笔卡住的事务照样漏。
  - 在对局表上加派生列或换索引来数「没了结的」:对局行只增不删,评分入没入账也不在那张表上;`(赛季, 状态, 时间)` 还会新造一个写入末尾。
  - 记一个「到这一局为止都了结了」的游标:对局号是打散的,新的局会落在游标前面。
  - 给 `rank` 加「翻已封榜全量名次」的接口:跨服务搬几百万行,而本库就能排出同样的次序。借玩家的看榜接口、失败就重试:永远被拒,换季永远卡住。
  - 只取 `rank` 的前一万名:一万名以后的人没有最终名次。
  - 赛季进行中就维护按分排序的索引:每局每人多改一条索引,整季只用一次。
  - 另建名次工作表:同样多的行再抄一份,还要清。按分数分布算名次:同分要看达成时刻,分布里没有。看战绩时现算:每看一次都要数比他高的有多少人。
  - 一条 SQL 给全季算排序键:又是一个大事务,而且排序口径要在 SQL 和 Go 里各写一份。
  - 和锦标赛共用一张闸表:键和生命周期都不同,省一张 256 行的表,换来互相牵连。
  - 关票仍由一个副本做,在进程里同时开几笔事务:分工不用改,但快慢只看这一个副本,还要和撮合、玩家请求抢它的 16 条数据库连接。
  - 把排位票的有效期截到赛季末,交给现成的过期清理:票的有效期就是延迟探测结果的有效期,排着队会续,入队、整队入队、续期三处都得记着截;整队还另有一套判过期。
  - 不关票,留到新季再成局:玩家要干等到新季开出来,还带着旧季的分去撮合。
- 代码落点:`go/match/internal/authority/{ranked_rollover,ranked,row_lock}.go`、`go/match/internal/logic/ranked_season.go`、`go/match/internal/metrics/ranked_season.go`、`deploy/k8s/match-alerts.yaml` 组 `match.ranked-season`。

### 2.6 删角真注销 6 张论剑表清理：利用宿敌对称性的零全表扫描方案
- **问题分析**：此前 `RoleFencePurge` 遗漏全部 6 张论剑排位表，导致已注销角色不仅残留个人数据与昵称，甚至仍保留在活跃赛季 `match_ranked_player_season` 中参与封榜排名与冠军评定。同时 `match_ranked_rivalry` 的主键与索引均以 `season_id` 打头，若直接 `UPDATE match_ranked_rivalry SET opponent_name='' WHERE opponent_id=?` 会引发全表扫描。
- **解决办法（对称主键点查，零全表扫描、零新增索引）**：
  1. 利用 `match_ranked_rivalry` 的**业务对称性**（只要存在 `(season_id, P, O)` 则必存在对端主键 `(season_id, O, P)`）：
     - 先收集被删角色参与过的赛季并集（`match_ranked_player_season` 索引 `(player_id, season_id)` ∪ 极小表 `match_ranked_season`）；
     - 一条语句带上全部赛季号，用主键前缀 `(season_id, player_id)` 读出他的一批宿敌行，最多 500 行；
     - 按**完整主键** `(season_id, player_id, opponent_id) IN (…)` 一条语句将对手镜像行中的 `opponent_name` 置空（保留对手自身胜负统计、彻底清除被删角色 PII）；
     - 同样按完整主键删掉他自己的这一批。一批一个事务，没清完接着下一批；
     - （原来逐赛季读、逐对手改，2026-12-22 改成分批、12-25 改成一条语句带全部赛季，原因见 [account-deletion.md](./account-deletion.md) §6.1。）
  2. 按 `featured_player_id` 清空被删角色在 `match_ranked_featured_build` 中的代表展示名（2026-12-22 加了这一列的索引；原来按赛季逐季扫流派表），并清掉他当过榜首的那几季的 `champion_name`；
  3. 随 `rolePurgeDeletes` 整删 `match_ranked_player_prefs`、`match_ranked_player_season`、`match_ranked_reward`、`match_ranked_battle` 个人行。
  4. （2026-12-25 补）清完以后不会再写回来：人已经注销、战果才入账的，入账不给他写行，也不写他的名字；他有的局流派增量还没并进汇总表，合并时看墓碑、不带他的名字，收尾清名字之前先锁最新的赛季行，和合并排出先后。见 [account-deletion.md](./account-deletion.md) §6.2「迟到的战果」。
  5. 代码落点：`go/match/internal/authority/` 的 `role_fence_purge.go`、`role_identity.go`（`lockRoleFences`）、`ranked.go`。

### 2.7 V7「不服再战」服务端原成局 O(1) 防伪校验
- **问题分析**：客户端发送 `ChallengePlayerRequest` 时可直接构造 `CustomDuelRules.rematch_source_battle_id`，若服务端不验真，任意篡改客户端可向全服陌生人伪造「论剑不服再战」弹窗或重放陈年旧局。
- **解决办法**：
  1. `validateCustomDuelRules` 拒绝 `rematch_source_battle_id != 0 && use_free_preset == true`；
  2. `Store.ValidateRankedRematchSource` 在创建切磋邀请前执行两次 O(1) 主键只读点查（零锁）：核对 `match_formation` 为正式自养 1V1 排位（`PVP_TEAM`、`ranked_season_id > 0`、`state != 5`、恰好 2 名敌对成员匹配 `{challenger, target}`），且 `match_battle_completion` 已落定 `COMPLETE` 且终局归档时间距今不超过 **10 分钟**（`rankedRematchMaxWindowMs`）；不合法或超期返回非故障业务拒绝 `ErrChallengeExpired`（不触发排空 `HOLD`）。

### 2.8 组队排位入队消除事务内嵌套连接池死锁
- **问题分析**：`team/sql_launch.go` 在已持有写事务 `tx` 与全员行锁的状态下调用 `s.authority.EnsureActiveSeason(ctx)`，后者内部重新 `s.DB.BeginTx` 借第二条 DB 连接。当并发量达到连接池上限（16）时，16 个协程各持 1 条连接等待第 2 条连接，触发经典连接池自死锁。
- **解决办法**：改为在既有事务内调用 `s.authority.EnsureActiveSeasonTx(ctx, tx, stamp)`，并统一版本不符返回码为 `constants.ErrRankedRuleVersionMismatch`。

### 2.9 客户端直播加载态异常收敛与版本回退统一
- **问题分析**：`RankedUiRoot.cs` 刷新 V7「擂台直播」时仅订阅 `SpectateClient.OnListUpdated`，若网络超时或限流触发 `OnError`，横幅会永久卡在「正在刷新当前高段排位激战…」；同时 `PresetSelected` 与 `SavePreset` 存在硬编码版本 `1u`/`2u` 差异。
- **解决办法**：在 `RankedUiRoot.cs` 对称绑定/解绑 `SpectateClient.OnError` 及时复位加载态并展示失败提示，并将未拉取档案前的 `ruleVersion` 回退统一为 `0u`（由服务端按当前生效规则版本判定）。

---

## 3. 生产运行参数基线（上线前标准定值）

| 参数 | 定值 | 说明 |
|---|---|---|
| `spectateIndexBuckets` | `16` | Redis Cluster 观战/高段直播分片桶数（建键后不可在线修改） |
| `SpectateLobbyCacheTTL` | `1s` | 单副本观战大厅列表 `SingleFlight` 缓存 |
| `featuredBuildsCacheTTL` | `5s` | 单副本「问道名局」Top 5 `SingleFlight` 缓存 |
| `rankedSeasonInterval` | `5s` | 赛季后台一轮的间隔（2026-12-22，下同；取代 `honorsSnapshotBatchSize`、`rankRolloverStepTimeout`） |
| `rankedSeasonPartTimeout` | `10s` | 一轮里合并增量、推进换季、旧季收尾各自的期限 |
| `rankedRolloverBatchSize` | `500` | 换季与收尾一个事务处理多少张票、多少名玩家或多少个流派 |
| `featuredBuildMergeBattles` | `200` | 流派增量一批合并多少局 |
| `rankedAdmissionGateStripes` | `256` | 排位成局闸的条数；要能被 16 整除（预切按它等分）。上线后要改，得挑没有在途对局的时候 |
| `rankedRematchMaxTTLSeconds` | `15s` | 1V1「不服再战」邀请应答有效期 |
| `rankedRematchMaxWindowMs` | `10 min` | 1V1「不服再战」战后合法发起窗口 |
| `rankSourceShards` | `64` | 排位投榜发件箱 SQL 分片数 |
