package assetop

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"shared/authoritysql"
	"shared/drainproof"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"

	assetpb "proto/common/asset"
	componentpb "proto/common/component"

	"shared/safego"
	"shared/workshard"
)

// 重投循环(规格 §4.19 reconcile.go、§4.37「领取改两步、有界并发、毒行跳过」、§4.38)。
//
// 它只做三件事:把到期的待办行领出来、投一次、按结论决定终结还是重排。
// 业务副作用(帮会资金、帮贡、退款)全部在业务方的 Store.Finalize 事务里,本包不碰。

// 领取与轮询的固定节律。它们不是业务可调项,所以不放进 LoopConfig。
const (
	// pendingAgeInterval 是「最老未决行年龄」这个 Gauge 的刷新间隔;pendingAgeReadTimeout 是其中读一条流的期限。
	pendingAgeInterval    = 30 * time.Second
	pendingAgeReadTimeout = 10 * time.Second
	// auditRetryInterval:日对账这一轮没做成时过多久再试,不等满 AuditInterval —— 缺省一天一次,一次超时就让两组按类 gauge
	// 空着或旧上一整天。要短于告警 GaugeReadingStale 的 for(15 分钟):当选后第一轮失败、补一次就成的不该报。
	auditRetryInterval = 10 * time.Minute
	// auditMaxOverdue:过了该对账的时刻,再补做这么久(约六次)还没做成,就算读不到。
	auditMaxOverdue = time.Hour
	// maintenanceRoundTimeout 是一轮日对账或一轮自动放弃的总上限。
	maintenanceRoundTimeout = time.Minute
	// leaseHeadroom 是租约相对单行预算必须留出的余量:领到行之后才开始计时,
	// 处理最多花 OpBudget,再加上这点余量才不会出现「还在处理、租约已过期被别人抢走」。
	leaseHeadroom = 2 * time.Second
	// maxWorkers 是并发上限的上限,见 LoopConfig.Workers 的注释。
	maxWorkers = 64
	// settleBudget 是「结论已经定了、必须写回 outbox」那一步的独立预算。它从 OpBudget
	// 里切走(投递只拿得到 OpBudget-settleBudget),所以单行处理总时长仍 <= OpBudget,
	// leaseHeadroom 的推导不受影响。
	//
	// 为什么非切不可:同步路径的父 ctx 预算恰好就是 OpBudget(帮会同步捐献 2500ms)。
	// 投递一旦跑满预算,落库这一步拿到的必然是已经过期的 ctx —— 此时 scene 那边钱已经
	// 扣了,outbox 行却更新不了,下一轮重投又扣一遍。Finalize 的 CAS 只能保证对侧账不做
	// 第二遍,保不了 scene 不被再投一次。钱的路径按 AGENTS §11.3 取 fail-closed:
	// 宁可少给投递一点时间,也不能让「终局已定」这件事落不了盘。
	//
	// 700ms 的来历:够 Finalize / Reschedule 那一条 CAS(含 WithTxRetry 的两次尝试)落盘。
	//
	// **剩下的 1800ms 装不下最坏情况的投递,这是清醒的取舍,不是算漏了。** 完整路径不是
	// 「800ms + 三次 sleep 100/200/400」那 1500ms —— 每一轮重查除了 sleep,自己还要再发一次
	// RPC(各自上限 CallTimeout 800ms)。最坏是 800 +(100+800)+(200+800)+(400+800)= 3900ms。
	// 所以 1800ms 的实际含义是:**快路径三轮重查全过,慢路径约只容得下一轮**,之后 requery
	// 提前返回非 durable 结果,Decide 走 AwaitDurable、500ms 后重排。钱是安全的(结局没丢,
	// 只是这一轮没拿到 durable 确认),代价是上线后
	// assetop_requery_total{result="timeout"} 与 reschedule_total{reason="await_durable"}
	// 会比切预算之前高。调小 OpBudget 的调用方要自己核这笔账(validate 只保证它 > 本值)。
	settleBudget = 700 * time.Millisecond
)

// ErrPoisonRow 表示这一行的 payload 解不开(毒行)。
// Store 负责把它推迟到很久以后,循环跳过它继续下一行 —— 一行坏数据不该让整批停摆。
var ErrPoisonRow = errors.New("assetop: op payload undecodable")

// ErrLeaseLost 表示 Reschedule 的 CAS 落空(RowsAffected==0):租约在处理期间被另一个
// 副本接管,本次算出来的结果一个字也没写回去。它不是存储故障,循环不重试;但它必须有名字,
// 否则「我的结果被丢弃」在任何地方都看不见(契约见 Store.Reschedule)。
var ErrLeaseLost = errors.New("assetop: lease taken over by another replica")

// FreshAttemptLimit 是 ListDue 第一段「新行」的判据:attempts < FreshAttemptLimit。
// 防饿死的两段读为什么必须这么分,见 Store.ListDue 的契约。
//
// 它放在包里而不是 LoopConfig 里,是因为用它的是 Store 的 SQL,循环既不读也不传;
// 而且它不在运维契约 Y-06 的配置项里,没有「按服务调」这回事。写成常量,实现直接引用,
// 就不会出现「循环一份、实现另抄一份」的两份真相(DRY,AGENTS §11.2)。
const FreshAttemptLimit uint32 = 3

// Store 是业务 outbox 表在本包眼里的样子。实现在业务方(帮会 B5 / 聚宝斋 P2)。
//
// 为什么领取分两步:早先的写法是 `UPDATE … WHERE status AND next_attempt_ms ORDER BY LIMIT`,
// 它在 MySQL 可重复读下按范围加 next-key 锁,会和业务事务里 AllocateSeq 的 FOR UPDATE +
// 插入新行互相等待;被选为死锁牺牲者的往往是**用户请求**。改成「非加锁读一批 id + 主键 CAS
// 逐行领取」之后,重投循环任何时刻只锁一行。
type Store interface {
	// ListDue 非加锁一致性读,走 (status, next_attempt_ms) 索引,只回主键(OpKey:op_id 与 player_id,
	// 下面的示意 SQL 只写了 op_id;两列都在索引里,不回表)。
	// 它是**两段**读,不是一条 SQL(规格 X-03「新行防饿死」):
	//
	//   第一段 —— 新行,优先占名额:
	//     SELECT op_id FROM {op}
	//      WHERE status=<pending> AND next_attempt_ms<=? AND lease_until_ms<?
	//            AND attempts < FreshAttemptLimit
	//      ORDER BY next_attempt_ms LIMIT ?        -- LIMIT = limit
	//
	//   第二段 —— 老行,只补第一段没用完的缺口(第一段已取满就**不发**这条 SQL):
	//     SELECT op_id FROM {op}
	//      WHERE status=<pending> AND next_attempt_ms<=? AND lease_until_ms<?
	//            AND attempts >= FreshAttemptLimit
	//      ORDER BY next_attempt_ms LIMIT ?        -- LIMIT = limit - 第一段条数
	//
	// 两段都不加锁(理由见本接口开头),按 op_id 去重后合并返回,总条数 <= limit。
	// 返回顺序不承诺:Tick 会把这批 id 打散给 worker,谁先谁后由调度决定。
	//
	// 为什么不能只写一条 SQL:单条 `ORDER BY next_attempt_ms LIMIT ?` 按到期时刻排序,
	// 而长期失败的老行退避到顶也只有 MaxBackoff(60s),它们永远「早就到期」,永远排在最前。
	// 积压一旦超过 Batch,每一轮名额就全被同一批老行吃光,刚提交的新指令一次也轮不上 ——
	// 玩家看到的是捐献半天没动静,而 assetop_* 指标上「一直在处理」,几乎不可能联想到根因。
	// 分两段是给新行留一条独立通道:老行只能拿走新行没用完的名额。
	//
	// 为什么要去重:两段的 attempts 条件互斥,正常不重叠;但它们是两次独立的非锁读,中间
	// 可能有别的副本 Reschedule 把 attempts 从 2 推到 3,同一行就会两段都出现。重复 id
	// 不会导致重复投递(第二次 Claim 必然 RowsAffected==0),但会白占一个名额。
	//
	// 判据出处:90-consistency.md 的 X-03 裁决(「先按 attempts < 3 取一批、不足再取老行」)。
	// 两段的排序都带 op_id 做次级键,让同毫秒到期的行在各副本上顺序一致,少抢同一行。
	//
	// **反向代价,已知并接受**:名额是新行绝对优先,老行没有保底。新行持续满额时,
	// 那批「钱已经在 scene 侧动过」的重试行可以很久排不上号 —— 典型形状是 scene 故障恢复期:
	// 故障期间的行都攒到 attempts>=3 成了老行,而恢复后新提交的指令首投失败仍算新行。
	// 这条按 X-03 接受,靠 assetop_pending_oldest_age_seconds 告警兜底;真要改成保底
	// (例如第一段只占 3/4 名额),得先改 X-03,不能只改实现。
	ListDue(ctx context.Context, nowMs uint64, limit int) ([]OpKey, error)

	// Claim 单行主键 CAS 领取(autocommit),紧挨着处理前调用:
	//   UPDATE {op} SET last_send_ms=GREATEST(last_send_ms, lease_until_ms), lease_until_ms=?, lease_token=?
	//    WHERE op_id=? AND status=<pending> AND lease_until_ms<?
	// 按 player_id 分区的 {op} 表,这里和下面每一条按主键的语句都要再带 AND player_id=?(key.PlayerID / op.PlayerID),
	// 理由见 OpKey;示意 SQL 不逐条重复。
	// RowsAffected==0 → (Op{}, false, nil):行已被别的副本领走或已终结,跳过即可。
	// RowsAffected==1 → 回读整行并解 payload,同时填 Op.CreatedMs 与 Op.LastSendMs。
	// last_send_ms 那一项是自动放弃的安全依据,必须写在改 lease_until_ms **之前**(读到的是上一个租约),
	// 理由见 abandon.go 文件头「LastSendMs 契约」;不维护它的 Store 只是用不了自动放弃(fail-closed)。
	// 解码失败时 Store 自己把行推迟并返回 (Op{}, false, ErrPoisonRow):
	//   UPDATE {op} SET last_outcome=0, next_attempt_ms=<poisonUntilMs>, lease_until_ms=0
	//    WHERE op_id=? AND lease_token=?
	//
	// poisonUntilMs 是**算好的绝对时刻**(循环按自己的时钟算 now+LoopConfig.PoisonDelay),
	// 和 nowMs / leaseUntilMs 是同一套路:时间全由循环拿主意,Store 只负责把给的数字写下去。
	// 实现里**不要**另写一个「毒行推迟多久」的常量 —— 那样运维契约 Y-06 的 PoisonDelayMs
	// 改了也不会生效,而且两份值分叉时没有任何报错(DRY)。
	Claim(ctx context.Context, key OpKey, nowMs, leaseUntilMs, poisonUntilMs, token uint64) (Op, bool, error)

	// Finalize 在**一个事务**里(建议包 WithTxRetry)按业务锁序加锁 →
	//   UPDATE {op} SET status=?, durable=1, last_outcome=?, last_reason=?, updated_ms=?
	//    WHERE op_id=? AND status=<pending>
	// 只有 RowsAffected==1 才做对侧账(入资金 / 退帮贡),返回是否**本次**终结。
	// 这一条是「一次且仅一次」的最后一道闸:重复投递到这里会因为 status 已变而 0 行,
	// 对侧账自然不会做第二遍。
	Finalize(ctx context.Context, op Op, status Status, res Result, nowMs uint64) (bool, error)

	// Reschedule 推进下一次投递时刻:
	//   UPDATE {op} SET attempts=attempts+1, next_attempt_ms=?, lease_until_ms=0,
	//                   durable=?, last_outcome=?, last_reason=?, updated_ms=?,
	//                   last_send_ms=IF(?, GREATEST(last_send_ms, ?), last_send_ms)   -- (!res.Local, nowMs)
	//    WHERE op_id=? AND status=<pending> AND lease_token=?
	// 带回领取令牌是为了:租约已经被别人抢走时,自己这次的结果不该再写回去。
	// last_send_ms 只在本次确实发出过请求(res.Local 为假)时推进:本地合成的 NOT_HERE 没有发送,
	// 推进它会让停放中的离线行永远「刚发过」,自动放弃就永远不会发生(abandon.go「LastSendMs 契约」)。
	//
	// RowsAffected==1 → nil。
	// RowsAffected==0 → **必须**返回 ErrLeaseLost(可以 fmt.Errorf("%w: op_id=%d", …) 包一层,
	// 循环用 errors.Is 判)。0 行意味着租约在处理期间被另一个副本接管,本次的
	// next_attempt_ms / last_outcome / attempts 一个字都没落地。返回 nil 等于把
	// 「我的结果被丢弃」伪装成成功 —— AGENTS §11.3 不许静默降级;而租约被抢走通常意味着
	// Lease 配小了或某一行处理超时,是要查的。循环收到它记
	// assetop_reschedule_lost_total{stream},不记 store_errors,也不当作处理失败。
	//
	// last_reason 照传进来的 res.Reason 写即可,**不要**自行"改回最新原因":
	// 一旦它是 ReasonPartialApplied(27007),本包就不会再往里传别的值
	// (见 carryPartialReason),那个码是部分发放在 partial_seqs 环被挤掉之后的
	// 唯一证据,业务方各写各的会把它抹掉。
	Reschedule(ctx context.Context, op Op, nextAttemptMs uint64, res Result, nowMs uint64) error
}

