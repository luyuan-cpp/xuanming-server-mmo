package authority

// 群仙问道赛开局生命周期的用例(tournament_launch.go;设计见 docs/design/smoke-only-defect-gates.md 第 7 节 B「第四轮补齐」)。
// 纯函数的用例直接跑;带真库的用例要 MATCH_IT_TIDB,没设则跳过(store_test.go testStore),夹具沿用 tournament_advance_test.go。

import (
	"context"
	"math"
	"testing"

	"match/internal/tournament"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"
)

func TestNextTournamentStampNeverGoesBackwards(t *testing.T) {
	require.Equal(t, uint64(1_000), nextTournamentStamp(1_000, 500))
	require.Equal(t, uint64(1_001), nextTournamentStamp(1_000, 1_000), "同一毫秒里再写一次也要变大:两次就绪不能撞同一个开局意图键")
	require.Equal(t, uint64(1_201), nextTournamentStamp(1_000, 1_200), "这次的库时钟比上次写入慢(换了 TiDB 节点)也不倒退")
}

// 一局没打成之后对局行的样子,每个分支一条(规则见 tournamentReopen 的注释)。
func TestTournamentReopenAfterALostGame(t *testing.T) {
	const stamp, intermissionMs = uint64(10_000), uint64(60_000)
	lineupA, lineupB := tournament.EncodeLineup([]uint64{11, 12, 13}), tournament.EncodeLineup([]uint64{21, 22, 23})
	qualifier, warmup, knockout := pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT
	waiting, intermission, forfeit := pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT
	row := func(phase pb.TournamentMatchPhase, winsA uint32) *pb.MatchTournamentMatchRecord {
		return &pb.MatchTournamentMatchRecord{MatchId: 7, Phase: uint32(phase), SquadAId: 1, SquadBId: 2, LineupA: lineupA, LineupB: lineupB,
			ReadyA: true, ReadyB: true, State: uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE), BattleId: 99,
			ScheduledStartMs: 5_000, UpdatedMs: 9_000, BestOf: 3, WinsA: winsA}
	}
	type want struct {
		state                                            pb.TournamentMatchState
		squadA, squadB                                   uint64
		readyA, readyB                                   bool
		lineupA, lineupB                                 []byte
		intermissionDeadline, scheduledStart, finishedMs uint64
	}
	closed := want{forfeit, 1, 0, true, false, lineupA, []byte{}, 0, 5_000, stamp}
	cases := []struct {
		name             string
		in               *pb.MatchTournamentMatchRecord
		cause            tournamentLostGame
		absentA, absentB bool
		want             want
	}{
		{"海选局没开始、认不出谁缺席:后挂的 B 退出,A 留在原单上", row(qualifier, 0), tournamentLaunchFailed, false, false,
			want{waiting, 1, 0, true, false, lineupA, []byte{}, 0, 5_000, 0}},
		{"海选局没开始、A 缺席:B 接过这张单", row(qualifier, 0), tournamentLaunchFailed, true, false,
			want{waiting, 2, 0, true, false, lineupB, []byte{}, 0, 5_000, 0}},
		{"海选局没开始、两方都缺席:关单", row(qualifier, 0), tournamentLaunchFailed, true, true, closed},
		{"海选作废:关单,由队长重新按开始", row(qualifier, 0), tournamentGameVoided, false, false, closed},
		{"热身没打成:关单", row(warmup, 0), tournamentLaunchFailed, false, false, closed},
		{"淘汰赛首局作废:回等待,两方都撤就绪", row(knockout, 0), tournamentGameVoided, false, false,
			want{waiting, 1, 2, false, false, lineupA, lineupB, 0, 5_000, 0}},
		{"淘汰赛首局没开始、B 缺席:只撤 B 的就绪", row(knockout, 0), tournamentLaunchFailed, false, true,
			want{waiting, 1, 2, true, false, lineupA, lineupB, 0, 5_000, 0}},
		{"淘汰赛首局没开始、认不出谁缺席:两方都撤", row(knockout, 0), tournamentLaunchFailed, false, false,
			want{waiting, 1, 2, false, false, lineupA, lineupB, 0, 5_000, 0}},
		{"淘汰赛局间作废:给满一段换阵时间,开局时刻顺延到换阵结束", row(knockout, 1), tournamentGameVoided, false, false,
			want{intermission, 1, 2, false, false, lineupA, lineupB, stamp + intermissionMs, stamp + intermissionMs, 0}},
		{"淘汰赛局间没开始:15 秒后再试,开局时刻不变", row(knockout, 1), tournamentLaunchFailed, true, false,
			want{intermission, 1, 2, false, false, lineupA, lineupB, stamp + tournamentLaunchRetryMs, 5_000, 0}},
	}
	for _, c := range cases {
		got := tournamentReopen(c.in, c.cause, c.absentA, c.absentB, stamp, intermissionMs)
		require.Equal(t, c.want, want{pb.TournamentMatchState(got.GetState()), got.GetSquadAId(), got.GetSquadBId(), got.GetReadyA(), got.GetReadyB(),
			got.GetLineupA(), got.GetLineupB(), got.GetIntermissionDeadlineMs(), got.GetScheduledStartMs(), got.GetFinishedMs()}, c.name)
		require.Zero(t, got.GetBattleId(), c.name)
		require.Equal(t, stamp, got.GetUpdatedMs(), c.name)
		require.Equal(t, uint64(99), c.in.GetBattleId(), "%s:不改传入的行", c.name)
	}
}

