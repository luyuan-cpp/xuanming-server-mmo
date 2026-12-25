package authority

// 群仙问道赛按 DAU 1 亿(docs/design/capacity-model-hok-scale.md 的 S3)的做法,设计与取舍见
// docs/design/smoke-only-defect-gates.md 第 7 节 B「锦标赛按 DAU 1 亿复审」:
//   - 切阶段与结算不在一个事务里改完整季:翻阶段只做有界的事,其余由驱动分批扫尾,赛季行记进度,崩了接着做;
//   - 热点计数(助威、预测两边人数、已报名队数)拆成按玩家取模的 64 片,读时求和,不再锁战队行与对局行;
//   - 积分榜、竞猜榜顺着按名次排的索引读一页,不读整季再排序;
//   - 切淘汰赛与海选配对、挂单靠 256 条配对闸互斥,不再锁全部已报名队;结算开工与助威、预测靠 256 条观赛闸互斥。

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"match/internal/tournament"

	pb "proto/match"
	tablepb "shared/generated/pb/table"
)

const (
	// 分片计数的种类(match_tournament_tally.tally_kind)。
	tournamentTallyCheer      uint32 = 1 // 助威数,subject = squad_id
	tournamentTallyPredictA   uint32 = 2 // 预测 A 方的人数,subject = match_id
	tournamentTallyPredictB   uint32 = 3 // 预测 B 方的人数,subject = match_id
	tournamentTallyRegistered uint32 = 4 // 已报名队数,subject = season_id

	// 片数、条数按 S3 峰值定(设计文档同节有推算):一行(一个键)上的锁一次占几毫秒,每秒过一两百个事务,
	// 64 片计数、256 条闸都按 16 段预切在 16 个 Region 上(table_placement.go),要整除 16。
	tournamentTallyShards = 64
	tournamentGateStripes = 256
	tournamentBoardSize   = 50

	// 闸的种类(match_tournament_gate.gate_kind)。
	tournamentGatePairing   uint32 = 1 // 海选配对、挂单 ↔ 切淘汰赛
	tournamentGateSpectator uint32 = 2 // 助威、预测 ↔ 结算开工
	// tournamentStandingsListCap 报名期与海选期的积分榜最多列到第几名:页码翻页靠 OFFSET,越往后读得越多。
	tournamentStandingsListCap = 10000
	// tournamentSweepBatchesPerCall 驱动每拍每种扫尾至多做几批,不一拍把库占满;做不完下一拍接着做。
	// 还受 tournamentAdvanceBudget 的时间预算约束。
	tournamentSweepBatchesPerCall = 20

	// 结算的三步(赛季行 settle_step)。
	tournamentSettleStepMembers     uint32 = 1 // 成员名次奖、参与奖
	tournamentSettleStepCheers      uint32 = 2 // 助威纪念礼
	tournamentSettleStepPredictions uint32 = 3 // 神机竞猜礼
)

// tournamentSweepBatchSize 扫尾、结算与单场预测结算每个事务处理多少行。单测调小它来覆盖跨批接续。
var tournamentSweepBatchSize = 500

// tournamentAdvanceBudget 推进赛季(AdvanceTournamentSeason)一拍里分批的活合计做多久。驱动一拍 10 秒的超时是几步共用的:
// 切阶段、结算那几拍积压再多,也要给后面的释放卡住的开局、BO3 下一局、配对留出时间,不然整个扫尾期间这些都停摆。单测调成 0。
var tournamentAdvanceBudget = 4 * time.Second

// tournamentMayRunBatch 这一拍还能不能再做一批(done 是已做的批数)。每种活每拍至少做一批,预算用完也一拍一批往前走,不会卡住。
func tournamentMayRunBatch(done int, until time.Time) bool {
	return done < tournamentSweepBatchesPerCall && (done == 0 || time.Now().Before(until))
}

func sqlPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// sqlCase 是一条 UPDATE 里按 column 逐行取不同值的 CASE 表达式:n 对「键, 值」占位符。
func sqlCase(column string, n int) string {
	return "CASE " + column + strings.Repeat(" WHEN ? THEN ?", n) + " END"
}

func uint64Args(prefix []any, ids []uint64) []any {
	args := append(make([]any, 0, len(prefix)+len(ids)), prefix...)
	for _, id := range ids {
		args = append(args, id)
	}
	return args
}

// addTournamentTallyTx 给一项计数加减,落在发起者玩家 ID 取模的那一片:同一人前后两次改动落在同一片,片内不会减成负数。
// 与它对应的明细(助威行、预测行、报名)在同一事务里改,计数与明细严格一致。片行是热点,放在事务的最后几条语句里改,锁占得最短。
func addTournamentTallyTx(ctx context.Context, tx *sql.Tx, seasonID, kind uint32, subjectID, actorID uint64, delta int64, stamp uint64) error {
	_, err := tx.ExecContext(ctx,
		"INSERT INTO match_tournament_tally(shard_id,season_id,tally_kind,subject_id,tally_count,updated_ms) VALUES(?,?,?,?,?,?) "+
			"ON DUPLICATE KEY UPDATE tally_count=tally_count+VALUES(tally_count),updated_ms=VALUES(updated_ms)",
		uint32(actorID%tournamentTallyShards), seasonID, kind, subjectID, delta, stamp)
	return err
}

// tournamentShardList 是 0..n-1:片号打头的主键要逐片点查,不按 season_id 扫整张表。
func tournamentShardList(n int) []uint64 {
	ids := make([]uint64, n)
	for i := range ids {
		ids[i] = uint64(i)
	}
	return ids
}

