package authority

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	base "proto/common/base"
	pb "proto/match"
	inboxpb "proto/player_inbox"
	rfpb "proto/role_fence"
	teampb "proto/team"
	"shared/generated/pb/table"
	"shared/rolefence"
	"shared/rolefence/fencetest"
)

// 删角不等已完赛的结算(docs/design/account-deletion.md §6.2,2026-12-07):删角准备放行已完赛、只等结算执行的票与整队;
// 墓碑之后各自收尾:match 收尾释放他的票,关单认他的墓碑,发件箱查到作废或「角色已删除」就销账(dispatch_state=3)。
// 过户照旧挡住。前半不碰 SQL,后半是真 TiDB(MATCH_IT_TIDB)。

// roleRemovedAnswer 摆收件箱对「角色已删除、从没收过这一局」的答复(player_inbox resultForRemovedRole)。
func roleRemovedAnswer(out *inboxpb.BattleSettlementInboxResponse) {
	out.Seq, out.State = 0, inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_UNSPECIFIED
	out.ErrorMessage = &base.TipInfoMessage{Id: uint32(table.PlayerInboxError_kPlayerInboxRoleRemoved)}
}

func TestTerminalPersonalDeliveryAcceptsRemovedRoleOnlyWithoutReceipt(t *testing.T) {
	voided := inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED
	for _, tc := range []struct {
		name     string
		client   *terminalInboxFixture
		inboxSeq uint64
		seq      uint64
		state    inboxpb.PlayerInboxItemState
		wantErr  bool
	}{
		{name: "从没入箱答角色已删除", client: &terminalInboxFixture{mutate: roleRemovedAnswer}},
		{name: "已入箱的行不可能答角色已删除", client: &terminalInboxFixture{mutate: roleRemovedAnswer}, inboxSeq: 111, wantErr: true},
		{name: "答角色已删除却带收据序号", client: &terminalInboxFixture{mutate: func(out *inboxpb.BattleSettlementInboxResponse) {
			roleRemovedAnswer(out)
			out.Seq = 111
		}}, wantErr: true},
		{name: "答角色已删除却带条目状态", client: &terminalInboxFixture{mutate: func(out *inboxpb.BattleSettlementInboxResponse) {
			roleRemovedAnswer(out)
			out.State = voided
		}}, wantErr: true},
		{name: "首投查到删角作废的收据", client: &terminalInboxFixture{state: voided}, seq: 111, state: voided},
		{name: "等待查到删角作废", client: &terminalInboxFixture{state: voided}, inboxSeq: 111, seq: 111, state: voided},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolve := func(context.Context) (inboxpb.PlayerInboxClient, error) { return tc.client, nil }
			r := &pb.MatchBattleSettlementSourceRecord{BattleId: 901, PlayerId: 11, OwnerAccount: "original", OwnerRevision: 1, IssuedAtMs: 10, SettlementProto: []byte{1}, InboxSeq: tc.inboxSeq}
			seq, state, err := deliverBattleOriginal(context.Background(), r, resolve, terminalFixtureSecret)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.seq, seq)
			require.Equal(t, tc.state, state)
			require.True(t, settlementVoidedWithRole(state), "两种答复都销成随角色作废")
		})
	}
	require.False(t, settlementVoidedWithRole(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING))
	require.False(t, settlementVoidedWithRole(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED))
}

// 首投答「角色已删除」、等待行查到作废,都销成 dispatch_state=3,之后不再投;已入箱的行答「角色已删除」是收据不符,留着重投。
func TestOutcomeTiDBRemovedRoleSettlementsCloseOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const first, waiting, stray = uint64(7801), uint64(7803), uint64(7805)
	insertDueSource(t, s, 7800, first, false)
	insertDueSource(t, s, 7802, waiting, true)
	insertDueSource(t, s, 7804, stray, true)
	client := &terminalInboxFixture{state: inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED, mutate: func(out *inboxpb.BattleSettlementInboxResponse) {
		if out.PlayerId != waiting {
			roleRemovedAnswer(out)
		}
	}}
	resolve := func(context.Context) (inboxpb.PlayerInboxClient, error) { return client, nil }
	noPublish := func(context.Context, uint64, []byte) error { return nil }
	rec := newOutcomeRecorder()
	require.Error(t, s.PublishBattleOutcomes(ctx, resolve, terminalFixtureSecret, noPublish, OutcomeOutboxOptions{Observe: rec.observe}), "收据不符的那一行算投递失败")
	require.Equal(t, 1, rec.count(OutboxKindFirst, OutboxRoleRemoved))
	require.Equal(t, 1, rec.count(OutboxKindWaiting, OutboxRoleRemoved))
	require.Equal(t, 1, rec.count(OutboxKindWaiting, OutboxFailed))
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE player_id=? AND dispatch_state=3 AND inbox_seq=0 AND inbox_state=0 AND next_retry_ms=0", first), "从没入箱:销账,不记收据")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE player_id=? AND dispatch_state=3 AND inbox_seq=? AND inbox_state=? AND next_retry_ms=0",
		waiting, waiting+100, uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED)), "收据被删角收尾作废:销账,记下作废")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE player_id=? AND dispatch_state=1 AND inbox_seq=?", stray, stray+100), "收据不符不销账")

	_, err := s.DB.ExecContext(ctx, "UPDATE match_battle_settlement_source SET next_retry_ms=0")
	require.NoError(t, err)
	enqueues, lookups := client.enqueues, client.lookups
	require.Error(t, s.PublishBattleOutcomes(ctx, resolve, terminalFixtureSecret, noPublish, OutcomeOutboxOptions{}))
	require.Equal(t, enqueues, client.enqueues, "销账的行不再投")
	require.Equal(t, lookups+1, client.lookups, "只有没销账的那一行再查")
}

