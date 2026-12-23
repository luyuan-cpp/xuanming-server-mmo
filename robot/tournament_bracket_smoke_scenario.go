package main

// tournament-bracket-smoke 场景:《群仙问道赛》淘汰赛对阵树的确定性冒烟,经 gate → client_rpc_router → match 打到真库。
//
// 为什么有这个场景:整季冒烟(tournament-season-smoke)只有两支队,淘汰赛是两强决赛,对阵树里的轮空、八进四、
// 半决赛败者进季军战、季军战与到期裁决都碰不到。这里报名 5 支队,海选真打,淘汰赛是 8 强,但一局都不打:
// 全部由 GM 把时钟拨到结算时刻、各轮同一批到期裁决(就绪的一方胜,双方都没就绪按海选种子高者胜)。
// 结果只取决于种子号,所以每个名次、每档奖励、每条预测都能事先断言。淘汰赛真打与 BO3 局间自动开局由整季冒烟覆盖。
//
//	B1 观众登录读总览,用 GM 把赛季推到一个全新赛季的报名期(新赛季一支队都没有)。
//	B2 5 支队的队员登录,每队 battle_team_size 人。
//	B3 GM 把队员升到参赛等级。
//	B4 5 支队各自建队、邀请、入队、排阵、锁定报名。
//	B5 GM 推进到海选。
//	B6 海选打一个 5 队的环:甲乙、乙丙、丙丁、丁戊、戊甲,每队恰好 2 场,每对只交手一场(报名超过 4 队时同对至多交手一场)。
//	   每场先手队长挂单、后手队长配对成局(全服只有这一张挂单,配对是确定的),真打到终局,再等 match 把这一场记进战绩。
//	B7 GM 推进到淘汰赛:5 支达标队排种子 1..5,对阵树 8 强。首轮 1/8、4/5、2/7、3/6 号对位,6、7、8 号空缺,
//	   1、2、3 号种子轮空并已填进半决赛:第一个半决赛 1 号对八进四胜者,第二个半决赛 2 号对 3 号;季军战已预建。
//	B8 观众给 1 号种子助威,预测八进四 5 号种子赢、第二个半决赛 2 号种子赢。
//	B9 5 号种子的队长在八进四就绪,4 号种子不就绪。
//	B10 GM 推进到结算,各轮同一批到期裁决:八进四 5 号就绪胜(4 号第 5 名);第一个半决赛 1 号胜 5 号,第二个 2 号胜 3 号,
//	    败者进季军战;决赛 1 号胜 2 号;季军战 3 号胜 5 号。名次 1、2、3、5、4(按种子号),积分榜按名次排。
//	B11 领奖:各队队员按名次领冠军 / 亚军 / 季军 / 四强 / 八强档;观众领助威档(1 号种子进了四强)与竞猜纪念礼
//	    (命中 2 场,规则表 prediction_reward_min_hits 是 2)。带附件的都发成邮件。
//	B12 观众读神机问道榜:两条预测都已按实际胜者结算为命中。
//	B13 GM 推进到下一赛季的报名期:本地库留在报名期,下一轮门禁的报名冒烟照常能跑。
//
// 每次跑用一组新账号:报名锁定后不能退队。每跑一次,本地库多 5 × battle_team_size + 1 个角色和两个已结算的赛季;游戏未上线,可以整库清空。
//
// 结果约定(供 tools/scripts/smoke_gate.ps1 消费):
//
//	全过 → 日志一行 `TOURNAMENT_BRACKET_SMOKE_OK season=… champion_squad=… …`,退出码 0;
//	任一步失败 → `TOURNAMENT_BRACKET_SMOKE_FAIL step=… reason=…`,退出码 1。
//
// 每步通过另有一行 `[tournament-bracket-smoke] PASS step=… elapsed=…s`,门禁超时时看它停在哪一步。
// 前置条件见 etc/tournament_bracket_smoke.yaml 文件头。

import (
	"fmt"
	"time"

	"go.uber.org/zap"

	"proto/match"
	"robot/config"
	"robot/generated/pb/game"
)

