package main

// tactical-puzzle-smoke 场景:万象残局坊的出题写路径与列表读路径,经 gate → client_rpc_router → match 打到真库。
//
// 为什么有这个场景:残局坊的 7 个接口此前没有任何冒烟;出题(建题、改题)在 2026-12-11 之前把发号放在持锁的
// SQL 事务里(号段用完时要 RPC 到 data_service),这类问题假库单测走不到,连真库才会以锁等待的形式出现。
//
//	P1 登录进场(robot_9973)。
//	P2 预备:列出本账号出过的题(MY_CREATED)并逐个删掉。每人最多 10 题,上次中途失败留下的题会占名额。
//	P3 新建草稿:业务码 0、puzzle_id ≠ 0、状态 DRAFT、spec_revision = 1、作者是本人。
//	P4 按 id 读回:标题与回合上限一致。
//	P5 改题(换标题、回合上限 +1):spec_revision = 2。
//	P6 题面越界(回合上限 0)→ kMatchPuzzleSpecInvalid。
//	P7 对未发布的草稿发起破局挑战 → kMatchPuzzleNotPublished(不会开战)。
//	P8 给未发布的草稿点赞 → kMatchPuzzleNotPublished。
//	P9 再列 MY_CREATED:含这道题,草稿数 = 1;再读两个公共榜(最新、热门),业务码 0。
//	P10 删题:业务码 0;再按 id 读 → kMatchPuzzleNotFound。
//
// 作者验题(真打一场、通关才发布)、发布后的点赞、破局与标准解录像没有盖到:验题要真打赢一场残局战斗,
// 公平预设对残局专用怪的胜负不由冒烟控制,放进门禁会时红时绿。缺口与原因见 docs/design/smoke-only-defect-gates.md 第 7 节 B。
//
// 结果约定(供 tools/scripts/smoke_gate.ps1 消费):
//
//	全过 → 日志一行 `TACTICAL_PUZZLE_SMOKE_OK player_id=… puzzle_id=…`,退出码 0;
//	任一步失败 → `TACTICAL_PUZZLE_SMOKE_FAIL step=… reason=…`,退出码 1。
//
// 前置条件见 etc/tactical_puzzle_smoke.yaml 文件头。

import (
	"fmt"
	"os"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"proto/battle"
	"proto/common/base"
	"proto/match"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/metrics"
	tiptable "shared/generated/pb/table"
)

// 账号前缀必须是 robot_ 才会命中 login 侧 DevPasswordAuth。997x 与其它冒烟的账号段错开。
const tacticalPuzzleSmokeAccount = "robot_9973"

const (
	tacticalPuzzleSmokeRpcTimeout = 10 * time.Second
	// 相邻请求的间隔:没有专门限流档的消息号吃 gate 默认档(3 次 / 窗口)。
	tacticalPuzzleSmokeRequestGap = 1100 * time.Millisecond
	// MY_CREATED 一页最多 30 条,每人最多 10 题,一页就能列全。
	tacticalPuzzleSmokeListLimit = 30
)

var (
	tipPuzzleNotFound     = uint32(tiptable.MatchError_kMatchPuzzleNotFound)
	tipPuzzleSpecInvalid  = uint32(tiptable.MatchError_kMatchPuzzleSpecInvalid)
	tipPuzzleNotPublished = uint32(tiptable.MatchError_kMatchPuzzleNotPublished)
)

type tacticalPuzzleSmokeResponse interface {
	proto.Message
	GetErrorMessage() *base.TipInfoMessage
}

// tacticalPuzzleSmokeSpec 是一道落在全部白名单内的题面(go/match/internal/puzzle/spec.go 的 ValidateSpec)。
func tacticalPuzzleSmokeSpec(roundLimit uint32) *battle.TacticalPuzzleSpec {
	return &battle.TacticalPuzzleSpec{
		RoundLimit:         roundLimit,
		CharacterPresetId:  101,
		PlayerInitialHpPct: 100,
		PlayerInitialMpPct: 100,
		Enemies: []*battle.TacticalPuzzleEnemySpec{
			{MonsterTableId: 311, InitialHpPct: 100},
		},
	}
}