// OwnedDueLister 是 Store 的**可选**能力:只列本副本负责的片里的到期行(缺口清单第 25 条,
// docs/design/assetop-redelivery-sharding-20261110.md)。绑了 Loop.BindWorkOwner 时 Tick 用它代替 ListDue。
//
// 契约与 ListDue 完全相同(两段读、只回主键、不加锁、按 op_id 去重、总条数 <= limit),只多一个条件:
// owned 用 AND 接进**两段** SQL 的 WHERE,放在 ORDER BY / LIMIT 之前,绑定参数按条件在语句里出现的位置接入
// (owned.SQL() / owned.Args())。条件由 Loop 按 player_id 生成(片号 = player_id % 64,见 dueShardColumn),
// 所以 {op} 表要有 player_id 列;实现不解释、不改写条件。零值 owned 不过滤,结果与 ListDue 相同,实现可以让 ListDue 委托它。
// {op} 表按 player_id 分区时,片号就是分区号:实现用 owned.From 把两段 SQL 的来源限定在本副本负责的分区里,
// 条件照留(TiDB 不从 MOD 条件裁剪分区,理由见 workshard.Filter.From)。
//
// 为什么条件必须在 LIMIT 之前:先 LIMIT 再在内存里过滤,队头被别的副本的片占满时本副本一行都拿不到;
// 写在 WHERE 里,各副本只看自己的片,一个副本积压的行占不住别的副本的名额。
//
// 不放进 Store 主接口(同 PlayerPendingLister 的理由):Store 的生产实现 guild、trade、mail、data_service 的回收都已实现它
// (mail 与回收是同日第二批),但测试替身与离线工具不需要分工,不该为此逐个补实现。没实现它的 Store 绑不上分工
// (BindWorkOwner 回错误),照旧扫全部行。
type OwnedDueLister interface {
	ListDueOwned(ctx context.Context, nowMs uint64, limit int, owned workshard.Filter) ([]OpKey, error)
}

// dueShardColumn 是到期扫描分片用的列:片号 = player_id % 64(workshard.SQLFilter 的 MOD(column, Shards))。
//
// 按玩家分而不按 op_id 分:同一玩家同一条流的指令按 seq 递增,按玩家分之后同一个玩家的未决行只归一个副本,
// 不会两个副本各推进一部分;落地唤醒(WakePlayer)也是按玩家处理的。player_id 是发号器发的打散值
// (AGENTS.md §7 不变量 1),取模足够均匀。写死在这里而不是让各 Store 自报:列名进 SQL,不能是外部输入。
const dueShardColumn = "player_id"

// Applier 是「把一条指令投给 scene」的能力。生产实现是 *Caller,单测注入假的。
type Applier interface {
	Do(ctx context.Context, rpc RPC, req *assetpb.AssetOpRequest) (Result, error)
}

// LedgerReader 读玩家**已落盘**的账本(player_store 的 kWallet 行)。实现是 DataServiceLedger。
// 玩家没有写权行时返回 (nil, nil)。
type LedgerReader interface {
	ReadPersistedLedger(ctx context.Context, playerID uint64) (*componentpb.PlayerAssetOpLedgerComp, error)
}

// SQLCommitLedgerReader 读 SQL 已提交的账本:没有写权行时返回 (nil, nil),调用方继续等;读失败返回 error。
// 在线 / 离线终结都只认这份账本,不认 scene 回包;Loop.Ledger 没实现它时 CheckWiring 拒启。DataServiceLedger 实现它。
type SQLCommitLedgerReader interface {
	ReadSQLCommittedLedger(ctx context.Context, playerID uint64) (*componentpb.PlayerAssetOpLedgerComp, error)
}

// PendingAgeScanRows 是 PendingAgeReader 一次最多看多少行 PENDING。
//
// 离线玩家的未决行会停放到 180 天才放弃,PENDING 行因此越攒越多,而这个指标每 30 秒问一次,不能每次都把它们读完。
// 只看 next_attempt_ms 最小的这些行:该重投却没人投的行一定排在最前,告警要抓的就是它们。
// PENDING 行不超过这个数时读数准确;超过时是下界(真正最老的那一行可能刚被推迟,排到了后面)。
const PendingAgeScanRows = 10_000

// PendingAgeReader 是 Store 的**可选**能力:报告某条流最老未决行的创建时刻。
// 实现了它,Loop 就会每 30s 刷新 assetop_pending_oldest_age_seconds(卡死行告警靠它)。
//
// 契约:先按 (status, next_attempt_ms) 索引取前 PendingAgeScanRows 行,再从里面挑这条流的:
//
//	SELECT MIN(created_ms) FROM (SELECT stream, created_ms FROM {op} WHERE status=<pending>
//	  ORDER BY next_attempt_ms, op_id LIMIT <PendingAgeScanRows>) AS head WHERE stream=?
//
// 两步不能合成一步:把 stream 条件放进里层,行少的那条流要扫过别的流的全部 PENDING 行才凑得满 LIMIT。
type PendingAgeReader interface {
	OldestPendingCreatedMs(ctx context.Context, stream assetpb.AssetOpStream) (uint64, bool, error)
}

// maxWakeOpsPerPlayer 是一次落地唤醒最多处理的行数。来历:每个服务独占两条流(I6),
// 每条流的未决行上限是 DefaultLimits.MaxPending = 16(I5),所以一个玩家在一个服务里最多 32 行未决。
// 超过只可能是守卫失效,多出来的照常等自己的 next_attempt_ms。
const maxWakeOpsPerPlayer = 32

// PlayerPendingLister 是 Store 的**可选**能力:列出某个玩家的 PENDING 行主键,供落地唤醒用
// (docs/design/landing-recovery-sync-digest.md §5.3)。
//
// 契约:
//   - 非加锁一致性读,只回 op_id,条数 <= limit(玩家号就是入参,Loop 自己拼成 OpKey);走按玩家的二级索引
//     (guild 为 idx_guild_asset_op_2,trade 为 idx_trade_asset_op_1);
//   - **不看** next_attempt_ms 与 lease_until_ms:唤醒本来就是要提前,租约由随后的 Claim CAS 判;
//   - 玩家没有 PENDING 行时回 (nil, nil),不是错误。
//
// 不放进 Store 主接口:那会逼两个实现同批改。没实现它的 Store,唤醒只是空操作。
type PlayerPendingLister interface {
	ListPendingByPlayer(ctx context.Context, playerID uint64, limit int) ([]uint64, error)
}

// ManualResolution 是一次人工终结的完整输入。
type ManualResolution struct {
	OpID uint64
	// Final 只能是四个终结状态之一。
	Final Status
	// Operator 操作人,≤64 字符;进日志与 resolved_by 列,便于事后追责。
	Operator string
	// Reason 人工判定依据,≤191 字符(与列宽一致)。
	Reason string
	// Snapshot 是判 applied 的实例扣出从玩家手里拿走的原件(CommittedEscrowOf),其余情况为 nil。业务库要把它和终局写在同一个事务里:
	// 没有原件,拿走的东西既交不出去也退不回来。
	Snapshot *assetpb.AssetSnapshot
}

