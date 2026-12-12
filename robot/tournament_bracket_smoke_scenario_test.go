package main

import (
	"testing"

	"proto/match"
)

func TestTournamentBracketSmokeSeeds(t *testing.T) {
	squadIDs := []uint64{11, 22, 33}
	listed := func(seeds map[uint64]uint32) []*match.TournamentSquadView {
		var out []*match.TournamentSquadView
		for _, id := range squadIDs {
			if seed, ok := seeds[id]; ok {
				out = append(out, &match.TournamentSquadView{SquadId: id, SeedRank: seed})
			}
		}
		return out
	}
	bySeed, err := tournamentBracketSmokeSeeds(listed(map[uint64]uint32{11: 2, 22: 3, 33: 1}), squadIDs)
	if err != nil || len(bySeed) != 3 || bySeed[0] != 33 || bySeed[1] != 11 || bySeed[2] != 22 {
		t.Fatalf("got (%v, %v), want squads [33 11 22] by seed", bySeed, err)
	}

	bad := map[string][]*match.TournamentSquadView{
		"a squad is missing":  listed(map[uint64]uint32{11: 1, 22: 2}),
		"a squad is unseeded": listed(map[uint64]uint32{11: 1, 22: 2, 33: 0}),
		"a seed is repeated":  listed(map[uint64]uint32{11: 1, 22: 2, 33: 2}),
		"a seed is too high":  listed(map[uint64]uint32{11: 1, 22: 2, 33: 4}),
		"a foreign squad": append(listed(map[uint64]uint32{11: 1, 22: 2}),
			&match.TournamentSquadView{SquadId: 99, SeedRank: 3}),
	}
	for name, standings := range bad {
		if _, err := tournamentBracketSmokeSeeds(standings, squadIDs); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// tournamentTestBracket 按 transitionToKnockout 的写法造 5 支队的 8 强对阵树:bySeed[种子号-1] 是战队 ID。
func tournamentTestBracket(bySeed []uint64) []*match.TournamentMatchView {
	waiting := match.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT
	bye := match.TournamentMatchState_TOURNAMENT_MATCH_STATE_BYE
	view := func(round, slot uint32, a, b uint64, state match.TournamentMatchState) *match.TournamentMatchView {
		return &match.TournamentMatchView{MatchId: uint64(100*round + slot), RoundIndex: round, SlotIndex: slot, SquadAId: a, SquadBId: b, State: state}
	}
	third := view(3, 1, 0, 0, waiting)
	third.IsThirdPlace = true
	return []*match.TournamentMatchView{
		view(1, 0, bySeed[0], 0, bye),
		view(1, 1, bySeed[3], bySeed[4], waiting),
		view(1, 2, bySeed[1], 0, bye),
		view(1, 3, bySeed[2], 0, bye),
		view(2, 0, bySeed[0], 0, waiting),
		view(2, 1, bySeed[1], bySeed[2], waiting),
		view(3, 0, 0, 0, waiting),
		third,
	}
}

func TestTournamentBracketSmokeLayoutError(t *testing.T) {
	bySeed := []uint64{51, 52, 53, 54, 55}
	if err := tournamentBracketSmokeLayoutError(tournamentTestBracket(bySeed), bySeed); err != nil {
		t.Fatalf("the bracket transitionToKnockout writes for 5 squads was rejected: %v", err)
	}
	if m := tournamentBracketSmokeMatch(tournamentTestBracket(bySeed), 2, 1); m.GetMatchId() != 201 {
		t.Fatalf("round 2 slot 1 is match %d, want 201", m.GetMatchId())
	}
	if m := tournamentBracketSmokeMatch(tournamentTestBracket(bySeed), 4, 0); m != nil {
		t.Fatalf("round 4 slot 0 is match %d, want none", m.GetMatchId())
	}

	bad := map[string]func([]*match.TournamentMatchView) []*match.TournamentMatchView{
		"no third-place match": func(b []*match.TournamentMatchView) []*match.TournamentMatchView { return b[:7] },
		"seeds 4 and 5 swapped": func(b []*match.TournamentMatchView) []*match.TournamentMatchView {
			b[1].SquadAId, b[1].SquadBId = b[1].SquadBId, b[1].SquadAId
			return b
		},
		"bye not filled into the semi-final": func(b []*match.TournamentMatchView) []*match.TournamentMatchView {
			b[5].SquadBId = 0
			return b
		},
		"first round bye still waiting": func(b []*match.TournamentMatchView) []*match.TournamentMatchView {
			b[0].State = match.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT
			return b
		},
		"final already filled": func(b []*match.TournamentMatchView) []*match.TournamentMatchView {
			b[6].SquadAId = 51
			return b
		},
		"third-place flag on the final": func(b []*match.TournamentMatchView) []*match.TournamentMatchView {
			b[6].IsThirdPlace, b[7].IsThirdPlace = true, false
			return b
		},
		"a slot moved": func(b []*match.TournamentMatchView) []*match.TournamentMatchView {
			b[3].SlotIndex = 4
			return b
		},
	}
	for name, mutate := range bad {
		if err := tournamentBracketSmokeLayoutError(mutate(tournamentTestBracket(bySeed)), bySeed); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTournamentBracketSmokeStandingsError(t *testing.T) {
	bySeed := []uint64{51, 52, 53, 54, 55}
	// 结算后的积分榜:冠亚军(1、2 号种子),再按名次排其余已定名次的队:3 号第 3、5 号第 4、4 号第 5。
	settled := func() []*match.TournamentSquadView {
		return []*match.TournamentSquadView{
			{SquadId: 51, SeedRank: 1, FinalRank: 1},
			{SquadId: 52, SeedRank: 2, FinalRank: 2},
			{SquadId: 53, SeedRank: 3, FinalRank: 3},
			{SquadId: 55, SeedRank: 5, FinalRank: 4},
			{SquadId: 54, SeedRank: 4, FinalRank: 5},
		}
	}
	if err := tournamentBracketSmokeStandingsError(settled(), bySeed, tournamentBracketSmokeWantRanks); err != nil {
		t.Fatalf("the expected standings were rejected: %v", err)
	}

	bad := map[string]func([]*match.TournamentSquadView) []*match.TournamentSquadView{
		"ordered by seed instead of rank": func(s []*match.TournamentSquadView) []*match.TournamentSquadView {
			s[3], s[4] = s[4], s[3]
			return s
		},
		"seed 4 and 5 ranks swapped": func(s []*match.TournamentSquadView) []*match.TournamentSquadView {
			s[3].FinalRank, s[4].FinalRank = 5, 4
			return s
		},
		"champion not ranked": func(s []*match.TournamentSquadView) []*match.TournamentSquadView {
			s[0].FinalRank = 0
			return s
		},
		"a squad is missing": func(s []*match.TournamentSquadView) []*match.TournamentSquadView { return s[:4] },
		"a foreign squad": func(s []*match.TournamentSquadView) []*match.TournamentSquadView {
			s[4].SquadId = 99
			return s
		},
	}
	for name, mutate := range bad {
		if err := tournamentBracketSmokeStandingsError(mutate(settled()), bySeed, tournamentBracketSmokeWantRanks); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// 预期名次与奖励档要对得上规则表的名次档:名次 3 有季军战时领季军档,4 领四强档,5 领八强档(tournament.Catalog.RewardForPlacement)。
func TestTournamentBracketSmokeExpectations(t *testing.T) {
	if len(tournamentBracketSmokeWantRanks) != tournamentBracketSmokeSquads || len(tournamentBracketSmokeWantTiers) != tournamentBracketSmokeSquads {
		t.Fatalf("%d ranks and %d tiers for %d squads", len(tournamentBracketSmokeWantRanks), len(tournamentBracketSmokeWantTiers), tournamentBracketSmokeSquads)
	}
	tierForRank := map[uint32]match.TournamentRewardTierKind{
		1: match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHAMPION,
		2: match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_RUNNER_UP,
		3: match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_THIRD_PLACE,
		4: match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_TOP4,
		5: match.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_TOP8,
	}
	for i, rank := range tournamentBracketSmokeWantRanks {
		if tournamentBracketSmokeWantTiers[i] != tierForRank[rank] {
			t.Errorf("seed %d: rank %d expects tier %s, want %s", i+1, rank, tournamentBracketSmokeWantTiers[i], tierForRank[rank])
		}
	}
}