// tournamentTallySums 读一批对象的计数(各片之和);没有计数的对象不在结果里,按 0 算。
func tournamentTallySums(ctx context.Context, q queryer, seasonID, kind uint32, subjectIDs []uint64) (map[uint64]uint32, error) {
	sums := make(map[uint64]uint32, len(subjectIDs))
	if len(subjectIDs) == 0 {
		return sums, nil
	}
	args := append(uint64Args(nil, tournamentShardList(tournamentTallyShards)), seasonID, kind)
	rows, err := q.QueryContext(ctx,
		"SELECT subject_id,CAST(SUM(tally_count) AS SIGNED) FROM match_tournament_tally WHERE shard_id IN("+sqlPlaceholders(tournamentTallyShards)+
			") AND season_id=? AND tally_kind=? AND subject_id IN("+sqlPlaceholders(len(subjectIDs))+") GROUP BY subject_id",
		uint64Args(args, subjectIDs)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uint64
		var sum int64
		if err = rows.Scan(&id, &sum); err != nil {
			return nil, err
		}
		if sum > 0 {
			sums[id] = uint32(sum)
		}
	}
	return sums, rows.Err()
}

// tournamentTallySumFunc 读一批对象的计数。写路径的回包传 tournamentTallySums(事务里读最新值);
// 只给人看的总览与积分榜传 Store.tournamentTallies.sums(副本内缓存)。
type tournamentTallySumFunc func(ctx context.Context, q queryer, seasonID, kind uint32, subjectIDs []uint64) (map[uint64]uint32, error)

const (
	// tournamentTallyCacheTTL 总览与积分榜上的计数在副本内缓存多久。
	tournamentTallyCacheTTL = time.Second
	// tournamentTallyCacheMaxEntries 缓存至多记多少个对象(一条几十字节);超了先清过期的,仍超就整个清空。
	tournamentTallyCacheMaxEntries = 100_000
)

type tournamentTallyCacheKey struct {
	seasonID, kind uint32
	subjectID      uint64
}

type tournamentTallyCacheEntry struct {
	count     uint32
	expiresAt time.Time
}

// tournamentTallyCache 是总览与积分榜读计数的副本内短缓存。一个对象的计数要 64 片点查,一页积分榜连同对阵树几十个对象,
// 就是几千次点查,全压在计数表那 16 个 Region 上;决赛前几百万人刷对阵树、报名期队员每分钟重拉总览时会成读热点。
// 计数只给人看,发奖与判定都按明细行,晚一两秒可以接受。过期的对象只让先到的那一次请求回库,同时到的其余请求照旧值返回:
// 不这样做,热门对象一过期,那一瞬间在读它的几千个请求会一起回库。于是读过一次的对象每个副本每秒至多回库一次,
// 读量随副本数涨,不随请求数涨;头一回读没有旧值可用,同时到的几次各自回库(每个对象每个副本只有这一回)。
// 助威、预测、报名、改阵容这些写路径的回包仍在事务里读最新值。
type tournamentTallyCache struct {
	nowFn  func() time.Time       // 单测替换;nil = time.Now
	loadFn tournamentTallySumFunc // 单测替换;nil = tournamentTallySums

	mu      sync.Mutex
	entries map[tournamentTallyCacheKey]tournamentTallyCacheEntry
}

// sums 与 tournamentTallySums 同样的签名与结果(没有计数的按 0 算):没过期的、已有别的请求去刷新的用缓存,其余一次回库补齐。
func (c *tournamentTallyCache) sums(ctx context.Context, q queryer, seasonID, kind uint32, subjectIDs []uint64) (map[uint64]uint32, error) {
	now := time.Now()
	if c.nowFn != nil {
		now = c.nowFn()
	}
	out := make(map[uint64]uint32, len(subjectIDs))
	var missing []uint64
	c.mu.Lock()
	for _, id := range subjectIDs {
		key := tournamentTallyCacheKey{seasonID, kind, id}
		if e, ok := c.entries[key]; ok {
			out[id] = e.count
			if now.Before(e.expiresAt) {
				continue
			}
			// 先把旧值续一个周期再回库,这期间来的请求都用旧值。回库失败的只有本次请求,下个周期换别人再试。
			e.expiresAt = now.Add(tournamentTallyCacheTTL)
			c.entries[key] = e
		}
		missing = append(missing, id)
	}
	c.mu.Unlock()
	if len(missing) == 0 {
		return out, nil
	}
	load := c.loadFn
	if load == nil {
		load = tournamentTallySums
	}
	loaded, err := load(ctx, q, seasonID, kind, missing)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries)+len(missing) > tournamentTallyCacheMaxEntries {
		for k, e := range c.entries {
			if !now.Before(e.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries)+len(missing) > tournamentTallyCacheMaxEntries {
			c.entries = nil
		}
	}
	if c.entries == nil {
		c.entries = make(map[tournamentTallyCacheKey]tournamentTallyCacheEntry, len(missing))
	}
	for _, id := range missing {
		out[id] = loaded[id]
		c.entries[tournamentTallyCacheKey{seasonID, kind, id}] = tournamentTallyCacheEntry{count: loaded[id], expiresAt: now.Add(tournamentTallyCacheTTL)}
	}
	return out, nil
}

func tournamentRegisteredSquadCount(ctx context.Context, q queryer, sum tournamentTallySumFunc, seasonID uint32) (uint32, error) {
	sums, err := sum(ctx, q, seasonID, tournamentTallyRegistered, []uint64{uint64(seasonID)})
	return sums[uint64(seasonID)], err
}