// validate 是人工终结的入参校验,放在结构上而不是某一个调用者里:管理 RPC 和
// assetopfix CLI 都要在写库之前做同一套检查,分两份写迟早只改一边。
//
// 长度上限跟列宽一致 —— 超长会被 MySQL 静默截断,而截掉的正是事后追责要看的那几个字。
//
// StatusAbandoned 刻意不在白名单里:放弃只能由 AbandonOnce 在全部条件成立时自动产生(abandon.go)。
// 人工要判「没应用」只能选 Aborted,而且证据只能是已提交账本(JudgeManual 判出 rejected 或 never_applied);
// scene 流水里查不到 correlation_id 不算证据:提交之后发送可能失败,没流水不等于没应用。
func (r ManualResolution) validate() error {
	switch r.Final {
	case StatusApplied, StatusRejected, StatusAborted, StatusAppliedPartial:
	default:
		return fmt.Errorf("assetop: manual resolution status invalid (%s)", r.Final)
	}
	if r.Operator == "" || utf8.RuneCountInString(r.Operator) > 64 {
		return errors.New("assetop: manual resolution requires an operator of at most 64 characters")
	}
	if utf8.RuneCountInString(r.Reason) > 191 {
		return errors.New("assetop: manual resolution reason must not exceed 191 characters")
	}
	return nil
}

// ManualResolver 是业务方提供的人工终结通道(规格 §4.38)。
// 单事务:业务锁序加锁 → 改 status / resolved_by / resolve_reason,
// RowsAffected==1 才做对侧账(Applied 入账;Rejected / Aborted 退款;AppliedPartial 不动)。
//
// 入参(终局状态是否合法、操作人与理由的长度)由本包的 ResolveManually 在调用前校验,
// 实现不必也不该再写一遍;nowMs 由调用方的时钟给,实现不要自己取时间。
type ManualResolver interface {
	ResolveManually(ctx context.Context, r ManualResolution, nowMs uint64) (bool, error)
}

// LoopConfig 是重投循环的节律与预算。零值不可用,请从 DefaultLoopConfig 改。
type LoopConfig struct {
	// Interval 两次 Tick 之间的间隔。
	Interval time.Duration
	// Batch 一次 Tick 最多领多少行。
	Batch int
	// Workers 是**同时在途的资产 RPC 条数上限**,也是本配置里最不能随手调大的一项。
	//
	// 理由(docs/design/grpc-muduo-transport.md §15.6):scene 的 gRPC 服务端跑在节点 EventLoop 上,
	// 每条资产 RPC 都在逻辑帧所在的那条 loop 线程上同步执行(durable 探测、Redis 写都在这一次调用里),
	// 另见 docs/design/scene-node-threading-model.md。
	// 不设上限时,一次 Tick 的 100 行会同时压向同一个 scene 节点,在 loop 上逐条执行、挤占逻辑帧;
	// 被拖在后面的不只是资产请求,还有 scene_manager 的 CreateScene、match 的 PrepareBattle
	// —— 玩家会卡在进场和开战上,而根因在一个后台补偿循环里,极难联想。
	// scene 服务端自己的上限(每连接 256 条流、全节点在途 1024)只防过载,不替后台补偿限流,
	// 补偿并发必须远低于它们。
	// 第 4 批之前的理由是「每条在途请求占住 scene 一条 sync server poller 线程,上限默认 8」;
	// poller 与 GRPC_SERVER_MAX_POLLERS 已随第 4 批退役,数值 8 不变(Y-06 golden 不变)。
	//
	// 另外这是**每个服务副本**的上限:副本数 × Workers 才是 scene 看见的并发,
	// 扩副本时要连带复核。
	Workers int
	// Lease 领取租约时长。必须 >= OpBudget + leaseHeadroom。
	Lease time.Duration
	// OpBudget 单行的处理时间预算,**含落库**:投递(RPC + durable 重查)拿到的是
	// OpBudget-settleBudget,余下的 settleBudget 专留给「终局已定之后写回 outbox」,
	// 理由见 settleBudget。所以必须 > settleBudget,否则投递没有时间可用。
	OpBudget time.Duration
	// BaseBackoff 退避基数;帮会取 GuildRule.asset_op_retry_base_ms。
	BaseBackoff time.Duration
	// MaxBackoff 退避封顶,同时也是 Alert 分支的重排间隔。
	MaxBackoff time.Duration
	// AwaitDurableDelay 「结局有了但没落盘」时的短延迟。
	AwaitDurableDelay time.Duration
	// PoisonDelay 是 payload 解不开的毒行推迟多久再看。循环在 Claim 之前按它算出
	// poison_until_ms 一起传给 Store(见 Store.Claim),所以它是**活的**配置项,
	// 不是给实现抄的参考值:运维契约 Y-06 的 PoisonDelayMs 改了就会生效。
	//
	// 取一小时:足够运维看到 assetop_store_errors_total{op="decode"} 再介入,
	// 又不至于让一行坏数据永远消失。
	PoisonDelay time.Duration
	// LedgerReadMinAttempts 连续几次拿不到位置之后,才去读已落盘账本。
	// 设这个门槛是为了不给 data_service 增加无谓的读:刚离线的玩家很快会回来。
	LedgerReadMinAttempts uint32
	// Streams 是本服务独占的流(不变量 I6)。用于刷新最老未决行年龄与日对账的按类 gauge;留空则不刷。
	Streams []assetpb.AssetOpStream

	// 以下是落地恢复追加的配置(docs/design/landing-recovery-sync-digest.md §6)。
	// 全部允许零值 = 关闭,这样直接写 LoopConfig 字面量、还没接这批配置的调用方行为不变。

	// OfflineAfterAttempts 是进入离线停放档的已投递次数门槛(decide.go 的 OfflineParking)。
	// 0 = 关闭停放档。默认 5:刚下线、正在过图的玩家几分钟内就回来,前几次仍按普通退避。
	OfflineAfterAttempts uint32
	// OfflineBackoff 是停放档的间隔中值(±20% 抖动)。OfflineAfterAttempts > 0 时必须 >= MaxBackoff
	// (否则「停放」比普通退避还勤,等于没有),且 <= 24 小时(唤醒丢失时的最坏延迟上界)。
	OfflineBackoff time.Duration
	// AbandonAfter 是自动放弃的年龄门槛:PENDING 且 created_ms 早于 now − AbandonAfter 才是候选
	// (abandon.go)。0 = 关闭自动放弃;非 0 时不得小于 30 天 —— 放弃不可逆,门槛太短会把
	// 只是暂时不上线的玩家的东西作废。
	AbandonAfter time.Duration
	// AbandonSafetyGap 是放弃条件 4 的安全间隔:距该行最后一次**可能**的发送不足这么久就不放弃。
	// 自动放弃开启时必须 >= 10 分钟且 >= Lease,理由见 abandon.go「LastSendMs 契约」第 3 条。
	AbandonSafetyGap time.Duration
	// AbandonBatch 是一轮放弃最多处理多少行(候选分页大小),开启时取 [1, 1000]。
	AbandonBatch int
	// AbandonInterval 是 RunMaintenance 两轮放弃之间的间隔;自动放弃开启时必须为正。
	AbandonInterval time.Duration
	// AuditInterval 是 RunMaintenance 两轮日对账之间的间隔;0 = 不跑对账,负数非法。
	AuditInterval time.Duration
}

// DefaultLoopConfig 是规格 §4.37 的取值,加上落地恢复设计 §6 的取值。
func DefaultLoopConfig() LoopConfig {
	return LoopConfig{
		Interval:              2 * time.Second,
		Batch:                 100,
		Workers:               8,
		Lease:                 10 * time.Second,
		OpBudget:              2500 * time.Millisecond,
		BaseBackoff:           time.Second,
		MaxBackoff:            60 * time.Second,
		AwaitDurableDelay:     500 * time.Millisecond,
		PoisonDelay:           time.Hour,
		LedgerReadMinAttempts: 3,
		OfflineAfterAttempts:  5,
		OfflineBackoff:        30 * time.Minute,
		AbandonAfter:          180 * 24 * time.Hour,
		AbandonSafetyGap:      time.Hour,
		AbandonBatch:          200,
		AbandonInterval:       time.Hour,
		AuditInterval:         24 * time.Hour,
	}
}

// offlineParking 把停放档的两项配置交给纯函数(decide.go)。
func (c LoopConfig) offlineParking() OfflineParking {
	return OfflineParking{AfterAttempts: c.OfflineAfterAttempts, Backoff: c.OfflineBackoff}
}

func (c LoopConfig) validate() error {
	if c.Interval <= 0 {
		return fmt.Errorf("assetop: Interval must be positive (got %v)", c.Interval)
	}
	if c.Workers < 1 || c.Workers > maxWorkers {
		return fmt.Errorf("assetop: Workers must be in [1, %d] (got %d)", maxWorkers, c.Workers)
	}
	if c.Batch < c.Workers {
		return fmt.Errorf("assetop: Batch (%d) must not be less than Workers (%d)", c.Batch, c.Workers)
	}
	if c.OpBudget <= 0 {
		return fmt.Errorf("assetop: OpBudget must be positive (got %v)", c.OpBudget)
	}
	// 预算要同时装下投递和落库。只够落库(甚至更少)的预算意味着投递的 ctx 一诞生就过期,
	// 循环会空转重试而不报错 —— 这种配置必须在启动时就拒掉。
	if c.OpBudget <= settleBudget {
		return fmt.Errorf("assetop: OpBudget (%v) must exceed the settle reserve %v", c.OpBudget, settleBudget)
	}
	// 租约必须覆盖「处理耗时 + 余量」,否则一行还在处理中就被另一个副本领走,
	// 同一个 seq 会被两个副本同时投递 —— scene 侧虽然只读答复不会重办,
	// 但两边都会去写同一行 outbox,对侧账的幂等就只剩 Finalize 的 CAS 一道防线了。
	if c.OpBudget+leaseHeadroom > c.Lease {
		return fmt.Errorf("assetop: Lease (%v) must be >= OpBudget (%v) + %v", c.Lease, c.OpBudget, leaseHeadroom)
	}
	if c.BaseBackoff <= 0 || c.MaxBackoff < c.BaseBackoff {
		return fmt.Errorf("assetop: backoff range invalid (base=%v max=%v)", c.BaseBackoff, c.MaxBackoff)
	}
	if c.AwaitDurableDelay <= 0 {
		return fmt.Errorf("assetop: AwaitDurableDelay must be positive (got %v)", c.AwaitDurableDelay)
	}
	// 毒行延迟为 0 等于「立刻再来一次」:一行解不开的 payload 会被每一轮 Tick 重新领取、
	// 重新解码失败,白占名额还刷满 decode 计数。配成 0 多半是漏配,不是有意。
	if c.PoisonDelay <= 0 {
		return fmt.Errorf("assetop: PoisonDelay must be positive (got %v)", c.PoisonDelay)
	}
	// 停放档:只在开启时校验间隔,关闭时(OfflineAfterAttempts=0)OfflineBackoff 是多少都无所谓。
	if c.OfflineAfterAttempts > 0 {
		if c.OfflineBackoff < c.MaxBackoff {
			return fmt.Errorf("assetop: OfflineBackoff (%v) must not be less than MaxBackoff (%v): parking more often than normal backoff is no parking at all",
				c.OfflineBackoff, c.MaxBackoff)
		}
		if c.OfflineBackoff > maxOfflineBackoff {
			return fmt.Errorf("assetop: OfflineBackoff (%v) must not exceed %v: when a wake is lost the player waits this long", c.OfflineBackoff, maxOfflineBackoff)
		}
	}
	if c.AuditInterval < 0 {
		return fmt.Errorf("assetop: AuditInterval must not be negative (got %v; 0 disables the audit)", c.AuditInterval)
	}
	return c.validateAbandon()
}

