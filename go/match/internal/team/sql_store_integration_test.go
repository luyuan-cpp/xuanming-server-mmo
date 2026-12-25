package team

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"shared/authoritysql/sqltest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"match/internal/authority"
	"match/internal/catalog"
	"match/internal/config"
	"match/internal/constants"
	"match/internal/playercontract"
	"match/internal/scope"
	"match/internal/svc"

	battlepb "proto/battle"
	base "proto/common/base"
	dspb "proto/data_service"
	matchpb "proto/match"
	plpb "proto/player_locator"
	teampb "proto/team"
	"schemamigrate"
	"shared/placement"
	"shared/playerredis"
	"shared/rolefence"
	"shared/rolefence/fencetest"
	"shared/roleidentity"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type nativeTeamFixture struct {
	owner  *authority.Store
	store  *Store
	schema string
}

// 随机TiDB库，真实目录P/原账号修订/route与merge片。没有生产guard替身、Redis或外部残留。
func newNativeTeamFixture(t *testing.T) *nativeTeamFixture {
	t.Helper()
	address := os.Getenv("MATCH_IT_TIDB")
	if address == "" {
		if os.Getenv("MATCH_IT_REQUIRE_TIDB") == "1" {
			t.Fatal("缺MATCH_IT_TIDB，Team原生事务验收不得跳过")
		}
		t.Skip("显式设置已核任务所有的MATCH_IT_TIDB数值loopback地址启用隔离TiDB Team事务回归")
	}
	host, portText, err := net.SplitHostPort(address)
	require.NoError(t, err)
	ip := net.ParseIP(host)
	require.NotNil(t, ip)
	require.True(t, ip.IsLoopback())
	port, err := strconv.ParseUint(portText, 10, 16)
	require.NoError(t, err)
	require.NotZero(t, port)
	connection := mysql.NewConfig()
	connection.Net = "tcp"
	connection.Addr = address
	connection.User = "root"
	connection.Timeout, connection.ReadTimeout, connection.WriteTimeout = 3*time.Second, 5*time.Second, 5*time.Second
	connection.Params = map[string]string{"tidb_txn_mode": "'pessimistic'", "transaction_isolation": "'READ-COMMITTED'", "tidb_read_staleness": "0", "tidb_low_resolution_tso": "OFF", "tidb_replica_read": "'leader'", "tidb_read_consistency": "'strict'", "tidb_snapshot": "''"}
	schema := "teamit_" + uuid.NewString()[:8]
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	opts, err := sqltest.OptionsFromEnv(connection.FormatDSN(), schema+"_writer", schema)
	require.NoError(t, err)
	fixture, err := sqltest.New(ctx, t, opts)
	require.NoError(t, err)
	db, err := fixture.OpenSchema(ctx, schema)
	require.NoError(t, err)
	var engine string
	require.NoError(t, db.QueryRow("SELECT VERSION()").Scan(&engine))
	require.Contains(t, strings.ToLower(engine), "tidb")
	tables := []proto.Message{&matchpb.MatchAuthorityTicketRecord{}, &matchpb.MatchNetworkProfileRecord{}, &matchpb.MatchJoinIntentRecord{}, &matchpb.MatchDirectIntentRecord{}, &matchpb.MatchFormationRecord{}, &matchpb.MatchSpectatorRecord{}, &matchpb.MatchSpectatorIntentRecord{}, &matchpb.MatchSpectatorHeadRecord{}, &matchpb.MatchRoleOccupancyRecord{}, &matchpb.MatchRatingRecord{}, &teampb.TeamAuthorityRecord{}, &teampb.TeamMembershipRecord{}, &teampb.TeamInviteIndexRecord{}, &teampb.TeamApplicationIndexRecord{}, &teampb.TeamActionReceiptRecord{}, &teampb.TeamLaunchRecord{}, &teampb.TeamLaunchRoleRecord{}}
	_, err = schemamigrate.Up(ctx, db, schemamigrate.Options{Database: schema, Tables: tables})
	require.NoError(t, err)
	require.NoError(t, rolefence.EnsureSchema(ctx, db))
	require.NoError(t, fixture.GrantProtoTables(ctx, schema, tables))
	require.NoError(t, fixture.GrantTables(ctx, schema, rolefence.TableName))
	db, err = fixture.Open(ctx, schema, 16)
	require.NoError(t, err)
	for player := uint64(1); player <= 16; player++ {
		fencetest.Seed(t, ctx, db, player, fmt.Sprintf("team-original-%d", player), 7)
	}
	owner := &authority.Store{DB: db, Secret: []byte("fixture-only-network-secret-0000000000"), Config: config.GlobalMatchConf{Backend: "tidb", HardLatencyMs: 180, CrossRegionWaitSeconds: 30}, TeamConfig: config.TeamConf{AllowCrossZone: true}}
	require.NoError(t, owner.ConfigureRoleFence(ctx, fencetest.ReplicaReader{DB: db}, fencetest.Admissions{Valid: true}))
	loader := func(_ context.Context, players []uint64) Sessions {
		out := Sessions{}
		for _, player := range players {
			out[player] = SessionOnline
		}
		return out
	}
	return &nativeTeamFixture{owner: owner, store: NewSQLStore(owner, loader, RuleConfig{AllowCrossZone: true}), schema: schema}
}

func (f *nativeTeamFixture) actor(t *testing.T, player uint64) context.Context {
	t.Helper()
	ctx, err := roleidentity.Capture(context.Background(), &dspb.AccountRoleOwnership{Account: fmt.Sprintf("team-original-%d", player), OwnerRevision: 7, Role: &base.AccountSimplePlayer{PlayerId: player}})
	require.NoError(t, err)
	return ctx
}

func fixtureTeamAction(t *testing.T, ctx context.Context, player uint64, kind OpKind, request proto.Message) context.Context {
	t.Helper()
	actor, err := teamActor(ctx, player)
	require.NoError(t, err)
	id, err := uuid.Parse(request.(interface{ GetRequestId() string }).GetRequestId())
	require.NoError(t, err)
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	require.NoError(t, err)
	return context.WithValue(ctx, sqlActionKey{}, &sqlAction{actor: actor, high: binary.BigEndian.Uint64(id[:8]), low: binary.BigEndian.Uint64(id[8:]), method: uint32(kind), payload: payload})
}

func (f *nativeTeamFixture) create(t *testing.T, player, teamID uint64) {
	t.Helper()
	request := &teampb.CreateTeamRequest{RequestId: uuid.NewString()}
	ctx := fixtureTeamAction(t, f.actor(t, player), player, OpCreate, request)
	result, err := f.store.Mutate(ctx, BindCreate(player, teamID), CreateOp(player, teamID, 1))
	require.NoError(t, err)
	require.Equal(t, OutcomeCommitted, result.Outcome)
}

func (f *nativeTeamFixture) inviteAndAccept(t *testing.T, leader, member, teamID uint64) {
	t.Helper()
	invite := &teampb.InviteToTeamRequest{TargetPlayerId: member, ExpectedTeamId: teamID, RequestId: uuid.NewString()}
	ctx := fixtureTeamAction(t, f.actor(t, leader), leader, OpInvite, invite)
	result, err := f.store.Mutate(ctx, BindCaller(leader, teamID), InviteOp(leader, member, 1))
	require.NoError(t, err)
	require.Equal(t, OutcomeCommitted, result.Outcome)
	accept := &teampb.RespondInviteRequest{TeamId: teamID, Accept: true, RequestId: uuid.NewString()}
	ctx = fixtureTeamAction(t, f.actor(t, member), member, OpRespondInvite, accept)
	result, err = f.store.Mutate(ctx, BindTarget(member, teamID), RespondInviteOp(member, true))
	require.NoError(t, err)
	require.Equal(t, OutcomeCommitted, result.Outcome)
}

// 从带原角色的服务入口发起操作，覆盖目标预检、事务内的收件索引和相同 UUID 的重放。
func TestTeamTiDBApplyAndInviteOtherPlayers(t *testing.T) {
	f := newNativeTeamFixture(t)
	h := newServiceHarness(t)
	h.addPlayers(1, 2, 3, 4)
	h.svcCtx.Authority = f.owner
	h.service.store = f.store
	h.service.homeZones = NewAuthorityHomeZone(f.owner, 0)
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 4, 101)
	leader, applicant, invitee := f.actor(t, 1), f.actor(t, 2), f.actor(t, 3)
	_, err := f.store.ReadFree(applicant, 4)
	require.Error(t, err, "私有名册仍只允许原角色自己读")
	wrong := h.service.ApplyJoinTeam(applicant, 2, &teampb.ApplyJoinTeamRequest{RequestId: uuid.NewString(), TargetPlayerId: 101})
	require.Equal(t, ErrNoTeam, wrong.GetErrorMessage().GetId())
	apply := &teampb.ApplyJoinTeamRequest{RequestId: uuid.NewString(), TargetPlayerId: 4}
	for range 2 {
		reply := h.service.ApplyJoinTeam(applicant, 2, apply)
		require.Zero(t, reply.GetErrorMessage().GetId())
		require.NotNil(t, reply.Team)
		require.Zero(t, reply.Team.TeamId, "申请成功不等于已入队")
	}
	view := h.service.GetMyTeam(leader, 1, &teampb.GetMyTeamRequest{}).GetTeam()
	require.Len(t, view.GetApplications(), 1)
	require.Equal(t, uint64(2), view.Applications[0].GetPlayer().GetPlayerId())
	var count int
	require.NoError(t, f.owner.DB.QueryRow("SELECT COUNT(*) FROM team_application_index WHERE applicant_id=? AND team_id=?", 2, 101).Scan(&count))
	require.Equal(t, 1, count)
	invite := &teampb.InviteToTeamRequest{RequestId: uuid.NewString(), ExpectedTeamId: 101, TargetPlayerId: 3}
	for range 2 {
		reply := h.service.InviteToTeam(leader, 1, invite)
		require.Zero(t, reply.GetErrorMessage().GetId())
	}
	inbox := h.service.ListMyInvites(invitee, 3, &teampb.ListMyInvitesRequest{})
	require.Zero(t, inbox.GetErrorMessage().GetId())
	require.Len(t, inbox.Invites, 1)
	require.Equal(t, uint64(101), inbox.Invites[0].GetTeamId())
}

