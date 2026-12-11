package main

// tournament-registration-smoke 场景:《群仙问道赛》报名期的写路径,经 gate → client_rpc_router → match 打到真库。
//
// 为什么有这个场景:建队、邀请、入队、排阵、锁定报名是报名期每支战队都要走的写路径,只读冒烟
// (ranked-tournament-read-smoke)盖不到。参赛等级门槛 min_level 在 2026-12-11 之前只在界面上显示、
// 服务端不校验,这里同时验证服务端补上的两道等级关:建队、接受邀请
// (docs/planning/season-team-tournament-v1.md 第八节)。
//
//	T1 队长登录,读总览:赛季不在报名期(REGISTRATION)就用 match 的 GM 指令推到下一个报名期,读出 min_level 与单场出战人数 battle_team_size。
//	T2 其余账号登录:battle_team_size - 1 名队员,外加一个始终停在 1 级的低等级账号。
//	T3 低等级账号建队 → 等级不足(kMatchTournamentLevelTooLow)。
//	T4 GM 把队长和队员升到 min_level。
//	T5 队长建队。match 看的是已落盘的等级:GM 改等级会当场请求存盘,正常几秒内落盘。回等级不足时隔几秒重发,
//	   至多 tournamentRegistrationSmokeLevelPersistBudget。等级不足时服务端什么都不写,重发是安全的。
//	T6 队长邀请低等级账号,对方接受 → 等级不足。
//	T7 队长逐个邀请队员,队员接受(同样等等级落盘);每接受一个名册人数加一。
//	T8 队长把全队排为首发,顺序即首发槽位。
//	T9 队长锁定报名:战队 REGISTERED、人数 = battle_team_size。
//	T10 队长读总览看到本队已报名;低等级账号读总览,不在任何战队。
//
// 每次跑用一组新账号:报名锁定后不能退队,固定账号第二次跑会撞「已在本赛季其他战队」。队名带同一个时间戳,同季不重名。
// 每跑一次,本地库多 battle_team_size + 1 个角色和一支已报名战队;游戏未上线,本地库可以整库清空。
//
// 结果约定(供 tools/scripts/smoke_gate.ps1 消费):
//
//	全过 → 日志一行 `TOURNAMENT_REGISTRATION_SMOKE_OK squad_id=… season=… members=…`,退出码 0;
//	任一步失败 → `TOURNAMENT_REGISTRATION_SMOKE_FAIL step=… reason=…`,退出码 1。
//
// 前置条件见 etc/tournament_registration_smoke.yaml 文件头。

import (
	"fmt"
	"os"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"proto/common/base"
	"proto/match"
	"proto/scene"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/metrics"
	tiptable "shared/generated/pb/table"
)

const (
	// 单次请求等回包的预算。都是几条 SQL 加一次 data_service 读,正常是毫秒级。
	tournamentRegistrationSmokeRpcTimeout = 10 * time.Second
	// 同一账号相邻请求的最小间隔:没有专门限流档的消息号吃 gate 默认档(3 次 / 窗口)。
	tournamentRegistrationSmokeRequestGap = 1100 * time.Millisecond
	// 等 GM 改的等级落盘。GmSetLevel 当场请求存盘(RequestKeyProgressSave),正常几秒;存盘失败会退避重试,
	// 再兜底有 60 秒一轮的定时存盘,所以给到 90 秒。
	tournamentRegistrationSmokeLevelPersistBudget = 90 * time.Second
	tournamentRegistrationSmokeLevelRetryGap      = 3 * time.Second
	// 单场出战人数超出这个范围说明配置表大改了,场景要跟着看一遍,不硬跑。
	tournamentRegistrationSmokeMaxTeamSize = 5
)

var tipTournamentLevelTooLow = uint32(tiptable.MatchError_kMatchTournamentLevelTooLow)

