package authority

// 群仙问道赛一次开局的生命周期:就绪 → 绑定开打 → 打完,或没打成退回可重开的状态
// (docs/design/smoke-only-defect-gates.md 第 7 节 B「第四轮补齐」,docs/planning/season-team-tournament-v1.md 第九节)。
//
// 对局行的 updated_ms 每写一次都严格变大(nextTournamentStamp;只改 SQL 的写法是 GREATEST(?,updated_ms+1)),既是时刻也是行版本:
// 配对、撤单按它做条件写,不会把别人刚改过的行当成没变。
//
// 一次开局由「双方都就绪的那一刻」标识:对局行转 READY 时写进 updated_ms 的就绪时刻(同一行每次就绪都比上一次大),
// 它就是直接开局意图键的 request_low(logic.launchTournamentSpec)。由此:
//   - 绑定在成局事务里做(completePreparedDirectOnce):对局仍是这次就绪才绑,不是就按过期关掉这次意图;
//   - 每次重开都是新的就绪时刻、新的意图键,作废过的旧意图与旧成局挡不住下一次;
//   - 这一局没打成(ABORT、发房前失败)由成局侧在写 formation→5 的同一事务里把对局退回可重开的状态(releaseTournamentBattleTx);
//     建房前就失败的由发起方按就绪时刻释放(ReleaseTournamentLaunch),发起方中途退出的由驱动兜底(ReleaseStaleTournamentLaunches)。
//
// 不变量:READY 行只由绑定与释放改写;别的写入口只碰 WAITING / INTERMISSION 行,碰到 READY 原样返回。
//
// 锁序(防死锁,改动时照此加锁):玩家护栏副本最先(玩家的每笔写入锁本人那一行,邀请连对方一起、按玩家 ID 升序;成局侧锁参战者),
// 成局侧随后锁 意图 / 成局 → 票;其后 赛季 → 闸(海选配对闸 / 观赛闸,同一事务只锁一种)
// → 战队(squad_id 升序)→ 对局(match_id 升序)→ 小局 → 预测行 / 助威行 → 竞猜者行 → 分片计数(同一事务两片时先 A 后 B,热点放最后)。
// 成局侧事务只锁对局与小局,从不锁赛季与战队;赛季侧事务从不锁成局侧的行。
// 注销清理(tournament_purge.go)也照这个顺序,只有对局行上的 MVP 名字要放在成员行之后改,理由写在那里。
// 结算发奖是 赛季 → 助威行 / 竞猜者行 → 奖励行;注销清理也先删前两种、再删奖励。
// 切淘汰赛、超时裁决和两个分批扫尾用一条语句锁一批战队,先锁哪一支不由我们定。别的事务逐支锁其中两支,就可能各锁着一支等对方(死锁 1213),
// 所以要锁两支战队的事务都先和它们排开:淘汰赛结果、局间开局先锁赛季;海选配对先锁一条配对闸;海选结果两样都不锁,
// 但它那一场还在打,阶段就切不走,而海选期间成批锁的只有草稿队。热身的配对与结果跟谁都排不开,它们不改战队行,就只读不锁:
// 退队、解散会在同一事务里关掉本队的热身等待单,锁住两张等待单、复核状态与版本就够了。
//
// 水平扩展:match 副本无状态,协调全靠这些行与行锁。按下开始的请求落在哪个副本就由哪个副本当场配对、开局;
// 驱动(OwnsWork("tournament:driver"),同一时刻一个副本)只做兜底:整池配对、局间开局、超时释放、撤离线单,它挂了换副本接着跑。

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"

	"match/internal/tournament"

	"google.golang.org/protobuf/proto"
	battlepb "proto/battle"
	pb "proto/match"
)

var (
	// ErrTournamentGamesInFlight:还有对局已就绪或在打,阶段先不切换,等它们落定。驱动当作正常等待,GM 回「对局未就绪」。
	ErrTournamentGamesInFlight = errors.New("tournament: games are still ready or in battle")
	// ErrTournamentFighterNotReady:本队出战阵容里有人此刻不能开战(区域探测过期,或正占着别的排队或对局)。
	ErrTournamentFighterNotReady = errors.New("tournament: a lineup member cannot fight now")
)

const (
	// tournamentLaunchRetryMs:BO3 局间开局没发出去(凑不齐、建房前失败)后,隔这么久再试。
	tournamentLaunchRetryMs uint64 = 15_000
	// tournamentNoShowGraceMs:BO3 下一局过了开局时刻这么久,仍只有一方凑不齐能开战的阵容,那一方这一局判负。
	tournamentNoShowGraceMs uint64 = 30_000
	// tournamentStaleReadyMs:READY 这么久还没绑定开打,说明发起开局的副本没走完(崩溃、超时),驱动按那次就绪释放。
	// 正常开局从就绪到绑定是一两秒;发起方提交了准入却没走完的,准入恢复每 500 毫秒补完一次,也远在这之内。
	tournamentStaleReadyMs uint64 = 30_000
	// tournamentFreshEntryMs:驱动的整池配对不碰这么久之内刚登记或刷新的等待单,留给按下开始的那次请求当场配对、回包带 battle_id。
	tournamentFreshEntryMs uint64 = 2_000
	// tournamentPairPoolLimit:一次配对最多看这么多张等待单,看哪一段见 waitingTournamentEntries。
	tournamentPairPoolLimit = 100
	// tournamentPairRejectLimit:一张单连续被这么多个对手的复核拒掉(交手到上限、单已变)就留到下一轮,配对事务数有上界。
	tournamentPairRejectLimit = 4
)