// 入口预检只能以调用者身份读对端队伍编号，不能读取对端私有名册；后续审批和接受仍走真实事务。
func TestTeamTiDBApplyAndInvitePeerMembership(t *testing.T) {
	f := newNativeTeamFixture(t)
	h := newServiceHarness(t)
	h.addPlayers(1, 2, 3, 4)
	h.svcCtx.Authority = f.owner
	h.service.store = f.store
	h.service.homeZones = &fakeHomeZones{zones: map[uint64]uint32{1: 1, 2: 1, 3: 1, 4: 1}}
	f.create(t, 1, 101)

	teamID, err := f.store.sql.peerTeamID(f.actor(t, 2), 2, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(101), teamID)
	teamID, err = f.store.sql.peerTeamID(f.actor(t, 1), 1, 3)
	require.NoError(t, err)
	require.Zero(t, teamID)
	_, err = f.store.sql.peerTeamID(f.actor(t, 2), 1, 3)
	require.ErrorIs(t, err, authority.ErrOriginalPlayer, "不能冒用另一玩家的身份预查")

	apply := &teampb.ApplyJoinTeamRequest{TargetPlayerId: 1, RequestId: uuid.NewString()}
	response := h.service.ApplyJoinTeam(f.actor(t, 2), 2, apply)
	require.Zero(t, response.GetErrorMessage().GetId())
	replay := h.service.ApplyJoinTeam(f.actor(t, 2), 2, apply)
	require.Zero(t, replay.GetErrorMessage().GetId(), "同一请求重放不得新增申请")
	approved := h.service.HandleApplication(f.actor(t, 1), 1, &teampb.HandleApplicationRequest{
		ApplicantId: 2, Approve: true, ExpectedTeamId: 101, RequestId: uuid.NewString(),
	})
	require.Zero(t, approved.GetErrorMessage().GetId())

	invite := &teampb.InviteToTeamRequest{TargetPlayerId: 3, ExpectedTeamId: 101, RequestId: uuid.NewString()}
	response = h.service.InviteToTeam(f.actor(t, 1), 1, invite)
	require.Zero(t, response.GetErrorMessage().GetId())
	accepted := h.service.RespondInvite(f.actor(t, 3), 3, &teampb.RespondInviteRequest{
		TeamId: 101, Accept: true, RequestId: uuid.NewString(),
	})
	require.Zero(t, accepted.GetErrorMessage().GetId())
	snap, err := f.store.ReadFree(f.actor(t, 1), 1)
	require.NoError(t, err)
	require.NotNil(t, FindMember(snap.Record, 2))
	require.NotNil(t, FindMember(snap.Record, 3))

	noTeam := h.service.ApplyJoinTeam(f.actor(t, 4), 4, &teampb.ApplyJoinTeamRequest{TargetPlayerId: 4 + 1, RequestId: uuid.NewString()})
	require.Equal(t, ErrNoTeam, noTeam.GetErrorMessage().GetId())
	alreadyJoined := h.service.InviteToTeam(f.actor(t, 1), 1, &teampb.InviteToTeamRequest{TargetPlayerId: 2, ExpectedTeamId: 101, RequestId: uuid.NewString()})
	require.Equal(t, ErrMemberInTeam, alreadyJoined.GetErrorMessage().GetId())

	// 变更角色归属后，旧会话不能再查询对端索引。
	fencetest.Update(t, context.Background(), f.owner.DB, 4, "buyer", 8, 0)
	_, err = f.store.sql.peerTeamID(f.actor(t, 4), 4, 1)
	require.ErrorIs(t, err, authority.ErrOriginalPlayer)
}

func TestTeamTiDBOriginalUUIDReplayAfterLeaveAndRestart(t *testing.T) {
	f := newNativeTeamFixture(t)
	request := &teampb.CreateTeamRequest{RequestId: uuid.NewString()}
	ctx := fixtureTeamAction(t, f.actor(t, 1), 1, OpCreate, request)
	first, err := f.store.Mutate(ctx, BindCreate(1, 101), CreateOp(1, 101, 1))
	require.NoError(t, err)
	require.Equal(t, OutcomeCommitted, first.Outcome)
	originalEpoch := first.Commit.Indexes[1].Epoch
	// 模拟提交ACK丢失后另一个副本重新发号，但原UUID只能返回原结果。
	replayCtx := fixtureTeamAction(t, f.actor(t, 1), 1, OpCreate, request)
	_, err = f.store.Mutate(replayCtx, BindCreate(1, 202), CreateOp(1, 202, 1))
	require.NoError(t, err)
	replay := replayCtx.Value(sqlActionKey{}).(*sqlAction)
	require.True(t, replay.replayed)
	require.Equal(t, uint64(101), replay.committedResponse.Team.TeamId)
	leave := &teampb.LeaveTeamRequest{ExpectedTeamId: 101, RequestId: uuid.NewString()}
	leaveCtx := fixtureTeamAction(t, f.actor(t, 1), 1, OpLeave, leave)
	left, err := f.store.Mutate(leaveCtx, BindCaller(1, 101), LeaveOp(1))
	require.NoError(t, err)
	require.Greater(t, left.Commit.Indexes[1].Epoch, originalEpoch)
	_, err = f.store.Mutate(fixtureTeamAction(t, f.actor(t, 1), 1, OpCreate, request), BindCreate(1, 303), CreateOp(1, 303, 1))
	require.NoError(t, err)
	restarted := NewSQLStore(f.owner, nil, RuleConfig{AllowCrossZone: true})
	snap, err := restarted.ReadFree(f.actor(t, 1), 1)
	require.NoError(t, err)
	require.Zero(t, snap.PlayerTeamId)
	require.Equal(t, left.Commit.Indexes[1].Epoch, snap.PlayerEpoch)
	var count int
	require.NoError(t, f.owner.DB.QueryRow("SELECT COUNT(*) FROM team_authority WHERE team_id IN(202,303)").Scan(&count))
	require.Zero(t, count)
}

// 名册和回执写进了事务、却没有提交成功:回执不算数,玩家收到的是失败,拿同一个请求号重试照常办成。
// sqlAction 看到 committedResponse 非空就按成功回给玩家,所以没提交之前它必须是空的。
func TestTeamTiDBUncommittedMutationLeavesNoReceipt(t *testing.T) {
	f := newNativeTeamFixture(t)
	ctx := fixtureTeamAction(t, f.actor(t, 1), 1, OpCreate, &teampb.CreateTeamRequest{RequestId: uuid.NewString()})
	action := ctx.Value(sqlActionKey{}).(*sqlAction)
	bind, op := BindCreate(1, 101), CreateOp(1, 101, 1)
	observed, err := loadSQLTeam(ctx, f.owner.DB, 101, false)
	require.NoError(t, err)
	originals, err := mutationOriginals(observed.data, op)
	require.NoError(t, err)
	tx, err := f.owner.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	result, retry, err := f.store.sql.mutateTx(ctx, tx, bind, op, observed, originals, f.store.loadSessions(ctx, observed.data.Record), f.store.cfg)
	require.NoError(t, err)
	require.False(t, retry)
	require.Equal(t, OutcomeCommitted, result.Outcome)
	require.NoError(t, tx.Rollback())
	require.Nil(t, action.committedResponse)

	_, err = f.store.Mutate(ctx, bind, op)
	require.NoError(t, err)
	require.False(t, action.replayed, "上一次整笔回滚了,这次才是首次提交")
	require.Equal(t, uint64(101), action.committedResponse.GetTeam().GetTeamId())
}