const (
	// 报名的战队数:5 支达标队排出 8 强对阵树,首轮 3 个轮空、1 场八进四。
	tournamentBracketSmokeSquads = 5
	// 对阵树规模:不小于达标队数的最小 2 的幂(tournament.KnockoutBracketSize)。
	tournamentBracketSmokeBracketSize = 8
	// 海选环里每队打的场数。保底完赛场次超过它,有的队排不进种子,场景要跟着改。
	tournamentBracketSmokeQualifierMatches = 2
)

// 按种子号给出的预期(下标 = 种子号 - 1):最终名次与奖励档。
var (
	tournamentBracketSmokeWantRanks = []uint32{1, 2, 3, 5, 4}
	tournamentBracketSmokeWantTiers = []match.TournamentRewardTierKind{
		match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHAMPION,
		match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_RUNNER_UP,
		match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_THIRD_PLACE,
		match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_TOP8,
		match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_TOP4,
	}
)

// tournamentBracketSmokeSeeds 从积分榜读出海选种子(纯函数),返回 bySeed[种子号-1] = 战队 ID。
// 这是新赛季,只有 squadIDs 这几支队报名、全部打满保底场次,所以它们必须恰好占满种子 1..len(squadIDs)。
func tournamentBracketSmokeSeeds(standings []*match.TournamentSquadView, squadIDs []uint64) ([]uint64, error) {
	ours := make(map[uint64]bool, len(squadIDs))
	for _, id := range squadIDs {
		ours[id] = true
	}
	if len(standings) != len(squadIDs) {
		return nil, fmt.Errorf("the standings list %d squads, want the %d this smoke registered", len(standings), len(squadIDs))
	}
	bySeed := make([]uint64, len(squadIDs))
	for _, squad := range standings {
		seed := squad.GetSeedRank()
		if !ours[squad.GetSquadId()] {
			return nil, fmt.Errorf("the standings list squad %d, which this smoke did not register", squad.GetSquadId())
		}
		if seed < 1 || int(seed) > len(bySeed) || bySeed[seed-1] != 0 {
			return nil, fmt.Errorf("squad %d has seed_rank=%d, want each of seeds 1..%d exactly once", squad.GetSquadId(), seed, len(bySeed))
		}
		bySeed[seed-1] = squad.GetSquadId()
	}
	return bySeed, nil
}

// tournamentBracketSmokeMatch 返回对阵树里第 round 轮第 slot 个槽位的对局(纯函数),没有回 nil。季军战与决赛同轮,槽位是 1。
func tournamentBracketSmokeMatch(bracket []*match.TournamentMatchView, round, slot uint32) *match.TournamentMatchView {
	for _, m := range bracket {
		if m.GetRoundIndex() == round && m.GetSlotIndex() == slot {
			return m
		}
	}
	return nil
}

// tournamentBracketSmokeLayoutError 核对 5 支队的 8 强对阵树刚生成时的样子(纯函数,bySeed[种子号-1] = 战队 ID):
// 首轮按 tournament.SeedPairs 对位,1、2、3 号种子轮空并已填进半决赛,八进四 4 号对 5 号,决赛与季军战双方待定。
func tournamentBracketSmokeLayoutError(bracket []*match.TournamentMatchView, bySeed []uint64) error {
	seed := func(n int) uint64 { return bySeed[n-1] }
	waiting := match.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT
	bye := match.TournamentMatchState_TOURNAMENT_MATCH_STATE_BYE
	wants := []struct {
		round, slot uint32
		a, b        uint64
		state       match.TournamentMatchState
		thirdPlace  bool
	}{
		{1, 0, seed(1), 0, bye, false},
		{1, 1, seed(4), seed(5), waiting, false},
		{1, 2, seed(2), 0, bye, false},
		{1, 3, seed(3), 0, bye, false},
		{2, 0, seed(1), 0, waiting, false},
		{2, 1, seed(2), seed(3), waiting, false},
		{3, 0, 0, 0, waiting, false},
		{3, 1, 0, 0, waiting, true},
	}
	if len(bracket) != len(wants) {
		return fmt.Errorf("the knockout bracket has %d matches, want %d (7 for %d squads plus the third-place match)",
			len(bracket), len(wants), tournamentBracketSmokeBracketSize)
	}
	for _, want := range wants {
		m := tournamentBracketSmokeMatch(bracket, want.round, want.slot)
		if m == nil {
			return fmt.Errorf("the knockout bracket has no match at round %d slot %d", want.round, want.slot)
		}
		if m.GetSquadAId() != want.a || m.GetSquadBId() != want.b || m.GetState() != want.state || m.GetIsThirdPlace() != want.thirdPlace {
			return fmt.Errorf("round %d slot %d is squad %d vs %d state=%s third_place=%v, want squad %d vs %d state=%s third_place=%v",
				want.round, want.slot, m.GetSquadAId(), m.GetSquadBId(), m.GetState(), m.GetIsThirdPlace(), want.a, want.b, want.state, want.thirdPlace)
		}
	}
	return nil
}

