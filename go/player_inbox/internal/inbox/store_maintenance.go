package inbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"player_inbox/internal/constants"
	"player_inbox/internal/metrics"

	inboxpb "proto/player_inbox"

	"github.com/zeromicro/go-zero/core/logx"
)

// 后台只读扫描仍不持锁；提醒CAS是纯簿记,只比 next_seq,不过角色护栏(见 ClearNotifyDue)。
// 条目行永久保存原唯一收据,不删:删了它,旧 GM request_id 就能换主后再次入箱,时间窗替代不了原 owner(设计 §9.1)。
// 原来空转的 SweepTerminal 与清理循环 2026-11-12 删除(数据覆写审计 r2-doc#2)。终态行过了保留期只把载荷置空
// (ClearTerminalPayloads,2026-12-09),收据本身照留。

// NotifyDue 是一条待补发的提醒:读出当时的 next_seq 作 CAS 令牌,流行的 updated_ms 作退避起算点。
type NotifyDue struct {
	PlayerID uint64
	Domain   inboxpb.PlayerInboxDomain
	NextSeq  uint64
	// PendingSinceMs 是流行最后一次写入的时刻(updated_ms),即这条提醒至少从何时起就没落定(见 notifyRetryDueMs)。
	PendingSinceMs uint64
}

// resendNotifyTimeout 是补发里单次提醒(读 location、写 Kafka、落定时的 CAS 清零)的预算。
// 没落定时的推迟 CAS 不吃它,用本轮的 ctx:提醒耗尽预算(典型是 Kafka 写超时)之后照样能推迟。
const resendNotifyTimeout = constants.NotifyTimeout * 5

// DueNotifications 读一个分片里到期的提醒:notify_due_ms ∈ [1, dueBeforeMs],最多 limit 条
// (走 (shard, notify_due_ms) 索引,设计 §6.3)。补发没落定的提醒已被推到未来(ResendNotify),到点之前不会再被读到。
func (s *Store) DueNotifications(ctx context.Context, shard uint32, dueBeforeMs uint64, limit int) ([]NotifyDue, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT `player_id`, `domain`, `next_seq`, `updated_ms` FROM "+streamTable+
		" WHERE `shard` = ? AND `notify_due_ms` BETWEEN 1 AND ? LIMIT ?", shard, dueBeforeMs, limit)
	if err != nil {
		return nil, fmt.Errorf("inbox: scan due notifications shard=%d: %w", shard, err)
	}
	defer rows.Close()
	var out []NotifyDue
	for rows.Next() {
		var d NotifyDue
		var domain uint32
		if err := rows.Scan(&d.PlayerID, &domain, &d.NextSeq, &d.PendingSinceMs); err != nil {
			return nil, err
		}
		if RowShard(d.PlayerID) != shard {
			return nil, fmt.Errorf("inbox: corrupt stream row shard=%d player_id=%d", shard, d.PlayerID)
		}
		d.Domain = inboxpb.PlayerInboxDomain(domain)
		out = append(out, d)
	}
	return out, rows.Err()
}

