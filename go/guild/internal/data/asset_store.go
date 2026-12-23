package data

// 帮会资产指令的 assetop.Store 实现(设计 05-economy.md §5.19–§5.23;顶部"B4b 落地后的接口终稿"、
// D2 决策覆盖、90-consistency X-03 与 07-rollback-fail-closed.md §7.4.1 的订正优先于正文)。
//
// 它回答四件事:哪些行到期了(ListDue)、这一行归我处理(Claim)、这一轮没结论改天再来(Reschedule)、
// 结论定了一次性落库并做对侧账(Finalize / ResolveManually)。另有清理任务与 assetopfix 用的两个读。
//
// 落地恢复(docs/design/landing-recovery-sync-digest.md §5.3 / §6)追加三项可选能力与一列:
//   - assetop.PlayerPendingLister(落地唤醒按玩家列未决行)、assetop.PendingClassCounter(日对账,只读)、
//     assetop.Abandoner(超 180 天自动放弃,对侧账与 REJECTED / ABORTED 共用 applyCounterparty);
//   - last_send_ms 列按 go/shared/assetop/abandon.go 文件头「LastSendMs 契约」维护(见 lastSendMsOnInsert 上方的逐条对应)。
// 终结的摘要 bump 只在 logic.OnAssetFinalized(经 OnFinalized 回调),本文件**不**另加 bump 挂点。
//
// 与 go/trade/internal/data/asset_op_repo.go 同形,**有意不同的三处**:
//  1. Finalize 与 ResolveManually 都同写 next_attempt_ms = now(07 §7.4.1 硬要求):B5d 的回档检查按
//     "终态行的 next_attempt_ms = 终结时刻"查 `next_attempt_ms > since`,漏写 = 漏行 = 回档复制资产(fail-open),
//     清理判龄也会偏早。assetop.Store 的 Finalize 契约注释(reconcile.go:136-138)与 trade 都漏了它,别照抄。
//  2. 对侧账在同一事务里真的做了(资金 / 帮贡 / 次数 / 限购),trade 那边还只是 TODO。
//  3. ResolveManually 写审计两列之前自己校验长度(validateManualAudit,92 §10.5):列是 MEDIUMTEXT,库不兜。
//
// 事务入口是 assetop.WithTxRetry 而不是 guild 的 inTx,依据 90-consistency part2 §2 第 6 / 8 条与 X-03:
// 这里全是后台写,没有玩家在等"稍后重试"。inTx 把 1205 与重试耗尽归一成 ErrWriteConflict(给客户端的 busy tip)、
// 子预算按 op 固定 1500ms;后台写要的是 1205 也重跑(isRetryableBackground)、Finalize 2000ms / 其余 1000ms 的子预算。
// 两者隔离级相同(WithTxRetry 默认 READ COMMITTED,D7);提交后的缓存失效照样走 invalidateAfterCommit(opAssetFinalize)。
//
// 锁序与业务写事务一致:guild → guild_member → guild_player_op_seq → guild_asset_op → guild_daily_counter
// (全序见 economy_repo.go 文件头)。本文件的每条锁定语句都是完整主键等值点操作(2026-09-21 死锁修复契约 P3):
//   - 领取按主键 (op_id, player_id) 点改(一条语句,不先点锁,理由见下);重排 / 毒行 / 终结 / 人工终结在事务里**先** sqlLockAssetOp 主键点锁、
//     再按主键带复核条件点改(死锁复核 V1,理由见下方 TiDB 附加规则)。MySQL 下取锁顺序都是"聚簇记录 → 被改列所在的二级索引项";
//   - 对侧账锁 guild 行、成员行(guild_member 带 FORCE INDEX (PRIMARY),理由同 economy_repo.go 的 sqlLockMemberBalance);
//   - 终结在退次数 / 退限购分支另锁 guild_player_op_seq(p, op 的流)作计数行守卫(死锁复核 C6,sqlLockSeqGuard);
//   - 清理改成"普通读候选主键 → 逐行 RC 短事务{主键点锁 → 带复核条件的主键点删}",不再有经二级索引的范围 DELETE。
//
// 终结对 op 行的主键 CAS 不需要 seq 行守卫(friend 审计 #4 的修法 B 未采用):assetop.AllocateSeq 的未决行查询已改成
// 普通读(修法 A),预留事务对 op 表除自己插入的新行外不持任何锁,终结的主键 CAS 与它之间没有可反序的资源。
// 这条结论依赖**预留事务是 READ COMMITTED**(普通读才看得见前一个分配者已提交的未决行):guild 的 inTx 与
// 本文件用的 assetop.WithTxRetry(DefaultTxRetryConfig)都固定 RC,改隔离级之前先回来重判这里。
// 退款分支那把 seq 行锁管的是**计数行**(C6,TiDB 下 IODKU 与 Point_Get 在计数行上各持一半互等),与上面这条无关。
//
// 【2026-12-11 现状】本库的表已改成聚簇主键(docs/design/horizontal-scale-logical-db.md §8.6):主键索引键和行 key 是同一个键。
// 下文凡写「PRIMARY key → 行 key」的两步,在 TiDB 上现在是一步;语句末尾并行加锁的那一批里也不再有单独的 PRIMARY key;
// 「7 张表都是 SHARD_ROW_ID_BITS + PRE_SPLIT_REGIONS」不再成立,行 key 与各唯一键、索引的 key 仍然落在不同 region。
// 规则和代码照旧:每条语句锁到的键只少不多,原来不成环的现在也不成环,「同一行上 PRIMARY key 与行 key 各持一半」那一类不再可能。
// 这是读代码的推演,本文件对应的真库死锁用例要在重建后的表上重跑(交 Gemini)。
//
// 【2026-12-18 现状】主键换成 (op_id, player_id),表按 player_id 哈希分 64 区,分区号 = 重投与清理按玩家分工的片号
// (docs/design/horizontal-scale-logical-db.md §8.7「其余库同样形状的索引」,声明在 table_placement.go)。
// 按新的键结构把本文件头的论证重走一遍,规则(V1 / C5 / C6 / G-C2)和结论都不变:
//   - 一行上能被锁的键只有两个:行 key(聚簇主键 (op_id, player_id))和 uk_guild_asset_op 的 key
//     (player_id, stream, stream_epoch, seq)。唯一键含分区列,是分区内的本地索引;player_id 插入之后不变,行不会换分区。
//     所以一行的两个键都在同一个分区里,下面说的每个锁集都不跨分区。
//   - 点锁 sqlLockAssetOp 是 `op_id = ? AND player_id = ?`:完整主键等值,锁集只有行 key 一个键。只写 op_id 就成了 64 个分区上的
//     主键前缀范围读,不再是点锁 —— 所以本文件按行定位的语句全部带 player_id;调用方手里只有 op_id 的两处(人工终结、
//     assetopfix 读行)先用 ownerOfOp 探出玩家号。聚簇之后 SELECT … FOR UPDATE 的锁集本来就只有行 key,
//     走不走 Point_Get 快路径只影响往返和读量,不影响锁集。
//   - V1 / G-C2 照旧成立:带复核谓词的 CAS(重排、毒行、终结、人工终结、放弃、提前截止、清理点删)在语句末尾并行锁
//     {行 key, uk key};每个悲观写者都先点锁行 key 排成一列,拿到的一方之后新锁的只有 uk key,而没有人能不先拿行 key
//     就去锁这一行的 uk key —— 领取不先点锁,可它也是先锁行 key(见下方 2026-12-22 订正);预留插的是新行、新 uk 值。
//   - 一个事务里锁多行 op 的只有提前截止(离帮 / 被踢 / 解散):候选读回 (op_id, player_id),按这一对升序去重之后逐行
//     「点锁 → 点改」(economy_repo.go 的 compareOpKeys),所有调用方同一个顺序,仍然单向(P2)。
//   - 计数行(C5 / C6)不受影响:guild_daily_counter 的主键本来就以 player_id 打头,同一天也按 player_id 分了区,
//     每条语句都是完整主键等值或带 player_id 等值,锁到的还是那一行的行 key。
//   - 候选读(到期、清理、放弃、日对账、提前截止)照旧是不加锁的普通读。到期和清理按片分工,只读本副本负责的分区(shardedRead);
//     其余几条有意读全部分区,原因写在各自的语句常量上,清单由 table_placement_test.go 钉住。
// 没在真库上验的:分区表上 sqlLockAssetOp 的计划应是 Point_Get 且只落一个分区(交 Gemini,清单在 docs/PROGRESS.md 2026-12-18 的条目里)。
//
// 【2026-12-22 订正】下面「TiDB 附加规则」的做法照旧,其中两条理由已经不成立:
//   - 「自动提交语句按乐观两阶段提交,会与悲观锁互等、检测不到」:写连接池从 2026-10-27 起把事务外的单条写也包成悲观事务
//     (shared/authoritysql/driver.go 的 execLocked),本服务已经没有这种语句。
//   - 「带复核谓词的 UPDATE / DELETE 执行期间只读不锁,到语句末尾才一起锁」:悲观事务里的单表 UPDATE / DELETE,TiDB 读到行就锁行 key,
//     语句末尾才锁 uk key(v8.5.2 的 buildUpdate / buildDelete 都先加 SelectLock,handlePessimisticDML 最后锁剩下的键)。
//     所以按完整主键改一行,带不带复核谓词都是「行 key → uk key」,与先点锁再改同一个顺序。
// 先点锁仍然保留:顺序写在自己的语句里,不依赖 TiDB 怎么安排计划;还分得清「行没了」和「条件没对上」。
// 来龙去脉见 docs/design/horizontal-scale-logical-db.md §8.7「一条语句改一批行」。
//
// TiDB 附加规则(2026-09-21 死锁复核 G-C2 / C5 / V1):**凡是悲观事务会锁到的行(行 key 或任一唯一 key,含非聚簇 PRIMARY),
// 多 key 写(改到二级索引列、删行)一律进显式 RC 事务,且先用快路径主键点锁**,不走自动提交。
// TiDB 默认 pessimistic-auto-commit=false,自动提交语句按乐观两阶段提交;7 张表都是 SHARD_ROW_ID_BITS + PRE_SPLIT_REGIONS,
// 行 key 与各索引 key 落在不同 region,prewrite 按 region 并行,于是可能先写上一部分 key 的乐观锁、再在另一个 key 上
// 撞到悲观事务的锁;对方随后要的正是被乐观锁占着的那个 key —— 这种互等不在 TiKV 死锁检测器的等待图里,
// 只能等锁超时或乐观锁 TTL 过期。环不需要对方改非唯一索引项:只要对方锁住这一行的行 key 或任一唯一 key 就够。
// **只进显式事务还不够,写之前必须先点锁**(V1 订正:此前这里写的"进事务后写者都先在行 key 上串行"不成立)。
// 带复核谓词的 UPDATE / DELETE(`op_id = ? AND status = ? …`)不走 Point_Get 快路径:执行期间只读不锁,到语句末尾才把
// {行 key, PRIMARY key, uk_guild_asset_op key}(tidb_lock_unchanged_keys 默认 ON,没改的唯一 key 也锁)按 region **并行**
// 加悲观锁,批内顺序应用控制不了。两条这样的语句(如提前截止 ‖ 捐献被拒的终结、提前截止 ‖ 重排、人工终结 ‖ 重排)在它们
// 之前没有更早取到的公共锁时,可能各拿到一部分 key 再互等 —— 检测器看得见的 1213,会被重试吸收,但仍是死锁。
// 所以每个写者在这类语句之前,**在同一事务里**先跑 sqlLockAssetOp(完整主键等值 FOR UPDATE,不带任何复核条件):
// 它走 Point_Get 快路径,加锁顺序固定为"PRIMARY key → 行 key"两次独立加锁,同一 op 行的全部悲观写者都先在 PRIMARY key
// 上排成一列;拿到它的一方随后语句末尾那一批里只剩 uk key 是新锁,而没有任何人能不先拿 PRIMARY key 就去锁这一行的 uk key
// (领取只写行 key,见下;预留插的是新行新 uk 值)。点锁读不到行 = 行已被清理(只删终态行),按"已被别人处理"走原语义。
// MySQL 下点锁与随后的主键 UPDATE 锁的是同一条聚簇记录,锁集与顺序都不变(聚簇 → 二级),只多一次往返。
//   - 重排(Reschedule)、毒行(markPoison)改 next_attempt_ms(idx_0),与提前截止 / 终结 / 人工终结改同一行:进事务,首句点锁;
//   - 终结 / 人工终结 / 自动放弃(terminate):lockCounterparty(guild / 成员 / seq 行,锁序靠前的表)之后、CAS 之前点锁;
//   - 提前截止(economy_repo.go 的 accelerateOpDeadlines,离帮 / 被踢 / 解散共用):每个候选先点锁、再带复核条件点改;
//   - 领取(Claim)与放弃判定后的归还租约(ReleaseLease)是一条语句改一行,**不先点锁**:锁的顺序与先点锁相同(见上方 2026-12-22 订正),
//     领取是最热的一条,省一次往返。此前这里写的是「只有自动提交才安全,不许包进事务」,那是从已经订正的第二条理由推出来的。
//   - 清理点删(死锁复核 C5):旧周期计数行会被终结的退款(sqlRefundCounter,Point_Get 锁 PRIMARY key → 行 key)锁到,
//     自动提交的乐观 DELETE 与它可能各持一半 —— 进 RC 短事务,先 sqlLockCleanupCounter / sqlLockAssetOp 快路径点锁,
//     与退款同序。保留期外的终态 op 行没有别的悲观写者,只是共用同一个 helper(execCleanupDelete)。
//     **前提**(C5 补遗):清理不持 seq 行守卫,所以它只许与退款相遇、不许与预留的带上限 upsert 相遇 —— 后者在语句末尾
//     并行锁 {行 key, PRIMARY key},与清理的 Point_Get 在同一行上可各持一半(与 C6 同一机制)。这由截止键保证:计数行清理的
//     截止时刻至少是 now − minCounterCleanupAge(8 天),上一周期(含切周 / 切日后仍在途的预留要写的那一期)永不进清理范围。
//
// 计数行 guild_daily_counter 上的写者与取锁全序(修后;记号 M = guild_member、Q = guild_player_op_seq、
// O = guild_asset_op、C = guild_daily_counter):
//   - 带上限 upsert(T-D / T-S):M → Q(p, stream) FOR UPDATE → 插 O → 语句末尾整批锁 C 本行 {行 key, PRIMARY key};
//     只写 period_key = 请求开头 start 所在周期的行;
//   - 退次数 / 退限购(终结 / 人工终结 / 自动放弃):[M] → Q(p, stream) → O 点锁 → C Point_Get 点改(PRIMARY key → 行 key);
//   - 清理:C Point_Get 点锁(PRIMARY key → 行 key)→ 带范围复核的点删;只删 period_key ≤ 截止键的行(counterCleanupCutoffs)。
//   upsert 与退款先在同一 Q 上串行;退款与清理在 C 上同序;upsert 与清理的行集合不相交(截止键所在周期早于任何
//   开始于 24h 内的请求的周期,见 minCounterCleanupAge),所以计数行上不存在反序对。
//   新增计数写者要么先持 Q,要么同样只碰截止键以前的行。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/metric"
	"google.golang.org/protobuf/proto"

	"guild/internal/constants"
	assetpb "proto/common/asset"
	pb "proto/guild"

	"shared/assetop"
	"shared/authoritysql"
	"shared/gameday"
	"shared/looplive"
	"shared/workshard"
)

// Store 各方法的子预算(90 part2 §2 第 8 条)。
//
// Finalize 的 2000ms 只在 assetopfix 路径上是真实上限:重投循环调 Finalize / Reschedule 时传进来的是
// settleContext(reconcile.go:552,700ms、不继承取消),子预算取两者较小值,实际只有 700ms。
// 这是 assetop 的取舍(落库必须在投递预算之外有独立时间),本文件不去抬高它。
const (
	storeReadBudget     = 1000 * time.Millisecond // ListDue / Reschedule / 各种读
	storeClaimBudget    = 1000 * time.Millisecond
	storeFinalizeBudget = 2000 * time.Millisecond // Finalize / ResolveManually(含事务外那一次不可变列读)
)

