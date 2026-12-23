// Package metrics 是 player_inbox 的 Prometheus 指标(docs/design/player-inbox-service.md §9.4)。
//
// 前缀统一 player_inbox_;label 只用有限枚举(type / domain / fence / path / result / reason),
// **绝不用 player_id**(AGENTS §9:高基数会爆),player_id 只进日志。
//
// 计数器每个副本各报一份;扫描型 gauge 只由领导者产出(避免多副本重复上报被放大),
// 告警与看板一律用 max() 聚合。领导权丢失时 ResetScanGauges 把本副本的 gauge 归零,
// 免得卸任副本的旧值在 max() 里一直顶着。
//
// 指标对象在包初始化时建好,单测里没调 Register 也能正常 Inc;只有 Register 把它们挂进默认注册表。
package metrics

import (
	"database/sql"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/zeromicro/go-zero/core/logx"
)

const namespace = "player_inbox"

var (
	enqueueTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "enqueue_total",
		Help: "Enqueue attempts by message type and result (created|duplicate|conflict|full|disabled|unknown_type|invalid|payload_too_large|payload_invalid|text_too_long|out_of_window|player_not_found|role_removed|error).",
	}, []string{"type", "result"})

	fetchTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "fetch_total",
		Help: "FetchItems calls by domain, fence verdict and path (fast = unlocked snapshot read, locked = stream row FOR UPDATE).",
	}, []string{"domain", "fence", "path"})

	ackTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "ack_total",
		Help: "AckItems per-decision results by domain (finalized|finalized_settled_unknown|already_same|conflict|unknown_seq|not_delivered|skip_not_requested|mismatch) or the fence verdict when the whole request was rejected.",
	}, []string{"domain", "result"})

	voidTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "void_total",
		Help: "Admin VoidItem by domain, reason and path (direct = never delivered → VOIDED, directive = VOID directive attached, already = directive already attached, force = delivered row finalized VOIDED after the persisted-ledger proof).",
	}, []string{"domain", "reason", "path"})

	notifyTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "notify_total",
		Help: "Online notify attempts by result. Settled (notify_due cleared): sent|offline|awaiting_placement|no_node " +
			"(no_node = location has neither node nor epoch; left to the landing fetch). " +
			"Retried with backoff: error|empty_uuid|nodes_unsynced|node_ambiguous|node_missing " +
			"(node_missing = location node not in the synced scene node mirror, e.g. an etcd lease flap; " +
			"settled by the resend loop once the notify has been pending for an hour).",
	}, []string{"result"})

	giftRefundRelayTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "gift_refund_relay_total",
		Help: "Friend gift refunds relayed from the refund outbox (player_inbox_gift_refund) into the sender's inbox, by result. " +
			"Row deleted: delivered|duplicate|sender_removed|conflict (conflict = the sender inbox holds a different refund under the " +
			"same gift id; defect, check by hand). Row kept: reissued (issue time left the 7-day window and the sender inbox has no " +
			"receipt; re-issued now) | role_unverified|full|error (retried with backoff) | rejected (unexpected business code such as " +
			"the refund type not enabled; retried, ERROR logged).",
	}, []string{"result"})

	giftRevokeRelayTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "gift_revoke_relay_total",
		Help: "Friend gift revokes processed from the gift ledger (player_inbox_gift_ledger) after a payment reversal, by result. " +
			"Settled: delivered|duplicate (revoke entered the recipient's inbox) | not_needed (the credit was rejected or voided and " +
			"already refunded) | recipient_removed | credit_missing|credit_unknown|conflict (moved to manual handling; critical). " +
			"Kept and retried with backoff: waiting_credit (the credit is still pending) | reissued (issue time left the 7-day window " +
			"with no receipt; re-issued now) | role_unverified|full|error | rejected (unexpected business code such as the revoke " +
			"type not enabled; ERROR logged).",
	}, []string{"result"})

	giftItemRejectedBySceneTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "gift_item_rejected_by_scene_total",
		Help: "Friend gift refund and revoke items that the consuming scene finalized as REJECTED, by message type " +
			"(cosmetic_gift_refund = the diamonds never reached the sender, cosmetic_gift_revoke = the cosmetic was not taken back). " +
			"Nothing retries them. Critical.",
	}, []string{"type"})

	cursorAheadTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace, Name: "cursor_ahead_total",
		Help: "Fetch saw consumer ledger watermark >= stream next_seq (inbox DB restored); next_seq was raised. Critical.",
	})

	fenceRegressedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace, Name: "fence_regressed_total",
		Help: "STALE verdicts classified as owner_epoch counter regression in core Redis. Critical: run epoch-raise, never reset the fence.",
	})

	epochAheadTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace, Name: "epoch_ahead_total",
		Help: "Requests whose owner_epoch exceeded the core Redis value (defect or forgery). Critical.",
	})

	// reconcileInconsistentRows 取代了原来的 reconcile_mismatch_total 计数器(评审 L11):同一处不一致只要还在
	// 24h 窗口里,每轮都会再被发现一次,累加进计数器会让 critical 告警挂满约 25 小时。它是「当前」读数。
	// 2026-11-06 起每个 stable 副本只对账自己负责的分片(internal/shardowner),读数 = 本副本负责的各分片最近一次
	// 对账读数之和(inbox.reconcileTally,评审 R1):截断的轮次只覆盖一部分分片,没读到的分片沿用上次读数,
	// 所以不一致的行不会因为它的分片本轮没轮到就从 gauge 里消失;分片改归别的副本时,本副本把它的读数清掉。
	reconcileInconsistentRows = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "reconcile_inconsistent_rows",
		Help: "Consumer-finalized rows in the reconcile window whose outcome the persisted ledger does not hold " +
			"(beyond the watermark, missing from the recent ring, or a different item/outcome at that seq): " +
			"sum over the shards this replica owns of each shard's latest reading (truncated rounds keep the readings " +
			"of shards they did not reach; partially checked shards never go down). Per replica; any replica above 0 " +
			"is a finding, so alert on max() > 0. A level, not an event count. Critical.",
	})

	// reconcileOwnedShards 是本副本此刻负责对账的分片数。全部 stable 副本加起来应为 64;成员表短暂不一致时会多或少几片。
	reconcileOwnedShards = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "reconcile_owned_shards",
		Help: "Reconcile shards (of 64) owned by this replica under rendezvous hashing over the stable replicas " +
			"registered in etcd. Summed over replicas it should be 64; canary replicas own none.",
	})

	reconcileTruncatedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace, Name: "reconcile_truncated_total",
		Help: "Reconcile rounds that did not cover the whole window (a shard hit the per-shard row limit or the round hit " +
			"the player limit); the ERROR log says where it stopped and how many shards were left.",
	})

	reconcileRoundsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "reconcile_rounds_total",
		Help: "Reconcile rounds by result (ok|error|timeout), leader-only. Rounds cancelled by losing leadership or shutdown are not counted.",
	}, []string{"result"})

	reconcileReadTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "reconcile_ledger_read_total",
		Help: "Reconcile ledger reads by result (found|absent|error|invalid); absent = unknown, not alerted; " +
			"invalid = structurally broken ledger, cannot be used as evidence.",
	}, []string{"result"})

	// fetchScannedRows 是设计 §4.2 量级假设的触发指标:锁路径的 PENDING 扫描走「主键范围 + state 过滤」,
	// 数的是数据库实际走过的行(含被过滤掉的终态行),不是返回的条数(返回最多 17 条,数它永远触发不了加索引)。
	fetchScannedRows = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: namespace, Name: "fetch_scanned_rows",
		Help:    "Item rows walked by the locked Fetch PENDING scan (primary-key range up to the last row read, terminal rows included); sustained values in the hundreds mean the (shard,player_id,domain,state,seq) index is due.",
		Buckets: []float64{0, 1, 2, 4, 8, 17, 32, 64, 128, 256, 512, 1024},
	})

	// 已投递未确认的告警口径(delivered_unacked / delivered_unacked_oldest_seconds / max_delivery_count)只算最后一次投递
	// 在最近 24 小时内的行(评审 M4):GM 处置后紧接着封号踢下线,实体销毁时 ackQueue 跟着丢,这一行就永远已投递未确认;
	// 玩家不再上线,它会把告警永久顶住、掩盖之后真正的卡住。更早的行只进 info 级的 delivered_unacked_stale。
	deliveredUnacked = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "delivered_unacked",
		Help: "PENDING items delivered at least once whose last delivery is within the last 24h (leader-only scan; aggregate with max()). " +
			"Older ones are counted in delivered_unacked_stale.",
	})
	deliveredUnackedStale = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "delivered_unacked_stale",
		Help: "PENDING items delivered at least once whose last delivery is older than 24h (leader-only scan; info only, not alerted): " +
			"typically the owner was kicked right after the delivery and never came back, so the ack queue died with the entity. " +
			"Counted among the rows open_items counts.",
	})
	deliveredUnackedOldestSeconds = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "delivered_unacked_oldest_seconds",
		Help: "Age since last delivery of the oldest delivered-but-unacked item among those delivered within the last 24h " +
			"(leader-only; the real 'stuck' signal).",
	})
	openItems = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "open_items",
		Help: "PENDING items (leader-only scan; info dashboard only, offline players never drain). " +
			"Each shard counts at most its 1000 longest-idle rows, so a large value is a lower bound.",
	})
	oldestOpenAgeSeconds = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "oldest_open_age_seconds",
		Help: "Age of the oldest PENDING item among the rows open_items counts (leader-only scan; info dashboard only).",
	})
	maxDeliveryCount = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "max_delivery_count",
		Help: "Highest delivery_count among PENDING items last delivered within the last 24h (leader-only; >= 5 suggests a poison message).",
	})
	// 补发失败会把 notify_due_ms 推到未来(退避,评审 L6),所以积压按「流行最后一次写入」起算,不看 notify_due_ms 本身:
	// Kafka 长时间写不进时,退避中的流照样计入。
	notifyBacklog = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "notify_backlog",
		Help: "Streams whose online notify has stayed unsettled for more than 5 minutes since the stream's last write, " +
			"backed-off retries included (leader-only scan).",
	})

	// battleProducerReady 是 Match 结算生产面是否装配了签名密钥(2026-10-30):装配层启动时写一次,每个副本各报一份。
	// 未启用全球匹配的部署不注入这把密钥,读数为 0 是预期;启用了却为 0 就是 Battle 结算入箱整面不可用。
	battleProducerReady = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "battle_producer_ready",
		Help: "1 = the Match battle settlement producer (EnqueueBattleSettlement / LookupBattleSettlement) has a valid " +
			"MMORPG_PLAYER_INBOX_SECRET_MATCH; 0 = the key is missing or shorter than 32 bytes and both methods return " +
			"Unavailable. Set once per replica at startup; 0 is expected where global match is disabled (the key is only injected there).",
	})

	// adminUnapprovedCommandTotal 是不带双人复核批准记录而被受理的甲级运维命令(docs/design/admin-identity-and-dual-control.md §5.7):
	// 只在 PlayerInbox.AdminAllowUnapproved 打开时增长,集群里应当恒为 0(告警 deploy/k8s/dual-control-alerts.yaml)。
	adminUnapprovedCommandTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "admin_unapproved_command_total",
		Help: "PlayerInboxAdmin GmSanctionPlayer / VoidItem / RevokeCosmeticGifts calls accepted without a dual-control approval record " +
			"(only while PlayerInbox.AdminAllowUnapproved is on), by method.",
	}, []string{"method"})

	registerOnce sync.Once
)

