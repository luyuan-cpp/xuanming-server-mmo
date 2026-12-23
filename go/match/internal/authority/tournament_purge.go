package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	pb "proto/match"
)

// purgeTournamentTx 删角收尾清他在群仙问道赛里的个人数据(docs/design/account-deletion.md §6.2)。
// 助威、竞猜、竞猜榜、奖励、收到的邀请只属于他,整删;还没报名的草稿队按退队处理;报名以后的成员行、对局 MVP、冠军名册
// 是全队和全服共有的战绩,只去掉他的名字,客户端对空名字按玩家编号显示占位;他是队长的话把队长交给队友。
// 助威、竞猜的分片计数只有数,不减。
//
// 锁序与锦标赛其余事务相同(tournament_launch.go 文件头):赛季 → 战队 → 其余。对局行上的 MVP 名字放在成员行之后清:
// 战果落定先锁成员行读名字、再写进对局行(ApplyTournamentBattleResult),这里先清成员行,它要么已经写完、下面清得到,要么读到空名字。
// 它写 MVP 的那场海选或热身只打一局,此前没有 MVP,不在下面要改的行里,不会互等;BO3 的结果先锁赛季,在赛季行上就排开了。
func purgeTournamentTx(ctx context.Context, tx *sql.Tx, player uint64) error {
	stamp, err := now(ctx, tx)
	if err != nil {
		return err
	}
	// 一季一行。按赛季逐季走主键前缀(赛季, 玩家),不给这些表另加按玩家的索引。
	seasons, err := queryUint64Set(ctx, tx, "SELECT season_id FROM match_tournament_season")
	if err != nil {
		return err
	}
	for _, seasonID := range slices.Sorted(maps.Keys(seasons)) {
		if err = purgeTournamentMemberTx(ctx, tx, seasonID, player, stamp); err != nil {
			return err
		}
		for _, table := range []string{"match_tournament_cheer", "match_tournament_prediction", "match_tournament_predictor"} {
			if _, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE season_id=? AND player_id=?", seasonID, player); err != nil {
				return err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_match SET mvp_player_name='' WHERE mvp_player_id=?", player); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM match_tournament_reward WHERE player_id=?", player); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM match_tournament_invite WHERE invitee_player_id=?", player)
	return err
}

// purgeTournamentMemberTx 他这一季在队里的话:先处理他那支队(leaveTournamentSquadOnPurgeTx),再清掉成员行、冠军名册与总决赛 MVP 上他的名字。
// 先锁赛季行:决赛落定也先锁它、再读名单写名册(finishKnockoutGameTx),谁先谁后名册里都不会留下他;
// 同一支冠军队两个人同时注销,改名册也在这把锁上排队。
func purgeTournamentMemberTx(ctx context.Context, tx *sql.Tx, seasonID, player, stamp uint64) error {
	var squadID uint64
	err := tx.QueryRowContext(ctx, "SELECT squad_id FROM match_tournament_member WHERE season_id=? AND player_id=?", seasonID, player).Scan(&squadID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var mvp uint64
	var blob []byte
	if err = tx.QueryRowContext(ctx, "SELECT final_mvp_player_id,champion_members_blob FROM match_tournament_season WHERE season_id=? FOR UPDATE", seasonID).Scan(&mvp, &blob); err != nil {
		return err
	}
	if err = leaveTournamentSquadOnPurgeTx(ctx, tx, squadID, player, stamp); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_member SET player_name='' WHERE season_id=? AND player_id=?", seasonID, player); err != nil {
		return err
	}
	if mvp == player {
		if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET final_mvp_player_name='' WHERE season_id=?", seasonID); err != nil {
			return err
		}
	}
	roster := &pb.MatchTournamentChampionMembersBlob{}
	if err = proto.Unmarshal(blob, roster); err != nil {
		return fmt.Errorf("decode champion roster of tournament season %d: %w", seasonID, err)
	}
	i := slices.IndexFunc(roster.Members, func(m *pb.MatchTournamentMemberRecord) bool { return m.GetPlayerId() == player })
	if i < 0 {
		return nil
	}
	roster.Members[i].PlayerName = ""
	if blob, err = (proto.MarshalOptions{Deterministic: true}).Marshal(roster); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET champion_member_summary=?,champion_members_blob=? WHERE season_id=?",
		championMemberSummary(roster.Members), blob, seasonID)
	return err
}

// leaveTournamentSquadOnPurgeTx 处理他所在的队(调用方已锁赛季行):
//   - 草稿队:按退队处理。名单还没锁,留着一个不在了的人白占名额;他要是队长,这支队就再没人能邀人、报名。
//   - 已报名的队:名单锁定不动。他是队长的话把队长交给队友,否则没人能按开始、换阵、禁灵脉,整队只能一路判负。
//     队长给名单里排最前、名字还在的一位(名单按角色、首发位、入队时间排;注销过的人名字是空的);都没有名字就给第一位。
//   - 已出局、夺冠、解散的队没有还要队长做的事,不动。
//
// 帮主注销同样是交给继任者(go/guild/internal/data/role_fence_purge.go)。
func leaveTournamentSquadOnPurgeTx(ctx context.Context, tx *sql.Tx, squadID, player, stamp uint64) error {
	squad, err := scanTournamentSquad(tx.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=? FOR UPDATE", squadID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if squad.State == uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DRAFT) {
		_, err = removeTournamentDraftMemberTx(ctx, tx, squad, player, stamp)
		return err
	}
	if squad.State != uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED) || squad.CaptainPlayerId != player {
		return nil
	}
	members, err := loadSquadMembersTx(ctx, tx, squadID)
	if err != nil {
		return err
	}
	members = slices.DeleteFunc(members, func(m *pb.TournamentMemberView) bool { return m.PlayerId == player })
	if len(members) == 0 {
		return nil
	}
	next := members[max(slices.IndexFunc(members, func(m *pb.TournamentMemberView) bool { return m.PlayerName != "" }), 0)].PlayerId
	if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_member SET role=CASE WHEN player_id=? THEN ? WHEN starter_slot>0 THEN ? ELSE ? END WHERE season_id=? AND player_id IN(?,?)",
		next, uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_CAPTAIN), uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_STARTER),
		uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_SUBSTITUTE), squad.SeasonId, next, player); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE match_tournament_squad SET captain_player_id=?,updated_ms=? WHERE squad_id=?", next, stamp, squadID)
	return err
}

// championMemberSummary 把冠军名册拼成一行,没有名字的写 #玩家编号。
func championMemberSummary(members []*pb.MatchTournamentMemberRecord) string {
	names := make([]string, 0, len(members))
	for _, member := range members {
		name := member.PlayerName
		if name == "" {
			name = fmt.Sprintf("#%d", member.PlayerId)
		}
		names = append(names, name)
	}
	return strings.Join(names, " / ")
}