// backgroundTxAttempts:后台写事务(Finalize / ResolveManually,以及 2026-09-21 起的 Reschedule / 毒行推迟)的
// 总尝试次数(90 part2 §2 第 6 条)。
// 清理是逐行 RC 短事务(死锁复核 C5 起;之前是逐行 autocommit 点删),每行只尝试 1 次、不在本轮重试(失败的行下一轮再删)。
const backgroundTxAttempts = 3

// 清理节律(05 §5.22):单批 500 行、批间 100ms、每类每轮至多 20 批,一批候选不足 500 行即停。
// 一批 = 一次候选普通读(≤ 500 行主键)+ 逐行 RC 短事务{主键点锁 → 主键点删};批间 sleep 给业务写事务让路。
const (
	cleanupBatchSize  = 500
	cleanupBatchPause = 100 * time.Millisecond
	cleanupMaxBatches = 20
	// cleanupStmtBudget:单行清理短事务(点锁 + 点删 + 提交)的上限。只锁一行,锁等待已被 DSN 封顶 1s;预算放到 2s 是为了
	// 让 1205 先于 ctx 到期暴露(错误更好判读)。跑满说明库有状况,本轮到此为止,已删的行照常计数,下一轮接着删。
	cleanupStmtBudget = 2 * time.Second

	// 计数行的周期键:日键 8 位(YYYYMMDD)、周键 6 位(YYYYWW),数值域不相交,
	// 日 / 周两类各用一段 BETWEEN 取候选、做点删复核,互不误删(gameday.PeriodKey 的注释)。
	dayKeyFloor  = 19700101
	weekKeyFloor = 100000

	// minCounterCleanupAge:计数行清理截止时刻离 now 的最小距离(死锁复核 C5 补遗);CounterRetention 比它短时按它算。
	//
	// 为什么:清理短事务不持 seq 行守卫,它能与计数行的其他写者安全相遇,前提是只碰带上限 upsert 已不可能再写的旧周期行。
	// 游戏周恰好 7 天:保留期取配置下限 7 天时,切周后整整一周 WeekKey(now − 7d) 都等于上一周 W−1,清理会删 W−1 的全部行;
	// 而跨切周的兑换预留(T-S)用请求开头的 start 算周期键,经 economyCaller、跨服务发号之后才在切周之后 upsert W−1 行
	// (副本时钟偏差 < 1s 也会造成同样的跨期,gameday 包头写明这是接受的)。两者同行相遇:
	//   - TiDB 下 upsert 语句末尾并行锁 {行 key, PRIMARY key},清理 Point_Get 先 PRIMARY key 后行 key,可各持一半互等(1213);
	//   - 清理先删掉后 upsert 又会重建一行 used_count = n 的 W−1 计数,把该周期的限购绕过一次。
	// 取 8 天:相差 7 天的两个时刻必落在相邻两个游戏周(固定时区、无夏令时),所以 WeekKey(now − 8d) < WeekKey(now − 24h);
	// 日键同理只会更早(DayKey(now − 8d) < DayKey(now − 24h))。于是请求开头 start 晚于"清理时刻 − 24h"的预留,
	// 写的周期键一定大于本轮截止键;预留事务跑在秒级请求预算内,24h 余量足够。默认保留 30 天时不起作用。
	// 夹紧放在清理自身而不只靠配置校验:绕过 config 直接构造 CleanupConf(测试、工具)也删不到上一周期。
	minCounterCleanupAge = 8 * 24 * time.Hour
)

// 清理指标的 table label 与 orphan 指标的两个 label,全部取自固定集合(不带任何 id,AGENTS §9)。
const (
	cleanupTableAssetOp       = "guild_asset_op"
	cleanupTableCounter       = "guild_daily_counter"
	cleanupTableClientRequest = "guild_client_request"

	orphanKindDonate       = "donate"
	orphanKindShop         = "shop"
	orphanKindEmblemUnlock = "emblem_unlock"
	orphanKindEmblemRefund = "emblem_refund"

	orphanWhatGuildGone        = "guild_gone"         // 扣款成功,但绑定的帮会已解散:捐献的资金与帮贡都记不上;徽记买断的解锁位无处可置
	orphanWhatMemberGone       = "member_gone"        // 捐献扣款成功,帮会还在但捐献者已离帮:只记资金、跳过帮贡
	orphanWhatRefundMemberGone = "refund_member_gone" // 兑换被永久拒绝,但兑换者已不是该帮成员:帮贡退不回去
	orphanWhatEmblemUnknown    = "emblem_unknown"     // 徽记买断扣款成功,但指令行记的徽记编号不在位图范围内:没有位可置
	orphanWhatNotDelivered     = "not_delivered"      // 帮徽买断的退款指令被拒 / 放弃:欠下单人的灵石没退回去
)

var (
	guildAssetOrphanTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: guildMetricNamespace,
		Subsystem: "asset",
		Name:      "orphan_total",
		Help:      "Asset ops whose counterparty entry had nowhere to land when finalized, by kind and what (D2: the guild a donation is bound to was disbanded / the donor left the guild / the player had left the guild when an exchange refunded contribution). No compensation, only this count and an INFO log; a steady rise means the early cutoff on leaving the guild is not working. kind=emblem_unlock: the guild leader's non-bound diamonds were charged but the unlock bit has nowhere to go; the same transaction records a pending refund row that is refunded in full automatically (should stay near 0: disbanding cuts in-flight buyouts off early). kind=emblem_refund: that refund was not delivered either; logged at ERROR, and every occurrence needs the diamonds granted back by hand.",
		Labels:    []string{"kind", "what"},
	})

	guildAssetCleanupDeletedTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: guildMetricNamespace,
		Subsystem: "asset",
		Name:      "cleanup_deleted_total",
		Help:      "Rows deleted by the cleanup task, by table (terminal asset ops / expired counter rows / expired client idempotency key dedup records). Staying at 0 while the tables grow means the cleanup is not running.",
		Labels:    []string{"table"},
	})
)

// recordAssetOrphan / recordCleanupDeleted:生产实现计指标,单测替换为记录器(同 invalidateGaveUp 的惯例,
// 不去读 go-zero 的全局注册表)。
var (
	recordAssetOrphan    = func(kind, what string) { guildAssetOrphanTotal.Inc(kind, what) }
	recordCleanupDeleted = func(table string, n int64) { guildAssetCleanupDeletedTotal.Add(float64(n), table) }
)

// CleanupLive 是清理循环的活性,指标 guild_asset_cleanup_last_run_unixtime(缺口清单第 25 条第五批,
// docs/design/assetop-redelivery-sharding-20261110.md §14.8;口径在 shared/looplive 的包注释)。清理按 player_id 分片之后,
// 一个副本的循环停住,它名下的片就没人清,而 cleanup_deleted_total 的总和照样在涨,看不出来;告警 AssetOpCleanupLoopStalled
// 按副本判。没开 CleanupEnabled 的副本没有序列。RunCleanup 与 guild.go 的 startAssetOpCleanup 两处循环共用(一个进程只起其中一个)。
// 用 Prometheus 客户端而不是 go-zero 的 metric(它删不了序列),注册在默认注册表上,与 go-zero 的指标同一个 /metrics。
var CleanupLive = looplive.NewRegistered(prometheus.DefaultRegisterer, prometheus.GaugeOpts{
	Namespace: guildMetricNamespace,
	Subsystem: "asset",
	Name:      "cleanup_last_run_unixtime",
	Help:      "Unix time at which the cleanup loop last finished a pass (success or failure both count, a pass that panicked does not; also written once when the loop starts). The series exists only while the loop runs.",
})

// CleanupPoint 是清理每一轮的 safego 点位名(safego_panic_total 的 label,必须是常量)。
const CleanupPoint = "guild.asset_op_cleanup"

const (
	// 到期扫描两段(sqlListDueFresh / sqlListDueAged,在下方的 var 块里)公共的排序与 LIMIT。
	sqlListDueTail = " ORDER BY `next_attempt_ms` ASC, `op_id` ASC LIMIT ?"

	// sqlLockAssetOp:op 行的主键点锁(死锁复核 C5 / V1)。**只许**是完整主键等值 + FOR UPDATE、不带任何复核条件:
	// TiDB 只有这种形状才走 Point_Get 快路径,加锁顺序固定为"PRIMARY key → 行 key";复核条件留在随后的点改 / 点删里。
	// 用在四类写者的写语句之前(同一事务):提前截止(economy_repo.go)、终结 / 人工终结(terminate)、重排、毒行推迟,
	// 以及清理点删(execCleanupDelete)。MySQL 下是 PRIMARY const,只锁这一条聚簇记录 —— 随后的主键写本来就要锁它,锁集不变。
	// 主键是 (op_id, player_id)(2026-12-18):两列都要写。只写 op_id 是 64 个分区上的主键前缀范围读,不是点锁(文件头 2026-12-18 一段)。
	sqlLockAssetOp = "SELECT `op_id` FROM " + guildAssetOpTable + " WHERE `op_id` = ? AND `player_id` = ? FOR UPDATE"

	// sqlClaimAssetOp:领取的主键 CAS(一条语句,不先点锁,理由见文件头 TiDB 附加规则"领取"一条)。
	// 第一项 last_send_ms 是 LastSendMs 契约第 2、5 条(见 lastSendMsOnInsert 上方),**必须排在改 lease_until_ms / updated_ms 之前**:
	// MySQL 单表 UPDATE 从左到右求值、后面的赋值看得到前面赋过的新值;排在最前,"从左到右"与"一律用旧值"两种求值读到的
	// 都是旧租约与旧 updated_ms。它不带参数,参数顺序与改动前相同。
	sqlClaimAssetOp = "UPDATE " + guildAssetOpTable +
		" SET `last_send_ms` = GREATEST(IF(`last_send_ms` = 0, GREATEST(`created_ms`, `updated_ms`), `last_send_ms`), `lease_until_ms`)," +
		" `lease_until_ms` = ?, `lease_token` = ?, `updated_ms` = ?" +
		" WHERE `op_id` = ? AND `player_id` = ? AND `status` = ? AND `lease_until_ms` < ?"
	// 毒行推迟:令牌之外还要带 `status = PENDING`。人工终结(sqlResolveAssetOp)的 CAS 只看 status、不换令牌,
	// 它可能恰好落在 Claim 的 CAS 与这里之间;只凭令牌会把已终结的行改回"一小时后再来"、抹掉 last_outcome,
	// 破坏"终态行此后没有任何路径再改"(07 §7.2)与"终态行 next_attempt_ms = 终结时刻"(07 §7.4.1)。
	sqlPoisonAssetOp = "UPDATE " + guildAssetOpTable +
		" SET `last_outcome` = ?, `next_attempt_ms` = ?, `lease_until_ms` = 0, `updated_ms` = ?" +
		" WHERE `op_id` = ? AND `player_id` = ? AND `lease_token` = ? AND `status` = ?"
	// 末项 last_send_ms 是 LastSendMs 契约第 3 条:参数 (mayHaveSentFlag(res), nowMs)。本地合成的 NOT_HERE(res.Local)
	// 根本没发请求,不推进;传输失败、坏流号等其余结果一律按"可能发过"推进到本次 ProcessOne 的开始时刻。
	// 它只读写自己这一列,放在哪个位置都不受求值顺序影响。
	sqlRescheduleAssetOp = "UPDATE " + guildAssetOpTable +
		" SET `attempts` = `attempts` + 1, `next_attempt_ms` = ?, `lease_until_ms` = 0," +
		" `durable` = ?, `last_outcome` = ?, `last_reason` = ?, `updated_ms` = ?," +
		" `last_send_ms` = IF(?, GREATEST(`last_send_ms`, ?), `last_send_ms`)" +
		" WHERE `op_id` = ? AND `player_id` = ? AND `status` = ? AND `lease_token` = ?"

	// 终结 CAS:`status = PENDING` 是"一次且仅一次"的最后一道闸,人工与自动同时下手也只有一个赢家。
	sqlFinalizeAssetOp = "UPDATE " + guildAssetOpTable +
		" SET `status` = ?, `durable` = 1, `last_outcome` = ?, `last_reason` = ?, `reason_tip_id` = ?," +
		" `lease_until_ms` = 0, `next_attempt_ms` = ?, `updated_ms` = ?" +
		" WHERE `op_id` = ? AND `player_id` = ? AND `status` = ?"
	// 徽记买断扣到账却没置上时,terminate 在同一事务里给刚 CAS 成 APPLIED 的这一行补上原因。
	// 完整主键等值点改,本事务已点锁这一行,reason_tip_id 不在任何索引里:不新增锁。
	sqlSetEmblemNotPlacedReason = "UPDATE " + guildAssetOpTable +
		" SET `reason_tip_id` = ? WHERE `op_id` = ? AND `player_id` = ?"
	// 人工终结:不置 durable(不是 scene 确认的落盘结局,置了会让事后对账分不清"scene 答过"与"人写的")、
	// 不改 last_outcome(保留最后一次 scene 真实答复作证据),同样同写 next_attempt_ms。
	sqlResolveAssetOp = "UPDATE " + guildAssetOpTable +
		" SET `status` = ?, `resolved_by` = ?, `resolve_reason` = ?, `lease_until_ms` = 0," +
		" `next_attempt_ms` = ?, `updated_ms` = ?" +
		" WHERE `op_id` = ? AND `player_id` = ? AND `status` = ?"
	// assetopfix 的人工终结(ResolveManuallyIfQuiet):在上一条之外,要求租约、发送时刻与 attempts 仍是读证据时的值。
	// 任何领取都会改 lease_until_ms(sqlClaimAssetOp),发过请求的重排会推进 last_send_ms:读证据之后只要有人领过、发过,就落空。
	// 领了又重排完的行租约回到 0:只领没发(本地 NOT_HERE)不推进 last_send_ms,钟慢的副本发过请求也推不动它,
	// 这两种行上只有 attempts 变了,靠它落空。
	sqlResolveAssetOpQuiet = sqlResolveAssetOp + " AND `lease_until_ms` = ? AND `last_send_ms` = ? AND `attempts` = ?"
	// 自动放弃(assetop.Abandoner.Abandon,设计 §6.3 条件 6):以 (op_id, PENDING, lease_token) 为条件终结为 ABANDONED。
	// 比 Finalize / 人工终结多带令牌:放弃只在"持租约期间没人能发请求"时才成立,租约中途被接管(令牌对不上)必须落空。
	// 与人工终结一样不置 durable(不是 scene 确认的结局)、不改 last_outcome / last_reason(保留最后一次真实答复作证据)、
	// 不写 reason_tip_id(保持 0,同 ABORTED);同写 next_attempt_ms = 终结时刻(07 §7.4.1,清理判龄与回档检查按它)。
	sqlAbandonAssetOp = "UPDATE " + guildAssetOpTable +
		" SET `status` = ?, `lease_until_ms` = 0, `next_attempt_ms` = ?, `updated_ms` = ?" +
		" WHERE `op_id` = ? AND `player_id` = ? AND `status` = ? AND `lease_token` = ?"
	// 放弃判定"这一轮不放弃"之后归还租约(assetop.Abandoner.ReleaseLease):只清租约,不动 attempts / next_attempt_ms /
	// last_send_ms(LastSendMs 契约第 4 条)。与 Claim 同为一条语句改一行,不先点锁。
	sqlReleaseLeaseAssetOp = "UPDATE " + guildAssetOpTable +
		" SET `lease_until_ms` = 0, `updated_ms` = ?" +
		" WHERE `op_id` = ? AND `player_id` = ? AND `status` = ? AND `lease_token` = ?"

	// 终结前在事务外读的**不可变列**:插入之后没有任何路径改它们,读一次即可,不必占事务时间。
	// stream 给退次数 / 退限购分支的 seq 行守卫用(C6):取 op 行自身的列,不按 kind 反推(不造第二份 kind→stream 事实源)。
	// payload 给帮徽买断的待退款行用(扣款到账而帮会已解散时原样记下扣款包,按它原额退回)。
	sqlSelectAssetOpImmutable = "SELECT `player_id`, `guild_id`, `stream`, `kind`, `ref_id`, `ref_count`, `period_key`," +
		" `contribution_delta`, `funds_delta`, `payload` FROM " + guildAssetOpTable + " WHERE `op_id` = ? AND `player_id` = ?"

	// sqlLockSeqGuard:终结在退次数 / 退限购分支对 guild_player_op_seq(p, op 的流)的点锁,计数行守卫(死锁复核 C6,仅 TiDB 成环)。
	// TiDB 下预留的带上限 upsert(IODKU)在语句末尾把计数行的 {行 key, PRIMARY key} 按 region 并行加锁,可能先拿到行 key、
	// PRIMARY key 还在途;退款的 sqlRefundCounter 是 Point_Get,先 PRIMARY key 后行 key —— 两者同时在途就各持一半互等(1213)。
	// 预留在 AllocateSeq 里已持同一 seq 行 X,这里让退款也先拿它:计数行的全部悲观写者都在 seq 行上排成一列,不再部分持有。
	// 完整主键等值、stream 绑定参数(不写字面量);MySQL 下是 PRIMARY const,只锁这一条聚簇记录。
	sqlLockSeqGuard = "SELECT `next_seq` FROM " + guildPlayerOpSeqTable + " WHERE `player_id` = ? AND `stream` = ? FOR UPDATE"

	// sqlSelectAssetOpByKey:按完整主键读一整行,只读一个分区。领取之后的回读、幂等键命中之后的读都走它。
	sqlSelectAssetOpByKey = "SELECT " + assetOpColumns + " FROM " + guildAssetOpTable + " WHERE `op_id` = ? AND `player_id` = ?"
	// sqlSelectAssetOpOwner:只知道 op_id 时查它属于哪个玩家,凑出完整主键(ownerOfOp)。**有意读全部分区**:op_id 是主键前缀,
	// 每个分区各探一次;只给人工终结和 assetopfix 读行用,不在任何热路径上。LIMIT 2 是为了看得见「同一个 op_id 出现在两个玩家名下」:
	// 主键换成两列之后库不再替 op_id 判重,全局唯一靠发号器不变量(AGENTS.md §7 第 1 条),读到两行按故障停下。
	sqlSelectAssetOpOwner = "SELECT `player_id` FROM " + guildAssetOpTable + " WHERE `op_id` = ? LIMIT 2"
	// 下面两条**有意读全部分区**:一条是 assetopfix 列卡住的未决行,一条是「最老未决行年龄」这个全表口径的指标。
	// 都只看 PENDING 行、不按玩家分工。指标只看最该先重投的 assetop.PendingAgeScanRows 行,理由与写法见 assetop.PendingAgeReader。
	sqlListStuckAssetOps = "SELECT " + assetOpColumns + " FROM " + guildAssetOpTable +
		" WHERE `status` = ? AND `created_ms` < ? ORDER BY `created_ms` ASC, `op_id` ASC LIMIT ?"
	sqlOldestPendingAssetOp = "SELECT MIN(`created_ms`) FROM (SELECT `stream`, `created_ms` FROM " + guildAssetOpTable +
		" WHERE `status` = ? ORDER BY `next_attempt_ms` ASC, `op_id` ASC LIMIT ?) AS head WHERE `stream` = ?"

	// 落地恢复的三条候选 / 统计读,全是**普通读**(不带任何锁定子句,TestEconomyCandidateReadsTakeNoLocks 钉文本):
	// 领取与终结仍各自走主键 CAS,这里读到的只是候选,过时了由那一步落空兜住。
	//
	// sqlListPendingByPlayer:落地唤醒(assetop.PlayerPendingLister),走 idx_guild_asset_op_2 的 player_id 前缀,
	// 不看 next_attempt_ms 与租约(唤醒本来就是要提前,租约由随后的 Claim CAS 判)。按创建时间升序,
	// 截断时先处理老行。
	sqlListPendingByPlayer = "SELECT `op_id` FROM " + guildAssetOpTable +
		" WHERE `player_id` = ? AND `status` = ? ORDER BY `created_ms` ASC, `op_id` ASC LIMIT ?"
	// sqlListPendingFactsPage:日对账(assetop.PendingClassCounter)按主键翻页,只取 assetop.PendingFacts 要的列。
	// 它和下一条**有意读全部分区**:日对账与自动放弃只在当选的那一个副本上跑(assetop.RunMaintenance),要看的是全表的未决行;
	// 游标只用 op_id(全局唯一),跨分区按 op_id 归并。
	sqlListPendingFactsPage = "SELECT `op_id`, `stream`, `created_ms`, `attempts`, `last_outcome`, `last_reason` FROM " +
		guildAssetOpTable + " WHERE `status` = ? AND `op_id` > ? ORDER BY `op_id` ASC LIMIT ?"
	// sqlListAbandonCandidates:自动放弃候选(assetop.Abandoner.ListAbandonCandidates),按 op_id 翻页、只回主键;
	// 真正的判定在 Loop 持租约之后逐行复核。
	sqlListAbandonCandidates = "SELECT `op_id`, `player_id` FROM " + guildAssetOpTable +
		" WHERE `status` = ? AND `created_ms` < ? AND `op_id` > ? ORDER BY `op_id` ASC LIMIT ?"

	// 对侧账。guild_member 的两条 UPDATE 带 FORCE INDEX (PRIMARY):WHERE 同时钉死了 uk_guild_member(player_id),
	// 理由同 economy_repo.go 的 sqlLockMemberBalance;行已在同一事务里先经 sqlLockMemberRole 锁住,
	// 帮贡列不在任何二级索引里,这两条只动聚簇记录。
	sqlLockGuildFunds     = `SELECT funds FROM guild WHERE guild_id = ? FOR UPDATE`
	sqlCreditGuildFunds   = `UPDATE guild SET funds = funds + ? WHERE guild_id = ?`
	sqlCreditContribution = `UPDATE guild_member FORCE INDEX (PRIMARY)
	SET contribution_total = contribution_total + ?, contribution_balance = contribution_balance + ?
	WHERE guild_id = ? AND player_id = ?`
	sqlRefundContribution = `UPDATE guild_member FORCE INDEX (PRIMARY)
	SET contribution_balance = contribution_balance + ?
	WHERE guild_id = ? AND player_id = ?`
	sqlRefundCounter = `UPDATE guild_daily_counter SET used_count = IF(used_count >= ?, used_count - ?, 0), updated_ms = ? WHERE player_id = ? AND counter_kind = ? AND ref_id = ? AND period_key = ?`
)