// tournamentLostGame 一局没打成的原因。
type tournamentLostGame uint8

const (
	tournamentLaunchFailed tournamentLostGame = iota + 1 // 局没开始:开局没发出去,或发房前失败
	tournamentGameVoided                                 // 局开过但作废(ABORT)
)

// nextTournamentStamp 写对局行时的 updated_ms:取库时钟,但严格大于这一行上一次写入。各 TiDB 节点的时钟可能差几毫秒,
// 只取库时钟会让 updated_ms 倒退,两次就绪就可能撞同一个开局意图键、条件写也会认错版本。
func nextTournamentStamp(stamp, previousUpdatedMs uint64) uint64 {
	return max(stamp, previousUpdatedMs+1)
}

// queryTournamentMatchTx 读一行对局;没有这一行回 nil, nil。
func queryTournamentMatchTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (*pb.MatchTournamentMatchRecord, error) {
	m, err := scanTournamentMatch(tx.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return m, err
}

// lockSquadTournamentMatchTx 锁住这支队在某一阶段、处于 states 的那场对局;没有回 nil,有几场取轮次最早的。
// 队伍可能在 A 位也可能在 B 位,两边各有一条 (season_id, 队伍) 索引,所以逐边查:写成一条 squad_a_id=? OR squad_b_id=?,
// 优化器不合并两条索引时,就要在整季的对局里一条条找。两边最多锁本队的两场,本队的行调用方已经锁着。
func lockSquadTournamentMatchTx(ctx context.Context, tx *sql.Tx, seasonID uint32, phase pb.TournamentMatchPhase, squadID uint64, states string) (*pb.MatchTournamentMatchRecord, error) {
	var found *pb.MatchTournamentMatchRecord
	for _, side := range []string{"squad_a_id", "squad_b_id"} {
		m, err := queryTournamentMatchTx(ctx, tx,
			"SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND "+side+"=? AND phase=? AND state IN("+states+") ORDER BY round_index LIMIT 1 FOR UPDATE",
			seasonID, squadID, uint32(phase))
		if err != nil {
			return nil, err
		}
		if m != nil && (found == nil || m.RoundIndex < found.RoundIndex) {
			found = m
		}
	}
	return found, nil
}

// queryTournamentMatches 读多行对局。
func queryTournamentMatches(ctx context.Context, q queryer, query string, args ...any) ([]*pb.MatchTournamentMatchRecord, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.MatchTournamentMatchRecord
	for rows.Next() {
		m, err := scanTournamentMatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// latestTournamentSeason 不加锁读最新一季;还没开过季回 nil。只给驱动与配对作入口判断,写之前各自在事务里复核。
func (s *Store) latestTournamentSeason(ctx context.Context) (*pb.MatchTournamentSeasonRecord, error) {
	season, err := scanTournamentSeason(s.DB.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season ORDER BY season_id DESC LIMIT 1"))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return season, err
}

func (s *Store) tournamentIntermissionMs() uint64 {
	if sec := uint64(s.TournamentCatalog().Rule().GetIntermissionSeconds()); sec > 0 {
		return sec * 1000
	}
	return tournament.DefaultIntermissionSec * 1000
}

// tournamentMatchSquadsTx 取对局两队,按 A、B 返回;0 号槽位回 nil。海选、淘汰赛按 squad_id 升序锁住,热身只读不锁(理由见文件头的锁序)。
func tournamentMatchSquadsTx(ctx context.Context, tx *sql.Tx, phase pb.TournamentMatchPhase, squadAID, squadBID uint64) (*pb.MatchTournamentSquadRecord, *pb.MatchTournamentSquadRecord, error) {
	lock := " FOR UPDATE"
	if phase == pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP {
		lock = ""
	}
	squads := map[uint64]*pb.MatchTournamentSquadRecord{}
	for _, id := range []uint64{min(squadAID, squadBID), max(squadAID, squadBID)} {
		if id == 0 || squads[id] != nil {
			continue
		}
		sq, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=?"+lock, id))
		if err != nil {
			return nil, nil, err
		}
		squads[id] = sq
	}
	return squads[squadAID], squads[squadBID], nil
}

// newTournamentLaunchSpec 由一行刚转 READY 的对局生成开局规格;ReadyMs 取行上的就绪时刻,View 是回给队长的对局视图。
func (s *Store) newTournamentLaunchSpec(m *pb.MatchTournamentMatchRecord, sqA, sqB *pb.MatchTournamentSquadRecord, gameIDs []uint64) *TournamentLaunchSpec {
	spec := &TournamentLaunchSpec{
		MatchID:        m.MatchId,
		SeasonID:       m.SeasonId,
		Phase:          pb.TournamentMatchPhase(m.Phase),
		RoundIndex:     m.RoundIndex,
		BattleConfigID: s.TournamentCatalog().Rule().GetBattleConfigId(),
		TeamA:          tournament.DecodeLineup(m.LineupA),
		TeamB:          tournament.DecodeLineup(m.LineupB),
		BestOf:         max(m.BestOf, 1),
		GameIndex:      max(m.CurrentGameIndex, 1),
		WinsA:          m.WinsA,
		WinsB:          m.WinsB,
		LeylineElement: battlepb.TournamentLeylineElement(m.CurrentLeylineElement),
		SquadAId:       m.SquadAId,
		SquadAEmblemID: tournament.DefaultEmblemID,
		SquadBId:       m.SquadBId,
		SquadBEmblemID: tournament.DefaultEmblemID,
		IsWarmup:       m.Phase == uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP),
		IsThirdPlace:   m.IsThirdPlace,
		ReadyMs:        m.UpdatedMs,
	}
	squads := map[uint64]*pb.MatchTournamentSquadRecord{}
	if sqA != nil {
		spec.SquadAName = sqA.Name
		if tournament.IsValidEmblemID(sqA.EmblemId) {
			spec.SquadAEmblemID = sqA.EmblemId
		}
		squads[sqA.SquadId] = sqA
	}
	if sqB != nil {
		spec.SquadBName = sqB.Name
		if tournament.IsValidEmblemID(sqB.EmblemId) {
			spec.SquadBEmblemID = sqB.EmblemId
		}
		squads[sqB.SquadId] = sqB
	}
	spec.View = s.toTournamentMatchView(m, squads, gameIDs)
	return spec
}

// ---- 能不能开战 ----

// tournamentFighters 一批参赛者此刻的开战条件。只作开局前的筛选;准入事务照样逐人复核(prepareDirectAdmissionTx)。
type tournamentFighters struct {
	regions map[uint64]map[uint32]uint32 // 区域探测有效的人 → 硬延迟内可用的机房及 RTT
	busy    map[uint64]bool              // 票被别的排队或对局占着的人
}

// loadTournamentFighters 一次查出 players 的探测与票(各一条 IN 查询)。
// 刚打完一局的票(COMPLETE,3)不算占着:开局时 releaseFinishedTicket 会先释放它,个人结算没落完的那次开局失败、按就绪时刻退回再试。
func loadTournamentFighters(ctx context.Context, q queryer, players []uint64, stamp uint64, hardLatencyMs uint32) (*tournamentFighters, error) {
	out := &tournamentFighters{regions: map[uint64]map[uint32]uint32{}, busy: map[uint64]bool{}}
	if len(players) == 0 {
		return out, nil
	}
	args := make([]any, len(players))
	for i, pid := range players {
		args[i] = pid
	}
	in := "(?" + strings.Repeat(",?", len(players)-1) + ")"
	rows, err := q.QueryContext(ctx, "SELECT player_id,payload,expires_ms FROM match_network_profile WHERE player_id IN "+in, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var pid, expires uint64
		var raw []byte
		if err = rows.Scan(&pid, &raw, &expires); err != nil {
			rows.Close()
			return nil, err
		}
		if expires <= stamp {
			continue
		}
		// 认不出的探测档案按没探测处理:玩家重新探测即可,不是库的错误。
		if profile, decodeErr := DecodeProfile(raw); decodeErr == nil {
			if lat := Latencies(profile, stamp, hardLatencyMs); len(lat) > 0 {
				out.regions[pid] = lat
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = q.QueryContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id IN "+in, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		ticket, err := scanTicket(rows)
		if err != nil {
			return nil, err
		}
		if ticket != nil && TicketOccupied(ticket) && ticket.State != 3 {
			out.busy[ticket.PlayerId] = true
		}
	}
	return out, rows.Err()
}

// canFight 这几个阵容的人都能开战,而且至少有一个机房对所有人都在硬延迟内。空阵容不能开战。
func (f *tournamentFighters) canFight(lineups ...[]uint64) bool {
	var common map[uint32]bool
	for _, lineup := range lineups {
		if len(lineup) == 0 {
			return false
		}
		for _, pid := range lineup {
			regions, ok := f.regions[pid]
			if !ok || f.busy[pid] {
				return false
			}
			if common == nil {
				common = make(map[uint32]bool, len(regions))
				for region := range regions {
					common[region] = true
				}
				continue
			}
			for region := range common {
				if _, ok := regions[region]; !ok {
					delete(common, region)
				}
			}
		}
	}
	return len(common) > 0
}

// probed 这个阵容的人区域探测都有效。离线超过探测有效期(ProbeTTLSeconds)的人没有,驱动据此撤掉离线队的等待单。
func (f *tournamentFighters) probed(lineup []uint64) bool {
	for _, pid := range lineup {
		if _, ok := f.regions[pid]; !ok {
			return false
		}
	}
	return len(lineup) > 0
}

func tournamentEntryPlayers(entries []*pb.MatchTournamentMatchRecord) []uint64 {
	var players []uint64
	for _, m := range entries {
		players = append(players, tournament.DecodeLineup(m.LineupA)...)
	}
	return players
}

// ---- 没打成:退回可重开的状态 ----

// tournamentReopen 一局没打成之后对局行该是什么样(纯函数,规则由单测锁住):
//   - 海选:局没开始的,缺席的一方退出、另一方留在原等待单上继续等配对(认不出谁缺席就是 B 退出),两方都缺席就关单;
//     作废的关单(作废多在开打十几分钟之后,自动再配会把可能已经走开的人拉进新局,由队长重新按开始)。关单清掉 B,不计这一对的交手。
//   - 热身:关单。
//   - 淘汰赛首局前:回 WAITING;局没开始的只撤缺席一方的就绪(认不出谁缺席就两方都撤),作废的两方都撤。到本场截止仍没打,按截止裁决。
//   - 淘汰赛局间:回 INTERMISSION;局没开始的 15 秒后再试,开局时刻不变(过了开局时刻 30 秒仍只一方凑不齐就判那一局负,见
//     takeDueIntermissionTx);作废的给满一段换阵时间,开局时刻顺延到换阵结束。
func tournamentReopen(m *pb.MatchTournamentMatchRecord, cause tournamentLostGame, absentA, absentB bool, stamp, intermissionMs uint64) *pb.MatchTournamentMatchRecord {
	r := proto.Clone(m).(*pb.MatchTournamentMatchRecord)
	r.BattleId = 0
	r.UpdatedMs = nextTournamentStamp(stamp, m.UpdatedMs)
	switch pb.TournamentMatchPhase(r.Phase) {
	case pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER:
		if cause == tournamentGameVoided || (absentA && absentB) {
			closeTournamentEntry(r, stamp)
			break
		}
		if absentA {
			r.SquadAId, r.LineupA = r.SquadBId, r.LineupB
		}
		r.SquadBId, r.LineupB, r.ReadyA, r.ReadyB = 0, []byte{}, true, false
		r.State = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT)
	case pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT:
		r.ReadyA, r.ReadyB = false, false
		if r.WinsA == 0 && r.WinsB == 0 {
			r.State = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT)
			if cause == tournamentLaunchFailed && absentA != absentB {
				r.ReadyA, r.ReadyB = !absentA, !absentB
			}
			break
		}
		r.State = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION)
		if cause == tournamentGameVoided {
			r.IntermissionDeadlineMs = stamp + intermissionMs
			r.ScheduledStartMs = r.IntermissionDeadlineMs
		} else {
			r.IntermissionDeadlineMs = stamp + tournamentLaunchRetryMs
		}
	default:
		closeTournamentEntry(r, stamp)
	}
	return r
}

func closeTournamentEntry(r *pb.MatchTournamentMatchRecord, stamp uint64) {
	r.State = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT)
	r.SquadBId, r.LineupB, r.ReadyB = 0, []byte{}, false
	r.FinishedMs = stamp
}

func (s *Store) reopenTournamentMatchTx(ctx context.Context, tx *sql.Tx, m *pb.MatchTournamentMatchRecord, cause tournamentLostGame, absentA, absentB bool, stamp uint64) error {
	r := tournamentReopen(m, cause, absentA, absentB, stamp, s.tournamentIntermissionMs())
	_, err := tx.ExecContext(ctx,
		"UPDATE match_tournament_match SET squad_a_id=?,squad_b_id=?,lineup_a=?,lineup_b=?,ready_a=?,ready_b=?,state=?,battle_id=0,scheduled_start_ms=?,intermission_deadline_ms=?,finished_ms=?,updated_ms=? WHERE match_id=?",
		r.SquadAId, r.SquadBId, nonNilBytes(r.LineupA), nonNilBytes(r.LineupB), r.ReadyA, r.ReadyB, r.State,
		r.ScheduledStartMs, r.IntermissionDeadlineMs, r.FinishedMs, r.UpdatedMs, r.MatchId)
	return err
}

// ReleaseTournamentLaunch 这次就绪没开出局(建房前失败、凑不齐人、发起方放弃):按就绪时刻把对局退回可重开的状态。
// 只认这次就绪:对局已绑定开打、已被释放或又就绪了一次,都不动。
func (s *Store) ReleaseTournamentLaunch(ctx context.Context, matchID, readyMs uint64) error {
	return s.Fenced(ctx, func() error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		m, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=? FOR UPDATE", matchID)
		if err != nil || m == nil || m.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY) || m.UpdatedMs != readyMs {
			return err
		}
		if err = s.reopenTournamentMatchTx(ctx, tx, m, tournamentLaunchFailed, false, false, stamp); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// ReleaseStaleTournamentLaunches 驱动兜底:READY 超过 tournamentStaleReadyMs 仍没绑定开打的,按那次就绪释放。
// 释放之后那次开局若才走到成局事务,绑定时对不上就绪时刻、按过期关掉意图,不会开出一局没人认的战斗。
func (s *Store) ReleaseStaleTournamentLaunches(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return nil
	}
	season, err := s.latestTournamentSeason(ctx)
	if err != nil || season == nil {
		return err
	}
	stamp, err := s.Now(ctx)
	if err != nil || stamp < tournamentStaleReadyMs {
		return err
	}
	stale, err := queryTournamentMatches(ctx, s.DB,
		"SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase IN(1,2,3) AND state=? AND updated_ms<=? LIMIT 64",
		season.SeasonId, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY), stamp-tournamentStaleReadyMs)
	if err != nil {
		return err
	}
	for _, m := range stale {
		if err = s.ReleaseTournamentLaunch(ctx, m.MatchId, m.UpdatedMs); err != nil {
			return err
		}
	}
	return nil
}