func TestTournamentOverdueWinner(t *testing.T) {
	row := func(winsA, winsB uint32, readyA, readyB bool) *pb.MatchTournamentMatchRecord {
		return &pb.MatchTournamentMatchRecord{SquadAId: 1, SquadBId: 2, WinsA: winsA, WinsB: winsB, ReadyA: readyA, ReadyB: readyB}
	}
	cases := []struct {
		name         string
		m            *pb.MatchTournamentMatchRecord
		seedA, seedB uint32
		winner       uint64
	}{
		{"BO3 打到一半到截止:按已打的胜场判,种子推翻不了比分", row(0, 1, true, false), 1, 2, 2},
		{"胜场相同:只有一方按了就绪,判给按了的一方", row(1, 1, false, true), 1, 2, 2},
		{"都没就绪:种子靠前的胜", row(0, 0, false, false), 2, 1, 2},
		{"都就绪也没打成:种子靠前的胜", row(0, 0, true, true), 1, 3, 1},
		{"A 没有种子:排在后面", row(0, 0, false, false), 0, 4, 2},
		{"B 没有种子:排在后面", row(0, 0, false, false), 4, 0, 1},
	}
	for _, c := range cases {
		winner, loser := tournamentOverdueWinner(c.m, c.seedA, c.seedB)
		require.Equal(t, c.winner, winner, c.name)
		require.Equal(t, 3-c.winner, loser, c.name)
	}
}

func TestTournamentFightersCanFight(t *testing.T) {
	f := &tournamentFighters{
		regions: map[uint64]map[uint32]uint32{1: {10: 30, 20: 50}, 2: {20: 40}, 3: {10: 20}, 4: {20: 60}, 5: {20: 10}},
		busy:    map[uint64]bool{5: true},
	}
	require.True(t, f.canFight([]uint64{1, 2}), "共同机房 20")
	require.True(t, f.canFight([]uint64{1, 2}, []uint64{4}), "两队合起来仍有共同机房 20")
	require.False(t, f.canFight([]uint64{1, 2}, []uint64{3}), "两队没有共同机房")
	require.False(t, f.canFight([]uint64{1, 6}), "6 号没有有效探测")
	require.False(t, f.canFight([]uint64{1, 5}), "5 号的票被别的排队或对局占着")
	require.False(t, f.canFight([]uint64{1, 2}, nil), "空阵容不能开战")
	require.False(t, f.canFight(), "没有阵容不能开战")
	require.True(t, f.probed([]uint64{1, 5}), "撤单只看探测:票被占着的人在线")
	require.False(t, f.probed([]uint64{1, 6}))
	require.False(t, f.probed(nil))
}

func TestTournamentFeederSlots(t *testing.T) {
	third := &pb.MatchTournamentMatchRecord{IsThirdPlace: true, RoundIndex: 3}
	round, slotA, slotB, ok := tournamentFeederSlots(third, 3)
	require.True(t, ok)
	require.Equal(t, []uint32{2, 0, 1}, []uint32{round, slotA, slotB}, "季军战的两个槽位来自两场半决赛的败者")
	_, _, _, ok = tournamentFeederSlots(third, 1)
	require.False(t, ok)
	_, _, _, ok = tournamentFeederSlots(&pb.MatchTournamentMatchRecord{RoundIndex: 1, SlotIndex: 3}, 3)
	require.False(t, ok, "首轮没有上游")
	round, slotA, slotB, ok = tournamentFeederSlots(&pb.MatchTournamentMatchRecord{RoundIndex: 3, SlotIndex: 1}, 3)
	require.True(t, ok)
	require.Equal(t, []uint32{2, 2, 3}, []uint32{round, slotA, slotB})
}

func TestTournamentIntermissionDecision(t *testing.T) {
	const start = uint64(100_000)
	grace := start + tournamentNoShowGraceMs
	require.Equal(t, intermissionLaunch, tournamentIntermissionDecision(true, true, true, start, start))
	require.Equal(t, intermissionRetry, tournamentIntermissionDecision(true, true, false, grace, start), "都能开战却没有共同机房:不判任何一方")
	require.Equal(t, intermissionRetry, tournamentIntermissionDecision(true, false, false, grace-1, start), "宽限期内只重试")
	require.Equal(t, intermissionNoShowB, tournamentIntermissionDecision(true, false, false, grace, start))
	require.Equal(t, intermissionNoShowA, tournamentIntermissionDecision(false, true, false, grace, start))
	require.Equal(t, intermissionRetry, tournamentIntermissionDecision(false, false, false, grace+1_000_000, start), "两方都凑不齐:不判,到本场截止按胜场裁决")
}

// 客户端按赛季视图里的三个玩法开关给不给热身、竞猜、禁脉的按钮:每次只关一个,漏填或填串了都看得出来。
func TestTournamentSeasonViewCarriesTheRuleSwitches(t *testing.T) {
	for off := 0; off < 3; off++ {
		want := [3]bool{off != 0, off != 1, off != 2}
		rule := tournament.DefaultFallback().Rule() // 每次新建的目录,改它不影响别处
		rule.WarmupSparEnabled, rule.PredictionEnabled, rule.LeylineBanEnabled = want[0], want[1], want[2]
		catalog, err := tournament.Build(rule, nil)
		require.NoError(t, err)
		s := &Store{}
		s.SwapTournamentCatalog(catalog)
		view := s.toTournamentSeasonView(&pb.MatchTournamentSeasonRecord{}, 0)
		require.Equal(t, want, [3]bool{view.GetWarmupSparEnabled(), view.GetPredictionEnabled(), view.GetLeylineBanEnabled()})
	}
}