// maxOfflineBackoff 是停放间隔的上限。毫秒 / 秒配错一个量级时,这道闸让服务起不来,
// 而不是让离线行一停就是几十天。
const maxOfflineBackoff = 24 * time.Hour

// Processed 是处理一行的结果,供同步路径(业务写 RPC 提交后立刻投一次)判断该回什么。
type Processed struct {
	Result    Result
	Finalized bool
	Status    Status
}

// Loop 是重投循环。构造后除下面几个可选字段外只读。
type Loop struct {
	// Relay 在 worker、唤醒与同步投递启动前由实际进程 owner 注入。
	Relay   *drainproof.Session
	cfg     LoopConfig
	store   Store
	applier Applier
	metrics *Metrics
	now     func() time.Time

	// Ledger 读已落盘账本:在线 / 离线终结靠它确认 SQL 已提交(要实现 SQLCommitLedgerReader),
	// 自动放弃也靠它(要实现 StoreLedgerReader)。在 Run / ProcessOne 之前设置,设置完调 CheckWiring;运行期间不允许修改。
	Ledger LedgerReader
	// Manual 可选:人工终结通道(规格 §4.38)。只服务于「进程里已经有 Loop」的调用方;
	// 不连 scene 的工具(assetopfix)直接用包级 ResolveManually,不要为它造一个假 Loop。
	Manual ManualResolver
	// Rand 可选:退避抖动的随机源,单测注入确定值。为 nil 时取中值,不抖动。
	Rand func() float64

	// slots 是本副本「同时在途的资产 RPC」的唯一预算,容量 = Workers:Tick 的 worker 与 WakePlayer
	// 都要先拿到一个名额才领行(LoopConfig.Workers 的理由对两者同样成立)。业务写 RPC 直接调
	// ProcessOne 的同步投递不经过它,与引入唤醒之前一致。
	slots chan struct{}

	// shards 是 Tick 到期扫描的按片分工(BindWorkOwner);零值 = 不分工,扫全部行。Run 之前写一次,之后只读。
	shards dueShards

	// pendingAgeEvery 是「最老未决行年龄」的刷新间隔,NewLoop 填 pendingAgeInterval;只有单测改短。Run 之前写,之后只读。
	pendingAgeEvery time.Duration

	// abandonMu 串行化 AbandonOnce,并保护 abandonCursor(下一轮从哪个 op_id 之后接着翻页)。
	abandonMu     sync.Mutex
	abandonCursor uint64
	// auditMu 串行化 AuditOnce 与 resetAuditGauges,并保护 auditExtra:上一轮报过的、不在
	// LoopConfig.Streams 里的 (流, 类别) 组合,本轮没再出现时要置 0(audit.go)。
	auditMu    sync.Mutex
	auditExtra map[pendingKey]struct{}
	// 「功能没装配齐、不运行」各只打一次 INFO,免得每一轮都刷一遍。
	auditOffOnce   sync.Once
	abandonOffOnce sync.Once
}

// NewLoop 校验配置并组装循环。校验失败就别启动服务:这些都是一眼能看出的配置错,
// 留到运行时才炸没有任何好处。
func NewLoop(cfg LoopConfig, store Store, applier Applier, m *Metrics, now func() time.Time) (*Loop, error) {
	if store == nil || applier == nil {
		return nil, errors.New("assetop: NewLoop missing store or applier")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	// 只有真会跑日对账的才登记:关着的、Store 数不了分类的登记了,GaugeReadingStale 会一直响。
	if _, countable := store.(PendingClassCounter); countable && cfg.AuditInterval > 0 {
		m.expectAudit(cfg.AuditInterval + auditMaxOverdue)
	}
	return &Loop{
		cfg:             cfg,
		store:           store,
		applier:         applier,
		metrics:         m,
		now:             now,
		slots:           make(chan struct{}, cfg.Workers),
		pendingAgeEvery: pendingAgeInterval,
	}, nil
}

// dueShards 是 BindWorkOwner 记下的分工:kind 是归属键前缀,owns 判本副本是否负责某个归属键,
// lister 是 Store 上实现了 OwnedDueLister 的那一面(绑定时已核过,Tick 不再做类型断言)。
type dueShards struct {
	kind   string
	owns   func(key string) bool
	lister OwnedDueLister
}

// BindWorkOwner 让 Tick 的到期扫描只读本副本负责的片(缺口清单第 25 条,docs/design/assetop-redelivery-sharding-20261110.md)。
//
// 片号 = player_id % 64,第 n 片的归属键是 workshard.ShardKey(kind, n)。kind 由装配方写死,与本服务别的分片工作不同名
// (trade 的成员表还给合同推进用);owns 判本副本是否负责某个归属键,生产是 workshard.Membership.Owns:
// 成员表为空时全部归本副本(保活优先),成员表不空而本副本不在其中时一片都不归。
//
// 只影响 Tick。同步投递(ProcessOne)、落地唤醒(WakePlayer)、对账与自动放弃(RunMaintenance)、最老未决年龄都不看归属:
// 唤醒在任一副本上处理某个玩家的全部未决行,与分片无关。正确性也不靠它:领取仍是 Claim 的租约 CAS,终结仍是 Finalize 的
// status CAS;成员表变化的几秒里某一片两个副本都扫、或暂时没人扫,结果都一样,只是空 CAS 多几次或晚一拍。
//
// 必须在 Run 之前调用(与 Ledger 等可选字段同一约束:Tick 读这些字段不加锁)。Store 没实现 OwnedDueLister、kind 为空
// 或 owns 为 nil 时回错误,装配方据此拒启:绑了分工却悄悄扫全部行,扩副本时看不出分工没生效。
func (l *Loop) BindWorkOwner(kind string, owns func(key string) bool) error {
	if kind == "" || owns == nil {
		return errors.New("assetop: BindWorkOwner needs a non-empty kind and a non-nil owns func")
	}
	lister, ok := l.store.(OwnedDueLister)
	if !ok {
		return fmt.Errorf("assetop: store %T does not implement OwnedDueLister, due rows cannot be sharded", l.store)
	}
	l.shards = dueShards{kind: kind, owns: owns, lister: lister}
	return nil
}

// CheckWiring 在可选字段(Ledger 等)挂好之后、Run / ProcessOne 之前调用:要求的依赖缺了就回错误,
// 装配方据此拒启。没有账本读取器时,每一笔终结都只能停在 AwaitDurable,
// 这种装配必须在启动时炸,不能留到运行期静默卡住(fence-inflight.md F6 (b))。
func (l *Loop) CheckWiring() error {
	if l.sqlLedger() == nil {
		return errors.New("assetop: Loop.Ledger implementing SQLCommitLedgerReader is not wired (check the DataServiceRpc config)")
	}
	return nil
}

// sqlLedger 返回能读 SQL 已提交账本的那份 Ledger;没挂或没实现时为 nil。
func (l *Loop) sqlLedger() SQLCommitLedgerReader {
	if l.Ledger == nil {
		return nil
	}
	reader, _ := l.Ledger.(SQLCommitLedgerReader)
	return reader
}

func (l *Loop) storeLedger() StoreLedgerReader {
	if l.Ledger == nil {
		return nil
	}
	reader, _ := l.Ledger.(StoreLedgerReader)
	return reader
}

func (l *Loop) nowMs() uint64 { return uint64(l.now().UnixMilli()) }

// Run 按 Interval 反复 Tick,直到 ctx 结束。调用方用 safego.Go 启动它。
//
// 每一轮各自 recover:某一轮炸掉只丢那一轮,循环继续 —— 一个补偿循环静默停摆
// 比单轮出错危险得多。
//
// 活性(assetop_loop_last_run_unixtime,缺口清单第 25 条第四批,docs/design/assetop-redelivery-sharding-20261110.md §14.3;
// 口径在 shared/looplive 的包注释):起来时写一次;每一轮 Tick 正常返回就写这一刻,读到期行失败的一轮也写(它另有
// assetop_store_errors_total{op="list"}),panic 的一轮不写;ctx 结束、有意停止时删掉序列。值停住 = 循环卡在某一轮里,
// 或每一轮都 panic;绑了按片分工时它名下的片没人扫,而 assetop_owned_shards 之和仍是 64。
//
// 「最老未决行年龄」这个指标另起一个 goroutine 刷新:积压多、库慢时它读得最久,同一个循环里做就会把重投也拖住,
// 而那正是最需要重投的时候。Run 返回之前等它退出。
func (l *Loop) Run(ctx context.Context) {
	ticker := time.NewTicker(l.cfg.Interval)
	defer ticker.Stop()
	live := l.metrics.loopLiveness()
	live.Mark(time.Now())

	var pendingAge sync.WaitGroup
	pendingAge.Add(1)
	safego.Go("assetop.pending_age", func() {
		defer pendingAge.Done()
		l.runPendingAge(ctx)
	})
	defer pendingAge.Wait()

	for {
		select {
		case <-ctx.Done():
			live.Stop()
			return
		case <-ticker.C:
			live.Round("assetop.reconcile_tick", func() { l.Tick(ctx) })
		}
	}
}

// RunMaintenance 按 AuditInterval 跑日对账(AuditOnce)、按 AbandonInterval 跑自动放弃(AbandonOnce),
// 直到 ctx 结束。调用方用 safego.Go 启动它。
//
// **开了自动放弃的只该在一个副本上跑**:装配方用 go/shared/leader 选主,当选时用领导权的 ctx 启动、卸任时取消
// (设计 §6.2)。多个副本同时跑不会出错 —— 对账只读,放弃靠 Claim CAS 与令牌互斥 —— 但按类 gauge
// 会有多份、候选扫描会重复。只对账、不放弃的(mail)不选主,stable 副本各跑一份:告警按 max 取,多几份读数不影响。
//
// 启动后先跑一轮对账:按类 gauge 不该在每次部署或换主之后空着 24 小时;没做成的一轮过 auditRetryInterval 再试,不等到明天。
// 放弃不立刻跑,等满一个间隔,免得领导权来回抖动时每次当选都扫一遍。退出时清空按类 gauge(理由见 Metrics.resetPendingClass)。
// 每一轮各自 recover,理由同 Run。
func (l *Loop) RunMaintenance(ctx context.Context) {
	defer l.resetAuditGauges()

	var auditTimer *time.Timer
	var auditC, abandonC <-chan time.Time
	if l.cfg.AuditInterval > 0 {
		auditTimer = time.NewTimer(l.auditRound(ctx))
		defer auditTimer.Stop()
		auditC = auditTimer.C
	}
	if l.cfg.AbandonAfter > 0 {
		ticker := time.NewTicker(l.cfg.AbandonInterval)
		defer ticker.Stop()
		abandonC = ticker.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-auditC:
			auditTimer.Reset(l.auditRound(ctx))
		case <-abandonC:
			safego.Run("assetop.abandon", func() { l.abandonRound(ctx) })
		}
	}
}

