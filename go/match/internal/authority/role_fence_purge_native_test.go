package authority

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"match/internal/puzzle"
	pb "proto/match"
	rfpb "proto/role_fence"
	teampb "proto/team"
	"shared/rolefence"
	"shared/rolefence/fencetest"
	"shared/serviceauth"
)

const matchPurgeSecret = "fixture-only-coordinator-secret-0000"

// matchPurge 走真的 PurgeRemovedRole:鉴权、按版本合并墓碑、锁副本、清理,每批一个事务。
func matchPurge(t *testing.T, ctx context.Context, participant *rolefence.ParticipantServer, state *rfpb.RoleFenceState) {
	t.Helper()
	in := &rfpb.PurgeRemovedRoleRequest{State: state}
	require.NoError(t, serviceauth.Sign(rfpb.RoleFenceParticipant_PurgeRemovedRole_FullMethodName, in, rolefence.CoordinatorCaller, matchPurgeSecret, uint64(time.Now().UnixMilli())))
	out, err := participant.PurgeRemovedRole(ctx, in)
	require.NoError(t, err)
	require.False(t, out.GetRetry(), "清理应一次成功")
}

// requireMatchPurged:他一个人的终态行都没了,同一批表里别人的行、多人共有与按局记的行都还在,共有战报的引用数减到真实人数。
func requireMatchPurged(t *testing.T, s *Store, removed, other uint64) {
	t.Helper()
	for _, query := range []string{
		"SELECT COUNT(*) FROM match_rating WHERE player_id=?",
		"SELECT COUNT(*) FROM match_network_profile WHERE player_id=?",
		"SELECT COUNT(*) FROM match_spectator WHERE player_id=?",
		"SELECT COUNT(*) FROM match_join_intent WHERE player_id=? AND state IN (2,3)",
		"SELECT COUNT(*) FROM team_action_receipt WHERE actor_id=?",
		"SELECT COUNT(*) FROM match_player_battle_report WHERE player_id=?",
		"SELECT COUNT(*) FROM match_battle_script WHERE owner_player_id=?",
		"SELECT COUNT(*) FROM match_battle_script_loadout WHERE player_id=?",
		"SELECT COUNT(*) FROM match_ranked_player_prefs WHERE player_id=?",
		"SELECT COUNT(*) FROM match_ranked_player_season WHERE player_id=?",
		"SELECT COUNT(*) FROM match_ranked_reward WHERE player_id=?",
		"SELECT COUNT(*) FROM match_ranked_battle WHERE player_id=?",
		"SELECT COUNT(*) FROM match_ranked_rivalry WHERE player_id=?",
		"SELECT COUNT(*) FROM match_authority_ticket WHERE player_id=?",
		// 他下过、收到的战书都有双方账号,不分谁下的整行删;对方与别人之间的留着。
		"SELECT COUNT(*) FROM match_challenge_invitation WHERE challenger_player_id=?",
		"SELECT COUNT(*) FROM match_challenge_invitation WHERE target_player_id=?",
		"SELECT COUNT(*) FROM match_jianghu_duel_invitation WHERE challenger_captain_id=?",
		"SELECT COUNT(*) FROM match_jianghu_duel_invitation WHERE target_captain_id=?",
		"SELECT COUNT(*) FROM match_tournament_cheer WHERE player_id=?",
		"SELECT COUNT(*) FROM match_tournament_prediction WHERE player_id=?",
		"SELECT COUNT(*) FROM match_tournament_predictor WHERE player_id=?",
		"SELECT COUNT(*) FROM match_tournament_reward WHERE player_id=?",
		"SELECT COUNT(*) FROM match_tournament_invite WHERE invitee_player_id=?",
		// 共有的战绩留着,只清他的名字。
		"SELECT COUNT(*) FROM match_tournament_member WHERE player_id=? AND player_name<>''",
		"SELECT COUNT(*) FROM match_tournament_match WHERE mvp_player_id=? AND mvp_player_name<>''",
	} {
		require.Zero(t, countRows(t, s, query, removed), query)
		require.Equal(t, 1, countRows(t, s, query, other), "别人的行不动: %s", query)
	}
	var mirrorOppName string
	require.NoError(t, s.DB.QueryRowContext(context.Background(),
		"SELECT opponent_name FROM match_ranked_rivalry WHERE season_id=1 AND player_id=? AND opponent_id=?", other, removed).Scan(&mirrorOppName))
	require.Empty(t, mirrorOppName, "对手宿敌账本保留交手统计但清空已删角色昵称")
	var removedFeaturedName, otherFeaturedName string
	require.NoError(t, s.DB.QueryRowContext(context.Background(),
		"SELECT featured_player_name FROM match_ranked_featured_build WHERE season_id=1 AND build_key='101:3:1001'").Scan(&removedFeaturedName))
	require.Empty(t, removedFeaturedName, "问道名局汇总表匿名化已删角色昵称")
	require.NoError(t, s.DB.QueryRowContext(context.Background(),
		"SELECT featured_player_name FROM match_ranked_featured_build WHERE season_id=1 AND build_key='102:4:2002'").Scan(&otherFeaturedName))
	require.Equal(t, "在役名家", otherFeaturedName, "其他角色的问道名局昵称不动")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_season WHERE champion_player_id=? AND champion_name=''", removed), "他当过榜首的那一季清掉展示名")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_season WHERE champion_player_id=? AND champion_name='在役名家'", other))
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_member WHERE player_id=?", removed), "战队名册是全队共有的,行留着")
	var finalMvpName, championSummary string
	var championBlob []byte
	require.NoError(t, s.DB.QueryRowContext(context.Background(),
		"SELECT final_mvp_player_name,champion_member_summary,champion_members_blob FROM match_tournament_season WHERE season_id=1").Scan(&finalMvpName, &championSummary, &championBlob))
	roster := &pb.MatchTournamentChampionMembersBlob{}
	require.NoError(t, proto.Unmarshal(championBlob, roster))
	require.Empty(t, finalMvpName)
	require.Equal(t, "#11 / 在役名家", championSummary, "冠军名册只去掉他的名字")
	require.Len(t, roster.Members, 2)
	require.Empty(t, roster.Members[0].PlayerName)
	require.Equal(t, "在役名家", roster.Members[1].PlayerName)
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_spectator_intent WHERE player_id=? AND state=5", removed))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_role_occupancy WHERE player_id=?", removed), "到期的占用删掉")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_role_occupancy WHERE player_id=?", other))
	require.Equal(t, 1, countRows(t, s, "SELECT ref_count FROM match_battle_report WHERE battle_id=901"), "共有战报只减他那一份")
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_battle_report WHERE battle_id=902"), "只有他的战报正文随引用数归零删掉")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_rating_applied WHERE battle_id=901"), "按局记的入账幂等行保留")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE player_id=?", removed), "结算原件保留")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_battle_script_review WHERE owner_player_id=?", removed), "剧本审核流水按审计保留")
	fence, err := rolefence.Read(context.Background(), s.DB, removed)
	require.NoError(t, err)
	require.Empty(t, fence.Account, "副本已合并成墓碑")
}