// ResendNotify 给一条到期提醒补发一次(设计 §6.3、评审 L6)。ctx 是本轮补发的 ctx,单次提醒的预算由本函数加。
//   - 落定(送达 / 离线 / 等待落点 / 位置记录残缺):按读出时的 next_seq 做 CAS 置 0;
//   - 镜像已同步却查不到节点、且已悬满 notifyNodeMissingSettleAfter(notifyGivesUp,评审 R3):同样 CAS 置 0,打 ERROR;
//   - 其余没落定(Kafka / Redis 故障、镜像未同步、节点身份歧义、uuid 为空、刚开始查不到节点):在同一个 next_seq CAS 里
//     把 notify_due_ms 推到 notifyRetryDueMs 给出的时刻,到点之前不再被 DueNotifications 读到,不再每轮占着分片队头。
//
// CAS 失败都无害:这期间又有新的入箱,notify_due_ms 已被它写成 now,补发循环照常尽快处理。
func (s *Store) ResendNotify(ctx context.Context, d NotifyDue) NotifyResult {
	notifyCtx, cancel := context.WithTimeout(ctx, resendNotifyTimeout)
	result := s.notifyAndClear(notifyCtx, d.PlayerID, d.Domain, d.NextSeq)
	cancel()
	if result.Settled() {
		return result
	}
	nowMs := s.nowMs()
	if notifyGivesUp(result, nowMs, d.PendingSinceMs) {
		// 落定用本轮的 ctx:提醒可能已耗尽它自己的预算。
		logx.WithContext(ctx).Errorf("[player_inbox] Notify resend settled after the scene node stayed missing from the synced "+
			"node mirror for %v player=%d domain=%d (location points at a node that is gone; left to the landing fetch)",
			time.Duration(nowMs-d.PendingSinceMs)*time.Millisecond, d.PlayerID, d.Domain)
		if _, err := s.ClearNotifyDue(ctx, d.PlayerID, d.Domain, d.NextSeq); err != nil {
			logx.WithContext(ctx).Errorf("[player_inbox] Clearing notify_due after giving up failed player=%d domain=%d: %v "+
				"(resend loop retries it next round)", d.PlayerID, d.Domain, err)
		}
		return result
	}
	dueMs := notifyRetryDueMs(nowMs, d.PendingSinceMs)
	if _, err := s.DeferNotifyDue(ctx, d.PlayerID, d.Domain, d.NextSeq, dueMs); err != nil {
		// 推迟失败只是这一行下一轮还会被扫到(退避前的行为),不丢提醒。
		logx.WithContext(ctx).Errorf("[player_inbox] Notify resend not settled (result=%s) and deferring notify_due failed "+
			"player=%d domain=%d: %v (resend loop retries it next round)", result, d.PlayerID, d.Domain, err)
	}
	return result
}

// DeferNotifyDue 把一条没落定的提醒推迟到 dueMs 再补发,与 ClearNotifyDue 用同一个 next_seq CAS 令牌(评审 L6):
// 这期间只要又有新的入箱,next_seq 就变了,CAS 失败,notify_due_ms 保持入箱写下的 now。
// **不碰 updated_ms**:它是退避的起算点(notifyRetryDueMs),提醒的簿记不算流的业务写入(ClearNotifyDue 同样不碰)。
// 和 ClearNotifyDue 一样不过角色护栏。返回是否真的改了。
func (s *Store) DeferNotifyDue(ctx context.Context, playerID uint64, domain inboxpb.PlayerInboxDomain, expectNextSeq, dueMs uint64) (bool, error) {
	res, err := s.db.ExecContext(ctx, "UPDATE "+streamTable+" SET `notify_due_ms` = ? WHERE "+streamPK+
		" AND `next_seq` = ? AND `notify_due_ms` <> 0", dueMs, RowShard(playerID), playerID, uint32(domain), expectNextSeq)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1 && err == nil, err
}

// ── 终态载荷置空(2026-12-09,docs/design/player-data-capacity-and-slimming-audit.md「收件箱终态载荷」)──
//
// 终态行(APPLIED / REJECTED / VOIDED)不会再被投递,也不会被改回 PENDING(运维写入只动 PENDING,对账只读),载荷只剩
// 客诉与排查用;过了保留期就置空。行、唯一收据、content_sha256、原归属都留着(IB-2 / IB-9 照旧):重投判重与 Battle 收据
// 查询只核内容摘要(它覆盖类型、签发时刻与载荷),不读载荷,与删角收尾去标识之后同一口径(RolePurge)。

// terminalItemStateArgs 是三个终态,作 `state IN (?, ?, ?)` 的参数。
var terminalItemStateArgs = []any{
	uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED),
	uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_REJECTED),
	uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED),
}

