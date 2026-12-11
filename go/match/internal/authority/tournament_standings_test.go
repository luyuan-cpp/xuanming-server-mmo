package authority

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	pb "proto/match"
)

// 积分榜分段排序(tournamentStandingsBand):已定冠亚军 → 还在对阵树里的队按种子 → 其余已定名次 → 没有名次的按海选积分。
func TestTournamentStandingsOrder(t *testing.T) {
	registered := uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED)
	eliminated := uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED)
	champion := uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_CHAMPION)
	squad := func(id uint64, state, seed, finalRank, points uint32) *pb.MatchTournamentSquadRecord {
		return &pb.MatchTournamentSquadRecord{SquadId: id, State: state, SeedRank: seed, FinalRank: finalRank, QualifierPoints: points}
	}
	cases := []struct {
		name   string
		squads []*pb.MatchTournamentSquadRecord
		want   []uint64
	}{
		{"海选期没有种子和名次:按海选积分", []*pb.MatchTournamentSquadRecord{
			squad(1, registered, 0, 0, 3), squad(2, registered, 0, 0, 9), squad(3, registered, 0, 0, 6),
		}, []uint64{2, 3, 1}},
		{"8 强打完首轮:还在打的队按种子排在已出局的前面,对阵树外和没打满场次的队在后", []*pb.MatchTournamentSquadRecord{
			squad(11, eliminated, 5, 5, 6), squad(12, registered, 4, 0, 6), squad(13, registered, 1, 0, 12),
			squad(14, eliminated, 9, 9, 3), squad(15, eliminated, 0, 0, 15), squad(16, registered, 2, 0, 9),
		}, []uint64{13, 16, 12, 11, 14, 15}},
		{"决赛先于季军战打完:冠亚军在前,季军战双方随后", []*pb.MatchTournamentSquadRecord{
			squad(21, registered, 3, 0, 6), squad(22, eliminated, 2, 2, 9), squad(23, champion, 1, 1, 12),
			squad(24, registered, 4, 0, 3), squad(25, eliminated, 5, 5, 0),
		}, []uint64{23, 22, 21, 24, 25}},
		{"季军战先打完:决赛双方在前", []*pb.MatchTournamentSquadRecord{
			squad(31, eliminated, 3, 3, 6), squad(32, registered, 2, 0, 9), squad(33, eliminated, 4, 4, 3),
			squad(34, registered, 1, 0, 12),
		}, []uint64{34, 32, 31, 33}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sort.Slice(tc.squads, func(i, j int) bool { return tournamentStandingsLess(tc.squads[i], tc.squads[j]) })
			got := make([]uint64, 0, len(tc.squads))
			for _, sq := range tc.squads {
				got = append(got, sq.SquadId)
			}
			require.Equal(t, tc.want, got)
		})
	}
}
