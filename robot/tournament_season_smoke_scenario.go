package main

// tournament-season-smoke 场景:《群仙问道赛》报名期之后的整季流程,经 gate → client_rpc_router → match 打到真库,战斗在 battle 上真打。
//
// 为什么有这个场景:报名之后的海选、淘汰、结算、领奖要先等 42 天报名期,本机推不到,之前一直没有冒烟。
// 现在用 match 的 GM 指令 GmAdvanceTournamentStage 把赛季推进一个阶段(只在 MATCH_RUN_MODE=dev / test 放行,
// 放行链同 GmSetPlayerLevel,见 cpp/nodes/gate/SECURITY.md §3)。为什么用 GM,而不是改库夹具、把规则表的阶段时长配短
// 或在 match 配置里加赛程覆盖项,见 docs/design/smoke-only-defect-gates.md 第 7 节 B 第 5 条。
//
//	S1 观众登录读总览,用 GM 把赛季推到一个全新赛季的报名期。新赛季一支队都没有:海选里两队可以交手两场,淘汰赛正好是两强决赛。
//	S2 两队队员登录,每队 battle_team_size 人。
//	S3 GM 把队员升到参赛等级。
//	S4 两队各自建队、邀请、入队、排阵、锁定报名(等级落盘前回等级不足,隔几秒重发)。
//	S5 总览说还收助威(cheer_window_open),观众给甲队助威。
//	S6 GM 推进到海选。
//	S7 两队打 participation_min_matches 场海选(保底完赛场次):甲队队长挂单、乙队队长配对成局,
//	   六人直连、锁定战前变阵、自动战斗打到终局,再等 match 把这一场记进两队战绩。
//	S8 GM 推进到淘汰赛:两强决赛(规则表开了四强起 BO3,决赛是 BO3)。还没开打,总览仍说收助威。
//	S9 观众预测甲队赢决赛。
//	S10 逐局打决赛,直到决出胜负。第 1 局开打前观众喝一次彩、在观战交流里说一句,再各拉一次,冷却里的第二次喝彩被拒。
//	    开局的路径各走一遍:第 1 局两队队长就绪开打;第 2 局谁都不点,等局间换阵
//	    (规则表 intermission_seconds,默认 60 秒)到点由 match 的赛季驱动自动开(TakeDueIntermissionLaunches),
//	    期间全员续地域探测;打到第 3 局时两队队长在局间就绪,提前开打。决赛打完,总览说不再收助威(淘汰赛有一局开打就不收)。
//	S11 等 match 的赛季驱动(5 秒一拍)结算:冠军队名次 1、亚军队名次 2。
//	S12 队员与观众领奖:冠军队领冠军档、亚军队领亚军档、观众领助威档,带附件的都发成邮件(mail_id 非 0)。
//	S13 观众读神机问道榜:决赛那条预测已按冠军结算。只有一场可猜,到不了竞猜纪念礼的命中门槛(规则表 2 场),所以不断言这一档。
//	S14 GM 推进到下一赛季的报名期:本地库留在报名期,下一轮门禁的报名冒烟照常能跑。
//
// 每次跑用一组新账号:报名锁定后不能退队。每跑一次,本地库多 2 × battle_team_size + 1 个角色和两个已结算的赛季;游戏未上线,可以整库清空。
//
// 结果约定(供 tools/scripts/smoke_gate.ps1 消费):
//
//	全过 → 日志一行 `TOURNAMENT_SEASON_SMOKE_OK season=… champion_squad=… …`,退出码 0;
//	任一步失败 → `TOURNAMENT_SEASON_SMOKE_FAIL step=… reason=…`,退出码 1。
//
// 每步通过另有一行 `[tournament-season-smoke] PASS step=… elapsed=…s`,门禁超时(这个场景 1200 秒,
// 见 tools/scripts/lib/smoke_gate.ps1 的 Get-SmokeGateScenarioTimeoutSeconds)时看它停在哪一步。
// 前置条件见 etc/tournament_season_smoke.yaml 文件头。

import (
	"fmt"
	"time"

	"go.uber.org/zap"

	"proto/battle"
	"proto/match"
	"robot/config"
	"robot/generated/pb/game"
	tiptable "shared/generated/pb/table"
)

