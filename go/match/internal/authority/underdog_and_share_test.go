package authority

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"match/internal/puzzle"
	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"
	"shared/rolefence/fencetest"
)

func TestTrialUnderdogComparisonAndCsvRoundTrip(t *testing.T) {
	csv := formatUint32CSV([]uint32{101, 203, 305, 407, 509}, 4)
	require.Equal(t, "101,203,305,407", csv)
	require.Equal(t, []uint32{101, 203, 305, 407}, parseUint32CSV(csv))
	require.Nil(t, parseUint32CSV(""))

	// 修为分越低越优先；修为相同回合数越少越优先；再相同更早达成优先。
	require.True(t, isBetterTrialUnderdog(1800, 9, 5000, 2100, 5, 1000))
	require.False(t, isBetterTrialUnderdog(2100, 5, 1000, 1800, 9, 5000))
	require.True(t, isBetterTrialUnderdog(1800, 6, 5000, 1800, 7, 1000))
	require.True(t, isBetterTrialUnderdog(1800, 6, 1000, 1800, 6, 2000))
	require.False(t, isBetterTrialUnderdog(1800, 6, 2000, 1800, 6, 2000))
}

func TestRankedUnderdogComparisonOrder(t *testing.T) {
	higherDeficit := &pb.MatchRankedUnderdogBattleRecord{
		BattleId:           102,
		UnderdogDeficitPct: 24,
		WinnerRatingCenti:  152000,
		TotalRounds:        8,
	}
	lowerDeficitHighRating := &pb.MatchRankedUnderdogBattleRecord{
		BattleId:           101,
		UnderdogDeficitPct: 15,
		WinnerRatingCenti:  175000,
		TotalRounds:        5,
	}
	sameDeficitHigherRating := &pb.MatchRankedUnderdogBattleRecord{
		BattleId:           103,
		UnderdogDeficitPct: 24,
		WinnerRatingCenti:  165000,
		TotalRounds:        10,
	}
	require.True(t, isBetterRankedUnderdog(higherDeficit, lowerDeficitHighRating))
	require.True(t, isBetterRankedUnderdog(sameDeficitHigherRating, higherDeficit))
}

func requireReportRefs(t *testing.T, s *Store, want map[uint64]int) {
	t.Helper()
	for battleID, refs := range want {
		require.Equal(t, refs, countRows(t, s, "SELECT ref_count FROM match_battle_report WHERE battle_id=?", battleID), "battle %d", battleID)
	}
}

// 《最低修为破关解法录》一关五席:修为分低的在前,同分回合少的在前,再相同先达成的在前;一人只占一席,更好的成绩才替换。
// 上榜的录像多占一份引用,被替换、被挤出的当场放掉。
func TestTrialUnderdogSolutionsTiDBKeepFiveBest(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	finish := func(battleID, player uint64, power uint32, stamp uint64) {
		t.Helper()
		insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: battleID, RefCount: 1})
		event := &kafkapb.BattleResultEvent{BattleId: battleID, MatchMode: uint32(pb.MatchMode_MATCH_MODE_PVE_SOLO), TotalRounds: 8, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN,
			Settlements: []*battlepb.BattleSettlementData{{PlayerId: player, PlayerDisplayName: fmt.Sprintf("玩家%d", player), EntryPowerScore: power, TrialFacts: &battlepb.BattleTrialJournalFacts{JournalEntryId: 7}}}}
		commitRanked(t, s, func(tx *sql.Tx) error {
			refs := map[uint64]int64{}
			if err := s.recordTrialUnderdogSolutionTx(ctx, tx, &pb.MatchFormationRecord{BattleId: battleID}, event, true, refs, stamp); err != nil {
				return err
			}
			return adjustBattleReportRefCountsTx(ctx, tx, refs)
		})
	}
	requireBoard := func(want ...uint64) {
		t.Helper()
		views, err := s.ListTrialUnderdogSolutions(ctx, 7)
		require.NoError(t, err)
		var players []uint64
		for _, view := range views {
			players = append(players, view.PlayerId)
		}
		require.Equal(t, want, players)
	}
	for player := uint64(1); player <= 5; player++ { // 五人同分同回合,号越大越早达成
		finish(100+player, player, 2000, 1000-player)
	}
	requireBoard(5, 4, 3, 2, 1)
	finish(111, 1, 2100, 2000) // 他自己更差的一局
	finish(112, 1, 1900, 2001) // 更好的一局,换掉 101
	finish(113, 6, 1950, 2002) // 挤掉垫底的 2 号
	finish(114, 7, 2000, 2003) // 同分但最晚,进不来
	requireBoard(1, 6, 5, 4, 3)
	requireReportRefs(t, s, map[uint64]int{101: 1, 102: 1, 103: 2, 104: 2, 105: 2, 111: 1, 112: 2, 113: 2, 114: 1})
}