// fillTournamentCheerCounts 把助威数填进战队视图。
func fillTournamentCheerCounts(ctx context.Context, q queryer, sum tournamentTallySumFunc, seasonID uint32, views ...*pb.TournamentSquadView) error {
	ids := make([]uint64, 0, len(views))
	for _, v := range views {
		if v != nil {
			ids = append(ids, v.SquadId)
		}
	}
	sums, err := sum(ctx, q, seasonID, tournamentTallyCheer, ids)
	if err != nil {
		return err
	}
	for _, v := range views {
		if v != nil {
			v.CheerCount = sums[v.SquadId]
		}
	}
	return nil
}

// tournamentPredictCounts 读一批对局两边各有多少人预测。
func tournamentPredictCounts(ctx context.Context, q queryer, sum tournamentTallySumFunc, seasonID uint32, matchIDs []uint64) (map[uint64]uint32, map[uint64]uint32, error) {
	countA, err := sum(ctx, q, seasonID, tournamentTallyPredictA, matchIDs)
	if err != nil {
		return nil, nil, err
	}
	countB, err := sum(ctx, q, seasonID, tournamentTallyPredictB, matchIDs)
	return countA, countB, err
}

// lockTournamentGateTx 锁 key(战队 ID 或玩家 ID)取模的那一条闸(锁序:赛季 → 闸 → 战队 / 本人的明细行)。
// 闸行第一次用到时插上、之后不删:行不存在时 FOR UPDATE 什么都锁不住(lockRowTx)。
func lockTournamentGateTx(ctx context.Context, tx *sql.Tx, seasonID, kind uint32, key uint64) error {
	var stripe uint32
	return lockRowTx(ctx, tx,
		"SELECT stripe_id FROM match_tournament_gate WHERE stripe_id=? AND season_id=? AND gate_kind=? FOR UPDATE",
		"INSERT INTO match_tournament_gate(stripe_id,season_id,gate_kind) VALUES(?,?,?) ON DUPLICATE KEY UPDATE stripe_id=stripe_id",
		[]any{uint32(key % tournamentGateStripes), seasonID, kind}, &stripe)
}

// lockAllTournamentGatesTx 锁一种闸的全部条:正在做的事务提交了才拿得到,之后来的锁住自己那一条以后读到新状态就不做。
// 一季每种只做一次(切淘汰赛、结算开工)。先把没用过的条补齐,再一条语句全锁上。
func lockAllTournamentGatesTx(ctx context.Context, tx *sql.Tx, seasonID, kind uint32) error {
	gates := make([]any, 0, tournamentGateStripes*3)
	for stripe := uint32(0); stripe < tournamentGateStripes; stripe++ {
		gates = append(gates, stripe, seasonID, kind)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO match_tournament_gate(stripe_id,season_id,gate_kind) VALUES"+
		sqlRows(tournamentGateStripes, 3)+" ON DUPLICATE KEY UPDATE stripe_id=stripe_id", gates...); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT stripe_id FROM match_tournament_gate WHERE stripe_id<? AND season_id=? AND gate_kind=? FOR UPDATE",
		uint32(tournamentGateStripes), seasonID, kind)
	if err != nil {
		return err
	}
	for rows.Next() { // 读到底才算锁全
	}
	return errors.Join(rows.Err(), rows.Close())
}

// lockTournamentSpectatorGateTx 助威、预测落库前锁本人那一条观赛闸,锁住以后重读赛季:结算开工(beginTournamentSettlement)
// 先锁全部观赛闸再翻 settle_step,它提交以前这里拿不到闸,拿到以后读到的就是开工后的赛季,发奖开始以后不会再落一条助威或预测。
// 返回锁住后读到的阶段与结算是否已开工。
func lockTournamentSpectatorGateTx(ctx context.Context, tx *sql.Tx, seasonID uint32, playerID uint64) (stage uint32, settling bool, err error) {
	if err = lockTournamentGateTx(ctx, tx, seasonID, tournamentGateSpectator, playerID); err != nil {
		return 0, false, err
	}
	var settleStep uint32
	err = tx.QueryRowContext(ctx, "SELECT stage,settle_step FROM match_tournament_season WHERE season_id=?", seasonID).Scan(&stage, &settleStep)
	return stage, settleStep > 0, err
}