// releaseTournamentBattleTx 这一局没打成:ABORT(作废)或发房前失败(culprits 是确定缺席的人)。
// 由成局侧在写 formation→5 的同一事务里调用(commitAbortTx、finish),调用方已持 formation 与原票行锁;
// 对局按 battle_id 找,只认仍在打这一局的行,删掉这一局没打完的小局行(回放列表不留空局)。
func (s *Store) releaseTournamentBattleTx(ctx context.Context, tx *sql.Tx, f *pb.MatchFormationRecord, cause tournamentLostGame, culprits []uint64, stamp uint64) error {
	if f == nil || f.BattleId == 0 || pb.MatchMode(f.Mode) != pb.MatchMode_MATCH_MODE_SEASON_TOURNAMENT {
		return nil
	}
	m, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE battle_id=? AND state=? FOR UPDATE",
		f.BattleId, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE))
	if err != nil || m == nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM match_tournament_match_game WHERE battle_id=? AND finished_ms=0", f.BattleId); err != nil {
		return err
	}
	absent := func(lineup []byte) bool {
		for _, pid := range tournament.DecodeLineup(lineup) {
			if slices.Contains(culprits, pid) {
				return true
			}
		}
		return false
	}
	return s.reopenTournamentMatchTx(ctx, tx, m, cause, absent(m.LineupA), absent(m.LineupB), stamp)
}