func TestTournamentEntryPairingRules(t *testing.T) {
	qualifier, warmup := pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP
	entry := func(matchID, squadID, targetSquadID uint64) *pb.MatchTournamentMatchRecord {
		return &pb.MatchTournamentMatchRecord{MatchId: matchID, SquadAId: squadID, SquadBId: targetSquadID}
	}
	require.False(t, tournamentEntriesMayPair(qualifier, entry(1, 5, 0), entry(2, 5, 0)), "同一队的两张单")
	require.True(t, tournamentEntriesMayPair(qualifier, entry(1, 5, 0), entry(2, 6, 0)))
	require.True(t, tournamentEntriesMayPair(warmup, entry(1, 5, 0), entry(2, 6, 0)), "两张随机热身单")
	require.True(t, tournamentEntriesMayPair(warmup, entry(1, 5, 6), entry(2, 6, 0)), "定向约战点名的就是对方")
	require.False(t, tournamentEntriesMayPair(warmup, entry(1, 5, 7), entry(2, 6, 0)), "定向约战只配点名的那一队")
	require.False(t, tournamentEntriesMayPair(warmup, entry(1, 5, 0), entry(2, 6, 7)), "对方点名的是别队")

	pool := []*pb.MatchTournamentMatchRecord{entry(1, 5, 0), entry(2, 6, 0), entry(3, 7, 5), entry(4, 8, 0)}
	var order []uint64
	for _, candidate := range tournamentPairCandidates(pool, pool[0]) {
		order = append(order, candidate.GetMatchId())
	}
	require.Equal(t, []uint64{3, 1, 2, 4}, order, "点名约 5 号队的单排最前,其余照读到的次序")

	registration, qualifierStage, knockoutStage := uint32(pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION), uint32(pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER), uint32(pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT)
	require.True(t, tournamentEntryStageOpen(qualifierStage, qualifier))
	require.False(t, tournamentEntryStageOpen(registration, qualifier))
	require.True(t, tournamentEntryStageOpen(registration, warmup))
	require.True(t, tournamentEntryStageOpen(qualifierStage, warmup))
	require.False(t, tournamentEntryStageOpen(knockoutStage, warmup), "淘汰赛开始后不再登记、配对热身")
}

// ---- 真库用例 ----

func tournamentTestLineup(captainID uint64) []uint64 {
	return []uint64{captainID, captainID + 1, captainID + 2}
}

// probeTournamentTestPlayers 给 players 写一份 2 分钟有效的区域探测(机房 1,RTT 50 毫秒),省掉签名探测流程:
// 开局前的筛选(loadTournamentFighters)只读这一行的 payload 与 expires_ms。
func probeTournamentTestPlayers(t *testing.T, s *Store, players ...uint64) {
	t.Helper()
	ctx := context.Background()
	n, err := s.Now(ctx)
	require.NoError(t, err)
	for _, pid := range players {
		grant := &pb.NetworkProbeGrant{PlayerId: pid, PlanId: "tournament-test", SessionBinding: "tournament-test", PhysicalRegion: 1, ExpiresAtMs: n + 120_000}
		payload, err := proto.Marshal(&pb.MatchNetworkProfile{PlanId: "tournament-test", SessionBinding: "tournament-test",
			Receipts: []*pb.NetworkProbeReceipt{{Grant: grant, RttMs: 50, SampleCount: 3, MeasuredAtMs: n, ExpiresAtMs: n + 120_000}}})
		require.NoError(t, err)
		_, err = s.DB.ExecContext(ctx, "INSERT INTO match_network_profile(player_id,payload,expires_ms) VALUES(?,?,?) ON DUPLICATE KEY UPDATE payload=VALUES(payload),expires_ms=VALUES(expires_ms)",
			pid, payload, n+120_000)
		require.NoError(t, err)
	}
}

func tournamentTestMatch(t *testing.T, s *Store, matchID uint64) *pb.MatchTournamentMatchRecord {
	t.Helper()
	m, err := scanTournamentMatch(s.DB.QueryRowContext(context.Background(), "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=?", matchID))
	require.NoError(t, err)
	return m
}

// tournamentTestKnockoutRow 读唯一一行满足 where 的淘汰赛对局(每个用例一个库、一季)。
func tournamentTestKnockoutRow(t *testing.T, s *Store, where string) *pb.MatchTournamentMatchRecord {
	t.Helper()
	m, err := scanTournamentMatch(s.DB.QueryRowContext(context.Background(), "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE phase=? AND "+where,
		uint32(pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT)))
	require.NoError(t, err)
	return m
}

func tournamentTestGameRows(t *testing.T, s *Store, battleID uint64) int {
	t.Helper()
	var count int
	require.NoError(t, s.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM match_tournament_match_game WHERE battle_id=?", battleID).Scan(&count))
	return count
}

func tournamentTestState(t *testing.T, s *Store, matchID uint64) pb.TournamentMatchState {
	t.Helper()
	return pb.TournamentMatchState(tournamentTestMatch(t, s, matchID).GetState())
}

// bindTournamentTestLaunch 走成局事务里的那两步:按意图键锁对局、绑定 battleID。键对不上回 false、不绑定。
func bindTournamentTestLaunch(t *testing.T, s *Store, matchID uint64, gameIndex uint32, readyMs, battleID uint64) bool {
	t.Helper()
	ctx := context.Background()
	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	locked, err := lockTournamentLaunchTx(ctx, tx, &pb.MatchDirectIntentRecord{Kind: DirectKindTournament, OwnerId: matchID, RequestHigh: uint64(gameIndex), RequestLow: readyMs})
	require.NoError(t, err)
	if locked == nil {
		return false
	}
	stamp, err := now(ctx, tx)
	require.NoError(t, err)
	require.NoError(t, bindTournamentLaunchTx(ctx, tx, locked, battleID, stamp))
	require.NoError(t, tx.Commit())
	return true
}

// releaseTournamentTestBattle 走成局侧写 formation→5 的那一步(commitAbortTx、finish):这一局没打成,退回对局。
func releaseTournamentTestBattle(t *testing.T, s *Store, battleID uint64, cause tournamentLostGame, culprits ...uint64) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	stamp, err := now(ctx, tx)
	require.NoError(t, err)
	formation := &pb.MatchFormationRecord{BattleId: battleID, Mode: uint32(pb.MatchMode_MATCH_MODE_SEASON_TOURNAMENT)}
	require.NoError(t, s.releaseTournamentBattleTx(ctx, tx, formation, cause, culprits, stamp))
	require.NoError(t, tx.Commit())
}