// tournamentBracketSquadIDs 对阵树里的全部战队:都在第一轮对局的两侧(轮空那侧为 0 不算),至多 16 支,按 ID 升序。
func tournamentBracketSquadIDs(ctx context.Context, q queryer, seasonID uint32) ([]uint64, error) {
	rows, err := q.QueryContext(ctx, "SELECT squad_a_id,squad_b_id FROM match_tournament_match WHERE season_id=? AND phase=? AND round_index=1 AND is_third_place=0",
		seasonID, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uint64
	for rows.Next() {
		var a, b uint64
		if err = rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		for _, id := range []uint64{a, b} {
			if id != 0 {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids, rows.Err()
}

// queryTournamentSquadsByID 按 ID 读一批战队;suffix 接在 IN 条件后(再加条件或 FOR UPDATE),它的参数跟在 ID 之后。
func queryTournamentSquadsByID(ctx context.Context, q queryer, ids []uint64, suffix string, suffixArgs ...any) (map[uint64]*pb.MatchTournamentSquadRecord, error) {
	out := make(map[uint64]*pb.MatchTournamentSquadRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.QueryContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id IN("+sqlPlaceholders(len(ids))+")"+suffix,
		append(uint64Args(nil, ids), suffixArgs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		sq, err := scanTournamentSquad(rows)
		if err != nil {
			return nil, err
		}
		out[sq.SquadId] = sq
	}
	return out, rows.Err()
}

// sweepTournamentDraftSquads 报名截止(翻到海选)以后分批处理草稿队:人数够出战的转已报名,不够的作废,各自待应答的邀请过期。
// 一批一个事务:锁赛季 → 锁这批草稿队 → 改;处理过的队离开草稿状态,下一批从剩下的开始,崩了下一拍接着扫。
// 草稿队加人、退队、应邀、报名都只在报名期做:读到报名期才改的排在翻阶段之前,这里锁住队以后看到的是它们提交后的人数。
// 转已报名的报名时刻记海选开始时刻(截止那一刻),与分到哪一批无关。返回是否扫完;切淘汰赛要等它扫完。
func (s *Store) sweepTournamentDraftSquads(ctx context.Context, seasonID uint32, stamp uint64, until time.Time) (bool, error) {
	for i := 0; tournamentMayRunBatch(i, until); i++ {
		drained := false
		err := s.Fenced(ctx, func() error {
			drained = false
			tx, err := s.DB.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			cur, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", seasonID))
			if err != nil {
				return err
			}
			if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER) {
				drained = cur.Stage > uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER)
				return nil
			}
			rows, err := tx.QueryContext(ctx, "SELECT squad_id,member_count FROM match_tournament_squad WHERE season_id=? AND state=? LIMIT ? FOR UPDATE",
				seasonID, uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT), tournamentSweepBatchSize)
			if err != nil {
				return err
			}
			var registered, disbanded []uint64
			for rows.Next() {
				var id uint64
				var members uint32
				if err = rows.Scan(&id, &members); err != nil {
					rows.Close()
					return err
				}
				if members >= cur.BattleTeamSize {
					registered = append(registered, id)
				} else {
					disbanded = append(disbanded, id)
				}
			}
			rows.Close()
			if err = rows.Err(); err != nil {
				return err
			}
			swept := append(append([]uint64{}, registered...), disbanded...)
			drained = len(swept) < tournamentSweepBatchSize
			if len(swept) == 0 {
				return nil
			}
			if len(registered) > 0 {
				key := tournament.StandingsKey(0, 0, 0, cur.QualifierStartMs, cur.RegistrationStartMs)
				if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,registered_ms=?,standings_key=?,updated_ms=? WHERE squad_id IN("+sqlPlaceholders(len(registered))+")",
					uint64Args([]any{uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED), cur.QualifierStartMs, key, stamp}, registered)...); err != nil {
					return err
				}
				if err = addTournamentTallyTx(ctx, tx, seasonID, tournamentTallyRegistered, uint64(seasonID), 0, int64(len(registered)), stamp); err != nil {
					return err
				}
			}
			if len(disbanded) > 0 {
				if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,updated_ms=? WHERE squad_id IN("+sqlPlaceholders(len(disbanded))+")",
					uint64Args([]any{uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DISBANDED), stamp}, disbanded)...); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_invite SET state=4 WHERE squad_id IN("+sqlPlaceholders(len(swept))+") AND state=1",
				uint64Args(nil, swept)...); err != nil {
				return err
			}
			return tx.Commit()
		})
		if err != nil || drained {
			return drained, err
		}
	}
	return false, nil
}

// sweepTournamentKnockoutRanks 切淘汰赛以后分批扫尾:按海选名次序给对阵树以外的已报名队定名次,并关掉海选与热身没成局的等待单。
// 打满保底场次的接着对阵树往下排(赛季行 knockout_ranked_count 记排到第几名,名次与种子同号);没打满的出局、不定名次。
// 一批一个事务:锁赛季读进度 → 锁这批队 → 关一批等待单 → 改这批队 → 写回进度(锁序:赛季 → 战队 → 对局)。
// 配对闸已挡住新的海选对局与等待单,海选成绩不会再变,按名次序一批批排与一次排完结果相同。
// 返回是否扫完;结算要等它扫完(名次奖按名次发)。
func (s *Store) sweepTournamentKnockoutRanks(ctx context.Context, seasonID uint32, stamp uint64, until time.Time) (bool, error) {
	minPlayed := s.TournamentCatalog().Rule().GetParticipationMinMatches()
	for i := 0; tournamentMayRunBatch(i, until); i++ {
		drained := false
		err := s.Fenced(ctx, func() error {
			drained = false
			tx, err := s.DB.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			cur, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", seasonID))
			if err != nil {
				return err
			}
			if cur.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) {
				drained = cur.Stage > uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT)
				return nil
			}
			rows, err := tx.QueryContext(ctx, "SELECT squad_id,qualifier_played FROM match_tournament_squad WHERE season_id=? AND state=? AND seed_rank=0 ORDER BY standings_key ASC, squad_id ASC LIMIT ? FOR UPDATE",
				seasonID, uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED), tournamentSweepBatchSize)
			if err != nil {
				return err
			}
			type pendingSquad struct {
				squadID uint64
				played  uint32
			}
			var pending []pendingSquad
			for rows.Next() {
				var p pendingSquad
				if err = rows.Scan(&p.squadID, &p.played); err != nil {
					rows.Close()
					return err
				}
				pending = append(pending, p)
			}
			rows.Close()
			if err = rows.Err(); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,finished_ms=?,updated_ms=GREATEST(?,updated_ms+1) WHERE season_id=? AND phase IN(?,?) AND state=? LIMIT ?",
				uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT), stamp, stamp, seasonID,
				uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER), uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP),
				uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT), tournamentSweepBatchSize)
			if err != nil {
				return err
			}
			closed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			drained = closed < int64(tournamentSweepBatchSize) && len(pending) < tournamentSweepBatchSize
			if closed == 0 && len(pending) == 0 {
				return nil
			}
			eliminated := uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED)
			ranked := cur.KnockoutRankedCount
			var rankedIDs, unranked []uint64
			var seedRanks, finalRanks []any // 各是「战队 ID, 名次」相间,供 sqlCase
			for _, p := range pending {
				if p.played < minPlayed {
					unranked = append(unranked, p.squadID)
					continue
				}
				ranked++
				rankedIDs = append(rankedIDs, p.squadID)
				seedRanks = append(seedRanks, p.squadID, ranked)
				finalRanks = append(finalRanks, p.squadID, tournament.FinalRankWithoutKnockout(int(cur.KnockoutTeamCount), int(ranked)))
			}
			if len(rankedIDs) > 0 {
				// 一条语句改完一批:每队一条的话一批五百次往返要一两秒,一拍做不了几批。
				args := append(append([]any{eliminated}, seedRanks...), finalRanks...)
				if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,seed_rank="+sqlCase("squad_id", len(rankedIDs))+",final_rank="+sqlCase("squad_id", len(rankedIDs))+
					",updated_ms=? WHERE squad_id IN("+sqlPlaceholders(len(rankedIDs))+")", uint64Args(append(args, stamp), rankedIDs)...); err != nil {
					return err
				}
			}
			if len(unranked) > 0 {
				if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET state=?,seed_rank=0,final_rank=0,updated_ms=? WHERE squad_id IN("+sqlPlaceholders(len(unranked))+")",
					uint64Args([]any{eliminated, stamp}, unranked)...); err != nil {
					return err
				}
			}
			if ranked != cur.KnockoutRankedCount {
				if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET knockout_ranked_count=?,updated_ms=? WHERE season_id=?", ranked, stamp, seasonID); err != nil {
					return err
				}
			}
			return tx.Commit()
		})
		if err != nil || drained {
			return drained, err
		}
	}
	return false, nil
}