// AdminMethodGmSanctionPlayer、AdminMethodVoidItem、AdminMethodRevokeCosmeticGifts 是 admin_unapproved_command_total 的 method 取值:
// 要求双人复核的三个运维方法(RevokeCosmeticGifts 只有发起要,演练不要)。
const (
	AdminMethodGmSanctionPlayer    = "GmSanctionPlayer"
	AdminMethodVoidItem            = "VoidItem"
	AdminMethodRevokeCosmeticGifts = "RevokeCosmeticGifts"
)

// ObserveAdminUnapprovedCommand 记一次不带双人复核批准记录而被受理的运维命令。
func ObserveAdminUnapprovedCommand(method string) {
	adminUnapprovedCommandTotal.WithLabelValues(method).Inc()
}

// ObserveEnqueue 记一次入箱结局。
func ObserveEnqueue(typeLabel, result string) { enqueueTotal.WithLabelValues(typeLabel, result).Inc() }

// ObserveFetch 记一次 Fetch。
func ObserveFetch(domain, fence, path string) { fetchTotal.WithLabelValues(domain, fence, path).Inc() }

// ObserveFetchScanned 记锁路径一次读出的行数。
func ObserveFetchScanned(rows int) { fetchScannedRows.Observe(float64(rows)) }

// ObserveAck 记一条 Ack 结果(或整次请求的围栏拒绝)。
func ObserveAck(domain, result string) { ackTotal.WithLabelValues(domain, result).Inc() }

