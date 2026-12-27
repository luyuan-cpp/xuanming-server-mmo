package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"match/internal/metrics"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"
	pb "proto/match"
	rankpb "proto/rank"
	"shared/authoritysql"
	"shared/generated/pb/table"
	"shared/serviceauth"
)

// 论剑排位赛季的后台(2026-12-22 重做,docs/design/ranked-play-production-architecture.md §2.5,
// docs/design/horizontal-scale-logical-db.md §8.7「读量要有上界」)。负责的那个副本每一轮依次做三件事(MaintainRankedSeasons):
//
//  1. 把评分入账留下的名局流派增量并进汇总表(mergeFeaturedBuilds,ranked.go);
//  2. 当前赛季到期就换季:停招 → 等本季的局全部了结 → 停投榜 → 等榜投完 → 封榜 → 开新赛季。排位只在这一段里关着;
//  3. 给让位的旧季收尾:排名次 → 发荣誉 → 放掉名局占着的战报正文 → 关季。新赛季已经开着,参赛的人再多也不挡玩家。
//
// 停招以后关掉还在排队的旧季票,这一件由全部副本按片分着做(closeEndedSeasonTickets):张数随在线人数涨,副本越多关得越快。
//
// 做到哪一步记在 match_ranked_season.rollover_stage,收尾翻到哪一行记在同一行的游标上,与那一步、那一批的改动同事务提交:
// 重启、换副本都从断点接着做,重做一遍也不会多发。每个事务只碰一批,读写量不随参赛人数增长。

// RankedNameLookup 解析榜首玩家展示昵称;查不到返回空串。
type RankedNameLookup func(ctx context.Context, playerID uint64) string

const (
	// rankedSeasonPartTimeout 是一轮里每件事各自的期限,一件慢了不吃掉另两件的时间。
	rankedSeasonPartTimeout = 10 * time.Second
	// rankedSeasonBatchReserve 期限只剩这么多就不再开下一批,留给下一轮。用完时间不是失败:回错误会让进程一直排空不了(HoldRelay)。
	rankedSeasonBatchReserve = 5 * time.Second

	// rankedAdmissionGateStripes 排位成局闸的条数。同一条上的成局提交要排队,256 条下每条每秒不到两次;条数是 16 的倍数才好预切。
	rankedAdmissionGateStripes = 256
)

// rankedRolloverBatchSize 换季每一批处理多少张票、多少名玩家或多少个流派;单测调小它来覆盖跨批接续。
var rankedRolloverBatchSize = 500

func rankedSeasonBudgetLeft(ctx context.Context) bool {
	deadline, limited := ctx.Deadline()
	return !limited || time.Until(deadline) > rankedSeasonBatchReserve
}

// MaintainRankedSeasons 跑一轮赛季后台。三件事各跑各的,一件失败不耽误另两件;事务冲突是确定没写,记一行日志下一轮重做,不算失败。
// 不负责赛季的副本只关自己那几片的旧季票。
func (s *Store) MaintainRankedSeasons(ctx context.Context, rankAdmin rankpb.RankAdminClient, rankSecret string) error {
	if !s.ownsWork(workRankedSeason) {
		metrics.SetRankedSeasonOverdue(0, 0) // 归属换手以后不留旧读数
		ctx, cancel := context.WithTimeout(ctx, rankedSeasonPartTimeout)
		defer cancel()
		return s.closeEndedSeasonTickets(ctx)
	}
	var failed error
	for _, part := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"merging featured builds", s.mergeFeaturedBuilds},
		{"opening the next season", func(ctx context.Context) error { return s.rollCurrentSeasonOver(ctx, rankAdmin, rankSecret) }},
		{"finishing the previous season", func(ctx context.Context) error {
			// 先报逾期再收尾:人多的时候收尾会把这一段的时间用满。
			return errors.Join(s.observeOverdueSeasons(ctx), s.finishPreviousSeasons(ctx))
		}},
	} {
		partCtx, cancel := context.WithTimeout(ctx, rankedSeasonPartTimeout)
		err := part.run(partCtx)
		cancel()
		if authoritysql.IsRetryableTxError(err) {
			logx.Infof("[ranked] %s was rolled back by a transaction conflict; the next round retries it: %v", part.name, err)
		} else if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", part.name, err))
		}
	}
	return failed
}