// settleTournamentPredictions 驱动分批结算打完的淘汰赛对局的预测:待结算的按胜者改成命中或未中,命中的给竞猜者行加命中与积分。
// 以前在战果事务里一条 UPDATE 改完整场的预测,一场决赛几百万人预测时战果事务提交不了;挪到这里分批做,战果先落定,
// 榜单按批跟上(每拍每场至多 tournamentSweepBatchesPerCall 批)。双方都缺席判负(没有胜者)的对局不结算预测。
// 返回是否全部结算完,结算整季前要求如此。
func (s *Store) settleTournamentPredictions(ctx context.Context, season *pb.MatchTournamentSeasonRecord, stamp uint64, until time.Time) (bool, error) {
	if season.KnockoutTeamCount == 0 {
		return true, nil
	}
	finished, err := queryTournamentMatches(ctx, s.DB,
		"SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state IN(?,?) AND winner_squad_id>0",
		season.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT),
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED), uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT))
	if err != nil {
		return false, err
	}
	allSettled := true
	for _, m := range finished {
		done := false
		for i := 0; !done && tournamentMayRunBatch(i, until); i++ {
			n, err := s.settleTournamentPredictionBatch(ctx, season, m, stamp)
			if err != nil {
				return false, err
			}
			done = n < tournamentSweepBatchSize
		}
		allSettled = allSettled && done
	}
	return allSettled, nil
}

// settleTournamentPredictionBatch 结算一场对局的一批预测(锁序:预测行 → 竞猜者行,与预测路径相同)。返回这批的行数。
func (s *Store) settleTournamentPredictionBatch(ctx context.Context, season *pb.MatchTournamentSeasonRecord, m *pb.MatchTournamentMatchRecord, stamp uint64) (int, error) {
	var n int
	err := s.Fenced(ctx, func() error {
		n = 0
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		rows, err := tx.QueryContext(ctx, "SELECT player_id,predicted_squad_id FROM match_tournament_prediction WHERE season_id=? AND match_id=? AND result_state=0 LIMIT ? FOR UPDATE",
			season.SeasonId, m.MatchId, tournamentSweepBatchSize)
		if err != nil {
			return err
		}
		var hits, misses []uint64
		for rows.Next() {
			var playerID, predicted uint64
			if err = rows.Scan(&playerID, &predicted); err != nil {
				rows.Close()
				return err
			}
			if predicted == m.WinnerSquadId {
				hits = append(hits, playerID)
			} else {
				misses = append(misses, playerID)
			}
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		n = len(hits) + len(misses)
		if n == 0 {
			return nil
		}
		weight := tournament.PredictionWeightForRound(int(season.KnockoutTeamCount), int(m.RoundIndex), m.IsThirdPlace)
		for _, group := range []struct {
			players []uint64
			result  uint32
			points  uint32
		}{{hits, 1, weight}, {misses, 2, 0}} {
			if len(group.players) == 0 {
				continue
			}
			if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_prediction SET result_state=?,earned_points=?,updated_ms=? WHERE season_id=? AND match_id=? AND player_id IN("+sqlPlaceholders(len(group.players))+")",
				uint64Args([]any{group.result, group.points, stamp, season.SeasonId, m.MatchId}, group.players)...); err != nil {
				return err
			}
		}
		if len(hits) > 0 {
			pRows, err := tx.QueryContext(ctx, "SELECT player_id,hit_count,total_points,last_hit_ms FROM match_tournament_predictor WHERE season_id=? AND player_id IN("+sqlPlaceholders(len(hits))+") FOR UPDATE",
				uint64Args([]any{season.SeasonId}, hits)...)
			if err != nil {
				return err
			}
			type predictorTotals struct {
				playerID     uint64
				hits, points uint32
				lastHitMs    uint64
			}
			var totals []predictorTotals
			for pRows.Next() {
				var t predictorTotals
				if err = pRows.Scan(&t.playerID, &t.hits, &t.points, &t.lastHitMs); err != nil {
					pRows.Close()
					return err
				}
				totals = append(totals, t)
			}
			pRows.Close()
			if err = pRows.Err(); err != nil {
				return err
			}
			var args []any
			for _, t := range totals {
				// 命中时刻取对局落定的时刻,不取这一批结算的时刻:同一场猜中的人不论分到哪一批,同分同场次时排位都一样。
				hitCount, points, lastHitMs := t.hits+1, t.points+weight, max(t.lastHitMs, m.FinishedMs)
				args = append(args, season.SeasonId, t.playerID, "", 0, hitCount, points, lastHitMs,
					tournament.PredictionBoardKey(points, hitCount, lastHitMs, season.RegistrationStartMs), stamp)
			}
			if len(totals) > 0 {
				// 这些行上面都锁住了,一定在,只会走改的那一半:写多行 INSERT 是为了一条语句改完一批,名字与预测场数不动。
				if _, err = tx.ExecContext(ctx, "INSERT INTO match_tournament_predictor(season_id,player_id,player_name,total_predictions,hit_count,total_points,last_hit_ms,board_key,updated_ms) VALUES"+
					sqlRows(len(totals), 9)+" ON DUPLICATE KEY UPDATE hit_count=VALUES(hit_count),total_points=VALUES(total_points),last_hit_ms=VALUES(last_hit_ms),board_key=VALUES(board_key),updated_ms=VALUES(updated_ms)",
					args...); err != nil {
					return err
				}
			}
		}
		return tx.Commit()
	})
	return n, err
}