// ObserveVoid 记一次运维作废。
func ObserveVoid(domain, reason, path string) { voidTotal.WithLabelValues(domain, reason, path).Inc() }

// ObserveNotify 记一次在线提醒尝试。
func ObserveNotify(result string) { notifyTotal.WithLabelValues(result).Inc() }

// notifyResults 是 notify_total{result} 的全部取值(Register 预建零值序列),与 inbox.NotifyResult.String 逐一对应
// (inbox 的 TestNotifyResultLabelsArePreregistered 钉住两边不脱节)。
var notifyResults = []string{"sent", "offline", "awaiting_placement", "no_node", "empty_uuid", "error", "nodes_unsynced",
	"node_ambiguous", "node_missing"}

// NotifyResultLabels 返回 notify_total{result} 的全部取值(副本,调用方改了也不影响预建)。
func NotifyResultLabels() []string { return append([]string(nil), notifyResults...) }

// ObserveGiftRefundRelay 记退款循环投一笔退款的结果。
func ObserveGiftRefundRelay(result string) { giftRefundRelayTotal.WithLabelValues(result).Inc() }

// giftRefundRelayResults 是 gift_refund_relay_total{result} 的全部取值(Register 预建零值序列),
// 与 inbox/gift_refund.go 的结果常量逐一对应(inbox 的 TestGiftRefundRelayLabelsArePreregistered 钉住两边不脱节)。
var giftRefundRelayResults = []string{"delivered", "duplicate", "sender_removed", "conflict", "reissued",
	"role_unverified", "full", "error", "rejected"}