// shardedRead 是一条按片分工的候选读,拆成四段;拼法只有 query 一处。
//
// 片号 = player_id % 64 = 分区号(table_placement.go),所以「本副本负责的片」要写两遍:来源只列自己的分区
// (workshard.Filter.From),WHERE 末尾照旧接分片条件。只写分片条件不够 —— TiDB 的哈希分区只按等值和 IN 裁剪,
// MOD(player_id,64) IN(…) 不裁剪,64 个分区都会读;只列分区不带条件,MySQL 档(不分区)就不分工了。
// 条件和分区列表都只来自 workshard.SQLFilter(列名写死、片号走绑定参数、分区名由片号拼出),不含外部输入。
type shardedRead struct {
	columns string // SELECT 的列
	table   string
	where   string // 分片条件之前的条件,不带 WHERE 与结尾的 AND
	tail    string // ORDER BY / LIMIT,以空格开头
}

// query 拼出语句。partitioned 表示这台库上的表是按哈希分区建的(TiDB 档);MySQL 档不分区,来源就是表名。
// owned 取零值时不过滤(1=1)、也不列分区,拼出来的就是不分工的那一条。分片条件在 ORDER BY / LIMIT 之前(缺口清单第 25 条)。
func (r shardedRead) query(owned workshard.Filter, partitioned bool) string {
	return "SELECT " + r.columns + " FROM " + owned.From(r.table, hashPartitionColumn, partitioned) + " WHERE " + r.where + " AND " + owned.SQL() + r.tail
}

// 到期扫描的两段(ListDueOwned):新行 `attempts` < ?、老行 `attempts` >= ?,回完整主键。
var (
	sqlListDueFresh = shardedRead{
		columns: "`op_id`, `player_id`",
		table:   guildAssetOpTable,
		where:   "`status` = ? AND `next_attempt_ms` <= ? AND `lease_until_ms` < ? AND `attempts` < ?",
		tail:    sqlListDueTail,
	}
	sqlListDueAged = shardedRead{
		columns: "`op_id`, `player_id`",
		table:   guildAssetOpTable,
		where:   "`status` = ? AND `next_attempt_ms` <= ? AND `lease_until_ms` < ? AND `attempts` >= ?",
		tail:    sqlListDueTail,
	}
)

// 清理(05 §5.22)的候选读与点删(2026-09-21 死锁修复,契约 §2.2 第 3 条)。
//
// 旧写法是带 LIMIT 的范围 DELETE:终态行那条走 idx_guild_asset_op_0 (status, next_attempt_ms),"二级项 → 聚簇记录"
// 取锁,且 DELETE 没有 semi-consistent read,扫到被锁的行一律真等;一批 500 行的锁要到整批提交才放。它与旧的
// 提前截止(经 idx_2 / idx_1 扫到本玩家 / 本帮的历史终态行)在同一行上反序成环(friend 审计 #5、#15)。
//
// 现在每批:普通读候选主键(不加锁,走哪个索引都行)→ 按主键升序逐行一个 RC 短事务:完整主键点锁 → 点删,
// 点删的 WHERE 带原条件做提交点复核(影响 0 行 = 已被别人删 / 条件已不成立,跳过)。每个短事务只锁这一行的聚簇记录,
// 再按字典顺序 delete-mark 它的各个二级项(聚簇 → 二级)。修复后没有任何事务经二级索引去锁终态行或旧周期的计数行 ——
// 未决读是普通读、提前截止是候选读 + 主键点改、终结 / 重排 / 领取 / 毒行都是主键 CAS、退款是主键点改 —— 所以清理只会
// 单向等待,不可能成环;锁也只持有一行的时间,不会再让离帮 / 被踢 / 解散在整批清理后面排满 1s。
// 为什么是短事务而不是单条自动提交(死锁复核 C5,TiDB):见文件头 TiDB 附加规则与 execCleanupDelete。
const (
	// 终态行只删四种(APPLIED / REJECTED / ABORTED / ABANDONED,参数顺序见 cleanupTerminalOpsBatch):
	// **不含** APPLIED_PARTIAL(要人工补偿,证据不能自动消失,X-15 / 90 part2 §3)与 PENDING(永不删)。
	// ABANDONED 与其它终态同等对待(落地恢复 §6.3):对侧账已在放弃事务里做完,保留期内的行与 [AssetOp] 放弃日志
	// 是人工补偿的依据,保留期之后与 ABORTED 一样删。
	// 判龄按 next_attempt_ms —— 终态行上它等于终结时刻(Finalize / ResolveManually / Abandon 同写)。
	// 按 op_id 升序取前 500:只是稳定地分批,op_id 不代表先后,判龄靠 next_attempt_ms。
	//
	// 三条候选读(sqlListCleanupTerminalOps / sqlListCleanupCounters / sqlListCleanupClientRequests)在本块下方的 var 块里,
	// 都是 shardedRead:按 player_id 分工(缺口清单第 25 条第二批,设计 §11),只读本副本负责的分区。
	sqlCleanupTerminalOp = "DELETE FROM " + guildAssetOpTable +
		" WHERE `op_id` = ? AND `player_id` = ? AND `status` IN (?, ?, ?, ?) AND `next_attempt_ms` < ?"

	// 计数行:4 列完整主键点删,period_key 的范围条件同时作复核(日键与周键各走一段,见 dayKeyFloor)。
	sqlCleanupCounter = `DELETE FROM guild_daily_counter
	WHERE player_id = ? AND counter_kind = ? AND ref_id = ? AND period_key = ? AND period_key BETWEEN ? AND ?`

	// 清理点删前的点锁(死锁复核 C5)。只写完整主键等值、不带任何复核条件:TiDB 只有这种形状才走 Point_Get 快路径,
	// 加锁顺序固定为"PRIMARY 索引 key → 行 key"两次独立加锁,与 sqlRefundCounter(同为 4 列主键等值的快路径点改)同序,
	// 双方只会排队、不会各持一半;复核条件留在随后的点删里。MySQL 下是 PRIMARY const,只锁聚簇记录。
	// 预留的带上限 upsert(语句末尾并行锁)与它同序不了,靠截止键让两者永不碰同一行(minCounterCleanupAge,C5 补遗)。
	// 终态 op 行的点锁与其余 op 行写者共用 sqlLockAssetOp(同一形状,见上)。
	sqlLockCleanupCounter = `SELECT period_key FROM guild_daily_counter
	WHERE player_id = ? AND counter_kind = ? AND ref_id = ? AND period_key = ? FOR UPDATE`

	// 客户端幂等键的去重记录(guild_client_request,锁序位置 11):created_ms 早于截止的行。候选走 idx_guild_client_request_0,
	// 点锁只写完整主键等值(Point_Get 快路径,理由同 sqlLockCleanupCounter),复核条件留在点删里。
	// 本表别的写者只有预留事务插新行(created_ms = 请求的 now,远在截止之后),行集合不相交;点锁只为让多个副本的清理排队。
	sqlLockCleanupClientRequest = "SELECT `op_id` FROM " + guildClientRequestTable +
		" WHERE `player_id` = ? AND `client_request_id` = ? FOR UPDATE"
	sqlCleanupClientRequest = "DELETE FROM " + guildClientRequestTable +
		" WHERE `player_id` = ? AND `client_request_id` = ? AND `created_ms` < ?"
)

// 清理的三条候选读(条件与排序见上面 const 块里各表的说明)。三张表都按 player_id 哈希分区,清理也按 player_id 分工,
// 所以每个副本只读自己负责的分区。
var (
	sqlListCleanupTerminalOps = shardedRead{
		columns: "`op_id`, `player_id`",
		table:   guildAssetOpTable,
		where:   "`status` IN (?, ?, ?, ?) AND `next_attempt_ms` < ?",
		tail:    " ORDER BY `op_id` ASC LIMIT ?",
	}
	sqlListCleanupCounters = shardedRead{
		columns: "player_id, counter_kind, ref_id, period_key",
		table:   cleanupTableCounter,
		where:   "period_key BETWEEN ? AND ?",
		tail:    " ORDER BY player_id, counter_kind, ref_id, period_key LIMIT ?",
	}
	sqlListCleanupClientRequests = shardedRead{
		columns: "`player_id`, `client_request_id`",
		table:   guildClientRequestTable,
		where:   "`created_ms` < ?",
		tail:    " ORDER BY `created_ms` ASC LIMIT ?",
	}
)

// PendingStatus 是 guild_asset_op.status 的"未决"库值,给 assetop 的 seq 分配与本文件的 SQL 用。
// 取生成枚举而不是写 1:assetop.Status 刻意不绑库值,库值只由本表的枚举定。
func PendingStatus() uint32 { return uint32(pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING) }

// StatusToRecord 把 assetop 的语义状态映射成本表的库值。映射只此一处。
// 未知语义值落 UNSPECIFIED:既不能落成 PENDING(会被循环反复领走),也不能落成 APPLIED(伪装成功)。
func StatusToRecord(st assetop.Status) pb.GuildAssetOpStatus {
	switch st {
	case assetop.StatusPending:
		return pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING
	case assetop.StatusApplied:
		return pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_APPLIED
	case assetop.StatusRejected:
		return pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_REJECTED
	case assetop.StatusAborted:
		return pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_ABORTED
	case assetop.StatusAppliedPartial:
		return pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_APPLIED_PARTIAL
	case assetop.StatusAbandoned:
		return pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_ABANDONED
	default:
		return pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_UNSPECIFIED
	}
}

// isTerminalRecord:Finalize / ResolveManually 只接受四个终态。PENDING 写进去等于没终结,UNSPECIFIED 会让客服查不到结局。
// ABANDONED 刻意不在其中:它只能经 Abandon(带令牌条件的 CAS,assetop.StatusAbandoned 的契约)写入;
// Finalize 拿到它说明 assetop 的判定出了 bug,人工终结拿到它说明绕过了 ManualResolution 的白名单 —— 都在碰库之前拒绝。
func isTerminalRecord(st pb.GuildAssetOpStatus) bool {
	switch st {
	case pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_APPLIED,
		pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_REJECTED,
		pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_ABORTED,
		pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_APPLIED_PARTIAL:
		return true
	default:
		return false
	}
}