// tournamentReadyToSettle 淘汰赛阶段能不能结算:决出冠军且季军战打完,或到了强制结算时刻,或没有对阵树。
// 开工以后(settle_step>0)接着做,不再看。切淘汰赛的扫尾与单场预测是否做完由驱动先查。
func (s *Store) tournamentReadyToSettle(ctx context.Context, season *pb.MatchTournamentSeasonRecord, stamp uint64) (bool, error) {
	if season.SettleStep > 0 || season.KnockoutTeamCount == 0 || stamp >= season.SettleStartMs {
		return true, nil
	}
	if season.ChampionSquadId == 0 {
		return false, nil
	}
	var openThird int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_tournament_match WHERE season_id=? AND phase=? AND is_third_place=1 AND state NOT IN(4,5,6)",
		season.SeasonId, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT)).Scan(&openThird); err != nil {
		return false, err
	}
	return openThird == 0, nil
}

// beginTournamentSettlement 结算开工:锁赛季 → 锁全部观赛闸 → 确认淘汰赛对局都已落定 → 翻 settle_step 到第一步。
// 提交以后不会再有新的助威与预测落库(lockTournamentSpectatorGateTx),此前落库的都看得见,发奖按的就是定下来的全集。
// 淘汰赛还有没落定的对局就不开工:它们的结果会改名次。到了结算时刻的都已到期,由 resolveOverdueKnockoutMatches 先裁完。
func (s *Store) beginTournamentSettlement(ctx context.Context, seasonID uint32, stamp uint64) error {
	return s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		season, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", seasonID))
		if err != nil {
			return err
		}
		if season.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) || season.SettleStep > 0 {
			return nil
		}
		if err = lockAllTournamentGatesTx(ctx, tx, seasonID, tournamentGateSpectator); err != nil {
			return err
		}
		if open, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state NOT IN(4,5,6) LIMIT 1 FOR UPDATE",
			seasonID, uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT)); err != nil {
			return err
		} else if open != nil {
			return ErrTournamentGamesInFlight
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET settle_step=?,settle_cursor_player_id=0,updated_ms=? WHERE season_id=?",
			tournamentSettleStepMembers, stamp, seasonID); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// settleTournamentSeasonBatch 结算的一批(开工以后,见 beginTournamentSettlement)。赛季行 settle_step / settle_cursor_player_id