// removalBlocker 与 pendingBlocker 相同,只是令牌是删角令牌(含申请注销时的试探)。
func removalBlocker(t *testing.T, ctx context.Context, s *Store, player uint64) string {
	t.Helper()
	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	blocker, err := RoleFencePending(ctx, tx, &rfpb.RoleFenceState{PlayerId: player, Account: "seller", OwnerRevision: 1, FreezeToken: rolefence.RemovalToken(player), Version: 2, HomeZone: 1})
	require.NoError(t, err)
	return blocker
}

type pendingRow struct {
	table string
	row   proto.Message
}

func completionRow(battle uint64, decision pb.BattleOutcomeDecision) pendingRow {
	return pendingRow{"match_battle_completion", &pb.MatchBattleCompletionRecord{BattleId: battle, Decision: decision}}
}

// 删角只放行「票 3 / 整队 4 且这一局有 COMPLETE 终局」;过户全部照旧挡住。
func TestPendingTiDBRemovalReleasesOnlyCompletedBattle(t *testing.T) {
	const complete, abort = pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT
	ticket := func(state uint32) pendingRow {
		return pendingRow{"match_authority_ticket", &pb.MatchAuthorityTicketRecord{PlayerId: 11, Ticket: "original", FormationId: 51, State: state}}
	}
	launch := func(launchState, roleState uint32) []pendingRow {
		return []pendingRow{
			{"team_launch", &teampb.TeamLaunchRecord{ActorId: 11, RequestHigh: 51, State: launchState, BattleId: 61}},
			{"team_launch_role", &teampb.TeamLaunchRoleRecord{PlayerId: 11, ActorId: 11, RequestHigh: 51, State: roleState}},
		}
	}
	for _, test := range []struct {
		name, removal, transfer string
		rows                    []pendingRow
	}{
		{"票完赛只等结算", "", "match_authority_ticket", []pendingRow{ticket(3), completionRow(51, complete)}},
		{"票没有终局", "match_authority_ticket", "match_authority_ticket", []pendingRow{ticket(3)}},
		{"票的终局是中止", "match_authority_ticket", "match_authority_ticket", []pendingRow{ticket(3), completionRow(51, abort)}},
		{"终局属于别的局", "match_authority_ticket", "match_authority_ticket", []pendingRow{ticket(3), completionRow(52, complete)}},
		{"票已成局未完赛", "match_authority_ticket", "match_authority_ticket", []pendingRow{ticket(2), completionRow(51, complete)}},
		{"整队完赛只等结算", "", "team_launch_role", append(launch(4, 4), completionRow(61, complete))},
		{"整队没有终局", "team_launch_role", "team_launch_role", launch(4, 4)},
		{"整队还在打", "team_launch_role", "team_launch_role", append(launch(3, 3), completionRow(61, complete))},
		{"成员投影没跟上", "team_launch_role", "team_launch_role", append(launch(4, 3), completionRow(61, complete))},
		{"整队原件缺失", "team_launch_role", "team_launch_role", append(launch(4, 4)[1:], completionRow(61, complete))},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, s := pendingStore(t)
			for _, row := range test.rows {
				insertPendingFixture(t, s, row.table, row.row)
			}
			require.Equal(t, test.removal, removalBlocker(t, ctx, s, 11), "删角")
			require.Equal(t, test.transfer, pendingBlocker(t, ctx, s, 11), "过户")
		})
	}
}