// isRetryableBackground:后台写的重试分类 = errRetryTx 加全仓唯一的整笔重跑判定 authoritysql.IsRetryableTxError
// (1213 / 1205 / 9007 与守卫判定的提交前中止,错误树里混有结局未知时不重试)。
// 与请求路径不同,后台写**重试** 1205:它没有玩家在等"稍后重试"的提示,锁等待超时之后再排一次队
// 比把一个已定的终局留在内存里、等下一轮重投再投一次 scene 划算得多。
func isRetryableBackground(err error) bool {
	return errors.Is(err, errRetryTx) || authoritysql.IsRetryableTxError(err)
}

// FinalizedOp 是一次**本次**终结的摘要,供提交后的推送使用。
type FinalizedOp struct {
	OpID, PlayerID, GuildID uint64
	Kind                    pb.GuildAssetOpKind
	Status                  assetop.Status
	// EmblemRefundOwed:帮徽买断的灵石扣到了账,徽记却没置上(帮会已解散 / 编号无效),同一事务已记待退款行。
	// 帮会没有变,推送据此不发「帮徽变了」。只有 EMBLEM_UNLOCK 的 APPLIED 可能为真。
	EmblemRefundOwed bool
}

// GuildAssetStore 是 guild_asset_op 的 assetop.Store 实现,另带人工终结与最老未决年龄两个可选能力。
//
// 线程模型:除 OnFinalized 与 partitioned 外构造后只读;这两项必须在启动重投循环与 RPC 服务**之前**定好,之后不再改
// (没有锁,运行期改写与 worker 读取构成数据竞争)。
type GuildAssetStore struct {
	db     *sql.DB
	guilds *GuildRepo
	// partitioned:这台库上的三张热表是按 HashPartitions 建的(TiDB 档)。为真时按片分工的候选读只列本副本负责的分区。
	partitioned bool

	// OnFinalized 在**本次**终结(CAS 命中)且事务提交之后调用,guild.go 接到 logic 的推送;nil = 不推送(assetopfix)。
	// 它收到的 ctx 是调用 Finalize 时的 ctx(保留同步投递标记等值),不是本文件的子预算 ctx。
	OnFinalized func(context.Context, FinalizedOp)
}

var (
	_ assetop.Store               = (*GuildAssetStore)(nil)
	_ assetop.ManualResolver      = (*GuildAssetStore)(nil)
	_ assetop.PendingAgeReader    = (*GuildAssetStore)(nil)
	_ assetop.PlayerPendingLister = (*GuildAssetStore)(nil)
	_ assetop.PendingClassCounter = (*GuildAssetStore)(nil)
	_ assetop.Abandoner           = (*GuildAssetStore)(nil)
	_ assetop.OwnedDueLister      = (*GuildAssetStore)(nil)
)

// NewGuildAssetStore。guilds 为 nil 时报错:对侧账要用它的缓存失效,连接池也取自它。
func NewGuildAssetStore(guilds *GuildRepo) (*GuildAssetStore, error) {
	if guilds == nil {
		return nil, errors.New("guild asset store: nil GuildRepo")
	}
	return &GuildAssetStore{db: guilds.db, guilds: guilds}, nil
}

// ConfigureHashPartitions 告诉仓库这台库上的热表是不是按 HashPartitions 建的:TiDB 是,MySQL 不是。
// 没分区的表带 PARTITION 子句会报错,所以由装配方按档位给;不调用(assetopfix、仓储夹具)就不带子句,只是多读别人的分区。
// 启动时调一次,在仓库交给重投循环和清理任务之前。
func (s *GuildAssetStore) ConfigureHashPartitions(partitioned bool) { s.partitioned = partitioned }

// ── assetop.Store ────────────────────────────────────────────

// ListDue 扫全部片的到期行,即不带分片条件的 ListDueOwned。重投循环绑了按片分工(assetop.Loop.BindWorkOwner)
// 之后不再调它;assetopfix 之类不分工的调用方照旧用它。
func (s *GuildAssetStore) ListDue(ctx context.Context, nowMs uint64, limit int) ([]assetop.OpKey, error) {
	return s.ListDueOwned(ctx, nowMs, limit, workshard.Filter{})
}

// ListDueOwned 非加锁一致性读,只回主键,走 idx_guild_asset_op_0 (status, next_attempt_ms, op_id, player_id)。
//
// **两段查询**(X-03 防饿死,契约见 assetop.Store.ListDue):第一段只取新行(attempts < FreshAttemptLimit)并占满
// limit;只有它不够时才发第二段取老行,且只补缺口。写成一条 SQL,退避封顶在 MaxBackoff 的老行永远"早就到期",
// 会霸占整批名额,新提交的捐献 / 兑换一次也轮不上。两段是两次独立的非锁读,期间 attempts 可能从 2 跳到 3,
// 同一行两段都出现,所以按主键去重;第一段的排前面,让 Claim 先抢新行。
//
// owned 是本副本负责的片(片号 = player_id % 64,assetop.OwnedDueLister;缺口清单第 25 条),两段都接在 WHERE 里、
// LIMIT 之前:别的副本的行再早到期也不占本副本的名额。零值不过滤。idx_0 带着 op_id 与 player_id(2026-11-11):
// 按索引顺序扫、凑满就停;分片条件在索引条目上判,别的副本的行不回表,只有本副本的行才回表判 lease_until_ms、attempts
// (docs/design/assetop-redelivery-sharding-20261110.md §2.4)。
// 表分区之后(2026-12-18)片号就是分区号:来源只列本副本负责的分区(shardedRead),别的副本的索引段根本不读;
// 分区之间按 (next_attempt_ms, op_id) 归并,每个分区凑满 limit 就停。
func (s *GuildAssetStore) ListDueOwned(ctx context.Context, nowMs uint64, limit int, owned workshard.Filter) ([]assetop.OpKey, error) {
	if limit <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, storeReadBudget)
	defer cancel()

	fresh, err := s.listDueSegment(ctx, sqlListDueFresh, owned, nowMs, limit)
	if err != nil {
		return nil, err
	}
	if len(fresh) >= limit {
		return fresh, nil
	}
	aged, err := s.listDueSegment(ctx, sqlListDueAged, owned, nowMs, limit-len(fresh))
	if err != nil {
		return nil, err
	}
	seen := make(map[assetop.OpKey]struct{}, len(fresh))
	for _, key := range fresh {
		seen[key] = struct{}{}
	}
	for _, key := range aged {
		if _, dup := seen[key]; dup {
			continue
		}
		fresh = append(fresh, key)
	}
	return fresh, nil
}

// listDueSegment 跑一段到期扫描。实参顺序与 segment 的占位符一致:四个到期条件、分片条件的片号、LIMIT。
func (s *GuildAssetStore) listDueSegment(ctx context.Context, segment shardedRead, owned workshard.Filter, nowMs uint64, limit int) ([]assetop.OpKey, error) {
	args := append([]any{PendingStatus(), nowMs, nowMs, assetop.FreshAttemptLimit}, owned.Args()...)
	keys, err := scanOpKeys(ctx, s.db, segment.query(owned, s.partitioned), append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("list due %s: %w", guildAssetOpTable, err)
	}
	return keys, nil
}

// Claim 单行主键 CAS 领取,紧挨着处理前调用,租约从"领到这一行"起算。一条语句,不先点锁(理由见文件头 TiDB 附加规则"领取"一条)。
// RowsAffected != 1 → (Op{}, false, nil):已被别的副本领走或已终结。
// 同一条 CAS 顺带维护 last_send_ms(折进上一个租约、存量 0 懒初始化,见 sqlClaimAssetOp),回读时填 Op.CreatedMs / Op.LastSendMs。
//
// payload 为空或解不开都是毒行:把它推迟到 poisonUntilMs(循环按 LoopConfig.PoisonDelay 算好的绝对时刻,
// **本文件不另写毒行延迟常量**)并回 assetop.ErrPoisonRow,循环计 decode 后继续下一行。空 payload 也算毒行:
// 下发一个空包,scene 会回 kAssetInvalidBundle,行被 REJECTED 终结并触发退款 / 退次数,而那不是真实的业务结局。
func (s *GuildAssetStore) Claim(ctx context.Context, key assetop.OpKey, nowMs, leaseUntilMs, poisonUntilMs, token uint64) (assetop.Op, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, storeClaimBudget)
	defer cancel()
	opID := key.OpID

	result, err := s.db.ExecContext(ctx, sqlClaimAssetOp, leaseUntilMs, token, nowMs, key.OpID, key.PlayerID, PendingStatus(), nowMs)
	if err != nil {
		return assetop.Op{}, false, fmt.Errorf("claim %s %d: %w", guildAssetOpTable, opID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return assetop.Op{}, false, fmt.Errorf("claim %s %d: read rows affected: %w", guildAssetOpTable, opID, err)
	}
	if affected != 1 {
		return assetop.Op{}, false, nil
	}

	rec, found, err := s.getRecord(ctx, key)
	if err != nil {
		return assetop.Op{}, false, err
	}
	if !found {
		// 刚 CAS 成功又查不到:只可能是被并发删了(清理只删终态行),按故障返回。
		return assetop.Op{}, false, fmt.Errorf("claim %s %d: row vanished after claim", guildAssetOpTable, opID)
	}
	// 回读的行必须仍是"我刚领到的未决行",否则不下发。Claim 的 CAS 与这次回读是两条语句,中间可能被人工终结:
	// 对一条已被判成 ABORTED 的捐献再发一次扣款,scene 若仍接受,就是钱扣了、次数却已退回、资金也不再记 —— 丢玩家的钱。
	// 令牌不同 = 租约已被别的副本接管(只可能是租约配得比处理还短),同样不归我处理。这只收窄窗口、不消灭它;
	// 兜底是 Finalize 的 status CAS,以及 assetopfix 的安静 CAS(ResolveManuallyIfQuiet):本次 CAS 改了 lease_until_ms,
	// 人工终结带着读证据时的 lease_until_ms / last_send_ms 做条件,领过之后它必然落空。
	// 放在解 payload 之前:已终结的坏包行不该再被当成毒行推迟、计一次 decode 错误。
	if rec.GetStatus() != pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING || rec.GetLeaseToken() != token {
		return assetop.Op{}, false, nil
	}
	bundle := &assetpb.AssetBundle{}
	decodeErr := errors.New("empty payload")
	if len(rec.GetPayload()) > 0 {
		decodeErr = proto.Unmarshal(rec.GetPayload(), bundle)
	}
	if decodeErr != nil {
		s.markPoison(ctx, key, token, nowMs, poisonUntilMs)
		return assetop.Op{}, false, fmt.Errorf("%w: op_id=%d: %v", assetop.ErrPoisonRow, opID, decodeErr)
	}
	// 形状与 assetopfix 核收据用的同一份(assetOpOf)。LastSendMs 是上面那条 CAS 刚写下的值:已折进上一个租约、
	// 存量 0 已懒初始化,所以领到的行上它恒非 0(created_ms 为 0 的坏行除外,放弃路径按 0 跳过)。
	op := assetOpOf(assetOpRowFrom(rec), bundle)
	op.LeaseToken = token
	return op, true, nil
}

// markPoison 把毒行推迟到 poisonUntilMs,last_outcome 记"结局未知"。只清租约、不动 last_send_ms(LastSendMs 契约第 4 条:
// 解码失败发生在发送之前,本次租约内没有任何请求)。用本次领取的 lease_token 且仍为 PENDING 做 CAS:
// 不会推迟别的副本刚领走的同一行,也不会改写领取之后才被人工终结的行。写失败只记日志:后果是下一轮再撞一次
// 同一行(仍然跳过),不丢数据。
//
// 进显式 RC 短事务而不是自动提交(G-C2,见文件头 TiDB 附加规则):它改 next_attempt_ms(idx_0),与离帮 / 被踢 / 解散
// 的提前截止点改、终结 / 人工终结的 CAS 是同一行上的写者。事务首句 sqlLockAssetOp 主键点锁(V1):TiDB 下先与其余写者在
// PRIMARY key 上排队,再做带复核条件的 CAS,不会在语句末尾的并行批里与对方各持一半;MySQL 下锁集不变。
// 点锁读不到行 = 行已被清理(只删终态行),与 CAS 影响 0 行同义:什么都不写。
// 重试口径同 Finalize(1213 / 9007 / 1205,整事务已回滚,重跑安全)。
func (s *GuildAssetStore) markPoison(ctx context.Context, key assetop.OpKey, token, nowMs, poisonUntilMs uint64) {
	err := assetop.WithTxRetry(ctx, s.db, backgroundTxAttempts, isRetryableBackground, func(tx *sql.Tx) error {
		found, err := lockRowExists(ctx, tx, sqlLockAssetOp, key.OpID, key.PlayerID)
		if err != nil {
			return fmt.Errorf("lock %s %d: %w", guildAssetOpTable, key.OpID, err)
		}
		if !found {
			return nil
		}
		_, err = tx.ExecContext(ctx, sqlPoisonAssetOp,
			uint32(assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN), poisonUntilMs, nowMs, key.OpID, key.PlayerID, token, PendingStatus())
		return err
	})
	if err != nil {
		logx.Errorf("[GuildAsset] Failed to postpone poison row op_id=%d: %v", key.OpID, err)
	}
}