// 生死状按这里读到的队伍认队长和成员。读失败必须报错:当成没有队伍,不是队长的人就能自己下战书。
func TestTeamTiDBDuelReadsTheWholeTeamOrFails(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	for player, want := range map[uint64][]uint64{2: {1, 2}, 3: {3}} {
		teamID, leader, members, err := f.owner.LoadTeamMemberIDs(context.Background(), player)
		require.NoError(t, err)
		require.Equal(t, len(want) > 1, teamID == 101)
		require.Equal(t, want[0], leader)
		require.Equal(t, want, members)
	}
	teams, err := f.owner.TeamsOfPlayers(context.Background(), []uint64{2, 3})
	require.NoError(t, err)
	require.Len(t, teams, 1, "3 号没有队伍,不在结果里")
	require.Equal(t, uint64(1), teams[2].GetLeaderId())
	require.ElementsMatch(t, []uint64{1, 2}, teams[2].GetMemberIds())

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err = f.owner.LoadTeamMemberIDs(cancelled, 2)
	require.ErrorIs(t, err, context.Canceled)
	_, err = f.owner.TeamsOfPlayers(cancelled, []uint64{2})
	require.ErrorIs(t, err, context.Canceled)
}

func TestTeamTiDBOldInvitationCannotAuthorizeNewOwner(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	invite := &teampb.InviteToTeamRequest{TargetPlayerId: 2, ExpectedTeamId: 101, RequestId: uuid.NewString()}
	ctx := fixtureTeamAction(t, f.actor(t, 1), 1, OpInvite, invite)
	_, err := f.store.Mutate(ctx, BindCaller(1, 101), InviteOp(1, 2, 1))
	require.NoError(t, err)
	fencetest.Update(t, context.Background(), f.owner.DB, 2, "buyer", 8, 0)
	buyer, err := roleidentity.Capture(context.Background(), &dspb.AccountRoleOwnership{Account: "buyer", OwnerRevision: 8, Role: &base.AccountSimplePlayer{PlayerId: 2}})
	require.NoError(t, err)
	for _, actor := range []context.Context{f.actor(t, 2), buyer} {
		request := &teampb.RespondInviteRequest{TeamId: 101, Accept: true, RequestId: uuid.NewString()}
		_, err = f.store.Mutate(fixtureTeamAction(t, actor, 2, OpRespondInvite, request), BindTarget(2, 101), RespondInviteOp(2, true))
		require.ErrorIs(t, err, authority.ErrOriginalPlayer)
	}
	_, err = f.store.ReadFree(f.actor(t, 2), 2)
	require.ErrorIs(t, err, authority.ErrOriginalPlayer)
	snap, err := f.store.ReadFree(buyer, 2)
	require.NoError(t, err)
	require.Zero(t, snap.PlayerTeamId)
}