// auditRound 跑一轮日对账,返回隔多久跑下一轮:做成了等满 AuditInterval;没做成(查库失败、panic)先等 auditRetryInterval。
//
// 只读,和 refreshPendingAge 一样不走排空准入:读失败没有「结局不明的写」,不打 HOLD(打了就要重启进程才清得掉);
// 卸任或停服时随 ctx 立即中断,不让排空等它翻完整张表。
func (l *Loop) auditRound(ctx context.Context) time.Duration {
	done := false
	safego.Run("assetop.audit", func() {
		if ctx.Err() != nil {
			return
		}
		call, cancel := context.WithTimeout(ctx, maintenanceRoundTimeout)
		defer cancel()
		done = l.AuditOnce(call, l.nowMs()) == nil
	})
	if done {
		return l.cfg.AuditInterval
	}
	return min(l.cfg.AuditInterval, auditRetryInterval)
}

// Tick 领一批到期行并逐行处理,返回实际处理了多少行。
//
// 并发严格受 Workers 限制,原因见 LoopConfig.Workers。Tick 等所有 worker 结束才返回,
// 于是「同时在途的资产 RPC」在一个副本内恒 <= Workers,不会因为上一轮没跑完就叠加;
// 每个 worker 处理每一行前还要从 slots 拿名额,与同时进行的 WakePlayer 共用这份预算。
// 绑了按片分工(BindWorkOwner)时这一批只来自本副本负责的片,见 listDue。
func (l *Loop) Tick(ctx context.Context) int {
	ids, err := l.listDue(ctx, l.nowMs())
	if err != nil {
		l.metrics.incStoreError("list")
		logx.Errorf("[AssetOp] Failed to list due rows: %v", err)
		return 0
	}
	if len(ids) == 0 {
		return 0
	}

	queue := make(chan OpKey, len(ids))
	for _, id := range ids {
		queue <- id
	}
	close(queue)

	workers := l.cfg.Workers
	if workers > len(ids) {
		workers = len(ids)
	}
	var (
		processed atomic.Int64
		wg        sync.WaitGroup
	)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		safego.Go("assetop.reconcile_worker", func() {
			defer wg.Done()
			l.drain(ctx, queue, &processed)
		})
	}
	wg.Wait()
	return int(processed.Load())
}

// listDue 读 Tick 的一批到期行。没绑分工时扫全部行(ListDue)。绑了分工时只读本副本负责的片:条件在 SQL 的 LIMIT 之前,
// 本轮负责的片数报到 assetop_owned_shards。一片都不归本副本时条件恒假,照常发一次查询、读回空:
// 成员表随时会变,不在这里缓存「本副本没活」。
func (l *Loop) listDue(ctx context.Context, nowMs uint64) ([]OpKey, error) {
	if l.shards.lister == nil {
		return l.store.ListDue(ctx, nowMs, l.cfg.Batch)
	}
	owned := workshard.SQLFilter(l.shards.owns, l.shards.kind, dueShardColumn)
	l.metrics.setOwnedShards(ownedShardCount(l.shards.kind, l.shards.owns))
	return l.shards.lister.ListDueOwned(ctx, nowMs, l.cfg.Batch, owned)
}

// ownedShardCount 数本副本此刻负责几片,只给 assetop_owned_shards。它与 SQL 条件各问一遍 owns:
// 成员表恰好在两次之间变了,这一轮的 gauge 会差几片,下一轮就对上。
func ownedShardCount(kind string, owns func(key string) bool) int {
	n := 0
	for shard := 0; shard < workshard.Shards; shard++ {
		if owns(workshard.ShardKey(kind, shard)) {
			n++
		}
	}
	return n
}

// drain 是一条 worker 的主体:逐个领取并处理,直到队列空或 ctx 结束。
func (l *Loop) drain(ctx context.Context, queue <-chan OpKey, processed *atomic.Int64) {
	for key := range queue {
		if ctx.Err() != nil {
			return
		}
		if l.claimAndProcess(ctx, key) {
			processed.Add(1)
		}
	}
}

// claimAndProcess 是退避重投(Tick)与落地唤醒(WakePlayer)**共用**的单行路径:
// 拿并发名额 → Claim CAS → ProcessOne → 还名额。两个入口只在「这一批 op_id 从哪来」上不同,
// 领取与处理一个字都不分叉 —— 这正是唤醒不改变资产通道任何正确性论证的原因(设计 L-4)。
//
// 返回这一行是否被本副本领到并处理过。ProcessOne 出错也算处理过:单行失败只记不抛,
// 下一行照常处理,这一行靠 next_attempt_ms 再来。
//
// 拿到名额之后、领取之前再看一次剩余预算(rowBudgetLeft):等名额可能已经吃掉了大半预算,
// 此时领下来的行会被截在半路 —— 投递超时被记成传输失败、attempts+1 并按退避重排;或者 Claim 已提交、
// 调用方的 ctx 先到期,行带着租约却没人处理。不够一整个 OpBudget 就不领,行原样留给下一次。
// Tick 用的是没有截止时刻的 Run ctx,这一步对它只等于「ctx 还没结束」。
func (l *Loop) claimAndProcess(ctx context.Context, key OpKey) bool {
	if l.Relay != nil {
		finish, err := l.Relay.Enter()
		if err != nil {
			return false
		}
		defer finish()
		defer func() {
			if recovered := recover(); recovered != nil {
				l.Relay.Hold()
				panic(recovered)
			}
		}()
	}
	if !l.acquireSlot(ctx) {
		return false
	}
	defer l.releaseSlot()
	if !l.rowBudgetLeft(ctx) {
		return false
	}

	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.cfg.OpBudget)
	defer cancel()
	op, claimed := l.claim(work, key)
	if claimed != claimOK {
		return false
	}
	if _, err := l.processOne(work, op, time.Time{}); err != nil {
		l.holdUnlessFrozen(err)
		logx.Errorf("[AssetOp] Failed to process pending row op_id=%d stream=%d seq=%d: %v",
			op.OpID, op.Stream, op.Seq, err)
	}
	return true
}

// holdUnlessFrozen 把失败记成排空 HOLD。闸门冻结不算:搬库窗口里这笔确定没写,行还是 PENDING,窗口过了照常重投。
func (l *Loop) holdUnlessFrozen(err error) {
	if err != nil && l.Relay != nil && !authoritysql.IsWriterFrozen(err) {
		l.Relay.Hold()
	}
}