// Reschedule 退回待办并推迟下一次投递,带 lease_token 做 CAS。
// RowsAffected == 0 → assetop.ErrLeaseLost:租约在处理期间被另一个副本接管,本次结果一个字都没写进去;
// 回 nil 会把"我的结果被丢弃"伪装成成功,assetop_reschedule_lost_total 就恒为 0。
// last_reason 照写 res.Reason:部分发放码(assetop.ReasonPartialApplied)的粘性由 assetop 的 carryPartialReason 负责,
// 这里不自作主张。last_send_ms 只在 res.Local 为假时推进到 nowMs(mayHaveSentFlag,LastSendMs 契约第 3 条)。
//
// 显式 RC 短事务,不用自动提交(G-C2,见文件头 TiDB 附加规则)。TiDB 下自动提交按乐观事务提交:本语句可能先把
// idx_0 旧项 (PENDING, 旧 next_attempt_ms, rowid) 锁上,再在行 key 上撞到提前截止 / 终结的悲观锁,而对方提交时要删的
// 正是这条 idx_0 旧项 —— 互等只能等 TTL 过期打破。
// 只进事务还不够(V1):带复核条件的 CAS 在 TiDB 上于语句末尾**并行**锁 {行 key, PRIMARY key, uk key},两个这样的写者
// 可能各持一半互等(可检测的 1213)。所以事务首句先 sqlLockAssetOp 主键点锁(Point_Get:PRIMARY key → 行 key),
// 同一 op 行上的全部悲观写者都先在 PRIMARY key 上排队,拿到它才发 CAS。
// 修后取锁全序(同一 op 行上所有写者一致):TiDB 为 PRIMARY key → 行 key → uk key;MySQL 为聚簇记录 → 被改列所在的二级项
// (点锁与 CAS 锁同一条聚簇记录,锁集不变)。
// 点锁读不到行 = 行已被清理(只删终态行,租约早已不在我手里),与 CAS 影响 0 行同义:回 ErrLeaseLost。
// 重试只接 1213 / 9007 / 1205(整事务已回滚,重跑安全)。ErrLeaseLost 不可重试,原样透传给 reconcile(errors.Is 可判)。
// 预算仍是 storeReadBudget;重投循环传进来的是 700ms 的 settleContext,取两者较小值(reconcile.go settleBudget 的注释
// 本来就按"这里走 WithTxRetry"估算)。
func (s *GuildAssetStore) Reschedule(ctx context.Context, op assetop.Op, nextAttemptMs uint64, res assetop.Result, nowMs uint64) error {
	ctx, cancel := context.WithTimeout(ctx, storeReadBudget)
	defer cancel()

	return assetop.WithTxRetry(ctx, s.db, backgroundTxAttempts, isRetryableBackground, func(tx *sql.Tx) error {
		found, err := lockRowExists(ctx, tx, sqlLockAssetOp, op.OpID, op.PlayerID)
		if err != nil {
			return fmt.Errorf("reschedule %s %d: lock: %w", guildAssetOpTable, op.OpID, err)
		}
		if !found {
			return fmt.Errorf("guild asset op %d: %w", op.OpID, assetop.ErrLeaseLost)
		}
		result, err := tx.ExecContext(ctx, sqlRescheduleAssetOp,
			nextAttemptMs, durableFlag(res.Durable), uint32(res.Outcome), res.Reason, nowMs,
			mayHaveSentFlag(res), nowMs,
			op.OpID, op.PlayerID, PendingStatus(), op.LeaseToken)
		if err != nil {
			return fmt.Errorf("reschedule %s %d: %w", guildAssetOpTable, op.OpID, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("reschedule %s %d: read rows affected: %w", guildAssetOpTable, op.OpID, err)
		}
		if affected == 0 {
			return fmt.Errorf("guild asset op %d: %w", op.OpID, assetop.ErrLeaseLost)
		}
		return nil
	})
}

func durableFlag(durable bool) uint32 {
	if durable {
		return 1
	}
	return 0
}

// mayHaveSentFlag 是 sqlRescheduleAssetOp 里"本次是否可能向 scene 发出过请求"的标志(LastSendMs 契约第 3 条):
// 只有 res.Local(本地合成的 NOT_HERE,根本没发)记 0;传输失败、超时、坏流号重排这类拿不到答复的结果一律记 1,
// 按"发过"保守处理 —— 漏推进会让放弃的安全间隔从一次真实发送之前算起。
func mayHaveSentFlag(res assetop.Result) uint32 {
	if res.Local {
		return 0
	}
	return 1
}

// Finalize 把行终结成 status,并在**同一事务**里做对侧账;返回是否**本次**终结。
//
// 事务外先读不可变列(无行 → ERROR + (false, nil));事务经 assetop.WithTxRetry(RC,1213 / 1205 / 9007 重跑 3 次):
// 按锁序加锁(对侧账的行 → op 行主键点锁,V1)→ CAS(同写 next_attempt_ms = now,07 §7.4.1)→ RowsAffected == 1 才做对侧账。
// reason_tip_id 只在 REJECTED 时写 res.Reason(玩家看得到的拒绝原因),其余写 0(徽记买断扣到账却没置上的例外见 terminate)。
// 提交后:动过 guild / 成员行 → 失效缓存;然后调 OnFinalized。
func (s *GuildAssetStore) Finalize(ctx context.Context, op assetop.Op, status assetop.Status, res assetop.Result, nowMs uint64) (bool, error) {
	final := StatusToRecord(status)
	if !isTerminalRecord(final) {
		return false, fmt.Errorf("finalize %s %d: status %s is not terminal", guildAssetOpTable, op.OpID, status)
	}
	var reasonTip uint32
	if status == assetop.StatusRejected {
		reasonTip = res.Reason
	}
	return s.terminate(ctx, op.Key(), status, nowMs, "finalize", sqlFinalizeAssetOp,
		int32(final), uint32(res.Outcome), res.Reason, reasonTip, nowMs, nowMs, op.OpID, op.PlayerID, PendingStatus())
}

// ResolveManually 是 assetop.ManualResolver 的人工终结通道。assetop.ResolveManually 会先做通用入参校验;这里在碰库之前
// 再兜两件本表自己的事:映射不出终态库值,以及审计两列超出列契约(validateManualAudit)。
// 与 Finalize 共用同一把 `status = PENDING` 的 CAS 与同一份对侧账:人工与循环同时下手只有一个赢家;
// 对侧账若各写一份,迟早出现"只改了一边"的分叉。assetopfix 走更严的 ResolveManuallyIfQuiet。
func (s *GuildAssetStore) ResolveManually(ctx context.Context, r assetop.ManualResolution, nowMs uint64) (bool, error) {
	return s.resolveManually(ctx, r, nowMs, sqlResolveAssetOp)
}

// ResolveManuallyIfQuiet 同 ResolveManually(同一份对侧账),另要求行上的 lease_until_ms / last_send_ms / attempts 仍是 witness
// (assetop.QuietWitness:assetopfix 最后一次读行时的租约、发送时刻与 attempts,trade 工具用同一个类型)。读证据之后只要有人
// 领过这一行(领取必改 lease_until_ms)、发过请求(重排推进 last_send_ms)或重排过(attempts 加一;只领没发、钟慢副本发过
// 请求而 last_send_ms 推不动时,行上只有它变了),CAS 就落空,读到的证据作废,要重新核对。
// 「写权行已释放、已提交账本没见过」只说明读的那一刻没应用;没有这一条,读完之后玩家恰好上线、唤醒投递,
// scene 应用了而这边判了 aborted,就是一物两得。
// 落空回 (false, nil):行已不是 PENDING,或读证据之后有人领过、排过它。
func (s *GuildAssetStore) ResolveManuallyIfQuiet(ctx context.Context, r assetop.ManualResolution, witness assetop.QuietWitness, nowMs uint64) (bool, error) {
	return s.resolveManually(ctx, r, nowMs, sqlResolveAssetOpQuiet, witness.LeaseUntilMs, witness.LastSendMs, witness.Attempts)
}

// resolveManually 是两种人工终结的共同入口:先校验,再凑出完整主键,最后走 terminate。casQuery 是 sqlResolveAssetOp 或在它后面
// 追加了见证条件的 sqlResolveAssetOpQuiet,witness 是追加的那几个实参。
// 人工入口只有 op_id(assetop.ManualResolution 不带玩家号),所以先 ownerOfOp 探一次:行不存在按 terminate 的老口径处理
// (记一条 ERROR,不终结、不报错)。
func (s *GuildAssetStore) resolveManually(ctx context.Context, r assetop.ManualResolution, nowMs uint64, casQuery string, witness ...any) (bool, error) {
	final, err := manualFinalRecord(r)
	if err != nil {
		return false, err
	}
	key, found, err := s.ownerOfOp(ctx, r.OpID)
	if err != nil {
		return false, fmt.Errorf("manual resolve %s %d: %w", guildAssetOpTable, r.OpID, err)
	}
	if !found {
		logx.Errorf("[GuildAsset] manual resolve: op_id=%d does not exist; skipping", r.OpID)
		return false, nil
	}
	casArgs := append([]any{int32(final), r.Operator, r.Reason, nowMs, nowMs, key.OpID, key.PlayerID, PendingStatus()}, witness...)
	return s.terminate(ctx, key, r.Final, nowMs, "manual resolve", casQuery, casArgs...)
}

// manualFinalRecord 是两种人工终结在碰库之前共同的校验:能映射成终态库值,审计两列不超列契约。
func manualFinalRecord(r assetop.ManualResolution) (pb.GuildAssetOpStatus, error) {
	final := StatusToRecord(r.Final)
	if !isTerminalRecord(final) {
		return final, fmt.Errorf("manual resolve %s %d: status %s is not terminal", guildAssetOpTable, r.OpID, r.Final)
	}
	if err := validateManualAudit(r); err != nil {
		return final, fmt.Errorf("manual resolve %s %d: %w", guildAssetOpTable, r.OpID, err)
	}
	return final, nil
}

// resolved_by / resolve_reason 的长度上限,即 guild_db.proto 字段 27 / 28 注释里的列契约。
// 按字符数(rune)计,与 assetop.ManualResolution 的校验口径相同:同一输入两边给出同一结论,不会出现
// "包级校验放行、这里拒绝"的分叉。
const (
	resolvedByMaxRunes    = 64
	resolveReasonMaxRunes = 191
)

// validateManualAudit 在写库之前校验人工终结的两个审计字符串:操作人必填,两列不超过列契约。
//
// 为什么 Store 还要自己查一遍(92-handoff §10.5):这两列落库是 MEDIUMTEXT,库既不截断也不报错,超长值会原样进表;
// assetop 的前置校验只在经包级 assetop.ResolveManually 进来时才成立,而 ResolveManually 是导出的接口方法,
// 单测、日后的管理 RPC 都能绕开包级函数直接调它。列契约归本表所有,由写入者在写入前兜底 ——
// 上游被绕过或日后放宽时,审计列里也不会出现超长值。
func validateManualAudit(r assetop.ManualResolution) error {
	if r.Operator == "" {
		return errors.New("resolved_by (operator) is required")
	}
	if n := utf8.RuneCountInString(r.Operator); n > resolvedByMaxRunes {
		return fmt.Errorf("resolved_by (operator) has %d characters, limit %d", n, resolvedByMaxRunes)
	}
	if n := utf8.RuneCountInString(r.Reason); n > resolveReasonMaxRunes {
		return fmt.Errorf("resolve_reason has %d characters, limit %d", n, resolveReasonMaxRunes)
	}
	return nil
}

// assetOpImmutable 是终结时要用的不可变列。
type assetOpImmutable struct {
	OpID                          uint64
	PlayerID, GuildID             uint64
	Stream                        uint32 // assetpb.AssetOpStream 的库值;只给 sqlLockSeqGuard 绑参数
	Kind                          pb.GuildAssetOpKind
	RefID, RefCount, PeriodKey    uint32
	ContributionDelta, FundsDelta uint64
	Payload                       []byte // AssetBundle 序列化字节;只有帮徽买断的待退款行用它
}

// counterpartyLocks 是对侧账加锁的结果:行在不在,决定记账还是计 orphan。
type counterpartyLocks struct{ guildOK, memberOK bool }

// counterpartyOutcome 是对侧账做了什么。副作用(指标、日志)在提交**之后**才发出:
// 事务可能被重跑,在闭包里直接计数会把一次终结记成多次。
type counterpartyOutcome struct {
	touched     bool   // 改过 guild 或 guild_member 行 → 提交后失效缓存
	orphanKind  string // 非空 = 提交后计 guild_asset_orphan_total
	orphanWhat  string
	unknownKind bool // kind 不认识:只做了 CAS
	// emblemRefundOwed:帮徽买断的灵石已扣到账,徽记却无处可置(帮会已解散 / 编号无效)。terminate 在同一事务里
	// 记一行待退款(insertEmblemRefundOwedTx),由退款循环原额退回;只在 orphanKind 非空时有意义。
	emblemRefundOwed bool
	// emblemNotPlacedReason:emblemRefundOwed 为真时徽记没置上的原因(tip 码),terminate 同一事务写进这条指令的 reason_tip_id。
	emblemNotPlacedReason uint32
	// compensationOwed:欠玩家的真实灵石连自动退款也没送到(帮徽退款指令被拒 / 放弃),只剩人工补偿。
	// 提交后这条 orphan 打 ERROR 而不是 INFO;只在 orphanKind 非空时有意义。
	compensationOwed bool
}

// terminate 是 Finalize、ResolveManually 与 Abandon 的共同骨架;三者只差 CAS 语句(casQuery / casArgs)。
// 返回 false 且无错误 = 行不存在或 CAS 落空(已被别人终结 / 令牌对不上),对侧账一个字没做。
func (s *GuildAssetStore) terminate(ctx context.Context, key assetop.OpKey, status assetop.Status, nowMs uint64,
	what, casQuery string, casArgs ...any) (bool, error) {
	dbCtx, cancel := context.WithTimeout(ctx, storeFinalizeBudget)
	defer cancel()
	opID := key.OpID

	row, found, err := s.readImmutable(dbCtx, key)
	if err != nil {
		return false, fmt.Errorf("%s %s %d: %w", what, guildAssetOpTable, opID, err)
	}
	if !found {
		// 行不存在:清理只删终态行,所以这里是数据被人工删了或 op_id 传错。不终结、不报错,让调用方继续下一行。
		logx.Errorf("[GuildAsset] %s: op_id=%d does not exist; skipping", what, opID)
		return false, nil
	}

	var (
		finalized bool
		outcome   counterpartyOutcome
	)
	err = assetop.WithTxRetry(dbCtx, s.db, backgroundTxAttempts, isRetryableBackground, func(tx *sql.Tx) error {
		// 重试契约:每次尝试从零开始,结果只在成功返回前写到外层。
		finalized, outcome = false, counterpartyOutcome{}

		locks, err := lockCounterparty(dbCtx, tx, row, status)
		if err != nil {
			return err
		}
		// op 行主键点锁(V1):排在对侧账的 guild / 成员 / seq 行之后(op 表在锁序里靠后),CAS 之前。
		// TiDB 下 CAS 带 `status = PENDING` 复核、不走快路径,语句末尾并行锁 {行 key, PRIMARY key, uk key};先点锁让它与
		// 提前截止 / 重排 / 毒行 / 另一个终结者先在 PRIMARY key 上排队,不再各持一半。MySQL 下点锁与 CAS 锁同一条聚簇记录。
		// 读不到行 = 已被清理(只删终态行),与 CAS 影响 0 行同义:不终结、不做对侧账。
		opRowFound, err := lockRowExists(dbCtx, tx, sqlLockAssetOp, key.OpID, key.PlayerID)
		if err != nil {
			return fmt.Errorf("lock %s %d: %w", guildAssetOpTable, opID, err)
		}
		if !opRowFound {
			return nil
		}
		result, err := tx.ExecContext(dbCtx, casQuery, casArgs...)
		if err != nil {
			return fmt.Errorf("terminal CAS: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("terminal CAS: read rows affected: %w", err)
		}
		if affected != 1 {
			return nil // 已被别的副本 / 人工终结:不是错误,也不做对侧账
		}
		done, err := applyCounterparty(dbCtx, tx, row, status, locks, nowMs)
		if err != nil {
			return err
		}
		if done.emblemRefundOwed {
			// 只看状态,这条指令与真的解锁了没有区别:把没置上的原因写进 reason_tip_id,回包与重放(logic.orderViewOf)据此说真话。
			// 不能靠下面的待退款行去判断,它转成退款指令之后就删了。
			if err := execExactlyOneRow(dbCtx, tx, fmt.Sprintf("set not-placed reason on %s %d", guildAssetOpTable, opID),
				sqlSetEmblemNotPlacedReason, done.emblemNotPlacedReason, key.OpID, key.PlayerID); err != nil {
				return err
			}
			// 买断的灵石已扣而徽记无处可置:欠款与指令离开 PENDING 同一次提交(待退款表在锁序末尾,位置 25),
			// 由退款循环转成 GUILD_CREDIT 退款指令。进程在提交之后崩溃,这笔欠款也还在库里。
			if err := insertEmblemRefundOwedTx(dbCtx, tx, row, nowMs); err != nil {
				return err
			}
		}
		finalized, outcome = true, done
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("%s %s %d: %w", what, guildAssetOpTable, opID, err)
	}
	if !finalized {
		return false, nil
	}

	switch {
	case outcome.orphanKind != "" && outcome.compensationOwed:
		// 与下面两条同一个指标,日志级别不同:欠玩家的真实灵石连自动退款也没送到,每一次都要人工补偿,不能只留一行 INFO。
		// op_id 是退款指令号,金额就是它的 payload(原扣款包);运维步骤见 docs/design/fair-monetization-v2-asset-seams.md §1.4。
		recordAssetOrphan(outcome.orphanKind, outcome.orphanWhat)
		logx.Errorf("[GuildAsset] Refund was not delivered; manual compensation required kind=%s what=%s op_id=%d player_id=%d guild_id=%d ref_id=%d status=%s",
			outcome.orphanKind, outcome.orphanWhat, opID, row.PlayerID, row.GuildID, row.RefID, status)
	case outcome.orphanKind != "" && outcome.emblemRefundOwed:
		// 欠款已与终结同一事务落库,退款循环会原额退回,不需要人工;这一行只为排查时把买断与退款对上(op_id 是买断指令号)。
		recordAssetOrphan(outcome.orphanKind, outcome.orphanWhat)
		logx.Infof("[GuildAsset] Player was charged but the purchase has no destination; refund queued kind=%s what=%s op_id=%d player_id=%d guild_id=%d ref_id=%d status=%s",
			outcome.orphanKind, outcome.orphanWhat, opID, row.PlayerID, row.GuildID, row.RefID, status)
	case outcome.orphanKind != "":
		recordAssetOrphan(outcome.orphanKind, outcome.orphanWhat)
		logx.Infof("[GuildAsset] No counterpart ledger destination kind=%s what=%s op_id=%d player_id=%d guild_id=%d funds=%d contribution=%d status=%s",
			outcome.orphanKind, outcome.orphanWhat, opID, row.PlayerID, row.GuildID, row.FundsDelta, row.ContributionDelta, status)
	case outcome.unknownKind:
		logx.Errorf("[GuildAsset] Unknown kind=%d; finalizing without counterpart ledger update op_id=%d status=%s", int32(row.Kind), opID, status)
	}
	if outcome.touched {
		s.guilds.invalidateAfterCommit(ctx, opAssetFinalize, row.GuildID, row.PlayerID)
	}
	if s.OnFinalized != nil {
		s.OnFinalized(ctx, FinalizedOp{
			OpID:     opID,
			PlayerID: row.PlayerID,
			GuildID:  row.GuildID,
			Kind:     row.Kind,
			Status:   status,
			// 对侧账在本次事务里的结论,不靠推送那边重读帮会去猜。
			EmblemRefundOwed: outcome.emblemRefundOwed,
		})
	}
	return true, nil
}

func (s *GuildAssetStore) readImmutable(ctx context.Context, key assetop.OpKey) (assetOpImmutable, bool, error) {
	var (
		row  assetOpImmutable
		kind int32
	)
	err := s.db.QueryRowContext(ctx, sqlSelectAssetOpImmutable, key.OpID, key.PlayerID).Scan(
		&row.PlayerID, &row.GuildID, &row.Stream, &kind, &row.RefID, &row.RefCount, &row.PeriodKey,
		&row.ContributionDelta, &row.FundsDelta, &row.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return assetOpImmutable{}, false, nil
	}
	if err != nil {
		return assetOpImmutable{}, false, fmt.Errorf("read immutable columns: %w", err)
	}
	row.OpID = key.OpID
	row.Kind = pb.GuildAssetOpKind(kind)
	return row, true, nil
}

// refundsCounterparty 判定一个终态是不是"scene 从未应用、要把预留退回去"的那一类:REJECTED / ABORTED / ABANDONED。
// **只此一处**:counterRefund(退次数 / 退限购)、lockCounterparty(兑换退帮贡要锁成员行)与 applyCounterparty(退帮贡)
// 都经它判,所以自动放弃的对侧账与 REJECTED / ABORTED 由构造保证完全相同(落地恢复 §6.3:捐献退次数且资金帮贡不入账、
// 兑换退帮贡与限购、活动发奖只留审计行),不会出现"放弃退了限购却没退帮贡"的分叉。
func refundsCounterparty(status assetop.Status) bool {
	switch status {
	case assetop.StatusRejected, assetop.StatusAborted, assetop.StatusAbandoned:
		return true
	default:
		return false
	}
}

// counterRefund 判定本次终结要不要退次数 / 退限购,以及退哪类计数、退几份。**判定只此一处**:
// lockCounterparty 的 seq 行守卫与 applyCounterparty 的退款都调它,两边不许各写一份条件(迟早分叉 —— 守卫漏锁即 C6)。
//   - 只有 refundsCounterparty 的三个终态(REJECTED / ABORTED / ABANDONED)退;APPLIED / APPLIED_PARTIAL 不退;
//     period_key == 0(不限购的商品,当初没占计数行)不退;
//   - DONATE 退今日次数 1 次;SHOP 退限购 ref_count 份(0 份不退);其余 kind(活动发奖、未知)不退。
func counterRefund(row assetOpImmutable, status assetop.Status) (pb.GuildDailyCounterKind, uint32, bool) {
	if !refundsCounterparty(status) || row.PeriodKey == 0 {
		return 0, 0, false
	}
	switch row.Kind {
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_DONATE:
		return pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_DONATE, 1, true
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_SHOP:
		return pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_SHOP, row.RefCount, row.RefCount > 0
	}
	return 0, 0, false
}

// lockCounterparty 按锁序先锁对侧账要改的行(在 op 行点锁与 CAS 之前:op 表排在 guild / guild_member / guild_player_op_seq 之后)。
//
//   - DONATE + APPLIED:guild 行 FOR UPDATE;帮会在才锁成员行。成员行按 op.guild_id 找 —— D2:结算一律记给
//     发起时绑定的帮会,不看玩家此刻在哪个帮。
//   - SHOP + REJECTED / ABORTED / ABANDONED(refundsCounterparty):成员行 FOR UPDATE(要退帮贡)。
//   - 要退次数 / 退限购的(counterRefund 为真):最后再锁 guild_player_op_seq(p, op 的流)作计数行守卫(C6,sqlLockSeqGuard)。
//     兑换分支因此是 guild_member → seq → op → counter,与 T-S 同向;捐献分支是 seq → op → counter,与 T-D 的 member → seq
//     同向(T-D 先持的成员行,本事务从不要)。seq 行建出后永不删除;缺行(人工删过、或夹具直接插的 op 行)不当错误 ——
//     守卫只管锁序、不管正确性,在这里拒绝会让这条指令永远停在 PENDING;缺行时至多退化成修复前那次可被重试吸收的 TiDB 1213。
//     与 friend 审计 #4 无关:op 行上的反序由 AllocateSeq 的未决行普通读(修法 A)解决,那条结论不依赖这把锁。
//   - 其余组合不加锁:APPLIED_PARTIAL 不做对侧账。
func lockCounterparty(ctx context.Context, tx *sql.Tx, row assetOpImmutable, status assetop.Status) (counterpartyLocks, error) {
	var locks counterpartyLocks
	switch {
	case row.Kind == pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_DONATE && status == assetop.StatusApplied:
		ok, err := lockRowExists(ctx, tx, sqlLockGuildFunds, row.GuildID)
		if err != nil {
			return locks, fmt.Errorf("lock guild %d for donation: %w", row.GuildID, err)
		}
		locks.guildOK = ok
		if !ok {
			return locks, nil
		}
		if locks.memberOK, err = lockRowExists(ctx, tx, sqlLockMemberRole, row.GuildID, row.PlayerID); err != nil {
			return locks, fmt.Errorf("lock donor %d of guild %d: %w", row.PlayerID, row.GuildID, err)
		}
	case row.Kind == pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_UNLOCK && status == assetop.StatusApplied:
		ok, err := lockRowExists(ctx, tx, sqlLockGuildFunds, row.GuildID)
		if err != nil {
			return locks, fmt.Errorf("lock guild %d for emblem unlock: %w", row.GuildID, err)
		}
		locks.guildOK = ok
	case row.Kind == pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_SHOP && refundsCounterparty(status):
		ok, err := lockRowExists(ctx, tx, sqlLockMemberRole, row.GuildID, row.PlayerID)
		if err != nil {
			return locks, fmt.Errorf("lock buyer %d of guild %d: %w", row.PlayerID, row.GuildID, err)
		}
		locks.memberOK = ok
	}
	if _, _, refund := counterRefund(row, status); refund {
		if _, err := lockRowExists(ctx, tx, sqlLockSeqGuard, row.PlayerID, row.Stream); err != nil {
			return locks, fmt.Errorf("lock seq guard (player=%d stream=%d): %w", row.PlayerID, row.Stream, err)
		}
	}
	return locks, nil
}

// lockRowExists 跑一条单列的加锁读,只关心"行在不在"。
func lockRowExists(ctx context.Context, tx *sql.Tx, query string, args ...any) (bool, error) {
	var ignored uint64
	err := tx.QueryRowContext(ctx, query, args...).Scan(&ignored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// applyCounterparty 是 Finalize、ResolveManually 与 Abandon 共用的对侧账(D2 覆盖后的 §5.19.3 第 4 步;
// ABANDONED 按落地恢复 §6.3 与 REJECTED / ABORTED 同列,由 refundsCounterparty 一处判定):
//
//	| kind            | 终态                           | 动作                                                                 |
//	| 除追杀令托管外  | APPLIED_PARTIAL                | 无(只 CAS;部分发放转人工补偿,不退次数、不退帮贡)                    |
//	| DONATE          | APPLIED                        | 帮会在:资金 += funds_delta;成员在:帮贡两列 += c;缺哪边计哪条 orphan |
//	| DONATE          | REJECTED / ABORTED / ABANDONED | 退今日次数 1 次(资金与帮贡不入账)                                   |
//	| SHOP            | REJECTED / ABORTED / ABANDONED | 成员在:退 balance;否则 orphan{shop,refund_member_gone};有周期键则退限购 ref_count 份 |
//	| SHOP            | APPLIED                        | 无                                                                   |
//	| ACTIVITY_REWARD | 任意                           | 无(帮贡与资金在入队事务里已记完;放弃时奖励作废,只留审计行与日志)   |
//	| EMBLEM_UNLOCK   | APPLIED                        | 帮会在且编号有效:置解锁位并换上该徽记;否则 orphan{emblem_unlock,guild_gone / emblem_unknown}、标 emblemRefundOwed 与原因:terminate 同一事务把原因写进指令行、记待退款行,原额自动退回 |
//	| EMBLEM_UNLOCK   | REJECTED / ABORTED / ABANDONED | 无(灵石没扣成,预留时也没占任何计数)                                |
//	| EMBLEM_REFUND   | APPLIED                        | 无(退款到账)                                                       |
//	| EMBLEM_REFUND   | REJECTED / ABANDONED           | orphan{emblem_refund,not_delivered}、标 compensationOwed:提交后 ERROR、人工补偿 |
//	| WAR_REWARD / BOUNTY_PAYOUT | 任意                | 无(纯入账,只 CAS)                                                  |
//	| BOUNTY_ESCROW   | APPLIED                        | 追杀令 1 → 2(扣款确认中 → 追杀中)                                   |
//	| BOUNTY_ESCROW   | 其余全部(含 APPLIED_PARTIAL)  | 追杀令 1 → 6(扣款未成,作废);部分扣到的银两照常转人工补偿,这里不退 |
//	| 其它            | 任意                           | 只 CAS,提交后 ERROR                                                  |
//
// 增量为 0 的那一列跳过:ClientFoundRows=false 下"加 0"的 UPDATE RowsAffected 为 0,会被恰好一行的自检误判。
func applyCounterparty(ctx context.Context, tx *sql.Tx, row assetOpImmutable, status assetop.Status,
	locks counterpartyLocks, nowMs uint64) (counterpartyOutcome, error) {
	var out counterpartyOutcome
	// 追杀令托管是唯一的例外:它的对侧不是账,而是追杀令自己的状态。部分扣款时若也什么都不做,追杀令会永远停在
	// "扣款确认中"——到期收尾与保留期清理都不认这个状态,它还会在 24 小时内占着这个目标的"同时只许一张"名额。
	if status == assetop.StatusAppliedPartial && row.Kind != pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_BOUNTY_ESCROW {
		return out, nil
	}
	refunded := refundsCounterparty(status)

	switch row.Kind {
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_DONATE:
		if status == assetop.StatusApplied {
			if !locks.guildOK {
				out.orphanKind, out.orphanWhat = orphanKindDonate, orphanWhatGuildGone
				return out, nil
			}
			if row.FundsDelta > 0 {
				if err := execExactlyOneRow(ctx, tx, fmt.Sprintf("credit funds of guild %d", row.GuildID),
					sqlCreditGuildFunds, row.FundsDelta, row.GuildID); err != nil {
					return out, err
				}
				out.touched = true
			}
			if !locks.memberOK {
				out.orphanKind, out.orphanWhat = orphanKindDonate, orphanWhatMemberGone
				return out, nil
			}
			if row.ContributionDelta > 0 {
				if err := execExactlyOneRow(ctx, tx, fmt.Sprintf("credit contribution of member %d in guild %d", row.PlayerID, row.GuildID),
					sqlCreditContribution, row.ContributionDelta, row.ContributionDelta, row.GuildID, row.PlayerID); err != nil {
					return out, err
				}
				out.touched = true
			}
		}
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_SHOP:
		if refunded {
			switch {
			case !locks.memberOK:
				out.orphanKind, out.orphanWhat = orphanKindShop, orphanWhatRefundMemberGone
			case row.ContributionDelta > 0:
				if err := execExactlyOneRow(ctx, tx, fmt.Sprintf("refund contribution of member %d in guild %d", row.PlayerID, row.GuildID),
					sqlRefundContribution, row.ContributionDelta, row.GuildID, row.PlayerID); err != nil {
					return out, err
				}
				out.touched = true
			}
		}
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_ACTIVITY_REWARD,
		pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_WAR_REWARD,
		pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_BOUNTY_PAYOUT:
		// 只 CAS（活动/帮战/追杀发奖为纯入账，无需回退对侧）。
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_BOUNTY_ESCROW:
		// 帮战追杀令托管银两终结：APPLIED 激活追杀令(1->2)，REJECTED/ABORTED/ABANDONED 作废(1->6 ESCROW_FAILED)。
		// 作废不用 EXPIRED(5):5 只表示「到期且托管已原路退回」,这里银两根本没扣成,没有可退的(r2-gw#2)。
		// APPLIED_PARTIAL(只扣到一部分)同样作废:追杀令不能拿没收齐的赏金池生效;已扣的那部分与所有部分发放一样
		// 由 assetop 记 ERROR、转人工补偿,这里不退(2026-12-05,fair-monetization-v2-asset-seams.md §1.7)。
		// guild_war_bounty 锁序位置 17 > guild_asset_op(6)，单向顺延无成环可能。
		nextBountyStatus := uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_FAILED)
		resolvedMs := nowMs
		if status == assetop.StatusApplied {
			nextBountyStatus = uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE)
			resolvedMs = 0
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE `guild_war_bounty` SET `status` = ?, `resolved_at_ms` = ? WHERE `escrow_op_id` = ? AND `status` = 1",
			nextBountyStatus, resolvedMs, row.OpID); err != nil {
			return out, fmt.Errorf("finalize bounty escrow op %d: %w", row.OpID, err)
		}
		out.touched = true
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_UNLOCK:
		// 帮主的真实灵石已经扣到账(APPLIED)才置解锁位。置不上的两种情形都不许无声吞掉(r2-guild#3):灵石已扣,
		// 记 orphan 并标 emblemRefundOwed,terminate 在同一事务里记待退款行,退款循环原额退回(2026-12-07 起,原先是人工补偿)。
		// 指令照常终结 —— 在这里报错只会让它永远停在 PENDING 反复重投,扣掉的灵石也回不来。
		if status == assetop.StatusApplied {
			switch {
			case !locks.guildOK:
				// 帮会已解散。解散事务会把在途买断提前截止(accelerateDeadlinesOnDisband),走到这里说明中止没赶上 scene 的扣款。
				out.orphanKind, out.orphanWhat, out.emblemRefundOwed = orphanKindEmblemUnlock, orphanWhatGuildGone, true
				out.emblemNotPlacedReason = constants.ErrGuildNotFound
			case row.RefID < 1 || row.RefID > constants.MaxGuildEmblemID:
				// 预留时校验过编号,走到这里只可能是行被改坏或位图上限在途中被调小。
				out.orphanKind, out.orphanWhat, out.emblemRefundOwed = orphanKindEmblemUnlock, orphanWhatEmblemUnknown, true
				out.emblemNotPlacedReason = constants.ErrEmblemInvalid
			default:
				bit := uint64(1) << (row.RefID - 1)
				if _, err := tx.ExecContext(ctx,
					"UPDATE `guild` SET `unlocked_emblem_bits` = (`unlocked_emblem_bits` | ?), `emblem_skin_id` = ? WHERE `guild_id` = ?",
					bit, row.RefID, row.GuildID); err != nil {
					return out, fmt.Errorf("unlock guild %d emblem %d: %w", row.GuildID, row.RefID, err)
				}
				out.touched = true
			}
		}
	case pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_REFUND:
		// 帮徽买断原额退回:到账就完事,没有对侧账。被拒 / 放弃(中止不会发生:退款指令不设截止)说明退款本身也没送到,
		// 这笔灵石只剩人工补偿 —— 记 orphan{emblem_refund, not_delivered} 并标 compensationOwed,提交后打 ERROR。
		if refunded {
			out.orphanKind, out.orphanWhat, out.compensationOwed = orphanKindEmblemRefund, orphanWhatNotDelivered, true
		}
	default:
		out.unknownKind = true
	}
	// 退次数 / 退限购:与 lockCounterparty 的 seq 行守卫同一个判定(counterRefund),计数行仍是最后一张表。
	if kind, n, refund := counterRefund(row, status); refund {
		if err := refundCounter(ctx, tx, row, kind, n, nowMs); err != nil {
			return out, err
		}
	}
	return out, nil
}

// refundCounter 退回 n 次计数。period_key == 0 表示当初没占计数行(不限购的商品),跳过。
// 计数行可能已被清理(跨了保留期)或本来就被别的路径减到 0:影响 0 行无害,不做自检。
// IF 兜底到 0:计数是 unsigned 列,减穿会报 1690 而让整笔终结失败。
func refundCounter(ctx context.Context, tx *sql.Tx, row assetOpImmutable, kind pb.GuildDailyCounterKind, n uint32, nowMs uint64) error {
	if row.PeriodKey == 0 || n == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, sqlRefundCounter, n, n, nowMs,
		row.PlayerID, int32(kind), row.RefID, row.PeriodKey); err != nil {
		return fmt.Errorf("refund daily counter (player=%d ref=%d period=%d): %w", row.PlayerID, row.RefID, row.PeriodKey, err)
	}
	return nil
}

// OldestPendingCreatedMs 实现 assetop.PendingAgeReader,喂 assetop_pending_oldest_age_seconds{stream}。
// 每 30s 一次,沿 idx_guild_asset_op_0 取最该先重投的那些行(sqlOldestPendingAssetOp)。
func (s *GuildAssetStore) OldestPendingCreatedMs(ctx context.Context, stream assetpb.AssetOpStream) (uint64, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, storeReadBudget)
	defer cancel()
	var oldest sql.NullInt64
	if err := s.db.QueryRowContext(ctx, sqlOldestPendingAssetOp, PendingStatus(), assetop.PendingAgeScanRows, uint32(stream)).Scan(&oldest); err != nil {
		return 0, false, fmt.Errorf("oldest pending %s: %w", guildAssetOpTable, err)
	}
	if !oldest.Valid || oldest.Int64 < 0 {
		return 0, false, nil
	}
	return uint64(oldest.Int64), true, nil
}

// ── 落地恢复:last_send_ms / 唤醒 / 对账 / 放弃(landing-recovery-sync-digest.md §5.3 / §6)──

// LastSendMs 契约(go/shared/assetop/abandon.go 文件头)在本表上的逐条落点:
//  1. 插行写 created_ms —— lastSendMsOnInsert(经 assetOpInsertArgs,所有插行路径共用);
//  2. Claim 的 CAS 先于改 lease_until_ms 把旧租约折进来 —— sqlClaimAssetOp 第一项;
//  3. Reschedule 只在可能发过请求时推进到 now —— sqlRescheduleAssetOp 末项 + mayHaveSentFlag;
//  4. 毒行推迟(sqlPoisonAssetOp)与 ReleaseLease(sqlReleaseLeaseAssetOp)只清租约,不碰这一列;
//  5. 存量行(schemamigrate ADD COLUMN 后为 0)在 Claim 的同一项里懒初始化为 GREATEST(created_ms, updated_ms),不做单独回填。
// 终结类写法(Finalize / ResolveManually / Abandon)不碰这一列:行已终结,它此后只是审计证据。

// lastSendMsOnInsert 是插行时写进 last_send_ms 的值(契约第 1 条):插行即持租约,同步投递紧接着就可能发出,
// 所以不得小于 created_ms。生产调用方不填 LastSendMs,得到的就是 created_ms;测试夹具显式填了更大的值时原样保留。
func lastSendMsOnInsert(rec *pb.GuildAssetOpRecord) uint64 {
	return max(rec.GetLastSendMs(), rec.GetCreatedMs())
}

// 日对账的翻页规模与单页预算:每页至多 500 行、单页 2s。对账一天一次、只读;单页预算比普通读宽一档,
// 是因为它按主键扫、可能要跳过同一段主键里的终态行。
const (
	pendingAuditPageSize   = 500
	pendingAuditPageBudget = 2 * time.Second
)

// pendingByPlayerLimit 是 ListPendingByPlayer 的条数上限:本服务独占两条流(I6)× 每条流未决上限
// assetop.DefaultLimits.MaxPending(16,I5)= 32,与 assetop 一次唤醒的上限(maxWakeOpsPerPlayer)同值同源。
// 写成函数而不是常量:DefaultLimits 是变量,不另抄一个 16。
func pendingByPlayerLimit() int { return 2 * int(assetop.DefaultLimits.MaxPending) }

// ListPendingByPlayer 实现 assetop.PlayerPendingLister(落地唤醒,§5.3):该玩家 PENDING 行的 op_id,按创建时间升序,
// 至多 min(limit, 32) 条。非加锁读,走 idx_guild_asset_op_2 的 player_id 前缀;不看 next_attempt_ms 与租约。
// 玩家没有未决行时回 (nil, nil)。
func (s *GuildAssetStore) ListPendingByPlayer(ctx context.Context, playerID uint64, limit int) ([]uint64, error) {
	if playerID == 0 || limit <= 0 {
		return nil, nil
	}
	limit = min(limit, pendingByPlayerLimit())
	ctx, cancel := context.WithTimeout(ctx, storeReadBudget)
	defer cancel()
	ids, err := scanOpIDs(ctx, s.db, sqlListPendingByPlayer, playerID, PendingStatus(), limit)
	if err != nil {
		return nil, fmt.Errorf("list pending %s of player %d: %w", guildAssetOpTable, playerID, err)
	}
	return ids, nil
}

// CountPendingByClass 实现 assetop.PendingClassCounter(日对账,§6.2):按主键翻页非加锁读全部 PENDING 行,
// 逐行交给 assetop.PendingTally 分类累加 —— 分类口径只在 assetop.ClassifyPending 一处,这里不另写 SQL CASE。
// 不改任何行。ctx 结束或某一页读失败即返回错误(Loop 保持上一轮的 gauge)。
func (s *GuildAssetStore) CountPendingByClass(ctx context.Context, nowMs, abandonBeforeMs uint64) ([]assetop.ClassCount, error) {
	tally := assetop.NewPendingTally(nowMs, abandonBeforeMs)
	var after uint64
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("count pending %s by class: %w", guildAssetOpTable, err)
		}
		facts, lastOpID, err := s.pendingFactsPage(ctx, after)
		if err != nil {
			return nil, err
		}
		for _, f := range facts {
			tally.Add(f)
		}
		if len(facts) < pendingAuditPageSize {
			return tally.Counts(), nil
		}
		after = lastOpID
	}
}

