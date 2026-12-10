package authority

import (
	"testing"

	"github.com/stretchr/testify/require"
	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"
)

// 终局原件清空只留下可签发试炼约战帖的局(与签发核验同一组条件):PVE 单人 / 组队、有没逃跑的胜者带试炼志条目。
// 换成别的模式、胜者逃跑、没有试炼志条目、零回合,原件都可以清。
func TestTrialCardEligibleForAnyoneMatchesIssueRules(t *testing.T) {
	event := func(edit func(*kafkapb.BattleResultEvent)) *kafkapb.BattleResultEvent {
		e := &kafkapb.BattleResultEvent{
			MatchMode: uint32(pb.MatchMode_MATCH_MODE_PVE_SOLO), TotalRounds: 3, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN,
			Settlements: []*battlepb.BattleSettlementData{{PlayerId: 11, PlayerTeamIndex: 0, TrialFacts: &battlepb.BattleTrialJournalFacts{JournalEntryId: 7}}},
		}
		if edit != nil {
			edit(e)
		}
		return e
	}
	require.True(t, trialCardEligibleForAnyone(event(nil)))
	require.True(t, trialCardEligibleForAnyone(event(func(e *kafkapb.BattleResultEvent) { e.MatchMode = uint32(pb.MatchMode_MATCH_MODE_PVE_TEAM) })))
	for name, edit := range map[string]func(*kafkapb.BattleResultEvent){
		"非 PVE":   func(e *kafkapb.BattleResultEvent) { e.MatchMode = 0 },
		"胜者逃跑":    func(e *kafkapb.BattleResultEvent) { e.Settlements[0].Fled = true },
		"没有试炼志条目": func(e *kafkapb.BattleResultEvent) { e.Settlements[0].TrialFacts = nil },
		"输了":      func(e *kafkapb.BattleResultEvent) { e.Outcome = battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN },
		"零回合":     func(e *kafkapb.BattleResultEvent) { e.TotalRounds = 0 },
	} {
		require.False(t, trialCardEligibleForAnyone(event(edit)), name)
	}
}
