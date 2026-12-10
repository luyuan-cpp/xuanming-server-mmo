package logic

import (
	battlepb "proto/battle"
	matchpb "proto/match"
)

// 战报回放的录制策略(docs/design/battle-report-replay.md BR-8、§7.1):「这局录不录回放」只在本文件决定。
// gather 建房时调用一次 recordReplayForBattle,结果写进 CreateBattleRequest.record_replay,随原件冻结
// (随 formation 的 create_request 落库)。之后只读冻结值:battle 按它录,match 终局事务按它写战报与列表。
// 负责人 2026-11-06 定:常规模式只录 PVP;五行试炼志 V3 受控开放试炼志有格 PVE（trialCtx.JournalEntryId != 0）
// 以支撑好友约战帖回放复盘,普通刷怪/爬塔/历练 PVE 依然不录;每名玩家保留最近 100 场(authority.BattleReportsKeptPerPlayer)。

// recordReplayFor 是按对局模式的基线录制判定。enabled 是全局开关 BattleReport.Enabled,
// 关掉后新成局一律不录;表外的模式不录。
func recordReplayFor(enabled bool, mode matchpb.MatchMode) bool {
	if !enabled {
		return false
	}
	record, decided := replayPolicyOfMode(mode)
	return decided && record
}

// recordReplayForBattle 是建房期「这局录不录回放」的最终入口：在既有 PVP 基线之上，
// 仅对五行试炼志有格 PVE（PVE_SOLO/PVE_TEAM 且 trialCtx.JournalEntryId != 0）以及
// 万象残局坊作者自证验题局（PVE_SOLO 且 puzzleCtx.IsAuthorVerify == true）受控开启录制。
func recordReplayForBattle(enabled bool, mode matchpb.MatchMode, trialCtx *battlepb.TrialBattleContext, puzzleCtx ...*battlepb.TacticalPuzzleBattleContext) bool {
	if !enabled {
		return false
	}
	if recordReplayFor(enabled, mode) {
		return true
	}
	if (mode == matchpb.MatchMode_MATCH_MODE_PVE_SOLO || mode == matchpb.MatchMode_MATCH_MODE_PVE_TEAM) &&
		trialCtx != nil && trialCtx.GetJournalEntryId() != 0 {
		return true
	}
	if mode == matchpb.MatchMode_MATCH_MODE_PVE_SOLO && len(puzzleCtx) > 0 &&
		puzzleCtx[0] != nil && puzzleCtx[0].GetIsAuthorVerify() {
		return true
	}
	return false
}

// replayPolicyOfMode 是按对局模式的显式决策表:每个 MatchMode 枚举值各占一行、各写理由。decided=false
// 只给表外的值(此时不录)。TestReplayPolicyDecidesEveryMatchMode 遍历 MatchMode_name 守住「每个枚举值都在表里」:
// proto 新增模式而这里没加一行,测试即红,不会被 default 静默归到哪一边。
func replayPolicyOfMode(mode matchpb.MatchMode) (record bool, decided bool) {
	switch mode {
	case matchpb.MatchMode_MATCH_MODE_1V1:
		return true, true // 计分 PVP:玩家之间的对局,最需要复盘和对证
	case matchpb.MatchMode_MATCH_MODE_5V5:
		return true, true // 计分 PVP(同上)
	case matchpb.MatchMode_MATCH_MODE_PVP_TEAM:
		return true, true // 真人人数档 PVP
	case matchpb.MatchMode_MATCH_MODE_POLARITY_5V5:
		return true, true // 轮换娱乐物法易势 5V5:玩家间对战,允许复盘战报
	case matchpb.MatchMode_MATCH_MODE_SKILL_CLONE:
		return true, true // 万法同源·技能克隆:纯公平娱乐 PVP,允许复盘战报与看克隆技能
	case matchpb.MatchMode_MATCH_MODE_GUILD_WAR_PVP:
		return true, true // 帮会全天帮战真人对局:录回放供帮战大事记与原参战者复盘
	case matchpb.MatchMode_MATCH_MODE_GUILD_WAR_SIEGE:
		return false, true // 帮会守旗阵踢馆(AI 托管):高频对局不录回放
	case matchpb.MatchMode_MATCH_MODE_SEASON_TOURNAMENT:
		return true, true // 全服赛季战队锦标赛:强制录制回放供复盘与争议核查
	case matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL:
		return true, true // 江湖恩怨·天墉生死状:录制战报回放供个人恩怨录与帮派恩怨墙复盘
	case matchpb.MatchMode_MATCH_MODE_PVP_CHALLENGE:
		return true, true // 点名切磋:也是玩家之间的对局
	case matchpb.MatchMode_MATCH_MODE_3V3:
		return true, true // 未开放;开放后按 PVP 录
	case matchpb.MatchMode_MATCH_MODE_PVE_SOLO:
		return false, true // 刷怪局最多、最频繁,不录(2026-11-06 定)
	case matchpb.MatchMode_MATCH_MODE_PVE_TEAM:
		return false, true // 同上;帮会历练等活动局也走这个模式
	case matchpb.MatchMode_MATCH_MODE_UNSPECIFIED:
		return false, true // 漏填模式
	default:
		return false, false
	}
}
