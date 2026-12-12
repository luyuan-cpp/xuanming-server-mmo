package main

// tournament-season-smoke 里纯函数的单测:不连服务器,只喂构造出来的回包。
// 冒烟本身要等整套服务起来才跑得到,而判定函数若写反了(该红不红),联机时看不出来,
// 所以每个判定都要有「合法形状放行 / 每种坏形状各自被拦」两面。字符串字面量一律 ASCII。

import (
	"strings"
	"testing"

	"proto/match"
)

func tournamentTestSeason(id uint32, stage match.TournamentStage) *match.TournamentSeasonView {
	return &match.TournamentSeasonView{SeasonId: id, Stage: stage}
}

const (
	tournamentTestRegistration = match.TournamentStage_TOURNAMENT_STAGE_REGISTRATION
	tournamentTestQualifier    = match.TournamentStage_TOURNAMENT_STAGE_QUALIFIER
	tournamentTestKnockout     = match.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT
	tournamentTestSettled      = match.TournamentStage_TOURNAMENT_STAGE_SETTLED
)

func TestTournamentSmokeGmOutcome(t *testing.T) {
	from := tournamentTestSeason(3, tournamentTestKnockout)
	cases := []struct {
		name    string
		tip     uint32
		now     *match.TournamentSeasonView
		wantErr string // 空 = 期望放行并采用 now
	}{
		{name: "advanced one stage", tip: 0, now: tournamentTestSeason(3, tournamentTestSettled)},
		{name: "opened the next season", tip: 0, now: tournamentTestSeason(4, tournamentTestRegistration)},
		{name: "driver tick moved it first", tip: tipTournamentStageClosed, now: tournamentTestSeason(3, tournamentTestSettled)},
		{name: "stage closed without moving", tip: tipTournamentStageClosed, now: tournamentTestSeason(3, tournamentTestKnockout), wantErr: "returned tip="},
		{name: "success without moving", tip: 0, now: tournamentTestSeason(3, tournamentTestKnockout), wantErr: "returned tip=0"},
		{name: "success without a season", tip: 0, now: nil, wantErr: "returned tip=0"},
		{name: "refused outside dev", tip: tipTournamentGmRefused, now: nil, wantErr: "MATCH_RUN_MODE"},
		{name: "live knockout game", tip: tipTournamentMatchNotReady, now: tournamentTestSeason(3, tournamentTestKnockout), wantErr: "still in battle"},
		{name: "other failure", tip: 424242, now: tournamentTestSeason(3, tournamentTestSettled), wantErr: "returned tip="},
	}
	for _, c := range cases {
		got, err := tournamentSmokeGmOutcome(from, c.tip, c.now)
		if c.wantErr == "" {
			if err != nil || got != c.now {
				t.Errorf("%s: got (%v, %v), want the reply season and no error", c.name, got, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: got error %v, want one containing %q", c.name, err, c.wantErr)
		}
	}
}

// fakeTournamentSeasonServer 按真实顺序推进赛季:报名 → 海选 → 淘汰 → 结算 → 下季报名。
// tickerSettlesAtKnockout 为 true 时,第一次在淘汰赛阶段收到请求前,赛季已被「定时器」结算(回 stage closed 与当前赛季)。
type fakeTournamentSeasonServer struct {
	season                  *match.TournamentSeasonView
	tickerSettlesAtKnockout bool
	calls                   int
}

func (f *fakeTournamentSeasonServer) send(req *match.GmAdvanceTournamentStageRequest, resp *match.GmAdvanceTournamentStageResponse) uint32 {
	f.calls++
	if f.tickerSettlesAtKnockout && f.season.GetStage() == tournamentTestKnockout {
		f.tickerSettlesAtKnockout = false
		f.season = tournamentTestSeason(f.season.GetSeasonId(), tournamentTestSettled)
	}
	if req.GetSeasonId() != f.season.GetSeasonId() || req.GetExpectedStage() != f.season.GetStage() {
		resp.Season = f.season
		return tipTournamentStageClosed
	}
	switch f.season.GetStage() {
	case tournamentTestSettled:
		f.season = tournamentTestSeason(f.season.GetSeasonId()+1, tournamentTestRegistration)
	default:
		f.season = tournamentTestSeason(f.season.GetSeasonId(), f.season.GetStage()+1)
	}
	resp.Season = f.season
	return 0
}

func TestTournamentSmokeRollToRegistration(t *testing.T) {
	cases := []struct {
		name          string
		start         *match.TournamentSeasonView
		fresh         bool
		tickerSettles bool
		wantSeason    uint32
		wantSteps     int
	}{
		{name: "already registering", start: tournamentTestSeason(3, tournamentTestRegistration), fresh: false, wantSeason: 3, wantSteps: 0},
		{name: "fresh from registration takes a full cycle", start: tournamentTestSeason(3, tournamentTestRegistration), fresh: true, wantSeason: 4, wantSteps: 4},
		{name: "knockout rolls into the next season", start: tournamentTestSeason(3, tournamentTestKnockout), fresh: false, wantSeason: 4, wantSteps: 2},
		{name: "fresh from settled", start: tournamentTestSeason(3, tournamentTestSettled), fresh: true, wantSeason: 4, wantSteps: 1},
		{name: "driver tick settles first", start: tournamentTestSeason(3, tournamentTestKnockout), fresh: true, tickerSettles: true, wantSeason: 4, wantSteps: 2},
	}
	for _, c := range cases {
		server := &fakeTournamentSeasonServer{season: c.start, tickerSettlesAtKnockout: c.tickerSettles}
		got, steps, err := tournamentSmokeRollToRegistration(c.start, c.fresh, server.send)
		if err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
			continue
		}
		if got.GetSeasonId() != c.wantSeason || got.GetStage() != tournamentTestRegistration || steps != c.wantSteps || server.calls != c.wantSteps {
			t.Errorf("%s: got season %d %s after %d steps (%d calls), want season %d REGISTRATION after %d steps",
				c.name, got.GetSeasonId(), got.GetStage(), steps, server.calls, c.wantSeason, c.wantSteps)
		}
	}
}

func TestTournamentSmokeRollToRegistrationStopsWhenStuck(t *testing.T) {
	// 每次都「前进」却永远到不了报名期的服务端:在海选与淘汰赛之间来回。必须在步数上限处停下报错,不能死循环。
	season := tournamentTestSeason(3, tournamentTestQualifier)
	calls := 0
	flipping := func(req *match.GmAdvanceTournamentStageRequest, resp *match.GmAdvanceTournamentStageResponse) uint32 {
		calls++
		next := tournamentTestKnockout
		if req.GetExpectedStage() == tournamentTestKnockout {
			next = tournamentTestQualifier
		}
		resp.Season = tournamentTestSeason(req.GetSeasonId(), next)
		return 0
	}
	_, steps, err := tournamentSmokeRollToRegistration(season, false, flipping)
	if err == nil || steps != tournamentSmokeMaxGmSteps || calls != tournamentSmokeMaxGmSteps {
		t.Fatalf("got err=%v after %d steps (%d calls), want an error after %d steps", err, steps, calls, tournamentSmokeMaxGmSteps)
	}

	// GM 被拒:第一步就把原因带出来。
	refused := func(*match.GmAdvanceTournamentStageRequest, *match.GmAdvanceTournamentStageResponse) uint32 {
		return tipTournamentGmRefused
	}
	if _, _, err := tournamentSmokeRollToRegistration(season, false, refused); err == nil || !strings.Contains(err.Error(), "MATCH_RUN_MODE") {
		t.Fatalf("got err=%v, want the MATCH_RUN_MODE hint", err)
	}
}

func TestTournamentSmokeClaimError(t *testing.T) {
	champion := match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHAMPION
	claimedState := match.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMED
	mailed := func() *match.TournamentPlayerRewardView {
		return &match.TournamentPlayerRewardView{
			RewardId: 7, SeasonId: 4, TierKind: champion, GoldAmount: 120000,
			Items: []*match.TournamentRewardItem{{}}, DeliveryState: claimedState, MailId: 99,
		}
	}
	if err := tournamentSmokeClaimError([]*match.TournamentPlayerRewardView{mailed()}, 4, champion); err != nil {
		t.Fatalf("a mailed champion reward was rejected: %v", err)
	}
	honorOnly := &match.TournamentPlayerRewardView{RewardId: 8, SeasonId: 4, TierKind: champion, DeliveryState: claimedState}
	if err := tournamentSmokeClaimError([]*match.TournamentPlayerRewardView{honorOnly}, 4, champion); err != nil {
		t.Fatalf("a reward without attachments needs no mail, got %v", err)
	}

	bad := map[string]func() []*match.TournamentPlayerRewardView{
		"nothing claimed": func() []*match.TournamentPlayerRewardView { return nil },
		"two rewards": func() []*match.TournamentPlayerRewardView {
			return []*match.TournamentPlayerRewardView{mailed(), mailed()}
		},
		"wrong tier": func() []*match.TournamentPlayerRewardView {
			r := mailed()
			r.TierKind = match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_RUNNER_UP
			return []*match.TournamentPlayerRewardView{r}
		},
		"wrong season": func() []*match.TournamentPlayerRewardView {
			r := mailed()
			r.SeasonId = 3
			return []*match.TournamentPlayerRewardView{r}
		},
		"still claimable": func() []*match.TournamentPlayerRewardView {
			r := mailed()
			r.DeliveryState = match.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMABLE
			return []*match.TournamentPlayerRewardView{r}
		},
		"gold without mail": func() []*match.TournamentPlayerRewardView {
			r := mailed()
			r.Items = nil
			r.MailId = 0
			return []*match.TournamentPlayerRewardView{r}
		},
		"items without mail": func() []*match.TournamentPlayerRewardView {
			r := mailed()
			r.GoldAmount = 0
			r.MailId = 0
			return []*match.TournamentPlayerRewardView{r}
		},
	}
	for name, rewards := range bad {
		if err := tournamentSmokeClaimError(rewards(), 4, champion); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// 观众一次领两档:助威与竞猜纪念礼,顺序不限,每档恰好一条。
	cheer := match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHEER
	prediction := match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_PREDICTION
	tier := func(kind match.TournamentRewardTierKind) *match.TournamentPlayerRewardView {
		r := mailed()
		r.TierKind = kind
		return r
	}
	if err := tournamentSmokeClaimError([]*match.TournamentPlayerRewardView{tier(prediction), tier(cheer)}, 4, cheer, prediction); err != nil {
		t.Fatalf("cheer and prediction rewards were rejected: %v", err)
	}
	for name, rewards := range map[string][]*match.TournamentPlayerRewardView{
		"one of two":       {tier(cheer)},
		"same tier twice":  {tier(cheer), tier(cheer)},
		"one wrong of two": {tier(cheer), tier(champion)},
		"three rewards":    {tier(cheer), tier(prediction), tier(champion)},
	} {
		if err := tournamentSmokeClaimError(rewards, 4, cheer, prediction); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTournamentSmokePredictionError(t *testing.T) {
	const finalMatch, squadA, squadB = uint64(500), uint64(11), uint64(22)
	board := func(predicted, winner uint64, state, hits uint32) *match.GetTournamentPredictionBoardResponse {
		return &match.GetTournamentPredictionBoardResponse{
			MyHitCount: hits,
			MyPredictions: []*match.TournamentPredictionEntryView{
				{MatchId: 499, PredictedSquadId: squadB, WinnerSquadId: squadB, ResultState: 1},
				{MatchId: finalMatch, PredictedSquadId: predicted, WinnerSquadId: winner, ResultState: state},
			},
		}
	}
	onFinal := func(winner uint64) tournamentSmokePrediction {
		return tournamentSmokePrediction{matchID: finalMatch, predicted: squadA, winner: winner}
	}
	if err := tournamentSmokePredictionError(board(squadA, squadA, 1, 1), onFinal(squadA)); err != nil {
		t.Fatalf("a hit was rejected: %v", err)
	}
	if err := tournamentSmokePredictionError(board(squadA, squadB, 2, 0), onFinal(squadB)); err != nil {
		t.Fatalf("a miss was rejected: %v", err)
	}
	// 押两场都中:命中场数是 2。
	both := []tournamentSmokePrediction{{matchID: 499, predicted: squadB, winner: squadB}, onFinal(squadA)}
	if err := tournamentSmokePredictionError(board(squadA, squadA, 1, 2), both...); err != nil {
		t.Fatalf("two hits were rejected: %v", err)
	}
	if err := tournamentSmokePredictionError(board(squadA, squadA, 1, 1), both...); err == nil {
		t.Errorf("two hits with my_hit_count=1: accepted")
	}

	bad := []struct {
		name   string
		board  *match.GetTournamentPredictionBoardResponse
		winner uint64
	}{
		{"not settled", board(squadA, 0, 0, 0), squadA},
		{"hit marked as a miss", board(squadA, squadA, 2, 0), squadA},
		{"miss marked as a hit", board(squadA, squadB, 1, 1), squadB},
		{"winner differs from the actual winner", board(squadA, squadB, 2, 0), squadA},
		{"hit count not updated", board(squadA, squadA, 1, 0), squadA},
		{"predicted the other squad", board(squadB, squadA, 2, 0), squadA},
		{"no entry for the match", &match.GetTournamentPredictionBoardResponse{}, squadA},
	}
	for _, c := range bad {
		if err := tournamentSmokePredictionError(c.board, onFinal(c.winner)); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}