// 删角收尾(docs/design/account-deletion.md §6.2)。没终结的意图不删,请求头跟着留;意图终结之后再清一次,请求头也删掉;
// 之后的调用没有可删的行,照样成功。
func TestPurgeTiDBRemovedRoleDeletesPersonalRowsAndReleasesReports(t *testing.T) {
	ctx, s := pendingStore(t)
	const removed, other = uint64(11), uint64(12)
	for _, player := range []uint64{removed, other} {
		insertPendingFixture(t, s, "match_rating", &pb.MatchRatingRecord{PlayerId: player, Mode: 3, RatingCenti: 150000})
		insertPendingFixture(t, s, "match_network_profile", &pb.MatchNetworkProfileRecord{PlayerId: player, ExpiresMs: 1})
		insertPendingFixture(t, s, "match_spectator", &pb.MatchSpectatorRecord{PlayerId: player, State: 5})
		insertPendingFixture(t, s, "match_join_intent", &pb.MatchJoinIntentRecord{PlayerId: player, RequestHigh: 1, RequestLow: 1, State: 2})
		insertPendingFixture(t, s, "team_action_receipt", &teampb.TeamActionReceiptRecord{ActorId: player, RequestHigh: 1, RequestLow: 1})
		insertPendingFixture(t, s, "match_player_battle_report", &pb.MatchPlayerBattleReportRecord{PlayerId: player, CreatedMs: 1, BattleId: 901})
		insertPendingFixture(t, s, "match_battle_script", &pb.MatchBattleScriptRecord{ScriptId: 800 + player, OwnerPlayerId: player, Revision: 1, ApprovedRevision: 1})
		insertPendingFixture(t, s, "match_battle_script_loadout", &pb.MatchBattleScriptLoadoutRecord{PlayerId: player, MatchMode: 1, Origin: 2, PlayerScriptId: 800 + player})
		insertPendingFixture(t, s, "match_ranked_player_prefs", &pb.MatchRankedPlayerPrefsRecord{PlayerId: player, CharacterPresetId: 101, PetPresetId: 203, RuleVersion: 2})
		insertPendingFixture(t, s, "match_ranked_player_season", &pb.MatchRankedPlayerSeasonRecord{SeasonId: 1, PlayerId: player, Qualified: true, RatingCenti: 162000})
		insertPendingFixture(t, s, "match_ranked_reward", &pb.MatchRankedRewardRecord{PlayerId: player, SeasonId: 1, RewardKind: 1, ItemCode: "s1_avatar_pattern"})
		insertPendingFixture(t, s, "match_ranked_battle", &pb.MatchRankedBattleRecord{BattleId: 901, PlayerId: player, SeasonId: 1, SettledAtMs: 100})
		insertPendingFixture(t, s, "match_authority_ticket", &pb.MatchAuthorityTicketRecord{PlayerId: player, Ticket: "finished", State: 4, OwnerAccount: "seller"})
	}
	for i, pair := range [][2]uint64{{removed, other}, {other, removed}, {other, 13}, {13, other}} {
		insertPendingFixture(t, s, "match_challenge_invitation", &pb.MatchChallengeInvitationRecord{ChallengeId: 951 + uint64(i), ChallengerPlayerId: pair[0], TargetPlayerId: pair[1], State: challengeDeclined})
		insertPendingFixture(t, s, "match_jianghu_duel_invitation", &pb.MatchJianghuDuelInvitationRecord{DuelInviteId: 951 + uint64(i), ChallengerCaptainId: pair[0], TargetCaptainId: pair[1],
			State: uint32(pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_MATCHED)})
	}
	// 群仙问道赛:两人同在冠军队,他是总决赛 MVP。
	members := []*pb.MatchTournamentMemberRecord{
		{SeasonId: 1, PlayerId: removed, SquadId: 501, PlayerName: "注销角色"},
		{SeasonId: 1, PlayerId: other, SquadId: 501, PlayerName: "在役名家"},
	}
	championBlob, err := proto.Marshal(&pb.MatchTournamentChampionMembersBlob{Members: members})
	require.NoError(t, err)
	insertPendingFixture(t, s, "match_tournament_season", &pb.MatchTournamentSeasonRecord{SeasonId: 1, SeasonKey: "t1", ChampionSquadId: 501,
		ChampionMemberSummary: championMemberSummary(members), ChampionMembersBlob: championBlob, FinalMvpPlayerId: removed, FinalMvpPlayerName: "注销角色"})
	for i, member := range members {
		insertPendingFixture(t, s, "match_tournament_member", member)
		insertPendingFixture(t, s, "match_tournament_match", &pb.MatchTournamentMatchRecord{MatchId: 601 + uint64(i), SeasonId: 1, SquadAId: 501, MvpPlayerId: member.PlayerId, MvpPlayerName: member.PlayerName})
		insertPendingFixture(t, s, "match_tournament_cheer", &pb.MatchTournamentCheerRecord{SeasonId: 1, PlayerId: member.PlayerId, SquadId: 501})
		insertPendingFixture(t, s, "match_tournament_prediction", &pb.MatchTournamentPredictionRecord{SeasonId: 1, PlayerId: member.PlayerId, MatchId: 601, PlayerName: member.PlayerName})
		insertPendingFixture(t, s, "match_tournament_predictor", &pb.MatchTournamentPredictorRecord{SeasonId: 1, PlayerId: member.PlayerId, PlayerName: member.PlayerName})
		insertPendingFixture(t, s, "match_tournament_reward", &pb.MatchTournamentRewardRecord{SeasonId: 1, PlayerId: member.PlayerId, TierKind: 1, RewardId: 701 + uint64(i)})
		insertPendingFixture(t, s, "match_tournament_invite", &pb.MatchTournamentInviteRecord{SquadId: 502, InviteePlayerId: member.PlayerId, SeasonId: 1})
	}
	insertPendingFixture(t, s, "match_ranked_season", &pb.MatchRankedSeasonRecord{SeasonId: 1, SeasonKey: "s1", State: 1, ChampionPlayerId: removed, ChampionName: "注销角色"})
	insertPendingFixture(t, s, "match_ranked_season", &pb.MatchRankedSeasonRecord{SeasonId: 2, SeasonKey: "s2", State: 1, ChampionPlayerId: other, ChampionName: "在役名家"})
	insertPendingFixture(t, s, "match_ranked_rivalry", &pb.MatchRankedRivalryRecord{SeasonId: 1, PlayerId: removed, OpponentId: other, OpponentName: "在役名家", Wins: 1, Losses: 2})
	insertPendingFixture(t, s, "match_ranked_rivalry", &pb.MatchRankedRivalryRecord{SeasonId: 1, PlayerId: other, OpponentId: removed, OpponentName: "注销角色", Wins: 2, Losses: 1})
	fbHigh1, fbLow1 := featuredBuildKeyHash("101:3:1001")
	fbHigh2, fbLow2 := featuredBuildKeyHash("102:4:2002")
	insertPendingFixture(t, s, "match_ranked_featured_build", &pb.MatchRankedFeaturedBuildRecord{SeasonId: 1, BuildKeyHigh: fbHigh1, BuildKeyLow: fbLow1, BuildKey: "101:3:1001", FeaturedBattleId: 901, FeaturedPlayerId: removed, FeaturedPlayerName: "注销角色", Appearances: 4, Wins: 3})
	insertPendingFixture(t, s, "match_ranked_featured_build", &pb.MatchRankedFeaturedBuildRecord{SeasonId: 1, BuildKeyHigh: fbHigh2, BuildKeyLow: fbLow2, BuildKey: "102:4:2002", FeaturedBattleId: 903, FeaturedPlayerId: other, FeaturedPlayerName: "在役名家", Appearances: 5, Wins: 4})
	// 他有两份剧本;一份审过,审核流水留着。
	insertPendingFixture(t, s, "match_battle_script", &pb.MatchBattleScriptRecord{ScriptId: 850, OwnerPlayerId: removed, Revision: 2})
	insertPendingFixture(t, s, "match_battle_script_review", &pb.MatchBattleScriptReviewRecord{ScriptId: 800 + removed, Revision: 1, OwnerPlayerId: removed, Approved: true, Reviewer: "gm"})
	insertPendingFixture(t, s, "match_rating", &pb.MatchRatingRecord{PlayerId: removed, Mode: 4, RatingCenti: 150000})
	insertPendingFixture(t, s, "match_join_intent", &pb.MatchJoinIntentRecord{PlayerId: removed, RequestHigh: 2, RequestLow: 2, State: 3, Cancelled: true})
	insertPendingFixture(t, s, "match_join_intent", &pb.MatchJoinIntentRecord{PlayerId: removed, RequestHigh: 3, RequestLow: 3, State: 1})
	insertPendingFixture(t, s, "match_spectator_intent", &pb.MatchSpectatorIntentRecord{PlayerId: removed, RequestHigh: 1, RequestLow: 1, State: 5})
	insertPendingFixture(t, s, "match_spectator_intent", &pb.MatchSpectatorIntentRecord{PlayerId: removed, RequestHigh: 2, RequestLow: 2, State: 1})
	insertPendingFixture(t, s, "match_spectator_head", &pb.MatchSpectatorHeadRecord{PlayerId: removed, OperationId: "head"})
	insertPendingFixture(t, s, "match_role_occupancy", &pb.MatchRoleOccupancyRecord{PlayerId: removed, OwnerKind: 1, OwnerId: 71, ExpiresMs: 1})
	insertPendingFixture(t, s, "match_role_occupancy", &pb.MatchRoleOccupancyRecord{PlayerId: other, OwnerKind: 1, OwnerId: 71, ExpiresMs: ^uint64(0)})
	// 战报正文:901 两人共有,902 只有他。
	insertPendingFixture(t, s, "match_player_battle_report", &pb.MatchPlayerBattleReportRecord{PlayerId: removed, CreatedMs: 2, BattleId: 902})
	insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: 901, RefCount: 2})
	insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: 902, RefCount: 1})
	insertPendingFixture(t, s, "match_rating_applied", &pb.MatchRatingAppliedRecord{BattleId: 901})
	insertPendingFixture(t, s, "match_battle_settlement_source", &pb.MatchBattleSettlementSourceRecord{BattleId: 901, PlayerId: removed})
	fencetest.Seed(t, ctx, s.DB, removed, "seller", 7)
	participant, err := rolefence.NewParticipantServer(s.DB, RoleFencePending, RoleFencePurge, matchPurgeSecret)
	require.NoError(t, err)
	tombstone := &rfpb.RoleFenceState{PlayerId: removed, OwnerRevision: 8, Version: 2, HomeZone: 1}

	matchPurge(t, ctx, participant, tombstone)
	requireMatchPurged(t, s, removed, other)
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_join_intent WHERE player_id=? AND state=1", removed), "没终结的入队意图不删")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_spectator_intent WHERE player_id=? AND state=1", removed), "没终结的观战意图不删")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_spectator_head WHERE player_id=?", removed), "还有没终结的意图,请求头留着")

	_, err = s.DB.ExecContext(ctx, "UPDATE match_spectator_intent SET state=5 WHERE player_id=?", removed)
	require.NoError(t, err)
	for round := 0; round < 2; round++ {
		matchPurge(t, ctx, participant, tombstone)
		requireMatchPurged(t, s, removed, other)
		require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_spectator_intent WHERE player_id=?", removed))
		require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_spectator_head WHERE player_id=?", removed), "意图全终结之后请求头一起删")
	}
}