func TestTeamTiDBConcurrentAcceptHasOneMembership(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	f.create(t, 3, 303)
	for _, leader := range []uint64{1, 3} {
		teamID := leader * 101
		request := &teampb.InviteToTeamRequest{TargetPlayerId: 2, ExpectedTeamId: teamID, RequestId: uuid.NewString()}
		result, err := f.store.Mutate(fixtureTeamAction(t, f.actor(t, leader), leader, OpInvite, request), BindCaller(leader, teamID), InviteOp(leader, 2, 1))
		require.NoError(t, err)
		require.Equal(t, OutcomeCommitted, result.Outcome)
	}
	start := make(chan struct{})
	var workers sync.WaitGroup
	results := make(chan *MutateResult, 2)
	failures := make(chan error, 2)
	for _, teamID := range []uint64{101, 303} {
		teamID := teamID
		request := &teampb.RespondInviteRequest{TeamId: teamID, Accept: true, RequestId: uuid.NewString()}
		ctx := fixtureTeamAction(t, f.actor(t, 2), 2, OpRespondInvite, request)
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			result, err := f.store.Mutate(ctx, BindTarget(2, teamID), RespondInviteOp(2, true))
			results <- result
			failures <- err
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	committed := 0
	for result := range results {
		if result.Outcome == OutcomeCommitted {
			committed++
		}
	}
	require.Equal(t, 1, committed)
	memberships := 0
	for _, teamID := range []uint64{101, 303} {
		snap, err := f.store.ReadMembers(context.Background(), teamID)
		require.NoError(t, err)
		if FindMember(snap.Record, 2) != nil {
			memberships++
		}
	}
	require.Equal(t, 1, memberships)
}

// 请求截止之后不再提交(docs/design/client-request-ordering.md §6.1 / O11):事务开不出来,名册一个字节都不变。
func TestTeamTiDBExpiredRequestDeadlineWritesNothing(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	request := &teampb.LeaveTeamRequest{ExpectedTeamId: 101, RequestId: uuid.NewString()}
	ctx, cancel := context.WithCancel(fixtureTeamAction(t, f.actor(t, 1), 1, OpLeave, request))
	cancel()
	_, err := f.store.Mutate(ctx, BindCaller(1, 101), LeaveOp(1))
	require.Error(t, err)
	snap, err := f.store.ReadFree(f.actor(t, 1), 1)
	require.NoError(t, err)
	require.Equal(t, uint64(101), snap.PlayerTeamId)
}

// CheckParty:整队成局前的复核。队伍名单读 SQL,在线态读 PlayerRedis。
func TestTeamTiDBCheckParty(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	f.inviteAndAccept(t, 1, 3, 101)
	mr := miniredis.RunT(t)
	playerRedis, err := playerredis.New(playerredis.Config{Addrs: []string{mr.Addr()}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = playerRedis.Close() })
	service := &Service{svcCtx: &svc.ServiceContext{PlayerRedis: playerRedis}, store: f.store}
	setSession := func(player uint64, state plpb.PlayerSessionState) {
		t.Helper()
		raw, err := proto.Marshal(&plpb.PlayerSession{PlayerId: player, State: state})
		require.NoError(t, err)
		require.NoError(t, mr.Set(playercontract.SessionKey(player), string(raw)))
	}
	for _, player := range []uint64{1, 2, 3, 4} {
		setSession(player, plpb.PlayerSessionState_SESSION_STATE_ONLINE)
	}
	ctx := context.Background()
	check := func(teamID uint64, members ...uint64) (uint32, uint64) {
		t.Helper()
		reason, culprit, err := service.CheckParty(ctx, teamID, members)
		require.NoError(t, err)
		return reason, culprit
	}

	reason, culprit := check(101, 1, 2, 3)
	require.Equal(t, constants.PartyEndNone, reason)
	require.Zero(t, culprit)
	reason, _ = check(101, 3, 1, 2)
	require.Equal(t, constants.PartyEndNone, reason, "集合语义,顺序无关")

	reason, _ = check(101, 1, 2)
	require.Equal(t, constants.PartyEndRosterChanged, reason, "队里多了人")
	reason, _ = check(101, 1, 2, 3, 4)
	require.Equal(t, constants.PartyEndRosterChanged, reason, "名单里有人已不在队")
	reason, _ = check(999, 1, 2, 3)
	require.Equal(t, constants.PartyEndRosterChanged, reason, "队伍不存在")

	// 断线等重连的宽限期:放行(没连回来的人会在开局时备战失败)。
	setSession(2, plpb.PlayerSessionState_SESSION_STATE_DISCONNECTING)
	reason, _ = check(101, 1, 2, 3)
	require.Equal(t, constants.PartyEndNone, reason)

	// 明确下线 / 会话已不存在:掉线,带出是谁。
	setSession(2, plpb.PlayerSessionState_SESSION_STATE_OFFLINE)
	reason, culprit = check(101, 1, 2, 3)
	require.Equal(t, constants.PartyEndMemberOffline, reason)
	require.Equal(t, uint64(2), culprit)
	mr.Del(playercontract.SessionKey(2))
	reason, culprit = check(101, 1, 2, 3)
	require.Equal(t, constants.PartyEndMemberOffline, reason)
	require.Equal(t, uint64(2), culprit)

	// 会话读不出来(解析失败):不做失效判定,返回 err 让调用方把这一单本轮搁置。
	require.NoError(t, mr.Set(playercontract.SessionKey(2), "not-a-session"))
	_, _, err = service.CheckParty(ctx, 101, []uint64{1, 2, 3})
	require.Error(t, err)
}

func (f *nativeTeamFixture) profile(t *testing.T, player uint64) {
	t.Helper()
	stamp, err := f.owner.Now(context.Background())
	require.NoError(t, err)
	profile := &matchpb.MatchNetworkProfile{PlanId: uuid.NewString(), SessionBinding: "native-team", Receipts: []*matchpb.NetworkProbeReceipt{{Grant: &matchpb.NetworkProbeGrant{PlayerId: player, PhysicalRegion: 1, ExpiresAtMs: stamp + 120000}, RttMs: 20, SampleCount: 3, MeasuredAtMs: stamp, ExpiresAtMs: stamp + 120000}, {Grant: &matchpb.NetworkProbeGrant{PlayerId: player, PhysicalRegion: 2, ExpiresAtMs: stamp + 120000}, RttMs: 80, SampleCount: 3, MeasuredAtMs: stamp, ExpiresAtMs: stamp + 120000}}}
	require.NoError(t, f.owner.SavePlan(f.actor(t, player), player, profile, stamp+120000))
}

// launchTickets 读一支排队整队的成员票;原件已变化时回 ErrDirectConflict。
func (f *nativeTeamFixture) launchTickets(ctx context.Context, launch *teampb.TeamLaunchRecord) ([]*matchpb.MatchAuthorityTicketRecord, error) {
	groups, err := f.owner.QueuedTeamTickets(ctx, []*teampb.TeamLaunchRecord{launch})
	if err != nil {
		return nil, err
	}
	if groups[0] == nil {
		return nil, authority.ErrDirectConflict
	}
	return groups[0], nil
}

func (f *nativeTeamFixture) queued(t *testing.T, leader, teamID uint64) *teampb.TeamLaunchRecord {
	t.Helper()
	snap, err := f.store.ReadFree(f.actor(t, leader), leader)
	require.NoError(t, err)
	roster := MatchRoster(snap.Record)
	for _, player := range roster {
		f.profile(t, player)
	}
	request := &teampb.StartTeamMatchRequest{BattleConfigId: 1, ExpectedTeamId: teamID, TargetTeamSize: 5, RequestId: uuid.NewString()}
	pinned, launch, err := f.store.sql.createLaunch(f.actor(t, leader), snap, leader, request, uuid.NewString(), roster, 100)
	require.NoError(t, err)
	require.NotNil(t, pinned.Commit)
	require.Equal(t, uint32(2), launch.State)
	return launch
}

func TestTeamTiDBFirstFullLaunchAndPendingSoloUseTheSamePCommitFence(t *testing.T) {
	for _, first := range []string{"solo", "team"} {
		t.Run(first, func(t *testing.T) {
			f := newNativeTeamFixture(t)
			f.create(t, 1, 101)
			f.inviteAndAccept(t, 1, 2, 101)
			f.profile(t, 1)
			f.profile(t, 2)
			actor := f.actor(t, 2)
			profile, _, err := f.owner.Profile(actor, 2)
			require.NoError(t, err)
			join := &matchpb.JoinQueueRequest{RequestId: uuid.NewString(), Mode: matchpb.MatchMode(3), BattleConfigId: 1, NetworkPlanId: profile.PlanId}
			offered := &matchpb.MatchAuthorityTicketRecord{PlayerId: 2, Ticket: uuid.NewString(), RequestId: join.RequestId, Mode: 3, ConfigId: 1, TeamSize: 2, ZoneId: 1}
			if first == "solo" {
				_, _, pending, err := f.owner.PrepareJoin(actor, offered, join, "native-team")
				require.NoError(t, err)
				require.True(t, pending)
			}
			snap, err := f.store.ReadFree(f.actor(t, 1), 1)
			require.NoError(t, err)
			start := &teampb.StartTeamMatchRequest{ExpectedTeamId: 101, BattleConfigId: 1, TargetTeamSize: 2, RequestId: uuid.NewString()}
			_, launch, err := f.store.sql.createLaunch(f.actor(t, 1), snap, 1, start, uuid.NewString(), []uint64{1, 2}, 100)
			if first == "solo" {
				require.ErrorIs(t, err, authority.ErrMatchEntryOccupied)
				require.Nil(t, launch)
				var count int
				require.NoError(t, f.owner.DB.QueryRow("SELECT COUNT(*) FROM team_launch").Scan(&count))
				require.Zero(t, count, "失败的首次整队提交不能留下原launch")
				after, readErr := f.store.ReadFree(f.actor(t, 1), 1)
				require.NoError(t, readErr)
				require.Equal(t, snap.Version, after.Version)
				require.True(t, proto.Equal(snap.Record, after.Record))
				return
			}
			require.NoError(t, err)
			require.Equal(t, uint32(1), launch.State)
			var count int
			require.NoError(t, f.owner.DB.QueryRow("SELECT COUNT(*) FROM match_authority_ticket").Scan(&count))
			require.Zero(t, count, "满队首次原launch与后续Match落票间的真实窗口")
			_, _, _, err = f.owner.PrepareJoin(actor, offered, join, "native-team")
			require.ErrorIs(t, err, authority.ErrMatchEntryOccupied)
			_, err = f.owner.SpectatorIntent(actor, 2, &matchpb.WatchBattleRequest{RequestId: uuid.NewString()})
			require.ErrorIs(t, err, authority.ErrMatchEntryOccupied)
		})
	}
}

func TestTeamTiDBWholeUnitsCrossWaitUnknownAndRecovery(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	f.inviteAndAccept(t, 1, 3, 101)
	f.create(t, 4, 404)
	f.inviteAndAccept(t, 4, 5, 404)
	a, b := f.queued(t, 1, 101), f.queued(t, 4, 404)
	left, err := f.launchTickets(context.Background(), a)
	require.NoError(t, err)
	right, err := f.launchTickets(context.Background(), b)
	require.NoError(t, err)
	group := append(left, right...)
	stamp, err := f.owner.Now(context.Background())
	require.NoError(t, err)
	// 按池读整队:同一 (模式, 模板, 人数档) 的排队整队在同一页里按入队序读出,撮合在内存里成组。
	launches, err := f.owner.PoolTeamLaunches(context.Background(), catalog.Pool{Mode: matchpb.MatchMode_MATCH_MODE_PVE_TEAM, ConfigId: 1, TeamSize: 5}, 64)
	require.NoError(t, err)
	require.Equal(t, []uint64{a.ActorId, b.ActorId}, launchActors(launches))
	occupied, _, err := f.owner.OccupiedPools(context.Background())
	require.NoError(t, err)
	require.Equal(t, map[catalog.Pool]bool{{Mode: matchpb.MatchMode_MATCH_MODE_PVE_TEAM, ConfigId: 1, TeamSize: 5}: true}, occupied, "只有整队在排的池也要读到")
	// 一次读一页整队:各队按名单顺序各归各的;对不上原件的那一支是 nil,不连累别的队。
	stale := proto.Clone(b).(*teampb.TeamLaunchRecord)
	stale.TeamId++
	page, err := f.owner.QueuedTeamTickets(context.Background(), []*teampb.TeamLaunchRecord{a, stale, b})
	require.NoError(t, err)
	require.Len(t, page, 3)
	require.Nil(t, page[1])
	for i, want := range map[int][]uint64{0: {1, 2, 3}, 2: {4, 5}} {
		var players []uint64
		for _, ticket := range page[i] {
			players = append(players, ticket.PlayerId)
		}
		require.Equal(t, want, players)
	}
	formation := &matchpb.MatchFormationRecord{BattleId: 900, OperationId: uuid.NewString(), PhysicalRegion: 2, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), ConfigId: 1}
	require.Error(t, f.owner.ClaimTeamUnits(context.Background(), formation, group, []*teampb.TeamLaunchRecord{a, b}), "全员未等满，队伍失败不重排也不能绕过跨区wait")
	formation.PhysicalRegion = 1
	require.NoError(t, f.owner.ClaimTeamUnits(context.Background(), formation, group, []*teampb.TeamLaunchRecord{a, b}))
	for _, ticket := range group {
		var state uint32
		var battle uint64
		require.NoError(t, f.owner.DB.QueryRow("SELECT state,formation_id FROM match_authority_ticket WHERE player_id=?", ticket.PlayerId).Scan(&state, &battle))
		require.Equal(t, uint32(2), state)
		require.Equal(t, uint64(900), battle)
	}
	stop, pinned, err := f.store.sql.endMatch(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, EndMatchDeadline, stop)
	require.Nil(t, pinned)
	snap, err := f.store.ReadFree(f.actor(t, 1), 1)
	require.NoError(t, err)
	require.True(t, MatchLockActive(snap.Record, stamp+365*24*3600000), "SQL持久launch锁不按TTL复活名册")
	work, err := f.owner.AcquireWork(context.Background(), 900)
	require.NoError(t, err)
	require.NoError(t, f.owner.Finish(context.Background(), work, true))
	_, pinned, err = f.store.sql.endMatch(context.Background(), a)
	require.NoError(t, err)
	require.NotNil(t, pinned.Commit)
	require.Empty(t, pinned.Commit.Decision.Record.MatchLockToken)
}

// 两个副本同时撮合同一个组队池(失联实例与接管实例,或跨机房段与机房段撞车),拿着同一份读页认领同一批整队:只成一局。
// 后到的一方在入场守卫上看到整队原件已带别的 battle_id,整笔回滚,回 ErrMatchEntryOccupied(撮合侧按正常撞车处理,
// 不记排空 HOLD,见 logic.claimOutcomeUnknown);票仍归先提交的那一局,后到的成局行不落库(global-match-hierarchical-pools.md §5.5)。
func TestTeamTiDBSecondClaimOfClaimedUnitsIsRejectedWholly(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	f.inviteAndAccept(t, 1, 3, 101)
	f.create(t, 4, 404)
	f.inviteAndAccept(t, 4, 5, 404)
	a, b := f.queued(t, 1, 101), f.queued(t, 4, 404)
	left, err := f.launchTickets(context.Background(), a)
	require.NoError(t, err)
	right, err := f.launchTickets(context.Background(), b)
	require.NoError(t, err)
	group := append(left, right...)
	formation := func(battle uint64) *matchpb.MatchFormationRecord {
		return &matchpb.MatchFormationRecord{BattleId: battle, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), ConfigId: 1}
	}
	require.NoError(t, f.owner.ClaimTeamUnits(context.Background(), formation(950), group, []*teampb.TeamLaunchRecord{a, b}))
	require.ErrorIs(t, f.owner.ClaimTeamUnits(context.Background(), formation(951), group, []*teampb.TeamLaunchRecord{a, b}), authority.ErrMatchEntryOccupied)
	var count int
	require.NoError(t, f.owner.DB.QueryRow("SELECT COUNT(*) FROM match_formation WHERE battle_id=951").Scan(&count))
	require.Zero(t, count, "后到的一方整笔回滚")
	for _, ticket := range group {
		var state uint32
		var battle uint64
		require.NoError(t, f.owner.DB.QueryRow("SELECT state,formation_id FROM match_authority_ticket WHERE player_id=?", ticket.PlayerId).Scan(&state, &battle))
		require.Equal(t, uint32(2), state)
		require.Equal(t, uint64(950), battle)
	}
}