// pendingFactsPage 读 op_id > after 的一页 PENDING 行的分类列,返回本页最后一行的 op_id(下一页的游标)。
func (s *GuildAssetStore) pendingFactsPage(ctx context.Context, after uint64) ([]assetop.PendingFacts, uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, pendingAuditPageBudget)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, sqlListPendingFactsPage, PendingStatus(), after, pendingAuditPageSize)
	if err != nil {
		return nil, 0, fmt.Errorf("list pending %s for audit: %w", guildAssetOpTable, err)
	}
	defer rows.Close()

	facts := make([]assetop.PendingFacts, 0, pendingAuditPageSize)
	lastOpID := after
	for rows.Next() {
		var opID, createdMs uint64
		var stream, attempts, outcome, lastReason uint32
		if err := rows.Scan(&opID, &stream, &createdMs, &attempts, &outcome, &lastReason); err != nil {
			return nil, 0, fmt.Errorf("scan pending %s for audit: %w", guildAssetOpTable, err)
		}
		facts = append(facts, assetop.PendingFacts{
			Stream:      assetpb.AssetOpStream(stream),
			CreatedMs:   createdMs,
			Attempts:    attempts,
			LastOutcome: assetpb.AssetOpOutcome(outcome),
			LastReason:  lastReason,
		})
		lastOpID = opID
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate pending %s for audit: %w", guildAssetOpTable, err)
	}
	return facts, lastOpID, nil
}