// ---- 成局事务里的核对与绑定 ----

// lockTournamentLaunchTx 成局事务里锁住这次开局的对局行。它已不是意图键记的那次就绪(释放过、又就绪过、已开打、换了局次)就回 nil,
// 调用方按过期关掉这次意图。
func lockTournamentLaunchTx(ctx context.Context, tx *sql.Tx, intent *pb.MatchDirectIntentRecord) (*pb.MatchTournamentMatchRecord, error) {
	m, err := queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=? FOR UPDATE", intent.OwnerId)
	if err != nil || m == nil {
		return nil, err
	}
	if m.State != uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY) || m.UpdatedMs != intent.RequestLow || uint64(max(m.CurrentGameIndex, 1)) != intent.RequestHigh {
		return nil, nil
	}
	return m, nil
}

// bindTournamentLaunchTx 把这次就绪绑定到刚建的成局:对局转 IN_BATTLE,小局行记下 battle_id(回放与结果幂等都认它)。
func bindTournamentLaunchTx(ctx context.Context, tx *sql.Tx, m *pb.MatchTournamentMatchRecord, battleID, stamp uint64) error {
	if _, err := tx.ExecContext(ctx, "UPDATE match_tournament_match SET battle_id=?,state=?,intermission_deadline_ms=0,updated_ms=? WHERE match_id=?",
		battleID, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE), nextTournamentStamp(stamp, m.UpdatedMs), m.MatchId); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO match_tournament_match_game("+tournamentMatchGameCols+") VALUES(?,?,?,?,?,?,0,0,0) ON DUPLICATE KEY UPDATE battle_id=VALUES(battle_id),leyline_element=VALUES(leyline_element)",
		m.MatchId, max(m.CurrentGameIndex, 1), m.SeasonId, m.Phase, battleID, m.CurrentLeylineElement)
	return err
}

