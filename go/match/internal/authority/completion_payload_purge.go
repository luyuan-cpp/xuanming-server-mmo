package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	kafkapb "proto/contracts/kafka"
	pb "proto/match"

	"google.golang.org/protobuf/proto"
)

// 终局已落定的一局过了保留期,清空它的两份原件(2026-12-09 清终局原件,2026-12-10 并入建房原件与 ABORT 局;
// docs/design/player-data-capacity-and-slimming-audit.md「外围表清理」)。
//
// 一局有两份大块原件:建房原件 match_formation.create_request(全员战斗快照)与终局原件 match_battle_completion.raw_payload
// (上限 960 KiB)。终局落定、结果发到 Kafka(result_published=1)之后,读它们的只剩三处:
//   - 同一局终局 RPC 的重放比对(replayTerminal):只核摘要,不读成局;
//   - 试炼约战帖的签发核验(IssueTrialChallengeCard):两份都读,而且玩家的最佳誓约纪录可以是很久以前的一局;
//   - guild 历练巡检的兜底结算(MatchInternal.GetBattleCompletion):只在 guild 没消费到 Kafka 结果时读终局原件。保留期 30 天,
//     长于 match-results 的 Kafka 保留期(7 天,kafka/result_consumer.go);一局过了 30 天还没结算,guild 把它记成 POISON
//     (trial_background.go recoverTrialResult),不会按空结果结算。
//
// 成局行里还有四份冻结的开局上下文(ranked_context、tournament_context、jianghu_duel_context、tactical_puzzle_context),
// 带着队员与战队的名字。它们成局时写入,建房时原样抄进建房原件,之后只有终局提交还读(作废摘要、残局结算),终局落定就没有读者了,
// 和建房原件同一条语句一起清(2026-12-25)。
//
// 保留期外按局处置:
//   - COMPLETE 且可签发约战帖的局(trialCardEligibleFor:PVE 胜局里有带试炼志条目的胜者)两份原件都保留;这类局只有
//     1~5 名成员,原件小;
//   - 其余 COMPLETE 局两份都清空;ABORT 局没有终局原件,只清建房原件。行与 payload_digest 留作这一局唯一终局的收据。
//
// 扫描走终局表:已发布行的 next_retry_ms 没有别的读者(发件箱只读 result_published=0),在这里表示「落定时刻,原件待处置」——
// COMPLETE 行是发布时租约的残值,ABORT 行由 commitAbortTx 写入落库时刻;处置完归零。归零之后处置过的行(清空的与有意保留的)
// 都落在 (decision, result_published, next_retry_ms, battle_id) 索引的扫描区间(next_retry_ms > 0)之外,每一行只读一次原件,
// 重启从头扫也不再翻。片条件按 battle_id 在同一条索引上判,各副本只清自己的片。

// CompletionPayloadCursor 是原件清空的翻页位置:正在扫哪一种终局(先 COMPLETE 后 ABORT,零值按 COMPLETE)与上一页最后一行的
// (next_retry_ms, battle_id)。零值 = 从头扫。
type CompletionPayloadCursor struct {
	Decision    pb.BattleOutcomeDecision
	NextRetryMs uint64
	BattleID    uint64
}