const (
	// GM 推一整圈(报名 → 海选 → 淘汰 → 结算 → 下季报名)是 4 步。match 的定时器抢先推过一步时,那一步采用回包里的
	// 当前赛季,照样算前进;8 步还没到,说明 GM 没能让赛季前进,按故障失败。
	tournamentSmokeMaxGmSteps = 8
	// 等 match 把一局记进战绩或 BO3 比分的预算。结果经 battle → Kafka → match,本地是秒级。
	tournamentSeasonSmokeResultBudget = 30 * time.Second
	// 等赛季结算的预算:决赛决出冠军后,由 match 的赛季驱动(5 秒一拍)结算。
	tournamentSeasonSmokeSettleBudget = 30 * time.Second
	// 等战前变阵结束的预算:锦标赛开了技能禁选,变阵期 25 秒(kTacticalPrepWithBanTimeoutMs),全员锁定就提前开打。
	tournamentSeasonSmokePrepBudget = 40 * time.Second
	// 两队只能和对方交手,同一对至多交手两场(报名 4 队及以下时),所以保底完赛场次超过 2 场,两队凑不齐,场景要跟着改。
	tournamentSeasonSmokeMaxQualifierMatches = 2
	// 等 BO3 局间换阵到点自动开局的余量(在局间剩余时间之外):赛季驱动 5 秒一拍,建房失败回退局间、15 秒后重试。
	tournamentSeasonSmokeAutoLaunchSlack = 60 * time.Second
	// 等自动开局期间全员续地域探测的间隔。成局要全员探测没过期(match 默认 120 秒有效,最短可配 30 秒)。
	tournamentSeasonSmokeProbeRefresh = 20 * time.Second
)

var (
	tipTournamentStageClosed   = uint32(tiptable.MatchError_kMatchTournamentStageClosed)
	tipTournamentMatchNotReady = uint32(tiptable.MatchError_kMatchTournamentMatchNotReady)
	// 观战喝彩还在冷却(每人每场 5 秒一次)。
	tipTournamentSpectateCheerCooldown = uint32(tiptable.MatchError_kMatchTournamentSpectateCheerCooldown)
	// tipTeamMemberNotReady 复用 team_smoke_scenario.go 中的同包声明（TeamError_kTeamMemberNotReady）。
	// MATCH_RUN_MODE 不是 dev / test 时,match 拒绝 GM 指令回的码(go/match/internal/logic/tournament_gm_logic.go)。
	tipTournamentGmRefused = uint32(tiptable.CommonError_kFeatureUnavailable)
)

// tournamentSmokeGmSend 发一次 GmAdvanceTournamentStage 并返回业务码;传输错误与信封拒绝由它自己判失败。
type tournamentSmokeGmSend func(*match.GmAdvanceTournamentStageRequest, *match.GmAdvanceTournamentStageResponse) uint32

// tournamentSmokeGmAdvance 用 GM 指令把 season 推进一个阶段,返回推进后的赛季。
func tournamentSmokeGmAdvance(season *match.TournamentSeasonView, send tournamentSmokeGmSend) (*match.TournamentSeasonView, error) {
	resp := &match.GmAdvanceTournamentStageResponse{}
	tip := send(&match.GmAdvanceTournamentStageRequest{SeasonId: season.GetSeasonId(), ExpectedStage: season.GetStage()}, resp)
	return tournamentSmokeGmOutcome(season, tip, resp.GetSeason())
}

// tournamentSmokeGmOutcome 是 tournamentSmokeGmAdvance 的结局判定(纯函数,单测见 tournament_season_smoke_scenario_test.go)。
// now 是回包带回的当前赛季。期望的阶段已被 match 的定时器推过时(例如没有淘汰赛的赛季,5 秒内自己结算),
// 服务端回 kMatchTournamentStageClosed 并带上当前赛季:只要赛季确实前进了,就照单采用,不算失败。
func tournamentSmokeGmOutcome(from *match.TournamentSeasonView, tip uint32, now *match.TournamentSeasonView) (*match.TournamentSeasonView, error) {
	moved := now.GetSeasonId() != 0 && (now.GetSeasonId() != from.GetSeasonId() || now.GetStage() != from.GetStage())
	switch {
	case moved && (tip == 0 || tip == tipTournamentStageClosed):
		return now, nil
	case tip == tipTournamentGmRefused:
		return nil, fmt.Errorf("GmAdvanceTournamentStage was refused with tip=%d: match runs GM client RPCs only when MATCH_RUN_MODE is dev or test "+
			"(tools/scripts/start_game.ps1 sets it; the match log has a \"[match] GM client RPCs allowed=\" line at startup)", tip)
	case tip == tipTournamentMatchNotReady:
		// 还有海选或淘汰赛对局已就绪或在打时,match 在切阶段的事务里拒绝(authority.ErrTournamentGamesInFlight)。
		return nil, fmt.Errorf("GmAdvanceTournamentStage(season=%d stage=%s) returned tip=%d: a game of this season is ready or still in battle "+
			"and the stage does not change until it lands; a battle left by an earlier run lands when it ends, or when match aborts it at its "+
			"authority deadline and puts the match back to replayable. Wait and rerun, or wipe the local database (the game is not live)",
			from.GetSeasonId(), from.GetStage(), tip)
	default:
		return nil, fmt.Errorf("GmAdvanceTournamentStage(season=%d stage=%s) returned tip=%d with season=%d stage=%s; "+
			"the match log has the cause in a \"[tournament] GmAdvanceTournamentStage\" line",
			from.GetSeasonId(), from.GetStage(), tip, now.GetSeasonId(), now.GetStage())
	}
}