// ---- 海选与热身配对 ----

// waitingTournamentEntries 不加锁读这一季某一阶段的一段等待单,至多 tournamentPairPoolLimit 张。对局号是打散的永久 ID,与挂单先后无关:
//   - 给一支队配(focusSquadID 非 0):从它那张单的号往后读,到头绕回来。同时按开始的队长各看各的一段,不会都去抢号最小的那几张。
//     它自己没有等待单就回空。
//   - 驱动整池兜底与撤离线单(0):从随机的号读起。总从最小的号读,池子一超过这么多张,后面的单就再也轮不到。
//
// 热身的定向约战另外按队补读:点名约它的、以及读到的单里点名约的对手。只靠那一段的话,池子大了互相约好的两队可能谁也看不见谁。
func (s *Store) waitingTournamentEntries(ctx context.Context, seasonID uint32, phase pb.TournamentMatchPhase, focusSquadID uint64) ([]*pb.MatchTournamentMatchRecord, error) {
	var entries []*pb.MatchTournamentMatchRecord
	seen := map[uint64]bool{}
	read := func(where string, args ...any) error {
		found, err := queryTournamentMatches(ctx, s.DB, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE season_id=? AND phase=? AND state=? AND "+where,
			append([]any{seasonID, uint32(phase), uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT)}, args...)...)
		for _, m := range found {
			if !seen[m.MatchId] {
				seen[m.MatchId] = true
				entries = append(entries, m)
			}
		}
		return err
	}
	warmup := phase == pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP
	from := rand.Uint64() >> 1 // 对局号是 63 位
	if focusSquadID != 0 {
		if err := read("squad_a_id=? LIMIT 1", focusSquadID); err != nil || len(entries) == 0 {
			return nil, err
		}
		from = entries[0].MatchId
		if warmup {
			if err := read("squad_b_id=? LIMIT ?", focusSquadID, tournamentPairPoolLimit); err != nil {
				return nil, err
			}
		}
	}
	named := len(entries)
	if err := read("match_id>? ORDER BY match_id ASC LIMIT ?", from, tournamentPairPoolLimit); err != nil {
		return nil, err
	}
	if left := tournamentPairPoolLimit - (len(entries) - named); left > 0 {
		if err := read("match_id<=? ORDER BY match_id ASC LIMIT ?", from, left); err != nil {
			return nil, err
		}
	}
	if warmup {
		var targets []uint64
		for _, m := range entries {
			if m.SquadBId != 0 {
				targets = append(targets, m.SquadBId)
			}
		}
		if len(targets) > 0 { // 一支队至多一张热身等待单
			if err := read("squad_a_id IN("+sqlPlaceholders(len(targets))+")", uint64Args(nil, targets)...); err != nil {
				return nil, err
			}
		}
	}
	return entries, nil
}

