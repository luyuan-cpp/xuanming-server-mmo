package logic

import (
	"context"
	"testing"

	"match/internal/authority"
	"match/internal/constants"
	"match/internal/svc"

	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	matchpb "proto/match"
)

// removedCaptainStore 模拟有一方在战果入账之前就注销了:账照入,回空摘要。
type removedCaptainStore struct{ *fakeJianghuStore }

func (removedCaptainStore) ApplyJianghuDuelBattleResult(context.Context, *kafkapb.BattleResultEvent, map[uint64]uint64) (authority.JianghuBattleGrudgeSummary, bool, error) {
	return authority.JianghuBattleGrudgeSummary{}, true, nil
}

// 有一方注销了的局算入账成功(不重投),但不往世界频道播报:正文里有他的名字,聊天记录还要留 30 天(docs/design/account-deletion.md §6.2)。
func TestJianghuDuel_RemovedCaptainSkipsWorldNotice(t *testing.T) {
	chat := &fakeChatClient{}
	svcCtx := &svc.ServiceContext{JianghuStore: removedCaptainStore{newFakeJianghuStore()}, ChatClient: chat}
	out, err := ApplyBattleResult(svcCtx, &kafkapb.BattleResultEvent{
		BattleId:    1,
		MatchMode:   uint32(matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL),
		Outcome:     battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN,
		TotalRounds: 6,
		JianghuDuelContext: &battlepb.JianghuDuelBattleContext{
			ChallengerCaptainId: 1001, ChallengerCaptainName: "QingFeng", ChallengerCaptainOwnerRevision: 1,
			TargetCaptainId: 2001, TargetCaptainName: "MoYuan", TargetCaptainOwnerRevision: 1,
			TeamSize: 1,
		},
	})
	if err != nil || out != ratingOutcomeApplied {
		t.Fatalf("apply = %s, %v, want applied", out, err)
	}
	if len(chat.notices) != 0 {
		t.Fatalf("a duel with a removed captain must not be announced, got %+v", chat.notices)
	}
}

// 有一方队长注销了,下战书和应答都按「战书已过期」拒绝。「服务繁忙」在 Tip.xlsx 里标了故障,回它会被当成服务出错。
func TestJianghuDuel_RemovedCaptainIsNotAServiceFault(t *testing.T) {
	if got := mapJianghuStoreError(authority.ErrOriginalPlayer).GetId(); got != constants.ErrJianghuInvitePendingOrExpired {
		t.Fatalf("tip = %d, want %d", got, constants.ErrJianghuInvitePendingOrExpired)
	}
}
