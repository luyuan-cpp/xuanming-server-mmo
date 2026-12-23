package logic

import (
	"testing"

	"github.com/stretchr/testify/require"

	battlepb "proto/battle"
	comp "proto/common/component"
)

// 守旗阵快照:养成随登记,环境随开战(赛季号、周词缀取进攻方的备战快照),赛季印跨季不带,只对真人局有意义的字段清掉。
func TestGarrisonDefenderSnapshotsKeepTheBuildAndTakeTheBattleEnvironment(t *testing.T) {
	stored := []*battlepb.BattlePlayerSnapshot{
		{
			PlayerId: 9001, Level: 60, MaxHealth: 12000, ActiveSeasonId: 3, SeasonWeeklyAffixId: 2,
			EquipmentEffects: &comp.EquipmentEffects{
				SeasonSeal:         &comp.SeasonSealEffect{SeasonId: 3, SealId: 7},
				SeasonMaxHealthBps: 300,
			},
			Routing:          &battlepb.BattleRouting{SessionId: 77, GateInstanceId: "gate-1"},
			Items:            []*battlepb.BattleItemEntry{{ItemTableId: 10, Count: 2}},
			PetCaptureSlots:  2,
			Buffs:            []*battlepb.BattleBuffEntry{{BuffId: 1, BuffTableId: 11103}},
			TableFingerprint: "fingerprint-at-registration",
		},
		{
			PlayerId: 9002, ActiveSeasonId: 4,
			EquipmentEffects: &comp.EquipmentEffects{SeasonSeal: &comp.SeasonSealEffect{SeasonId: 4, SealId: 8}},
		},
	}
	env := &battlepb.BattlePlayerSnapshot{PlayerId: 101, ActiveSeasonId: 4, SeasonWeeklyAffixId: 1}

	got, err := garrisonDefenderSnapshots(stored, env)
	require.NoError(t, err)
	require.Len(t, got, 2)
	for _, guard := range got {
		require.Equal(t, uint32(1), guard.GetTeamIndex())
		require.True(t, guard.GetAiControlled())
		require.Equal(t, uint32(4), guard.GetActiveSeasonId(), "赛季号取开战这一刻")
		require.Equal(t, uint32(1), guard.GetSeasonWeeklyAffixId(), "周词缀与进攻方一致,引擎才启用")
		require.Nil(t, guard.GetRouting())
		require.Empty(t, guard.GetItems())
		require.Zero(t, guard.GetPetCaptureSlots())
		require.Empty(t, guard.GetBuffs())
		require.Empty(t, guard.GetTableFingerprint(), "旧指纹会让 battle 拒开整局")
	}
	require.Nil(t, got[0].GetEquipmentEffects().GetSeasonSeal(), "登记在第 3 季、本局第 4 季:赛季印不带")
	require.Equal(t, uint32(300), got[0].GetEquipmentEffects().GetSeasonMaxHealthBps(), "已算进属性的加成随养成保留")
	require.Equal(t, uint64(12000), got[0].GetMaxHealth())
	require.Equal(t, uint32(8), got[1].GetEquipmentEffects().GetSeasonSeal().GetSealId(), "同一季的赛季印保留")
	require.Equal(t, uint32(3), stored[0].GetActiveSeasonId(), "开局原件不被改写")
	require.NotNil(t, stored[0].GetRouting())

	noAttackerEnv, err := garrisonDefenderSnapshots(stored[1:], nil)
	require.NoError(t, err)
	require.Zero(t, noAttackerEnv[0].GetActiveSeasonId())
	require.Nil(t, noAttackerEnv[0].GetEquipmentEffects().GetSeasonSeal())

	_, err = garrisonDefenderSnapshots([]*battlepb.BattlePlayerSnapshot{nil}, env)
	require.Error(t, err, "原件里的空快照整局失败,不悄悄少一名守方")
	_, err = garrisonDefenderSnapshots([]*battlepb.BattlePlayerSnapshot{{Level: 60}}, env)
	require.Error(t, err)
}