// GiftRefundRelayResultLabels 返回 gift_refund_relay_total{result} 的全部取值(副本)。
func GiftRefundRelayResultLabels() []string { return append([]string(nil), giftRefundRelayResults...) }

// ObserveGiftRevokeRelay 记撤回循环处理一行已发起撤回的结果。
func ObserveGiftRevokeRelay(result string) { giftRevokeRelayTotal.WithLabelValues(result).Inc() }

// giftRevokeRelayResults 是 gift_revoke_relay_total{result} 的全部取值(Register 预建零值序列),
// 与 inbox/gift_ledger.go 的结果常量逐一对应(inbox 的 TestGiftRevokeRelayLabelsArePreregistered 钉住两边不脱节)。
var giftRevokeRelayResults = []string{"delivered", "duplicate", "not_needed", "recipient_removed", "credit_missing",
	"credit_unknown", "conflict", "waiting_credit", "reissued", "role_unverified", "full", "error", "rejected"}

// GiftRevokeRelayResultLabels 返回 gift_revoke_relay_total{result} 的全部取值(副本)。
func GiftRevokeRelayResultLabels() []string { return append([]string(nil), giftRevokeRelayResults...) }

// GiftItemRefund、GiftItemRevoke 是 gift_item_rejected_by_scene_total 的 type 取值,写法同 enqueue_total 的 type。
const (
	GiftItemRefund = "cosmetic_gift_refund"
	GiftItemRevoke = "cosmetic_gift_revoke"
)