// observeOverdueSeasons 报两个数:当前赛季到期多久了还没开新季,让位的旧季到期多久了还没关。换季卡在哪一步都看得见。
func (s *Store) observeOverdueSeasons(ctx context.Context) error {
	stamp, err := s.Now(ctx)
	if err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT end_ms,rollover_stage FROM match_ranked_season WHERE state IN(?,?) AND end_ms>0 AND end_ms<?",
		uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_ACTIVE), uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_SETTLING), stamp)
	if err != nil {
		return err
	}
	defer rows.Close()
	var openNext, finishOld uint64
	for rows.Next() {
		var endMs uint64
		var stage uint32
		if err = rows.Scan(&endMs, &stage); err != nil {
			return err
		}
		if stage < RolloverStageNextSeasonOpened {
			openNext = max(openNext, stamp-endMs)
		} else {
			finishOld = max(finishOld, stamp-endMs)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	metrics.SetRankedSeasonOverdue(openNext, finishOld)
	metrics.RankedSeasonOverdueReading.Refreshed()
	return nil
}

// finishRolloverStage 把赛季从 from 推进到 to,翻页游标清零给下一步用。已经被别的副本推进过就什么都不改,回 false。
func (s *Store) finishRolloverStage(ctx context.Context, seasonID, from, to uint32) (bool, error) {
	res, err := s.DB.ExecContext(ctx,
		"UPDATE match_ranked_season SET rollover_stage=?,rollover_cursor_high=0,rollover_cursor_low=0,updated_ms="+fenceNowMsSQL+" WHERE season_id=? AND rollover_stage=?",
		to, seasonID, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err == nil && n > 0 {
		logx.Infof("[ranked] season %d finished rollover stage %d", seasonID, to)
	}
	return n > 0, err
}

// ---- 成局与了结:本季还有没有没打完的局 ----

// trackRankedFormationTx 在成局事务的最后登记这一局,本季已经停招就拒绝。
// 先锁自己那一条成局闸再读:停招要改全部闸条,等得到所有还没提交的成局,所以停招提交以后不会再有旧季的局冒出来。
func trackRankedFormationTx(ctx context.Context, tx *sql.Tx, battleID uint64, seasonID uint32) error {
	var closedSeason uint32
	if err := lockRowTx(ctx, tx,
		"SELECT closed_season_id FROM match_ranked_admission_gate WHERE stripe_id=? FOR UPDATE",
		"INSERT INTO match_ranked_admission_gate(stripe_id,closed_season_id) VALUES(?,0) ON DUPLICATE KEY UPDATE stripe_id=stripe_id",
		[]any{uint32(battleID % rankedAdmissionGateStripes)}, &closedSeason); err != nil {
		return err
	}
	if seasonID <= closedSeason {
		return ErrRankedSeasonSettling
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO match_ranked_unsettled(battle_id,season_id) VALUES(?,?)", battleID, seasonID)
	return err
}

// settleRankedBattleTx 在一局落定的事务里销掉它的待了结行:作废与发房前失败没有流派可记,直接删;评分入账把本局的流派汇总留在行上,
// 后台并进汇总表以后再删(mergeFeaturedBuilds)。非排位的局 seasonID 为 0,没有这一行。
func settleRankedBattleTx(ctx context.Context, tx *sql.Tx, battleID uint64, seasonID uint32, builds []*pb.MatchRankedFeaturedBuildRecord) error {
	if seasonID == 0 {
		return nil
	}
	if len(builds) == 0 {
		_, err := tx.ExecContext(ctx, "DELETE FROM match_ranked_unsettled WHERE battle_id=?", battleID)
		return err
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(&pb.MatchRankedFeaturedBuildList{Builds: builds})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		"INSERT INTO match_ranked_unsettled(battle_id,season_id,featured_builds) VALUES(?,?,?) ON DUPLICATE KEY UPDATE featured_builds=VALUES(featured_builds)",
		battleID, seasonID, raw)
	return err
}

// ---- 换季:排位关着的这一段 ----

// rollCurrentSeasonOver 推进最新一季。没到期什么都不做;到期以后一轮里能走几步走几步,碰到要等的(还有局没了结、榜还没投完)就等下一轮。
func (s *Store) rollCurrentSeasonOver(ctx context.Context, rankAdmin rankpb.RankAdminClient, rankSecret string) error {
	for rankedSeasonBudgetLeft(ctx) {
		cur, err := s.readCurrentSeasonFast(ctx)
		if err != nil {
			return err
		}
		var advanced bool
		switch cur.RolloverStage {
		case RolloverStageNone:
			advanced, err = s.rolloverStopAdmission(ctx, cur.SeasonId)
		case RolloverStageAdmissionStopped:
			advanced, err = s.rolloverSettleBattles(ctx, cur)
		case RolloverStageBattlesSettled:
			advanced, err = s.rolloverStopRankSource(ctx, cur)
		case RolloverStageRankStopped:
			advanced, err = s.rolloverCheckRankDrained(ctx, cur)
		case RolloverStageRankDrained:
			advanced, err = s.rolloverSealBoard(ctx, cur, rankAdmin, rankSecret)
		case RolloverStageBoardSealed:
			advanced, err = s.rolloverOpenNextSeason(ctx, cur.SeasonId)
		}
		if err != nil || !advanced {
			return err
		}
	}
	return nil
}

// rolloverStopAdmission 到期停招。先锁赛季行复核,再改全部成局闸,最后翻赛季状态,三件事同事务:
// 改闸要等还没提交的成局,等到以后它们的待了结行都已经看得见。
func (s *Store) rolloverStopAdmission(ctx context.Context, seasonID uint32) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	cur, err := scanSeason(tx.QueryRowContext(ctx, "SELECT "+seasonColumns+" FROM match_ranked_season WHERE season_id=? FOR UPDATE", seasonID))
	if err != nil {
		return false, err
	}
	stamp, err := now(ctx, tx)
	if err != nil {
		return false, err
	}
	if cur.RolloverStage != RolloverStageNone ||
		(cur.State == uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_ACTIVE) && (cur.EndMs == 0 || stamp < cur.EndMs)) {
		return false, nil
	}
	gates := make([]any, 0, 2*rankedAdmissionGateStripes)
	for stripe := uint32(0); stripe < rankedAdmissionGateStripes; stripe++ {
		gates = append(gates, stripe, seasonID)
	}
	if _, err = tx.ExecContext(ctx,
		"INSERT INTO match_ranked_admission_gate(stripe_id,closed_season_id) VALUES"+sqlRows(rankedAdmissionGateStripes, 2)+
			" ON DUPLICATE KEY UPDATE closed_season_id=VALUES(closed_season_id)", gates...); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE match_ranked_season SET state=?,rollover_stage=?,updated_ms=? WHERE season_id=?",
		uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_SETTLING), RolloverStageAdmissionStopped, stamp, seasonID); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	logx.Infof("[ranked] season %d reached its end and stopped forming battles", seasonID)
	return true, nil
}

