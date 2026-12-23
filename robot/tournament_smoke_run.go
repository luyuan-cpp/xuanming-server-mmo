package main

// tournamentSmokeRun 是锦标赛整季冒烟(tournament-season-smoke)与对阵树冒烟(tournament-bracket-smoke)共用的一次运行:
// 账号登录与收尾、按账号限速发锦标赛请求、GM 推进与升级、建队报名、成局与打完一局。
// 任一步失败记一行 `<resultPrefix>_FAIL step=… reason=…`,收尾后以退出码 1 结束进程;每步通过记一行
// `[<scenario>] PASS step=… elapsed=…s`,门禁超时时看它停在哪一步。

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"proto/match"
	"proto/scene"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/metrics"
)

type tournamentSmokeRun struct {
	cfg          *config.Config
	stats        *metrics.Stats
	scenario     string // 日志里的场景名
	resultPrefix string // 结果行前缀
	// 账号前缀:robot_ 开头才命中 login 侧 DevPasswordAuth;各冒烟号段不重叠(报名 95、整季 96、对阵树 97)。
	accountPrefix string
	runStamp      int64
	startedAt     time.Time
	bots          []*teamSmokeBot
}

func newTournamentSmokeRun(cfg *config.Config, scenario, resultPrefix, accountPrefix string) *tournamentSmokeRun {
	// loginAndEnterScenario 从这个包级变量读认证方式(password / satoken)
	loginTestCfg = cfg
	stats := robotStatsRef
	if stats == nil {
		stats = metrics.NewStats()
	}
	return &tournamentSmokeRun{
		cfg: cfg, stats: stats, scenario: scenario, resultPrefix: resultPrefix, accountPrefix: accountPrefix,
		runStamp: time.Now().UnixMilli(), startedAt: time.Now(),
	}
}

func (r *tournamentSmokeRun) cleanup() {
	for _, bot := range r.bots {
		_ = leaveGame(bot.gc, r.stats)
		gameobject.PlayerList.Delete(bot.gc.PlayerId)
		bot.gc.Close()
	}
}

func (r *tournamentSmokeRun) fail(step, format string, args ...any) {
	zap.L().Error(fmt.Sprintf("%s_FAIL step=%s reason=%s", r.resultPrefix, step, fmt.Sprintf(format, args...)))
	r.cleanup()
	_ = zap.L().Sync()
	os.Exit(1)
}

func (r *tournamentSmokeRun) pass(step, format string, args ...any) {
	zap.L().Info(fmt.Sprintf("[%s] PASS step=%s elapsed=%ds %s", r.scenario, step, r.elapsedSeconds(), fmt.Sprintf(format, args...)))
}

func (r *tournamentSmokeRun) elapsedSeconds() int {
	return int(time.Since(r.startedAt).Seconds())
}

// account 是第 index 个账号的账号名;每次运行一组新账号(报名锁定后不能退队)。
func (r *tournamentSmokeRun) account(index int) string {
	return fmt.Sprintf("%s%d%d", r.accountPrefix, r.runStamp, index)
}

// loginAll 并发登录 names 这几个账号(序号从 firstIndex 起)。先收齐已登录的会话再判错,否则某人失败时其他人的会话不会被 cleanup 收尾。
func (r *tournamentSmokeRun) loginAll(step string, names []string, firstIndex int) []*teamSmokeBot {
	logged := make([]*teamSmokeBot, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			logged[i], errs[i] = teamSmokeLogin(r.cfg, name, r.account(firstIndex+i), r.stats)
		}(i, name)
	}
	wg.Wait()
	for _, bot := range logged {
		if bot != nil {
			r.bots = append(r.bots, bot)
		}
	}
	for i, err := range errs {
		if err != nil {
			r.fail(step, "%s (account %s): %v", names[i], r.account(firstIndex+i), err)
		}
	}
	return logged
}

// request 发一个锦标赛请求并返回业务码。传输错误与信封拒绝(gate / 路由服没把请求送到 match)在这里失败。
// 同一账号相邻请求至少隔 tournamentRegistrationSmokeRequestGap:锦标赛的消息号吃 gate 默认限流档(3 次 / 窗口)。
func (r *tournamentSmokeRun) request(step string, bot *teamSmokeBot, method string, messageId uint32, req proto.Message, resp tournamentSmokeResponse) uint32 {
	if wait := tournamentRegistrationSmokeRequestGap - time.Since(bot.lastRequestAt); wait > 0 {
		time.Sleep(wait)
	}
	envelopeTip, err := bot.call(messageId, req, resp)
	if err != nil {
		r.fail(step, "%s %s: %v", bot.account, method, err)
	}
	if envelopeTip != 0 {
		r.fail(step, "%s %s was rejected by gate or client_rpc_router with envelope tip=%d", bot.account, method, envelopeTip)
	}
	return resp.GetErrorMessage().GetId()
}

func (r *tournamentSmokeRun) expectSuccess(step string, bot *teamSmokeBot, method string, messageId uint32, req proto.Message, resp tournamentSmokeResponse) {
	if tip := r.request(step, bot, method, messageId, req, resp); tip != 0 {
		r.fail(step, "%s %s returned tip=%d; the match log has the cause in a \"[tournament] %s failed\" line", bot.account, method, tip, method)
	}
}