func TestPendingTiDBRemovalNullTicketStateStillBlocks(t *testing.T) {
	ctx, s := pendingStore(t)
	insertPendingFixture(t, s, "match_authority_ticket", &pb.MatchAuthorityTicketRecord{PlayerId: 11, Ticket: "original", FormationId: 51, State: 3})
	row := completionRow(51, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE)
	insertPendingFixture(t, s, row.table, row.row)
	require.Empty(t, removalBlocker(t, ctx, s, 11))
	_, err := testInstall(t, s).ExecContext(ctx, "ALTER TABLE `match_authority_ticket` MODIFY `state` INT UNSIGNED NULL")
	require.NoError(t, err)
	_, err = s.DB.ExecContext(ctx, "UPDATE match_authority_ticket SET state=NULL WHERE player_id=11")
	require.NoError(t, err)
	require.Equal(t, "match_authority_ticket", removalBlocker(t, ctx, s, 11), "放行只认确切的 state=3")
}

// 在途的个人结算挡过户、不挡删角(2026-12-07):ABORT 的作废结算在 ABORT 里就把票放回 4,只剩发件行还在路上;
// 过户之后原件核原主永远核不过,这一行就永远投不出去。0 旧归档、2 已确认、3 随角色作废都不挡,未知状态两边都挡。
func TestPendingTiDBInFlightSettlementBlocksTransferOnly(t *testing.T) {
	for _, test := range []struct {
		name              string
		dispatch          uint32
		removal, transfer string
	}{
		{"在途", 1, "", "match_battle_settlement_source"},
		{"旧归档", 0, "", ""},
		{"已确认 APPLIED", 2, "", ""},
		{"随角色作废", 3, "", ""},
		{"未知状态", 9, "match_battle_settlement_source", "match_battle_settlement_source"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, s := pendingStore(t)
			insertPendingFixture(t, s, "match_authority_ticket", &pb.MatchAuthorityTicketRecord{PlayerId: 11, Ticket: "aborted", FormationId: 51, State: 4})
			insertPendingFixture(t, s, "match_battle_settlement_source", &pb.MatchBattleSettlementSourceRecord{BattleId: 51, PlayerId: 11, DispatchState: test.dispatch})
			insertPendingFixture(t, s, "match_battle_settlement_source", &pb.MatchBattleSettlementSourceRecord{BattleId: 51, PlayerId: 12, DispatchState: 1})
			require.Equal(t, test.removal, removalBlocker(t, ctx, s, 11), "删角")
			require.Equal(t, test.transfer, pendingBlocker(t, ctx, s, 11), "过户")
		})
	}
}

func TestPendingTiDBNullSettlementDispatchBlocksBoth(t *testing.T) {
	ctx, s := pendingStore(t)
	insertPendingFixture(t, s, "match_battle_settlement_source", &pb.MatchBattleSettlementSourceRecord{BattleId: 51, PlayerId: 11, DispatchState: 2})
	require.Empty(t, pendingBlocker(t, ctx, s, 11))
	_, err := testInstall(t, s).ExecContext(ctx, "ALTER TABLE `match_battle_settlement_source` MODIFY `dispatch_state` INT UNSIGNED NULL")
	require.NoError(t, err)
	_, err = s.DB.ExecContext(ctx, "UPDATE match_battle_settlement_source SET dispatch_state=NULL WHERE player_id=11")
	require.NoError(t, err)
	require.Equal(t, "match_battle_settlement_source", removalBlocker(t, ctx, s, 11), "删角只放行确切的 dispatch_state=1")
	require.Equal(t, "match_battle_settlement_source", pendingBlocker(t, ctx, s, 11), "过户")
}