// closeEndedSeasonTickets 停招以后关掉还在排队的旧季票:成局闸已经不收旧季,票留着也成不了局。每个副本每一轮都做,只关自己那几片。
// 旧季票就是入队时刻早于赛季结束的:读到的赛季行过时了、新季已经开出来,也关不到新季的票。
// 整队的单不用另外关:整队维护看到成员的票关了,就关整单(MaintainQueuedTeam)。
func (s *Store) closeEndedSeasonTickets(ctx context.Context) error {
	season, err := s.readCurrentSeasonFast(ctx)
	if err != nil || season.RolloverStage != RolloverStageAdmissionStopped {
		return err
	}
	mode := uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM)
	source, owned, shardArgs := s.WorkShardScan(workRankedTicketClose, "match_authority_ticket")
	args := append(append([]any{mode, season.EndMs}, shardArgs...), rankedRolloverBatchSize)
	for rankedSeasonBudgetLeft(ctx) {
		queued, err := queryUint64Set(ctx, s.DB, "SELECT player_id FROM "+source+" WHERE state=1 AND mode=? AND enqueued_ms<? AND "+owned+" LIMIT ?", args...)
		if err != nil || len(queued) == 0 {
			return err
		}
		// 一张票一笔事务。停招以后撮合照样会拿这些票去试,按玩家号升序逐张锁(claimTx);一条语句改一批,锁的先后不由我们定,
		// 两边各锁着一张等对方就是死锁(1213),整批白做。
		for player := range queued {
			if !rankedSeasonBudgetLeft(ctx) {
				return nil // 剩下的票下一轮接着关
			}
			_, err = s.DB.ExecContext(ctx, "UPDATE match_authority_ticket SET state=4 WHERE player_id=? AND state=1 AND mode=? AND enqueued_ms<?", player, mode, season.EndMs)
			if err != nil && !authoritysql.IsRetryableTxError(err) {
				return err // 撞上别人正锁着的那一张不算:确定没写,下一页还会读到它
			}
		}
	}
	return nil
}