// 论剑「以弱胜强神局」一季十席:反杀幅度大的在前,再比胜方评分,再比回合少。上榜的录像多占一份引用,挤出的当场放掉;
// 胜方代表已经注销的不写名字。
func TestRankedUnderdogBattlesTiDBKeepTenBest(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const winner, loser, removed = uint64(41), uint64(42), uint64(43)
	insertPendingFixture(t, s, "match_ranked_season", &pb.MatchRankedSeasonRecord{SeasonId: 1, SeasonKey: "s1", State: 1})
	fencetest.Seed(t, ctx, s.DB, removed, "late", 1)
	fencetest.Update(t, ctx, s.DB, removed, "", 2, 0)
	finish := func(battleID, player uint64, deficit, rounds uint32) {
		t.Helper()
		insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: battleID, RefCount: 2})
		event := &kafkapb.BattleResultEvent{BattleId: battleID, TotalRounds: rounds, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN, Settlements: []*battlepb.BattleSettlementData{
			{PlayerId: player, PlayerDisplayName: "以弱胜强", UnderdogDeficitPct: deficit, WornFormalEquipCount: 8, StarterPetTableId: 3},
			{PlayerId: loser, PlayerTeamIndex: 1},
		}}
		commitRanked(t, s, func(tx *sql.Tx) error {
			return s.recordRankedUnderdogBattleTx(ctx, tx, 1, 1, &battlepb.RankedMatchContext{SeasonId: 1, TeamSize: 1}, nil, event, map[uint64]int64{player: 160000}, 1000)
		})
	}
	for i := uint32(1); i <= MaxRankedUnderdogBattlesPerSeason; i++ { // 幅度和评分都相同,越晚的局回合越少
		finish(uint64(100+i), winner, 20, 20-i)
	}
	finish(111, winner, 20, 20)  // 比垫底的还多一回合,进不来
	finish(112, removed, 25, 20) // 幅度最大,挤掉回合最多的 101
	finish(113, winner, 11, 5)   // 幅度不到门槛
	views, err := s.loadTopRankedUnderdogBattles(ctx, 1, MaxRankedUnderdogBattlesPerSeason)
	require.NoError(t, err)
	var battles []uint64
	for _, view := range views {
		battles = append(battles, view.BattleId)
	}
	require.Equal(t, []uint64{112, 110, 109, 108, 107, 106, 105, 104, 103, 102}, battles)
	require.Empty(t, views[0].WinnerPlayerName)
	require.Equal(t, "以弱胜强", views[1].WinnerPlayerName)
	requireReportRefs(t, s, map[uint64]int{101: 2, 102: 3, 110: 3, 111: 2, 112: 3, 113: 2})
}