// OldestTerminalUpdatedMs 回一个分片里终态行最早的 updated_ms;这片没有终态行时 found 为 false。
// 每个终态各一条 ORDER BY updated_ms LIMIT 1,只读 (shard, state, updated_ms) 索引的头一项。
func (s *Store) OldestTerminalUpdatedMs(ctx context.Context, shard uint32) (oldest uint64, found bool, err error) {
	for _, state := range terminalItemStateArgs {
		var ms uint64
		err := s.db.QueryRowContext(ctx, "SELECT `updated_ms` FROM "+itemTable+
			" WHERE `shard` = ? AND `state` = ? ORDER BY `updated_ms` ASC LIMIT 1", shard, state).Scan(&ms)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, false, fmt.Errorf("inbox: read oldest terminal row shard=%d: %w", shard, err)
		}
		if !found || ms < oldest {
			oldest, found = ms, true
		}
	}
	return oldest, found, nil
}

// ClearTerminalPayloads 把一个分片里 updated_ms ∈ [fromMs, toMs) 的终态行载荷置空,最多 limit 行,回实际改了几行。
// 已置空的行由 WHERE 里「payload 不是空串」的条件跳过:幂等,成员表短暂不一致时两个副本清同一片只是各改各的行。
// 不改 updated_ms(对账按它取「最近终结」的行);不过角色护栏:删角收尾清空过的行这里不再改,正好同时写到他的几行时见 RolePurge。
func (s *Store) ClearTerminalPayloads(ctx context.Context, shard uint32, fromMs, toMs uint64, limit int) (int64, error) {
	args := append([]any{[]byte{}, shard}, terminalItemStateArgs...)
	args = append(args, fromMs, toMs, limit)
	res, err := s.db.ExecContext(ctx, "UPDATE "+itemTable+" SET `payload` = ? WHERE `shard` = ? AND `state` IN (?, ?, ?)"+
		" AND `updated_ms` >= ? AND `updated_ms` < ? AND `payload` <> '' LIMIT ?", args...)
	if err != nil {
		return 0, fmt.Errorf("inbox: clear terminal payloads shard=%d [%d, %d): %w", shard, fromMs, toMs, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("inbox: clear terminal payloads shard=%d: rows affected: %w", shard, err)
	}
	return n, nil
}

// GaugeCutoffs 是一次扫描型 gauge 用到的时间截止(Unix 毫秒,由后台循环按 now 算出,见 gaugeCutoffs)。
type GaugeCutoffs struct {
	// NotifyOverdueBeforeMs:notify_due_ms 非 0、且流行最后一次写入(updated_ms)不晚于它的流计入 notify_backlog
	// (提醒悬了 5 分钟以上)。按 updated_ms 而不按 notify_due_ms 算:补发没落定时 notify_due_ms 被推到了未来(评审 L6),
	// 按它算的话,Kafka 长时间写不进时积压反而一条都不剩。
	NotifyOverdueBeforeMs uint64
	// DeliveredStaleBeforeMs:已投递未确认、最后一次投递(last_delivered_ms)早于它的行算陈旧,只进
	// delivered_unacked_stale,不进告警口径的三项(评审 M4)。0 = 全部算近期。
	DeliveredStaleBeforeMs uint64
}

// gaugeRowsPerShard 是 ScanGauges 的每条语句在一个分片里最多数的行数。
//
// 离线玩家的 PENDING 行没人消费、也不删(IB-1),只涨不降。以前每轮把全部 PENDING 行读一遍,积压越大越慢;任何一片读失败
// 整轮又作废,慢到超时之后告警用的读数就停在旧值上(2026-12-22,docs/design/horizontal-scale-logical-db.md §8.7「读量要有上界」)。
const gaugeRowsPerShard = 1000

// ScanGauges 扫一遍全部分片,算出扫描型 gauge(设计 §9.4,只由领导者调用);截止见 GaugeCutoffs。
// 单个分片怎么读见 scanShardGauges,跨分片怎么折见 foldScanGauges。
// 任何一个分片读失败整轮作废(返回错误、不更新 gauge),不拿半套分片的数去刷新看板。
func (s *Store) ScanGauges(ctx context.Context, nowMs uint64, cut GaugeCutoffs) (metrics.ScanGauges, error) {
	shards := make([]shardGaugeScan, 0, ShardCount)
	for shard := uint32(0); shard < ShardCount; shard++ {
		if err := ctx.Err(); err != nil {
			return metrics.ScanGauges{}, err
		}
		sc, err := s.scanShardGauges(ctx, shard, cut, gaugeRowsPerShard)
		if err != nil {
			return metrics.ScanGauges{}, err
		}
		shards = append(shards, sc)
	}
	return foldScanGauges(nowMs, shards), nil
}

// scanShardGauges 读一个分片。告警用的「近期已投递」和只进看板的「搁得最久的未决行」分两条语句读:前者只看近 24 小时写过的行,
// 后者最多数 maxRows 行,离线玩家攒下的陈年积压再多,也拖不慢、挤不掉前者。数到上限的那一项是下界。
func (s *Store) scanShardGauges(ctx context.Context, shard uint32, cut GaugeCutoffs, maxRows int) (shardGaugeScan, error) {
	pending := uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING)
	stale := cut.DeliveredStaleBeforeMs
	var sc shardGaugeScan
	// 「近期已投递」= delivery_count > 0 且 last_delivered_ms ≥ 截止。投递把 last_delivered_ms 和 updated_ms 写成同一个时刻,
	// 行还是 PENDING 时 updated_ms 之后只会更晚,所以先按 updated_ms 截止(走 (shard, state, updated_ms) 索引)不会漏行。
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(MAX(`delivery_count`), 0), COALESCE(MIN(`last_delivered_ms`), 0) FROM ("+
		"SELECT `delivery_count`, `last_delivered_ms` FROM "+itemTable+
		" WHERE `shard` = ? AND `state` = ? AND `updated_ms` >= ? AND `delivery_count` > 0 AND `last_delivered_ms` >= ?"+
		" ORDER BY `updated_ms` LIMIT ?) AS recently_delivered", shard, pending, stale, stale, maxRows).
		Scan(&sc.deliveredUnacked, &sc.maxDeliveryCount, &sc.minDeliveredMs); err != nil {
		return shardGaugeScan{}, fmt.Errorf("inbox: delivered gauge scan shard=%d: %w", shard, err)
	}
	// 搁得最久的未决行:未决数、陈旧的已投递未确认数、最老的入箱时刻,都只在这些行里数。
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*),"+
		" COALESCE(SUM(CASE WHEN `delivery_count` > 0 AND `last_delivered_ms` < ? THEN 1 ELSE 0 END), 0),"+
		" COALESCE(MIN(`created_ms`), 0) FROM ("+
		"SELECT `delivery_count`, `last_delivered_ms`, `created_ms` FROM "+itemTable+
		" WHERE `shard` = ? AND `state` = ? ORDER BY `updated_ms` LIMIT ?) AS longest_idle", stale, shard, pending, maxRows).
		Scan(&sc.openItems, &sc.deliveredUnackedStale, &sc.minCreatedMs); err != nil {
		return shardGaugeScan{}, fmt.Errorf("inbox: open item gauge scan shard=%d: %w", shard, err)
	}
	// 走 (shard, notify_due_ms) 索引取出 notify_due_ms 非 0 的流(健康时几乎为空),再按 updated_ms 过滤。
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM "+streamTable+
		" WHERE `shard` = ? AND `notify_due_ms` >= 1 AND `updated_ms` <= ? LIMIT ?) AS overdue", shard, cut.NotifyOverdueBeforeMs, maxRows).
		Scan(&sc.notifyBacklog); err != nil {
		return shardGaugeScan{}, fmt.Errorf("inbox: notify backlog scan shard=%d: %w", shard, err)
	}
	return sc, nil
}