// 删角收尾清他的天墉生死状恩怨录(docs/design/account-deletion.md §6.2,2026-11-30):他自己的宿敌行与交手摘要整删;
// 别人恩怨录里指向他的镜像行只清名字,胜负与交手摘要照留 —— 包括他自己那边已经裁掉、对方还留着的那一行
// (按 peer_player_id 索引找,不靠他自己的宿敌行回查);按局记的入账闸门保留;别人之间的恩怨不动。再清一次没有可清的,照样成功。
func TestPurgeTiDBRemovedRoleDeletesGrudgesAndClearsHisNameInOtherLists(t *testing.T) {
	ctx, s := pendingStore(t)
	const removed, rival, trimmedRival, bystander = uint64(21), uint64(22), uint64(23), uint64(24)
	// 他自己的恩怨录只剩 rival 一位:trimmedRival 已被他按「最近 50 位」裁掉,对方那边还留着他。
	insertPendingFixture(t, s, "match_grudge_relation", &pb.MatchGrudgeRelationRecord{PlayerId: removed, OwnerRevision: 7, PeerPlayerId: rival, PeerName: "在役名家", Wins: 1, LastBattleMs: 300})
	insertPendingFixture(t, s, "match_grudge_log", &pb.MatchGrudgeLogRecord{PlayerId: removed, OwnerRevision: 7, PeerPlayerId: rival, BattleId: 931, OutcomeForSelf: 1, TotalRounds: 5, FinishedMs: 300})
	insertPendingFixture(t, s, "match_grudge_relation", &pb.MatchGrudgeRelationRecord{PlayerId: rival, OwnerRevision: 3, PeerPlayerId: removed, PeerName: "注销角色", Losses: 1, LastBattleMs: 300})
	insertPendingFixture(t, s, "match_grudge_log", &pb.MatchGrudgeLogRecord{PlayerId: rival, OwnerRevision: 3, PeerPlayerId: removed, BattleId: 931, OutcomeForSelf: 2, TotalRounds: 5, FinishedMs: 300})
	insertPendingFixture(t, s, "match_grudge_relation", &pb.MatchGrudgeRelationRecord{PlayerId: trimmedRival, OwnerRevision: 1, PeerPlayerId: removed, PeerName: "注销角色", Wins: 2, LastBattleMs: 100})
	insertPendingFixture(t, s, "match_grudge_relation", &pb.MatchGrudgeRelationRecord{PlayerId: rival, OwnerRevision: 3, PeerPlayerId: bystander, PeerName: "路人甲", Draws: 1, LastBattleMs: 200})
	insertPendingFixture(t, s, "match_grudge_applied", &pb.MatchGrudgeAppliedRecord{BattleId: 931, AppliedMs: 300})
	// 生死状冷却:他发起的(同目标冷却行与每日计数行)随他删;对方对他的冷却行是对方的数据,只有 id 与时刻,不动。
	insertPendingFixture(t, s, "match_jianghu_duel_cooldown", &pb.MatchJianghuDuelCooldownRecord{ChallengerPlayerId: removed, TargetPlayerId: rival, CooldownUntilMs: 900})
	insertPendingFixture(t, s, "match_jianghu_duel_cooldown", &pb.MatchJianghuDuelCooldownRecord{ChallengerPlayerId: removed, DayKey: 20261130, DailyUnmatchedCount: 2})
	insertPendingFixture(t, s, "match_jianghu_duel_cooldown", &pb.MatchJianghuDuelCooldownRecord{ChallengerPlayerId: rival, TargetPlayerId: removed, CooldownUntilMs: 900})
	fencetest.Seed(t, ctx, s.DB, removed, "seller", 7)
	participant, err := rolefence.NewParticipantServer(s.DB, RoleFencePending, RoleFencePurge, matchPurgeSecret)
	require.NoError(t, err)
	tombstone := &rfpb.RoleFenceState{PlayerId: removed, OwnerRevision: 8, Version: 2, HomeZone: 1}

	for round := 0; round < 2; round++ {
		matchPurge(t, ctx, participant, tombstone)
		require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_grudge_relation WHERE player_id=?", removed), "他自己的宿敌行整删")
		require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_grudge_log WHERE player_id=?", removed), "他自己的交手摘要整删")
		for _, mirror := range []struct {
			owner, revision uint64
			wins, losses    uint32
		}{{owner: rival, revision: 3, losses: 1}, {owner: trimmedRival, revision: 1, wins: 2}} {
			var name string
			var wins, losses uint32
			require.NoError(t, s.DB.QueryRowContext(ctx,
				"SELECT peer_name,wins,losses FROM match_grudge_relation WHERE player_id=? AND owner_revision=? AND peer_player_id=?",
				mirror.owner, mirror.revision, removed).Scan(&name, &wins, &losses), "镜像行留着: owner=%d", mirror.owner)
			require.Empty(t, name, "对方恩怨录里他的名字清空: owner=%d", mirror.owner)
			require.Equal(t, mirror.wins, wins, "对方的胜负照留: owner=%d", mirror.owner)
			require.Equal(t, mirror.losses, losses, "对方的胜负照留: owner=%d", mirror.owner)
		}
		require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_grudge_log WHERE player_id=? AND peer_player_id=?", rival, removed),
			"对方的交手摘要照留(只有他的 player_id,没有名字)")
		var bystanderName string
		require.NoError(t, s.DB.QueryRowContext(ctx,
			"SELECT peer_name FROM match_grudge_relation WHERE player_id=? AND owner_revision=3 AND peer_player_id=?", rival, bystander).Scan(&bystanderName))
		require.Equal(t, "路人甲", bystanderName, "别人之间的恩怨不动")
		require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_grudge_applied WHERE battle_id=931"), "按局记的入账闸门保留")
		require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_cooldown WHERE challenger_player_id=?", removed), "他发起的冷却与每日计数整删")
		require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_cooldown WHERE challenger_player_id=? AND target_player_id=?", rival, removed),
			"对方对他的冷却行不动")
	}
}

