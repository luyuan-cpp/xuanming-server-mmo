package logic

import (
	"testing"

	"match/internal/catalog"

	battlepb "proto/battle"
	matchpb "proto/match"

	"github.com/stretchr/testify/require"
)

func TestValidateCustomDuelRulesSkillClone(t *testing.T) {
	require.True(t, validateCustomDuelRules(&battlepb.CustomDuelRules{
		UseFreePreset:  true,
		SkillCloneRule: battlepb.SkillCloneRuleKind_SKILL_CLONE_GLOBAL_SET,
	}))
	require.True(t, validateCustomDuelRules(&battlepb.CustomDuelRules{
		UseFreePreset:  true,
		SkillCloneRule: battlepb.SkillCloneRuleKind_SKILL_CLONE_TEAM_SPLIT,
	}))
	require.True(t, validateCustomDuelRules(&battlepb.CustomDuelRules{
		UseFreePreset:  true,
		SkillCloneRule: battlepb.SkillCloneRuleKind_SKILL_CLONE_SINGLE_SKILL,
	}))
	// 非免费模板禁开技能克隆
	require.False(t, validateCustomDuelRules(&battlepb.CustomDuelRules{
		UseFreePreset:  false,
		SkillCloneRule: battlepb.SkillCloneRuleKind_SKILL_CLONE_GLOBAL_SET,
	}))
	// 3 Ban 与技能克隆互斥
	require.False(t, validateCustomDuelRules(&battlepb.CustomDuelRules{
		UseFreePreset:        true,
		SkillBanSlotsPerTeam: 3,
		SkillCloneRule:       battlepb.SkillCloneRuleKind_SKILL_CLONE_GLOBAL_SET,
	}))
	// 未知枚举拒绝
	require.False(t, validateCustomDuelRules(&battlepb.CustomDuelRules{
		UseFreePreset:  true,
		SkillCloneRule: battlepb.SkillCloneRuleKind(99),
	}))
}

func TestBuildCustomDuelFreePresetContextSkillCloneClearsPetsAndFreezesRule(t *testing.T) {
	rules := &battlepb.CustomDuelRules{
		UseFreePreset:               true,
		ChallengerCharacterPresetId: 102,
		ChallengerPetPresetId:       202,
		SkillCloneRule:              battlepb.SkillCloneRuleKind_SKILL_CLONE_SINGLE_SKILL,
	}
	ctx, err := buildCustomDuelFreePresetContext(nil, 1001, 1002, rules, 103, 203)
	require.NoError(t, err)
	require.True(t, ctx.GetUseFreePreset())
	require.Equal(t, uint32(0), ctx.GetSeasonId())
	require.Equal(t, battlepb.SkillCloneRuleKind_SKILL_CLONE_SINGLE_SKILL, ctx.GetSkillCloneRule())
	require.Len(t, ctx.GetMembers(), 2)
	for _, m := range ctx.GetMembers() {
		require.Equal(t, uint32(101), m.GetPresets().GetCharacterPresetId())
		require.Equal(t, uint32(0), m.GetPresets().GetPetPresetId())
	}
}

func TestSkillCloneCatalogBuildsSidePoolsAndResolvesRuleKind(t *testing.T) {
	cat, err := catalog.New(catalog.Rows{
		Dungeons: []catalog.DungeonRow{
			{Id: 116, MaxTeamSize: 5, TimeLimitSeconds: 720, BossTrialKind: 15, RoundLimit: 16},
			{Id: 117, MaxTeamSize: 5, TimeLimitSeconds: 720, BossTrialKind: 16, RoundLimit: 16},
			{Id: 118, MaxTeamSize: 5, TimeLimitSeconds: 720, BossTrialKind: 17, RoundLimit: 12},
		},
		PlayModes: []catalog.PlayModeRow{
			{Id: 302, Mode: matchpb.MatchMode_MATCH_MODE_SKILL_CLONE, ConfigId: 116, Enabled: true, TeamSizeMax: 5, AllowedTeamSizes: []uint32{1, 3}},
			{Id: 303, Mode: matchpb.MatchMode_MATCH_MODE_SKILL_CLONE, ConfigId: 117, Enabled: true, TeamSizeMax: 5, AllowedTeamSizes: []uint32{1, 3}},
			{Id: 304, Mode: matchpb.MatchMode_MATCH_MODE_SKILL_CLONE, ConfigId: 118, Enabled: true, TeamSizeMax: 5, AllowedTeamSizes: []uint32{1, 3}},
		},
	})
	require.NoError(t, err)
	require.Equal(t, battlepb.SkillCloneRuleKind_SKILL_CLONE_GLOBAL_SET, cat.SkillCloneRuleForDungeon(116))
	require.Equal(t, battlepb.SkillCloneRuleKind_SKILL_CLONE_TEAM_SPLIT, cat.SkillCloneRuleForDungeon(117))
	require.Equal(t, battlepb.SkillCloneRuleKind_SKILL_CLONE_SINGLE_SKILL, cat.SkillCloneRuleForDungeon(118))
	require.True(t, cat.AllowedTeamSize(matchpb.MatchMode_MATCH_MODE_SKILL_CLONE, 116, 1))
	require.True(t, cat.AllowedTeamSize(matchpb.MatchMode_MATCH_MODE_SKILL_CLONE, 116, 3))
	require.False(t, cat.AllowedTeamSize(matchpb.MatchMode_MATCH_MODE_SKILL_CLONE, 116, 5))
	var clonePools int
	for _, p := range cat.Pools() {
		if p.Mode == matchpb.MatchMode_MATCH_MODE_SKILL_CLONE {
			clonePools++
			require.Equal(t, int(p.TeamSize)*2, p.Players())
		}
	}
	require.Equal(t, 6, clonePools)
}