// 战报分享帖与试炼约战帖同一套规矩:同一局复用同一张,录像只多占一份引用;满十张挤掉最旧的,它占的引用随之放掉;
// 过期的谁也打不开,本人下次签发时清掉。不在本人列表里的局不给签。
func TestShareCardsTiDBReuseEvictAndExpire(t *testing.T) {
	ctx, s := pendingStore(t)
	const owner, limit = uint64(81), uint64(10)
	fencetest.Seed(t, ctx, s.DB, owner, "owner", 7)
	actor := nativeRoleActor(t, ctx, owner, "owner", 7)
	payload, err := proto.Marshal(&kafkapb.BattleResultEvent{MatchMode: uint32(pb.MatchMode_MATCH_MODE_PVE_SOLO), TotalRounds: 5, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN,
		Settlements: []*battlepb.BattleSettlementData{{PlayerId: owner, TrialFacts: &battlepb.BattleTrialJournalFacts{JournalEntryId: 7}}}})
	require.NoError(t, err)
	for _, kind := range []struct {
		table, idColumn       string
		firstBattle           uint64
		create                func(battleID, newID uint64) (uint64, error)
		open                  func(id uint64) error
		notEligible, notFound error
	}{
		{"match_shared_battle_report", "share_id", 1000, func(battleID, newID uint64) (uint64, error) {
			view, err := s.CreateBattleShareCard(actor, owner, battleID, newID)
			return view.GetShareId(), err
		}, func(id uint64) error { _, err := s.GetBattleShareCard(ctx, id); return err }, ErrBattleShareNotEligible, ErrSharedBattleReportNotFound},
		{"match_trial_challenge_card", "card_id", 2000, func(battleID, newID uint64) (uint64, error) {
			view, err := s.CreateTrialChallengeCard(actor, owner, battleID, newID)
			return view.GetCardId(), err
		}, func(id uint64) error { _, err := s.GetTrialChallengeCard(ctx, id); return err }, ErrTrialChallengeBattleNotEligible, ErrTrialChallengeCardNotFound},
	} {
		t.Run(kind.table, func(t *testing.T) {
			battle := func(i uint64) uint64 { return kind.firstBattle + i }
			card := func(i uint64) uint64 { return battle(i) * 10 }
			for i := uint64(1); i <= limit+2; i++ {
				insertPendingFixture(t, s, "match_player_battle_report", &pb.MatchPlayerBattleReportRecord{PlayerId: owner, CreatedMs: i, BattleId: battle(i)})
				insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: battle(i), RefCount: 1})
				insertPendingFixture(t, s, "match_battle_completion", &pb.MatchBattleCompletionRecord{BattleId: battle(i), RawPayload: payload, Decision: pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE})
			}
			fencetest.InsertRows(t, ctx, s.DB, "match_formation", "battle_id", int(limit+2), func(i uint64) []any { return []any{battle(1 + i)} })

			_, err := kind.create(battle(99), card(99))
			require.ErrorIs(t, err, kind.notEligible, "不在本人列表里")
			for i := uint64(1); i <= limit; i++ {
				for _, newID := range []uint64{card(i), card(i) + 1} { // 第二次复用第一张
					id, err := kind.create(battle(i), newID)
					require.NoError(t, err)
					require.Equal(t, card(i), id)
				}
			}
			requireReportRefs(t, s, map[uint64]int{battle(1): 2, battle(limit): 2})

			_, err = kind.create(battle(limit+1), card(limit+1))
			require.NoError(t, err)
			require.ErrorIs(t, kind.open(card(1)), kind.notFound, "满了,挤掉最旧的")
			require.NoError(t, kind.open(card(2)))
			requireReportRefs(t, s, map[uint64]int{battle(1): 1, battle(2): 2})

			_, err = s.DB.ExecContext(ctx, "UPDATE "+kind.table+" SET expires_ms=1 WHERE "+kind.idColumn+"=?", card(5))
			require.NoError(t, err)
			require.ErrorIs(t, kind.open(card(5)), kind.notFound, "过期的打不开")
			_, err = kind.create(battle(limit+2), card(limit+2))
			require.NoError(t, err)
			require.NoError(t, kind.open(card(2)), "清掉过期的就有空位,不用再挤")
			requireReportRefs(t, s, map[uint64]int{battle(5): 1, battle(2): 2, battle(limit + 2): 2})
			require.Equal(t, int(limit), countRows(t, s, "SELECT COUNT(*) FROM "+kind.table+" WHERE owner_player_id=?", owner))
		})
	}
}

// 残局作者再次自证:标准解换成新的一局,新录像多占一份引用,旧录像放掉。题面改过以后,迟到的旧题面自证不算数。
func TestTacticalPuzzleTiDBVerifyReplacesPinnedReplay(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const author = uint64(91)
	insertPendingFixture(t, s, "match_tactical_puzzle", &pb.MatchTacticalPuzzleRecord{PuzzleId: 71, AuthorPlayerId: author, State: puzzle.StateDraft, SpecRevision: 2})
	verify := func(battleID uint64, revision uint32) {
		t.Helper()
		insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: battleID, RefCount: 1})
		raw, err := proto.Marshal(&battlepb.TacticalPuzzleBattleContext{PuzzleId: 71, SpecRevision: revision, IsAuthorVerify: true})
		require.NoError(t, err)
		event := &kafkapb.BattleResultEvent{BattleId: battleID, TotalRounds: 6, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN, Settlements: []*battlepb.BattleSettlementData{{PlayerId: author}}}
		commitRanked(t, s, func(tx *sql.Tx) error {
			refs := map[uint64]int64{}
			if err := s.recordTacticalPuzzleBattleCompletionTx(ctx, tx, &pb.MatchFormationRecord{BattleId: battleID, TacticalPuzzleContext: raw}, event, refs, 1000); err != nil {
				return err
			}
			return adjustBattleReportRefCountsTx(ctx, tx, refs)
		})
	}
	verify(101, 2)
	requireReportRefs(t, s, map[uint64]int{101: 2})
	verify(102, 2)
	verify(103, 1)
	require.Equal(t, 102, countRows(t, s, "SELECT verified_battle_id FROM match_tactical_puzzle WHERE puzzle_id=71 AND state=?", puzzle.StatePublished))
	requireReportRefs(t, s, map[uint64]int{101: 1, 102: 2, 103: 1})
}

