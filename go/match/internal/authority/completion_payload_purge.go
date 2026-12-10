package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	kafkapb "proto/contracts/kafka"

	"google.golang.org/protobuf/proto"
)

// 已发布的 COMPLETE 终局原件的保留期清空(2026-12-09,docs/design/player-data-capacity-and-slimming-audit.md「外围表清理」)。
//
// 整局原件 raw_payload(上限 960 KiB)在结果发到 Kafka(result_published=1)之后只剩两处读者:同一局终局 RPC 的重放比对
// (replayTerminal,只核摘要)与试炼约战帖的签发核验(IssueTrialChallengeCard)。保留期外按局处置:
//   - 可签发约战帖的局(trialCardEligibleFor:PVE 胜局里有带试炼志条目的胜者)原件保留:玩家的最佳誓约纪录可以是很久以前的一局,
//     签发核验要读它;这类局只有 1~5 名成员,原件小;
//   - 其余局清空原件,行与 payload_digest 留作这一局唯一终局的收据。ABORT 行本来就没有 Battle 原字节,不碰。
//
// 处置时一并把 next_retry_ms 归零:已发布行的 next_retry_ms 只是发布时租约的残值,没有读者(发件箱只读 result_published=0)。
// 归零之后处置过的行(清空的与有意保留的)都落在 (decision, result_published, next_retry_ms, battle_id) 索引的扫描区间
// (next_retry_ms > 0)之外,每一行只读一次原件,重启从头扫也不再翻。片条件按 battle_id 在同一条索引上判,各副本只清自己的片。

// CompletionPayloadCursor 是终局原件清空的翻页位置:上一页最后一行的 (next_retry_ms, battle_id)。零值 = 从头扫。
type CompletionPayloadCursor struct {
	NextRetryMs uint64
	BattleID    uint64
}

// ClearPublishedCompletionPayloads 读本副本片里一页「已发布、发布早于 match 库当前时刻 − retention、还没处置」的 COMPLETE 行,
// 按主键处置(见上),返回下一页的位置与清空的行数。不满一页说明扫完,位置回到零值。原件解不开按错误回、不处置(写入时校验过,
// 解不开只可能是库里坏了),这一轮记失败,由 MatchRetentionPurgeFailing 报出来。
// 按游标翻页、不每轮从头清前 N 条:TiDB 改走的索引项在 GC 之前仍留在区间前端,同 PurgeExpiredBattleScriptReviews。
// 幂等,多副本同时跑无害:UPDATE 带原条件复核,两个副本清同一行,后到的改 0 行。
func (s *Store) ClearPublishedCompletionPayloads(ctx context.Context, retention time.Duration, after CompletionPayloadCursor, limit int) (CompletionPayloadCursor, int64, error) {
	if retention <= 0 {
		// 保留期 0 等于发布即清空:只可能是装配错了,不清。
		return after, 0, errors.New("completion payload purge: retention must be positive")
	}
	retentionMs := uint64(retention.Milliseconds())
	stamp, err := s.Now(ctx)
	if err != nil {
		return after, 0, err
	}
	if stamp < retentionMs {
		return CompletionPayloadCursor{}, 0, nil
	}
	cutoff := stamp - retentionMs
	lower := after.NextRetryMs
	if lower == 0 {
		lower = 1 // 0 = 已处置
	}
	owned, shardArgs := s.WorkShardFilter(workCompletionPayload, "battle_id")
	// next_retry_ms>= 是给优化器的范围下界,元组比较才是精确的翻页条件(同 PurgeExpiredBattleScriptReviews)。
	args := append([]any{cutoff, lower, after.NextRetryMs, after.BattleID}, shardArgs...)
	rows, err := s.DB.QueryContext(ctx, "SELECT next_retry_ms,battle_id,raw_payload FROM match_battle_completion WHERE decision=1 AND result_published=1"+
		" AND next_retry_ms<? AND next_retry_ms>=? AND (next_retry_ms,battle_id)>(?,?) AND "+owned+" ORDER BY next_retry_ms,battle_id LIMIT ?",
		append(args, limit)...)
	if err != nil {
		return after, 0, err
	}
	var page []CompletionPayloadCursor
	var clearIDs, keepIDs []any
	for rows.Next() {
		var row CompletionPayloadCursor
		var raw []byte
		if err = rows.Scan(&row.NextRetryMs, &row.BattleID, &raw); err != nil {
			rows.Close()
			return after, 0, err
		}
		event := &kafkapb.BattleResultEvent{}
		if err = proto.Unmarshal(raw, event); err != nil {
			rows.Close()
			return after, 0, fmt.Errorf("corrupt completion payload for battle %d: %w", row.BattleID, err)
		}
		page = append(page, row)
		if trialCardEligibleForAnyone(event) {
			keepIDs = append(keepIDs, row.BattleID)
		} else {
			clearIDs = append(clearIDs, row.BattleID)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return after, 0, err
	}
	if len(page) == 0 {
		return CompletionPayloadCursor{}, 0, nil
	}
	cleared, err := s.settleCompletionPayloads(ctx, "raw_payload='',next_retry_ms=0", clearIDs, cutoff)
	if err != nil {
		return after, 0, err
	}
	if _, err = s.settleCompletionPayloads(ctx, "next_retry_ms=0", keepIDs, cutoff); err != nil {
		return after, cleared, err
	}
	var next CompletionPayloadCursor
	if len(page) == limit {
		next = page[len(page)-1]
	}
	return next, cleared, nil
}

// trialCardEligibleForAnyone 报告这一局有没有成员能凭它签发试炼约战帖。
func trialCardEligibleForAnyone(event *kafkapb.BattleResultEvent) bool {
	for _, settlement := range event.GetSettlements() {
		if trialCardEligibleFor(event, settlement) {
			return true
		}
	}
	return false
}

// settleCompletionPayloads 按主键对 ids 这些行执行 set(写死的 SET 子句),带原条件复核,回改到的行数;ids 为空不发语句。
func (s *Store) settleCompletionPayloads(ctx context.Context, set string, ids []any, cutoff uint64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	result, err := s.DB.ExecContext(ctx, "UPDATE match_battle_completion SET "+set+" WHERE battle_id IN ("+
		strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+") AND decision=1 AND result_published=1 AND next_retry_ms>0 AND next_retry_ms<?",
		append(append([]any{}, ids...), cutoff)...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// OldestUnclearedCompletionMs 回还没处置原件的已发布 COMPLETE 行里最早的发布时刻(next_retry_ms);没有这样的行回 match 库当前时刻。
// 只读索引区间的第一项,清理循环每轮报给逾期告警 MatchRetentionBehind。
func (s *Store) OldestUnclearedCompletionMs(ctx context.Context) (uint64, error) {
	var oldest uint64
	err := s.DB.QueryRowContext(ctx, "SELECT next_retry_ms FROM match_battle_completion WHERE decision=1 AND result_published=1 AND next_retry_ms>0 ORDER BY next_retry_ms LIMIT 1").Scan(&oldest)
	if errors.Is(err, sql.ErrNoRows) {
		return s.Now(ctx)
	}
	return oldest, err
}
