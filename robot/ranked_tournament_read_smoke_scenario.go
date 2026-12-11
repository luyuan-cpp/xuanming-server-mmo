package main

// ranked-tournament-read-smoke 场景:论剑资料与锦标赛两页的只读接口,经 gate → client_rpc_router → match 打到真库。
//
// 为什么有这个场景:这三个接口是客户端一打开页面就调的,出错时页面是空的。2026-12-10 事故 B3
// (GetRankedProfile 在写者围栏连接上开只读事务,MySQL Error 1792)在假库单测里走不到,连真库才报;
// 而服务端出内部错误时回的是带 error_message 的正常业务回包,所以这里必须断言业务码为 0。
//
//	R1 登录进场(robot_9971,zone_id)。
//	R2 GetRankedProfile(include_history=true):业务码 0、当前赛季 season_id ≠ 0、server_time_ms ≠ 0。
//	   include_history 把往季与历史两条查询也走一遍。
//	R3 GetTournamentOverview(include_history=true):业务码 0、当前赛季 season_id ≠ 0、server_time_ms ≠ 0。
//	   库里还没有锦标赛赛季时这一步会建出第一赛季,所以它同时盖住赛季表的写入。
//	R4 ListTournamentStandings(season_id=0 即当前赛季):业务码 0、返回的赛季与 R3 相同。
//
// 只读:不建队、不报名、不改预设,同一账号可以反复跑。
// 没盖到的接口和各自缺什么,见 docs/design/smoke-only-defect-gates.md 第 7 节 B。
//
// 结果约定(供 tools/scripts/smoke_gate.ps1 消费):
//
//	全过 → 日志一行 `RANKED_TOURNAMENT_READ_SMOKE_OK player_id=… ranked_season=… tournament_season=…`,退出码 0;
//	任一步失败 → `RANKED_TOURNAMENT_READ_SMOKE_FAIL step=… reason=…`,退出码 1。
//
// 前置条件见 etc/ranked_tournament_read_smoke.yaml 文件头。

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"proto/match"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/metrics"
	"robot/pkg"
)

// 账号前缀必须是 robot_ 才会命中 login 侧 DevPasswordAuth。997x 与其它冒烟的账号段错开,避免并行冒烟互相顶号。
const rankedTournamentReadSmokeAccount = "robot_9971"

const (
	// 单次请求等回包的预算。三个接口都只是几条 SQL,正常是毫秒级。
	rankedTournamentReadSmokeRpcTimeout = 10 * time.Second
	// 相邻请求的间隔:没有专门限流档的消息号吃 gate 默认档(3 次 / 窗口),隔开发就不会撞限流。
	rankedTournamentReadSmokeRequestGap = 1100 * time.Millisecond
)