// 按池读整队不按 home 过滤:七支整队都在同一页,跨 home 能不能成局由撮合与提交点的范围树决定;
// 提交点另核票上的 home 仍是玩家当前归属。
func TestTeamTiDBCrossHomeUnitsShareThePoolAndWaitForScope(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.owner.TeamConfig.AllowCrossZone = false // 隔离夹具分别验证两种已准入规则，不是生产热更新入口。
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	f.inviteAndAccept(t, 1, 3, 101)
	for leader := uint64(4); leader <= 14; leader += 2 {
		f.create(t, leader, 1000+leader)
		f.inviteAndAccept(t, leader, leader+1, 1000+leader)
	}
	for player := uint64(4); player <= 13; player++ {
		f.setHome(t, player, 2)
	}
	anchor := f.queued(t, 1, 101)
	var foreign []*teampb.TeamLaunchRecord
	for leader := uint64(4); leader <= 12; leader += 2 {
		foreign = append(foreign, f.queued(t, leader, 1000+leader))
	}
	same := f.queued(t, 14, 1014)
	left, err := f.launchTickets(context.Background(), anchor)
	require.NoError(t, err)
	launches, err := f.owner.PoolTeamLaunches(context.Background(), catalog.Pool{Mode: matchpb.MatchMode_MATCH_MODE_PVE_TEAM, ConfigId: 1, TeamSize: 5}, 64)
	require.NoError(t, err)
	require.Len(t, launches, 7, "不按 home 过滤,其它 home 的整队也在同一页")
	right, err := f.launchTickets(context.Background(), foreign[0])
	require.NoError(t, err)
	// 跨 home 成局改由范围树双向同意决定(global-match-hierarchical-pools.md D2):两队 home 不同(未分大区,
	// 共同祖先是全服)且都刚入队,没等满放宽到全服的阈值,提交点拒绝。阈值取 10 分钟,测试内不可能等满。
	matchCatalog, err := catalog.New(catalog.Rows{
		Dungeons:  []catalog.DungeonRow{{Id: 1, MaxTeamSize: 5, MonsterCount: 1}},
		PlayModes: []catalog.PlayModeRow{{Id: 1, Mode: matchpb.MatchMode_MATCH_MODE_PVE_TEAM, ConfigId: 1, Enabled: true, TeamSizeMax: 5}},
	})
	require.NoError(t, err)
	require.NoError(t, f.owner.ConfigureMatchCatalog(matchCatalog, scope.Schedule{GroupAfterMs: 600_000, GlobalAfterMs: 600_000}))
	formation := &matchpb.MatchFormationRecord{BattleId: 902, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), ConfigId: 1}
	require.ErrorIs(t, f.owner.ClaimTeamUnits(context.Background(), formation, append(append([]*matchpb.MatchAuthorityTicketRecord(nil), left...), right...), []*teampb.TeamLaunchRecord{anchor, foreign[0]}), authority.ErrScopeWait, "跨 home 的完整组须等满范围阈值")
	var count int
	require.NoError(t, f.owner.DB.QueryRow("SELECT COUNT(*) FROM match_formation WHERE battle_id=902").Scan(&count))
	require.Zero(t, count)
	right, err = f.launchTickets(context.Background(), same)
	require.NoError(t, err)
	// 已排队后route换home，不能用旧投影/旧launch或新当前home补权。
	f.setHome(t, 14, 2)
	require.ErrorIs(t, f.owner.ClaimTeamUnits(context.Background(), formation, append(append([]*matchpb.MatchAuthorityTicketRecord(nil), left...), right...), []*teampb.TeamLaunchRecord{anchor, same}), authority.ErrTeamRoute)
}

// 按池读单排票不按 home 过滤,按入队序一页读出;撮合挑出与锚点同 zone 的四人成组,提交点放行。
func TestTeamTiDBPoolTicketsReadSoloUnitsAcrossHomes(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.owner.TeamConfig.AllowCrossZone = false
	ctx := context.Background()
	var anchor *matchpb.MatchAuthorityTicketRecord
	for player := uint64(1); player <= 10; player++ {
		home := uint32(1)
		if player >= 2 && player <= 6 {
			home = 2
			f.setHome(t, player, 2)
		}
		f.profile(t, player)
		var payload []byte
		require.NoError(t, f.owner.DB.QueryRow("SELECT payload FROM match_network_profile WHERE player_id=?", player).Scan(&payload))
		profile, err := authority.DecodeProfile(payload)
		require.NoError(t, err)
		ticket, created, err := f.owner.Join(f.actor(t, player), &matchpb.MatchAuthorityTicketRecord{PlayerId: player, Ticket: uuid.NewString(), RequestId: uuid.NewString(), Mode: uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), ConfigId: 1, TeamSize: 5, ZoneId: home}, profile.PlanId, profile.SessionBinding)
		require.NoError(t, err)
		require.True(t, created)
		if player == 1 {
			anchor = ticket
		}
	}
	page, err := f.owner.PoolTickets(ctx, catalog.Pool{Mode: matchpb.MatchMode_MATCH_MODE_PVE_TEAM, ConfigId: 1, TeamSize: 5}, authority.PoolCursor{}, 64)
	require.NoError(t, err)
	require.Len(t, page, 10, "其它 home 的单排也在同一页")
	var peers []*matchpb.MatchAuthorityTicketRecord
	for _, ticket := range page {
		if ticket.PlayerId != anchor.PlayerId && ticket.ZoneId == anchor.ZoneId {
			peers = append(peers, ticket)
		}
	}
	require.Len(t, peers, 4)
	formation := &matchpb.MatchFormationRecord{BattleId: 903, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), ConfigId: 1}
	require.NoError(t, f.owner.ClaimTeamUnits(ctx, formation, append([]*matchpb.MatchAuthorityTicketRecord{anchor}, peers...), nil))
}

func TestTeamTiDBFailedFormationRequeuesWholeOriginalUnit(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	f.inviteAndAccept(t, 1, 3, 101)
	f.create(t, 4, 404)
	f.inviteAndAccept(t, 4, 5, 404)
	a, b := f.queued(t, 1, 101), f.queued(t, 4, 404)
	left, err := f.launchTickets(context.Background(), a)
	require.NoError(t, err)
	right, err := f.launchTickets(context.Background(), b)
	require.NoError(t, err)
	group := append(left, right...)
	formation := &matchpb.MatchFormationRecord{BattleId: 901, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), ConfigId: 1}
	require.NoError(t, f.owner.ClaimTeamUnits(context.Background(), formation, group, []*teampb.TeamLaunchRecord{a, b}))
	work, err := f.owner.AcquireWork(context.Background(), 901)
	require.NoError(t, err)
	require.NoError(t, f.owner.Finish(context.Background(), work, false))
	stamp, err := f.owner.Now(context.Background())
	require.NoError(t, err)
	for _, launch := range []*teampb.TeamLaunchRecord{a, b} {
		_, pinned, err := f.store.sql.endMatch(context.Background(), launch)
		require.NoError(t, err)
		require.NotNil(t, pinned.Commit)
		data, err := authority.DecodeTeamLaunch(launch)
		require.NoError(t, err)
		current, err := f.owner.TeamLaunch(f.actor(t, launch.ActorId), launch.ActorId, data.Original.Request.RequestId)
		require.NoError(t, err)
		require.Equal(t, uint32(2), current.State)
		require.Zero(t, current.BattleId)
		require.GreaterOrEqual(t, current.NotBeforeMs, stamp+1000)
		require.Equal(t, launch.Payload, current.Payload)
		tickets, err := f.launchTickets(context.Background(), current)
		require.NoError(t, err)
		for _, ticket := range tickets {
			for _, before := range group {
				if ticket.PlayerId != before.PlayerId {
					continue
				}
				require.Equal(t, before.Ticket, ticket.Ticket)
				require.Equal(t, before.EnqueuedMs, ticket.EnqueuedMs)
				require.Equal(t, before.NetworkProfile, ticket.NetworkProfile)
				require.Equal(t, before.OwnerAccount, ticket.OwnerAccount)
				require.Equal(t, uint32(1), ticket.State)
				require.Zero(t, ticket.FormationId)
			}
		}
		solo, err := f.owner.PoolTickets(context.Background(), catalog.Pool{Mode: matchpb.MatchMode_MATCH_MODE_PVE_TEAM, ConfigId: 1, TeamSize: 5}, authority.PoolCursor{}, 64)
		require.NoError(t, err)
		require.Empty(t, solo, "整队恢复后成员票仍挂在整队上,不进单排页,不能被逐人补位")
	}
}