// 打得久的角色行数超过一批,分几批清完(rolefence.PurgeFunc),一次调用全没了:共有战报的引用数各减一次,宿敌与恩怨里别人的那一行只清他的名字,
// 他出的热门残局连同别人的闯关记录一起删。第一批提交之后就停下也是完整的:删掉的战报列表行,正文的引用数已经减了。
func TestPurgeTiDBRemovedRoleWorksInBatches(t *testing.T) {
	ctx, s := pendingStore(t)
	const removed, other, peer, puzzleReport = uint64(31), uint64(32), uint64(5000), uint64(95000)
	const reports, mirrors, manyRows = rolefence.PurgeBatchStatements/3 + 1, rolefence.PurgeBatchStatements + 1, rolefence.PurgeBatchRows + 1
	fencetest.InsertRows(t, ctx, s.DB, "match_battle_report", "battle_id,ref_count", reports, func(i uint64) []any { return []any{90000 + i, 2} })
	fencetest.InsertRows(t, ctx, s.DB, "match_player_battle_report", "player_id,created_ms,battle_id", reports, func(i uint64) []any { return []any{removed, 1 + i, 90000 + i} })
	for season, rivals := range map[uint32]int{1: manyRows, 2: 1} {
		insertPendingFixture(t, s, "match_ranked_player_season", &pb.MatchRankedPlayerSeasonRecord{SeasonId: season, PlayerId: removed})
		fencetest.InsertRows(t, ctx, s.DB, "match_ranked_rivalry", "season_id,player_id,opponent_id,opponent_name,wins", rivals, func(i uint64) []any { return []any{season, removed, peer + i, "对手", 1} })
		fencetest.InsertRows(t, ctx, s.DB, "match_ranked_rivalry", "season_id,player_id,opponent_id,opponent_name,wins", rivals, func(i uint64) []any { return []any{season, peer + i, removed, "注销角色", 1} })
	}
	insertPendingFixture(t, s, "match_ranked_rivalry", &pb.MatchRankedRivalryRecord{SeasonId: 1, PlayerId: peer, OpponentId: other, OpponentName: "路人甲", Wins: 1})
	fencetest.InsertRows(t, ctx, s.DB, "match_ranked_battle", "battle_id,player_id,season_id", manyRows, func(i uint64) []any { return []any{90000 + i, removed, 1} })
	fencetest.InsertRows(t, ctx, s.DB, "match_grudge_relation", "player_id,owner_revision,peer_player_id,peer_name,wins", mirrors, func(i uint64) []any { return []any{peer + i, 1, removed, "注销角色", 1} })
	insertPendingFixture(t, s, "match_tactical_puzzle", &pb.MatchTacticalPuzzleRecord{PuzzleId: 71, AuthorPlayerId: removed, State: puzzle.StatePublished, VerifiedBattleId: puzzleReport})
	insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: puzzleReport, RefCount: 1})
	fencetest.InsertRows(t, ctx, s.DB, "match_tactical_puzzle_clear", "puzzle_id,player_id,attempts", manyRows, func(i uint64) []any { return []any{71, peer + i, 1} })
	fencetest.InsertRows(t, ctx, s.DB, "match_tactical_puzzle_clear", "puzzle_id,player_id,attempts", 2, func(i uint64) []any { return []any{72, removed + i, 1} })
	fencetest.Seed(t, ctx, s.DB, removed, "seller", 7)

	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	more, err := RoleFencePurge(ctx, tx, removed)
	require.NoError(t, err)
	require.True(t, more, "战报超过一批,还有剩")
	require.NoError(t, tx.Commit())
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_player_battle_report WHERE player_id=?", removed))
	require.Equal(t, reports-1, countRows(t, s, "SELECT COUNT(*) FROM match_battle_report WHERE battle_id<? AND ref_count=1", puzzleReport))
	require.Equal(t, manyRows+1, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_rivalry WHERE player_id=?", removed), "一批只清一张表")

	participant, err := rolefence.NewParticipantServer(s.DB, RoleFencePending, RoleFencePurge, matchPurgeSecret)
	require.NoError(t, err)
	matchPurge(t, ctx, participant, &rfpb.RoleFenceState{PlayerId: removed, OwnerRevision: 8, Version: 2, HomeZone: 1})
	for _, query := range []string{
		"SELECT COUNT(*) FROM match_player_battle_report WHERE player_id=?",
		"SELECT COUNT(*) FROM match_ranked_player_season WHERE player_id=?",
		"SELECT COUNT(*) FROM match_ranked_rivalry WHERE player_id=?",
		"SELECT COUNT(*) FROM match_ranked_rivalry WHERE opponent_id=? AND opponent_name<>''",
		"SELECT COUNT(*) FROM match_ranked_battle WHERE player_id=?",
		"SELECT COUNT(*) FROM match_grudge_relation WHERE peer_player_id=? AND peer_name<>''",
		"SELECT COUNT(*) FROM match_tactical_puzzle WHERE author_player_id=?",
		"SELECT COUNT(*) FROM match_tactical_puzzle_clear WHERE puzzle_id=71 OR player_id=?",
	} {
		require.Zero(t, countRows(t, s, query, removed), query)
	}
	require.Equal(t, reports, countRows(t, s, "SELECT COUNT(*) FROM match_battle_report WHERE battle_id<? AND ref_count=1", puzzleReport), "共有战报只减他那一份")
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_battle_report WHERE battle_id=?", puzzleReport), "残局的标准解录像随引用数归零删掉")
	require.Equal(t, manyRows+1, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_rivalry WHERE opponent_id=? AND wins=1", removed), "对手的胜负照留")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_rivalry WHERE opponent_name='路人甲'"), "别人之间的宿敌不动")
	require.Equal(t, mirrors, countRows(t, s, "SELECT COUNT(*) FROM match_grudge_relation WHERE peer_player_id=? AND wins=1", removed), "对方的恩怨照留")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_tactical_puzzle_clear WHERE puzzle_id=72 AND player_id=?", other), "别的残局上别人的记录不动")
}

