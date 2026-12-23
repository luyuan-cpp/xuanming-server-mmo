package authority

import (
	"context"
	"database/sql"
	"errors"

	pb "proto/match"
	teampb "proto/team"
)

type TeamLaunchCursor struct{ EnqueuedMs, ActorId, RequestHigh, RequestLow uint64 }

// TeamLaunchesAfter 按排队序翻一页某状态的整队,给队伍维护循环用。只取本副本负责的片(片号 = 发起者 actor_id,
// 见 work_owner.go):加副本就分摊维护事务,不再每个副本对每支整队各开一个锁全员票的事务。
func (s *Store) TeamLaunchesAfter(ctx context.Context, state uint32, after TeamLaunchCursor) ([]*teampb.TeamLaunchRecord, error) {
	source, owned, shardArgs := s.WorkShardScan(workTeamLaunch, "team_launch")
	args := append([]any{state, after.EnqueuedMs, after.ActorId, after.RequestHigh, after.RequestLow}, shardArgs...)
	rows, err := s.DB.QueryContext(ctx, "SELECT "+teamLaunchColumns+" FROM "+source+" WHERE state=? AND (enqueued_ms,actor_id,request_high,request_low)>(?,?,?,?) AND "+owned+" ORDER BY enqueued_ms,actor_id,request_high,request_low LIMIT 32", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*teampb.TeamLaunchRecord
	for rows.Next() {
		launch, err := scanTeamLaunch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, launch)
	}
	return out, rows.Err()
}

// QueuedTeamTickets 一次读出一页排队整队的成员票，结果与 launches 同下标。票和原件对不上的那一支（刚取消、刚成局、换了名单）是 nil，
// 不影响同一页的别的队。一条语句内就是同一个快照，不用开事务；原先每支开一笔事务逐人读，一页 64 支要几百次往返，还每笔都锁一次写者槽位。
// 只作撮合的输入：成局仍由 ClaimTeamUnits 在锁内复核原票。
func (s *Store) QueuedTeamTickets(ctx context.Context, launches []*teampb.TeamLaunchRecord) ([][]*pb.MatchAuthorityTicketRecord, error) {
	teams := make([]*teampb.TeamLaunchData, len(launches))
	var players []uint64
	for i, launch := range launches {
		data, err := DecodeTeamLaunch(launch)
		if err != nil {
			continue // 原件解不开的整队由队伍维护处理，这里当作对不上
		}
		teams[i] = data
		for _, member := range data.Members {
			players = append(players, member.Original.PlayerId)
		}
	}
	groups := make([][]*pb.MatchAuthorityTicketRecord, len(launches))
	if len(players) == 0 {
		return groups, nil
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id IN("+sqlPlaceholders(len(players))+")", uint64Args(nil, players)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tickets := make(map[uint64]*pb.MatchAuthorityTicketRecord, len(players))
	for rows.Next() {
		ticket, err := scanTicket(rows)
		if err != nil {
			return nil, err
		}
		tickets[ticket.PlayerId] = ticket
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, data := range teams {
		if data != nil {
			groups[i] = queuedTeamGroup(launches[i], data, tickets)
		}
	}
	return groups, nil
}

// queuedTeamGroup 按名单顺序取整队的成员票；有一张不在排队、或不是这份原件发的，回 nil。
func queuedTeamGroup(launch *teampb.TeamLaunchRecord, data *teampb.TeamLaunchData, tickets map[uint64]*pb.MatchAuthorityTicketRecord) []*pb.MatchAuthorityTicketRecord {
	group := make([]*pb.MatchAuthorityTicketRecord, 0, len(data.Members))
	for _, member := range data.Members {
		ticket := tickets[member.Original.PlayerId]
		if ticket == nil || ticket.State != 1 || ticket.Ticket != member.Ticket || ticket.TeamId != launch.TeamId || ticket.OwnerAccount != member.Original.OwnerAccount || ticket.OwnerRevision != member.Original.OwnerRevision || ticket.Mode != TeamLaunchMode(launch) || ticket.ConfigId != launch.ConfigId || ticket.TeamSize != launch.TargetSize {
			return nil
		}
		group = append(group, ticket)
	}
	return group
}

func (s *Store) TeamQueueState(ctx context.Context, player, teamID uint64) (uint32, uint32, uint32, uint64, error) {
	ticket, err := scanTicket(s.DB.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=?", player))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, 0, nil
	}
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if ticket.TeamId != teamID || teamID == 0 {
		return 0, 0, 0, 0, nil
	}
	if ticket.State == 1 {
		return 1, ticket.TeamSize, ticket.ConfigId, ticket.EnqueuedMs, nil
	}
	if ticket.State == 2 {
		return 2, 0, 0, 0, nil
	}
	return 0, 0, 0, 0, nil
}