// RunRankedTournamentReadSmoke 是 main.go `mode: ranked-tournament-read-smoke` 的入口。任一步失败以退出码 1 结束进程。
func RunRankedTournamentReadSmoke(cfg *config.Config) {
	// loginAndEnterScenario 从这个包级变量读认证方式(password / satoken)
	loginTestCfg = cfg

	stats := robotStatsRef
	if stats == nil {
		stats = metrics.NewStats()
	}

	var gc *pkg.GameClient
	cleanup := func() {
		if gc != nil {
			_ = leaveGame(gc, stats)
			gameobject.PlayerList.Delete(gc.PlayerId)
			gc.Close()
		}
	}
	fail := func(step, format string, args ...any) {
		zap.L().Error(fmt.Sprintf("RANKED_TOURNAMENT_READ_SMOKE_FAIL step=%s reason=%s", step, fmt.Sprintf(format, args...)))
		cleanup()
		_ = zap.L().Sync()
		os.Exit(1)
	}
	pass := func(step, format string, args ...any) {
		zap.L().Info(fmt.Sprintf("[ranked-tournament-read-smoke] PASS step=%s %s", step, fmt.Sprintf(format, args...)))
	}

	// ---- R1:登录进场 ----
	host, portStr, tokenPayload, tokenSig, err := resolveGateAddrLocal(cfg)
	if err != nil {
		fail("R1-resolve-gate", "%v", err)
	}
	port, _ := strconv.Atoi(portStr)
	gc, _, err = prepareBehaviorClient(host, port, rankedTournamentReadSmokeAccount, cfg.Password, stats, tokenPayload, tokenSig)
	if err != nil {
		fail("R1-login", "account=%s zone=%d err=%v", rankedTournamentReadSmokeAccount, cfg.ZoneID, err)
	}
	pass("R1-login", "player_id=%d", gc.PlayerId)

	caller := newSmokeCaller(gc, stats, rankedTournamentReadSmokeAccount, rankedTournamentReadSmokeRpcTimeout, nil)
	// 发一个请求并等回包。传输错误与信封拒绝(gate / 路由服没把请求送到 match)在这里失败;业务码由调用点自己看。
	call := func(step, method string, messageId uint32, request, response proto.Message) {
		envelopeTip, callErr := caller.call(messageId, request, response)
		if callErr != nil {
			fail(step, "%s: %v", method, callErr)
		}
		if envelopeTip != 0 {
			fail(step, "%s was rejected by gate or client_rpc_router with envelope tip=%d", method, envelopeTip)
		}
	}

	// ---- R2:论剑资料 ----
	profile := &match.GetRankedProfileResponse{}
	call("R2-ranked-profile", "GetRankedProfile", game.MatchServiceGetRankedProfileMessageId,
		&match.GetRankedProfileRequest{IncludeHistory: true}, profile)
	if tip := profile.GetErrorMessage().GetId(); tip != 0 {
		fail("R2-ranked-profile", "GetRankedProfile returned tip=%d; the match log has the cause in a \"[ranked] GetRankedProfile failed\" line", tip)
	}
	rankedSeason := profile.GetCurrentSeason().GetSeasonId()
	if rankedSeason == 0 || profile.GetServerTimeMs() == 0 {
		fail("R2-ranked-profile", "GetRankedProfile reply is incomplete: current season_id=%d server_time_ms=%d",
			rankedSeason, profile.GetServerTimeMs())
	}
	pass("R2-ranked-profile", "season_id=%d presets=%d past_seasons=%d", rankedSeason, len(profile.GetPresets()), len(profile.GetPastSeasons()))

	// ---- R3:锦标赛总览 ----
	time.Sleep(rankedTournamentReadSmokeRequestGap)
	overview := &match.GetTournamentOverviewResponse{}
	call("R3-tournament-overview", "GetTournamentOverview", game.MatchServiceGetTournamentOverviewMessageId,
		&match.GetTournamentOverviewRequest{IncludeHistory: true}, overview)
	if tip := overview.GetErrorMessage().GetId(); tip != 0 {
		fail("R3-tournament-overview", "GetTournamentOverview returned tip=%d; the match log has the cause in a \"[tournament] GetTournamentOverview failed\" line", tip)
	}
	tournamentSeason := overview.GetCurrentSeason().GetSeasonId()
	if tournamentSeason == 0 || overview.GetServerTimeMs() == 0 {
		fail("R3-tournament-overview", "GetTournamentOverview reply is incomplete: current season_id=%d server_time_ms=%d",
			tournamentSeason, overview.GetServerTimeMs())
	}
	pass("R3-tournament-overview", "season_id=%d stage=%s", tournamentSeason, overview.GetCurrentSeason().GetStage().String())

	// ---- R4:锦标赛积分榜(当前赛季) ----
	time.Sleep(rankedTournamentReadSmokeRequestGap)
	standings := &match.ListTournamentStandingsResponse{}
	call("R4-tournament-standings", "ListTournamentStandings", game.MatchServiceListTournamentStandingsMessageId,
		&match.ListTournamentStandingsRequest{}, standings)
	if tip := standings.GetErrorMessage().GetId(); tip != 0 {
		fail("R4-tournament-standings", "ListTournamentStandings returned tip=%d; the match log has the cause in a \"[tournament] ListTournamentStandings failed\" line", tip)
	}
	if got := standings.GetSeason().GetSeasonId(); got != tournamentSeason {
		fail("R4-tournament-standings", "ListTournamentStandings(season_id=0) returned season_id=%d, want the current season %d from GetTournamentOverview",
			got, tournamentSeason)
	}
	pass("R4-tournament-standings", "season_id=%d total_squads=%d", tournamentSeason, standings.GetTotalSquads())

	// ---- 全部断言通过 ----
	zap.L().Info(fmt.Sprintf("RANKED_TOURNAMENT_READ_SMOKE_OK player_id=%d ranked_season=%d tournament_season=%d",
		gc.PlayerId, rankedSeason, tournamentSeason))
	cleanup()
	// 正常返回,main 里该分支 return 后进程退出码为 0。
}