// readyTournamentTestQualifier 报名三队(队号 squadBase+1..+3,队长 captainBase、+10、+20)并推进到海选;
// 三队依次挂海选单(单号 matchBase+1..+3),乙队挂单后探测过期(掉线),再为丙队当场配对。返回配出的开局规格。
func readyTournamentTestQualifier(t *testing.T, s *Store, squadBase, captainBase, matchBase uint64) *TournamentLaunchSpec {
	t.Helper()
	ctx := context.Background()
	for i := uint64(0); i < 3; i++ {
		registerTournamentTestSquad(t, s, squadBase+1+i, captainBase+i*10)
		probeTournamentTestPlayers(t, s, tournamentTestLineup(captainBase+i*10)...)
	}
	season := tournamentTestSeason(t, s, captainBase)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetQualifierStartMs(), tournamentTestIDs(matchBase+100)))
	for i := uint64(0); i < 3; i++ {
		view, launch, err := s.PrepareTournamentMatch(ctx, captainBase+i*10, 0, tournamentTestLineup(captainBase+i*10), matchBase+1+i)
		require.NoError(t, err)
		require.Nil(t, launch, "海选挂单只登记,配对另走 PairTournamentEntries")
		require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT, view.GetState())
	}
	_, err := s.DB.ExecContext(ctx, "UPDATE match_network_profile SET expires_ms=1 WHERE player_id IN (?,?,?)", captainBase+10, captainBase+11, captainBase+12)
	require.NoError(t, err)
	specs, err := s.PairTournamentEntries(ctx, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER, squadBase+3)
	require.NoError(t, err)
	require.Len(t, specs, 1)
	return specs[0]
}

// 等待单比一次配对看的张数多:给一支队配的从它那张单往后看、到头绕回来;驱动每次从随机的号看起,多看几次每张都轮得到
// (之前总从最小的号看,排在后面的单再也轮不到)。热身互相点名的、单方点名的两张单隔得再远也看得到。
func TestTournamentWaitingEntriesReachALargePool(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const seasonID, count = uint32(1), uint64(tournamentPairPoolLimit + 50)
	warmup := pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP
	named := map[uint64]uint64{1: 120, 120: 1, 2: 130}
	for squad := uint64(1); squad <= count; squad++ {
		// 生产的对局号是打散在 63 位里的永久 ID,这里也铺满。
		insertPendingFixture(t, s, "match_tournament_match", &pb.MatchTournamentMatchRecord{
			MatchId: squad * (math.MaxInt64 / count), SeasonId: seasonID, Phase: uint32(warmup), SquadAId: squad, SquadBId: named[squad],
			State: uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT)})
	}
	read := func(focusSquadID uint64) map[uint64]bool {
		entries, err := s.waitingTournamentEntries(ctx, seasonID, warmup, focusSquadID)
		require.NoError(t, err)
		squads := map[uint64]bool{}
		for _, m := range entries {
			squads[m.GetSquadAId()] = true
		}
		require.Len(t, squads, len(entries), "一张单只回一次")
		return squads
	}
	require.True(t, read(count)[1], "从最后一张单往后看,绕回开头")
	require.True(t, read(1)[120], "互相点名")
	require.True(t, read(2)[130], "2 号点名 130 号,130 号挂的是随机单")
	require.Empty(t, read(count+1), "没挂单的队没什么可配")
	reached := map[uint64]bool{}
	for range 40 {
		for squad := range read(0) {
			reached[squad] = true
		}
	}
	require.Len(t, reached, int(count), "随机起点:40 次里每张单都轮到过")
}

// 队伍排在 A 位还是 B 位,都找得到自己那场,也都算交过手。两边各有一条索引、各查一次:漏查一边,排在那一边的队就能再开一局,
// 同一个对手也能反复打。
func TestTournamentSquadLookupsCoverBothSides(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const seasonID = uint32(1)
	knockout, qualifier := pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER
	insert := func(matchID uint64, phase pb.TournamentMatchPhase, round uint32, squadA, squadB uint64) {
		t.Helper()
		insertPendingFixture(t, s, "match_tournament_match", &pb.MatchTournamentMatchRecord{
			MatchId: matchID, SeasonId: seasonID, Phase: uint32(phase), RoundIndex: round, SquadAId: squadA, SquadBId: squadB,
			State: uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY)})
	}
	insert(1, knockout, 2, 11, 12)
	insert(2, knockout, 1, 13, 11)
	insert(3, qualifier, 0, 21, 22)

	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	for squad, want := range map[uint64]uint64{
		11: 2, // 两场各在一边,取轮次早的那场
		12: 1, // 只在 B 位
		13: 2, // 只在 A 位
		14: 0, // 没有对局
		21: 0, // 别的阶段的不算
	} {
		m, err := lockSquadTournamentMatchTx(ctx, tx, seasonID, knockout, squad, "2")
		require.NoError(t, err)
		require.Equal(t, want, m.GetMatchId(), "战队 %d", squad)
	}
	require.NoError(t, tx.Rollback())

	// 报名的不超过 4 队时同一对最多打 2 场,谁排在 A 位都算。
	mayPair := func() bool {
		t.Helper()
		tx, err := s.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		squad := func(id uint64) *pb.MatchTournamentSquadRecord {
			return &pb.MatchTournamentSquadRecord{SquadId: id, SeasonId: seasonID, State: uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED)}
		}
		forward, err := s.tournamentSquadsMayPairTx(ctx, tx, &pb.MatchTournamentSeasonRecord{SeasonId: seasonID}, qualifier, squad(21), squad(22))
		require.NoError(t, err)
		reverse, err := s.tournamentSquadsMayPairTx(ctx, tx, &pb.MatchTournamentSeasonRecord{SeasonId: seasonID}, qualifier, squad(22), squad(21))
		require.NoError(t, err)
		require.Equal(t, forward, reverse, "先后不影响结论")
		return forward
	}
	require.True(t, mayPair(), "只打过一场")
	insert(4, qualifier, 0, 22, 21)
	require.False(t, mayPair(), "一场 21 在 A 位、一场 22 在 A 位,已满 2 场")
}