// RunTacticalPuzzleSmoke 是 main.go `mode: tactical-puzzle-smoke` 的入口。任一步失败以退出码 1 结束进程。
func RunTacticalPuzzleSmoke(cfg *config.Config) {
	// loginAndEnterScenario 从这个包级变量读认证方式(password / satoken)
	loginTestCfg = cfg

	stats := robotStatsRef
	if stats == nil {
		stats = metrics.NewStats()
	}

	var bot *battleSmokeBot
	cleanup := func() {
		if bot != nil {
			_ = leaveGame(bot.gc, stats)
			gameobject.PlayerList.Delete(bot.gc.PlayerId)
			bot.gc.Close()
		}
	}
	fail := func(step, format string, args ...any) {
		zap.L().Error(fmt.Sprintf("TACTICAL_PUZZLE_SMOKE_FAIL step=%s reason=%s", step, fmt.Sprintf(format, args...)))
		cleanup()
		_ = zap.L().Sync()
		os.Exit(1)
	}
	pass := func(step, format string, args ...any) {
		zap.L().Info(fmt.Sprintf("[tactical-puzzle-smoke] PASS step=%s %s", step, fmt.Sprintf(format, args...)))
	}

	// ---- P1:登录进场 ----
	var err error
	bot, err = battleSmokeLogin(cfg, tacticalPuzzleSmokeAccount, stats)
	if err != nil {
		fail("P1-login", "account=%s: %v", tacticalPuzzleSmokeAccount, err)
	}
	pass("P1-login", "player_id=%d", bot.gc.PlayerId)

	caller := newSmokeCaller(bot.gc, stats, tacticalPuzzleSmokeAccount, tacticalPuzzleSmokeRpcTimeout, nil)
	var lastSent time.Time
	// request 发一个请求并返回业务码。传输错误与信封拒绝(gate / 路由服没把请求送到 match)在这里失败。
	request := func(step, method string, messageId uint32, req proto.Message, resp tacticalPuzzleSmokeResponse) uint32 {
		if wait := tacticalPuzzleSmokeRequestGap - time.Since(lastSent); wait > 0 {
			time.Sleep(wait)
		}
		lastSent = time.Now()
		envelopeTip, callErr := caller.call(messageId, req, resp)
		if callErr != nil {
			fail(step, "%s: %v", method, callErr)
		}
		if envelopeTip != 0 {
			fail(step, "%s was rejected by gate or client_rpc_router with envelope tip=%d", method, envelopeTip)
		}
		return resp.GetErrorMessage().GetId()
	}
	expectTip := func(step, method string, messageId uint32, req proto.Message, resp tacticalPuzzleSmokeResponse, want uint32) {
		if tip := request(step, method, messageId, req, resp); tip != want {
			fail(step, "%s returned tip=%d, want %d; a nonzero unexpected tip has its cause in a \"[tactical_puzzle] %s failed\" line of the match log",
				method, tip, want, method)
		}
	}
	listMine := func(step string) *match.ListTacticalPuzzlesResponse {
		resp := &match.ListTacticalPuzzlesResponse{}
		expectTip(step, "ListTacticalPuzzles", game.MatchServiceListTacticalPuzzlesMessageId,
			&match.ListTacticalPuzzlesRequest{Tab: match.TacticalPuzzleListTab_TACTICAL_PUZZLE_LIST_TAB_MY_CREATED, Limit: tacticalPuzzleSmokeListLimit},
			resp, 0)
		return resp
	}

	// ---- P2:清掉本账号上次留下的题 ----
	leftovers := listMine("P2-prep")
	for _, old := range leftovers.GetPuzzles() {
		expectTip("P2-prep", "DeleteTacticalPuzzle", game.MatchServiceDeleteTacticalPuzzleMessageId,
			&match.DeleteTacticalPuzzleRequest{PuzzleId: old.GetPuzzleId()}, &match.DeleteTacticalPuzzleResponse{}, 0)
	}
	pass("P2-prep", "deleted %d leftover puzzles", len(leftovers.GetPuzzles()))

	// ---- P3:新建草稿 ----
	stamp := time.Now().UnixMilli() % 1_000_000
	title := fmt.Sprintf("冒烟残局%d", stamp)
	saved := &match.SaveTacticalPuzzleDraftResponse{}
	expectTip("P3-create", "SaveTacticalPuzzleDraft", game.MatchServiceSaveTacticalPuzzleDraftMessageId,
		&match.SaveTacticalPuzzleDraftRequest{Title: title, Spec: tacticalPuzzleSmokeSpec(3)}, saved, 0)
	created := saved.GetPuzzle()
	puzzleID := created.GetPuzzleId()
	if puzzleID == 0 || created.GetState() != match.TacticalPuzzleState_TACTICAL_PUZZLE_STATE_DRAFT ||
		created.GetSpecRevision() != 1 || created.GetAuthorPlayerId() != bot.gc.PlayerId {
		fail("P3-create", "unexpected new puzzle: id=%d state=%s spec_revision=%d author=%d (want %d)",
			puzzleID, created.GetState(), created.GetSpecRevision(), created.GetAuthorPlayerId(), bot.gc.PlayerId)
	}
	pass("P3-create", "puzzle_id=%d", puzzleID)

	// ---- P4:按 id 读回 ----
	got := &match.GetTacticalPuzzleResponse{}
	expectTip("P4-get", "GetTacticalPuzzle", game.MatchServiceGetTacticalPuzzleMessageId,
		&match.GetTacticalPuzzleRequest{PuzzleId: puzzleID}, got, 0)
	if got.GetPuzzle().GetTitle() != title || got.GetPuzzle().GetSpec().GetRoundLimit() != 3 {
		fail("P4-get", "read back title=%q round_limit=%d, want %q and 3", got.GetPuzzle().GetTitle(), got.GetPuzzle().GetSpec().GetRoundLimit(), title)
	}
	pass("P4-get", "title=%s", title)

	// ---- P5:改题 ----
	editedTitle := title + "改"
	edited := &match.SaveTacticalPuzzleDraftResponse{}
	expectTip("P5-edit", "SaveTacticalPuzzleDraft", game.MatchServiceSaveTacticalPuzzleDraftMessageId,
		&match.SaveTacticalPuzzleDraftRequest{PuzzleId: puzzleID, Title: editedTitle, Spec: tacticalPuzzleSmokeSpec(4)}, edited, 0)
	if edited.GetPuzzle().GetPuzzleId() != puzzleID || edited.GetPuzzle().GetSpecRevision() != 2 ||
		edited.GetPuzzle().GetTitle() != editedTitle || edited.GetPuzzle().GetSpec().GetRoundLimit() != 4 {
		fail("P5-edit", "after the edit: id=%d spec_revision=%d title=%q round_limit=%d, want %d, 2, %q, 4",
			edited.GetPuzzle().GetPuzzleId(), edited.GetPuzzle().GetSpecRevision(), edited.GetPuzzle().GetTitle(),
			edited.GetPuzzle().GetSpec().GetRoundLimit(), puzzleID, editedTitle)
	}
	pass("P5-edit", "spec_revision=2")

	// ---- P6:题面越界 ----
	expectTip("P6-invalid-spec", "SaveTacticalPuzzleDraft", game.MatchServiceSaveTacticalPuzzleDraftMessageId,
		&match.SaveTacticalPuzzleDraftRequest{Title: title, Spec: tacticalPuzzleSmokeSpec(0)}, &match.SaveTacticalPuzzleDraftResponse{}, tipPuzzleSpecInvalid)
	pass("P6-invalid-spec", "rejected")

	// ---- P7 / P8:未发布的草稿不能挑战、不能点赞 ----
	expectTip("P7-challenge-draft", "StartTacticalPuzzleBattle", game.MatchServiceStartTacticalPuzzleBattleMessageId,
		&match.StartTacticalPuzzleBattleRequest{PuzzleId: puzzleID}, &match.StartTacticalPuzzleBattleResponse{}, tipPuzzleNotPublished)
	pass("P7-challenge-draft", "rejected")
	expectTip("P8-like-draft", "LikeTacticalPuzzle", game.MatchServiceLikeTacticalPuzzleMessageId,
		&match.LikeTacticalPuzzleRequest{PuzzleId: puzzleID}, &match.LikeTacticalPuzzleResponse{}, tipPuzzleNotPublished)
	pass("P8-like-draft", "rejected")

	// ---- P9:列表 ----
	mine := listMine("P9-list-mine")
	listed := false
	for _, item := range mine.GetPuzzles() {
		listed = listed || item.GetPuzzleId() == puzzleID
	}
	if !listed || mine.GetProfile().GetDraftCount() != 1 {
		fail("P9-list-mine", "MY_CREATED lists puzzle %d: %t, draft_count=%d (want true and 1)", puzzleID, listed, mine.GetProfile().GetDraftCount())
	}
	for _, tab := range []match.TacticalPuzzleListTab{
		match.TacticalPuzzleListTab_TACTICAL_PUZZLE_LIST_TAB_NEWEST,
		match.TacticalPuzzleListTab_TACTICAL_PUZZLE_LIST_TAB_HOT,
	} {
		expectTip("P9-list-public", "ListTacticalPuzzles", game.MatchServiceListTacticalPuzzlesMessageId,
			&match.ListTacticalPuzzlesRequest{Tab: tab}, &match.ListTacticalPuzzlesResponse{}, 0)
	}
	pass("P9-list", "draft listed; public tabs readable")

	// ---- P10:删题 ----
	expectTip("P10-delete", "DeleteTacticalPuzzle", game.MatchServiceDeleteTacticalPuzzleMessageId,
		&match.DeleteTacticalPuzzleRequest{PuzzleId: puzzleID}, &match.DeleteTacticalPuzzleResponse{}, 0)
	expectTip("P10-delete", "GetTacticalPuzzle", game.MatchServiceGetTacticalPuzzleMessageId,
		&match.GetTacticalPuzzleRequest{PuzzleId: puzzleID}, &match.GetTacticalPuzzleResponse{}, tipPuzzleNotFound)
	pass("P10-delete", "puzzle_id=%d gone", puzzleID)

	// ---- 全部断言通过 ----
	zap.L().Info(fmt.Sprintf("TACTICAL_PUZZLE_SMOKE_OK player_id=%d puzzle_id=%d", bot.gc.PlayerId, puzzleID))
	cleanup()
	// 正常返回,main 里该分支 return 后进程退出码为 0。
}