// 「以弱胜强」的两张榜和战报分享帖:解法录是单人局,他的名次整行删,录像没人再要就删掉;论剑神局是双方共有的,只清名字,行和录像留到换季;
// 他签发的分享帖整删。试炼志有多少关就要清多少关。别人的名次、分享帖和共有的录像不动。
func TestPurgeTiDBRemovedRoleLeavesUnderdogBoards(t *testing.T) {
	ctx, s := pendingStore(t)
	const removed, other, entries, ranked = uint64(61), uint64(62), 42, uint64(97000)
	for player, name := range map[uint64]string{removed: "注销角色", other: "在役名家"} {
		// 他们的列表早被后来的局挤掉了,录像只剩榜在引用。
		fencetest.InsertRows(t, ctx, s.DB, "match_battle_report", "battle_id,ref_count", entries, func(i uint64) []any { return []any{player*1000 + i, 1} })
		fencetest.InsertRows(t, ctx, s.DB, "match_trial_underdog_solution", "journal_entry_id,player_id,player_name,battle_id", entries, func(i uint64) []any { return []any{1 + i, player, name, player*1000 + i} })
		card, err := proto.Marshal(&pb.BattleShareCardView{BattleId: ranked, OwnerName: name, HasReplay: true})
		require.NoError(t, err)
		insertPendingFixture(t, s, "match_shared_battle_report", &pb.MatchSharedBattleReportRecord{ShareId: 800 + player, OwnerPlayerId: player, BattleId: ranked, ExpiresMs: 1, CardView: card})
		insertPendingFixture(t, s, "match_ranked_underdog_battle", &pb.MatchRankedUnderdogBattleRecord{SeasonId: 1, BattleId: ranked + player, WinnerPlayerId: player, WinnerPlayerName: name})
	}
	insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: ranked, RefCount: 2})           // 两张分享帖
	insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: ranked + removed, RefCount: 1}) // 神局榜
	fencetest.Seed(t, ctx, s.DB, removed, "seller", 7)

	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	more, err := RoleFencePurge(ctx, tx, removed)
	require.NoError(t, err)
	require.True(t, more, "放掉录像引用就先提交,不锁着正文行再去等别的表")
	require.NoError(t, tx.Commit())

	participant, err := rolefence.NewParticipantServer(s.DB, RoleFencePending, RoleFencePurge, matchPurgeSecret)
	require.NoError(t, err)
	for round := 0; round < 2; round++ { // 再收一次没有可清的,照样成功
		matchPurge(t, ctx, participant, &rfpb.RoleFenceState{PlayerId: removed, OwnerRevision: 8, Version: 2, HomeZone: 1})
		for player, left := range map[uint64]int{removed: 0, other: 1} {
			require.Equal(t, left*entries, countRows(t, s, "SELECT COUNT(*) FROM match_trial_underdog_solution WHERE player_id=?", player), "player %d", player)
			require.Equal(t, left*entries, countRows(t, s, "SELECT COUNT(*) FROM match_battle_report WHERE battle_id>=? AND battle_id<?", player*1000, player*1000+entries), "player %d", player)
			require.Equal(t, left, countRows(t, s, "SELECT COUNT(*) FROM match_shared_battle_report WHERE owner_player_id=?", player), "player %d", player)
			require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_underdog_battle WHERE winner_player_id=? AND (winner_player_name<>'')=?", player, left), "player %d", player)
		}
		requireReportRefs(t, s, map[uint64]int{ranked: 1, ranked + removed: 1})
	}
}