// rolloverSettleBattles 等本季的局全部了结、旧季的票全部关掉,自己那几片的票也在这里关。
// 先看局再看票:发房前失败的局会把票退回队里(finish),局都没有了,才不会再有票冒出来。票没关完就开新季,它会带着旧季的分去成新季的局。
func (s *Store) rolloverSettleBattles(ctx context.Context, season *pb.MatchRankedSeasonRecord) (bool, error) {
	if err := s.closeEndedSeasonTickets(ctx); err != nil {
		return false, err
	}
	var waiting uint64
	err := s.DB.QueryRowContext(ctx, "SELECT battle_id FROM match_ranked_unsettled WHERE season_id=? LIMIT 1", season.SeasonId).Scan(&waiting)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.DB.QueryRowContext(ctx, "SELECT player_id FROM match_authority_ticket WHERE state=1 AND mode=? AND enqueued_ms<? LIMIT 1",
			uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM), season.EndMs).Scan(&waiting)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err // 还有局没了结,或还有票没关,等下一轮
	}
	return s.finishRolloverStage(ctx, season.SeasonId, RolloverStageAdmissionStopped, RolloverStageBattlesSettled)
}

func rankedSourceEpoch(season *pb.MatchRankedSeasonRecord) uint64 {
	if season.SourceEpoch != 0 {
		return season.SourceEpoch
	}
	return uint64(season.SeasonId)
}

func rankedBoardGeneration(season *pb.MatchRankedSeasonRecord) uint64 {
	if season.RankGeneration != 0 {
		return season.RankGeneration
	}
	return uint64(season.SeasonId)
}

func (s *Store) rolloverStopRankSource(ctx context.Context, cur *pb.MatchRankedSeasonRecord) (bool, error) {
	expected, err := s.StopRankSource(ctx, rankedSourceEpoch(cur), uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM))
	if err != nil {
		return false, err
	}
	if _, err = s.DB.ExecContext(ctx, "UPDATE match_ranked_season SET expected_rank_cursor=? WHERE season_id=? AND rollover_stage=?",
		expected, cur.SeasonId, RolloverStageBattlesSettled); err != nil {
		return false, err
	}
	return s.finishRolloverStage(ctx, cur.SeasonId, RolloverStageBattlesSettled, RolloverStageRankStopped)
}

// rolloverCheckRankDrained 等投榜循环把本季的批次全部投完。来源行一季一个模式固定 64 片。
func (s *Store) rolloverCheckRankDrained(ctx context.Context, cur *pb.MatchRankedSeasonRecord) (bool, error) {
	var shard uint32
	err := s.DB.QueryRowContext(ctx,
		"SELECT shard FROM match_rank_source WHERE source_epoch=? AND mode=? AND committed_cursor<produced_cursor LIMIT 1",
		rankedSourceEpoch(cur), uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM)).Scan(&shard)
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return s.finishRolloverStage(ctx, cur.SeasonId, RolloverStageRankStopped, RolloverStageRankDrained)
}

func (s *Store) ensureSeasonRankBoard(ctx context.Context, cur *pb.MatchRankedSeasonRecord, rankAdmin rankpb.RankAdminClient, rankSecret string) (uint64, error) {
	if cur.RankBoardId != 0 {
		return cur.RankBoardId, nil
	}
	boardType, _ := RankBoardType(uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM))
	epoch := rankedSourceEpoch(cur)
	req := &rankpb.OpenRankGenerationRequest{
		Board:       &rankpb.RankBoardKey{BoardType: boardType, Scope: rankpb.RankScope_RANK_SCOPE_GLOBAL, Period: cur.SeasonKey, Generation: rankedBoardGeneration(cur)},
		Producer:    "match",
		SourceEpoch: epoch,
		RequestId:   uint64(boardType)*100000 + epoch,
	}
	if err := serviceauth.Sign(rankpb.RankAdmin_OpenRankGeneration_FullMethodName, req, "match", rankSecret, uint64(time.Now().UnixMilli())); err != nil {
		return 0, err
	}
	resp, err := rankAdmin.OpenRankGeneration(ctx, req)
	if err != nil {
		return 0, err
	}
	if resp.GetErrorMessage().GetId() != 0 || resp.GetBoardId() == 0 {
		return 0, fmt.Errorf("ranked: OpenRankGeneration rejected for season=%d tip=%d", cur.SeasonId, resp.GetErrorMessage().GetId())
	}
	boardID := resp.GetBoardId()
	// 赛季行最后写:它有了榜号,下一轮就不再进来,没写成的来源片会一直没有榜。
	if _, err = s.DB.ExecContext(ctx, "UPDATE match_rank_source SET board_id=? WHERE source_epoch=? AND mode=? AND board_id=0", boardID, epoch, uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM)); err != nil {
		return 0, err
	}
	if _, err = s.DB.ExecContext(ctx, "UPDATE match_ranked_season SET rank_board_id=? WHERE season_id=? AND rank_board_id=0", boardID, cur.SeasonId); err != nil {
		return 0, err
	}
	return boardID, nil
}

