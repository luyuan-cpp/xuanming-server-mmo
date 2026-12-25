package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	pb "proto/match"
	"shared/rolefence"
)

// 删角收尾清他在群仙问道赛里的个人数据(docs/design/account-deletion.md §6.1、§6.2),分两步:
//   - purgeTournamentSeasonsTx 逐季处理他在的队:还没报名的草稿队按退队处理;报名以后的成员行、冠军名册、总决赛 MVP 是全队和全服
//     共有的战绩,只去掉他的名字,客户端对空名字按玩家编号显示占位;他是队长的话把队长交给队友。玩得越久季数越多,所以分批。
//   - purgeTournamentTx 删只属于他的助威、竞猜、竞猜榜、奖励、收到的邀请,去掉对局 MVP 上他的名字。助威、竞猜的分片计数只有数,不减。
//
// 锁序与锦标赛其余事务相同(tournament_launch.go 文件头):赛季 → 战队 → 其余。对局行上的 MVP 名字放在成员行之后清:
// 战果落定先锁成员行读名字、再写进对局行(ApplyTournamentBattleResult),这里先清成员行,它要么已经写完、下面清得到,要么读到空名字。
// 它写 MVP 的那场海选或热身只打一局,此前没有 MVP,不在下面要改的行里,不会互等;BO3 的结果先锁赛季,在赛季行上就排开了。

// purgeTournamentSeasonsTx 清一批他在队里的赛季(rolePurgeBatches):挑成员行上名字还在的,从旧到新,清过就回 true。
// 名字空了就是清过:冠军名册是照成员行抄的。入队时没查到名字的也是空的:往季的队都打完了,没有要做的;当前这一季由 purgeTournamentTx 补做。
func purgeTournamentSeasonsTx(ctx context.Context, tx *sql.Tx, player uint64) (bool, error) {
	seasons, err := sortedSeasonsTx(ctx, tx, "SELECT season_id FROM match_tournament_season")
	if err != nil || len(seasons) == 0 {
		return false, err
	}
	his, args := playerSeasonRows(player, seasons)
	// 一季最多 6 条语句(purgeTournamentMemberTx),当前这一季交接队伍再多几条。
	named, err := sortedSeasonsTx(ctx, tx, "SELECT season_id FROM match_tournament_member WHERE "+his+" AND player_name<>'' ORDER BY season_id LIMIT ?",
		append(args, rolefence.PurgeBatchStatements/6)...)
	if err != nil || len(named) == 0 {
		return false, err
	}
	stamp, err := now(ctx, tx)
	if err != nil {
		return false, err
	}
	for _, seasonID := range named {
		if err = purgeTournamentMemberTx(ctx, tx, seasonID, player, stamp); err != nil {
			return false, err
		}
	}
	return true, nil
}

// purgeTournamentTx 清问道赛里其余的行,排在 purgeTournamentSeasonsTx 之后。每条语句一次最多动一批(purgeRowsTx),满了就回 true。
func purgeTournamentTx(ctx context.Context, tx *sql.Tx, player uint64) (bool, error) {
	seasons, err := sortedSeasonsTx(ctx, tx, "SELECT season_id FROM match_tournament_season")
	if err != nil || len(seasons) == 0 {
		return false, err
	}
	stamp, err := now(ctx, tx)
	if err != nil {
		return false, err
	}
	// 总决赛 MVP 的名字抄自对局行,不是成员行:上一步清过这一季、对局行还没清,决赛正好这时落定,旧名字就又进了赛季行。
	// 按他的编号再清一遍;这张表一季一行。先往季后当前这一季,赛季行仍是从旧到新加锁。
	if _, err = tx.ExecContext(ctx, "UPDATE match_tournament_season SET final_mvp_player_name='' WHERE final_mvp_player_id=? AND final_mvp_player_name<>''", player); err != nil {
		return false, err
	}
	// 当前这一季不看名字,再做一遍:没查到名字的上一步选不中,队伍却还要交接。做过的再做一遍,什么都不变。
	if err = purgeTournamentMemberTx(ctx, tx, seasons[len(seasons)-1], player, stamp); err != nil {
		return false, err
	}
	his, args := playerSeasonRows(player, seasons)
	for _, step := range []struct {
		query string
		args  []any
	}{
		{"DELETE FROM match_tournament_cheer WHERE " + his, args},
		{"DELETE FROM match_tournament_prediction WHERE " + his, args},
		{"DELETE FROM match_tournament_predictor WHERE " + his, args},
		{"UPDATE match_tournament_match SET mvp_player_name='' WHERE mvp_player_id=? AND mvp_player_name<>''", []any{player}},
		{"DELETE FROM match_tournament_reward WHERE player_id=?", []any{player}},
		{"DELETE FROM match_tournament_invite WHERE invitee_player_id=?", []any{player}},
	} {
		if more, err := purgeRowsTx(ctx, tx, step.query, step.args...); err != nil || more {
			return more, err
		}
	}
	return false, nil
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
//     队长给名单里排最前、还没注销的一位(名单按角色、首发位、入队时间排)。不能看名字空不空:入队时没查到名字的人也是空的。
//     队友都注销了就不动。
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
	var teammates []uint64
	for _, m := range members {
		if m.PlayerId != player {
			teammates = append(teammates, m.PlayerId)
		}
	}
	removed, err := removedPlayers(ctx, tx, teammates)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(teammates, func(id uint64) bool { return !removed[id] })
	if i < 0 {
		return nil
	}
	next := teammates[i]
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
