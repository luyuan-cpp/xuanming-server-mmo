package logic

import (
	"errors"

	"google.golang.org/protobuf/proto"

	battlepb "proto/battle"
)

// garrisonDefenderSnapshots 把帮战攻旗开局原件里的守旗阵托管快照整理成这一局的守方
// (docs/planning/guild-play-v2-implementation-plan.md「守旗阵按成员真实养成登记」)。
//
// 快照是成员登记时 scene 抓拍的养成,环境按开战这一刻,取进攻方的备战快照 env:
//   - 赛季号与周词缀照抄 env。引擎只在全员快照的周词缀一致时启用它,守方带着登记那一周的词缀会让整局失去周词缀;
//     赛季限定技能也按赛季号筛,带着旧赛季号就还能用上一季的技能。
//   - 赛季印只在登记时的赛季就是本局赛季时保留。赛季印给的气血、防御加成在登记时已算进属性,随养成一起保留。
//   - 只对这一刻的真人局有意义的字段一律清掉:路由(battle 会按它往登记人的 gate 推消息)、战斗道具、捕捉格、参战 buff,
//     以及配表指纹(battle 逐份比对,旧指纹在配表更新之后会让整局被拒开)。
//
// 原件里有空快照或玩家号为 0 是写原件的一方出错,返回错误:调用方整局失败,不悄悄少一名守方。
func garrisonDefenderSnapshots(stored []*battlepb.BattlePlayerSnapshot, env *battlepb.BattlePlayerSnapshot) ([]*battlepb.BattlePlayerSnapshot, error) {
	out := make([]*battlepb.BattlePlayerSnapshot, 0, len(stored))
	for _, snap := range stored {
		if snap.GetPlayerId() == 0 {
			return nil, errors.New("guild war garrison snapshot is empty or has no player id")
		}
		clone := proto.Clone(snap).(*battlepb.BattlePlayerSnapshot)
		clone.TeamIndex = 1
		clone.AiControlled = true
		clone.ActiveSeasonId = env.GetActiveSeasonId()
		clone.SeasonWeeklyAffixId = env.GetSeasonWeeklyAffixId()
		if seal := clone.GetEquipmentEffects().GetSeasonSeal(); seal != nil && seal.GetSeasonId() != clone.GetActiveSeasonId() {
			clone.EquipmentEffects.SeasonSeal = nil
		}
		clone.Routing = nil
		clone.Items = nil
		clone.PetCaptureSlots = 0
		clone.Buffs = nil
		clone.TableFingerprint = ""
		out = append(out, clone)
	}
	return out, nil
}