// ListAbandonCandidates 实现 assetop.Abandoner(§6.3):status = PENDING 且 created_ms < createdBeforeMs 且 op_id > afterOpID,
// 按 op_id 升序至多 limit 条主键。非加锁读,只给候选;创建时刻、位置、安全间隔、账本都由 Loop 持租约之后逐行复核。
// createdBeforeMs 为 0 表示没有候选(功能关闭或时钟太早),直接回空,不碰库。
func (s *GuildAssetStore) ListAbandonCandidates(ctx context.Context, createdBeforeMs, afterOpID uint64, limit int) ([]assetop.OpKey, error) {
	if createdBeforeMs == 0 || limit <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, storeReadBudget)
	defer cancel()
	keys, err := scanOpKeys(ctx, s.db, sqlListAbandonCandidates, PendingStatus(), createdBeforeMs, afterOpID, limit)
	if err != nil {
		return nil, fmt.Errorf("list abandon candidates %s: %w", guildAssetOpTable, err)
	}
	return keys, nil
}

// Abandon 实现 assetop.Abandoner(§6.3 条件 6):在**一个事务**里按业务锁序加锁 → 以 (op_id, PENDING, lease_token) 为条件
// 终结为 ABANDONED → RowsAffected == 1 才做对侧账。事务骨架、锁序、重试口径(WithTxRetry,1213 / 9007 / 1205)、
// 提交后的缓存失效与 OnFinalized 回调都与 Finalize 共用 terminate;对侧账经 refundsCounterparty 与 REJECTED / ABORTED 完全相同。
//
// CAS 落空(令牌对不上 = 租约在判定期间被别人接管,别人可能已经发出请求)或行已不存在(只会被清理删掉终态行)
// 一律回 assetop.ErrLeaseLost(%w 包一层,errors.Is 可判),绝不放弃。
// 不置 durable、不改 last_outcome / last_reason,见 sqlAbandonAssetOp。摘要 bump 由 OnFinalized(logic.OnAssetFinalized)负责,
// 这里不另加。
func (s *GuildAssetStore) Abandon(ctx context.Context, op assetop.Op, nowMs uint64) error {
	// 令牌 0 在本表表示"没有租约":拿它做条件会匹配一条从未被领取过的行,等于不持租约就放弃(fail-closed,碰库之前拒绝)。
	if op.LeaseToken == 0 {
		return fmt.Errorf("abandon %s %d: lease token is zero (lease not held)", guildAssetOpTable, op.OpID)
	}
	abandoned, err := s.terminate(ctx, op.Key(), assetop.StatusAbandoned, nowMs, "abandon", sqlAbandonAssetOp,
		int32(pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_ABANDONED), nowMs, nowMs,
		op.OpID, op.PlayerID, PendingStatus(), op.LeaseToken)
	if err != nil {
		return err
	}
	if !abandoned {
		return fmt.Errorf("guild asset op %d: abandon CAS missed: %w", op.OpID, assetop.ErrLeaseLost)
	}
	return nil
}

// ReleaseLease 实现 assetop.Abandoner:放弃判定"这一轮不放弃"之后归还租约,只清 lease_until_ms(写 updated_ms),
// 不动 attempts / next_attempt_ms / last_send_ms(契约第 4 条)。RowsAffected == 0 → assetop.ErrLeaseLost(行已被接管或已终结)。
//
// 一条语句,不先点锁,理由同 Claim。
// 不还会怎样(见 assetop.Abandoner.ReleaseLease):下一次 Claim 会把这段租约折进 last_send_ms,这一行晚一个安全间隔才能再判。
func (s *GuildAssetStore) ReleaseLease(ctx context.Context, op assetop.Op, nowMs uint64) error {
	if op.LeaseToken == 0 {
		return fmt.Errorf("release lease %s %d: lease token is zero (lease not held)", guildAssetOpTable, op.OpID)
	}
	ctx, cancel := context.WithTimeout(ctx, storeClaimBudget)
	defer cancel()
	result, err := s.db.ExecContext(ctx, sqlReleaseLeaseAssetOp, nowMs, op.OpID, op.PlayerID, PendingStatus(), op.LeaseToken)
	if err != nil {
		return fmt.Errorf("release lease %s %d: %w", guildAssetOpTable, op.OpID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("release lease %s %d: read rows affected: %w", guildAssetOpTable, op.OpID, err)
	}
	if affected == 0 {
		return fmt.Errorf("guild asset op %d: release lease missed: %w", op.OpID, assetop.ErrLeaseLost)
	}
	return nil
}

// ── assetopfix 用的读 ────────────────────────────────────────

// GetOp 按 op_id 读一整行。found=false = 行不存在。调用方(assetopfix)只有 op_id,所以先探出玩家号再按主键读。
func (s *GuildAssetStore) GetOp(ctx context.Context, opID uint64) (AssetOpRow, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, storeReadBudget)
	defer cancel()
	key, found, err := s.ownerOfOp(ctx, opID)
	if err != nil || !found {
		return AssetOpRow{}, found, err
	}
	rec, found, err := s.getRecord(ctx, key)
	if err != nil || !found {
		return AssetOpRow{}, found, err
	}
	return assetOpRowFrom(rec), true, nil
}

// ownerOfOp 给只带 op_id 的入口(人工终结、assetopfix 读行)凑出完整主键。found=false = 没有这个 op_id。
// 读到两行 = 同一个 op_id 出现在两个玩家名下,发号器不变量坏了:报错,不替调用方挑一行(见 sqlSelectAssetOpOwner)。
func (s *GuildAssetStore) ownerOfOp(ctx context.Context, opID uint64) (assetop.OpKey, bool, error) {
	owners, err := readIDColumn(ctx, s.db, sqlSelectAssetOpOwner, opID)
	if err != nil {
		return assetop.OpKey{}, false, fmt.Errorf("find owner of %s %d: %w", guildAssetOpTable, opID, err)
	}
	switch len(owners) {
	case 0:
		return assetop.OpKey{}, false, nil
	case 1:
		return assetop.OpKey{OpID: opID, PlayerID: owners[0]}, true, nil
	default:
		return assetop.OpKey{}, false, fmt.Errorf("%s %d belongs to more than one player (op_id is no longer unique)", guildAssetOpTable, opID)
	}
}

// ListStuck 列出创建时刻早于 createdBeforeMs 的未决行,按创建时刻升序,至多 limit 条。limit <= 0 返回空。
func (s *GuildAssetStore) ListStuck(ctx context.Context, createdBeforeMs uint64, limit int) ([]AssetOpRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, storeReadBudget)
	defer cancel()
	return queryAssetOpRows(ctx, s.db, "list stuck asset ops", sqlListStuckAssetOps, PendingStatus(), createdBeforeMs, limit)
}

func (s *GuildAssetStore) getRecord(ctx context.Context, key assetop.OpKey) (*pb.GuildAssetOpRecord, bool, error) {
	rec, err := scanAssetOpRecord(s.db.QueryRowContext(ctx, sqlSelectAssetOpByKey, key.OpID, key.PlayerID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("select %s %d: %w", guildAssetOpTable, key.OpID, err)
	}
	return rec, true, nil
}

// ── 清理(goroutine guild.asset_op_cleanup)─────────────────────

// CleanupConf 是清理任务的节律与保留期。
//
// TerminalRetention 同时是 B5d 回档检查"保留期可证明性"的下界(90 part2 §3 末行):
// 删掉的终态行回档检查就再也看不见,调小它之前先核对回档窗口。
// CounterRetention 短于 minCounterCleanupAge(8 天)时,清理按 8 天算(counterCleanupCutoffs,C5 补遗):只会多留,不会少留。
type CleanupConf struct {
	Interval          time.Duration
	TerminalRetention time.Duration
	CounterRetention  time.Duration
	// Owns 判本副本是否负责清理的某一片(缺口清单第 25 条第二批,设计 §11):片号 = player_id % 64,第 n 片的归属键是
	// workshard.ShardKey(CleanupWorkKind, n)。生产接重投循环那份成员表(svc.AssetPipeline.CleanupOwner);nil = 不分工,
	// 本副本清全部行(通道关着、没有成员表时就是这样,与分片前相同)。正确性不靠它:点删前仍有主键点锁与带原条件的复核。
	Owns func(key string) bool
}

// CleanupWorkKind 是终态清理按片分工的归属键前缀。与重投循环的 guild-assetop 分开:两类工作各自按最高随机权重哈希分,
// 同一片的重投与清理不必落在同一个副本上。写死成常量,不进配置。
const CleanupWorkKind = "guild-assetop-cleanup"

// cleanupShardColumn 是清理分片用的列:三张表(guild_asset_op、guild_client_request、guild_daily_counter)都有 player_id。
const cleanupShardColumn = "player_id"

// cleanupArgs 按占位符顺序拼候选读的实参:先 before(WHERE 里分片条件之前的那些),再片号,最后 LIMIT。
func cleanupArgs(owned workshard.Filter, before ...any) []any {
	args := append(append(make([]any, 0, len(before)+len(owned.Args())+1), before...), owned.Args()...)
	return append(args, cleanupBatchSize)
}

// RunCleanup 阻塞运行清理循环,ctx 取消即返回;调用方用 safego.Go("guild.asset_op_cleanup", …) 启动。
//
// 每个 stable 副本都跑,c.Owns 装配了时各清各的片(CleanupOnce);没装配时各副本清全部行:删除幂等,多副本同时跑无害。
// 随机初始延迟 [0, Interval) 只是把各副本错开,少抢同一批行锁。
// 每一轮各自 recover:单轮 panic 只丢那一轮,清理不会从此静默停摆。
// 活性(CleanupLive):起来时写一次;每一轮正常返回(成败都算)就写这一刻,panic 的一轮不写;ctx 结束、有意停止时删掉序列。
func (s *GuildAssetStore) RunCleanup(ctx context.Context, c CleanupConf) {
	if c.Interval <= 0 {
		logx.Errorf("[GuildAsset] Invalid cleanup interval (%v); cleanup task not started", c.Interval)
		return
	}
	CleanupLive.Mark(time.Now())
	timer := time.NewTimer(time.Duration(rand.Int64N(int64(c.Interval))))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			CleanupLive.Stop()
			return
		case <-timer.C:
		}
		CleanupLive.Round(CleanupPoint, func() {
			if err := s.CleanupOnce(ctx, time.Now(), c); err != nil && ctx.Err() == nil {
				logx.Errorf("[GuildAsset] Cleanup failed: %v", err)
			}
		})
		timer.Reset(c.Interval)
	}
}