// acquireSlot 拿一个在途名额;ctx 先结束则返回 false。
func (l *Loop) acquireSlot(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	if l.slots == nil {
		// 只有绕过 NewLoop 造出来的 Loop 会走到这里;不设预算总比永远阻塞在 nil 通道上好。
		return true
	}
	select {
	case l.slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (l *Loop) releaseSlot() {
	if l.slots == nil {
		return
	}
	<-l.slots
}

// rowBudgetLeft 报告 ctx 剩下的时间还够不够**完整**处理一行(领取 + 投递 + 落库 <= OpBudget)。
// ctx 已结束时为假;没有截止时刻时只看是否结束。
//
// 用的是真实时钟(time.Until)而不是 l.now:ctx 的截止时刻本来就是按真实单调时钟设的,
// l.now 在单测里是一个固定时刻,拿它去减截止时刻毫无意义。
func (l *Loop) rowBudgetLeft(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) >= l.cfg.OpBudget
}

// WakePlayer 立即重投某个玩家的全部 PENDING 行,返回实际领到并处理的行数
// (docs/design/landing-recovery-sync-digest.md §5.3)。
//
// 它是落地唤醒(shared/assetopwake)的落点:scene 在玩家进场完成时发布唤醒,本副本抢到去重键后调它。
// 每一行走的都是与 Tick 相同的 claimAndProcess(Claim CAS + ProcessOne),所以:
//   - 不必改 next_attempt_ms 也能领:Claim 只看 status 与租约(Store.Claim 契约),
//     也就避开了 TiDB 下修改 idx_0 列之前必须先加锁的规则;
//   - 结局、重排、终结都与退避重投一致,唤醒没有任何新的状态迁移;玩家仍在加载、战斗或冻结时
//     scene 回 RETRY,行按原有退避重排(设计 L-4);
//   - 并发计入 Workers 预算(与 Tick 共用 slots),一波登录潮不会挤占 scene 的逻辑帧(EventLoop)。
//
// 逐行串行:一个玩家最多 32 行,串行只占一个名额,而且这些请求本来就都落在同一个 scene 节点上。
//
// ctx 是这次唤醒的总预算(assetopwake 默认给 10 秒),它**只决定要不要开始下一行**:剩余时间不够
// 一整个 OpBudget 就不再领取(rowBudgetLeft),已经开始的行总能在自己的 OpBudget 内走完,
// 不会被截在半路。没轮到的行照常等各自的 next_attempt_ms —— 停放中的行最多再等一个 OfflineBackoff。
// 总预算连一行都装不下(WakeTimeout 配得比 OpBudget 还小)时回错误:那样的唤醒永远领不到行,
// 不报出来就会静默退化成「从不唤醒」。
//
// Store 没实现 PlayerPendingLister 时回 (0, nil):唤醒是加速,不是正确性路径。
func (l *Loop) WakePlayer(ctx context.Context, playerID uint64) (int, error) {
	lister, ok := l.store.(PlayerPendingLister)
	if !ok || playerID == 0 {
		l.metrics.IncWake(WakeNone)
		return 0, nil
	}
	if ctx.Err() == nil && !l.rowBudgetLeft(ctx) {
		l.metrics.IncWake(WakeError)
		return 0, fmt.Errorf("assetop: wake budget is less than one OpBudget (%v), cannot claim a single row; check the wake timeout config player_id=%d",
			l.cfg.OpBudget, playerID)
	}
	ids, err := lister.ListPendingByPlayer(ctx, playerID, maxWakeOpsPerPlayer)
	if err != nil {
		l.metrics.incStoreError("wake_list")
		l.metrics.IncWake(WakeError)
		return 0, fmt.Errorf("assetop: list pending rows by player failed player_id=%d: %w", playerID, err)
	}
	if len(ids) > maxWakeOpsPerPlayer {
		ids = ids[:maxWakeOpsPerPlayer]
	}

	processed := 0
	for _, opID := range ids {
		// 预算只会越用越少:这一行开始不了,后面的也开始不了。
		if !l.rowBudgetLeft(ctx) {
			break
		}
		if l.claimAndProcess(ctx, OpKey{OpID: opID, PlayerID: playerID}) {
			processed++
		}
	}
	if processed > 0 {
		l.metrics.IncWake(WakeWoke)
	} else {
		l.metrics.IncWake(WakeNone)
	}
	return processed, nil
}

// claimResult 是领取一行的结果。自动放弃要区分「被别人领走」与「出错」,分别计数。
type claimResult uint8

const (
	// claimOK 领到了,租约在本副本手里。
	claimOK claimResult = iota
	// claimLost 没领到:被别的副本领走、已终结,或是毒行(Store 已推迟它)。
	claimLost
	// claimFailed 存储或令牌生成出错。
	claimFailed
)

// claim 领一行。返回值不是 claimOK 时这一行本轮不处理(被别人领走、已终结、毒行或出错)。
func (l *Loop) claim(ctx context.Context, key OpKey) (Op, claimResult) {
	token, err := newLeaseToken()
	if err != nil {
		l.metrics.incStoreError("claim")
		logx.Errorf("[AssetOp] Failed to generate lease token op_id=%d: %v", key.OpID, err)
		return Op{}, claimFailed
	}
	nowMs := l.nowMs()
	leaseUntilMs := nowMs + uint64(l.cfg.Lease/time.Millisecond)
	// 毒行推到什么时候由这里算:时刻、随机源、超时都归循环管,Store 只写给它的数字。
	poisonUntilMs := nowMs + uint64(l.cfg.PoisonDelay/time.Millisecond)

	op, claimed, err := l.store.Claim(ctx, key, nowMs, leaseUntilMs, poisonUntilMs, token)
	switch {
	case errors.Is(err, ErrPoisonRow):
		// 毒行:Store 已经把它推远了。这里只计数 + 报位置,人工去看。
		l.metrics.incClaim("poison")
		l.metrics.incStoreError("decode")
		logx.Errorf("[AssetOp] Could not decode pending row payload; postponed for manual handling op_id=%d", key.OpID)
		return Op{}, claimLost
	case err != nil:
		l.holdUnlessFrozen(err)
		l.metrics.incStoreError("claim")
		logx.Errorf("[AssetOp] Failed to claim pending row op_id=%d: %v", key.OpID, err)
		return Op{}, claimFailed
	case !claimed:
		l.metrics.incClaim("lost")
		return Op{}, claimLost
	}
	l.metrics.incClaim("claimed")
	return op, claimOK
}

// ProcessOne 处理一行:决定方向 → 投一次 → 按 Decide 分支落地。
//
// 业务写 RPC 在提交自己的事务之后可以**同步**调用它,让玩家当场看到结果;
// 那条路径的 ctx 预算是 2500ms(= OpBudget):投递分到 1800ms(CallTimeout 800ms +
// 重查 700ms 仍在内),落库另有 settleBudget 的 700ms,且不受父 ctx 过期/取消影响。
func (l *Loop) ProcessOne(ctx context.Context, op Op) (out Processed, resultErr error) {
	if err := ctx.Err(); err != nil {
		return Processed{}, err
	}
	if l.Relay != nil {
		finish, err := l.Relay.Enter()
		if err != nil {
			return Processed{}, err
		}
		defer finish()
		defer func() {
			if recovered := recover(); recovered != nil {
				l.Relay.Hold()
				panic(recovered)
			}
			l.holdUnlessFrozen(resultErr)
		}()
	}
	// 同步调用方的绝对截止只约束投递与取证，不恢复父取消传播。
	// 已准入工作和终局写回仍使用各自独立的有界预算。
	callerApplyDeadline, _ := ctx.Deadline()
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.cfg.OpBudget)
	defer cancel()
	return l.processOne(work, op, callerApplyDeadline)
}

func (l *Loop) processOne(ctx context.Context, op Op, callerApplyDeadline time.Time) (Processed, error) {
	nowMs := l.nowMs()

	rpc, ok := l.rpcFor(op, nowMs)
	if !ok {
		// 流号非法 = 坏行。绝不猜方向:猜错就是把扣钱发成发钱。
		l.metrics.incUnknown(op.Stream)
		logx.Errorf("[AssetOp] Invalid stream id in pending row; cannot determine delivery direction op_id=%d stream=%d seq=%d",
			op.OpID, op.Stream, op.Seq)
		return l.reschedule(ctx, op, l.alertNextMs(nowMs), Result{}, nowMs, "alert")
	}

	// 投递只拿 OpBudget 的一部分,剩下的 settleBudget 是留给落库的,不能让 RPC 吃掉。
	// 已领行的后台路径传零值；同步路径还须守住调用方已确定的绝对投递截止。
	applyDeadline := time.Now().Add(l.cfg.OpBudget - settleBudget)
	if !callerApplyDeadline.IsZero() && callerApplyDeadline.Before(applyDeadline) {
		applyDeadline = callerApplyDeadline
	}
	applyCtx, cancel := context.WithDeadline(ctx, applyDeadline)
	defer cancel()
	res, err := l.applier.Do(applyCtx, rpc, op.Request())

	// 没发出去(玩家不在线)且已经试过几次:去读已落盘账本,已见的结局可以直接终结。
	// 它走 applyCtx 而不是父 ctx:读账本同样是「定结论」的一步,不该去啃落库的预留;
	// 而且 res.Local 意味着 Do 没发出任何网络请求,投递预算几乎没动过,够它读一次。
	if err == nil && res.Local {
		res = l.tryPersistedLedger(applyCtx, op, res)
	}
	// 终结前一律核对已提交账本:scene 回包只给结局,结局有没有提交只认账本。
	if err == nil && !res.SQLCommitted && isSceneTerminal(res.Outcome) {
		res, err = l.verifySQLCommit(applyCtx, op, res)
	}

	switch Decide(res, err) {
	case ActionFinalize:
		return l.finalize(ctx, op, rpc, res, nowMs)
	case ActionAwaitDurable:
		if l.Relay != nil {
			l.Relay.Hold()
		}
		return l.reschedule(ctx, op, l.awaitDurableNextMs(op, nowMs), res, nowMs, "await_durable")
	case ActionRetry:
		// 长期拿不到位置的行降到停放档(设计 §6.1),重排原因单列 offline,便于看停放了多少。
		park := l.cfg.offlineParking()
		next := NextRetryMs(nowMs, op.Attempts, res, l.cfg.BaseBackoff, l.cfg.MaxBackoff, park, l.Rand)
		reason := "retry"
		if park.Parks(res, op.Attempts) {
			reason = "offline"
		}
		if err != nil {
			l.holdUnlessFrozen(err)
			return l.rescheduleTransportFailure(ctx, op, next, res, nowMs)
		}
		return l.reschedule(ctx, op, next, res, nowMs, reason)
	default: // ActionAlert
		if l.Relay != nil {
			l.Relay.Hold()
		}
		if errors.Is(err, ErrOutcomeFlip) {
			// 翻转已由 Caller 计过 assetop_outcome_flip_total,这里只留日志证据。
			logx.Errorf("[AssetOp] Outcome changed; not finalizing op_id=%d stream=%d seq=%d: %v",
				op.OpID, op.Stream, op.Seq, err)
		} else {
			l.metrics.incUnknown(op.Stream)
			logx.Errorf("[AssetOp] Scene returned UNKNOWN; not finalizing op_id=%d stream=%d seq=%d epoch=%d reason=%d",
				op.OpID, op.Stream, op.Seq, op.StreamEpoch, res.Reason)
		}
		return l.reschedule(ctx, op, l.alertNextMs(nowMs), res, nowMs, "alert")
	}
}

// awaitDurableNextMs 是「结局有了,落盘证据还没有」的下一次投递时刻。第一次隔 AwaitDurableDelay 就回来看:多半只差一次存盘。
// 上一次也停在这里就不是慢半拍了 —— 收据被挤出账本、账本一直读不到 —— 改走普通退避,封顶 MaxBackoff:
// 原来每 500ms 重排一次、没有封顶,一行证明不了的指令一天要投给 scene 十七万次,占着批次也压着 scene 的 loop。
func (l *Loop) awaitDurableNextMs(op Op, nowMs uint64) uint64 {
	if isSceneTerminal(op.LastOutcome) {
		return NextAttemptMs(nowMs, op.Attempts, l.cfg.BaseBackoff, l.cfg.MaxBackoff, l.Rand)
	}
	return nowMs + uint64(l.cfg.AwaitDurableDelay/time.Millisecond)
}