// ClearPublishedCompletionPayloads 读本副本片里一页「已发布、落定早于 match 库当前时刻 − retention、还没处置」的终局行,
// 按主键处置这些局的两份原件(见上),返回下一页的位置与清空了原件的局数。一种终局不满一页就接着扫下一种,两种都扫完位置
// 回到零值。原件解不开按错误回、不处置(写入时校验过,解不开只可能是库里坏了),这一轮记失败,由 MatchRetentionPurgeFailing 报出来。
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
	decision := after.Decision
	if decision == pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_UNKNOWN {
		decision = pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE
	}
	lower := after.NextRetryMs
	if lower == 0 {
		lower = 1 // 0 = 已处置
	}
	source, owned, shardArgs := s.WorkShardScan(workCompletionPayload, "match_battle_completion")
	// next_retry_ms>= 是给优化器的范围下界,元组比较才是精确的翻页条件(同 PurgeExpiredBattleScriptReviews)。
	args := append([]any{uint32(decision), cutoff, lower, after.NextRetryMs, after.BattleID}, shardArgs...)
	rows, err := s.DB.QueryContext(ctx, "SELECT next_retry_ms,battle_id,raw_payload FROM "+source+" WHERE decision=? AND result_published=1"+
		" AND next_retry_ms<? AND next_retry_ms>=? AND (next_retry_ms,battle_id)>(?,?) AND "+owned+" ORDER BY next_retry_ms,battle_id LIMIT ?",
		append(args, limit)...)
	if err != nil {
		return after, 0, err
	}
	var page []CompletionPayloadCursor
	var clearIDs, keepIDs []any
	for rows.Next() {
		row := CompletionPayloadCursor{Decision: decision}
		var raw []byte
		if err = rows.Scan(&row.NextRetryMs, &row.BattleID, &raw); err != nil {
			rows.Close()
			return after, 0, err
		}
		keep := false
		if decision == pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE {
			event := &kafkapb.BattleResultEvent{}
			if err = proto.Unmarshal(raw, event); err != nil {
				rows.Close()
				return after, 0, fmt.Errorf("corrupt completion payload for battle %d: %w", row.BattleID, err)
			}
			keep = trialCardEligibleForAnyone(event)
		}
		page = append(page, row)
		if keep {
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
	var next CompletionPayloadCursor
	switch {
	case len(page) == limit:
		next = page[len(page)-1]
	case decision == pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE:
		next = CompletionPayloadCursor{Decision: pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT}
	}
	// 先清建房原件,再处置终局行:终局行一处置就离开扫描区间,反过来写、中途失败会把建房原件永远留下。
	if err = s.clearFormationOriginals(ctx, clearIDs); err != nil {
		return after, 0, err
	}
	cleared, err := s.settleCompletionPayloads(ctx, decision, "raw_payload='',next_retry_ms=0", clearIDs, cutoff)
	if err != nil {
		return after, 0, err
	}
	if _, err = s.settleCompletionPayloads(ctx, decision, "next_retry_ms=0", keepIDs, cutoff); err != nil {
		return after, cleared, err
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

// clearFormationOriginals 清空 ids 这些局在成局表里的建房原件与冻结的开局上下文;ids 为空不发语句。只动终局已落定的成局(条件同
// FormationOutcomeDecided):新终局与成局落定在同一事务里提交,到保留期还没落定的只会是等人工处置的异常局,原件留给排查。
func (s *Store) clearFormationOriginals(ctx context.Context, ids []any) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, "UPDATE match_formation SET create_request='',ranked_context='',tournament_context='',jianghu_duel_context='',tactical_puzzle_context='' WHERE battle_id IN ("+battleIDPlaceholders(len(ids))+
		") AND (state=5 OR (state=4 AND retry_at_ms=?))", append(append([]any{}, ids...), terminalOutcomeNoRetryMs)...)
	return err
}

// settleCompletionPayloads 按主键对 ids 这些 decision 终局行执行 set(写死的 SET 子句),带原条件复核,回改到的行数;ids 为空不发语句。
func (s *Store) settleCompletionPayloads(ctx context.Context, decision pb.BattleOutcomeDecision, set string, ids []any, cutoff uint64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	result, err := s.DB.ExecContext(ctx, "UPDATE match_battle_completion SET "+set+" WHERE battle_id IN ("+battleIDPlaceholders(len(ids))+
		") AND decision=? AND result_published=1 AND next_retry_ms>0 AND next_retry_ms<?", append(append([]any{}, ids...), uint32(decision), cutoff)...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func battleIDPlaceholders(count int) string {
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

// OldestUnclearedCompletionMs 回还没处置原件的已发布终局行里最早的落定时刻(next_retry_ms);没有这样的行回 match 库当前时刻。
// 每种终局只读索引区间的第一项,清理循环每轮报给逾期告警 MatchRetentionBehind。
func (s *Store) OldestUnclearedCompletionMs(ctx context.Context) (uint64, error) {
	var oldest uint64
	for _, decision := range []pb.BattleOutcomeDecision{pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT} {
		var settledMs uint64
		err := s.DB.QueryRowContext(ctx, "SELECT next_retry_ms FROM match_battle_completion WHERE decision=? AND result_published=1 AND next_retry_ms>0 ORDER BY next_retry_ms LIMIT 1", uint32(decision)).Scan(&settledMs)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if oldest == 0 || settledMs < oldest {
			oldest = settledMs
		}
	}
	if oldest == 0 {
		return s.Now(ctx)
	}
	return oldest, nil
}
