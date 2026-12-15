package authority

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	pb "proto/match"
	teampb "proto/team"
)

// MaintainQueuedTeam 永不按成员缓存缺失拆队；只用SQL原票/原profile到期撤整单。
func (s *Store) MaintainQueuedTeam(ctx context.Context, observed *teampb.TeamLaunchRecord) (closed bool, err error) {
	err = s.Fenced(ctx, func() (e error) { closed, e = s.maintainQueuedTeamOnce(ctx, observed); return e })
	return closed, err
}

func (s *Store) maintainQueuedTeamOnce(ctx context.Context, observed *teampb.TeamLaunchRecord) (bool, error) {
	data, err := DecodeTeamLaunch(observed)
	if err != nil {
		return false, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = s.LockTeamOriginals(ctx, tx, teamLaunchOriginals(data)); err != nil {
		return false, err
	}
	current, _, _, err := s.lockTeamLaunch(ctx, tx, observed)
	if err != nil {
		return false, err
	}
	if current.State != 2 {
		return false, nil
	}
	stamp, err := now(ctx, tx)
	if err != nil {
		return false, err
	}
	var group []*pb.MatchAuthorityTicketRecord
	expired := false
	for _, member := range data.Members {
		ticket, err := scanTicket(tx.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=? FOR UPDATE", member.Original.PlayerId))
		if err != nil {
			return false, err
		}
		if ticket.Ticket != member.Ticket || ticket.TeamId != current.TeamId ||
			ticket.OwnerAccount != member.Original.OwnerAccount || ticket.OwnerRevision != member.Original.OwnerRevision ||
			ticket.Mode != TeamLaunchMode(current) || ticket.ConfigId != current.ConfigId || ticket.TeamSize != current.TargetSize ||
			ticket.FormationId != 0 || (ticket.State != 1 && ticket.State != 4) {
			return false, ErrDirectConflict
		}
		// Ticket/GetQueueStatus 可先把一名成员的到期票结为终态。此时原票号、原角色和未成局身份都已核对，
		// 应关闭这支已不可能成局的整队，而不能让 state2 launch 永久挡住下一次匹配。
		expired = expired || ticket.State == 4 || ticket.ExpiresMs <= stamp
		group = append(group, ticket)
	}
	if expired {
		if err = s.closeQueuedTeamLaunchTx(ctx, tx, current); err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	if err = s.requireQueuedTeamGroupTx(ctx, tx, current, group); err != nil {
		return false, err
	}
	return false, tx.Commit()
}

func (s *Store) WithdrawObservedTeamQueue(ctx context.Context, observed *teampb.TeamLaunchRecord) (closed bool, err error) {
	err = s.Fenced(ctx, func() (e error) { closed, e = s.withdrawObservedTeamQueueOnce(ctx, observed); return e })
	return closed, err
}

func (s *Store) withdrawObservedTeamQueueOnce(ctx context.Context, observed *teampb.TeamLaunchRecord) (bool, error) {
	data, err := DecodeTeamLaunch(observed)
	if err != nil {
		return false, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = s.LockTeamOriginals(ctx, tx, teamLaunchOriginals(data)); err != nil {
		return false, err
	}
	current, _, _, err := s.lockTeamLaunch(ctx, tx, observed)
	if err != nil {
		return false, err
	}
	if current.State != 2 {
		return false, nil
	}
	if err = s.closeQueuedTeamLaunchTx(ctx, tx, current); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s *Store) CancelTeamQueueForActor(ctx context.Context, actor uint64, observed *pb.MatchAuthorityTicketRecord) (members []uint64, err error) {
	err = s.Fenced(ctx, func() (e error) { members, e = s.cancelTeamQueueForActorOnce(ctx, actor, observed); return e })
	return members, err
}

func (s *Store) cancelTeamQueueForActorOnce(ctx context.Context, actor uint64, observed *pb.MatchAuthorityTicketRecord) ([]uint64, error) {
	if observed == nil || observed.TeamId == 0 || observed.PlayerId != actor || observed.State != 1 {
		return nil, nil
	}
	// 撤单的可能是队员,票上只有 team_id:先按他自己的名单行找到这一单,再按主键读,只读一个分区。
	// 名单行与整队单的 state 总在同一事务里改,一个人同时至多在一单里排队。
	var leader, high, low uint64
	err := s.DB.QueryRowContext(ctx, "SELECT actor_id,request_high,request_low FROM team_launch_role WHERE player_id=? AND state=2 ORDER BY actor_id,request_high,request_low LIMIT 1", actor).Scan(&leader, &high, &low)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	launch, err := scanTeamLaunch(s.DB.QueryRowContext(ctx, "SELECT "+teamLaunchColumns+" FROM team_launch WHERE actor_id=? AND request_high=? AND request_low=? AND team_id=? AND state=2", leader, high, low, observed.TeamId))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := DecodeTeamLaunch(launch)
	if err != nil {
		return nil, err
	}
	original := originalPlayer(ctx, actor)
	authorized := false
	var members []uint64
	for _, member := range data.Members {
		members = append(members, member.Original.PlayerId)
		if member.Original.PlayerId == actor && member.Ticket == observed.Ticket && member.Original.OwnerAccount == original.OwnerAccount && member.Original.OwnerRevision == original.OwnerRevision {
			authorized = true
		}
	}
	if !authorized {
		return nil, ErrOriginalPlayer
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s.LockTeamOriginals(ctx, tx, teamLaunchOriginals(data)); err != nil {
		return nil, err
	}
	current, _, _, err := s.lockTeamLaunch(ctx, tx, launch)
	if err != nil {
		return nil, err
	}
	if current.State != 2 {
		return nil, nil
	}
	actual, err := scanTicket(tx.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=? FOR UPDATE", actor))
	if err != nil {
		return nil, err
	}
	if actual.Ticket != observed.Ticket || actual.State != 1 || actual.FormationId != 0 {
		return nil, nil
	}
	if err = s.closeQueuedTeamLaunchTx(ctx, tx, current); err != nil {
		return nil, err
	}
	return members, tx.Commit()
}

// ActiveTeamLaunch 按主键重读 observed 这一单,已关闭回 nil。仅用于恢复调度；它本身不授权清锁或开战。
func (s *Store) ActiveTeamLaunch(ctx context.Context, observed *teampb.TeamLaunchRecord) (*teampb.TeamLaunchRecord, error) {
	launch, err := scanTeamLaunch(s.DB.QueryRowContext(ctx, "SELECT "+teamLaunchColumns+" FROM team_launch WHERE actor_id=? AND request_high=? AND request_low=? AND state IN(1,2,3)", observed.ActorId, observed.RequestHigh, observed.RequestLow))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return launch, err
}

func (s *Store) LockTeamLaunchForCompletion(ctx context.Context, tx *sql.Tx, launch *teampb.TeamLaunchRecord) (*teampb.TeamLaunchRecord, *teampb.TeamAuthorityData, uint64, uint32, error) {
	data, err := DecodeTeamLaunch(launch)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if err = s.LockTeamOriginals(ctx, tx, teamLaunchOriginals(data)); err != nil {
		return nil, nil, 0, 0, err
	}
	current, team, version, err := s.lockTeamLaunch(ctx, tx, launch)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if current.State != 3 || current.BattleId == 0 {
		return nil, nil, 0, 0, ErrTeamLaunchActive
	}
	var state uint32
	if err = tx.QueryRowContext(ctx, "SELECT state FROM match_formation WHERE battle_id=? FOR UPDATE", current.BattleId).Scan(&state); err != nil {
		return nil, nil, 0, 0, err
	}
	if state != 4 && state != 5 {
		return nil, nil, 0, 0, ErrTeamLaunchActive
	}
	return current, team, version, state, nil
}

// FinishTeamLaunchTx 按成局的终态收整队原件:建房成功(formation 4)与不再重排的中止(formation 5)都直接关成 5,
// 可重排的中止整单恢复排队。关单不等这一局打完:建房成功的同一事务已把每名成员自己的票置 3(finish),之后由他本人的票
// 挡住他自己。再留一道整队锁就得等齐全员结算,一名不再上线的队友会永远挡住其他人入队、观战与历练
// (docs/design/cross-zone-matchmaking.md「2026-12-13：建房成功就关整队单」)。
// withdrawn 为真表示可重排的整队没有回到队列、这一单就此撤掉;culprit 是因他撤单的成员,0 = 说不上是谁(测速过期)。
func (s *Store) FinishTeamLaunchTx(ctx context.Context, tx *sql.Tx, launch *teampb.TeamLaunchRecord, state uint32) (withdrawn bool, culprit uint64, err error) {
	if state != 4 && state != 5 {
		return false, 0, ErrDirectConflict
	}
	if state == 5 && (launch.TargetSize > launch.MemberCount || isPvpTeamSideMode(TeamLaunchMode(launch))) {
		return s.requeueFailedTeamLaunchTx(ctx, tx, launch)
	}
	if _, err = tx.ExecContext(ctx, "UPDATE team_launch SET state=5 WHERE actor_id=? AND request_high=? AND request_low=? AND state=3", launch.ActorId, launch.RequestHigh, launch.RequestLow); err != nil {
		return false, 0, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE team_launch_role SET state=5 WHERE actor_id=? AND request_high=? AND request_low=?", launch.ActorId, launch.RequestHigh, launch.RequestLow)
	return false, 0, err
}

// 调用方已锁原全员P、Team、launch与确证F5。保留原身份/名单/票/profile/enqueue，
// 仅恢复整个unit；未知F绝不能走到这里。队伍的候选索引最后同tx恢复，不能逐人拆队。
// 有成员的票已经终止(state 4 且不在任何一局里)就整单撤出:这一局因他没打成(finish 只终止他那张),或收尾之前他的票先被
// 状态查询、赛季切换结掉。少一个人的整队再也成不了局,放回队列只会反复拖累别人(team-backfill-matching.md §2 第 6 条)。
func (s *Store) requeueFailedTeamLaunchTx(ctx context.Context, tx *sql.Tx, launch *teampb.TeamLaunchRecord) (withdrawn bool, culprit uint64, err error) {
	data, err := DecodeTeamLaunch(launch)
	if err != nil {
		return false, 0, err
	}
	stamp, err := now(ctx, tx)
	if err != nil {
		return false, 0, err
	}
	members := append([]*teampb.TeamLaunchMember(nil), data.Members...)
	sort.Slice(members, func(i, j int) bool { return members[i].Original.PlayerId < members[j].Original.PlayerId })
	group := make([]*pb.MatchAuthorityTicketRecord, 0, len(members))
	for _, member := range members {
		ticket, readErr := scanTicket(tx.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=? FOR UPDATE", member.Original.PlayerId))
		if readErr != nil {
			return false, 0, readErr
		}
		ended := ticket.State == 4 && ticket.FormationId == 0
		if ticket.Ticket != member.Ticket || ticket.TeamId != launch.TeamId || ticket.OwnerAccount != member.Original.OwnerAccount || ticket.OwnerRevision != member.Original.OwnerRevision || !(ended || (ticket.State == 1 && ticket.FormationId == 0) || (ticket.State == 4 && ticket.FormationId == launch.BattleId)) {
			return false, 0, ErrDirectConflict
		}
		profile, decodeErr := DecodeProfile(ticket.NetworkProfile)
		if decodeErr != nil {
			return false, 0, decodeErr
		}
		expired := ticket.ExpiresMs <= stamp || len(Latencies(profile, stamp, s.Config.HardLatencyMs)) == 0
		if ended && !expired {
			culprit = ticket.PlayerId
		}
		withdrawn = withdrawn || ended || expired
		group = append(group, ticket)
	}
	state := uint32(2)
	if withdrawn {
		state = 5
	}
	for _, ticket := range group {
		ticket.State, ticket.FormationId, ticket.SelectedRegion, ticket.NotBeforeMs = 1, 0, 0, stamp+1000
		if withdrawn {
			ticket.State = 4
		}
		if _, err = tx.ExecContext(ctx, "UPDATE match_authority_ticket SET state=?,formation_id=0,selected_region=0,not_before_ms=? WHERE player_id=? AND ticket=?", ticket.State, ticket.NotBeforeMs, ticket.PlayerId, ticket.Ticket); err != nil {
			return false, 0, err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE team_launch SET state=?,battle_id=0,not_before_ms=? WHERE actor_id=? AND request_high=? AND request_low=? AND state=3 AND battle_id=?", state, stamp+1000, launch.ActorId, launch.RequestHigh, launch.RequestLow, launch.BattleId); err != nil {
		return false, 0, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE team_launch_role SET state=? WHERE actor_id=? AND request_high=? AND request_low=?", state, launch.ActorId, launch.RequestHigh, launch.RequestLow); err != nil {
		return false, 0, err
	}
	if withdrawn {
		return true, culprit, nil
	}
	return false, 0, s.requireQueuedTeamGroupTx(ctx, tx, launch, group)
}
