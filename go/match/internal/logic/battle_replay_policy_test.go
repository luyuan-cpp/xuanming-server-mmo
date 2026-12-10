package logic

import (
	"testing"

	battlepb "proto/battle"
	matchpb "proto/match"
)

// 每个 MatchMode 枚举值都必须在决策表里显式占一行(同 TestSpectateVisibilityDecidesEveryMatchMode)。
func TestReplayPolicyDecidesEveryMatchMode(t *testing.T) {
	for value, name := range matchpb.MatchMode_name {
		if _, decided := replayPolicyOfMode(matchpb.MatchMode(value)); !decided {
			t.Errorf("MatchMode %s(%d) 不在战报录制决策表里", name, value)
		}
	}
}

// 负责人 2026-11-06 定:只录 PVP。
func TestRecordReplayOnlyPVP(t *testing.T) {
	cases := map[matchpb.MatchMode]bool{
		matchpb.MatchMode_MATCH_MODE_1V1:               true,
		matchpb.MatchMode_MATCH_MODE_5V5:               true,
		matchpb.MatchMode_MATCH_MODE_PVP_TEAM:          true,
		matchpb.MatchMode_MATCH_MODE_POLARITY_5V5:      true,
		matchpb.MatchMode_MATCH_MODE_SKILL_CLONE:       true,
		matchpb.MatchMode_MATCH_MODE_GUILD_WAR_PVP:     true,
		matchpb.MatchMode_MATCH_MODE_GUILD_WAR_SIEGE:   false,
		matchpb.MatchMode_MATCH_MODE_SEASON_TOURNAMENT: true,
		matchpb.MatchMode_MATCH_MODE_PVP_CHALLENGE:     true,
		matchpb.MatchMode_MATCH_MODE_3V3:               true,
		matchpb.MatchMode_MATCH_MODE_PVE_SOLO:          false,
		matchpb.MatchMode_MATCH_MODE_PVE_TEAM:          false,
		matchpb.MatchMode_MATCH_MODE_UNSPECIFIED:       false,
	}
	for mode, want := range cases {
		if got := recordReplayFor(true, mode); got != want {
			t.Errorf("recordReplayFor(true, %s) = %v, want %v", mode, got, want)
		}
	}
}

// 全局开关关掉时一律不录;表外的值不录。
func TestRecordReplayDisabledOrUnknownMode(t *testing.T) {
	for value := range matchpb.MatchMode_name {
		if recordReplayFor(false, matchpb.MatchMode(value)) {
			t.Errorf("开关关闭时 %d 仍被录制", value)
		}
	}
	if recordReplayFor(true, matchpb.MatchMode(9999)) {
		t.Error("表外的模式不应录制")
	}
}

func TestRecordReplayForBattleAllowsTrialJournalPveOnly(t *testing.T) {
	trialCtx := &battlepb.TrialBattleContext{JournalEntryId: 401, TrialRuleVersion: 1}
	if !recordReplayForBattle(true, matchpb.MatchMode_MATCH_MODE_PVE_SOLO, trialCtx) {
		t.Error("试炼志单人 PVE 应受控开启录制")
	}
	if !recordReplayForBattle(true, matchpb.MatchMode_MATCH_MODE_PVE_TEAM, trialCtx) {
		t.Error("试炼志组队 PVE 应受控开启录制")
	}
	if recordReplayForBattle(true, matchpb.MatchMode_MATCH_MODE_PVE_SOLO, nil) {
		t.Error("无试炼志上下文的普通单人 PVE 不应录制")
	}
	if recordReplayForBattle(true, matchpb.MatchMode_MATCH_MODE_PVE_TEAM, &battlepb.TrialBattleContext{}) {
		t.Error("journal_entry_id=0 的组队 PVE 不应录制")
	}
	if recordReplayForBattle(false, matchpb.MatchMode_MATCH_MODE_PVE_SOLO, trialCtx) {
		t.Error("全局战报总开关关闭时试炼志 PVE 也不应录制")
	}
	verifyPuzzle := &battlepb.TacticalPuzzleBattleContext{PuzzleId: 9001, SpecRevision: 1, IsAuthorVerify: true}
	challengePuzzle := &battlepb.TacticalPuzzleBattleContext{PuzzleId: 9001, SpecRevision: 1, IsAuthorVerify: false}
	if !recordReplayForBattle(true, matchpb.MatchMode_MATCH_MODE_PVE_SOLO, nil, verifyPuzzle) {
		t.Error("万象残局坊作者自证验题局应开启回放录制")
	}
	if recordReplayForBattle(true, matchpb.MatchMode_MATCH_MODE_PVE_SOLO, nil, challengePuzzle) {
		t.Error("万象残局坊普通挑战者局不应录制回放")
	}
	if recordReplayForBattle(false, matchpb.MatchMode_MATCH_MODE_PVE_SOLO, nil, verifyPuzzle) {
		t.Error("全局战报总开关关闭时作者验题局也不应录制")
	}
}