// 开局失败、出问题的是本队队员:整队当场撤出匹配并带原因通知全队,别的队照常回队(team-backfill-matching.md §2 第 6 条)。
// 收尾之前队员的票先被他自己的状态查询按到期结掉,走同一条路;修复前这一单永远报冲突,全队锁着、排不了下一局。
func TestTeamTiDBFailedFormationWithdrawsTheTeamThatLostAMember(t *testing.T) {
	for _, tc := range []struct {
		name     string
		culprits []uint64
		expired  uint64
		named    []string
	}{
		{name: "member blamed for the failure", culprits: []uint64{2}, named: []string{"2"}},
		{name: "member ticket expired before the team was settled", expired: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeTeamFixture(t)
			ctx := context.Background()
			f.create(t, 1, 101)
			f.inviteAndAccept(t, 1, 2, 101)
			f.inviteAndAccept(t, 1, 3, 101)
			f.create(t, 4, 404)
			f.inviteAndAccept(t, 4, 5, 404)
			a, b := f.queued(t, 1, 101), f.queued(t, 4, 404)
			left, err := f.launchTickets(ctx, a)
			require.NoError(t, err)
			right, err := f.launchTickets(ctx, b)
			require.NoError(t, err)
			formation := &matchpb.MatchFormationRecord{BattleId: 960, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), ConfigId: 1}
			require.NoError(t, f.owner.ClaimTeamUnits(ctx, formation, append(left, right...), []*teampb.TeamLaunchRecord{a, b}))
			work, err := f.owner.AcquireWork(ctx, 960)
			require.NoError(t, err)
			require.NoError(t, f.owner.FinishFailed(ctx, work, tc.culprits))
			if tc.expired != 0 {
				_, err = f.owner.DB.Exec("UPDATE match_authority_ticket SET expires_ms=1 WHERE player_id=?", tc.expired)
				require.NoError(t, err)
				ticket, err := f.owner.Ticket(f.actor(t, tc.expired), tc.expired)
				require.NoError(t, err)
				require.Equal(t, uint32(4), ticket.State)
			}

			launchState := func(launch *teampb.TeamLaunchRecord) uint32 {
				data, err := authority.DecodeTeamLaunch(launch)
				require.NoError(t, err)
				current, err := f.owner.TeamLaunch(f.actor(t, launch.ActorId), launch.ActorId, data.Original.Request.RequestId)
				require.NoError(t, err)
				return current.State
			}
			_, pinned, err := f.store.sql.endMatch(ctx, a)
			require.NoError(t, err)
			require.NotNil(t, pinned.Commit)
			require.Equal(t, teampb.TeamChangeReason_TEAM_CHANGE_REASON_MATCH_QUEUE_CANCELED, pinned.Commit.Decision.Reason)
			require.Equal(t, ErrMemberNotReady, pinned.Commit.Decision.Tip.GetId())
			require.Equal(t, tc.named, pinned.Commit.Decision.Tip.GetParameters())
			require.Empty(t, pinned.Commit.Decision.Record.MatchLockToken)
			require.Equal(t, uint32(5), launchState(a))

			_, pinned, err = f.store.sql.endMatch(ctx, b)
			require.NoError(t, err)
			require.NotNil(t, pinned.Commit)
			require.Equal(t, teampb.TeamChangeReason_TEAM_CHANGE_REASON_MATCH_FAILED, pinned.Commit.Decision.Reason)
			require.Nil(t, pinned.Commit.Decision.Tip)
			require.Equal(t, uint32(2), launchState(b), "别的队不受牵连,照常回队")

			for player, want := range map[uint64]uint32{1: 4, 2: 4, 3: 4, 4: 1, 5: 1} {
				var state uint32
				var battle uint64
				require.NoError(t, f.owner.DB.QueryRow("SELECT state,formation_id FROM match_authority_ticket WHERE player_id=?", player).Scan(&state, &battle))
				require.Equal(t, want, state, "player %d", player)
				require.Zero(t, battle)
			}
			require.Equal(t, uint32(2), f.queued(t, 1, 101).State, "撤单之后原队不用重组就能再排")
		})
	}
}

// setMergedZones 换一份合服映射:真缓存,不 Start,映射什么时候生效由用例自己掌握。映射读取走 data_service,这里不连它。
func (f *nativeTeamFixture) setMergedZones(t *testing.T, merges map[uint32]uint32) {
	t.Helper()
	cache, err := placement.NewMergedZoneCache(context.Background(), func(context.Context) (map[uint32]uint32, error) {
		return merges, nil
	}, placement.MergedZoneCacheOptions{})
	require.NoError(t, err)
	f.owner.BindMergedZones(cache)
}

// launchActors 取一页整队的发起者序列,按读出的顺序。
func launchActors(launches []*teampb.TeamLaunchRecord) []uint64 {
	actors := make([]uint64, 0, len(launches))
	for _, launch := range launches {
		actors = append(actors, launch.ActorId)
	}
	return actors
}

func (f *nativeTeamFixture) setHome(t *testing.T, player uint64, zone uint32) {
	t.Helper()
	_, err := f.owner.DB.Exec("UPDATE role_fence SET home_zone=?,version=version+1 WHERE player_id=?", zone, player)
	require.NoError(t, err)
}

// 别名合服:护栏副本和记录里都是原始区,PlayerHomeZone 不解析,提交点复核两边解析到最终区(5→6→7 这样的链也沿到底)。
func TestTeamTiDBHomeZoneResolvesMergedZone(t *testing.T) {
	f := newNativeTeamFixture(t)
	ctx := context.Background()
	check := func(expected uint32) error {
		t.Helper()
		tx, err := f.owner.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		return f.owner.RequireTeamHomeZoneTx(ctx, tx, 1, expected)
	}
	require.NoError(t, check(1))
	require.ErrorIs(t, check(3), authority.ErrTeamRoute, "没合服,3 区和副本行的 1 区不同区")

	f.setMergedZones(t, map[uint32]uint32{1: 2, 2: 3})
	home, err := f.owner.PlayerHomeZone(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint32(1), home, "写进记录的是原始区,合服不改")
	require.NoError(t, check(1), "合服前记下的原始区继续有效")
	require.NoError(t, check(2))
	require.NoError(t, check(3))
	require.ErrorIs(t, check(9), authority.ErrTeamRoute, "没参与合服的区还是别的区")

	// 组队查归属读的也是目录里的原始区;目录里没有不是故障,缺项交给调用方回 ErrHomeZoneUnknown。
	zones, err := NewAuthorityHomeZone(f.owner, 0).HomeZones(ctx, []uint64{1, 9999})
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint32{1: 1}, zones)

	f.setMergedZones(t, nil)
	require.NoError(t, check(1), "撤销后原始区照样对得上,在途的票不会卡死")
	require.ErrorIs(t, check(3), authority.ErrTeamRoute)
}