// 记进度:依次给成员发名次奖、给助威了四强的发纪念礼、给命中够数的竞猜者发纪念礼,每步按玩家 ID 升序一批 tournamentSweepBatchSize 人,
// 最后一步扫完在同一事务里翻 SETTLED。奖励行主键 (season_id,player_id,tier_kind) 加 INSERT IGNORE,重做一批不会重发。
// 奖励 ID 由驱动在事务外按批预分配(严禁事务内 RPC),没用完的作废。返回是否已翻到 SETTLED。
func (s *Store) settleTournamentSeasonBatch(ctx context.Context, seasonID uint32, stamp uint64, preallocatedIDs []uint64) (bool, error) {
	settled := false
	err := s.Fenced(ctx, func() error {
		settled = false
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		season, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", seasonID))
		if err != nil {
			return err
		}
		if season.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT) {
			settled = season.Stage == uint32(pb.TournamentStage_TOURNAMENT_STAGE_SETTLED)
			return nil
		}
		if season.SettleStep == 0 {
			// 没开工就发奖会绕过观赛闸,发奖期间还可能落进新的助威与预测。
			return errors.New("tournament: settlement batch before settlement began")
		}
		idIdx := 0
		nextID := func() (uint64, error) {
			if idIdx >= len(preallocatedIDs) || preallocatedIDs[idIdx] == 0 {
				return 0, errors.New("tournament: insufficient pre-allocated reward IDs")
			}
			id := preallocatedIDs[idIdx]
			idIdx++
			return id, nil
		}
		var scanned int
		var lastPlayerID uint64
		switch season.SettleStep {
		case tournamentSettleStepMembers:
			scanned, lastPlayerID, err = s.settleTournamentMemberRewardsTx(ctx, tx, season, stamp, nextID)
		case tournamentSettleStepCheers:
			scanned, lastPlayerID, err = s.settleTournamentCheerRewardsTx(ctx, tx, season, stamp, nextID)
		case tournamentSettleStepPredictions:
			scanned, lastPlayerID, err = s.settleTournamentPredictionRewardsTx(ctx, tx, season, stamp, nextID)
		}
		if err != nil {
			return err
		}
		step, cursor := season.SettleStep, lastPlayerID
		if scanned < tournamentSweepBatchSize {
			step, cursor = step+1, 0
		}
		if step > tournamentSettleStepPredictions {
			_, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET stage=?,settle_step=?,settle_cursor_player_id=0,settled_ms=?,updated_ms=? WHERE season_id=?",
				uint32(pb.TournamentStage_TOURNAMENT_STAGE_SETTLED), tournamentSettleStepPredictions, stamp, stamp, seasonID)
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET settle_step=?,settle_cursor_player_id=?,updated_ms=? WHERE season_id=?",
				step, cursor, stamp, seasonID)
		}
		if err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		settled = step > tournamentSettleStepPredictions
		return nil
	})
	return settled, err
}

// tournamentRewardRows 攒结算一批里的待领奖励,一条多行语句落库:逐条插的话一批五百次往返要一两秒。
// 邮件文案与附件在结算时冻结进行里:领奖重发只读行,同一条奖励的邮件请求恒为同一原件(设计 V1 第七节)。
type tournamentRewardRows struct {
	seasonID uint32
	stamp    uint64
	nextID   func() (uint64, error)
	count    int
	args     []any
}

func (r *tournamentRewardRows) add(playerID uint64, tier *tablepb.TournamentRewardTable, squadID uint64, finalRank uint32) error {
	_, rawAtt, err := tournament.BuildMailAttachments(tier)
	if err != nil {
		return err
	}
	mailTitle, mailBody := tournament.RewardMailText(tier)
	rewardID, err := r.nextID()
	if err != nil {
		return err
	}
	r.count++
	r.args = append(r.args, r.seasonID, playerID, tier.GetTierKind(), rewardID, squadID, finalRank,
		tier.GetId(), tier.GetGoldAmount(), nonNilBytes(rawAtt), tier.GetTitleCode(), tier.GetBadgeCode(),
		uint32(pb.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMABLE), uint64(0), uint64(0), r.stamp, mailTitle, mailBody)
	return nil
}

// insertTx 落库;主键 (season_id,player_id,tier_kind) 已有的跳过,重做一批不会重发。
func (r *tournamentRewardRows) insertTx(ctx context.Context, tx *sql.Tx) error {
	if r.count == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, "INSERT IGNORE INTO match_tournament_reward("+tournamentRewardCols+") VALUES"+
		sqlRows(r.count, strings.Count(tournamentRewardCols, ",")+1), r.args...)
	return err
}

// settleTournamentMemberRewardsTx 结算第一步的一批:按玩家 ID 升序取一批成员,按所在战队的最终名次与海选场次发名次奖或参与奖。
// 赛季中途注销的人还在名册上(全队共有的战绩),不给他发:没有人能领,他的收尾也已经删过奖励,再写一行就一直留着。
// 收尾删奖励之前要锁这一季的赛季行(purgeTournamentTx),本事务也锁着它:收尾先提交,这里看得到墓碑;收尾在后,这里发的它删得到。
// 返回扫过的行数与最后一人的玩家 ID。
func (s *Store) settleTournamentMemberRewardsTx(ctx context.Context, tx *sql.Tx, season *pb.MatchTournamentSeasonRecord, stamp uint64, nextID func() (uint64, error)) (int, uint64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT player_id,squad_id FROM match_tournament_member WHERE season_id=? AND player_id>? ORDER BY player_id ASC LIMIT ?",
		season.SeasonId, season.SettleCursorPlayerId, tournamentSweepBatchSize)
	if err != nil {
		return 0, 0, err
	}
	type memberRow struct{ playerID, squadID uint64 }
	var members []memberRow
	var playerIDs, squadIDs []uint64
	for rows.Next() {
		var m memberRow
		if err = rows.Scan(&m.playerID, &m.squadID); err != nil {
			rows.Close()
			return 0, 0, err
		}
		members = append(members, m)
		playerIDs = append(playerIDs, m.playerID)
		squadIDs = append(squadIDs, m.squadID)
	}
	rows.Close()
	if err = rows.Err(); err != nil || len(members) == 0 {
		return 0, 0, err
	}
	slices.Sort(squadIDs)
	squads, err := queryTournamentSquadsByID(ctx, tx, slices.Compact(squadIDs), "")
	if err != nil {
		return 0, 0, err
	}
	removed, err := removedPlayers(ctx, tx, playerIDs)
	if err != nil {
		return 0, 0, err
	}
	cat := s.TournamentCatalog()
	rewards := tournamentRewardRows{seasonID: season.SeasonId, stamp: stamp, nextID: nextID}
	for _, m := range members {
		sq := squads[m.squadID]
		if removed[m.playerID] || sq == nil || (sq.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED) &&
			sq.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED) &&
			sq.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_CHAMPION)) {
			continue
		}
		tier := cat.RewardForPlacement(sq.FinalRank, sq.QualifierPlayed)
		if tier == nil {
			continue
		}
		if err = rewards.add(m.playerID, tier, sq.SquadId, sq.FinalRank); err != nil {
			return 0, 0, err
		}
	}
	return len(members), members[len(members)-1].playerID, rewards.insertTx(ctx, tx)
}