// tournamentBracketSmokeStandingsError 核对结算后的积分榜(纯函数):种子号 n 的队最终名次是 wantRanks[n-1],
// 榜单按名次从 1 往下排(wantRanks 是 1..len 的一个排列)。
func tournamentBracketSmokeStandingsError(standings []*match.TournamentSquadView, bySeed []uint64, wantRanks []uint32) error {
	if len(standings) != len(bySeed) {
		return fmt.Errorf("the standings list %d squads, want %d", len(standings), len(bySeed))
	}
	wantRank := make(map[uint64]uint32, len(bySeed))
	for i, squadID := range bySeed {
		wantRank[squadID] = wantRanks[i]
	}
	for position, squad := range standings {
		want, ours := wantRank[squad.GetSquadId()]
		if !ours {
			return fmt.Errorf("position %d is squad %d, which this smoke did not register", position+1, squad.GetSquadId())
		}
		if squad.GetFinalRank() != want {
			return fmt.Errorf("squad %d has final_rank=%d, want %d", squad.GetSquadId(), squad.GetFinalRank(), want)
		}
		if want != uint32(position+1) {
			return fmt.Errorf("position %d is squad %d with final rank %d; the standings must list squads by final rank",
				position+1, squad.GetSquadId(), want)
		}
	}
	return nil
}