// 名册的四个入口:合服后两个原始区算同区,没合服仍然不同区;记录里一直是原始区;
// 撤销合服之后,合服期间留下的申请、邀请按各自的原始区重判,不造出新的跨区成员。
func TestTeamTiDBRosterZoneCheckResolvesMergedZones(t *testing.T) {
	f := newNativeTeamFixture(t)
	deny := NewSQLStore(f.owner, nil, RuleConfig{}) // f.store 允许跨区,这里要验证禁止跨区的判定
	f.create(t, 1, 101)
	f.setHome(t, 2, 2)
	f.setHome(t, 3, 2)
	apply := func(player uint64) *MutateResult {
		t.Helper()
		request := &teampb.ApplyJoinTeamRequest{TargetPlayerId: 1, RequestId: uuid.NewString()}
		result, err := deny.Mutate(fixtureTeamAction(t, f.actor(t, player), player, OpApply, request), BindTarget(player, 101), ApplyOp(player, 2))
		require.NoError(t, err)
		return result
	}
	approve := func(player uint64) *MutateResult {
		t.Helper()
		request := &teampb.HandleApplicationRequest{ApplicantId: player, Approve: true, ExpectedTeamId: 101, RequestId: uuid.NewString()}
		result, err := deny.Mutate(fixtureTeamAction(t, f.actor(t, 1), 1, OpHandleApplication, request), BindCaller(1, 101), HandleApplicationOp(1, player, true))
		require.NoError(t, err)
		return result
	}
	invite := func(player uint64) *MutateResult {
		t.Helper()
		request := &teampb.InviteToTeamRequest{TargetPlayerId: player, ExpectedTeamId: 101, RequestId: uuid.NewString()}
		result, err := deny.Mutate(fixtureTeamAction(t, f.actor(t, 1), 1, OpInvite, request), BindCaller(1, 101), InviteOp(1, player, 2))
		require.NoError(t, err)
		return result
	}
	accept := func(player uint64) *MutateResult {
		t.Helper()
		request := &teampb.RespondInviteRequest{TeamId: 101, Accept: true, RequestId: uuid.NewString()}
		result, err := deny.Mutate(fixtureTeamAction(t, f.actor(t, player), player, OpRespondInvite, request), BindTarget(player, 101), RespondInviteOp(player, true))
		require.NoError(t, err)
		return result
	}
	requireDenied := func(result *MutateResult) {
		t.Helper()
		require.Equal(t, OutcomeRejected, result.Outcome)
		require.Equal(t, ErrCrossZoneDenied, result.Code)
	}

	requireDenied(apply(2))
	requireDenied(invite(3))

	f.setMergedZones(t, map[uint32]uint32{2: 1})
	applied := apply(2)
	require.Equal(t, OutcomeCommitted, applied.Outcome)
	require.Equal(t, uint32(2), findApplication(applied.Commit.Decision.Record, 2).GetZoneId(), "申请记录存原始区")
	invited := invite(3)
	require.Equal(t, OutcomeCommitted, invited.Outcome)
	require.Equal(t, uint32(2), findInvite(invited.Commit.Decision.Record, 3).GetZoneId(), "邀请记录存原始区")

	f.setMergedZones(t, nil)
	requireDenied(approve(2))
	requireDenied(accept(3))

	f.setMergedZones(t, map[uint32]uint32{2: 1})
	approved := approve(2)
	require.Equal(t, OutcomeCommitted, approved.Outcome)
	require.Equal(t, uint32(2), FindMember(approved.Commit.Decision.Record, 2).GetZoneId(), "成员记录存原始区")
	accepted := accept(3)
	require.Equal(t, OutcomeCommitted, accepted.Outcome)
	require.Equal(t, uint32(1), accepted.Commit.Decision.Record.GetZoneId(), "队伍的区不改写")
	view, ok := viewFromCommit(accepted.Commit, 3, nil, f.owner.MergedZones())
	require.True(t, ok)
	require.Equal(t, uint32(1), view.GetZoneId())
	for _, member := range view.GetMembers() {
		require.Equal(t, uint32(1), member.GetZoneId(), "给客户端的是最终区")
	}
}

// 开战原件在 launch 诞生时判一次同区,记路由行上的原始区(不是玩家当前位置的物理 zone)。
// 名单跨两个原始区、禁止跨区时:没合服回业务拒绝,不留任何东西;合服后放行。撤销合服之后再开战和「没合服」是同一条路径。
func TestTeamTiDBStartLaunchRequiresSameFinalZone(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.owner.TeamConfig.AllowCrossZone = false
	ctx := context.Background()
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	f.setHome(t, 2, 2)
	f.profile(t, 1)
	f.profile(t, 2)
	start := func() (*Snapshot, *PinnedResult, *teampb.TeamLaunchRecord) {
		t.Helper()
		snap, err := f.store.ReadFree(f.actor(t, 1), 1)
		require.NoError(t, err)
		request := &teampb.StartTeamMatchRequest{ExpectedTeamId: 101, BattleConfigId: 1, TargetTeamSize: 5, RequestId: uuid.NewString()}
		pinned, launch, err := f.store.sql.createLaunch(f.actor(t, 1), snap, 1, request, uuid.NewString(), MatchRoster(snap.Record), 100)
		require.NoError(t, err)
		return snap, pinned, launch
	}

	snap, pinned, launch := start()
	require.Equal(t, ErrCrossZoneDenied, pinned.Code)
	require.Nil(t, pinned.Commit)
	require.Nil(t, launch)
	var count int
	require.NoError(t, f.owner.DB.QueryRow("SELECT COUNT(*) FROM team_launch").Scan(&count))
	require.Zero(t, count, "被拒的开战不留原 launch")
	after, err := f.store.ReadFree(f.actor(t, 1), 1)
	require.NoError(t, err)
	require.Equal(t, snap.Version, after.Version, "名册和开战锁都没动")
	require.True(t, proto.Equal(snap.Record, after.Record))

	f.setMergedZones(t, map[uint32]uint32{2: 1})
	_, pinned, launch = start()
	require.NotNil(t, pinned.Commit)
	require.Equal(t, uint32(2), launch.State)
	data, err := authority.DecodeTeamLaunch(launch)
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint32{1: 1, 2: 2}, data.Original.Zones, "原件记原始区")
	tickets, err := f.launchTickets(ctx, launch)
	require.NoError(t, err)
	for _, ticket := range tickets {
		require.Equal(t, data.Original.Zones[ticket.PlayerId], ticket.ZoneId, "票上是原始区")
	}
}

// 合服提交时已经在队列里的整队:提交点按最终区判范围,不用重新排队;维护循环不报错。
func TestTeamTiDBQueuedUnitsCrossTheMergeWithoutRequeue(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.owner.TeamConfig.AllowCrossZone = false
	ctx := context.Background()
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	f.inviteAndAccept(t, 1, 3, 101)
	f.create(t, 4, 404)
	f.inviteAndAccept(t, 4, 5, 404)
	for _, player := range []uint64{4, 5} {
		f.setHome(t, player, 2)
	}
	a, b := f.queued(t, 1, 101), f.queued(t, 4, 404)
	left, err := f.launchTickets(ctx, a)
	require.NoError(t, err)
	right, err := f.launchTickets(ctx, b)
	require.NoError(t, err)
	group := append(left, right...)
	matchCatalog, err := catalog.New(catalog.Rows{
		Dungeons:  []catalog.DungeonRow{{Id: 1, MaxTeamSize: 5, MonsterCount: 1}},
		PlayModes: []catalog.PlayModeRow{{Id: 1, Mode: matchpb.MatchMode_MATCH_MODE_PVE_TEAM, ConfigId: 1, Enabled: true, TeamSizeMax: 5}},
	})
	require.NoError(t, err)
	require.NoError(t, f.owner.ConfigureMatchCatalog(matchCatalog, scope.Schedule{GroupAfterMs: 600_000, GlobalAfterMs: 600_000}))
	formation := &matchpb.MatchFormationRecord{BattleId: 905, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), ConfigId: 1}
	require.ErrorIs(t, f.owner.ClaimTeamUnits(ctx, formation, group, []*teampb.TeamLaunchRecord{a, b}), authority.ErrScopeWait, "没合服:两个区要等满放宽阈值")

	f.setMergedZones(t, map[uint32]uint32{2: 1})
	for _, launch := range []*teampb.TeamLaunchRecord{a, b} {
		closed, err := f.owner.MaintainQueuedTeam(ctx, launch)
		require.NoError(t, err)
		require.False(t, closed)
	}
	require.NoError(t, f.owner.ClaimTeamUnits(ctx, formation, group, []*teampb.TeamLaunchRecord{a, b}), "合服后算同一个 zone,在途的票不用重排")
	for _, ticket := range right {
		var zone uint32
		require.NoError(t, f.owner.DB.QueryRow("SELECT zone_id FROM match_authority_ticket WHERE player_id=?", ticket.PlayerId).Scan(&zone))
		require.Equal(t, uint32(2), zone, "历史行不改写")
	}
}

// 撤销合服留下的跨原始区 unit:在途的走完这一局,维护、成局、失败重排都不报错、不卡死(docs/ops/merge-zone-runbook.md §7)。
func TestTeamTiDBUnmergeLeavesInFlightUnitsRunning(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.owner.TeamConfig.AllowCrossZone = false
	ctx := context.Background()
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	f.inviteAndAccept(t, 1, 3, 101)
	f.create(t, 4, 404)
	f.inviteAndAccept(t, 4, 5, 404)
	f.setHome(t, 3, 2)
	f.setMergedZones(t, map[uint32]uint32{2: 1})
	a, b := f.queued(t, 1, 101), f.queued(t, 4, 404)

	f.setMergedZones(t, nil)
	closed, err := f.owner.MaintainQueuedTeam(ctx, a)
	require.NoError(t, err, "映射变化不能让维护循环报错")
	require.False(t, closed, "也不拆队、不撤单")

	left, err := f.launchTickets(ctx, a)
	require.NoError(t, err)
	right, err := f.launchTickets(ctx, b)
	require.NoError(t, err)
	formation := &matchpb.MatchFormationRecord{BattleId: 906, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM), ConfigId: 1}
	require.NoError(t, f.owner.ClaimTeamUnits(ctx, formation, append(left, right...), []*teampb.TeamLaunchRecord{a, b}), "票上的原始区和路由行照样对得上")
	work, err := f.owner.AcquireWork(ctx, 906)
	require.NoError(t, err)
	require.NoError(t, f.owner.Finish(ctx, work, false))
	_, pinned, err := f.store.sql.endMatch(ctx, a)
	require.NoError(t, err)
	require.NotNil(t, pinned.Commit, "这一局失败,整队原样回队列")
	data, err := authority.DecodeTeamLaunch(a)
	require.NoError(t, err)
	current, err := f.owner.TeamLaunch(f.actor(t, 1), 1, data.Original.Request.RequestId)
	require.NoError(t, err)
	require.Equal(t, uint32(2), current.State)
}

