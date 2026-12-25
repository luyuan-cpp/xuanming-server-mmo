package logic

import (
	"context"
	"slices"

	"github.com/zeromicro/go-zero/core/logx"

	"match/internal/svc"
	matchpb "proto/match"
)

// readPlayerTeamsLimit 是一次最多查多少人的队伍。帮战总览一次问二十来人,开战只问几个人。
const readPlayerTeamsLimit = 64

// ReadPlayerTeams 给 guild 定帮战的参战名单用:一次读一批玩家各自在哪支队伍、谁是队长。只读,没有队伍的人不在结果里。
// 没读成一律用 reject 说明,不回空结果:空结果的意思是「这些人都没组队」。
func ReadPlayerTeams(ctx context.Context, s *svc.ServiceContext, in *matchpb.ReadPlayerTeamsRequest) (*matchpb.ReadPlayerTeamsResponse, error) {
	if !guildCallVerified(ctx, s, matchpb.MatchInternal_ReadPlayerTeams_FullMethodName, in) || s.Authority == nil {
		return &matchpb.ReadPlayerTeamsResponse{Reject: matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_INTERNAL}, nil
	}
	players := in.GetPlayerIds()
	if len(players) == 0 || len(players) > readPlayerTeamsLimit || slices.Contains(players, 0) {
		logx.WithContext(ctx).Errorf("[match] ReadPlayerTeams needs 1 to %d non-zero player ids, got %d", readPlayerTeamsLimit, len(players))
		return &matchpb.ReadPlayerTeamsResponse{Reject: matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_INVALID_ARGUMENT}, nil
	}
	teams, err := s.Authority.TeamsOfPlayers(ctx, players)
	if err != nil {
		logx.WithContext(ctx).Errorf("[match] ReadPlayerTeams failed: %v", err)
		return &matchpb.ReadPlayerTeamsResponse{Reject: matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_INTERNAL}, nil
	}
	return &matchpb.ReadPlayerTeamsResponse{Teams: teams}, nil
}