func (r *tournamentSmokeRun) overview(step string, bot *teamSmokeBot) *match.GetTournamentOverviewResponse {
	resp := &match.GetTournamentOverviewResponse{}
	r.expectSuccess(step, bot, "GetTournamentOverview", game.MatchServiceGetTournamentOverviewMessageId, &match.GetTournamentOverviewRequest{}, resp)
	return resp
}

func (r *tournamentSmokeRun) gmSend(step string, bot *teamSmokeBot) tournamentSmokeGmSend {
	return func(req *match.GmAdvanceTournamentStageRequest, resp *match.GmAdvanceTournamentStageResponse) uint32 {
		return r.request(step, bot, "GmAdvanceTournamentStage", game.MatchServiceGmAdvanceTournamentStageMessageId, req, resp)
	}
}

// advance 用 gm 这个账号发 GM 把赛季推进一个阶段,断言推进后仍是本赛季、到了 want 阶段。
func (r *tournamentSmokeRun) advance(step string, gm *teamSmokeBot, from *match.TournamentSeasonView, want match.TournamentStage) *match.TournamentSeasonView {
	next, err := tournamentSmokeGmAdvance(from, r.gmSend(step, gm))
	if err != nil {
		r.fail(step, "%v", err)
	}
	if next.GetSeasonId() != from.GetSeasonId() || next.GetStage() != want {
		r.fail(step, "after GmAdvanceTournamentStage the season is %d in stage %s, want season %d in stage %s",
			next.GetSeasonId(), next.GetStage(), from.GetSeasonId(), want)
	}
	return next
}

// raiseToLevel 用 GM 把 bots 升到 level(参赛等级)。
func (r *tournamentSmokeRun) raiseToLevel(step string, bots []*teamSmokeBot, level uint32) {
	if level <= 1 {
		return
	}
	for _, bot := range bots {
		panel, _, err := requestAttributePanel(bot.caller, game.SceneAttributeClientPlayerGmSetPlayerLevelMessageId,
			&scene.GmSetPlayerLevelRequest{Level: level}, &scene.GmSetPlayerLevelResponse{})
		if err != nil {
			r.fail(step, "%s GmSetPlayerLevel(%d): %v (scene must run in dev mode with GM client messages allowed)", bot.account, level, err)
		}
		if panel.GetLevel() != level {
			r.fail(step, "%s is level %d after GmSetPlayerLevel(%d)", bot.account, panel.GetLevel(), level)
		}
	}
}

// untilLevelPersisted 重发 send,直到它不再回等级不足,返回最后一次的业务码。match 看的是 scene 已落盘的等级,
// GM 改等级当场请求存盘,正常几秒内落盘;等级不足时服务端什么都不写,重发是安全的。
func (r *tournamentSmokeRun) untilLevelPersisted(step string, bot *teamSmokeBot, send func() uint32) uint32 {
	deadline := time.Now().Add(tournamentRegistrationSmokeLevelPersistBudget)
	for {
		tip := send()
		if tip != tipTournamentLevelTooLow {
			return tip
		}
		if time.Now().After(deadline) {
			r.fail(step, "%s still gets level-too-low %s after the GM level-up; match reads the level scene last saved, "+
				"so look for failed [player_store] saves of this player in the scene log", bot.account, tournamentRegistrationSmokeLevelPersistBudget)
		}
		time.Sleep(tournamentRegistrationSmokeLevelRetryGap)
	}
}

// buildSquad 由 members[0] 建队、邀请其余成员入队、全员排进首发、锁定报名,返回战队 ID。
func (r *tournamentSmokeRun) buildSquad(step, squadName string, members []*teamSmokeBot) uint64 {
	captain := members[0]
	created := &match.CreateTournamentSquadResponse{}
	tip := r.untilLevelPersisted(step, captain, func() uint32 {
		created = &match.CreateTournamentSquadResponse{}
		return r.request(step, captain, "CreateTournamentSquad", game.MatchServiceCreateTournamentSquadMessageId,
			&match.CreateTournamentSquadRequest{SquadName: squadName}, created)
	})
	squadID := created.GetSquad().GetSquadId()
	if tip != 0 || squadID == 0 {
		r.fail(step, "%s CreateTournamentSquad returned tip=%d squad_id=%d; the match log has the cause in a \"[tournament] CreateTournamentSquad failed\" line",
			captain.account, tip, squadID)
	}
	for _, member := range members[1:] {
		r.expectSuccess(step, captain, "InviteTournamentMember", game.MatchServiceInviteTournamentMemberMessageId,
			&match.InviteTournamentMemberRequest{TargetPlayerId: member.gc.PlayerId}, &match.InviteTournamentMemberResponse{})
		tip = r.untilLevelPersisted(step, member, func() uint32 {
			return r.request(step, member, "RespondTournamentInvite", game.MatchServiceRespondTournamentInviteMessageId,
				&match.RespondTournamentInviteRequest{SquadId: squadID, Accept: true}, &match.RespondTournamentInviteResponse{})
		})
		if tip != 0 {
			r.fail(step, "%s RespondTournamentInvite returned tip=%d; the match log has the cause in a \"[tournament] RespondTournamentInvite failed\" line",
				member.account, tip)
		}
	}
	starters := make([]uint64, 0, len(members))
	for _, member := range members {
		starters = append(starters, member.gc.PlayerId)
	}
	r.expectSuccess(step, captain, "UpdateTournamentLineup", game.MatchServiceUpdateTournamentLineupMessageId,
		&match.UpdateTournamentLineupRequest{StarterPlayerIds: starters}, &match.UpdateTournamentLineupResponse{})
	registered := &match.RegisterTournamentSquadResponse{}
	r.expectSuccess(step, captain, "RegisterTournamentSquad", game.MatchServiceRegisterTournamentSquadMessageId,
		&match.RegisterTournamentSquadRequest{}, registered)
	if registered.GetSquad().GetState() != match.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED ||
		registered.GetSquad().GetMemberCount() != uint32(len(members)) {
		r.fail(step, "squad %d state=%s member_count=%d after RegisterTournamentSquad, want %s and %d", squadID,
			registered.GetSquad().GetState(), registered.GetSquad().GetMemberCount(),
			match.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED, len(members))
	}
	return squadID
}