// 海选三张等待单里乙队掉线(探测过期):配对绕过它,甲丙两队配成一场;驱动随后撤掉乙队那张永远配不上的单。
// 之前配对只看池子最前面的单,一张配不上的单会一直挡住后面所有的队。
func TestTournamentQualifierPairsAroundAnOfflineSquad(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	spec := readyTournamentTestQualifier(t, s, 800, 8000, 9_100_000)
	require.Equal(t, uint64(9_100_001), spec.MatchID, "先挂的甲队单做主单")
	require.Equal(t, []uint64{801, 803}, []uint64{spec.SquadAId, spec.SquadBId})
	require.ElementsMatch(t, tournamentTestLineup(8020), spec.TeamB, "丙队的阵容并进主单的 B 方")

	host := tournamentTestMatch(t, s, spec.MatchID)
	require.Equal(t, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY), host.GetState())
	require.Equal(t, host.GetUpdatedMs(), spec.ReadyMs, "就绪时刻就是这次开局的意图键")
	require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT, tournamentTestState(t, s, 9_100_003), "丙队的单并进主单后关掉")
	require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT, tournamentTestState(t, s, 9_100_002))

	require.NoError(t, s.WithdrawOfflineTournamentEntries(ctx))
	require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT, tournamentTestState(t, s, 9_100_002), "掉线队的单被撤")
	require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY, tournamentTestState(t, s, spec.MatchID), "撤单只碰等待单")
}

// 开局只认意图键记下的那次就绪;就绪与在打期间阶段不切。一局开过又作废(ABORT):成局侧在同一事务里把对局退回
// (海选作废关单),删掉没打完的小局行;那一局迟到的结果不再记分。落定以后再推,照常切到淘汰赛。
func TestTournamentVoidedGameReleasesTheMatchAndItsLateResultIsIgnored(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	spec := readyTournamentTestQualifier(t, s, 810, 8100, 9_200_000)
	season := tournamentTestSeason(t, s, 8100)
	ids := tournamentTestIDs(9_200_500)
	const battleID = uint64(77_001)

	require.ErrorIs(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids), ErrTournamentGamesInFlight, "还有对局已就绪:阶段先不切")
	require.False(t, bindTournamentTestLaunch(t, s, spec.MatchID, spec.GameIndex, spec.ReadyMs-1, battleID), "意图键记的不是这次就绪:不绑定")
	require.True(t, bindTournamentTestLaunch(t, s, spec.MatchID, spec.GameIndex, spec.ReadyMs, battleID))
	bound := tournamentTestMatch(t, s, spec.MatchID)
	require.Equal(t, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE), bound.GetState())
	require.Equal(t, battleID, bound.GetBattleId())
	require.Equal(t, 1, tournamentTestGameRows(t, s, battleID))
	require.False(t, bindTournamentTestLaunch(t, s, spec.MatchID, spec.GameIndex, spec.ReadyMs, battleID+1), "已开打:同一个键不会再绑一次")
	require.ErrorIs(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids), ErrTournamentGamesInFlight, "还有对局在打:阶段先不切")
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER, tournamentTestSeason(t, s, 8100).GetStage())

	releaseTournamentTestBattle(t, s, battleID, tournamentGameVoided)
	voided := tournamentTestMatch(t, s, spec.MatchID)
	require.Equal(t, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT), voided.GetState(), "海选作废关单,队长重新按开始")
	require.Zero(t, voided.GetBattleId())
	require.Zero(t, tournamentTestGameRows(t, s, battleID), "没打完的小局行删掉,回放列表不留空局")

	applied, err := s.ApplyTournamentBattleResult(ctx, &kafkapb.BattleResultEvent{BattleId: battleID, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN}, 0)
	require.NoError(t, err)
	require.False(t, applied, "作废那一局迟到的结果不记")
	var played uint32
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT qualifier_played FROM match_tournament_squad WHERE squad_id=?", spec.SquadAId).Scan(&played))
	require.Zero(t, played)

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids))
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, tournamentTestSeason(t, s, 8100).GetStage())
}

// 就绪超时没开出局:驱动按那次就绪释放(认不出谁缺席,后挂的一方退出),键对不上的释放不动它;再次就绪是新的键。
// 绑定开打后发房前失败、确知甲队缺席:甲队退出,丙队接过这张单继续等配对。
func TestTournamentLaunchReleaseDropsOnlyTheAbsentSquad(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	spec := readyTournamentTestQualifier(t, s, 820, 8200, 9_300_000)

	require.NoError(t, s.ReleaseTournamentLaunch(ctx, spec.MatchID, spec.ReadyMs-1))
	require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY, tournamentTestState(t, s, spec.MatchID), "不是这次就绪的释放不动它")

	_, err := s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET updated_ms=updated_ms-? WHERE match_id=?", 2*tournamentStaleReadyMs, spec.MatchID)
	require.NoError(t, err)
	require.NoError(t, s.ReleaseStaleTournamentLaunches(ctx))
	released := tournamentTestMatch(t, s, spec.MatchID)
	require.Equal(t, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT), released.GetState())
	require.Equal(t, uint64(821), released.GetSquadAId())
	require.Zero(t, released.GetSquadBId(), "认不出谁缺席:后挂的一方退出,先挂的留在原单上")

	_, _, err = s.PrepareTournamentMatch(ctx, 8220, 0, tournamentTestLineup(8220), 9_300_004)
	require.NoError(t, err)
	specs, err := s.PairTournamentEntries(ctx, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER, 823)
	require.NoError(t, err)
	require.Len(t, specs, 1)
	again := specs[0]
	require.Equal(t, spec.MatchID, again.MatchID)
	require.Greater(t, again.ReadyMs, released.GetUpdatedMs(), "每次就绪都是新的意图键,释放过的旧意图挡不住它")

	const battleID = uint64(77_002)
	require.True(t, bindTournamentTestLaunch(t, s, again.MatchID, again.GameIndex, again.ReadyMs, battleID))
	releaseTournamentTestBattle(t, s, battleID, tournamentLaunchFailed, 8200)
	reopened := tournamentTestMatch(t, s, again.MatchID)
	require.Equal(t, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT), reopened.GetState())
	require.Equal(t, uint64(823), reopened.GetSquadAId(), "甲队缺席退出,丙队接过这张单")
	require.ElementsMatch(t, tournamentTestLineup(8220), tournament.DecodeLineup(reopened.GetLineupA()))
	require.Zero(t, reopened.GetSquadBId())
	require.Zero(t, tournamentTestGameRows(t, s, battleID))
}