// settleTournamentCheerRewardsTx 结算第二步的一批:按玩家 ID 升序取一批助威,助威的队进了四强(名次 1..4)的发纪念礼。
func (s *Store) settleTournamentCheerRewardsTx(ctx context.Context, tx *sql.Tx, season *pb.MatchTournamentSeasonRecord, stamp uint64, nextID func() (uint64, error)) (int, uint64, error) {
	cheerTier := s.TournamentCatalog().CheerReward()
	if cheerTier == nil {
		return 0, 0, nil
	}
	topRows, err := tx.QueryContext(ctx, "SELECT squad_id FROM match_tournament_squad WHERE season_id=? AND final_rank BETWEEN 1 AND 4", season.SeasonId)
	if err != nil {
		return 0, 0, err
	}
	top4 := map[uint64]bool{}
	for topRows.Next() {
		var id uint64
		if err = topRows.Scan(&id); err != nil {
			topRows.Close()
			return 0, 0, err
		}
		top4[id] = true
	}
	topRows.Close()
	if err = topRows.Err(); err != nil || len(top4) == 0 {
		return 0, 0, err
	}
	// 锁住这一批助威行再发:助威的人注销时,收尾先删他的助威行、再删奖励(purgeTournamentTx)。不锁的话,它删了还没提交,这里照样读到他,
	// 等它提交以后又写进一条奖励,再没有人去删。
	rows, err := tx.QueryContext(ctx, "SELECT player_id,squad_id FROM match_tournament_cheer WHERE season_id=? AND player_id>? ORDER BY player_id ASC LIMIT ? FOR UPDATE",
		season.SeasonId, season.SettleCursorPlayerId, tournamentSweepBatchSize)
	if err != nil {
		return 0, 0, err
	}
	type cheerRow struct{ playerID, squadID uint64 }
	var cheers []cheerRow
	for rows.Next() {
		var c cheerRow
		if err = rows.Scan(&c.playerID, &c.squadID); err != nil {
			rows.Close()
			return 0, 0, err
		}
		cheers = append(cheers, c)
	}
	rows.Close()
	if err = rows.Err(); err != nil || len(cheers) == 0 {
		return 0, 0, err
	}
	var rewarded []uint64
	rewards := tournamentRewardRows{seasonID: season.SeasonId, stamp: stamp, nextID: nextID}
	for _, c := range cheers {
		if !top4[c.squadID] {
			continue
		}
		if err = rewards.add(c.playerID, cheerTier, c.squadID, 0); err != nil {
			return 0, 0, err
		}
		rewarded = append(rewarded, c.playerID)
	}
	if err = rewards.insertTx(ctx, tx); err != nil {
		return 0, 0, err
	}
	if len(rewarded) > 0 {
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_cheer SET rewarded=1 WHERE season_id=? AND player_id IN("+sqlPlaceholders(len(rewarded))+")",
			uint64Args([]any{season.SeasonId}, rewarded)...); err != nil {
			return 0, 0, err
		}
	}
	return len(cheers), cheers[len(cheers)-1].playerID, nil
}

// settleTournamentPredictionRewardsTx 结算第三步的一批:按玩家 ID 升序取一批竞猜者,累计命中达到门槛的发纪念礼。
func (s *Store) settleTournamentPredictionRewardsTx(ctx context.Context, tx *sql.Tx, season *pb.MatchTournamentSeasonRecord, stamp uint64, nextID func() (uint64, error)) (int, uint64, error) {
	cat := s.TournamentCatalog()
	predTier := cat.PredictionReward()
	if predTier == nil || !cat.Rule().GetPredictionEnabled() {
		return 0, 0, nil
	}
	minHits := cat.Rule().GetPredictionRewardMinHits()
	if minHits == 0 {
		minHits = 2
	}
	// 锁住这一批竞猜者行再发,理由同助威(settleTournamentCheerRewardsTx)。
	rows, err := tx.QueryContext(ctx, "SELECT player_id,hit_count FROM match_tournament_predictor WHERE season_id=? AND player_id>? ORDER BY player_id ASC LIMIT ? FOR UPDATE",
		season.SeasonId, season.SettleCursorPlayerId, tournamentSweepBatchSize)
	if err != nil {
		return 0, 0, err
	}
	type predictorRow struct {
		playerID uint64
		hits     uint32
	}
	var predictors []predictorRow
	for rows.Next() {
		var p predictorRow
		if err = rows.Scan(&p.playerID, &p.hits); err != nil {
			rows.Close()
			return 0, 0, err
		}
		predictors = append(predictors, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil || len(predictors) == 0 {
		return 0, 0, err
	}
	rewards := tournamentRewardRows{seasonID: season.SeasonId, stamp: stamp, nextID: nextID}
	for _, p := range predictors {
		if p.hits < minHits {
			continue
		}
		if err = rewards.add(p.playerID, predTier, 0, 0); err != nil {
			return 0, 0, err
		}
	}
	return len(predictors), predictors[len(predictors)-1].playerID, rewards.insertTx(ctx, tx)
}