// rolloverSealBoard 在 rank 封掉本季的榜(一局没打也封一张空榜)。重复封榜 rank 回「这一代已经关了」,按封好处理。
func (s *Store) rolloverSealBoard(ctx context.Context, cur *pb.MatchRankedSeasonRecord, rankAdmin rankpb.RankAdminClient, rankSecret string) (bool, error) {
	boardID, err := s.ensureSeasonRankBoard(ctx, cur, rankAdmin, rankSecret)
	if err != nil {
		return false, err
	}
	req := &rankpb.FreezeRankGenerationRequest{
		BoardId:              boardID,
		Generation:           rankedBoardGeneration(cur),
		SourceEpoch:          rankedSourceEpoch(cur),
		ExpectedSourceCursor: cur.ExpectedRankCursor,
		TopN:                 100,
		RequestId:            uint64(cur.SeasonId)*1000 + 1,
	}
	if err = serviceauth.Sign(rankpb.RankAdmin_FreezeRankGeneration_FullMethodName, req, "match", rankSecret, uint64(time.Now().UnixMilli())); err != nil {
		return false, err
	}
	resp, err := rankAdmin.FreezeRankGeneration(ctx, req)
	if err != nil {
		return false, err
	}
	if tip := resp.GetErrorMessage().GetId(); tip != 0 && tip != uint32(table.RankError_kRankGenerationClosed) {
		return false, fmt.Errorf("ranked: FreezeRankGeneration rejected season=%d tip=%d", cur.SeasonId, tip)
	}
	return s.finishRolloverStage(ctx, cur.SeasonId, RolloverStageRankDrained, RolloverStageBoardSealed)
}

// rolloverOpenNextSeason 开新赛季。旧季留在 SETTLING(客户端显示「结算中」),名次与荣誉由收尾段在后台发,发完才关季。
// Elo 在 match_rating 里跨季沿用,新季的进度行随各人第一局才建。
func (s *Store) rolloverOpenNextSeason(ctx context.Context, seasonID uint32) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	old, err := scanSeason(tx.QueryRowContext(ctx, "SELECT "+seasonColumns+" FROM match_ranked_season WHERE season_id=? FOR UPDATE", seasonID))
	if err != nil || old.RolloverStage != RolloverStageBoardSealed {
		return false, err
	}
	stamp, err := now(ctx, tx)
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE match_ranked_season SET rollover_stage=?,rollover_cursor_high=0,rollover_cursor_low=0,updated_ms=? WHERE season_id=?",
		RolloverStageNextSeasonOpened, stamp, seasonID); err != nil {
		return false, err
	}
	cat := s.RankedCatalog()
	nextID := seasonID + 1
	startMs := old.EndMs
	if startMs == 0 {
		startMs = stamp
	}
	next := &pb.MatchRankedSeasonRecord{
		SeasonId:       nextID,
		SeasonKey:      fmt.Sprintf("s%d", nextID),
		RankGeneration: uint64(nextID),
		SourceEpoch:    uint64(nextID),
		RuleVersion:    cat.RuleVersion(),
		State:          uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_ACTIVE),
		RolloverStage:  RolloverStageNone,
		StartMs:        startMs,
		EndMs:          startMs + uint64(cat.Rule().GetSeasonDurationDays())*millisPerDay,
		UpdatedMs:      stamp,
	}
	if _, err = tx.ExecContext(ctx, "INSERT IGNORE INTO match_ranked_season("+seasonColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		next.SeasonId, next.SeasonKey, next.RankGeneration, next.SourceEpoch, next.RuleVersion, next.State, next.RolloverStage,
		next.StartMs, next.EndMs, next.RankBoardId, next.ExpectedRankCursor, next.ChampionPlayerId, next.ChampionName, next.ChampionRatingCenti, next.UpdatedMs); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	s.featuredCache.Invalidate()
	logx.Infof("[ranked] season %d is sealed and season %d is open; standings and honors of season %d follow in the background", seasonID, nextID, seasonID)
	return true, nil
}

// ---- 收尾:新赛季已经开着,后台分批做 ----

