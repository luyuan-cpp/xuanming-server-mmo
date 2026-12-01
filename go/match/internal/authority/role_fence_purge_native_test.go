package authority

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	pb "proto/match"
	rfpb "proto/role_fence"
	teampb "proto/team"
	"shared/rolefence"
	"shared/rolefence/fencetest"
	"shared/serviceauth"
)

const matchPurgeSecret = "fixture-only-coordinator-secret-0000"

// matchPurge 走真的 PurgeRemovedRole:鉴权、按版本合并墓碑、锁副本、清理,同一个事务。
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
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_spectator_intent WHERE player_id=? AND state=5", removed))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_role_occupancy WHERE player_id=?", removed), "到期的占用删掉")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_role_occupancy WHERE player_id=?", other))
	require.Equal(t, 1, countRows(t, s, "SELECT ref_count FROM match_battle_report WHERE battle_id=901"), "共有战报只减他那一份")
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_battle_report WHERE battle_id=902"), "只有他的战报正文随引用数归零删掉")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_rating_applied WHERE battle_id=901"), "按局记的入账幂等行保留")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_authority_ticket WHERE player_id=?", removed), "匹配票原件保留")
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
	}
	insertPendingFixture(t, s, "match_ranked_season", &pb.MatchRankedSeasonRecord{SeasonId: 1, SeasonKey: "s1", SeasonName: "第一赛季", State: 1})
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
	insertPendingFixture(t, s, "match_authority_ticket", &pb.MatchAuthorityTicketRecord{PlayerId: removed, Ticket: "finished", State: 4})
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