// tournamentEntryStageOpen 海选与热身等待单在这个赛季阶段能不能登记、配对:海选只在海选期,热身在报名期与海选期。
func tournamentEntryStageOpen(stage uint32, phase pb.TournamentMatchPhase) bool {
	return stage == uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER) ||
		(phase == pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP && stage == uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION))
}

// tournamentStageTx 重读赛季阶段。海选配对、登记或刷新海选与热身等待单先锁本队那条配对闸(lockTournamentGateTx)
// 再调它:切到淘汰赛的事务先锁赛季、再锁全部配对闸(transitionToKnockout),闸要等它提交才拿得到,拿到以后这里读到的就是
// 新阶段(READ-COMMITTED 每条语句读最新提交),不会按旧阶段再挂一张切阶段后的扫尾关不到的单。淘汰赛备战锁本队以后也调它。
func tournamentStageTx(ctx context.Context, tx *sql.Tx, seasonID uint32) (uint32, error) {
	var stage uint32
	err := tx.QueryRowContext(ctx, "SELECT stage FROM match_tournament_season WHERE season_id=?", seasonID).Scan(&stage)
	return stage, err
}

// tournamentEntriesMayPair 两张等待单在规则上能不能配:不同队;热身的定向约战只配它点名的那一队。
func tournamentEntriesMayPair(phase pb.TournamentMatchPhase, a, b *pb.MatchTournamentMatchRecord) bool {
	if a.SquadAId == 0 || b.SquadAId == 0 || a.SquadAId == b.SquadAId {
		return false
	}
	if phase == pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP {
		return (a.SquadBId == 0 || a.SquadBId == b.SquadAId) && (b.SquadBId == 0 || b.SquadBId == a.SquadAId)
	}
	return true
}

// tournamentPairCandidates 给 a 找对手的顺序:点名约 a 的单在前,其余照读到的次序(waitingTournamentEntries)。
func tournamentPairCandidates(pool []*pb.MatchTournamentMatchRecord, a *pb.MatchTournamentMatchRecord) []*pb.MatchTournamentMatchRecord {
	out := make([]*pb.MatchTournamentMatchRecord, 0, len(pool))
	for _, b := range pool {
		if b.SquadBId == a.SquadAId {
			out = append(out, b)
		}
	}
	for _, b := range pool {
		if b.SquadBId != a.SquadAId {
			out = append(out, b)
		}
	}
	return out
}