// RunTournamentBracketSmoke 是 main.go `mode: tournament-bracket-smoke` 的入口。任一步失败以退出码 1 结束进程。
func RunTournamentBracketSmoke(cfg *config.Config) {
	run := newTournamentSmokeRun(cfg, "tournament-bracket-smoke", "TOURNAMENT_BRACKET_SMOKE", "robot_97")
	fail, pass := run.fail, run.pass

	// ---- B1:观众登录,推到一个全新赛季的报名期 ----
	fan := run.loginAll("B1-login", []string{"F"}, 0)[0]
	startSeason := run.overview("B1-overview", fan).GetCurrentSeason()
	season, gmSteps, err := tournamentSmokeRollToRegistration(startSeason, true, run.gmSend("B1-roll", fan))
	if err != nil {
		fail("B1-roll", "%v", err)
	}
	seasonID := season.GetSeasonId()
	teamSize := int(season.GetBattleTeamSize())
	minMatches := season.GetParticipationMinMatches()
	if teamSize < 2 || teamSize > tournamentRegistrationSmokeMaxTeamSize || season.GetRosterMaxSize() < uint32(teamSize) ||
		minMatches < 1 || minMatches > tournamentBracketSmokeQualifierMatches || season.GetQualifierMaxMatches() < tournamentBracketSmokeQualifierMatches {
		fail("B1-roll", "battle_team_size=%d roster_max_size=%d participation_min_matches=%d qualifier_max_matches=%d is outside what this smoke handles "+
			"(team size 2..%d, roster >= team size, 1..%d qualifier matches, a qualifier limit of at least %d); review the smoke",
			teamSize, season.GetRosterMaxSize(), minMatches, season.GetQualifierMaxMatches(),
			tournamentRegistrationSmokeMaxTeamSize, tournamentBracketSmokeQualifierMatches, tournamentBracketSmokeQualifierMatches)
	}
	pass("B1-roll", "season %d %s -> season %d %s in %d GM steps; min_level=%d battle_team_size=%d participation_min_matches=%d",
		startSeason.GetSeasonId(), startSeason.GetStage(), seasonID, season.GetStage(), gmSteps, season.GetMinLevel(), teamSize, minMatches)
	standings := func(step string) *match.ListTournamentStandingsResponse {
		resp := &match.ListTournamentStandingsResponse{}
		run.expectSuccess(step, fan, "ListTournamentStandings", game.MatchServiceListTournamentStandingsMessageId,
			&match.ListTournamentStandingsRequest{SeasonId: seasonID, Page: 1}, resp)
		return resp
	}

	// ---- B2:5 支队的队员登录 ----
	sides := []string{"A", "B", "C", "D", "E"}
	names := make([]string, 0, tournamentBracketSmokeSquads*teamSize)
	for _, side := range sides {
		for index := 1; index <= teamSize; index++ {
			names = append(names, fmt.Sprintf("%s%d", side, index))
		}
	}
	fighters := run.loginAll("B2-login", names, 1)
	pass("B2-login", "accounts=%s..%s", run.account(1), run.account(len(fighters)))

	// ---- B3:队员升到参赛等级 ----
	run.raiseToLevel("B3-gm-level", fighters, season.GetMinLevel())
	pass("B3-gm-level", "%d fighters are level %d", len(fighters), season.GetMinLevel())

	// ---- B4:5 支队建队、入队、排阵、锁定报名 ----
	// 队名 2..12 个字,同季不重名:前缀 3 个字加时间戳低 9 位。
	stems := []string{"甲", "乙", "丙", "丁", "戊"}
	nameSuffix := run.runStamp % 1_000_000_000
	squads := make([][]*teamSmokeBot, tournamentBracketSmokeSquads)
	squadIDs := make([]uint64, tournamentBracketSmokeSquads)
	membersOf := make(map[uint64][]*teamSmokeBot, tournamentBracketSmokeSquads)
	for i := range squads {
		squads[i] = fighters[i*teamSize : (i+1)*teamSize]
		squadIDs[i] = run.buildSquad("B4-squad-"+sides[i], fmt.Sprintf("对阵%s%d", stems[i], nameSuffix), squads[i])
		membersOf[squadIDs[i]] = squads[i]
	}
	pass("B4-register", "squads %v registered with %d members each", squadIDs, teamSize)

	// ---- B5:推进到海选 ----
	season = run.advance("B5-qualifier", fan, season, match.TournamentStage_TOURNAMENT_STAGE_QUALIFIER)
	pass("B5-qualifier", "season %d is in %s", seasonID, season.GetStage())

	// ---- B6:海选环 ----
	played := make([]uint32, tournamentBracketSmokeSquads)
	for first := 0; first < tournamentBracketSmokeSquads; first++ {
		second := (first + 1) % tournamentBracketSmokeSquads
		step := fmt.Sprintf("B6-qualifier-%s%s", sides[first], sides[second])
		lineup := append(append([]*teamSmokeBot{}, squads[first]...), squads[second]...)
		battleID, marks := run.launch(step, 0, squads[first][0], squads[second][0], lineup)
		run.fight(step, battleID, lineup, marks)
		played[first]++
		played[second]++
		// 结果经 battle → Kafka → match 在同一个事务里记进两队战绩,看先手队的就够。
		deadline := time.Now().Add(tournamentSeasonSmokeResultBudget)
		for {
			mine := run.overview(step, squads[first][0]).GetMySquad()
			if mine.GetQualifierPlayed() >= played[first] {
				pass(step, "battle_id=%d recorded; squad %s played=%d points=%d", battleID, sides[first], mine.GetQualifierPlayed(), mine.GetQualifierPoints())
				break
			}
			if time.Now().After(deadline) {
				fail(step, "squad %d still has qualifier_played=%d %s after battle_id=%d ended, want %d; match applies tournament results "+
					"from the battle result topic, look for \"[tournament]\" errors in the match log",
					squadIDs[first], mine.GetQualifierPlayed(), tournamentSeasonSmokeResultBudget, battleID, played[first])
			}
		}
	}

	// ---- B7:推进到淘汰赛,核对种子与对阵树 ----
	season = run.advance("B7-knockout", fan, season, match.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT)
	if season.GetKnockoutTeamCount() != tournamentBracketSmokeBracketSize {
		fail("B7-knockout", "knockout_team_count=%d, want %d: all %d squads played %d qualifier matches, so all should be seeded "+
			"(a squad below participation_min_matches is left out of the bracket)",
			season.GetKnockoutTeamCount(), tournamentBracketSmokeBracketSize, tournamentBracketSmokeSquads, tournamentBracketSmokeQualifierMatches)
	}
	seeded := standings("B7-knockout")
	bySeed, err := tournamentBracketSmokeSeeds(seeded.GetStandings(), squadIDs)
	if err != nil {
		fail("B7-knockout", "%v", err)
	}
	if err := tournamentBracketSmokeLayoutError(seeded.GetKnockoutBracket(), bySeed); err != nil {
		fail("B7-knockout", "%v", err)
	}
	quarterFinal := tournamentBracketSmokeMatch(seeded.GetKnockoutBracket(), 1, 1)
	secondSemiFinal := tournamentBracketSmokeMatch(seeded.GetKnockoutBracket(), 2, 1)
	pass("B7-knockout", "squads by seed %v; quarter-final match %d, second semi-final match %d", bySeed, quarterFinal.GetMatchId(), secondSemiFinal.GetMatchId())

	// ---- B8:观众助威 1 号种子,预测八进四与第二个半决赛 ----
	cheered := &match.CheerTournamentSquadResponse{}
	run.expectSuccess("B8-cheer", fan, "CheerTournamentSquad", game.MatchServiceCheerTournamentSquadMessageId,
		&match.CheerTournamentSquadRequest{SquadId: bySeed[0]}, cheered)
	if cheered.GetSquadId() != bySeed[0] {
		fail("B8-cheer", "CheerTournamentSquad answered squad_id=%d, want seed 1 squad %d", cheered.GetSquadId(), bySeed[0])
	}
	predictions := []tournamentSmokePrediction{
		{matchID: quarterFinal.GetMatchId(), predicted: bySeed[4], winner: bySeed[4]},
		{matchID: secondSemiFinal.GetMatchId(), predicted: bySeed[1], winner: bySeed[1]},
	}
	for _, prediction := range predictions {
		predicted := &match.PredictTournamentMatchResponse{}
		run.expectSuccess("B8-predict", fan, "PredictTournamentMatch", game.MatchServicePredictTournamentMatchMessageId,
			&match.PredictTournamentMatchRequest{MatchId: prediction.matchID, PredictedSquadId: prediction.predicted}, predicted)
		if predicted.GetMatchId() != prediction.matchID || predicted.GetPredictedSquadId() != prediction.predicted {
			fail("B8-predict", "PredictTournamentMatch answered match_id=%d predicted=%d, want match %d and squad %d",
				predicted.GetMatchId(), predicted.GetPredictedSquadId(), prediction.matchID, prediction.predicted)
		}
	}
	pass("B8-cheer-predict", "fan cheered squad %d and predicted squad %d on match %d and squad %d on match %d",
		bySeed[0], bySeed[4], quarterFinal.GetMatchId(), bySeed[1], secondSemiFinal.GetMatchId())

	// ---- B9:5 号种子的队长在八进四就绪(5 号是 B 方),4 号不就绪 ----
	// 就绪要本队阵容此刻能开战:海选打完已过去几分钟,地域探测可能过期,先续一次。
	if err := teamSmokeEnsureNetworkProbes(membersOf[bySeed[4]]...); err != nil {
		fail("B9-ready", "network probe: %v", err)
	}
	readied := &match.StartTournamentMatchResponse{}
	run.expectSuccess("B9-ready", membersOf[bySeed[4]][0], "StartTournamentMatch", game.MatchServiceStartTournamentMatchMessageId,
		&match.StartTournamentMatchRequest{MatchId: quarterFinal.GetMatchId()}, readied)
	if readied.GetBattleId() != 0 || !readied.GetMatch().GetReadyB() || readied.GetMatch().GetReadyA() {
		fail("B9-ready", "after seed 5 readied match %d: battle_id=%d ready_a=%v ready_b=%v, want no battle and only side B ready",
			quarterFinal.GetMatchId(), readied.GetBattleId(), readied.GetMatch().GetReadyA(), readied.GetMatch().GetReadyB())
	}
	pass("B9-ready", "seed 5 squad %d is ready for match %d, seed 4 squad %d is not", bySeed[4], quarterFinal.GetMatchId(), bySeed[3])

	// ---- B10:推进到结算,各轮同一批到期裁决 ----
	season = run.advance("B10-settle", fan, season, match.TournamentStage_TOURNAMENT_STAGE_SETTLED)
	if season.GetChampionSquadId() != bySeed[0] || season.GetThirdPlaceSquadId() != bySeed[2] {
		fail("B10-settle", "season %d settled with champion squad %d and third place squad %d, want seed 1 squad %d and seed 3 squad %d",
			seasonID, season.GetChampionSquadId(), season.GetThirdPlaceSquadId(), bySeed[0], bySeed[2])
	}
	if err := tournamentBracketSmokeStandingsError(standings("B10-settle").GetStandings(), bySeed, tournamentBracketSmokeWantRanks); err != nil {
		fail("B10-settle", "%v", err)
	}
	pass("B10-settle", "season %d settled: final ranks by seed %v", seasonID, tournamentBracketSmokeWantRanks)

	// ---- B11:领奖 ----
	claimed := 0
	for seedIndex, squadID := range bySeed {
		for _, bot := range membersOf[squadID] {
			run.claimRewards("B11-claim", bot, seasonID, tournamentBracketSmokeWantTiers[seedIndex])
			claimed++
		}
	}
	run.claimRewards("B11-claim", fan, seasonID,
		match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHEER, match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_PREDICTION)
	claimed += 2
	pass("B11-claim", "%d rewards claimed and mailed", claimed)

	// ---- B12:神机问道榜 ----
	board := &match.GetTournamentPredictionBoardResponse{}
	run.expectSuccess("B12-prediction-board", fan, "GetTournamentPredictionBoard", game.MatchServiceGetTournamentPredictionBoardMessageId,
		&match.GetTournamentPredictionBoardRequest{SeasonId: seasonID}, board)
	if err := tournamentSmokePredictionError(board, predictions...); err != nil {
		fail("B12-prediction-board", "%v", err)
	}
	pass("B12-prediction-board", "both predictions settled as hits, hits=%d", board.GetMyHitCount())

	// ---- B13:推进到下一赛季的报名期 ----
	next, err := tournamentSmokeGmAdvance(season, run.gmSend("B13-next-season", fan))
	if err != nil {
		fail("B13-next-season", "%v", err)
	}
	if next.GetSeasonId() != seasonID+1 || next.GetStage() != match.TournamentStage_TOURNAMENT_STAGE_REGISTRATION {
		fail("B13-next-season", "after GmAdvanceTournamentStage the season is %d in stage %s, want season %d in stage %s",
			next.GetSeasonId(), next.GetStage(), seasonID+1, match.TournamentStage_TOURNAMENT_STAGE_REGISTRATION)
	}
	pass("B13-next-season", "season %d is in %s", next.GetSeasonId(), next.GetStage())

	// ---- 全部断言通过 ----
	zap.L().Info(fmt.Sprintf("TOURNAMENT_BRACKET_SMOKE_OK season=%d champion_squad=%d qualifier_battles=%d bracket=%d rewards_claimed=%d next_season=%d elapsed=%ds",
		seasonID, bySeed[0], tournamentBracketSmokeSquads, tournamentBracketSmokeBracketSize, claimed, next.GetSeasonId(), run.elapsedSeconds()))
	run.cleanup()
	// 正常返回,main 里该分支 return 后进程退出码为 0。
}