// 满队直接开战:prepared 原件跨过撤销合服,提交点核对的是原件里的原始区,不重判同区。
func TestTeamTiDBFullLaunchReservesWithOriginalZones(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.owner.TeamConfig.AllowCrossZone = false
	ctx := context.Background()
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	f.setHome(t, 2, 2)
	f.setMergedZones(t, map[uint32]uint32{2: 1})
	f.profile(t, 1)
	f.profile(t, 2)
	snap, err := f.store.ReadFree(f.actor(t, 1), 1)
	require.NoError(t, err)
	request := &teampb.StartTeamMatchRequest{ExpectedTeamId: 101, BattleConfigId: 1, TargetTeamSize: 2, RequestId: uuid.NewString()}
	_, launch, err := f.store.sql.createLaunch(f.actor(t, 1), snap, 1, request, uuid.NewString(), MatchRoster(snap.Record), 100)
	require.NoError(t, err)
	require.Equal(t, uint32(1), launch.State)
	data, err := authority.DecodeTeamLaunch(launch)
	require.NoError(t, err)

	f.setMergedZones(t, nil)
	mode := uint32(matchpb.MatchMode_MATCH_MODE_PVE_TEAM)
	formation := &matchpb.MatchFormationRecord{BattleId: 907, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: mode, ConfigId: 1}
	var group []*matchpb.MatchAuthorityTicketRecord
	for _, member := range data.Members {
		player := member.Original.PlayerId
		group = append(group, &matchpb.MatchAuthorityTicketRecord{PlayerId: player, Ticket: member.Ticket, RequestId: formation.OperationId, Mode: mode, ConfigId: 1, TeamSize: 2, TeamId: 101, OwnerAccount: member.Original.OwnerAccount, OwnerRevision: member.Original.OwnerRevision, ZoneId: data.Original.Zones[player]})
	}
	reserved, err := f.owner.ReserveTeamLaunch(ctx, launch, formation, group)
	require.NoError(t, err)
	require.Equal(t, uint64(907), reserved.BattleId)
}

func TestTeamTiDBFrozenRoleRejectsBeforeMembership(t *testing.T) {
	f := newNativeTeamFixture(t)
	fencetest.Update(t, context.Background(), f.owner.DB, 1, "team-original-1", 7, 901)
	request := &teampb.CreateTeamRequest{RequestId: uuid.NewString()}
	ctx := fixtureTeamAction(t, f.actor(t, 1), 1, OpCreate, request)
	_, err := f.store.Mutate(ctx, BindCreate(1, 101), CreateOp(1, 101, 1))
	require.ErrorIs(t, err, authority.ErrOriginalPlayer)
	var count int
	require.NoError(t, f.owner.DB.QueryRow("SELECT COUNT(*) FROM team_membership").Scan(&count))
	require.Zero(t, count)
}

func TestTeamTiDBMemberCancelClosesWholeUnitAndOldReplayCannotCancelNew(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	old := f.queued(t, 1, 101)
	tickets, err := f.launchTickets(context.Background(), old)
	require.NoError(t, err)
	var memberTicket *matchpb.MatchAuthorityTicketRecord
	for _, ticket := range tickets {
		if ticket.PlayerId == 2 {
			memberTicket = ticket
		}
	}
	members, err := f.owner.CancelTeamQueueForActor(f.actor(t, 2), 2, memberTicket)
	require.NoError(t, err)
	require.ElementsMatch(t, []uint64{1, 2}, members)
	for _, ticket := range tickets {
		var state uint32
		require.NoError(t, f.owner.DB.QueryRow("SELECT state FROM match_authority_ticket WHERE player_id=?", ticket.PlayerId).Scan(&state))
		require.Equal(t, uint32(4), state)
	}
	current := f.queued(t, 1, 101)
	require.NotEqual(t, old.RequestLow, current.RequestLow)
	members, err = f.owner.CancelTeamLaunchForActor(f.actor(t, 1), 1, old)
	require.NoError(t, err)
	require.Empty(t, members)
	currentTickets, err := f.launchTickets(context.Background(), current)
	require.NoError(t, err)
	require.Len(t, currentTickets, 2)
	for _, ticket := range currentTickets {
		require.Equal(t, uint32(1), ticket.State)
	}
}

func TestTeamTiDBPreparedLaunchCapturesOnlyOriginalSpectatorAndResumesWholeQueue(t *testing.T) {
	f := newNativeTeamFixture(t)
	f.create(t, 1, 101)
	f.inviteAndAccept(t, 1, 2, 101)
	var group []*matchpb.MatchAuthorityTicketRecord
	for _, player := range []uint64{4, 5} {
		f.profile(t, player)
		profile, _, err := f.owner.Profile(context.Background(), player)
		require.NoError(t, err)
		ticket, _, err := f.owner.Join(f.actor(t, player), &matchpb.MatchAuthorityTicketRecord{PlayerId: player, Ticket: uuid.NewString(), RequestId: uuid.NewString(), Mode: 3, ConfigId: 1, TeamSize: 2}, profile.PlanId, profile.SessionBinding)
		require.NoError(t, err)
		group = append(group, ticket)
	}
	room := &matchpb.MatchFormationRecord{BattleId: 930, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: 3, ConfigId: 1}
	require.NoError(t, f.owner.Claim(context.Background(), room, group))
	work, err := f.owner.AcquireWork(context.Background(), room.BattleId)
	require.NoError(t, err)
	require.NoError(t, f.owner.Finish(context.Background(), work, true))
	room, err = f.owner.Formation(context.Background(), room.BattleId)
	require.NoError(t, err)
	watch := &matchpb.WatchBattleRequest{RequestId: uuid.NewString()}
	_, err = f.owner.SpectatorIntent(f.actor(t, 1), 1, watch)
	require.NoError(t, err)
	add := &battlepb.AddObserverRequest{Routing: &battlepb.BattleRouting{SessionId: 1, GateNodeId: 1, GateInstanceId: uuid.NewString(), ZoneId: 1}}
	original, err := f.owner.BeginSpectator(f.actor(t, 1), 1, watch, room, add)
	require.NoError(t, err)
	ok, err := f.owner.AdvanceSpectator(f.actor(t, 1), original, 2)
	require.NoError(t, err)
	require.True(t, ok)
	snap, err := f.store.ReadFree(f.actor(t, 1), 1)
	require.NoError(t, err)
	f.profile(t, 1)
	f.profile(t, 2)
	request := &teampb.StartTeamMatchRequest{ExpectedTeamId: 101, BattleConfigId: 1, TargetTeamSize: 5, RequestId: uuid.NewString()}
	_, launch, err := f.store.sql.createLaunch(f.actor(t, 1), snap, 1, request, uuid.NewString(), []uint64{1, 2}, 100)
	require.NoError(t, err)
	require.Equal(t, uint32(1), launch.State)
	data, err := authority.DecodeTeamLaunch(launch)
	require.NoError(t, err)
	require.Len(t, data.SpectatorExits, 1)
	require.Equal(t, watch.RequestId, data.SpectatorExits[0].OperationId)
	require.Equal(t, uint32(3), data.SpectatorExits[0].State)
	require.ErrorIs(t, f.owner.EnqueuePreparedTeamLaunch(context.Background(), launch), authority.ErrSpectatorBusy)
	// 模拟原Remove已获正证明；新Watch的首次head也不能穿过prepared到queued的间隙。
	ok, err = f.owner.AdvanceSpectator(context.Background(), data.SpectatorExits[0], 5)
	require.NoError(t, err)
	require.True(t, ok)
	later := &matchpb.WatchBattleRequest{RequestId: uuid.NewString()}
	_, err = f.owner.SpectatorIntent(f.actor(t, 1), 1, later)
	require.ErrorIs(t, err, authority.ErrMatchEntryOccupied)
	_, err = f.owner.BeginSpectator(f.actor(t, 1), 1, later, room, add)
	require.ErrorIs(t, err, authority.ErrSpectatorBusy)
	require.NoError(t, f.owner.EnqueuePreparedTeamLaunch(context.Background(), launch))
	queued, err := f.owner.TeamLaunch(f.actor(t, 1), 1, request.RequestId)
	require.NoError(t, err)
	require.Equal(t, uint32(2), queued.State)
	tickets, err := f.launchTickets(context.Background(), queued)
	require.NoError(t, err)
	require.Len(t, tickets, 2)
	_, err = f.owner.CancelTeamLaunchForActor(f.actor(t, 1), 1, queued)
	require.NoError(t, err)
	_, err = f.owner.SpectatorIntent(f.actor(t, 1), 1, later)
	require.NoError(t, err)
	current, err := f.owner.BeginSpectator(f.actor(t, 1), 1, later, room, add)
	require.NoError(t, err)
	closed, err := f.owner.SpectatorExitClosed(context.Background(), data.SpectatorExits[0])
	require.NoError(t, err)
	require.True(t, closed)
	actual, err := f.owner.SpectatorForActor(f.actor(t, 1), 1, later.RequestId)
	require.NoError(t, err)
	require.True(t, proto.Equal(current, actual), "旧Start只查原history终态，不清退新watch")
}