// PairTournamentEntries 海选或热身配对:把等待单两两配成双方都能开战、有共同机房的对局,转 READY 并返回开局规格。
// focusSquadID 非 0 只给这一队配(队长按下开始时当场配,回包直接带 battle_id);0 是驱动的整池兜底。
// 在内存里挑对,每一对各开一个事务按锁序复核再写;任何副本都可以调,正确性只靠行锁与复核。
func (s *Store) PairTournamentEntries(ctx context.Context, phase pb.TournamentMatchPhase, focusSquadID uint64) ([]*TournamentLaunchSpec, error) {
	if s == nil || s.DB == nil {
		return nil, nil
	}
	season, err := s.latestTournamentSeason(ctx)
	if err != nil || season == nil {
		return nil, err
	}
	if !tournamentEntryStageOpen(season.Stage, phase) {
		return nil, nil
	}
	stamp, err := s.Now(ctx)
	if err != nil || stamp >= season.KnockoutStartMs {
		return nil, err
	}
	entries, err := s.waitingTournamentEntries(ctx, season.SeasonId, phase, focusSquadID)
	if err != nil {
		return nil, err
	}
	fighters, err := loadTournamentFighters(ctx, s.DB, tournamentEntryPlayers(entries), stamp, s.Config.HardLatencyMs)
	if err != nil {
		return nil, err
	}
	var pool []*pb.MatchTournamentMatchRecord
	for _, m := range entries {
		lineup := tournament.DecodeLineup(m.LineupA)
		if len(lineup) != int(season.BattleTeamSize) || !fighters.canFight(lineup) {
			continue
		}
		// 驱动不碰刚登记或刷新的单:队长正在按开始,由他那次请求当场配对。
		if focusSquadID == 0 && m.UpdatedMs+tournamentFreshEntryMs > stamp {
			continue
		}
		pool = append(pool, m)
	}
	var specs []*TournamentLaunchSpec
	paired := map[uint64]bool{}
	for _, a := range pool {
		if paired[a.MatchId] || (focusSquadID != 0 && a.SquadAId != focusSquadID) {
			continue
		}
		rejected := 0
		for _, b := range tournamentPairCandidates(pool, a) {
			if paired[b.MatchId] || !tournamentEntriesMayPair(phase, a, b) ||
				!fighters.canFight(tournament.DecodeLineup(a.LineupA), tournament.DecodeLineup(b.LineupA)) {
				continue
			}
			host, guest := a, b // 先挂的做主:这一场用它那张单,灵脉也先听它的
			if b.ScheduledStartMs < a.ScheduledStartMs || (b.ScheduledStartMs == a.ScheduledStartMs && b.MatchId < a.MatchId) {
				host, guest = b, a
			}
			spec, err := s.pairTournamentEntriesTx(ctx, season.SeasonId, phase, host, guest)
			if err != nil {
				return specs, err
			}
			if spec != nil {
				paired[a.MatchId], paired[b.MatchId] = true, true
				specs = append(specs, spec)
				break
			}
			if rejected++; rejected >= tournamentPairRejectLimit {
				break
			}
		}
	}
	return specs, nil
}

// pairTournamentEntriesTx 把两张等待单配成一场:取两队(海选按升序锁住,热身只读)→ 锁两张单(升序)→ 复核 → 先挂的一张转 READY(就绪时刻)、后挂的一张关单。
// 复核不过(单已变、队已出局或场次满、同一对交手到上限、阶段已过)回 nil, nil,调用方换下一个对手。
// 与切淘汰赛靠配对闸互斥:锁住闸以后重读阶段,已经切过去就不配,不会在切阶段之后冒出海选对局。
func (s *Store) pairTournamentEntriesTx(ctx context.Context, seasonID uint32, phase pb.TournamentMatchPhase, host, guest *pb.MatchTournamentMatchRecord) (*TournamentLaunchSpec, error) {
	var spec *TournamentLaunchSpec
	err := s.Fenced(ctx, func() error {
		spec = nil
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stamp, err := now(ctx, tx)
		if err != nil {
			return err
		}
		season, err := scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=?", seasonID))
		if err != nil {
			return err
		}
		if stamp >= season.KnockoutStartMs || !tournamentEntryStageOpen(season.Stage, phase) {
			return nil
		}
		// 先锁配对闸再取两队(锁序:赛季 → 配对闸 → 战队),锁住后重读阶段:切淘汰赛锁全部配对闸,
		// 它提交以前这里拿不到闸,拿到以后读到的是新阶段。
		if err = lockTournamentGateTx(ctx, tx, seasonID, tournamentGatePairing, min(host.SquadAId, guest.SquadAId)); err != nil {
			return err
		}
		if stage, err := tournamentStageTx(ctx, tx, seasonID); err != nil || !tournamentEntryStageOpen(stage, phase) {
			return err
		}
		sqHost, sqGuest, err := tournamentMatchSquadsTx(ctx, tx, phase, host.SquadAId, guest.SquadAId)
		if err != nil {
			return err
		}
		rows := map[uint64]*pb.MatchTournamentMatchRecord{}
		for _, id := range []uint64{min(host.MatchId, guest.MatchId), max(host.MatchId, guest.MatchId)} {
			if rows[id], err = queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=? FOR UPDATE", id); err != nil {
				return err
			}
		}
		hostRow, guestRow := rows[host.MatchId], rows[guest.MatchId]
		waiting := uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT)
		for _, pair := range [][2]*pb.MatchTournamentMatchRecord{{hostRow, host}, {guestRow, guest}} {
			if pair[0] == nil || pair[0].State != waiting || pair[0].UpdatedMs != pair[1].UpdatedMs || pair[0].SquadAId != pair[1].SquadAId || pair[0].SquadBId != pair[1].SquadBId {
				return nil
			}
		}
		if ok, err := s.tournamentSquadsMayPairTx(ctx, tx, season, phase, sqHost, sqGuest); err != nil || !ok {
			return err
		}
		hostRow.SquadBId, hostRow.LineupB, hostRow.ReadyB = guestRow.SquadAId, guestRow.LineupA, true
		hostRow.State = uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY)
		if hostRow.CurrentLeylineElement == 0 {
			hostRow.CurrentLeylineElement = guestRow.CurrentLeylineElement // 热身:先挂的一方没选灵脉就用后来者选的
		}
		hostRow.UpdatedMs = nextTournamentStamp(stamp, hostRow.UpdatedMs)
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET squad_b_id=?,lineup_b=?,ready_b=1,state=?,current_leyline_element=?,updated_ms=? WHERE match_id=?",
			hostRow.SquadBId, nonNilBytes(hostRow.LineupB), hostRow.State, hostRow.CurrentLeylineElement, hostRow.UpdatedMs, hostRow.MatchId); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,finished_ms=?,updated_ms=? WHERE match_id=?",
			uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT), stamp, nextTournamentStamp(stamp, guestRow.UpdatedMs), guestRow.MatchId); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		spec = s.newTournamentLaunchSpec(hostRow, sqHost, sqGuest, nil)
		return nil
	})
	return spec, err
}