// 收尾释放他已完赛、只等结算的票(3 → 4,行保留);同局别人的票与结算发件行不动。再清一次照样成功。
func TestPurgeTiDBRemovedRoleReleasesCompletedTicket(t *testing.T) {
	ctx, s := pendingStore(t)
	const removed, teammate = uint64(31), uint64(32)
	for _, player := range []uint64{removed, teammate} {
		insertPendingFixture(t, s, "match_authority_ticket", &pb.MatchAuthorityTicketRecord{PlayerId: player, Ticket: fmt.Sprintf("battle-%d", player), FormationId: 51, State: 3})
		insertPendingFixture(t, s, "match_battle_settlement_source", &pb.MatchBattleSettlementSourceRecord{BattleId: 51, PlayerId: player, DispatchState: 1})
	}
	fencetest.Seed(t, ctx, s.DB, removed, "seller", 7)
	participant, err := rolefence.NewParticipantServer(s.DB, RoleFencePending, RoleFencePurge, matchPurgeSecret)
	require.NoError(t, err)
	tombstone := &rfpb.RoleFenceState{PlayerId: removed, OwnerRevision: 8, Version: 2, HomeZone: 1}
	for round := 0; round < 2; round++ {
		matchPurge(t, ctx, participant, tombstone)
		require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_authority_ticket WHERE player_id=? AND ticket=? AND state=4", removed, fmt.Sprintf("battle-%d", removed)), "他的票释放成 4,行保留")
		require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_authority_ticket WHERE player_id=? AND state=3", teammate), "同局别人的票不动")
		require.Equal(t, 2, countRows(t, s, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE battle_id=51 AND dispatch_state=1"), "结算发件行由发件箱按收件箱的答复销账,收尾不碰")
	}
}

// 关闭已完赛整队认删角成员的墓碑:他的票等他自己的收尾释放,之前关单等着;删角准备与提交之间的冻结照旧拒绝;
// 收尾之后关单,在役队友不再被这一局挡住。
func TestTeamCloseTiDBToleratesRemovedMember(t *testing.T) {
	ctx, s := pendingStore(t)
	const live, removed = uint64(61), uint64(62)
	group := make([]*pb.MatchAuthorityTicketRecord, 0, 2)
	for _, player := range []uint64{live, removed} {
		account := fmt.Sprintf("close-original-%d", player)
		fencetest.Seed(t, ctx, s.DB, player, account, 7)
		group = append(group, &pb.MatchAuthorityTicketRecord{PlayerId: player, Ticket: uuid.NewString(), FormationId: 71, Mode: 3, ConfigId: 1, TeamSize: 2, ZoneId: 1, OwnerAccount: account, OwnerRevision: 7, State: 3})
	}
	group[0].State = 4 // 在役成员的结算已 APPLIED,票已释放
	launch := nativeEntryTeam(t, group)
	launch.State, launch.BattleId = 4, 71
	insertPendingFixture(t, s, "team_launch", launch)
	insertPendingFixture(t, s, "team_authority", &teampb.TeamAuthorityRecord{TeamId: launch.TeamId, Version: launch.TeamVersion, State: 1})
	for _, ticket := range group {
		insertPendingFixture(t, s, "team_launch_role", &teampb.TeamLaunchRoleRecord{ActorId: launch.ActorId, RequestHigh: launch.RequestHigh, RequestLow: launch.RequestLow, PlayerId: ticket.PlayerId, State: 4})
		insertPendingFixture(t, s, "match_authority_ticket", ticket)
	}
	closed := func() int {
		return countRows(t, s, "SELECT COUNT(*) FROM team_launch WHERE actor_id=? AND request_high=? AND request_low=? AND state=5", launch.ActorId, launch.RequestHigh, launch.RequestLow)
	}
	require.Equal(t, "team_launch_role", pendingBlocker(t, ctx, s, live), "整队没关,在役队友被挡住")

	require.NoError(t, s.CloseCompletedTeamLaunch(ctx, launch))
	require.Zero(t, closed(), "他的结算没执行,票还在 3,关单等着")

	fencetest.Update(t, ctx, s.DB, removed, group[1].OwnerAccount, 7, rolefence.RemovalToken(removed))
	require.Error(t, s.CloseCompletedTeamLaunch(ctx, launch), "删角准备与提交之间冻结,照旧拒绝")
	require.Zero(t, closed())

	fencetest.Update(t, ctx, s.DB, removed, "", 8, 0)
	require.NoError(t, s.CloseCompletedTeamLaunch(ctx, launch), "墓碑放行")
	require.Zero(t, closed(), "他的票还在 3,等他的收尾")

	participant, err := rolefence.NewParticipantServer(s.DB, RoleFencePending, RoleFencePurge, matchPurgeSecret)
	require.NoError(t, err)
	matchPurge(t, ctx, participant, &rfpb.RoleFenceState{PlayerId: removed, OwnerRevision: 8, Version: 3, HomeZone: 1})
	require.NoError(t, s.CloseCompletedTeamLaunch(ctx, launch))
	require.Equal(t, 1, closed(), "他的收尾释放了票,关单完成")
	require.Equal(t, 2, countRows(t, s, "SELECT COUNT(*) FROM team_launch_role WHERE actor_id=? AND request_high=? AND request_low=? AND state=5", launch.ActorId, launch.RequestHigh, launch.RequestLow))
	require.Empty(t, pendingBlocker(t, ctx, s, live), "在役队友不再被这一局挡住")
}