// tournamentSmokeRollToRegistration 用 GM 把赛季推到报名期,返回到达的赛季与 GM 步数。
// fresh 为 true 时一定推到下一个新赛季的报名期:当前赛季已报名的战队全部随本季结算掉,新赛季一支队都没有;
// 为 false 时当前已在报名期就原样返回。
func tournamentSmokeRollToRegistration(season *match.TournamentSeasonView, fresh bool, send tournamentSmokeGmSend) (*match.TournamentSeasonView, int, error) {
	startSeasonID := season.GetSeasonId()
	for steps := 0; ; steps++ {
		if season.GetStage() == match.TournamentStage_TOURNAMENT_STAGE_REGISTRATION && (!fresh || season.GetSeasonId() > startSeasonID) {
			return season, steps, nil
		}
		if steps == tournamentSmokeMaxGmSteps {
			return nil, steps, fmt.Errorf("season %d is in stage %s after %d GM steps from season %d; GmAdvanceTournamentStage does not move the season forward",
				season.GetSeasonId(), season.GetStage(), steps, startSeasonID)
		}
		next, err := tournamentSmokeGmAdvance(season, send)
		if err != nil {
			return nil, steps, err
		}
		season = next
	}
}

// tournamentSmokeFight 让 bot 打完 battleId 这一局:等开战 → 建直连 → 锁定战前变阵 → 等亮牌开打 → 自动战斗到终局。
// since 是发起开战之前的留底下标。只在驱动 bot 的那一个 goroutine 上调用。
//
// 锦标赛开了技能禁选(规则表 skill_ban_slots_per_team),开局先进战前变阵期:BattleStart 带 prep_state.active,
// 变阵期里 SetAutoBattle 会被 battle 拒绝(kFeatureUnavailable)。全员锁定(UpdateBattlePrep ready)就亮牌开打,
// battle 再推一次 BattleStart;没锁齐就等满变阵时限。所以先锁定、等到第二次 BattleStart,再开自动战斗。
func tournamentSmokeFight(bot *teamSmokeBot, since int, battleId uint64) error {
	newStart := func() *battle.BattleStartS2C { return &battle.BattleStartS2C{} }
	start, err := teamSmokeWaitPush(bot, since, game.BattleClientPlayerNotifyBattleStartMessageId, teamSmokeBattleStartTimeout, newStart,
		func(s *battle.BattleStartS2C) bool { return s.GetBattleId() == battleId })
	if err != nil {
		return fmt.Errorf("%s waiting for BattleStart of battle_id=%d: %w", bot.name, battleId, err)
	}
	direct, err := bot.connectBattle(since, battleId)
	if err != nil {
		return err
	}
	defer direct.Close()
	if start.GetState().GetPrepState().GetActive() {
		if err := direct.Send(game.BattleClientPlayerUpdateBattlePrepMessageId, &battle.UpdateBattlePrepRequest{BattleId: battleId, Ready: true}); err != nil {
			return fmt.Errorf("%s sending UpdateBattlePrep(ready) for battle_id=%d over the direct connection: %w", bot.name, battleId, err)
		}
		bot.stats.MsgSent()
		if _, err := teamSmokeWaitPush(bot, since, game.BattleClientPlayerNotifyBattleStartMessageId, tournamentSeasonSmokePrepBudget, newStart,
			func(s *battle.BattleStartS2C) bool {
				return s.GetBattleId() == battleId && !s.GetState().GetPrepState().GetActive()
			}); err != nil {
			return fmt.Errorf("%s waiting for the prep phase of battle_id=%d to end: %w", bot.name, battleId, err)
		}
	}
	_, err = bot.finishBattleOn(direct, since, battleId)
	return err
}