// tournamentTestFinal 报名两队(队号 squadBase+1、+2,队长 captainBase、+10),都打满参与保底场次,推进到淘汰赛:两强直接决赛。
func tournamentTestFinal(t *testing.T, s *Store, squadBase, captainBase, idBase uint64) (*pb.MatchTournamentMatchRecord, *pb.TournamentSeasonView, func(int) ([]uint64, error)) {
	t.Helper()
	ctx := context.Background()
	for i := uint64(0); i < 2; i++ {
		registerTournamentTestSquad(t, s, squadBase+1+i, captainBase+i*10)
	}
	season := tournamentTestSeason(t, s, captainBase)
	ids := tournamentTestIDs(idBase)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetQualifierStartMs(), ids))
	for i := uint64(0); i < 2; i++ {
		setTournamentTestQualifierRecord(t, s, squadBase+1+i, 2, 0, 0)
	}
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids))
	return tournamentTestKnockoutRow(t, s, "is_third_place=0"), season, ids
}

// BO3 打到一半到了截止:按已打的胜场判,种子推翻不了比分(之前按种子判,领先的 2 号种子反被判负)。
func TestTournamentOverdueRulingKeepsTheSeriesScore(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	final, season, ids := tournamentTestFinal(t, s, 910, 9100, 9_500_000)
	_, err := s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET best_of=3,current_game_index=2,wins_b=1,state=? WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION), final.GetMatchId())
	require.NoError(t, err)

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids))
	settled := tournamentTestSeason(t, s, 9100)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_SETTLED, settled.GetStage())
	require.Equal(t, final.GetSquadBId(), settled.GetChampionSquadId(), "B 方 1:0 领先,截止按比分判 B 胜")
}

// 结算时刻还有淘汰赛对局在打:整批先不裁、不结算(ErrTournamentGamesInFlight),那一局落定以后再推照常结算。
func TestTournamentSettleWaitsForKnockoutGamesInFlight(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	final, season, ids := tournamentTestFinal(t, s, 920, 9200, 9_600_000)
	_, err := s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,battle_id=? WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE), uint64(990_002), final.GetMatchId())
	require.NoError(t, err)
	require.ErrorIs(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids), ErrTournamentGamesInFlight)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, tournamentTestSeason(t, s, 9200).GetStage())

	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,battle_id=0 WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT), final.GetMatchId())
	require.NoError(t, err)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids))
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_SETTLED, tournamentTestSeason(t, s, 9200).GetStage())
}

// 截止时上游对局还在打:空着的槽位还会有人来,不能判在场的一方不战而胜(之前会把决赛判给轮空上来的 1 号种子,半决赛白打)。
// 上游落定以后,同一时刻再裁决照常走完。
func TestTournamentOverdueRulingWaitsForAFeederStillInBattle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	squads := []uint64{931, 932, 933}
	for index, squadID := range squads {
		registerTournamentTestSquad(t, s, squadID, uint64(9300+index*10))
	}
	season := tournamentTestSeason(t, s, 9300)
	ids := tournamentTestIDs(9_700_000)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetQualifierStartMs(), ids))
	for _, squadID := range squads {
		setTournamentTestQualifierRecord(t, s, squadID, 2, 0, 0)
	}
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids))

	semi := tournamentTestKnockoutRow(t, s, "round_index=1 AND state=1")
	_, err := s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,battle_id=? WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE), uint64(990_003), semi.GetMatchId())
	require.NoError(t, err)
	final := tournamentTestKnockoutRow(t, s, "round_index=2 AND is_third_place=0")
	require.Equal(t, squads[0], final.GetSquadAId(), "1 号种子首轮轮空,已填进决赛")
	require.Zero(t, final.GetSquadBId())
	require.Less(t, final.GetDeadlineMs(), season.GetSettleStartMs())

	require.NoError(t, s.AdvanceTournamentSeason(ctx, final.GetDeadlineMs(), ids))
	stillOpen := tournamentTestMatch(t, s, final.GetMatchId())
	require.Equal(t, uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT), stillOpen.GetState(), "半决赛还在打:决赛不裁")
	require.Zero(t, stillOpen.GetWinnerSquadId())

	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,battle_id=0 WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT), semi.GetMatchId())
	require.NoError(t, err)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, final.GetDeadlineMs(), ids))
	decided := tournamentTestMatch(t, s, final.GetMatchId())
	require.Equal(t, squads[1], decided.GetSquadBId(), "半决赛到期裁给种子靠前的 2 号")
	require.Equal(t, squads[0], decided.GetWinnerSquadId(), "决赛双方都没就绪:1 号种子胜")
}

// GM 推进把时钟拨到将来(nowOverrideMs)以后,淘汰赛就绪超时照样释放。之前对阵树行的 updated_ms 取拨过的时钟,
// 之后每次写只能 +1,就绪时刻一直落在将来,开局方崩溃后那场对局卡在 READY,结算也一直等它。
func TestTournamentKnockoutReadyTimesOutAfterAGmAdvance(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	final, _, _ := tournamentTestFinal(t, s, 940, 9400, 9_800_000)
	stamp, err := s.Now(ctx)
	require.NoError(t, err)
	require.LessOrEqual(t, final.GetUpdatedMs(), stamp, "行版本取库时钟,不随 GM 拨过的时钟落到将来")
	for _, captain := range []uint64{9400, 9410} {
		probeTournamentTestPlayers(t, s, tournamentTestLineup(captain)...)
	}
	_, _, err = s.PrepareTournamentMatch(ctx, 9400, 0, tournamentTestLineup(9400), 0)
	require.NoError(t, err)
	_, launch, err := s.PrepareTournamentMatch(ctx, 9410, 0, tournamentTestLineup(9410), 0)
	require.NoError(t, err)
	require.NotNil(t, launch, "两方都就绪:转 READY")

	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET updated_ms=updated_ms-? WHERE match_id=?", 2*tournamentStaleReadyMs, final.GetMatchId())
	require.NoError(t, err)
	require.NoError(t, s.ReleaseStaleTournamentLaunches(ctx))
	require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT, tournamentTestState(t, s, final.GetMatchId()), "就绪超时释放,队长重新按开始")
}