// FinalizedRef 是对账要核对的一条条目行:对账谓词 reconcileDiff / finalizedLedgerGap 用到的列,外加翻页游标要的 updated_ms。
// 定时对账由 RecentlyFinalized 读出(只读消费方终结的行);ReconcilePlayer 由 forEachPlayerItemsPage 读出(这名玩家的全部行,
// 含 PENDING)。两处都只读这几列(queryFinalizedRefs)。
type FinalizedRef struct {
	PlayerID      uint64
	Domain        inboxpb.PlayerInboxDomain
	Seq           uint64
	State         inboxpb.PlayerInboxItemState
	RequestID     uint64
	MsgType       inboxpb.PlayerInboxMessageType
	OutcomeReason uint32
	FinalizedBy   inboxpb.PlayerInboxFinalizer
	UpdatedMs     uint64
}

const finalizedRefColumns = "`player_id`, `domain`, `seq`, `state`, `request_id`, `msg_type`, `outcome_reason`, `finalized_by`, `updated_ms`"

// RecentlyFinalized 读一个分片里 updated_ms ≥ sinceMs、由消费方终结的终态行的一页,最多 limit 条(设计 §9.3)。
//
// 按 (updated_ms, player_id, domain, seq) **降序**、键集翻页:before 为 nil 从最新的一行读起,否则只读严格排在
// before 之后(更旧)的行。后三项即主键,同一分片内全序唯一,翻页不重不漏;终态行的 updated_ms 终结之后不再变。
// 降序的理由:单片读满上限时被截掉的是最老的那部分 —— 它们在更早的轮次里已经作为「最新」被核对过,
// 而刚终结的行(新丢的数据)每一轮都最先被核对。
//
// 必须有 ORDER BY(评审 M5):没有它,LIMIT 截下的是索引 (shard, state, updated_ms) 上 state 最小的那一段
// (APPLIED),REJECTED / VOIDED 会被挤掉。ORDER BY 横跨 state IN (…) 的四个值,索引给不出这个序,
// 数据库要对窗口内该片的终态行排一次序;GM 域量很小(设计 §9.3),可以接受。
// 游标条件写成展开式而不是行比较 `(a, b, …) < (?, ?, …)`:MySQL 对行比较不做范围优化(同 guild activity_repo)。
func (s *Store) RecentlyFinalized(ctx context.Context, shard uint32, sinceMs uint64, before *FinalizedRef, limit int) ([]FinalizedRef, error) {
	query := "SELECT " + finalizedRefColumns + " FROM " + itemTable +
		" WHERE `shard` = ? AND `state` IN " + terminalStatesSQL + " AND `updated_ms` >= ? AND `finalized_by` = ?"
	args := []any{shard, sinceMs, uint32(inboxpb.PlayerInboxFinalizer_PLAYER_INBOX_FINALIZER_CONSUMER)}
	if before != nil {
		query += " AND (`updated_ms` < ? OR (`updated_ms` = ? AND (`player_id` < ? OR (`player_id` = ? AND" +
			" (`domain` < ? OR (`domain` = ? AND `seq` < ?))))))"
		args = append(args, before.UpdatedMs, before.UpdatedMs, before.PlayerID, before.PlayerID,
			uint32(before.Domain), uint32(before.Domain), before.Seq)
	}
	query += " ORDER BY `updated_ms` DESC, `player_id` DESC, `domain` DESC, `seq` DESC LIMIT ?"
	args = append(args, limit)

	refs, err := s.queryFinalizedRefs(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("inbox: scan finalized shard=%d: %w", shard, err)
	}
	return refs, nil
}