// tournamentSmokeSpectate 让观众在还没打完的 battleID 里喝一次彩、说一句话,再各拉一次。
// 两条路的状态都在 match 私有 Redis:喝彩由一段 Lua 成批写进这一场的槽,冷却键在玩家自己的槽。单测只跑过 miniredis,
// 真 Redis Cluster 上脚本能不能执行、键有没有跨槽,只有这一步能看出来。
func tournamentSmokeSpectate(run *tournamentSmokeRun, step string, fan *teamSmokeBot, battleID uint64) {
	cheer := &match.SendTournamentSpectateCheerRequest{BattleId: battleID, PhraseId: 1}
	sent := &match.SendTournamentSpectateCheerResponse{}
	run.expectSuccess(step, fan, "SendTournamentSpectateCheer", game.MatchServiceSendTournamentSpectateCheerMessageId, cheer, sent)
	secondTip := run.request(step, fan, "SendTournamentSpectateCheer", game.MatchServiceSendTournamentSpectateCheerMessageId, cheer,
		&match.SendTournamentSpectateCheerResponse{})
	pulled := &match.GetTournamentSpectateCheerResponse{}
	run.expectSuccess(step, fan, "GetTournamentSpectateCheer", game.MatchServiceGetTournamentSpectateCheerMessageId,
		&match.GetTournamentSpectateCheerRequest{BattleId: battleID}, pulled)
	// 这一局只有这一个观众:头一次之后人气恰好是 1,冷却里的第二次被拒、不计数,拉到的还是 1。
	if sent.GetCountA() != 1 || len(sent.GetRecentCheers()) != 1 || secondTip != tipTournamentSpectateCheerCooldown ||
		pulled.GetCountA() != 1 || len(pulled.GetRecentCheers()) != 1 {
		run.fail(step, "spectate cheers of battle_id=%d: the first answered count_a=%d recent=%d, the second within the cooldown answered tip=%d, "+
			"the pull answered count_a=%d recent=%d; want 1 and 1, tip %d, 1 and 1", battleID, sent.GetCountA(), len(sent.GetRecentCheers()),
			secondTip, pulled.GetCountA(), len(pulled.GetRecentCheers()), tipTournamentSpectateCheerCooldown)
	}

	said := &match.SendBattleSpectateChatResponse{}
	if tip := run.request(step, fan, "SendBattleSpectateChat", game.MatchServiceSendBattleSpectateChatMessageId,
		&match.SendBattleSpectateChatRequest{BattleId: battleID, Content: "甲队加油"}, said); tip != 0 {
		run.fail(step, "SendBattleSpectateChat to battle_id=%d returned tip=%d; match logs internal failures as \"[spectate_chat]\"", battleID, tip)
	}
	heard := &match.PullBattleSpectateChatResponse{}
	if tip := run.request(step, fan, "PullBattleSpectateChat", game.MatchServicePullBattleSpectateChatMessageId,
		&match.PullBattleSpectateChatRequest{BattleId: battleID}, heard); tip != 0 {
		run.fail(step, "PullBattleSpectateChat of battle_id=%d returned tip=%d; match logs internal failures as \"[spectate_chat]\"", battleID, tip)
	}
	if said.GetMessage().GetSeq() == 0 || len(heard.GetMessages()) != 1 || heard.GetMessages()[0].GetSeq() != said.GetMessage().GetSeq() {
		run.fail(step, "spectate chat of battle_id=%d: sent seq=%d but the pull answered enabled=%v with %d messages, want exactly that one",
			battleID, said.GetMessage().GetSeq(), heard.GetEnabled(), len(heard.GetMessages()))
	}
	run.pass(step, "battle_id=%d: one cheer counted, the second refused by the cooldown, one chat message delivered", battleID)
}

// tournamentSmokeClaimError 核对一次领奖的回包(纯函数):恰好领到本季 want 这几档各一条,状态已领取;
// 带附件(银两或物品)的必须发成了邮件,mail_id 非 0。
func tournamentSmokeClaimError(rewards []*match.TournamentPlayerRewardView, seasonID uint32, want ...match.TournamentRewardTierKind) error {
	if len(rewards) != len(want) {
		return fmt.Errorf("claimed %d rewards, want exactly %v", len(rewards), want)
	}
	unclaimed := make(map[match.TournamentRewardTierKind]int, len(want))
	for _, tier := range want {
		unclaimed[tier]++
	}
	for _, reward := range rewards {
		if reward.GetSeasonId() != seasonID || unclaimed[reward.GetTierKind()] == 0 {
			return fmt.Errorf("claimed season %d tier %s, want season %d tiers %v", reward.GetSeasonId(), reward.GetTierKind(), seasonID, want)
		}
		unclaimed[reward.GetTierKind()]--
		if reward.GetDeliveryState() != match.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMED {
			return fmt.Errorf("reward %d is %s after the claim, want %s", reward.GetRewardId(), reward.GetDeliveryState(),
				match.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMED)
		}
		if (reward.GetGoldAmount() > 0 || len(reward.GetItems()) > 0) && reward.GetMailId() == 0 {
			return fmt.Errorf("reward %d carries gold=%d and %d items but mail_id=0; attachments are only delivered by mail",
				reward.GetRewardId(), reward.GetGoldAmount(), len(reward.GetItems()))
		}
	}
	return nil
}

// tournamentSmokePrediction 是观众押的一场:押 predicted 赢 matchID,实际胜者是 winner。
type tournamentSmokePrediction struct {
	matchID, predicted, winner uint64
}