// ObserveGiftItemRejectedByScene 记一条被 scene 拒收的赠礼退款或撤回。
func ObserveGiftItemRejectedByScene(typeLabel string) {
	giftItemRejectedBySceneTotal.WithLabelValues(typeLabel).Inc()
}

// IncCursorAhead / IncFenceRegressed / IncEpochAhead 是 critical 级计数。
func IncCursorAhead()    { cursorAheadTotal.Inc() }
func IncFenceRegressed() { fenceRegressedTotal.Inc() }
func IncEpochAhead()     { epochAheadTotal.Inc() }

// ObserveReconcileRead 记一次对账读账本的结果。
func ObserveReconcileRead(result string) { reconcileReadTotal.WithLabelValues(result).Inc() }

// reconcileRoundResults 是 reconcile_rounds_total{result} 的全部取值(Register 预建零值序列)。
var reconcileRoundResults = []string{"ok", "error", "timeout"}

// ObserveReconcileRound 记一轮对账的结果(ok|error|timeout)。
func ObserveReconcileRound(result string) { reconcileRoundsTotal.WithLabelValues(result).Inc() }

// IncReconcileTruncated 记一轮没有覆盖完整个窗口的对账。
func IncReconcileTruncated() { reconcileTruncatedTotal.Inc() }

// SetReconcileInconsistent 写入本副本当前的不一致行数(本副本负责的各分片最近一次读数之和,critical 告警按 max() > 0 取它)。
func SetReconcileInconsistent(n int) { reconcileInconsistentRows.Set(float64(max(n, 0))) }

// ResetReconcileInconsistent 在对账循环退出时把本副本的不一致行数与负责的分片数归零。
func ResetReconcileInconsistent() {
	reconcileInconsistentRows.Set(0)
	reconcileOwnedShards.Set(0)
}

// SetReconcileOwnedShards 写入本副本此刻负责对账的分片数。
func SetReconcileOwnedShards(n int) { reconcileOwnedShards.Set(float64(max(n, 0))) }

// ScanGauges 是一次扫描型 gauge 的结果。DeliveredUnacked / DeliveredUnackedOldestSeconds / MaxDeliveryCount 只算
// 最后投递在最近 24 小时内的行;更早的已投递未确认行只计入 DeliveredUnackedStale(评审 M4)。
type ScanGauges struct {
	DeliveredUnacked              uint64
	DeliveredUnackedStale         uint64
	DeliveredUnackedOldestSeconds float64
	OpenItems                     uint64
	OldestOpenAgeSeconds          float64
	MaxDeliveryCount              uint64
	NotifyBacklog                 uint64
}

// SetScanGauges 写入领导者的一次扫描结果。
func SetScanGauges(g ScanGauges) {
	deliveredUnacked.Set(float64(g.DeliveredUnacked))
	deliveredUnackedStale.Set(float64(g.DeliveredUnackedStale))
	deliveredUnackedOldestSeconds.Set(g.DeliveredUnackedOldestSeconds)
	openItems.Set(float64(g.OpenItems))
	oldestOpenAgeSeconds.Set(g.OldestOpenAgeSeconds)
	maxDeliveryCount.Set(float64(g.MaxDeliveryCount))
	notifyBacklog.Set(float64(g.NotifyBacklog))
}

// ResetScanGauges 在卸任时把本副本的扫描型 gauge 归零。
func ResetScanGauges() { SetScanGauges(ScanGauges{}) }