// 草稿队有人退队:本队热身等待单记着旧阵容,关单,队长按新名单重新按开始。之前单还挂着,配对只复核队的状态与人数,
// 四人队走一个还够三人,就会把已经走了的人(可能已进了别的队)拉进热身。
func TestTournamentLeavingMemberClosesTheSquadWarmupEntry(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const squadID, captain, entryID = uint64(950), uint64(9500), uint64(9_900_001)
	_, err := s.CreateTournamentSquad(ctx, captain, "队长9500", 1, "热身队950", 1, squadID)
	require.NoError(t, err)
	joinTournamentTestSquad(t, s, squadID, captain, captain+1, captain+2, captain+3)
	probeTournamentTestPlayers(t, s, tournamentTestLineup(captain)...)
	view, err := s.PrepareTournamentWarmup(ctx, captain, 0, battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_UNSPECIFIED, tournamentTestLineup(captain), entryID)
	require.NoError(t, err)
	require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT, view.GetState())

	_, _, err = s.LeaveTournamentSquad(ctx, captain+1, 0)
	require.NoError(t, err)
	require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FORFEIT, tournamentTestState(t, s, entryID), "阵容里有人走了:热身单关掉")
}

// 热身的配对和结果不等战队行的锁:切淘汰赛、分批扫尾用一条语句锁一批战队,热身要是逐支锁两队,两边会各锁着一支等对方(死锁)。
// 两队的行被另一笔事务一直锁着,配对、入账仍要成功;原来等满 1 秒报锁等待超时。
func TestTournamentWarmupDoesNotWaitForSquadLocks(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const squadA, squadB, captainA, captainB, entryA, battleID = uint64(960), uint64(961), uint64(9600), uint64(9610), uint64(9_970_001), uint64(77_201)
	for i, captain := range []uint64{captainA, captainB} {
		registerTournamentTestSquad(t, s, squadA+uint64(i), captain)
		probeTournamentTestPlayers(t, s, tournamentTestLineup(captain)...)
		_, err := s.PrepareTournamentWarmup(ctx, captain, 0, battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_UNSPECIFIED, tournamentTestLineup(captain), entryA+uint64(i))
		require.NoError(t, err)
	}
	holder, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer holder.Rollback()
	for _, squad := range []uint64{squadA, squadB} {
		var locked uint64
		require.NoError(t, holder.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", squad).Scan(&locked))
	}

	specs, err := s.PairTournamentEntries(ctx, pb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP, squadB)
	require.NoError(t, err)
	require.Len(t, specs, 1)
	require.True(t, bindTournamentTestLaunch(t, s, specs[0].MatchID, specs[0].GameIndex, specs[0].ReadyMs, battleID))
	result := &kafkapb.BattleResultEvent{BattleId: battleID, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN}
	applied, err := s.ApplyTournamentBattleResult(ctx, result, 0)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED, tournamentTestState(t, s, specs[0].MatchID))
	applied, err = s.ApplyTournamentBattleResult(ctx, result, 0)
	require.NoError(t, err)
	require.False(t, applied, "重投的结果不再入账")
}

// 助威猜的是谁进四强:淘汰赛排好对阵树、还没开打时可以投,有一局开打以后就关(之前到结算前都能投,只剩四队时投谁都中)。
// 总览与积分榜给客户端的 cheer_window_open 与助威入口是同一个判定:入口收的时候它开着,入口拒的时候它关着
// (之前客户端自己推规则,总览卡在封盘以后仍显示「去选队助威」)。
func TestTournamentCheerClosesOnceTheKnockoutStarts(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	final, season, _ := tournamentTestFinal(t, s, 960, 9600, 9_910_000)
	cheerWindowOpen := func() (overviewOpen, standingsOpen bool) {
		standings, err := s.ListTournamentStandings(ctx, season.GetSeasonId(), 96_003, 1, 20)
		require.NoError(t, err)
		return tournamentTestSeason(t, s, 96_003).GetCheerWindowOpen(), standings.GetSeason().GetCheerWindowOpen()
	}
	overviewOpen, standingsOpen := cheerWindowOpen()
	require.True(t, overviewOpen)
	require.True(t, standingsOpen)

	// 赛事总开关关着时入口拒(ensureTournamentOpen),字段也得关着。
	switchedOn := s.TournamentCatalog()
	rule := tournament.DefaultFallback().Rule() // 每次新建的目录,改它不影响别处
	rule.Enabled = false
	switchedOff, err := tournament.Build(rule, nil)
	require.NoError(t, err)
	s.SwapTournamentCatalog(switchedOff)
	_, err = s.CheerTournamentSquad(ctx, 96_001, final.GetSquadAId())
	require.ErrorIs(t, err, ErrTournamentNotOpen)
	overviewOpen, standingsOpen = cheerWindowOpen()
	require.False(t, overviewOpen, "总开关关着:总览不说收助威")
	require.False(t, standingsOpen, "总开关关着:积分榜不说收助威")
	s.SwapTournamentCatalog(switchedOn)

	count, err := s.CheerTournamentSquad(ctx, 96_001, final.GetSquadAId())
	require.NoError(t, err, "对阵树排好、还没开打:可以助威")
	require.Equal(t, uint32(1), count)

	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,battle_id=? WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE), uint64(990_004), final.GetMatchId())
	require.NoError(t, err)
	_, err = s.CheerTournamentSquad(ctx, 96_002, final.GetSquadAId())
	require.ErrorIs(t, err, ErrTournamentStageClosed, "淘汰赛已开打:不再收助威")
	overviewOpen, standingsOpen = cheerWindowOpen()
	require.False(t, overviewOpen, "总览卡不再显示「去选队助威」")
	require.False(t, standingsOpen, "列表页不再显示助威按钮")
}