// tournamentSmokePredictionError 核对观众的神机问道榜(纯函数):每条预测都已按实际胜者结算(命中 1、未中 2),
// 命中场数与之一致(观众只押了这几场)。
func tournamentSmokePredictionError(board *match.GetTournamentPredictionBoardResponse, predictions ...tournamentSmokePrediction) error {
	wantHits := uint32(0)
	for _, want := range predictions {
		wantState := uint32(2)
		if want.predicted == want.winner {
			wantState = 1
			wantHits++
		}
		var entry *match.TournamentPredictionEntryView
		for _, candidate := range board.GetMyPredictions() {
			if candidate.GetMatchId() == want.matchID {
				entry = candidate
				break
			}
		}
		if entry == nil {
			return fmt.Errorf("the prediction board has no entry for match %d (%d entries)", want.matchID, len(board.GetMyPredictions()))
		}
		if entry.GetPredictedSquadId() != want.predicted || entry.GetWinnerSquadId() != want.winner || entry.GetResultState() != wantState {
			return fmt.Errorf("prediction on match %d: predicted=%d winner=%d result_state=%d, want predicted=%d winner=%d result_state=%d",
				want.matchID, entry.GetPredictedSquadId(), entry.GetWinnerSquadId(), entry.GetResultState(), want.predicted, want.winner, wantState)
		}
	}
	if board.GetMyHitCount() != wantHits {
		return fmt.Errorf("my_hit_count=%d, want %d", board.GetMyHitCount(), wantHits)
	}
	return nil
}