// tournamentSmokeResponse 是本场景用到的回包的共同形状:都带业务码。
type tournamentSmokeResponse interface {
	proto.Message
	GetErrorMessage() *base.TipInfoMessage
}

// tournamentSmokeBot 是一个已进场的账号,带自己的请求节拍。
type tournamentSmokeBot struct {
	*battleSmokeBot
	caller   *smokeCaller
	lastSent time.Time
}

// waitRequestGap 让同一账号的相邻请求至少隔 tournamentRegistrationSmokeRequestGap。
func (b *tournamentSmokeBot) waitRequestGap() {
	if wait := tournamentRegistrationSmokeRequestGap - time.Since(b.lastSent); wait > 0 {
		time.Sleep(wait)
	}
	b.lastSent = time.Now()
}

// RunTournamentRegistrationSmoke 是 main.go `mode: tournament-registration-smoke` 的入口。任一步失败以退出码 1 结束进程。
func RunTournamentRegistrationSmoke(cfg *config.Config) {
	// loginAndEnterScenario 从这个包级变量读认证方式(password / satoken)
	loginTestCfg = cfg

	stats := robotStatsRef
	if stats == nil {
		stats = metrics.NewStats()
	}

	var bots []*tournamentSmokeBot
	cleanup := func() {
		for _, bot := range bots {
			_ = leaveGame(bot.gc, stats)
			gameobject.PlayerList.Delete(bot.gc.PlayerId)
			bot.gc.Close()
		}
	}
	fail := func(step, format string, args ...any) {
		zap.L().Error(fmt.Sprintf("TOURNAMENT_REGISTRATION_SMOKE_FAIL step=%s reason=%s", step, fmt.Sprintf(format, args...)))
		cleanup()
		_ = zap.L().Sync()
		os.Exit(1)
	}
	pass := func(step, format string, args ...any) {
		zap.L().Info(fmt.Sprintf("[tournament-registration-smoke] PASS step=%s %s", step, fmt.Sprintf(format, args...)))
	}

	// 账号前缀必须是 robot_ 才会命中 login 侧 DevPasswordAuth;95 段不与其它冒烟重叠。
	runStamp := time.Now().UnixMilli()
	login := func(step string, index int) *tournamentSmokeBot {
		account := fmt.Sprintf("robot_95%d%d", runStamp, index)
		bot, err := battleSmokeLogin(cfg, account, stats)
		if err != nil {
			fail(step, "account=%s: %v", account, err)
		}
		smokeBot := &tournamentSmokeBot{
			battleSmokeBot: bot,
			caller:         newSmokeCaller(bot.gc, stats, account, tournamentRegistrationSmokeRpcTimeout, nil),
		}
		bots = append(bots, smokeBot)
		return smokeBot
	}
	// request 发一个请求并返回业务码。传输错误与信封拒绝(gate / 路由服没把请求送到服务端)在这里失败。
	request := func(step string, bot *tournamentSmokeBot, method string, messageId uint32, req proto.Message, resp tournamentSmokeResponse) uint32 {
		bot.waitRequestGap()
		envelopeTip, err := bot.caller.call(messageId, req, resp)
		if err != nil {
			fail(step, "%s %s: %v", bot.account, method, err)
		}
		if envelopeTip != 0 {
			fail(step, "%s %s was rejected by gate or client_rpc_router with envelope tip=%d", bot.account, method, envelopeTip)
		}
		return resp.GetErrorMessage().GetId()
	}
	expectSuccess := func(step string, bot *tournamentSmokeBot, method string, messageId uint32, req proto.Message, resp tournamentSmokeResponse) {
		if tip := request(step, bot, method, messageId, req, resp); tip != 0 {
			fail(step, "%s %s returned tip=%d; the match log has the cause in a \"[tournament] %s failed\" line", bot.account, method, tip, method)
		}
	}
	// untilLevelPersisted 重发 send,直到它不再回等级不足,返回最后一次的业务码。
	untilLevelPersisted := func(step string, bot *tournamentSmokeBot, send func() uint32) uint32 {
		deadline := time.Now().Add(tournamentRegistrationSmokeLevelPersistBudget)
		for {
			tip := send()
			if tip != tipTournamentLevelTooLow {
				return tip
			}
			if time.Now().After(deadline) {
				fail(step, "%s still gets level-too-low %s after the GM level-up; match reads the level scene last saved, "+
					"so look for failed [player_store] saves of this player in the scene log",
					bot.account, tournamentRegistrationSmokeLevelPersistBudget)
			}
			time.Sleep(tournamentRegistrationSmokeLevelRetryGap)
		}
	}

	// ---- T1:队长登录,确认在报名期 ----
	captain := login("T1-login", 0)
	overview := &match.GetTournamentOverviewResponse{}
	expectSuccess("T1-overview", captain, "GetTournamentOverview", game.MatchServiceGetTournamentOverviewMessageId,
		&match.GetTournamentOverviewRequest{}, overview)
	season := overview.GetCurrentSeason()
	if season.GetStage() != match.TournamentStage_TOURNAMENT_STAGE_REGISTRATION {
		// 过了报名期(本地库用过了报名窗口,或整季冒烟中途失败停在海选 / 淘汰赛):用 GM 推到下一个报名期,不再要求清库。
		rolled, steps, err := tournamentSmokeRollToRegistration(season, false,
			func(req *match.GmAdvanceTournamentStageRequest, resp *match.GmAdvanceTournamentStageResponse) uint32 {
				return request("T1-roll", captain, "GmAdvanceTournamentStage", game.MatchServiceGmAdvanceTournamentStageMessageId, req, resp)
			})
		if err != nil {
			fail("T1-roll", "season %d is in stage %s and could not be rolled forward to %s: %v",
				season.GetSeasonId(), season.GetStage(), match.TournamentStage_TOURNAMENT_STAGE_REGISTRATION, err)
		}
		pass("T1-roll", "season %d %s -> season %d %s in %d GM steps", season.GetSeasonId(), season.GetStage(),
			rolled.GetSeasonId(), rolled.GetStage(), steps)
		season = rolled
	}
	minLevel := season.GetMinLevel()
	teamSize := int(season.GetBattleTeamSize())
	if teamSize < 2 || teamSize > tournamentRegistrationSmokeMaxTeamSize || season.GetRosterMaxSize() < uint32(teamSize) {
		fail("T1-overview", "battle_team_size=%d roster_max_size=%d is outside what this smoke handles (2..%d, roster >= team size); review the smoke",
			teamSize, season.GetRosterMaxSize(), tournamentRegistrationSmokeMaxTeamSize)
	}
	levelGateOn := minLevel > 1
	pass("T1-overview", "season_id=%d min_level=%d battle_team_size=%d", season.GetSeasonId(), minLevel, teamSize)

	// ---- T2:队员与低等级账号登录 ----
	members := make([]*tournamentSmokeBot, 0, teamSize-1)
	for index := 1; index < teamSize; index++ {
		members = append(members, login("T2-login", index))
	}
	lowLevel := login("T2-login", teamSize)
	pass("T2-login", "accounts=robot_95%d0..%d", runStamp, teamSize)

	squadName := fmt.Sprintf("冒烟%d", runStamp%10_000_000_000)

	// ---- T3:低等级账号建队被拒 ----
	if levelGateOn {
		tip := request("T3-low-level-create", lowLevel, "CreateTournamentSquad", game.MatchServiceCreateTournamentSquadMessageId,
			&match.CreateTournamentSquadRequest{SquadName: squadName}, &match.CreateTournamentSquadResponse{})
		if tip != tipTournamentLevelTooLow {
			fail("T3-low-level-create", "a level-1 account creating a squad got tip=%d, want %d (level too low): match does not enforce min_level=%d",
				tip, tipTournamentLevelTooLow, minLevel)
		}
		pass("T3-low-level-create", "rejected with tip=%d", tip)
	} else {
		pass("T3-low-level-create", "skipped: min_level=%d turns the level check off", minLevel)
	}

	// ---- T4:队长和队员升到参赛等级 ----
	if levelGateOn {
		for _, bot := range append([]*tournamentSmokeBot{captain}, members...) {
			bot.waitRequestGap()
			panel, _, err := requestAttributePanel(bot.caller, game.SceneAttributeClientPlayerGmSetPlayerLevelMessageId,
				&scene.GmSetPlayerLevelRequest{Level: minLevel}, &scene.GmSetPlayerLevelResponse{})
			if err != nil {
				fail("T4-gm-level", "%s GmSetPlayerLevel(%d): %v (scene must run in dev mode with GM client messages allowed)", bot.account, minLevel, err)
			}
			if panel.GetLevel() != minLevel {
				fail("T4-gm-level", "%s is level %d after GmSetPlayerLevel(%d)", bot.account, panel.GetLevel(), minLevel)
			}
		}
		pass("T4-gm-level", "captain and %d members are level %d", len(members), minLevel)
	}

	// ---- T5:队长建队 ----
	created := &match.CreateTournamentSquadResponse{}
	tip := untilLevelPersisted("T5-create", captain, func() uint32 {
		created = &match.CreateTournamentSquadResponse{}
		return request("T5-create", captain, "CreateTournamentSquad", game.MatchServiceCreateTournamentSquadMessageId,
			&match.CreateTournamentSquadRequest{SquadName: squadName}, created)
	})
	if tip != 0 {
		fail("T5-create", "CreateTournamentSquad returned tip=%d; the match log has the cause in a \"[tournament] CreateTournamentSquad failed\" line", tip)
	}
	squad := created.GetSquad()
	squadID := squad.GetSquadId()
	if squadID == 0 || squad.GetCaptainPlayerId() != captain.gc.PlayerId ||
		squad.GetState() != match.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT || squad.GetMemberCount() != 1 {
		fail("T5-create", "unexpected new squad: id=%d captain=%d (want %d) state=%s member_count=%d",
			squadID, squad.GetCaptainPlayerId(), captain.gc.PlayerId, squad.GetState(), squad.GetMemberCount())
	}
	pass("T5-create", "squad_id=%d name=%s", squadID, squadName)

	// ---- T6:低等级账号接受邀请被拒 ----
	if levelGateOn {
		expectSuccess("T6-low-level-invite", captain, "InviteTournamentMember", game.MatchServiceInviteTournamentMemberMessageId,
			&match.InviteTournamentMemberRequest{TargetPlayerId: lowLevel.gc.PlayerId}, &match.InviteTournamentMemberResponse{})
		tip = request("T6-low-level-accept", lowLevel, "RespondTournamentInvite", game.MatchServiceRespondTournamentInviteMessageId,
			&match.RespondTournamentInviteRequest{SquadId: squadID, Accept: true}, &match.RespondTournamentInviteResponse{})
		if tip != tipTournamentLevelTooLow {
			fail("T6-low-level-accept", "a level-1 account accepting an invite got tip=%d, want %d (level too low): match does not enforce min_level=%d",
				tip, tipTournamentLevelTooLow, minLevel)
		}
		pass("T6-low-level-accept", "rejected with tip=%d", tip)
	}

	// ---- T7:队员入队 ----
	for index, member := range members {
		expectSuccess("T7-invite", captain, "InviteTournamentMember", game.MatchServiceInviteTournamentMemberMessageId,
			&match.InviteTournamentMemberRequest{TargetPlayerId: member.gc.PlayerId}, &match.InviteTournamentMemberResponse{})
		accepted := &match.RespondTournamentInviteResponse{}
		tip = untilLevelPersisted("T7-accept", member, func() uint32 {
			accepted = &match.RespondTournamentInviteResponse{}
			return request("T7-accept", member, "RespondTournamentInvite", game.MatchServiceRespondTournamentInviteMessageId,
				&match.RespondTournamentInviteRequest{SquadId: squadID, Accept: true}, accepted)
		})
		if tip != 0 {
			fail("T7-accept", "%s RespondTournamentInvite returned tip=%d; the match log has the cause in a \"[tournament] RespondTournamentInvite failed\" line",
				member.account, tip)
		}
		if want := uint32(index + 2); accepted.GetSquad().GetMemberCount() != want {
			fail("T7-accept", "member_count=%d after %s joined, want %d", accepted.GetSquad().GetMemberCount(), member.account, want)
		}
	}
	pass("T7-accept", "%d members joined", len(members))

	// ---- T8:全队首发 ----
	starters := []uint64{captain.gc.PlayerId}
	for _, member := range members {
		starters = append(starters, member.gc.PlayerId)
	}
	lineup := &match.UpdateTournamentLineupResponse{}
	expectSuccess("T8-lineup", captain, "UpdateTournamentLineup", game.MatchServiceUpdateTournamentLineupMessageId,
		&match.UpdateTournamentLineupRequest{StarterPlayerIds: starters}, lineup)
	slotByPlayer := make(map[uint64]uint32, len(starters))
	for _, view := range lineup.GetSquad().GetMembers() {
		slotByPlayer[view.GetPlayerId()] = view.GetStarterSlot()
	}
	for index, playerID := range starters {
		if slotByPlayer[playerID] != uint32(index+1) {
			fail("T8-lineup", "player %d has starter_slot=%d, want %d", playerID, slotByPlayer[playerID], index+1)
		}
	}
	pass("T8-lineup", "starters=%v", starters)

	// ---- T9:锁定报名 ----
	registered := &match.RegisterTournamentSquadResponse{}
	expectSuccess("T9-register", captain, "RegisterTournamentSquad", game.MatchServiceRegisterTournamentSquadMessageId,
		&match.RegisterTournamentSquadRequest{}, registered)
	if state := registered.GetSquad().GetState(); state != match.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED ||
		registered.GetSquad().GetMemberCount() != uint32(teamSize) {
		fail("T9-register", "squad state=%s member_count=%d after RegisterTournamentSquad, want %s and %d",
			state, registered.GetSquad().GetMemberCount(), match.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED, teamSize)
	}
	pass("T9-register", "squad_id=%d registered", squadID)

	// ---- T10:从总览读回 ----
	mine := &match.GetTournamentOverviewResponse{}
	expectSuccess("T10-overview", captain, "GetTournamentOverview", game.MatchServiceGetTournamentOverviewMessageId,
		&match.GetTournamentOverviewRequest{}, mine)
	if mine.GetMySquad().GetSquadId() != squadID ||
		mine.GetMySquad().GetState() != match.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED {
		fail("T10-overview", "captain's overview shows squad %d state %s, want squad %d registered",
			mine.GetMySquad().GetSquadId(), mine.GetMySquad().GetState(), squadID)
	}
	outsider := &match.GetTournamentOverviewResponse{}
	expectSuccess("T10-overview", lowLevel, "GetTournamentOverview", game.MatchServiceGetTournamentOverviewMessageId,
		&match.GetTournamentOverviewRequest{}, outsider)
	if outsider.GetMySquad().GetSquadId() != 0 {
		fail("T10-overview", "the level-1 account %s is in squad %d", lowLevel.account, outsider.GetMySquad().GetSquadId())
	}
	pass("T10-overview", "captain sees the registered squad; the level-1 account is in no squad")

	// ---- 全部断言通过 ----
	zap.L().Info(fmt.Sprintf("TOURNAMENT_REGISTRATION_SMOKE_OK squad_id=%d season=%d members=%d", squadID, season.GetSeasonId(), teamSize))
	cleanup()
	// 正常返回,main 里该分支 return 后进程退出码为 0。
}