// 预测开战即锁,锁整个系列赛:BO3 打完一局、下一局就绪时对局也是 READY,不能借机改投领先的一方。
func TestTournamentPredictionLocksForTheWholeSeries(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	final, _, _ := tournamentTestFinal(t, s, 970, 9700, 9_920_000)
	_, _, err := s.PredictTournamentMatch(ctx, 97_001, "观众", final.GetMatchId(), final.GetSquadAId())
	require.NoError(t, err, "首局开打之前可以预测")

	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET best_of=3,current_game_index=2,wins_b=1,state=? WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY), final.GetMatchId())
	require.NoError(t, err)
	_, _, err = s.PredictTournamentMatch(ctx, 97_001, "观众", final.GetMatchId(), final.GetSquadBId())
	require.ErrorIs(t, err, ErrTournamentPredictionClosed, "第二局就绪时已知第一局结果:不能改投")
}

// 名局录的决赛标记按对阵树规模定:四强对阵树决赛在第 2 轮,第 1 轮的半决赛先打完、决赛还没打时,半决赛不能标成决赛
// (之前按打完的对局里最大的轮次算)。
func TestTournamentHighlightsTagTheFinalByBracketSize(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for i := uint64(0); i < 4; i++ {
		registerTournamentTestSquad(t, s, 981+i, 9800+i*10)
	}
	season := tournamentTestSeason(t, s, 9800)
	ids := tournamentTestIDs(9_930_000)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetQualifierStartMs(), ids))
	for i := uint64(0); i < 4; i++ {
		setTournamentTestQualifierRecord(t, s, 981+i, 2, 0, 0)
	}
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids))
	semi := tournamentTestKnockoutRow(t, s, "round_index=1 AND slot_index=0 AND is_third_place=0")
	_, err := s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,battle_id=?,winner_squad_id=? WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED), uint64(990_005), semi.GetSquadAId(), semi.GetMatchId())
	require.NoError(t, err)

	resp, err := s.LoadTournamentHighlights(ctx, 0)
	require.NoError(t, err)
	require.Len(t, resp.GetHighlights(), 1)
	require.NotEqual(t, pb.TournamentHighlightTag_TOURNAMENT_HIGHLIGHT_TAG_FINAL, resp.GetHighlights()[0].GetTag())
}

// 预测两边人数记在分片计数里(改投从一边挪到另一边、不算新的一场),打完的对局由驱动分批结算,
// 竞猜榜按命中积分读竞猜者行:同分同命中按先到者、再按玩家 ID,没命中的在后。
func TestTournamentPredictionTalliesSettleAndRankTheBoard(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	setTournamentTestBatches(t, 2)
	final, season, ids := tournamentTestFinal(t, s, 990, 9900, 9_940_000)
	const early, late, switcher = uint64(98_001), uint64(98_002), uint64(98_003)
	countA, countB, err := s.PredictTournamentMatch(ctx, early, "早", final.GetMatchId(), final.GetSquadAId())
	require.NoError(t, err)
	require.Equal(t, [2]uint32{1, 0}, [2]uint32{countA, countB})
	_, _, err = s.PredictTournamentMatch(ctx, late, "晚", final.GetMatchId(), final.GetSquadBId())
	require.NoError(t, err)
	_, _, err = s.PredictTournamentMatch(ctx, switcher, "改", final.GetMatchId(), final.GetSquadAId())
	require.NoError(t, err)
	countA, countB, err = s.PredictTournamentMatch(ctx, switcher, "改", final.GetMatchId(), final.GetSquadBId())
	require.NoError(t, err)
	require.Equal(t, [2]uint32{1, 2}, [2]uint32{countA, countB}, "改投从 A 挪到 B")

	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,battle_id=?,winner_squad_id=? WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_FINISHED), uint64(990_006), final.GetSquadBId(), final.GetMatchId())
	require.NoError(t, err)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids))

	board, err := s.LoadTournamentPredictionBoard(ctx, 0, switcher)
	require.NoError(t, err)
	var order []uint64
	for _, entry := range board.GetTopPredictors() {
		order = append(order, entry.GetPlayerId())
	}
	require.Equal(t, []uint64{late, switcher, early}, order)
	require.Equal(t, uint32(2), board.GetMyRank())
	require.Equal(t, uint32(1), board.GetMyHitCount())
	require.Equal(t, uint32(1), board.GetTopPredictors()[1].GetTotalPredictions(), "改投不算新的一场")

	standings, err := s.ListTournamentStandings(ctx, season.GetSeasonId(), switcher, 1, 20)
	require.NoError(t, err)
	require.Len(t, standings.GetKnockoutBracket(), 1)
	require.Equal(t, uint32(1), standings.GetKnockoutBracket()[0].GetPredictCountA())
	require.Equal(t, uint32(2), standings.GetKnockoutBracket()[0].GetPredictCountB())
	require.Equal(t, final.GetSquadBId(), standings.GetKnockoutBracket()[0].GetMyPredictedSquadId())

	// 预测不锁对局行:读到未开战时这一条可能刚被结算(到期裁决当拍就结算)。把对局改回未开战模拟这一刻:已结算的不能改投。
	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET state=?,winner_squad_id=0 WHERE match_id=?",
		uint32(pb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT), final.GetMatchId())
	require.NoError(t, err)
	_, _, err = s.PredictTournamentMatch(ctx, early, "早", final.GetMatchId(), final.GetSquadBId())
	require.ErrorIs(t, err, ErrTournamentPredictionClosed)
}