// RunTournamentSeasonSmoke 是 main.go `mode: tournament-season-smoke` 的入口。任一步失败以退出码 1 结束进程。
func RunTournamentSeasonSmoke(cfg *config.Config) {
	run := newTournamentSmokeRun(cfg, "tournament-season-smoke", "TOURNAMENT_SEASON_SMOKE", "robot_96")
	fail, pass, loginAll, expectSuccess, overview, gmSend := run.fail, run.pass, run.loginAll, run.expectSuccess, run.overview, run.gmSend
	runStamp, startedAt := run.runStamp, run.startedAt

	// ---- S1:观众登录,推到一个全新赛季的报名期 ----
	fan := loginAll("S1-login", []string{"F"}, 0)[0]
	advance := func(step string, from *match.TournamentSeasonView, want match.TournamentStage) *match.TournamentSeasonView {
		return run.advance(step, fan, from, want)
	}
	startSeason := overview("S1-overview", fan).GetCurrentSeason()
	season, gmSteps, err := tournamentSmokeRollToRegistration(startSeason, true, gmSend("S1-roll", fan))
	if err != nil {
		fail("S1-roll", "%v", err)
	}
	seasonID := season.GetSeasonId()
	teamSize := int(season.GetBattleTeamSize())
	qualifierMatches := season.GetParticipationMinMatches()
	if teamSize < 2 || teamSize > tournamentRegistrationSmokeMaxTeamSize || season.GetRosterMaxSize() < uint32(teamSize) ||
		qualifierMatches < 1 || qualifierMatches > tournamentSeasonSmokeMaxQualifierMatches || season.GetQualifierMaxMatches() < qualifierMatches {
		fail("S1-roll", "battle_team_size=%d roster_max_size=%d participation_min_matches=%d qualifier_max_matches=%d is outside what this smoke handles "+
			"(team size 2..%d, roster >= team size, 1..%d qualifier matches within the qualifier limit); review the smoke",
			teamSize, season.GetRosterMaxSize(), qualifierMatches, season.GetQualifierMaxMatches(),
			tournamentRegistrationSmokeMaxTeamSize, tournamentSeasonSmokeMaxQualifierMatches)
	}
	pass("S1-roll", "season %d %s -> season %d %s in %d GM steps; min_level=%d battle_team_size=%d qualifier_matches=%d",
		startSeason.GetSeasonId(), startSeason.GetStage(), seasonID, season.GetStage(), gmSteps, season.GetMinLevel(), teamSize, qualifierMatches)

	// ---- S2:两队队员登录 ----
	names := make([]string, 0, 2*teamSize)
	for _, side := range []string{"A", "B"} {
		for index := 1; index <= teamSize; index++ {
			names = append(names, fmt.Sprintf("%s%d", side, index))
		}
	}
	fighters := loginAll("S2-login", names, 1)
	squadA, squadB := fighters[:teamSize], fighters[teamSize:]
	captainA, captainB := squadA[0], squadB[0]
	pass("S2-login", "accounts=robot_96%d1..%d", runStamp, len(fighters))

	// ---- S3:队员升到参赛等级 ----
	minLevel := season.GetMinLevel()
	run.raiseToLevel("S3-gm-level", fighters, minLevel)
	pass("S3-gm-level", "%d fighters are level %d", len(fighters), minLevel)

	// ---- S4:两队建队、入队、排阵、锁定报名 ----
	buildSquad := run.buildSquad
	// 队名 2..12 个字,同季不重名:前缀 3 个字加时间戳低 9 位。
	nameSuffix := runStamp % 1_000_000_000
	squadAID := buildSquad("S4-squad-a", fmt.Sprintf("问道甲%d", nameSuffix), squadA)
	squadBID := buildSquad("S4-squad-b", fmt.Sprintf("问道乙%d", nameSuffix), squadB)
	pass("S4-register", "squad A=%d and squad B=%d registered with %d members each", squadAID, squadBID, teamSize)

	// ---- S5:观众给甲队助威 ----
	// 客户端只按总览的 cheer_window_open 显示助威按钮(D28),所以先核对它,三个分支各在 S5、S8、S10 核一次。
	if !overview("S5-cheer", fan).GetCurrentSeason().GetCheerWindowOpen() {
		fail("S5-cheer", "the overview says cheer_window_open=false during registration, so the client hides the cheer button; "+
			"match computes it in tournamentCheerWindowOpenTx")
	}
	cheered := &match.CheerTournamentSquadResponse{}
	expectSuccess("S5-cheer", fan, "CheerTournamentSquad", game.MatchServiceCheerTournamentSquadMessageId,
		&match.CheerTournamentSquadRequest{SquadId: squadAID}, cheered)
	if cheered.GetSquadId() != squadAID || cheered.GetSquadCheerCount() < 1 {
		fail("S5-cheer", "CheerTournamentSquad answered squad_id=%d cheer_count=%d, want squad %d with at least 1 cheer",
			cheered.GetSquadId(), cheered.GetSquadCheerCount(), squadAID)
	}
	pass("S5-cheer", "fan cheered squad %d (cheer_count=%d)", squadAID, cheered.GetSquadCheerCount())

	// ---- S6:推进到海选 ----
	season = advance("S6-qualifier", season, match.TournamentStage_TOURNAMENT_STAGE_QUALIFIER)
	pass("S6-qualifier", "season %d is in %s", seasonID, season.GetStage())

	// launch 两队队长先后发 StartTournamentMatch(甲队先),返回成局的 battle_id 与留底下标(见 tournamentSmokeRun.launch)。
	launch := func(step string, matchID uint64) (uint64, []int) {
		return run.launch(step, matchID, captainA, captainB, fighters)
	}
	// awaitAutoLaunch 谁都不点就绪,等 BO3 局间换阵到点由 match 自动开下一局,返回成局的 battle_id 与留底下标。
	// 成局要全员的地域探测没过期:机器人等的时候定期续探测;真客户端在有战队时由 TournamentUiRoot 在后台续探测。
	awaitAutoLaunch := func(step string, matchID uint64) (uint64, []int) {
		if err := teamSmokeEnsureNetworkProbes(fighters...); err != nil {
			fail(step, "network probe: %v", err)
		}
		// mark 必须在自动开局之前:成局后的推送可能先于下面的总览轮询看到 battle_id。
		marks := make([]int, len(fighters))
		for i, bot := range fighters {
			marks[i] = bot.mark()
		}
		first := overview(step, captainA)
		budget := tournamentSeasonSmokeAutoLaunchSlack
		if waitMs := first.GetMyActiveMatch().GetIntermissionDeadlineMs(); waitMs > first.GetServerTimeMs() {
			budget += time.Duration(waitMs-first.GetServerTimeMs()) * time.Millisecond
		}
		deadline := time.Now().Add(budget)
		nextProbe := time.Now().Add(tournamentSeasonSmokeProbeRefresh)
		for {
			active := overview(step, captainA).GetMyActiveMatch()
			if active.GetMatchId() == matchID && active.GetState() == match.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE && active.GetBattleId() != 0 {
				return active.GetBattleId(), marks
			}
			if time.Now().After(deadline) {
				fail(step, "match %d is still state=%s game=%d %s after the intermission was due; match auto-launches it on the 5-second "+
					"season tick, look for \"[tournament] driver intermission\" in the match log", matchID, active.GetState(),
					active.GetCurrentGameIndex(), budget)
			}
			if time.Now().After(nextProbe) {
				if err := teamSmokeEnsureNetworkProbes(fighters...); err != nil {
					fail(step, "network probe: %v", err)
				}
				nextProbe = time.Now().Add(tournamentSeasonSmokeProbeRefresh)
			}
		}
	}
	// fight 让两队全员打完 battleID 这一局。
	fight := func(step string, battleID uint64, marks []int) {
		run.fight(step, battleID, fighters, marks)
	}

	// ---- S7:海选 ----
	for matchNo := uint32(1); matchNo <= qualifierMatches; matchNo++ {
		step := fmt.Sprintf("S7-qualifier-%d", matchNo)
		battleID, marks := launch(step, 0)
		fight(step, battleID, marks)
		// 结果经 battle → Kafka → match 记进两队战绩(同一个事务),看甲队的就够。
		deadline := time.Now().Add(tournamentSeasonSmokeResultBudget)
		for {
			mine := overview(step, captainA).GetMySquad()
			if mine.GetQualifierPlayed() >= matchNo {
				pass(step, "battle_id=%d recorded; squad A qualifier played=%d points=%d", battleID, mine.GetQualifierPlayed(), mine.GetQualifierPoints())
				break
			}
			if time.Now().After(deadline) {
				fail(step, "squad %d still has qualifier_played=%d %s after battle_id=%d ended, want %d; match applies tournament results "+
					"from the battle result topic, look for \"[tournament]\" errors in the match log",
					squadAID, mine.GetQualifierPlayed(), tournamentSeasonSmokeResultBudget, battleID, matchNo)
			}
		}
	}
	for _, captain := range []*teamSmokeBot{captainA, captainB} {
		if mine := overview("S7-qualifier", captain).GetMySquad(); mine.GetQualifierPlayed() != qualifierMatches {
			fail("S7-qualifier", "squad %d has qualifier_played=%d after the qualifier, want %d", mine.GetSquadId(), mine.GetQualifierPlayed(), qualifierMatches)
		}
	}

	// ---- S8:推进到淘汰赛,两强决赛 ----
	season = advance("S8-knockout", season, match.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT)
	if season.GetKnockoutTeamCount() != 2 {
		fail("S8-knockout", "knockout_team_count=%d, want 2 (the two registered squads make a final)", season.GetKnockoutTeamCount())
	}
	knockout := overview("S8-knockout", captainA)
	if !knockout.GetCurrentSeason().GetCheerWindowOpen() {
		fail("S8-knockout", "the overview says cheer_window_open=false before any knockout match started; "+
			"cheering stays open until the first knockout match starts (tournamentCheerWindowOpenTx in match)")
	}
	final := knockout.GetMyActiveMatch()
	sides := map[uint64]bool{final.GetSquadAId(): true, final.GetSquadBId(): true}
	if final.GetMatchId() == 0 || final.GetPhase() != match.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT || !sides[squadAID] || !sides[squadBID] {
		fail("S8-knockout", "squad A's active match is match_id=%d phase=%s squads %d vs %d, want the knockout final between %d and %d",
			final.GetMatchId(), final.GetPhase(), final.GetSquadAId(), final.GetSquadBId(), squadAID, squadBID)
	}
	bestOf := max(final.GetBestOf(), 1)
	pass("S8-knockout", "final match_id=%d best_of=%d", final.GetMatchId(), bestOf)

	// ---- S9:观众预测甲队赢决赛(开打之前才能预测) ----
	predicted := &match.PredictTournamentMatchResponse{}
	expectSuccess("S9-predict", fan, "PredictTournamentMatch", game.MatchServicePredictTournamentMatchMessageId,
		&match.PredictTournamentMatchRequest{MatchId: final.GetMatchId(), PredictedSquadId: squadAID}, predicted)
	if predicted.GetMatchId() != final.GetMatchId() || predicted.GetPredictedSquadId() != squadAID {
		fail("S9-predict", "PredictTournamentMatch answered match_id=%d predicted=%d, want match %d and squad %d",
			predicted.GetMatchId(), predicted.GetPredictedSquadId(), final.GetMatchId(), squadAID)
	}
	pass("S9-predict", "fan predicted squad %d on match %d (votes %d:%d)", squadAID, final.GetMatchId(), predicted.GetPredictCountA(), predicted.GetPredictCountB())

	// ---- S10:逐局打决赛 ----
	finalGames, autoLaunchedGames := uint32(0), 0
	decided := false
	for gameNo := uint32(1); gameNo <= bestOf && !decided; gameNo++ {
		step := fmt.Sprintf("S10-final-game-%d", gameNo)
		var battleID uint64
		var marks []int
		if gameNo == 2 {
			battleID, marks = awaitAutoLaunch(step, final.GetMatchId())
			autoLaunchedGames++
		} else {
			battleID, marks = launch(step, final.GetMatchId())
		}
		if gameNo == 1 {
			// 必须在 fight 之前:打完以后观战交流就关了。
			tournamentSmokeSpectate(run, "S10-spectate", fan, battleID)
		}
		fight(step, battleID, marks)
		finalGames = gameNo
		// 这一局记进比分后,对局要么进入局间换阵(下一局序号 gameNo+1),要么决出胜负、不再是活跃对局。
		deadline := time.Now().Add(tournamentSeasonSmokeResultBudget)
		for {
			active := overview(step, captainA).GetMyActiveMatch()
			if active.GetMatchId() != final.GetMatchId() {
				decided = true
				break
			}
			if active.GetState() == match.TournamentMatchState_TOURNAMENT_MATCH_STATE_INTERMISSION && active.GetCurrentGameIndex() == gameNo+1 {
				break
			}
			if time.Now().After(deadline) {
				fail(step, "final match %d is still state=%s game=%d wins=%d:%d %s after battle_id=%d ended; match applies tournament results "+
					"from the battle result topic, look for \"[tournament]\" errors in the match log",
					final.GetMatchId(), active.GetState(), active.GetCurrentGameIndex(), active.GetWinsA(), active.GetWinsB(),
					tournamentSeasonSmokeResultBudget, battleID)
			}
		}
		pass(step, "battle_id=%d recorded; final decided=%v", battleID, decided)
	}
	if !decided {
		fail("S10-final", "final match %d is not decided after %d games (best_of=%d)", final.GetMatchId(), finalGames, bestOf)
	}
	if overview("S10-final", fan).GetCurrentSeason().GetCheerWindowOpen() {
		fail("S10-final", "the overview still says cheer_window_open=true after the knockout final was played, so the client keeps "+
			"showing the cheer button; match closes cheering once any knockout match starts (tournamentCheerWindowOpenTx)")
	}

	// ---- S11:等赛季结算 ----
	deadline := time.Now().Add(tournamentSeasonSmokeSettleBudget)
	for season.GetStage() != match.TournamentStage_TOURNAMENT_STAGE_SETTLED {
		if time.Now().After(deadline) {
			fail("S11-settle", "season %d is still in stage %s %s after the final was decided; match settles it on the 5-second "+
				"season driver tick once a champion exists, look for \"[tournament] season advance tick failed\" in the match log",
				season.GetSeasonId(), season.GetStage(), tournamentSeasonSmokeSettleBudget)
		}
		season = overview("S11-settle", fan).GetCurrentSeason()
	}
	champion := season.GetChampionSquadId()
	if season.GetSeasonId() != seasonID || (champion != squadAID && champion != squadBID) {
		fail("S11-settle", "season %d settled with champion squad %d, want season %d won by squad %d or %d",
			season.GetSeasonId(), champion, seasonID, squadAID, squadBID)
	}
	type squadSide struct {
		members []*teamSmokeBot
		squadID uint64
	}
	squadSides := []squadSide{{squadA, squadAID}, {squadB, squadBID}}
	for _, side := range squadSides {
		wantRank := uint32(2)
		if side.squadID == champion {
			wantRank = 1
		}
		if mine := overview("S11-settle", side.members[0]).GetMySquad(); mine.GetSquadId() != side.squadID || mine.GetFinalRank() != wantRank {
			fail("S11-settle", "squad %d has final_rank=%d (overview squad %d), want %d", side.squadID, mine.GetFinalRank(), mine.GetSquadId(), wantRank)
		}
	}
	pass("S11-settle", "season %d settled: champion squad %d", seasonID, champion)

	// ---- S12:领奖 ----
	claimed := 0
	claim := func(bot *teamSmokeBot, want match.TournamentRewardTierKind) {
		run.claimRewards("S12-claim", bot, seasonID, want)
		claimed++
	}
	for _, side := range squadSides {
		want := match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_RUNNER_UP
		if side.squadID == champion {
			want = match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHAMPION
		}
		for _, bot := range side.members {
			claim(bot, want)
		}
	}
	claim(fan, match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHEER)
	pass("S12-claim", "%d rewards claimed and mailed", claimed)

	// ---- S13:神机问道榜 ----
	board := &match.GetTournamentPredictionBoardResponse{}
	expectSuccess("S13-prediction-board", fan, "GetTournamentPredictionBoard", game.MatchServiceGetTournamentPredictionBoardMessageId,
		&match.GetTournamentPredictionBoardRequest{SeasonId: seasonID}, board)
	if err := tournamentSmokePredictionError(board, tournamentSmokePrediction{matchID: final.GetMatchId(), predicted: squadAID, winner: champion}); err != nil {
		fail("S13-prediction-board", "%v", err)
	}
	pass("S13-prediction-board", "prediction on match %d settled, hits=%d", final.GetMatchId(), board.GetMyHitCount())

	// ---- S14:推进到下一赛季的报名期 ----
	next, err := tournamentSmokeGmAdvance(season, gmSend("S14-next-season", fan))
	if err != nil {
		fail("S14-next-season", "%v", err)
	}
	if next.GetSeasonId() != seasonID+1 || next.GetStage() != match.TournamentStage_TOURNAMENT_STAGE_REGISTRATION {
		fail("S14-next-season", "after GmAdvanceTournamentStage the season is %d in stage %s, want season %d in stage %s",
			next.GetSeasonId(), next.GetStage(), seasonID+1, match.TournamentStage_TOURNAMENT_STAGE_REGISTRATION)
	}
	pass("S14-next-season", "season %d is in %s", next.GetSeasonId(), next.GetStage())

	// ---- 全部断言通过 ----
	zap.L().Info(fmt.Sprintf("TOURNAMENT_SEASON_SMOKE_OK season=%d champion_squad=%d qualifier_battles=%d final_games=%d auto_launched_games=%d rewards_claimed=%d next_season=%d elapsed=%ds",
		seasonID, champion, qualifierMatches, finalGames, autoLaunchedGames, claimed, next.GetSeasonId(), int(time.Since(startedAt).Seconds())))
	run.cleanup()
	// 正常返回,main 里该分支 return 后进程退出码为 0。
}
