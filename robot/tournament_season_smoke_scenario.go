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
//	S5 观众给甲队助威。
//	S6 GM 推进到海选。
//	S7 两队打 participation_min_matches 场海选(保底完赛场次):甲队队长挂单、乙队队长配对成局,
//	   六人直连、锁定战前变阵、自动战斗打到终局,再等 match 把这一场记进两队战绩。
//	S8 GM 推进到淘汰赛:两强决赛(规则表开了四强起 BO3,决赛是 BO3)。
//	S9 观众预测甲队赢决赛。
//	S10 逐局打决赛,局间两队队长重新备战,直到决出胜负。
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
// 每步通过另有一行 `[tournament-season-smoke] PASS step=… elapsed=…s`,门禁超时(每个场景 600 秒)时看它停在哪一步。
// 前置条件见 etc/tournament_season_smoke.yaml 文件头。

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"proto/battle"
	"proto/match"
	"proto/scene"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/metrics"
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
)

var (
	tipTournamentStageClosed   = uint32(tiptable.MatchError_kMatchTournamentStageClosed)
	tipTournamentMatchNotReady = uint32(tiptable.MatchError_kMatchTournamentMatchNotReady)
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

// tournamentSeasonSmokeFight 让 bot 打完 battleId 这一局:等开战 → 建直连 → 锁定战前变阵 → 等亮牌开打 → 自动战斗到终局。
// since 是发起开战之前的留底下标。只在驱动 bot 的那一个 goroutine 上调用。
//
// 锦标赛开了技能禁选(规则表 skill_ban_slots_per_team),开局先进战前变阵期:BattleStart 带 prep_state.active,
// 变阵期里 SetAutoBattle 会被 battle 拒绝(kFeatureUnavailable)。全员锁定(UpdateBattlePrep ready)就亮牌开打,
// battle 再推一次 BattleStart;没锁齐就等满变阵时限。所以先锁定、等到第二次 BattleStart,再开自动战斗。
func tournamentSeasonSmokeFight(bot *teamSmokeBot, since int, battleId uint64) error {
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

// tournamentSeasonSmokeClaimError 核对一次领奖的回包(纯函数):恰好领到一条本季 want 档的奖励,状态已领取;
// 带附件(银两或物品)的必须发成了邮件,mail_id 非 0。
func tournamentSeasonSmokeClaimError(rewards []*match.TournamentPlayerRewardView, seasonID uint32, want match.TournamentRewardTierKind) error {
	if len(rewards) != 1 {
		return fmt.Errorf("claimed %d rewards, want exactly one %s", len(rewards), want)
	}
	reward := rewards[0]
	if reward.GetSeasonId() != seasonID || reward.GetTierKind() != want {
		return fmt.Errorf("claimed season %d tier %s, want season %d tier %s", reward.GetSeasonId(), reward.GetTierKind(), seasonID, want)
	}
	if reward.GetDeliveryState() != match.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMED {
		return fmt.Errorf("reward %d is %s after the claim, want %s", reward.GetRewardId(), reward.GetDeliveryState(),
			match.TournamentRewardDeliveryState_TOURNAMENT_REWARD_DELIVERY_CLAIMED)
	}
	if (reward.GetGoldAmount() > 0 || len(reward.GetItems()) > 0) && reward.GetMailId() == 0 {
		return fmt.Errorf("reward %d carries gold=%d and %d items but mail_id=0; attachments are only delivered by mail",
			reward.GetRewardId(), reward.GetGoldAmount(), len(reward.GetItems()))
	}
	return nil
}

// tournamentSeasonSmokePredictionError 核对观众的神机问道榜(纯函数):matchID 那条预测已按冠军结算(命中 1、未中 2),
// 命中场数与之一致。
func tournamentSeasonSmokePredictionError(board *match.GetTournamentPredictionBoardResponse, matchID, predicted, champion uint64) error {
	wantState, wantHits := uint32(2), uint32(0)
	if predicted == champion {
		wantState, wantHits = 1, 1
	}
	for _, entry := range board.GetMyPredictions() {
		if entry.GetMatchId() != matchID {
			continue
		}
		if entry.GetPredictedSquadId() != predicted || entry.GetWinnerSquadId() != champion || entry.GetResultState() != wantState {
			return fmt.Errorf("prediction on match %d: predicted=%d winner=%d result_state=%d, want predicted=%d winner=%d result_state=%d",
				matchID, entry.GetPredictedSquadId(), entry.GetWinnerSquadId(), entry.GetResultState(), predicted, champion, wantState)
		}
		if board.GetMyHitCount() != wantHits {
			return fmt.Errorf("my_hit_count=%d, want %d", board.GetMyHitCount(), wantHits)
		}
		return nil
	}
	return fmt.Errorf("the prediction board has no entry for match %d (%d entries)", matchID, len(board.GetMyPredictions()))
}

// RunTournamentSeasonSmoke 是 main.go `mode: tournament-season-smoke` 的入口。任一步失败以退出码 1 结束进程。
func RunTournamentSeasonSmoke(cfg *config.Config) {
	// loginAndEnterScenario 从这个包级变量读认证方式(password / satoken)
	loginTestCfg = cfg

	stats := robotStatsRef
	if stats == nil {
		stats = metrics.NewStats()
	}
	startedAt := time.Now()

	var bots []*teamSmokeBot
	cleanup := func() {
		for _, bot := range bots {
			_ = leaveGame(bot.gc, stats)
			gameobject.PlayerList.Delete(bot.gc.PlayerId)
			bot.gc.Close()
		}
	}
	fail := func(step, format string, args ...any) {
		zap.L().Error(fmt.Sprintf("TOURNAMENT_SEASON_SMOKE_FAIL step=%s reason=%s", step, fmt.Sprintf(format, args...)))
		cleanup()
		_ = zap.L().Sync()
		os.Exit(1)
	}
	pass := func(step, format string, args ...any) {
		zap.L().Info(fmt.Sprintf("[tournament-season-smoke] PASS step=%s elapsed=%ds %s", step, int(time.Since(startedAt).Seconds()), fmt.Sprintf(format, args...)))
	}

	// 账号前缀必须是 robot_ 才会命中 login 侧 DevPasswordAuth;96 段不与其它冒烟重叠(报名冒烟是 95 段)。
	runStamp := time.Now().UnixMilli()
	// loginAll 并发登录 names 这几个账号(序号从 firstIndex 起)。先收齐已登录的会话再判错,否则某人失败时其他人的会话不会被 cleanup 收尾。
	loginAll := func(step string, names []string, firstIndex int) []*teamSmokeBot {
		logged := make([]*teamSmokeBot, len(names))
		errs := make([]error, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Add(1)
			go func(i int, name string) {
				defer wg.Done()
				logged[i], errs[i] = teamSmokeLogin(cfg, name, fmt.Sprintf("robot_96%d%d", runStamp, firstIndex+i), stats)
			}(i, name)
		}
		wg.Wait()
		for _, bot := range logged {
			if bot != nil {
				bots = append(bots, bot)
			}
		}
		for i, err := range errs {
			if err != nil {
				fail(step, "%s (account robot_96%d%d): %v", names[i], runStamp, firstIndex+i, err)
			}
		}
		return logged
	}
	// request 发一个锦标赛请求并返回业务码。传输错误与信封拒绝(gate / 路由服没把请求送到 match)在这里失败。
	// 同一账号相邻请求至少隔 tournamentRegistrationSmokeRequestGap:锦标赛的消息号吃 gate 默认限流档(3 次 / 窗口)。
	request := func(step string, bot *teamSmokeBot, method string, messageId uint32, req proto.Message, resp tournamentSmokeResponse) uint32 {
		if wait := tournamentRegistrationSmokeRequestGap - time.Since(bot.lastRequestAt); wait > 0 {
			time.Sleep(wait)
		}
		envelopeTip, err := bot.call(messageId, req, resp)
		if err != nil {
			fail(step, "%s %s: %v", bot.account, method, err)
		}
		if envelopeTip != 0 {
			fail(step, "%s %s was rejected by gate or client_rpc_router with envelope tip=%d", bot.account, method, envelopeTip)
		}
		return resp.GetErrorMessage().GetId()
	}
	expectSuccess := func(step string, bot *teamSmokeBot, method string, messageId uint32, req proto.Message, resp tournamentSmokeResponse) {
		if tip := request(step, bot, method, messageId, req, resp); tip != 0 {
			fail(step, "%s %s returned tip=%d; the match log has the cause in a \"[tournament] %s failed\" line", bot.account, method, tip, method)
		}
	}
	overview := func(step string, bot *teamSmokeBot) *match.GetTournamentOverviewResponse {
		resp := &match.GetTournamentOverviewResponse{}
		expectSuccess(step, bot, "GetTournamentOverview", game.MatchServiceGetTournamentOverviewMessageId, &match.GetTournamentOverviewRequest{}, resp)
		return resp
	}
	gmSend := func(step string, bot *teamSmokeBot) tournamentSmokeGmSend {
		return func(req *match.GmAdvanceTournamentStageRequest, resp *match.GmAdvanceTournamentStageResponse) uint32 {
			return request(step, bot, "GmAdvanceTournamentStage", game.MatchServiceGmAdvanceTournamentStageMessageId, req, resp)
		}
	}
	// untilLevelPersisted 重发 send,直到它不再回等级不足,返回最后一次的业务码。match 看的是 scene 已落盘的等级,
	// GM 改等级当场请求存盘,正常几秒内落盘;等级不足时服务端什么都不写,重发是安全的。
	untilLevelPersisted := func(step string, bot *teamSmokeBot, send func() uint32) uint32 {
		deadline := time.Now().Add(tournamentRegistrationSmokeLevelPersistBudget)
		for {
			tip := send()
			if tip != tipTournamentLevelTooLow {
				return tip
			}
			if time.Now().After(deadline) {
				fail(step, "%s still gets level-too-low %s after the GM level-up; match reads the level scene last saved, "+
					"so look for failed [player_store] saves of this player in the scene log", bot.account, tournamentRegistrationSmokeLevelPersistBudget)
			}
			time.Sleep(tournamentRegistrationSmokeLevelRetryGap)
		}
	}

	// ---- S1:观众登录,推到一个全新赛季的报名期 ----
	fan := loginAll("S1-login", []string{"F"}, 0)[0]
	// advance 用 GM 把赛季推进一个阶段,断言推进后仍是本赛季、到了 want 阶段。
	advance := func(step string, from *match.TournamentSeasonView, want match.TournamentStage) *match.TournamentSeasonView {
		next, err := tournamentSmokeGmAdvance(from, gmSend(step, fan))
		if err != nil {
			fail(step, "%v", err)
		}
		if next.GetSeasonId() != from.GetSeasonId() || next.GetStage() != want {
			fail(step, "after GmAdvanceTournamentStage the season is %d in stage %s, want season %d in stage %s",
				next.GetSeasonId(), next.GetStage(), from.GetSeasonId(), want)
		}
		return next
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
	if minLevel > 1 {
		for _, bot := range fighters {
			panel, _, err := requestAttributePanel(bot.caller, game.SceneAttributeClientPlayerGmSetPlayerLevelMessageId,
				&scene.GmSetPlayerLevelRequest{Level: minLevel}, &scene.GmSetPlayerLevelResponse{})
			if err != nil {
				fail("S3-gm-level", "%s GmSetPlayerLevel(%d): %v (scene must run in dev mode with GM client messages allowed)", bot.account, minLevel, err)
			}
			if panel.GetLevel() != minLevel {
				fail("S3-gm-level", "%s is level %d after GmSetPlayerLevel(%d)", bot.account, panel.GetLevel(), minLevel)
			}
		}
	}
	pass("S3-gm-level", "%d fighters are level %d", len(fighters), minLevel)

	// ---- S4:两队建队、入队、排阵、锁定报名 ----
	buildSquad := func(step, squadName string, members []*teamSmokeBot) uint64 {
		captain := members[0]
		created := &match.CreateTournamentSquadResponse{}
		tip := untilLevelPersisted(step, captain, func() uint32 {
			created = &match.CreateTournamentSquadResponse{}
			return request(step, captain, "CreateTournamentSquad", game.MatchServiceCreateTournamentSquadMessageId,
				&match.CreateTournamentSquadRequest{SquadName: squadName}, created)
		})
		squadID := created.GetSquad().GetSquadId()
		if tip != 0 || squadID == 0 {
			fail(step, "%s CreateTournamentSquad returned tip=%d squad_id=%d; the match log has the cause in a \"[tournament] CreateTournamentSquad failed\" line",
				captain.account, tip, squadID)
		}
		for _, member := range members[1:] {
			expectSuccess(step, captain, "InviteTournamentMember", game.MatchServiceInviteTournamentMemberMessageId,
				&match.InviteTournamentMemberRequest{TargetPlayerId: member.gc.PlayerId}, &match.InviteTournamentMemberResponse{})
			tip = untilLevelPersisted(step, member, func() uint32 {
				return request(step, member, "RespondTournamentInvite", game.MatchServiceRespondTournamentInviteMessageId,
					&match.RespondTournamentInviteRequest{SquadId: squadID, Accept: true}, &match.RespondTournamentInviteResponse{})
			})
			if tip != 0 {
				fail(step, "%s RespondTournamentInvite returned tip=%d; the match log has the cause in a \"[tournament] RespondTournamentInvite failed\" line",
					member.account, tip)
			}
		}
		starters := make([]uint64, 0, len(members))
		for _, member := range members {
			starters = append(starters, member.gc.PlayerId)
		}
		expectSuccess(step, captain, "UpdateTournamentLineup", game.MatchServiceUpdateTournamentLineupMessageId,
			&match.UpdateTournamentLineupRequest{StarterPlayerIds: starters}, &match.UpdateTournamentLineupResponse{})
		registered := &match.RegisterTournamentSquadResponse{}
		expectSuccess(step, captain, "RegisterTournamentSquad", game.MatchServiceRegisterTournamentSquadMessageId,
			&match.RegisterTournamentSquadRequest{}, registered)
		if registered.GetSquad().GetState() != match.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED ||
			registered.GetSquad().GetMemberCount() != uint32(len(members)) {
			fail(step, "squad %d state=%s member_count=%d after RegisterTournamentSquad, want %s and %d", squadID,
				registered.GetSquad().GetState(), registered.GetSquad().GetMemberCount(),
				match.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED, len(members))
		}
		return squadID
	}
	// 队名 2..12 个字,同季不重名:前缀 3 个字加时间戳低 9 位。
	nameSuffix := runStamp % 1_000_000_000
	squadAID := buildSquad("S4-squad-a", fmt.Sprintf("问道甲%d", nameSuffix), squadA)
	squadBID := buildSquad("S4-squad-b", fmt.Sprintf("问道乙%d", nameSuffix), squadB)
	pass("S4-register", "squad A=%d and squad B=%d registered with %d members each", squadAID, squadBID, teamSize)

	// ---- S5:观众给甲队助威 ----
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

	// launch 两队队长先后发 StartTournamentMatch,返回成局的 battle_id 与发起前每名参战者的留底下标(下标与 fighters 对齐)。
	// 先发的只挂单或备战,后发的凑齐双方即成局。成局失败时服务端把对局退回可重开的状态、回 kMatchTournamentMatchNotReady
	// (多半是上一局的战斗锁还没释放),在 teamSmokeSettleTimeout 内两人整轮重发;其它结局立即失败。
	launch := func(step string, matchID uint64) (uint64, []int) {
		deadline := time.Now().Add(teamSmokeSettleTimeout)
		for {
			// 成局读的是每名成员自己存在服务端的地域探测结果,发起之前全员都要探测过。
			if err := teamSmokeEnsureNetworkProbes(fighters...); err != nil {
				fail(step, "network probe: %v", err)
			}
			// mark 必须在发起之前:成局后的 BattleAssigned / BattleStart 推送可能先于回包到达。
			marks := make([]int, len(fighters))
			for i, bot := range fighters {
				marks[i] = bot.mark()
			}
			replies := make([]string, 0, 2)
			lastTip := uint32(0)
			for _, captain := range []*teamSmokeBot{captainA, captainB} {
				resp := &match.StartTournamentMatchResponse{}
				lastTip = request(step, captain, "StartTournamentMatch", game.MatchServiceStartTournamentMatchMessageId,
					&match.StartTournamentMatchRequest{MatchId: matchID}, resp)
				replies = append(replies, fmt.Sprintf("%s tip=%d match_id=%d state=%s battle_id=%d",
					captain.name, lastTip, resp.GetMatch().GetMatchId(), resp.GetMatch().GetState(), resp.GetBattleId()))
				if lastTip == 0 && resp.GetBattleId() != 0 {
					return resp.GetBattleId(), marks
				}
				if lastTip != 0 {
					break
				}
			}
			if lastTip != tipTournamentMatchNotReady || !time.Now().Before(deadline) {
				fail(step, "no battle formed for match_id=%d: %s; match logs launch failures as \"[tournament] launchTournamentSpec failed\"",
					matchID, strings.Join(replies, "; "))
			}
			zap.L().Info("[tournament-season-smoke] battle not formed yet, retrying (the previous battle may still be settling)",
				zap.String("step", step), zap.Strings("replies", replies))
			time.Sleep(teamSmokeSettleRetryInterval)
		}
	}
	// fight 让两队全员打完 battleID 这一局,每人一个 goroutine,只驱动自己那个机器人。
	fight := func(step string, battleID uint64, marks []int) {
		errs := make([]error, len(fighters))
		var wg sync.WaitGroup
		for i, bot := range fighters {
			wg.Add(1)
			go func(i int, bot *teamSmokeBot) {
				defer wg.Done()
				errs[i] = tournamentSeasonSmokeFight(bot, marks[i], battleID)
			}(i, bot)
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			fail(step, "battle_id=%d: %v", battleID, err)
		}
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
	final := overview("S8-knockout", captainA).GetMyActiveMatch()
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
	finalGames := uint32(0)
	decided := false
	for gameNo := uint32(1); gameNo <= bestOf && !decided; gameNo++ {
		step := fmt.Sprintf("S10-final-game-%d", gameNo)
		battleID, marks := launch(step, final.GetMatchId())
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
		resp := &match.ClaimTournamentRewardResponse{}
		expectSuccess("S12-claim", bot, "ClaimTournamentReward", game.MatchServiceClaimTournamentRewardMessageId,
			&match.ClaimTournamentRewardRequest{SeasonId: seasonID}, resp)
		if err := tournamentSeasonSmokeClaimError(resp.GetClaimedRewards(), seasonID, want); err != nil {
			fail("S12-claim", "%s: %v", bot.account, err)
		}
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
	if err := tournamentSeasonSmokePredictionError(board, final.GetMatchId(), squadAID, champion); err != nil {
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
	zap.L().Info(fmt.Sprintf("TOURNAMENT_SEASON_SMOKE_OK season=%d champion_squad=%d qualifier_battles=%d final_games=%d rewards_claimed=%d next_season=%d elapsed=%ds",
		seasonID, champion, qualifierMatches, finalGames, claimed, next.GetSeasonId(), int(time.Since(startedAt).Seconds())))
	cleanup()
	// 正常返回,main 里该分支 return 后进程退出码为 0。
}