// tournamentSquadsMayPairTx 取到两队以后复核这一对能不能开打。
// 海选:都已报名、还没排种子(没进淘汰赛)、场次没满,这一对的交手次数没到上限(全服已报名 ≤4 队时 2 场,否则 1 场,防刷分)。
// 热身:草稿或已报名、人数够出战。
func (s *Store) tournamentSquadsMayPairTx(ctx context.Context, tx *sql.Tx, season *pb.MatchTournamentSeasonRecord, phase pb.TournamentMatchPhase, a, b *pb.MatchTournamentSquadRecord) (bool, error) {
	draft, registered := uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT), uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED)
	if phase == pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP {
		for _, sq := range []*pb.MatchTournamentSquadRecord{a, b} {
			if sq == nil || sq.SeasonId != season.SeasonId || (sq.State != draft && sq.State != registered) || sq.MemberCount < season.BattleTeamSize {
				return false, nil
			}
		}
		return true, nil
	}
	maxMatches := s.TournamentCatalog().Rule().GetQualifierMaxMatches()
	for _, sq := range []*pb.MatchTournamentSquadRecord{a, b} {
		if sq == nil || sq.SeasonId != season.SeasonId || sq.State != registered || sq.SeedRank != 0 || sq.QualifierPlayed >= maxMatches {
			return false, nil
		}
	}
	// 只数到 5:要的只是「全服已报名是否不超过 4 队」,不为它数整季上百万支队。
	var registeredCount, met uint32
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM match_tournament_squad WHERE season_id=? AND state=? LIMIT 5) t", season.SeasonId, registered).Scan(&registeredCount); err != nil {
		return false, err
	}
	for _, pair := range [][2]uint64{{a.SquadId, b.SquadId}, {b.SquadId, a.SquadId}} { // 谁在 A 位都算交过手
		var n uint32
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM match_tournament_match WHERE season_id=? AND squad_a_id=? AND squad_b_id=? AND phase=? AND state IN(2,3,4,6)",
			season.SeasonId, pair[0], pair[1], uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER)).Scan(&n); err != nil {
			return false, err
		}
		met += n
	}
	maxMeetings := uint32(1)
	if registeredCount <= 4 {
		maxMeetings = 2
	}
	return met < maxMeetings, nil
}

// WithdrawOfflineTournamentEntries 驱动兜底:撤掉阵容里有人区域探测已过期(离线超过探测有效期)的海选与热身等待单。
// 不撤的话它们占着每次配对看的那一段(tournamentPairPoolLimit)却永远配不上。条件写(state 与 updated_ms 都没变才关),
// 队长刚刷新过的单不动;队长回来重新按开始即可再挂。
func (s *Store) WithdrawOfflineTournamentEntries(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return nil
	}
	season, err := s.latestTournamentSeason(ctx)
	if err != nil || season == nil {
		return err
	}
	if season.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION) && season.Stage != uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER) {
		return nil
	}
	stamp, err := s.Now(ctx)
	if err != nil {
		return err
	}
	for _, phase := range []pb.TournamentMatchPhase{pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP} {
		entries, err := s.waitingTournamentEntries(ctx, season.SeasonId, phase, 0)
		if err != nil {
			return err
		}
		fighters, err := loadTournamentFighters(ctx, s.DB, tournamentEntryPlayers(entries), stamp, s.Config.HardLatencyMs)
		if err != nil {
			return err
		}
		for _, m := range entries {
			if fighters.probed(tournament.DecodeLineup(m.LineupA)) {
				continue
			}
			if err = s.Fenced(ctx, func() error {
				_, e := s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,finished_ms=?,updated_ms=? WHERE match_id=? AND state=? AND updated_ms=?",
					uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT), stamp, nextTournamentStamp(stamp, m.UpdatedMs), m.MatchId,
					uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT), m.UpdatedMs)
				return e
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