// queryFinalizedRefs 执行一条按 finalizedRefColumns 选列的查询,把每行扫成 FinalizedRef。
// 定时对账(RecentlyFinalized)与单人对账(forEachPlayerItemsPage)共用:对账只判这几列,不读载荷与摘要。
func (s *Store) queryFinalizedRefs(ctx context.Context, query string, args ...any) ([]FinalizedRef, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FinalizedRef
	for rows.Next() {
		var f FinalizedRef
		var domain, state, msgType, finalizedBy uint32
		if err := rows.Scan(&f.PlayerID, &domain, &f.Seq, &state, &f.RequestID, &msgType, &f.OutcomeReason,
			&finalizedBy, &f.UpdatedMs); err != nil {
			return nil, err
		}
		f.Domain, f.State = inboxpb.PlayerInboxDomain(domain), inboxpb.PlayerInboxItemState(state)
		f.MsgType, f.FinalizedBy = inboxpb.PlayerInboxMessageType(msgType), inboxpb.PlayerInboxFinalizer(finalizedBy)
		out = append(out, f)
	}
	return out, rows.Err()
}

// playerItemsPageSize 是 ReconcilePlayer 读一名玩家条目行时一页的行数。翻页读完这名玩家的全部行,不设总量上限:
// 条目行永久保留(设计 §9.1),老玩家的战斗结算行一直增长,设了上限就只能做部分核对。每页是一段主键范围扫描,
// 内存只占一页,总耗时随这名玩家的行数线性增长;读不完(超时、库错误)回错误,不回半份。
// 以前一次至多读 5000 行,超出时只打 ERROR、照样回结果,运维看到的「无差异」可能只是后面的行没读到(数据覆写审计 r2,2026-11-12 改)。
const playerItemsPageSize = 1000

