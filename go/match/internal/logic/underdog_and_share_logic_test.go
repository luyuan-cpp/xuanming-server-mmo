package logic

import (
	"context"
	"testing"

	"match/internal/catalog"
	"match/internal/constants"
	"match/internal/svc"

	matchpb "proto/match"
	"shared/generated/pb/table"
)

func TestUnderdogAndShareLogicRejectsMissingSessionAndZeroIds(t *testing.T) {
	noSession := NewUnderdogAndShareLogic(context.Background(), &svc.ServiceContext{})

	if resp, err := noSession.ListTrialUnderdogSolutions(&matchpb.ListTrialUnderdogSolutionsRequest{JournalEntryId: 101}); err != nil || resp.GetErrorMessage().GetId() != constants.ErrInternal {
		t.Fatalf("ListTrialUnderdogSolutions missing session got resp=%+v err=%v", resp, err)
	}
	if resp, err := noSession.CreateBattleShareCard(&matchpb.CreateBattleShareCardRequest{BattleId: 1001}); err != nil || resp.GetErrorMessage().GetId() != constants.ErrInternal {
		t.Fatalf("CreateBattleShareCard missing session got resp=%+v err=%v", resp, err)
	}
	if resp, err := noSession.GetBattleShareCard(&matchpb.GetBattleShareCardRequest{ShareId: 2001}); err != nil || resp.GetErrorMessage().GetId() != constants.ErrInternal {
		t.Fatalf("GetBattleShareCard missing session got resp=%+v err=%v", resp, err)
	}
	if resp, err := noSession.GetSharedBattleReplay(&matchpb.GetSharedBattleReplayRequest{ShareId: 2001}); err != nil || resp.GetErrorMessage().GetId() != constants.ErrInternal {
		t.Fatalf("GetSharedBattleReplay missing session got resp=%+v err=%v", resp, err)
	}
	if resp, err := noSession.GetOpenChallengeInvite(&matchpb.GetOpenChallengeInviteRequest{ChallengeId: 3001}); err != nil || resp.GetErrorMessage().GetId() != constants.ErrInternal {
		t.Fatalf("GetOpenChallengeInvite missing session got resp=%+v err=%v", resp, err)
	}

	authed := NewUnderdogAndShareLogic(boundSessionCtx(ownPlayerID), &svc.ServiceContext{})
	if resp, err := authed.CreateBattleShareCard(&matchpb.CreateBattleShareCardRequest{BattleId: 0}); err != nil || resp.GetErrorMessage().GetId() != constants.ErrBattleReportNotFound {
		t.Fatalf("CreateBattleShareCard zero battle got resp=%+v err=%v", resp, err)
	}
	if resp, err := authed.GetBattleShareCard(&matchpb.GetBattleShareCardRequest{ShareId: 0}); err != nil || resp.GetErrorMessage().GetId() != constants.ErrBattleReportNotFound {
		t.Fatalf("GetBattleShareCard zero share got resp=%+v err=%v", resp, err)
	}
	if resp, err := authed.GetSharedBattleReplay(&matchpb.GetSharedBattleReplayRequest{ShareId: 0}); err != nil || resp.GetErrorMessage().GetId() != constants.ErrBattleReportNotFound {
		t.Fatalf("GetSharedBattleReplay zero share got resp=%+v err=%v", resp, err)
	}
	if resp, err := authed.GetOpenChallengeInvite(&matchpb.GetOpenChallengeInviteRequest{ChallengeId: 0}); err != nil || resp.GetErrorMessage().GetId() != constants.ErrChallengeExpired {
		t.Fatalf("GetOpenChallengeInvite zero challenge got resp=%+v err=%v", resp, err)
	}
}

func TestOpenShareChallengeRejectsNonZeroTargetPlayer(t *testing.T) {
	svcCtx, mr := newTestSvcCtx(t)
	setPlayerSessionOnline(t, mr, ownPlayerID)
	l := NewChallengeLogic(boundSessionCtx(ownPlayerID), svcCtx)

	resp, err := l.ChallengePlayer(&matchpb.ChallengePlayerRequest{
		PlayerId:        ownPlayerID,
		TargetPlayerId:  ownPlayerID + 1,
		OpenShareTicket: true,
	})
	if err != nil || resp.GetErrorMessage().GetId() != uint32(table.CommonError_kInvalidParameter) {
		t.Fatalf("OpenShareTicket with non-zero target should fail kInvalidParameter, got resp=%+v err=%v", resp, err)
	}
}

func TestValidTrialRestraintTierBounds(t *testing.T) {
	for tier := uint32(0); tier <= 3; tier++ {
		if !catalog.ValidTrialRestraintTier(tier) {
			t.Fatalf("tier %d should be valid", tier)
		}
	}
	if catalog.ValidTrialRestraintTier(4) {
		t.Fatalf("tier 4 should be rejected")
	}
}