// 每季都参加问道赛的角色,在队的赛季超过一批:从旧到新分批清名字,第二批里夺冠的那一季,冠军名册也去掉他。
// 当前这一季入队时没查到他的名字,按名字挑不中,已报名的队照样要把队长交出去。
// 助威、竞猜、竞猜榜一条语句删全部赛季的;一条清不完的(竞猜、对局 MVP)提交之后接着清。别人的行不动。
func TestPurgeTiDBRemovedRoleClearsTournamentSeasonsInBatches(t *testing.T) {
	ctx, s := pendingStore(t)
	const removed, other, squad = uint64(51), uint64(52), uint64(7000)
	const batch, manyRows = rolefence.PurgeBatchStatements / 6, rolefence.PurgeBatchRows + 1
	const champion, current = batch + 1, batch + 3
	fencetest.InsertRows(t, ctx, s.DB, "match_tournament_season", "season_id", current, func(i uint64) []any { return []any{1 + i} })
	for player, name := range map[uint64]string{removed: "注销角色", other: "在役名家"} {
		// 往季的队都打完了,收尾不用它们的战队行,不造。
		fencetest.InsertRows(t, ctx, s.DB, "match_tournament_member", "season_id,player_id,squad_id,player_name", current-1, func(i uint64) []any { return []any{1 + i, player, 1 + i, name} })
		fencetest.InsertRows(t, ctx, s.DB, "match_tournament_cheer", "season_id,player_id,squad_id", current, func(i uint64) []any { return []any{1 + i, player, 1 + i} })
		fencetest.InsertRows(t, ctx, s.DB, "match_tournament_predictor", "season_id,player_id,player_name", current, func(i uint64) []any { return []any{1 + i, player, name} })
		fencetest.InsertRows(t, ctx, s.DB, "match_tournament_prediction", "season_id,player_id,match_id,player_name", manyRows, func(i uint64) []any { return []any{1 + i%current, player, 1 + i, name} })
		fencetest.InsertRows(t, ctx, s.DB, "match_tournament_match", "match_id,season_id,mvp_player_id,mvp_player_name", manyRows, func(i uint64) []any { return []any{player*10000 + i, 1 + i%current, player, name} })
	}
	roster, err := proto.Marshal(&pb.MatchTournamentChampionMembersBlob{Members: []*pb.MatchTournamentMemberRecord{{PlayerId: removed, PlayerName: "注销角色"}, {PlayerId: other, PlayerName: "在役名家"}}})
	require.NoError(t, err)
	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_season SET champion_members_blob=?,final_mvp_player_id=?,final_mvp_player_name='注销角色' WHERE season_id=?", roster, removed, champion)
	require.NoError(t, err)
	insertPendingFixture(t, s, "match_tournament_squad", &pb.MatchTournamentSquadRecord{SquadId: squad, SeasonId: current, NameNorm: "当季队", CaptainPlayerId: removed, MemberCount: 2,
		State: uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED)})
	insertPendingFixture(t, s, "match_tournament_member", &pb.MatchTournamentMemberRecord{SeasonId: current, PlayerId: removed, SquadId: squad, StarterSlot: 1})
	insertPendingFixture(t, s, "match_tournament_member", &pb.MatchTournamentMemberRecord{SeasonId: current, PlayerId: other, SquadId: squad, StarterSlot: 2, PlayerName: "在役名家"})
	fencetest.Seed(t, ctx, s.DB, removed, "seller", 7)

	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	start := time.Now()
	more, err := RoleFencePurge(ctx, tx, removed)
	require.NoError(t, err)
	require.True(t, more, "在队的赛季超过一批,还有剩")
	require.NoError(t, tx.Commit())
	t.Logf("one batch of %d tournament seasons took %s", batch, time.Since(start))
	require.Equal(t, 2, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_member WHERE player_id=? AND player_name<>''", removed))
	require.Equal(t, champion, countRows(t, s, "SELECT MIN(season_id) FROM match_tournament_member WHERE player_id=? AND player_name<>''", removed), "从旧到新清")
	require.Equal(t, manyRows, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_prediction WHERE player_id=?", removed), "一批只清一张表")
	// 清过的那一季,决赛这时才落定:MVP 的名字抄自对局行,对局行还没清到,旧名字又写进了赛季行。
	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_season SET final_mvp_player_id=?,final_mvp_player_name='注销角色' WHERE season_id=1", removed)
	require.NoError(t, err)

	participant, err := rolefence.NewParticipantServer(s.DB, RoleFencePending, RoleFencePurge, matchPurgeSecret)
	require.NoError(t, err)
	start = time.Now()
	matchPurge(t, ctx, participant, &rfpb.RoleFenceState{PlayerId: removed, OwnerRevision: 8, Version: 2, HomeZone: 1})
	t.Logf("the remaining batches took %s", time.Since(start))
	for query, kept := range map[string]int{
		"SELECT COUNT(*) FROM match_tournament_member WHERE player_id=? AND player_name<>''":        current,
		"SELECT COUNT(*) FROM match_tournament_cheer WHERE player_id=?":                             current,
		"SELECT COUNT(*) FROM match_tournament_predictor WHERE player_id=?":                         current,
		"SELECT COUNT(*) FROM match_tournament_prediction WHERE player_id=?":                        manyRows,
		"SELECT COUNT(*) FROM match_tournament_match WHERE mvp_player_id=? AND mvp_player_name<>''": manyRows,
	} {
		require.Zero(t, countRows(t, s, query, removed), query)
		require.Equal(t, kept, countRows(t, s, query, other), "别人的行不动: %s", query)
	}
	require.Equal(t, current, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_member WHERE player_id=?", removed), "名册是全队共有的,行留着")
	require.Equal(t, 2, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_season WHERE final_mvp_player_id=? AND final_mvp_player_name=''", removed), "他当过总决赛 MVP 的两季都清掉展示名")
	var summary string
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT champion_member_summary FROM match_tournament_season WHERE season_id=?", champion).Scan(&summary))
	require.Equal(t, "#51 / 在役名家", summary, "冠军名册只去掉他的名字")
	require.Equal(t, int(other), countRows(t, s, "SELECT captain_player_id FROM match_tournament_squad WHERE squad_id=?", squad), "已报名的队把队长交给队友")
}

// 他在各季的行按主键一季一次点查(playerSeasonRows)。主键或条件改得用不上了,数据库就先读出全服的行再挑他的,
// 一轮 2 秒做不完,账号注销不掉。认法:执行计划里还剩「按玩家号过滤」这一步,就是没按主键定位。
func TestPurgeTiDBFindsSeasonRowsByPrimaryKey(t *testing.T) {
	ctx, s := pendingStore(t)
	plan := func(query string, args ...any) (text string) {
		rows, err := s.DB.QueryContext(ctx, "EXPLAIN "+query, args...)
		require.NoError(t, err, query)
		defer rows.Close()
		for rows.Next() {
			var id, estRows, task, object, info string
			require.NoError(t, rows.Scan(&id, &estRows, &task, &object, &info), query)
			text += id + " | " + object + " | " + info + "\n"
		}
		require.NoError(t, rows.Err(), query)
		return text
	}
	const filter = "player_id, 51"
	require.Contains(t, plan("SELECT * FROM match_tournament_member WHERE player_id=51"), filter, "对照:这张表没有按玩家的索引,只能逐行过滤")
	his, args := playerSeasonRows(51, []uint64{1, 2, 3})
	for _, query := range []string{
		"SELECT season_id FROM match_tournament_member WHERE " + his + " AND player_name<>'' ORDER BY season_id LIMIT 33",
		"DELETE FROM match_tournament_cheer WHERE " + his + " LIMIT 500",
		"DELETE FROM match_tournament_prediction WHERE " + his + " LIMIT 500",
		"DELETE FROM match_tournament_predictor WHERE " + his + " LIMIT 500",
		"SELECT season_id,opponent_id FROM match_ranked_rivalry WHERE " + his + " ORDER BY season_id,opponent_id LIMIT 500",
	} {
		require.NotContains(t, plan(query, args...), filter, query)
	}

	// 宿敌行还有一种写法:一条语句带许多行的完整主键。论剑入账和成局这样读,收尾这样清名字、删行。用不上主键的话,每入一局账都要扫一遍全服的宿敌。
	require.Contains(t, plan("SELECT * FROM match_ranked_rivalry WHERE (player_id,opponent_id) IN("+sqlRows(2, 2)+")", 51, 52, 52, 51), filter, "对照:没给赛季就用不上主键")
	keys := " WHERE (season_id,player_id,opponent_id) IN(" + sqlRows(2, 3) + ")"
	for _, query := range []string{
		"SELECT " + rivalryColumns + " FROM match_ranked_rivalry" + keys,
		"UPDATE match_ranked_rivalry SET opponent_name=''" + keys,
		"DELETE FROM match_ranked_rivalry" + keys,
	} {
		require.NotContains(t, plan(query, 1, 51, 52, 1, 52, 51), filter, query)
	}
}

// 作者删热门残局:闯关记录超过一批时分几个事务删完,残局、记录和标准解录像的引用一起没,别的残局不动。
// 中途断开不留只剩一半记录的公开残局:没删完的先退回草稿,作者再点一次接着删。
func TestPurgeTiDBAuthorDeletesPopularPuzzleInBatches(t *testing.T) {
	ctx, s := pendingStore(t)
	const author, puzzleReport = uint64(41), uint64(95000)
	fencetest.Seed(t, ctx, s.DB, author, "author", 7)
	actor := nativeRoleActor(t, ctx, author, "author", 7)
	insertPendingFixture(t, s, "match_tactical_puzzle", &pb.MatchTacticalPuzzleRecord{PuzzleId: 71, AuthorPlayerId: author, State: puzzle.StatePublished, VerifiedBattleId: puzzleReport})
	insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: puzzleReport, RefCount: 1})
	fencetest.InsertRows(t, ctx, s.DB, "match_tactical_puzzle_clear", "puzzle_id,player_id,attempts", rolefence.PurgeBatchRows+1, func(i uint64) []any { return []any{71, 5000 + i, 1} })
	fencetest.InsertRows(t, ctx, s.DB, "match_tactical_puzzle_clear", "puzzle_id,player_id,attempts", 1, func(uint64) []any { return []any{72, 5000, 1} })

	more, err := s.deleteTacticalPuzzleBatch(actor, author, 71)
	require.NoError(t, err)
	require.True(t, more, "记录超过一批,还有剩")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_tactical_puzzle_clear WHERE puzzle_id=71"))
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_tactical_puzzle WHERE puzzle_id=71 AND state=?", puzzle.StateDraft), "没删完先退回草稿")
	require.Equal(t, 1, countRows(t, s, "SELECT ref_count FROM match_battle_report WHERE battle_id=?", puzzleReport), "残局行还在,引用就还在")

	require.NoError(t, s.DeleteTacticalPuzzle(actor, author, 71))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_tactical_puzzle_clear WHERE puzzle_id=71"))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_tactical_puzzle WHERE puzzle_id=71"))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_battle_report WHERE battle_id=?", puzzleReport))
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_tactical_puzzle_clear WHERE puzzle_id=72"), "别的残局不动")
	require.ErrorIs(t, s.DeleteTacticalPuzzle(actor, author, 71), ErrPuzzleNotFound)
}