// claimRewards 让 bot 领 seasonID 的赛季奖励,核对恰好领到 want 这几档(见 tournamentSmokeClaimError)。
func (r *tournamentSmokeRun) claimRewards(step string, bot *teamSmokeBot, seasonID uint32, want ...match.TournamentRewardTierKind) {
	resp := &match.ClaimTournamentRewardResponse{}
	r.expectSuccess(step, bot, "ClaimTournamentReward", game.MatchServiceClaimTournamentRewardMessageId,
		&match.ClaimTournamentRewardRequest{SeasonId: seasonID}, resp)
	if err := tournamentSmokeClaimError(resp.GetClaimedRewards(), seasonID, want...); err != nil {
		r.fail(step, "%s: %v", bot.account, err)
	}
}

// launch 让两名队长先后发 StartTournamentMatch(matchID 为 0 是海选挂单 / 配对),返回成局的 battle_id 与发起前
// 每名参战者的留底下标(下标与 fighters 对齐)。先发的只挂单或备战,后发的凑齐双方即成局。
// 两种回码在 teamSmokeSettleTimeout 内两人整轮重发,其它结局立即失败:
//   - kTeamMemberNotReady:阵容里有人此刻不能开战,多半是上一局的票还没随终局释放(match 开局前按探测与票筛人);
//   - kMatchTournamentMatchNotReady:成局失败,服务端已按就绪时刻把对局退回可重开的状态。
func (r *tournamentSmokeRun) launch(step string, matchID uint64, first, second *teamSmokeBot, fighters []*teamSmokeBot) (uint64, []int) {
	deadline := time.Now().Add(teamSmokeSettleTimeout)
	for {
		// 成局读的是每名成员自己存在服务端的地域探测结果,发起之前全员都要探测过。
		if err := teamSmokeEnsureNetworkProbes(fighters...); err != nil {
			r.fail(step, "network probe: %v", err)
		}
		// mark 必须在发起之前:成局后的 BattleAssigned / BattleStart 推送可能先于回包到达。
		marks := make([]int, len(fighters))
		for i, bot := range fighters {
			marks[i] = bot.mark()
		}
		replies := make([]string, 0, 2)
		lastTip := uint32(0)
		for _, captain := range []*teamSmokeBot{first, second} {
			resp := &match.StartTournamentMatchResponse{}
			lastTip = r.request(step, captain, "StartTournamentMatch", game.MatchServiceStartTournamentMatchMessageId,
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
		if (lastTip != tipTournamentMatchNotReady && lastTip != tipTeamMemberNotReady) || !time.Now().Before(deadline) {
			r.fail(step, "no battle formed for match_id=%d: %s; match logs launch failures as \"[tournament] launchTournamentSpec failed\"",
				matchID, strings.Join(replies, "; "))
		}
		zap.L().Info(fmt.Sprintf("[%s] battle not formed yet, retrying (the previous battle may still be settling)", r.scenario),
			zap.String("step", step), zap.Strings("replies", replies))
		time.Sleep(teamSmokeSettleRetryInterval)
	}
}

// fight 让 fighters 全员打完 battleID 这一局,每人一个 goroutine,只驱动自己那个机器人。
func (r *tournamentSmokeRun) fight(step string, battleID uint64, fighters []*teamSmokeBot, marks []int) {
	errs := make([]error, len(fighters))
	var wg sync.WaitGroup
	for i, bot := range fighters {
		wg.Add(1)
		go func(i int, bot *teamSmokeBot) {
			defer wg.Done()
			errs[i] = tournamentSmokeFight(bot, marks[i], battleID)
		}(i, bot)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		r.fail(step, "battle_id=%d: %v", battleID, err)
	}
}