// 开放约战票:谁都能看、都能来应,真正应战成功的那一位才占住它。没打成就整笔回滚,票还是开放的;慢一步的好友拿不走。
func TestOpenChallengeTiDBBelongsToTheFirstAcceptedResponder(t *testing.T) {
	s, challenger, target := challengeStore(t)
	other := challengeActor(t, 3, "other", 1)
	requireTicket := func(player, state int) {
		t.Helper()
		require.Equal(t, player, countRows(t, s, "SELECT target_player_id FROM match_challenge_invitation WHERE challenge_id=501"))
		require.Equal(t, state, countRows(t, s, "SELECT state FROM match_challenge_invitation WHERE challenge_id=501"))
	}
	ticket, err := s.CreateOpenChallengeWithRules(challenger, 501, 1, 7, 60000, []byte{0x08, 0x01})
	require.NoError(t, err)
	require.Zero(t, ticket.TargetPlayerId)
	for player := uint64(1); player <= 3; player++ {
		preview, err := s.PreviewChallengeInvite(context.Background(), 501, player)
		require.NoError(t, err)
		require.Zero(t, preview.TargetPlayerId)
	}
	_, err = s.ChallengeForActor(challenger, 501, 1)
	require.ErrorIs(t, err, ErrChallengeNotTarget, "自己的票自己不能应")

	// 两位好友都点了应战:各自拿到填好自己的票面,库里还是开放的。
	mine, err := s.ChallengeForActor(target, 501, 2)
	require.NoError(t, err)
	require.EqualValues(t, 2, mine.TargetPlayerId)
	require.Equal(t, "target", mine.TargetAccount)
	late, err := s.ChallengeForActor(other, 501, 3)
	require.NoError(t, err)
	require.EqualValues(t, 3, late.TargetPlayerId)
	requireTicket(0, int(challengePending))

	// 没备好成局,应不下来;拒绝也不能把公开的票作废。
	_, _, err = s.DecideChallenge(target, mine, true, nil, nil)
	require.ErrorIs(t, err, ErrDirectConflict)
	_, _, err = s.DecideChallenge(target, mine, false, nil, nil)
	require.ErrorIs(t, err, ErrDirectConflict)
	requireTicket(0, int(challengePending))

	f, group := prepareChallengeGroup(t, s, challenger, target, 7)
	_, changed, err := s.DecideChallenge(target, mine, true, f, group)
	require.NoError(t, err)
	require.True(t, changed)
	requireTicket(2, int(challengeAcceptedPending))

	_, _, err = s.DecideChallenge(other, late, true, f, group)
	require.ErrorIs(t, err, ErrDirectConflict)
	_, err = s.ChallengeForActor(other, 501, 3)
	require.ErrorIs(t, err, ErrChallengeNotTarget)
	requireTicket(2, int(challengeAcceptedPending))

	// 应下来的这位没收到回包、再发一次:还是同一张票,不会再办一遍。
	again, err := s.ChallengeForActor(target, 501, 2)
	require.NoError(t, err)
	_, changed, err = s.DecideChallenge(target, again, true, nil, nil)
	require.NoError(t, err)
	require.False(t, changed)
}

// 开放票作废的两种情形:发起人又开了一张新的;发起人换了主,旧票不会把新主人拉进来。
func TestOpenChallengeTiDBReplacedOrTransferredTicketIsVoid(t *testing.T) {
	s, challenger, target := challengeStore(t)
	for id := uint64(601); id <= 602; id++ {
		_, err := s.CreateOpenChallengeWithRules(challenger, id, 1, 7, 60000, nil)
		require.NoError(t, err)
	}
	_, err := s.ChallengeForActor(target, 601, 2)
	require.ErrorIs(t, err, ErrChallengeExpired)
	_, err = s.PreviewChallengeInvite(target, 601, 2)
	require.ErrorIs(t, err, ErrChallengeExpired)
	_, err = s.ChallengeForActor(target, 602, 2)
	require.NoError(t, err)

	fencetest.Update(t, context.Background(), s.DB, 1, "new-challenger", 4, 0)
	_, err = s.ChallengeForActor(target, 602, 2)
	require.ErrorIs(t, err, ErrOriginalPlayer)
}