// verifySQLCommit 将 scene 的结局与已提交账本核对。
// durable=false 的 scene 回包也可能已在随后提交，反之 scene 回包绝不能单独使跨服务对侧入账。
// 拿不到证据(读失败、缺证据、证据未见本笔)一律按未落盘返回,由 Decide 走 AwaitDurable 重排,不终结。
func (l *Loop) verifySQLCommit(ctx context.Context, op Op, res Result) (Result, error) {
	res.Durable = false
	res.Snapshot = nil // 在线回包不是已提交的托管原件证明。
	if ctx.Err() != nil {
		return res, nil
	}
	reader := l.sqlLedger()
	if reader == nil {
		// CheckWiring 本应在启动时拦下;走到这里说明装配方漏调了它。不静默:每笔都计数并打 ERROR。
		l.metrics.incLedgerRead("unwired")
		logx.Errorf("[AssetOp] No SQL commit ledger reader attached; operation stays pending op_id=%d stream=%d seq=%d",
			op.OpID, op.Stream, op.Seq)
		return res, nil
	}
	ledger, err := reader.ReadSQLCommittedLedger(ctx, op.PlayerID)
	if err != nil {
		l.metrics.incLedgerRead("error")
		l.metrics.incStoreError("ledger_read")
		logx.Errorf("[AssetOp] Failed to read asset SQL commit evidence; operation stays pending op_id=%d: %v", op.OpID, err)
		return res, nil
	}
	if ledger == nil {
		l.metrics.incLedgerRead("absent")
		return res, nil
	}
	outcome, partial, reason := ClassifyPersisted(ledger, op.Stream, op.StreamEpoch, op.Seq)
	if !isSceneTerminal(outcome) {
		l.metrics.incLedgerRead("unseen")
		return res, nil
	}
	proved := resultWithReceipt(ledger, op, Result{Outcome: outcome, Reason: reason, Durable: true, SQLCommitted: true, Partial: partial})
	if !proved.Terminal() {
		l.metrics.incLedgerRead("unseen")
		return proved, nil
	}
	if outcome != res.Outcome {
		return res, ErrOutcomeFlip
	}
	proved.Partial = proved.Partial || res.Partial
	if proved.Reason == 0 {
		proved.Reason = res.Reason
	}
	return proved, nil
}

func resultWithReceipt(ledger *componentpb.PlayerAssetOpLedgerComp, op Op, res Result) Result {
	res.Snapshot = nil
	receipt := matchingReceipt(ledger, op)
	if receipt == nil {
		return Result{Outcome: assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN}
	}
	if op.Stream == assetpb.AssetOpStream_ASSET_OP_STREAM_GM_RECALL {
		// 回收扣到多少只有收据明细说得清,没有明细就不能终结:不按请求金额记账。
		if res.Outcome == assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_APPLIED {
			if _, ok := RecallLineOf(op, receipt.GetSnapshot()); !ok {
				return Result{Outcome: assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN}
			}
			res.Snapshot = proto.Clone(receipt.GetSnapshot()).(*assetpb.AssetSnapshot)
		}
		return res
	}
	if res.Outcome == assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_APPLIED && escrowsInstances(op) {
		if !receiptSnapshotMatches(op, receipt.GetSnapshot()) {
			return Result{Outcome: assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN}
		}
		res.Snapshot = proto.Clone(receipt.GetSnapshot()).(*assetpb.AssetSnapshot)
	} else if snapshotHasInstances(receipt.GetSnapshot()) {
		return Result{Outcome: assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN}
	}
	return res
}

// RecallLineOf 取回收收据的明细,并核它和原请求对得上:恰好一条,资产和数量都是请求里的,requested = taken + debt + shortfall。
// 对不上回 false,调用方不得终结。
func RecallLineOf(op Op, snapshot *assetpb.AssetSnapshot) (*assetpb.AssetRecallLine, bool) {
	if snapshot == nil || len(snapshot.GetRecallLines()) != 1 || snapshotHasInstances(snapshot) {
		return nil, false
	}
	line := snapshot.GetRecallLines()[0]
	requested := line.GetRequested()
	if line.GetTaken() > requested || line.GetDebt() > requested-line.GetTaken() ||
		line.GetShortfall() != requested-line.GetTaken()-line.GetDebt() {
		return nil, false
	}
	bundle := op.Bundle
	switch {
	case len(bundle.GetCurrencies()) == 1 && len(bundle.GetItems()) == 0:
		currency := bundle.GetCurrencies()[0]
		if line.GetConfigId() != 0 || line.GetCurrencyType() != currency.GetCurrencyType() || requested != currency.GetAmount() {
			return nil, false
		}
	case len(bundle.GetItems()) == 1 && len(bundle.GetCurrencies()) == 0:
		item := bundle.GetItems()[0]
		if line.GetConfigId() != item.GetConfigId() || requested != uint64(item.GetCount()) || line.GetDebt() != 0 {
			return nil, false
		}
	default:
		return nil, false
	}
	return line, true
}

// escrowsInstances:本笔是实例扣出(按道具 guid 或宝宝 id 扣出已有实例)。
func escrowsInstances(op Op) bool {
	return len(op.Bundle.GetItemUuids()) > 0 || op.Bundle.GetPetId() != 0
}

func receiptSnapshotMatches(op Op, snapshot *assetpb.AssetSnapshot) bool {
	if op.Stream != assetpb.AssetOpStream_ASSET_OP_STREAM_TRADE_DEBIT || snapshot == nil ||
		len(snapshot.GetItems()) != len(op.Bundle.GetItemUuids()) ||
		(snapshot.GetPet() != nil) != (op.Bundle.GetPetId() != 0) {
		return false
	}
	identities := make(map[uint64]bool, len(op.Bundle.GetItemUuids()))
	for _, id := range op.Bundle.GetItemUuids() {
		identities[id] = true
	}
	for _, item := range snapshot.GetItems() {
		if item == nil || item.GetItemUuid() == 0 || !identities[item.GetItemUuid()] || len(item.GetInstanceProto()) == 0 {
			return false
		}
		delete(identities, item.GetItemUuid())
	}
	return len(identities) == 0 && (snapshot.GetPet() == nil || snapshot.GetPet().GetPetId() == op.Bundle.GetPetId() && len(snapshot.GetPet().GetInstanceProto()) > 0)
}

// rpcFor 决定这次发哪个方法:过了业务截止时间就改发中止,否则按流的方向发。
func (l *Loop) rpcFor(op Op, nowMs uint64) (RPC, bool) {
	if op.DeadlineMs != 0 && nowMs >= op.DeadlineMs {
		return RPCAbort, true
	}
	return ApplyRPCOf(op.Stream)
}

func (l *Loop) alertNextMs(nowMs uint64) uint64 {
	return nowMs + uint64(l.cfg.MaxBackoff/time.Millisecond)
}

// settleContext 给「结论已定、必须写回 outbox」的那一步一段**不继承取消**的预算。
//
// 为什么要和父 ctx 脱钩:同步路径的父 ctx 预算就是 OpBudget,投递跑满之后它已经过期;
// 此时 scene 那边钱已经动了,再拿一个死 ctx 去写库必然失败 —— 终局只留在内存里,行还是
// PENDING,下一轮重投等于再投一次(Finalize 的 CAS 只保证不做第二遍对侧账,保不了
// scene 不被再投一次)。所以落库这一步宁可多花 settleBudget 也要写下去。
//
// 代价是关停时每一行最多多等 settleBudget,所以 WithoutCancel 之后必须自带超时:
// 少了这个超时,一个卡住的库就能把 Tick 和整个服务的关停永远钉在那里。
// WithoutCancel 只丢弃取消与截止,ctx 上的值(日志/追踪关联)仍然带着。
func settleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), settleBudget)
}

// finalize 终结一行。状态算不出来时**不写库**:那说明 Decide 与 FinalStatus 之间有 bug,
// 按坏行告警比按 Pending 写进 status 列安全得多。
func (l *Loop) finalize(ctx context.Context, op Op, rpc RPC, res Result, nowMs uint64) (Processed, error) {
	status := FinalStatus(rpc, res, op)
	if status == StatusPending {
		l.metrics.incUnknown(op.Stream)
		logx.Errorf("[AssetOp] Finalization branch could not determine final state (bug) op_id=%d stream=%d seq=%d outcome=%d",
			op.OpID, op.Stream, op.Seq, res.Outcome)
		return l.reschedule(ctx, op, l.alertNextMs(nowMs), res, nowMs, "alert")
	}

	settle, cancel := settleContext(ctx)
	defer cancel()
	finalized, err := l.store.Finalize(settle, op, status, res, nowMs)
	if err != nil {
		l.metrics.incStoreError("finalize")
		return Processed{Result: res}, fmt.Errorf("assetop: finalize failed op_id=%d: %w", op.OpID, err)
	}
	if finalized {
		l.metrics.incFinalize(op.Stream, status)
		if status == StatusAppliedPartial {
			// 部分发放不做对侧账,必须留下人工补偿线索(规格 §4.33)。
			logx.Errorf("[AssetOp] Partial grant finalized without updating counterpart ledger; manual compensation required op_id=%d stream=%d seq=%d corr=%d",
				op.OpID, op.Stream, op.Seq, op.CorrelationID)
		}
	}
	return Processed{Result: res, Finalized: finalized, Status: status}, nil
}

// reschedule 推进下一次投递时刻。
//
// 写库前过一道 carryPartialReason:last_reason 对 27007 必须是粘性的。
// 返回给调用方的仍是**本次真实答复**(同步路径要按它告诉玩家发生了什么),
// 被改的只有落到 outbox 行上的那一份。
//
// 它和 finalize 一样走 settleContext:重排本身不丢钱(行还在,租约到期后会被重领),
// 但父 ctx 一过期就连 attempts 都推不动,那一行会在原地被反复领取反复投递 —— 同一个
// seq 多投一次的代价由 scene 的只读答复兜着,不该靠它兜。
func (l *Loop) reschedule(ctx context.Context, op Op, nextAttemptMs uint64, res Result, nowMs uint64, reason string) (Processed, error) {
	settle, cancel := settleContext(ctx)
	defer cancel()
	if err := l.store.Reschedule(settle, op, nextAttemptMs, carryPartialReason(op, res), nowMs); err != nil {
		if errors.Is(err, ErrLeaseLost) {
			// 租约被别的副本接管:本次结果没写进去,但那一行已经有人管,既不是故障也无需重试。
			// 只有计数看得见它,所以一定要计(AGENTS §11.3 不许静默降级)。
			l.metrics.incRescheduleLost(op.Stream)
			logx.Infof("[AssetOp] Lease taken over; reschedule not applied op_id=%d stream=%d seq=%d: %v",
				op.OpID, op.Stream, op.Seq, err)
			return Processed{Result: res}, nil
		}
		l.metrics.incStoreError("reschedule")
		return Processed{Result: res}, fmt.Errorf("assetop: reschedule failed op_id=%d: %w", op.OpID, err)
	}
	l.metrics.incReschedule(op.Stream, reason)
	return Processed{Result: res}, nil
}