// CleanupOnce 跑一轮清理(可测:时刻由调用方给)。四类(过期去重记录、终态指令、过期日键计数、过期周键计数)各自分批,
// 每批"普通读候选主键 → 逐行 RC 短事务{主键点锁 → 主键点删}"(见 sqlListCleanupTerminalOps 上方的说明与 execCleanupDelete)。
// 一类失败不影响其它类,错误合并返回;已删的行数照常计指标。
// 点删失败不在本轮重试:没删掉的行仍满足条件,下一轮(Interval 之后)自然再删,不丢任何东西。
//
// 去重记录与终态指令共用 TerminalRetention 的截止,并排在它之前删:指令按终结时刻判龄、终结不早于创建,
// 所以一笔指令可删时它的去重记录早已可删。批次上限或单行失败仍可能让少量去重记录比指令行晚一轮删,
// 那段时间里重发同一个键查到记录却查不到指令行 —— logic 按拒绝答复、不重新执行(economy_logic.go 的 clientRequestMismatch)。
// 去重记录与回档检查的清理水位无关,水位写不进也照删。
//
// 按片分工(c.Owns,缺口清单第 25 条第二批):三类候选读都只取本副本负责的片(player_id % 64),条件在 LIMIT 之前;
// 片的归属在本轮开头算一次,一轮里不变。清理水位仍由每个副本推进:它是只增的「这以下可能已删」,哪个副本先删都先写它,
// 分片不改变 write-ahead 的论证。某一片暂时没人清(成员表变化、登记着却没开清理的副本)只是终态行多留一轮,不影响正确性。
func (s *GuildAssetStore) CleanupOnce(ctx context.Context, now time.Time, c CleanupConf) error {
	if c.TerminalRetention <= 0 || c.CounterRetention <= 0 {
		return fmt.Errorf("guild asset cleanup: retention must be positive (terminal=%v counter=%v)",
			c.TerminalRetention, c.CounterRetention)
	}
	owned := workshard.SQLFilter(c.Owns, CleanupWorkKind, cleanupShardColumn)
	nowMs := uint64(now.UnixMilli())
	terminalMs := uint64(c.TerminalRetention / time.Millisecond)
	var opCutoffMs uint64
	if nowMs > terminalMs {
		opCutoffMs = nowMs - terminalMs
	}
	dayCutoff, weekCutoff := counterCleanupCutoffs(now, c.CounterRetention)

	var errs []error
	if opCutoffMs > 0 {
		errs = append(errs, s.cleanupInBatches(ctx, cleanupTableClientRequest, func(ctx context.Context) (int, int64, error) {
			return s.cleanupClientRequestsBatch(ctx, opCutoffMs, owned)
		}))
		// 先推进清理水位再删(write-ahead,理由见 asset_op_cleanup_watermark.go):回档检查靠水位知道"哪一段流水已经可能被删"。
		// 水位写不进就不删终态行 —— 多留一轮无害;删了却没记下,调大保留期之后那段流水会被误当成"可证明且没有分歧"。
		if err := s.advanceTerminalCleanupWatermark(ctx, opCutoffMs); err != nil {
			errs = append(errs, fmt.Errorf("cleanup %s skipped: %w", cleanupTableAssetOp, err))
		} else {
			errs = append(errs, s.cleanupInBatches(ctx, cleanupTableAssetOp, func(ctx context.Context) (int, int64, error) {
				return s.cleanupTerminalOpsBatch(ctx, opCutoffMs, owned)
			}))
		}
	}
	errs = append(errs,
		s.cleanupInBatches(ctx, cleanupTableCounter, func(ctx context.Context) (int, int64, error) {
			return s.cleanupCountersBatch(ctx, uint32(dayKeyFloor), dayCutoff, owned)
		}),
		s.cleanupInBatches(ctx, cleanupTableCounter, func(ctx context.Context) (int, int64, error) {
			return s.cleanupCountersBatch(ctx, uint32(weekKeyFloor), weekCutoff, owned)
		}))
	return errors.Join(errs...)
}

// counterCleanupCutoffs 返回本轮计数行清理的日键 / 周键截止(含):period_key 落在 [floor, cutoff] 的行会被删。
// 截止时刻取 now − max(retention, minCounterCleanupAge),保证上一周期的行在切周 / 切日后至少再留 24h,
// 不与在途预留的带上限 upsert 相遇(理由见 minCounterCleanupAge)。纯函数,切周边界由单测钉住。
func counterCleanupCutoffs(now time.Time, retention time.Duration) (dayCutoff, weekCutoff uint32) {
	cutoff := now.Add(-max(retention, minCounterCleanupAge))
	return gameday.DayKey(cutoff), gameday.WeekKey(cutoff)
}

// cleanupBatch 跑一批清理:候选至多 cleanupBatchSize 行,返回候选行数与实际删掉的行数。
// 出错时已删的行数仍如实返回(每行的点锁 + 点删是各自提交的短事务,删掉的就是删掉了)。
type cleanupBatch func(ctx context.Context) (candidates int, deleted int64, err error)

// cleanupInBatches 反复跑同一类的批,直到某批候选不足 cleanupBatchSize 行、达到 cleanupMaxBatches 批或 ctx 结束。
// 判"还有没有下一批"看候选数而不是删除数:复核落空(0 行)的候选说明那一行已不满足条件,下一次候选读不会再读到它,
// 按删除数判会在"候选满批、个别落空"时提前收工。
func (s *GuildAssetStore) cleanupInBatches(ctx context.Context, table string, batch cleanupBatch) error {
	for i := 0; i < cleanupMaxBatches; i++ {
		candidates, deleted, err := batch(ctx)
		if deleted > 0 {
			recordCleanupDeleted(table, deleted)
		}
		if err != nil {
			return fmt.Errorf("cleanup %s: %w", table, err)
		}
		if candidates < cleanupBatchSize {
			return nil
		}
		timer := time.NewTimer(cleanupBatchPause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

// cleanupTerminalOpsBatch:普通读至多 500 个保留期外的四种终态行的主键(op_id 升序,只取 owned 里的片),逐行短事务点锁 + 点删并复核条件。
func (s *GuildAssetStore) cleanupTerminalOpsBatch(ctx context.Context, cutoffMs uint64, owned workshard.Filter) (int, int64, error) {
	applied := int32(pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_APPLIED)
	rejected := int32(pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_REJECTED)
	aborted := int32(pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_ABORTED)
	abandoned := int32(pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_ABANDONED)

	readCtx, cancel := context.WithTimeout(ctx, storeReadBudget)
	keys, err := scanOpKeys(readCtx, s.db, sqlListCleanupTerminalOps.query(owned, s.partitioned),
		cleanupArgs(owned, applied, rejected, aborted, abandoned, cutoffMs)...)
	cancel()
	if err != nil {
		return 0, 0, fmt.Errorf("list terminal %s: %w", guildAssetOpTable, err)
	}
	var deleted int64
	for _, key := range keys {
		n, err := s.execCleanupDelete(ctx, sqlLockAssetOp, []any{key.OpID, key.PlayerID},
			sqlCleanupTerminalOp, key.OpID, key.PlayerID, applied, rejected, aborted, abandoned, cutoffMs)
		deleted += n
		if err != nil {
			return len(keys), deleted, fmt.Errorf("delete terminal %s %d: %w", guildAssetOpTable, key.OpID, err)
		}
	}
	return len(keys), deleted, nil
}

// clientRequestKey 是 guild_client_request 的完整主键。
type clientRequestKey struct{ PlayerID, ClientRequestID uint64 }

// cleanupClientRequestsBatch:普通读至多 500 个 created_ms 早于截止的去重记录主键(按创建时刻升序,只取 owned 里的片),
// 逐行短事务点锁 + 点删并复核。
func (s *GuildAssetStore) cleanupClientRequestsBatch(ctx context.Context, cutoffMs uint64, owned workshard.Filter) (int, int64, error) {
	keys, err := s.listCleanupClientRequests(ctx, cutoffMs, owned)
	if err != nil {
		return 0, 0, err
	}
	var deleted int64
	for _, k := range keys {
		n, err := s.execCleanupDelete(ctx, sqlLockCleanupClientRequest, []any{k.PlayerID, k.ClientRequestID},
			sqlCleanupClientRequest, k.PlayerID, k.ClientRequestID, cutoffMs)
		deleted += n
		if err != nil {
			return len(keys), deleted, fmt.Errorf("delete %s (player=%d client_request_id=%d): %w",
				guildClientRequestTable, k.PlayerID, k.ClientRequestID, err)
		}
	}
	return len(keys), deleted, nil
}

func (s *GuildAssetStore) listCleanupClientRequests(ctx context.Context, cutoffMs uint64, owned workshard.Filter) ([]clientRequestKey, error) {
	ctx, cancel := context.WithTimeout(ctx, storeReadBudget)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, sqlListCleanupClientRequests.query(owned, s.partitioned), cleanupArgs(owned, cutoffMs)...)
	if err != nil {
		return nil, fmt.Errorf("list expired %s: %w", guildClientRequestTable, err)
	}
	defer rows.Close()

	var keys []clientRequestKey
	for rows.Next() {
		var k clientRequestKey
		if err := rows.Scan(&k.PlayerID, &k.ClientRequestID); err != nil {
			return nil, fmt.Errorf("scan expired %s: %w", guildClientRequestTable, err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expired %s: %w", guildClientRequestTable, err)
	}
	return keys, nil
}

// counterKey 是 guild_daily_counter 的完整主键。
type counterKey struct {
	PlayerID         uint64
	Kind             int32
	RefID, PeriodKey uint32
}

// cleanupCountersBatch:普通读至多 500 个 period_key 落在 [floor, cutoff] 的计数行主键(主键升序),逐行短事务点锁 + 点删并复核范围。
//
// 前提:cutoff 来自 counterCleanupCutoffs,从不删到仍可能被在途预留 upsert 写的上一周期行。本短事务不持 seq 行守卫,
// 所以它在计数行上只会遇到退款(sqlRefundCounter,Point_Get,与 sqlLockCleanupCounter 同为 PRIMARY key → 行 key),同序排队;
// 直接传一个更新的 cutoff 进来就会与 upsert 同行相遇(TiDB 各持一半,C5 补遗),也会让被删周期的限购被在途预留绕过一次。
func (s *GuildAssetStore) cleanupCountersBatch(ctx context.Context, floor, cutoff uint32, owned workshard.Filter) (int, int64, error) {
	keys, err := s.listCleanupCounters(ctx, floor, cutoff, owned)
	if err != nil {
		return 0, 0, err
	}
	var deleted int64
	for _, k := range keys {
		n, err := s.execCleanupDelete(ctx, sqlLockCleanupCounter, []any{k.PlayerID, k.Kind, k.RefID, k.PeriodKey},
			sqlCleanupCounter, k.PlayerID, k.Kind, k.RefID, k.PeriodKey, floor, cutoff)
		deleted += n
		if err != nil {
			return len(keys), deleted, fmt.Errorf("delete daily counter (player=%d kind=%d ref=%d period=%d): %w",
				k.PlayerID, k.Kind, k.RefID, k.PeriodKey, err)
		}
	}
	return len(keys), deleted, nil
}

func (s *GuildAssetStore) listCleanupCounters(ctx context.Context, floor, cutoff uint32, owned workshard.Filter) ([]counterKey, error) {
	ctx, cancel := context.WithTimeout(ctx, storeReadBudget)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, sqlListCleanupCounters.query(owned, s.partitioned), cleanupArgs(owned, floor, cutoff)...)
	if err != nil {
		return nil, fmt.Errorf("list expired daily counters: %w", err)
	}
	defer rows.Close()

	var keys []counterKey
	for rows.Next() {
		var k counterKey
		if err := rows.Scan(&k.PlayerID, &k.Kind, &k.RefID, &k.PeriodKey); err != nil {
			return nil, fmt.Errorf("scan expired daily counter: %w", err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expired daily counters: %w", err)
	}
	return keys, nil
}

// execCleanupDelete 在一个 RC 短事务里删一行:先按完整主键点锁(lockQuery,不带复核条件),再跑带复核条件的主键点删(query),
// 返回删掉的行数(0 或 1)。
//
// 为什么进事务(死锁复核 C5,只在 TiDB 成环):TiDB 默认 pessimistic-auto-commit=false,自动提交的 DELETE 按乐观事务提交,
// prewrite 按 region 并行写行 key、PRIMARY key 与各索引 key(本表行 key 与索引 key 落在不同 region)。计数行清理若与
// 同一旧周期计数行的退款(sqlRefundCounter,悲观 Point_Get:先 PRIMARY key 后行 key)同时在途:退款先锁住 PRIMARY key,
// 清理 prewrite 行 key 成功、在 PRIMARY key 上撞到退款的悲观锁;退款再申请行 key 时撞到清理的乐观锁 —— 这种互等不在 TiKV
// 死锁检测器的等待图里,只能等 1s 锁超时或乐观锁 TTL 过期。前提在业务上可达:商店指令永不中止,背包满 / 离线可以一直 PENDING
// 超过计数保留期,之后被 scene 拒绝或经 assetopfix 终结时退的正是保留期外的旧周期计数行。
// 进了显式事务,两边都先走快路径点锁"PRIMARY key → 行 key",同序排队;MySQL 下锁集不变(聚簇记录 → 本行二级项),
// 只多 SET TRANSACTION / START TRANSACTION / 点锁 / COMMIT 几次往返。终态 op 行没有悲观写者(已证明),只是共用同一个 helper。
//
// 尝试次数为 1:点锁 / 点删失败的行下一轮再删(与之前"不在本轮重试"同一语义)。行已被别的副本删掉 → 点锁读不到 → 0 行。
// 超过 1 行只可能是 WHERE 写坏了(不再是完整主键等值):现在能整体回滚,返回错误。
func (s *GuildAssetStore) execCleanupDelete(ctx context.Context, lockQuery string, lockArgs []any, query string, args ...any) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupStmtBudget)
	defer cancel()
	var deleted int64
	err := assetop.WithTxRetry(ctx, s.db, 1, isRetryableBackground, func(tx *sql.Tx) error {
		deleted = 0 // 重试契约:结果只在成功返回前写到外层
		found, err := lockRowExists(ctx, tx, lockQuery, lockArgs...)
		if err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		if !found {
			return nil // 已被别的副本删掉
		}
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read rows affected: %w", err)
		}
		if n > 1 {
			return fmt.Errorf("point delete removed %d rows (WHERE is no longer a full primary-key match)", n)
		}
		deleted = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}