// forEachPlayerItemsPage 按 (domain, seq) 升序键集翻页读一名玩家(可选一个域)的全部条目行,每读到一页交给 visit。
// 翻页条件落在主键 (shard, player_id, domain, seq) 上,每页是一段主键范围扫描,不随翻到第几页变慢。
// 只读对账判定要用的列(finalizedRefColumns),不读载荷(单行最大 16KiB)与摘要:整次对账共用一份调用预算,
// 读整行时战斗行多的老玩家每次都读不完、只能回错误,而他们正是翻页要照顾的人(2026-11-20 独立评审)。
// 读失败或 visit 返回错误时停下并返回错误:对账结果要么完整,要么是错误,不回半份。
// 各页是各自的读快照:翻页期间新入箱的行,排在游标之后的会读到;已读过的行之后再变,不回头重读。
func (s *Store) forEachPlayerItemsPage(ctx context.Context, playerID uint64, domain inboxpb.PlayerInboxDomain, pageSize int,
	visit func(refs []FinalizedRef) error) error {
	if pageSize <= 0 {
		return fmt.Errorf("inbox: player items page size must be positive, got %d", pageSize)
	}
	var afterDomain uint32
	var afterSeq uint64
	first := true
	for {
		query := "SELECT " + finalizedRefColumns + " FROM " + itemTable + " WHERE `shard` = ? AND `player_id` = ?"
		args := []any{RowShard(playerID), playerID}
		if domain != inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_UNSPECIFIED {
			query += " AND `domain` = ?"
			args = append(args, uint32(domain))
		}
		if !first {
			query += " AND (`domain` > ? OR (`domain` = ? AND `seq` > ?))"
			args = append(args, afterDomain, afterDomain, afterSeq)
		}
		query += " ORDER BY `domain` ASC, `seq` ASC LIMIT ?"
		args = append(args, pageSize)
		refs, err := s.queryFinalizedRefs(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("inbox: read player items player=%d after domain=%d seq=%d: %w", playerID, afterDomain, afterSeq, err)
		}
		if len(refs) > 0 {
			if err := visit(refs); err != nil {
				return err
			}
			last := refs[len(refs)-1]
			afterDomain, afterSeq, first = uint32(last.Domain), last.Seq, false
		}
		if len(refs) < pageSize {
			return nil
		}
	}
}