// rescheduleTransportFailure 重排一次「没拿到 scene 任何答复」的投递(传输失败、超时、定位出错)。
//
// 落库的那一份结局写 RETRY(原因码 0),而不是 Caller 回的零值 Result(结局 UNKNOWN):
// last_outcome = UNKNOWN 在列上专指「scene 回了 UNKNOWN / 坏流号 / 毒行」这类要人看的行 ——
// 日对账按它归 alert 类(ClassifyPending),assetopfix 按它判「反复 UNKNOWN」。传输失败若也写 UNKNOWN,
// 对账那一刻 scene 短暂不可达就会让 alert 类误报一整天(gauge 24 小时才刷新一次),assetopfix 也会把
// 「scene 可能已应用、只是回包丢了」的行当成可人工终结的候选。RETRY 的语义正是「结局未定、稍后再投」。
//
// 只改落库的那一份:返回给同步路径的仍是本次真实结果(零值),与以前一致。
// 其余列照常:durable=0;last_reason 仍经 carryPartialReason(27007 粘性不变);
// last_send_ms 照常推进(Result.Local 为假,按「可能发过」保守处理,见 abandon.go「LastSendMs 契约」)。
// 实时信号不受影响:RPC 调用失败仍计 assetop_rpc_total{outcome="error"}(Caller.invoke);
// 一直投不出去的行会在 online_retry 类里变老,由该类的最老年龄告警兜住。
//
// 这时列上的 RETRY + 原因码 0 与 scene 的「物品 guid 号段余量不足」(asset_op_system.cpp 回 RETRY、
// 原因 0)分不开;两者都是「稍后再投」,分类与 assetopfix 的判定对它们一致,不需要分开。
func (l *Loop) rescheduleTransportFailure(ctx context.Context, op Op, nextAttemptMs uint64, res Result, nowMs uint64) (Processed, error) {
	stored := Result{Outcome: assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_RETRY}
	processed, err := l.reschedule(ctx, op, nextAttemptMs, stored, nowMs, "retry")
	processed.Result = res
	return processed, err
}

// carryPartialReason 让 outbox 行上的 last_reason 对「曾见部分发放」保持粘性。
//
// 规格 §4.33 把 op.LastReason 当成 partial_seqs 环被挤掉之后**唯一**的部分发放证据,
// 但它给的机制(Reschedule 写 res.Reason)粘不住:传输失败(caller.go 返回 Result{})、
// 本地 NOT_HERE、坏流号重排(ProcessOne 传 Result{})带的 Reason 都是 0,玩家下线一次
// 或过一次图就能把 27007 抹平;之后 scene 若恰好不再回 partial,FinalStatus 两个分支
// 都取不到证据,这一行会被当成 StatusApplied 终结并做**全额**对侧账。
//
// 代价是这一行之后不再记录更新的拒绝/重试原因(背包满之类)。那只是展示信息,日志与
// assetop_rpc_total 里都还在;而抹掉 27007 造成的半额入账不可逆 —— 按 AGENTS §11.3,
// 玩家资产路径取 fail-closed 的那一侧。
//
// 只作用于 Reschedule:Finalize 那一侧的 FinalStatus 直接读 op.LastReason,状态列不会
// 因为 res.Reason 是 0 而判错,没必要再去动那条路径上的 reason(动了反而会把
// 「Abort 且 reason==0 → StatusAborted」这条判定带偏)。
func carryPartialReason(op Op, res Result) Result {
	if op.LastReason == ReasonPartialApplied && res.Reason != ReasonPartialApplied {
		res.Reason = ReasonPartialApplied
	}
	return res
}

// tryPersistedLedger 在玩家长期不在线时,从已落盘账本里把结局读回来。
//
// 为什么安全:读的是已经落盘的那份数据,而已记账的结局永不改变(不变量 I2),
// 所以玩家在不在线都不影响结论,读到的结局天然就是 durable 的。
// 读不到结局的行**不**在 Go 侧自行判中止(不变量 I7):scene 没记账就无法保证
// 这个 seq 将来不会被一个晚到的请求应用。
func (l *Loop) tryPersistedLedger(ctx context.Context, op Op, res Result) Result {
	reader := l.sqlLedger()
	if reader == nil || op.Attempts < l.cfg.LedgerReadMinAttempts {
		return res
	}

	ledger, err := reader.ReadSQLCommittedLedger(ctx, op.PlayerID)
	if err != nil {
		l.metrics.incLedgerRead("error")
		l.metrics.incStoreError("ledger_read")
		logx.Errorf("[AssetOp] Failed to read persisted ledger op_id=%d: %v", op.OpID, err)
		return res
	}
	if ledger == nil {
		l.metrics.incLedgerRead("absent")
		return res
	}

	outcome, partial, reason := ClassifyPersisted(ledger, op.Stream, op.StreamEpoch, op.Seq)
	if !isSceneTerminal(outcome) {
		l.metrics.incLedgerRead("unseen")
		return res
	}
	proved := resultWithReceipt(ledger, op, Result{Outcome: outcome, Reason: reason, Durable: true, SQLCommitted: true, Partial: partial})
	if !proved.Terminal() {
		l.metrics.incLedgerRead("unseen")
		return proved
	}
	l.metrics.incLedgerRead("finalized")
	logx.Infof("[AssetOp] Persisted outcome read offline; finalization possible op_id=%d stream=%d seq=%d outcome=%s partial=%t",
		op.OpID, op.Stream, op.Seq, outcomeLabel(outcome), partial)
	return proved
}

// runPendingAge 每 pendingAgeEvery 刷新一次「最老未决行年龄」,直到 ctx 结束。每一轮各自 recover,理由同 Run。
func (l *Loop) runPendingAge(ctx context.Context) {
	ticker := time.NewTicker(l.pendingAgeEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			safego.Run("assetop.pending_age", func() { l.refreshPendingAge(ctx) })
		}
	}
}

// refreshPendingAge 刷新「最老未决行年龄」。Store 没实现 PendingAgeReader,
// 或没声明本服务独占哪些流时,静默跳过(这是可选可观测性,不是正确性路径)。
// 每条流各有自己的期限,一条读超时不耽误另一条。
func (l *Loop) refreshPendingAge(ctx context.Context) {
	reader, ok := l.store.(PendingAgeReader)
	if !ok || len(l.cfg.Streams) == 0 {
		return
	}
	nowMs := l.nowMs()
	for _, stream := range l.cfg.Streams {
		call, cancel := context.WithTimeout(ctx, pendingAgeReadTimeout)
		createdMs, found, err := reader.OldestPendingCreatedMs(call, stream)
		cancel()
		if err != nil {
			l.metrics.incStoreError("pending_age")
			logx.Errorf("[AssetOp] Failed to read oldest unresolved row stream=%d: %v", stream, err)
			continue
		}
		if !found {
			l.metrics.setPendingOldestAge(stream, 0)
			continue
		}
		age := 0.0
		if nowMs > createdMs {
			age = float64(nowMs-createdMs) / 1000
		}
		l.metrics.setPendingOldestAge(stream, age)
	}
}

// ResolveManually 走人工终结通道。它不查证据、不猜结论:调用方(管理 RPC / assetopfix
// CLI)已经按已提交账本判定过(JudgeManual,manual_evidence.go;流水只是线索),
// 终结用的 resolver 也应带读证据时的见证(QuietWitness),这里只负责校验 + 落库 + 留痕 + 计数。
//
// 为什么是包级函数而不是 Loop 的方法:D4 拍板的 assetopfix CLI 只连库,不连 scene,
// 给不出 Applier,也没有循环节律可言。挂在 Loop 上就等于逼它先造一个假 Applier 和一份
// 能过 validate 的假 LoopConfig,才能改一行数据 —— 那两样东西一旦被造出来,下一个人
// 很容易拿它去真的跑循环。人工终结真正需要的只有 ManualResolver 和一个时钟。
//
// resolver 为 nil 时报错而不是当无事发生:调用方以为自己终结了一行、实际什么也没做,
// 是钱路径上最坏的一种「成功」。
//
// m 可为 nil(不接指标,CLI 就是这样);now 为 nil 时取 time.Now。
//
// 人工终结会让 next_seq 与 scene 的 max_seq 拉开距离,累计超过 WindowBits − MaxSpan − 1(127)之后新 seq 会被
// 判 kJumpTooFar —— 那是 fail-closed 的预期行为,按运维手册抬纪元即可。
func ResolveManually(ctx context.Context, resolver ManualResolver, r ManualResolution, m *Metrics, now func() time.Time) (bool, error) {
	if resolver == nil {
		return false, errors.New("assetop: manual resolver not configured")
	}
	if err := r.validate(); err != nil {
		return false, err
	}
	if now == nil {
		now = time.Now
	}

	resolved, err := resolver.ResolveManually(ctx, r, uint64(now().UnixMilli()))
	if err != nil {
		m.incStoreError("manual_resolve")
		return false, fmt.Errorf("assetop: manual resolution failed op_id=%d: %w", r.OpID, err)
	}
	if resolved {
		m.incManualResolve(r.Final)
		logx.Infof("[AssetOp] manual op_id=%d final=%s operator=%q reason=%q",
			r.OpID, r.Final, r.Operator, r.Reason)
	}
	return resolved, nil
}

// ResolveManually 是包级同名函数的薄委托:服务进程里 Loop 已经拿着人工通道、指标和时钟,
// 管理 RPC 不必再传一遍。行为与包级函数完全一致。
func (l *Loop) ResolveManually(ctx context.Context, r ManualResolution) (bool, error) {
	return ResolveManually(ctx, l.Manual, r, l.metrics, l.now)
}

// newLeaseToken 生成一次领取的令牌。
//
// 用 crypto/rand 而不是 math/rand:令牌是「这次领取是不是我」的唯一凭据,
// 可预测的令牌意味着两个副本可能撞上同一个值,Reschedule 的 CAS 就形同虚设。
// 最低位置 1 保证非零 —— 0 在表里表示「没有租约」。
func newLeaseToken() (uint64, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0, fmt.Errorf("assetop: read random bytes for lease token failed: %w", err)
	}
	return binary.LittleEndian.Uint64(buf[:]) | 1, nil
}

// abandonRound 跑一轮自动放弃。它要写库,所以与重投共用同一道排空准入,已开始的一轮不随卸任中断。
// 写失败由各写点自己打 HOLD(claim、commitAbandon、finalizeSeen、releaseAbandonLease);panic 时不知道写到哪一步,也打。
func (l *Loop) abandonRound(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if l.Relay != nil {
		finish, err := l.Relay.Enter()
		if err != nil {
			return
		}
		defer finish()
		defer func() {
			if recovered := recover(); recovered != nil {
				l.Relay.Hold()
				panic(recovered)
			}
		}()
	}
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), maintenanceRoundTimeout)
	defer cancel()
	// 只有列候选失败才回错误:那是只读,AbandonOnce 已计数并记日志,等下一轮。
	_, _ = l.AbandonOnce(work, l.nowMs())
}