// SetBattleProducerReady 写 Match 结算生产面的装配状态(1 = 已装配签名密钥,0 = 未装配)。启动时由装配层写一次。
func SetBattleProducerReady(ready bool) {
	if ready {
		battleProducerReady.Set(1)
		return
	}
	battleProducerReady.Set(0)
}

// Register 把全部指标与连接池指标挂进默认注册表(只执行一次)。db 可为 nil(不出池指标)。
func Register(db *sql.DB) {
	registerOnce.Do(func() {
		prometheus.MustRegister(
			enqueueTotal, fetchTotal, ackTotal, voidTotal, notifyTotal, giftRefundRelayTotal, giftRevokeRelayTotal, giftItemRejectedBySceneTotal,
			cursorAheadTotal, fenceRegressedTotal, epochAheadTotal,
			reconcileInconsistentRows, reconcileOwnedShards, reconcileTruncatedTotal, reconcileRoundsTotal, reconcileReadTotal,
			fetchScannedRows,
			deliveredUnacked, deliveredUnackedStale, deliveredUnackedOldestSeconds, openItems, oldestOpenAgeSeconds,
			maxDeliveryCount, notifyBacklog, battleProducerReady, adminUnapprovedCommandTotal,
		)
		if db != nil {
			// 连接池单独出池指标(设计 §9.4):go_sql_* 带 db_name="player_inbox"。
			prometheus.MustRegister(collectors.NewDBStatsCollector(db, namespace))
		}
		// 预建 critical 计数器的零值序列:否则「从未发生」与「指标不存在」在告警规则里长得一样。
		for _, r := range notifyResults {
			notifyTotal.WithLabelValues(r)
		}
		for _, r := range giftRefundRelayResults {
			giftRefundRelayTotal.WithLabelValues(r)
		}
		for _, r := range giftRevokeRelayResults {
			giftRevokeRelayTotal.WithLabelValues(r)
		}
		for _, t := range []string{GiftItemRefund, GiftItemRevoke} {
			giftItemRejectedBySceneTotal.WithLabelValues(t)
		}
		for _, r := range []string{"found", "absent", "error", "invalid"} {
			reconcileReadTotal.WithLabelValues(r)
		}
		for _, r := range reconcileRoundResults {
			reconcileRoundsTotal.WithLabelValues(r)
		}
		// 第一次受理就从 1 起的序列,increase() 看不到这一次;零值序列让告警从第一条起就响。
		for _, m := range []string{AdminMethodGmSanctionPlayer, AdminMethodVoidItem, AdminMethodRevokeCosmeticGifts} {
			adminUnapprovedCommandTotal.WithLabelValues(m)
		}
	})
}

// StartHTTP 启动 Prometheus /metrics 端点;addr 为空则关闭(与 trade 同模式)。返回的 stop 关闭监听,可重复调用。
// 监听失败(端口被占、地址非法)只记错误、进程照常服务(没有 /metrics 不该拖垮收件箱),返回空操作的 stop。
func StartHTTP(addr string) (stop func()) {
	stop, _ = startHTTP(addr)
	return stop
}

// startHTTP 是 StartHTTP 的实现,另返回实际监听地址(addr 写 ":0" 时由内核分配端口;单测靠它拨号)。
// 先同步监听再在后台 Serve:监听失败当场可见,不必等后台 goroutine 里的 ListenAndServe 报错。
func startHTTP(addr string) (stop func(), bound string) {
	if addr == "" {
		logx.Info("[player_inbox] MetricsListenAddr empty; Prometheus /metrics endpoint disabled")
		return func() {}, ""
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logx.Errorf("[player_inbox] metrics HTTP listen on %s failed; continuing without /metrics: %v", addr, err)
		return func() {}, ""
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	bound = ln.Addr().String()
	logx.Infof("[player_inbox] Prometheus /metrics listening on %s", bound)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logx.Errorf("[player_inbox] metrics HTTP server exited: %v", err)
		}
	}()
	return func() { _ = srv.Close() }, bound
}