// finishPreviousSeasons 给让位的旧季收尾,先到期的先做。
func (s *Store) finishPreviousSeasons(ctx context.Context) error {
	for rankedSeasonBudgetLeft(ctx) {
		season, err := scanSeason(s.DB.QueryRowContext(ctx,
			"SELECT "+seasonColumns+" FROM match_ranked_season WHERE state=? AND rollover_stage>=? ORDER BY season_id LIMIT 1",
			uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_SETTLING), RolloverStageNextSeasonOpened))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var advanced bool
		switch season.RolloverStage {
		case RolloverStageNextSeasonOpened:
			advanced, err = s.rolloverKeyStandings(ctx, season)
		case RolloverStageStandingsKeyed:
			advanced, err = s.rolloverGrantHonors(ctx, season)
		case RolloverStageHonorsGranted:
			advanced, err = s.rolloverReleaseReplays(ctx, season)
		}
		if err != nil || !advanced {
			return err
		}
	}
	return nil
}

// rolloverProgress 是收尾当前这一步的进度,与那一批的改动同事务写回赛季行。游标各步含义不同,见 match_authority.proto。
type rolloverProgress struct {
	cursorHigh, cursorLow uint64
	rankedPlayers         uint64 // 最终名次已经发到第几名
}

// rolloverPage 在一个事务里做收尾的一批:锁赛季行、核对还在 stage 这一步,把进度交给 page;page 处理一批、把进度改到这批的最后一行。
// page 读到空页时回 false,表示这一步没有剩下的了。读到空页才算完,不看一页够不够数:中间有人删角会让一页变短。
func (s *Store) rolloverPage(ctx context.Context, seasonID, stage uint32, page func(tx *sql.Tx, at *rolloverProgress) (bool, error)) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current uint32
	at := &rolloverProgress{}
	if err = tx.QueryRowContext(ctx,
		"SELECT rollover_stage,rollover_cursor_high,rollover_cursor_low,ranked_player_count FROM match_ranked_season WHERE season_id=? FOR UPDATE",
		seasonID).Scan(&current, &at.cursorHigh, &at.cursorLow, &at.rankedPlayers); err != nil {
		return false, err
	}
	if current != stage {
		return true, nil // 别的副本已经走到后面的步骤,回去重读赛季行
	}
	more, err := page(tx, at)
	if err != nil || !more {
		return false, err
	}
	if _, err = tx.ExecContext(ctx,
		"UPDATE match_ranked_season SET rollover_cursor_high=?,rollover_cursor_low=?,ranked_player_count=?,updated_ms="+fenceNowMsSQL+" WHERE season_id=?",
		at.cursorHigh, at.cursorLow, at.rankedPlayers, seasonID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

const (
	rankedStandingRatingMax = 1<<20 - 1
	rankedStandingTimeMax   = 1<<44 - 1
)

// rankedStandingKey 把「分高的在前,同分先达到的在前」压成一个升序整数:高 20 位是上限减评分,低 44 位是达成时刻(毫秒)。
// 同键再按玩家 ID。口径与 rank 榜相同(rank/internal/data/scores.go rankIndexOrder);结果恒大于 0,0 留给没亮过段的。
func rankedStandingKey(ratingCenti int64, achievedMs uint64) uint64 {
	rating := uint64(min(max(ratingCenti, 0), rankedStandingRatingMax))
	return (rankedStandingRatingMax-rating)<<44 | min(max(achievedMs, 1), rankedStandingTimeMax)
}

// rolloverKeyStandings 给本季亮过段的玩家算名次排序键,按主键一批批写;写完定榜首。
// 键放进索引以后,下一步顺着索引就是名次,不必把整季读进内存排序。
func (s *Store) rolloverKeyStandings(ctx context.Context, season *pb.MatchRankedSeasonRecord) (bool, error) {
	more, err := s.rolloverPage(ctx, season.SeasonId, RolloverStageNextSeasonOpened, func(tx *sql.Tx, at *rolloverProgress) (bool, error) {
		rows, err := tx.QueryContext(ctx,
			"SELECT player_id,qualified,rating_centi,rank_achieved_ms,qualified_at_ms FROM match_ranked_player_season WHERE season_id=? AND player_id>? ORDER BY player_id LIMIT ? FOR UPDATE",
			season.SeasonId, at.cursorLow, rankedRolloverBatchSize)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		read := false
		var keyed []any
		for rows.Next() {
			var player, achieved, qualifiedAt uint64
			var qualified bool
			var rating int64
			if err = rows.Scan(&player, &qualified, &rating, &achieved, &qualifiedAt); err != nil {
				return false, err
			}
			read, at.cursorLow = true, player
			if !qualified {
				continue
			}
			if achieved == 0 {
				achieved = qualifiedAt
			}
			keyed = append(keyed, season.SeasonId, player, rankedStandingKey(rating, achieved))
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil || len(keyed) == 0 {
			return read, err
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO match_ranked_player_season(season_id,player_id,standing_key) VALUES"+sqlRows(len(keyed)/3, 3)+
				" ON DUPLICATE KEY UPDATE standing_key=VALUES(standing_key)", keyed...)
		return true, err
	})
	if err != nil || more {
		return more, err
	}
	return s.crownRankedChampion(ctx, season)
}

// crownRankedChampion 名次排完以后定榜首:第一名终分到无双才题名,没到就空缺。查名走 RPC,放在事务外。
// 事务里锁住他的赛季行再写:他正好在这时被删了角色,就回去重选;我们先写,删角等这一行放开以后会清掉他的名字(RoleFencePurge)。
func (s *Store) crownRankedChampion(ctx context.Context, season *pb.MatchRankedSeasonRecord) (bool, error) {
	var champion uint64
	var rating int64
	err := s.DB.QueryRowContext(ctx,
		"SELECT player_id,rating_centi FROM match_ranked_player_season WHERE season_id=? AND standing_key>0 ORDER BY standing_key,player_id LIMIT 1",
		season.SeasonId).Scan(&champion, &rating)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	name := ""
	if rating < int64(s.RankedCatalog().Rule().GetTierWushuangCenti()) {
		champion, rating = 0, 0
	} else if s.rankedNameLookup != nil {
		name = s.rankedNameLookup(ctx, champion)
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var stage uint32
	if err = tx.QueryRowContext(ctx, "SELECT rollover_stage FROM match_ranked_season WHERE season_id=? FOR UPDATE", season.SeasonId).Scan(&stage); err != nil {
		return false, err
	}
	if stage != RolloverStageNextSeasonOpened {
		return true, nil
	}
	if champion != 0 {
		err = tx.QueryRowContext(ctx, "SELECT player_id FROM match_ranked_player_season WHERE season_id=? AND player_id=? FOR UPDATE", season.SeasonId, champion).Scan(&champion)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	if _, err = tx.ExecContext(ctx,
		"UPDATE match_ranked_season SET champion_player_id=?,champion_name=?,champion_rating_centi=?,rollover_stage=?,rollover_cursor_high=0,rollover_cursor_low=0,updated_ms="+fenceNowMsSQL+" WHERE season_id=?",
		champion, name, rating, RolloverStageStandingsKeyed, season.SeasonId); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	logx.Infof("[ranked] season %d standings are ordered: champion=%d score=%d", season.SeasonId, champion, rating)
	return true, nil
}

// rolloverGrantHonors 按名次一批批写最终名次、发荣誉:最高段位到云章的发徽章与称号,榜首再加题名。
// 名次接着上一批往下数,已发到第几名与游标同事务推进。
func (s *Store) rolloverGrantHonors(ctx context.Context, season *pb.MatchRankedSeasonRecord) (bool, error) {
	more, err := s.rolloverPage(ctx, season.SeasonId, RolloverStageStandingsKeyed, func(tx *sql.Tx, at *rolloverProgress) (bool, error) {
		stamp, err := now(ctx, tx)
		if err != nil {
			return false, err
		}
		from := max(at.cursorHigh, 1) // 0 是没亮过段的,不排名次
		rows, err := tx.QueryContext(ctx,
			"SELECT player_id,standing_key,peak_tier,honor_bits FROM match_ranked_player_season WHERE season_id=? AND standing_key>=? AND (standing_key>? OR player_id>?) ORDER BY standing_key,player_id LIMIT ? FOR UPDATE",
			season.SeasonId, from, from, at.cursorLow, rankedRolloverBatchSize)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		var standings, rewards []any
		for rows.Next() {
			var player uint64
			var peakTier, honorBits uint32
			if err = rows.Scan(&player, &at.cursorHigh, &peakTier, &honorBits); err != nil {
				return false, err
			}
			at.cursorLow = player
			at.rankedPlayers++
			if code, eligible := rankedHonorTierCode(pb.RankedTier(peakTier)); eligible {
				honorBits |= 1 | 2
				rewards = append(rewards,
					player, season.SeasonId, uint32(pb.RankedRewardKind_RANKED_REWARD_TIER_BADGE), peakTier, season.SeasonKey+"_tier_badge_"+code, stamp,
					player, season.SeasonId, uint32(pb.RankedRewardKind_RANKED_REWARD_TIER_TITLE), peakTier, season.SeasonKey+"_tier_title_"+code, stamp)
			}
			if player == season.ChampionPlayerId {
				honorBits |= 4
				rewards = append(rewards,
					player, season.SeasonId, uint32(pb.RankedRewardKind_RANKED_REWARD_CHAMPION_INSCRIPTION), uint32(pb.RankedTier_RANKED_TIER_WUSHUANG), season.SeasonKey+"_champion_inscription", stamp)
			}
			standings = append(standings, season.SeasonId, player, at.rankedPlayers, honorBits, stamp)
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil || len(standings) == 0 {
			return false, err
		}
		if len(rewards) > 0 {
			if _, err = tx.ExecContext(ctx,
				"INSERT IGNORE INTO match_ranked_reward(player_id,season_id,reward_kind,tier_value,item_code,granted_at_ms) VALUES"+sqlRows(len(rewards)/6, 6), rewards...); err != nil {
				return false, err
			}
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO match_ranked_player_season(season_id,player_id,final_rank,honor_bits,updated_ms) VALUES"+sqlRows(len(standings)/5, 5)+
				" ON DUPLICATE KEY UPDATE final_rank=VALUES(final_rank),honor_bits=VALUES(honor_bits),updated_ms=VALUES(updated_ms)", standings...)
		return true, err
	})
	if err != nil || more {
		return more, err
	}
	return s.finishRolloverStage(ctx, season.SeasonId, RolloverStageStandingsKeyed, RolloverStageHonorsGranted)
}

// rolloverReleaseReplays 放掉本季问道名局、以弱胜强神局给战报加的引用,没有别人引用的正文随之删除;放完关季。
func (s *Store) rolloverReleaseReplays(ctx context.Context, season *pb.MatchRankedSeasonRecord) (bool, error) {
	more, err := s.rolloverPage(ctx, season.SeasonId, RolloverStageHonorsGranted, func(tx *sql.Tx, at *rolloverProgress) (bool, error) {
		rows, err := tx.QueryContext(ctx,
			"SELECT build_key_high,build_key_low,featured_battle_id FROM match_ranked_featured_build WHERE season_id=? AND build_key_high>=? AND (build_key_high>? OR build_key_low>?) ORDER BY build_key_high,build_key_low LIMIT ? FOR UPDATE",
			season.SeasonId, at.cursorHigh, at.cursorHigh, at.cursorLow, rankedRolloverBatchSize)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		read := false
		released := make(map[uint64]uint32)
		keys := []any{season.SeasonId}
		for rows.Next() {
			var battleID uint64
			if err = rows.Scan(&at.cursorHigh, &at.cursorLow, &battleID); err != nil {
				return false, err
			}
			read = true
			if battleID != 0 {
				released[battleID]++
				keys = append(keys, at.cursorHigh, at.cursorLow)
			}
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil || len(released) == 0 {
			return read, err
		}
		if _, err = tx.ExecContext(ctx,
			"UPDATE match_ranked_featured_build SET featured_battle_id=0 WHERE season_id=? AND (build_key_high,build_key_low) IN("+sqlRows(len(keys)/2, 2)+")", keys...); err != nil {
			return false, err
		}
		return true, releaseBattleReportsTx(ctx, tx, released)
	})
	if err != nil || more {
		return more, err
	}
	more, err = s.rolloverPage(ctx, season.SeasonId, RolloverStageHonorsGranted, func(tx *sql.Tx, _ *rolloverProgress) (bool, error) {
		return releaseSeasonUnderdogReplaysTx(ctx, tx, season.SeasonId)
	})
	if err != nil || more {
		return more, err
	}
	res, err := s.DB.ExecContext(ctx, "UPDATE match_ranked_season SET state=?,rollover_stage=?,updated_ms="+fenceNowMsSQL+" WHERE season_id=? AND rollover_stage=?",
		uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_CLOSED), RolloverStageDone, season.SeasonId, RolloverStageHonorsGranted)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err == nil && n > 0 {
		logx.Infof("[ranked] season %d is closed", season.SeasonId)
	}
	return n > 0, err
}

// rankedHonorTierCode 返回赛季封榜起发永久段位徽章与赛季称号的段位码（V2：云章起发）。
func rankedHonorTierCode(tier pb.RankedTier) (string, bool) {
	switch tier {
	case pb.RankedTier_RANKED_TIER_YUNZHANG:
		return "yunzhang", true
	case pb.RankedTier_RANKED_TIER_TIANSHU:
		return "tianshu", true
	case pb.RankedTier_RANKED_TIER_WUSHUANG:
		return "wushuang", true
	default:
		return "", false
	}
}
