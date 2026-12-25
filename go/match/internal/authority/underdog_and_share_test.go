package authority

import (
	"testing"

	"github.com/stretchr/testify/require"
	pb "proto/match"
)

func TestTrialUnderdogComparisonAndCsvRoundTrip(t *testing.T) {
	csv := formatUint32CSV([]uint32{101, 203, 305, 407, 509}, 4)
	require.Equal(t, "101,203,305,407", csv)
	require.Equal(t, []uint32{101, 203, 305, 407}, parseUint32CSV(csv))
	require.Nil(t, parseUint32CSV(""))

	// 修为分越低越优先；修为相同回合数越少越优先；再相同更早达成优先。
	require.True(t, isBetterTrialUnderdog(1800, 9, 5000, 2100, 5, 1000))
	require.False(t, isBetterTrialUnderdog(2100, 5, 1000, 1800, 9, 5000))
	require.True(t, isBetterTrialUnderdog(1800, 6, 5000, 1800, 7, 1000))
	require.True(t, isBetterTrialUnderdog(1800, 6, 1000, 1800, 6, 2000))
	require.False(t, isBetterTrialUnderdog(1800, 6, 2000, 1800, 6, 2000))
}

func TestRankedUnderdogComparisonOrder(t *testing.T) {
	higherDeficit := &pb.MatchRankedUnderdogBattleRecord{
		BattleId:           102,
		UnderdogDeficitPct: 24,
		WinnerRatingCenti:  152000,
		TotalRounds:        8,
	}
	lowerDeficitHighRating := &pb.MatchRankedUnderdogBattleRecord{
		BattleId:           101,
		UnderdogDeficitPct: 15,
		WinnerRatingCenti:  175000,
		TotalRounds:        5,
	}
	sameDeficitHigherRating := &pb.MatchRankedUnderdogBattleRecord{
		BattleId:           103,
		UnderdogDeficitPct: 24,
		WinnerRatingCenti:  165000,
		TotalRounds:        10,
	}
	require.True(t, isBetterRankedUnderdog(higherDeficit, lowerDeficitHighRating))
	require.True(t, isBetterRankedUnderdog(sameDeficitHigherRating, higherDeficit))
}

func TestOpenChallengeTiDBFirstResponderClaimsAndRejectsSelfOrSecondClaimer(t *testing.T) {
	s, challenger, target := challengeStore(t)
	other := challengeActor(t, 3, "other", 1)

	openInv, err := s.CreateOpenChallengeWithRules(challenger, 501, 1, 7, 60000, []byte{0x08, 0x01})
	require.NoError(t, err)
	require.Zero(t, openInv.TargetPlayerId)

	// 发起者预览可见，不能自己认领应战。
	selfPreview, err := s.PreviewChallengeInvite(challenger, 501, 1)
	require.NoError(t, err)
	require.Zero(t, selfPreview.TargetPlayerId)
	_, err = s.ChallengeForActor(challenger, 501, 1)
	require.ErrorIs(t, err, ErrChallengeNotTarget)

	// 好友预览不占票，两位好友都能先看到同一张开放约战票。
	p1, err := s.PreviewChallengeInvite(target, 501, 2)
	require.NoError(t, err)
	require.Zero(t, p1.TargetPlayerId)
	p2, err := s.PreviewChallengeInvite(other, 501, 3)
	require.NoError(t, err)
	require.Zero(t, p2.TargetPlayerId)

	// 首位点击应战的好友原子认领绑定 target_player_id=2，第二位应战被拒绝。
	claimed, err := s.ChallengeForActor(target, 501, 2)
	require.NoError(t, err)
	require.EqualValues(t, 2, claimed.TargetPlayerId)
	require.Equal(t, "target", claimed.TargetAccount)

	_, err = s.ChallengeForActor(other, 501, 3)
	require.ErrorIs(t, err, ErrChallengeNotTarget)
	_, err = s.PreviewChallengeInvite(other, 501, 3)
	require.ErrorIs(t, err, ErrChallengeNotTarget)
}
