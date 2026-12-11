package main

import (
	"testing"

	"proto/battle"
)

func TestBattleSmokeSoloRewardError(t *testing.T) {
	const battleId = 7
	win := int32(battle.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN)
	lose := int32(battle.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN)
	reward := func(edit func(*battle.BattleEndS2C)) *battle.BattleEndS2C {
		push := &battle.BattleEndS2C{BattleId: battleId, LevelBefore: 3, LevelAfter: 4, ExpGain: 1000, TotalExpAfter: 1500, SilverGain: 600}
		if edit != nil {
			edit(push)
		}
		return push
	}
	for name, tc := range map[string]struct {
		outcome int32
		push    *battle.BattleEndS2C
		wantErr bool
	}{
		"赢了有经验有银两":    {win, reward(nil), false},
		"银两封顶带衰减标记":   {win, reward(func(p *battle.BattleEndS2C) { p.SilverGain = 0; p.BattleSilverDiminished = true }), false},
		"满级不升级照加经验":   {win, reward(func(p *battle.BattleEndS2C) { p.LevelBefore, p.LevelAfter = 85, 85 }), false},
		"输了什么都没有":     {lose, &battle.BattleEndS2C{BattleId: battleId}, false},
		"没收到结束推送":     {win, nil, true},
		"推送是别的对局的":    {win, reward(func(p *battle.BattleEndS2C) { p.BattleId = 8 }), true},
		"赢了没经验":       {win, reward(func(p *battle.BattleEndS2C) { p.ExpGain = 0 }), true},
		"赢了没银两也没衰减标记": {win, reward(func(p *battle.BattleEndS2C) { p.SilverGain = 0 }), true},
		"等级倒退":        {win, reward(func(p *battle.BattleEndS2C) { p.LevelAfter = 2 }), true},
		"总经验比本局还少":    {win, reward(func(p *battle.BattleEndS2C) { p.TotalExpAfter = 10 }), true},
		"输了却发了经验":     {lose, reward(nil), true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := battleSmokeSoloRewardError(battleId, tc.outcome, tc.push); (err != nil) != tc.wantErr {
				t.Fatalf("battleSmokeSoloRewardError() = %v, wantErr %t", err, tc.wantErr)
			}
		})
	}
}
