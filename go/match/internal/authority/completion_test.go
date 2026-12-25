package authority

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"
	inboxpb "proto/player_inbox"
	"shared/inboxcontract"
	"shared/serviceauth"
)

func completeResult() *kafkapb.BattleResultEvent {
	return &kafkapb.BattleResultEvent{
		BattleId: 901, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN,
		SettlementFormatVersion: 1,
		Teams:                   []*kafkapb.BattleResultTeam{{TeamIndex: 0, PlayerIds: []uint64{11}}, {TeamIndex: 1, PlayerIds: []uint64{22}}},
		Settlements: []*battlepb.BattleSettlementData{
			{BattleId: 901, PlayerId: 11, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN, PlayerTeamIndex: 0, GoldGain: 5, ExpGain: 8, Health: 100,
				ItemsConsumed: []*battlepb.BattleItemEntry{{ItemTableId: 31, Count: 1}}, ItemsGained: []*battlepb.BattleItemEntry{{ItemTableId: 32, Count: 2}},
				Pets: []*battlepb.BattlePetSettlementData{{PetId: 41, Health: 50, Mana: 20}}, DefeatedMonsters: []*battlepb.BattleMonsterDefeat{{MonsterConfigId: 51, Count: 1}}},
			{BattleId: 901, PlayerId: 22, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN, PlayerTeamIndex: 1, Health: 25},
		},
	}
}

func resultBytes(t *testing.T, e *kafkapb.BattleResultEvent) []byte {
	t.Helper()
	raw, err := proto.Marshal(e)
	require.NoError(t, err)
	return raw
}

const terminalFixtureSecret = "fixture-only-battle-inbox-outcome-secret-000000000"

func terminalResultFixture(t *testing.T, s *Store, expired bool) (*pb.MatchFormationRecord, *pb.CommitBattleOutcomeRequest) {
	deadlineDelta := int64(300000)
	if expired {
		deadlineDelta = -int64(terminalOutcomeGraceMs) - 1000
	}
	return terminalResultFixtureWithDeadline(t, s, deadlineDelta)
}

func terminalResultFixtureWithDeadline(t *testing.T, s *Store, deadlineDelta int64) (*pb.MatchFormationRecord, *pb.CommitBattleOutcomeRequest) {
	t.Helper()
	ctx := context.Background()
	a, b := testJoin(t, s, 11), testJoin(t, s, 22)
	stamp, err := s.Now(ctx)
	require.NoError(t, err)
	f := &pb.MatchFormationRecord{BattleId: 901, OperationId: "terminal-original-op", State: 1, TargetNodeId: 7, TargetInstanceId: "10000000-0000-4000-8000-000000000007", TargetEndpoint: "127.0.0.1:1", PhysicalRegion: 1, Mode: 3, ConfigId: 1, CreatedMs: stamp - 2000, DeadlineMs: stamp + 300000, RetryAtMs: stamp - 2000, Members: []*pb.MatchFormationMember{{PlayerId: 11, Ticket: a.Ticket}, {PlayerId: 22, Ticket: b.Ticket}}}
	f.CreatedMs = stamp - terminalOutcomeGraceMs - 2000
	f.DeadlineMs = uint64(int64(stamp) + deadlineDelta)
	f.RetryAtMs = f.CreatedMs
	members, err := proto.Marshal(&pb.MatchFormationRecord{Members: f.Members})
	require.NoError(t, err)
	_, err = s.DB.ExecContext(ctx, "INSERT INTO match_formation("+formationColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", f.BattleId, f.OperationId, f.State, f.PhysicalRegion, f.TargetNodeId, f.TargetInstanceId, f.TargetEndpoint, f.Mode, f.ConfigId, members, []byte{}, f.CreatedMs, f.DeadlineMs, f.RetryAtMs, []byte{}, false, []byte{}, uint32(0), uint32(0), "", uint32(0), false, f.ReleaseTrack, []byte{}, uint32(0), []byte{}, []byte{}, false, []byte{}, uint32(0), []byte{}, uint32(0))
	require.NoError(t, err)
	for _, r := range []*pb.MatchAuthorityTicketRecord{a, b} {
		_, err = s.DB.ExecContext(ctx, "UPDATE match_authority_ticket SET owner_account=?,owner_revision=1,state=2,formation_id=901 WHERE player_id=? AND ticket=?", "original-owner", r.PlayerId, r.Ticket)
		require.NoError(t, err)
	}
	work, err := s.AcquireWork(ctx, f.BattleId)
	require.NoError(t, err)
	request := &battlepb.CreateBattleRequest{BattleId: f.BattleId, PlacementOperationId: f.OperationId, TargetInstanceId: f.TargetInstanceId, BattleConfigId: f.ConfigId, MatchMode: f.Mode, OutcomeProtocolVersion: 1, CreatedAtMs: f.CreatedMs, DeadlineMs: f.DeadlineMs, Players: []*battlepb.BattlePlayerSnapshot{{PlayerId: 11, TeamIndex: 0}, {PlayerId: 22, TeamIndex: 1}}}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	require.NoError(t, err)
	_, err = s.SaveSupportedIntent(ctx, work, raw, &battlepb.QueryBattleCreationResponse{State: battlepb.BattleCreationState_BATTLE_CREATION_ABSENT, TargetInstanceId: f.TargetInstanceId, SupportedOutcomeProtocolVersion: 1})
	require.NoError(t, err)
	f, err = s.Formation(ctx, f.BattleId)
	require.NoError(t, err)
	e := completeResult()
	e.MatchMode = f.Mode
	e.BattleConfigId = f.ConfigId
	e.FinishedAtMs = stamp
	return f, &pb.CommitBattleOutcomeRequest{BattleId: f.BattleId, PlacementOperationId: f.OperationId, TargetInstanceId: f.TargetInstanceId, RawResultPayload: resultBytes(t, e)}
}

func TestTerminalResultRejectsLegacyAndNestedUnknownBeforeSQL(t *testing.T) {
	e := completeResult()
	e.MatchMode = 3
	e.BattleConfigId = 1
	e.FinishedAtMs = 20
	create := &battlepb.CreateBattleRequest{BattleId: 901, PlacementOperationId: "op", TargetInstanceId: "uuid", OutcomeProtocolVersion: 1, MatchMode: 3, BattleConfigId: 1, CreatedAtMs: 1, DeadlineMs: 30, Players: []*battlepb.BattlePlayerSnapshot{{PlayerId: 11, TeamIndex: 0}, {PlayerId: 22, TeamIndex: 1}}}
	b, err := proto.Marshal(create)
	require.NoError(t, err)
	f := &pb.MatchFormationRecord{BattleId: 901, OperationId: "op", TargetInstanceId: "uuid", Mode: 3, ConfigId: 1, CreatedMs: 1, DeadlineMs: 30, OutcomeProtocolVersion: 1, PreflightSupportedVersion: 1, PreflightInstanceId: "uuid", CreateRequest: b, Members: []*pb.MatchFormationMember{{PlayerId: 11}, {PlayerId: 22}}}
	require.NoError(t, validateTerminalResult(f, e, resultBytes(t, e)))
	missing := proto.Clone(e).(*kafkapb.BattleResultEvent)
	missing.Teams, missing.Settlements = missing.Teams[:1], missing.Settlements[:1]
	require.NoError(t, validateCompletion(missing, resultBytes(t, missing)), "旧归档允许保留内部自洽的完整原件")
	require.Error(t, validateTerminalResult(f, missing, resultBytes(t, missing)), "不能以结果自身的单人全集替代原Create的两人全集")
	f.PreflightSupportedVersion = 0
	require.Error(t, validateTerminalResult(f, e, resultBytes(t, e)))
	f.PreflightSupportedVersion = 1
	f.AdoptedOutcomeObserved = true
	require.Error(t, validateTerminalResult(f, e, resultBytes(t, e)), "实际观察adopted0不能借preflight1追认")
	f.AdoptedOutcomeProtocolVersion = 1
	require.NoError(t, validateTerminalResult(f, e, resultBytes(t, e)))
	f.AdoptedOutcomeObserved = false
	f.AdoptedOutcomeProtocolVersion = 0
	e.Settlements[0].Pets[0].ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 199, protowire.VarintType), 1))
	require.Error(t, validateTerminalResult(f, e, resultBytes(t, e)), "嵌套未知语义不得提交为可执行COMPLETE")
	// 旧Kafka仅保存来源，因此同样未知字段仍可完整归档。
	require.NoError(t, validateCompletion(e, resultBytes(t, e)))
	e = completeResult()
	e.MatchMode = 3
	e.BattleConfigId = 1
	e.FinishedAtMs = 20
	for i := 0; i < 4000; i++ {
		e.Settlements[0].ItemsGained = append(e.Settlements[0].ItemsGained, &battlepb.BattleItemEntry{ItemTableId: uint32(i + 1), Count: 1})
	}
	// 全部字段均已知，证明单人16KiB限制本身，而非借未知字段拒绝。
	require.ErrorContains(t, validateTerminalResult(f, e, resultBytes(t, e)), "Inbox payload limit")
}

// padSettlementTo 把个人结算补到确定性序列化恰好 size 字节:{item_table_id:1,count:1} 的掉落每项 6 字节,
// 余下不足 6 字节的把前几项 count 改成 128(varint 1 字节变 2 字节,整项多 1 字节)逐字节补齐。
func padSettlementTo(t *testing.T, s *battlepb.BattleSettlementData, size int) {
	t.Helper()
	marshaled := func() int {
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(s)
		require.NoError(t, err)
		return len(body)
	}
	base := marshaled()
	require.GreaterOrEqual(t, size, base+30, "补齐需要至少 5 项掉落")
	entries, gap := (size-base)/6, (size-base)%6
	for i := 0; i < entries; i++ {
		count := uint64(1)
		if i < gap {
			count = 128
		}
		s.ItemsGained = append(s.ItemsGained, &battlepb.BattleItemEntry{ItemTableId: 1, Count: count})
	}
	require.Equal(t, size, marshaled())
}

// 2026-10-30(评审 B-3):个人结算的上限只读 Inbox 的 proto 类型规格(shared/inboxcontract),与收件箱的原件校验同一来源;
// 恰好 16384 字节可以提交 COMPLETE,16385 字节整局拒绝。
func TestTerminalPersonalSettlementLimitIsInboxProtoLimit(t *testing.T) {
	limit, ok := inboxcontract.MaxPayloadBytes(inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_BATTLE_SETTLEMENT)
	require.True(t, ok)
	require.Equal(t, 16384, limit, "Inbox 的 Battle 载荷上限是 16KiB")
	for _, size := range []int{limit, limit + 1} {
		e := completeResult()
		padSettlementTo(t, e.Settlements[0], size)
		err := validateTerminalPayload(e, resultBytes(t, e))
		if size <= limit {
			require.NoError(t, err, "恰好 %d 字节可以整份入 Inbox", size)
			continue
		}
		require.ErrorContains(t, err, "Inbox payload limit")
	}
}

// 2026-11-05 起原件校验失败后还会复读一次既有终局(原件永久不合格、但已有 ABORT 时要回 ABORT,见 CommitBattleOutcome),
// 所以这里的库换成连不上的库:复读失败时,永久不合格的原件仍按原件冲突分类,不被读失败改判成「存储故障」。
// 缺身份的请求查不到属于哪一局,零值 DB 也不碰。
func TestTerminalPureOriginalErrorsStayTypedWhenStoreUnreachable(t *testing.T) {
	for _, edit := range []func(*kafkapb.BattleResultEvent){
		func(e *kafkapb.BattleResultEvent) { e.SettlementFormatVersion = 0; e.Settlements = nil },
		func(e *kafkapb.BattleResultEvent) { e.Settlements[0].PlayerId = 0 },
		func(e *kafkapb.BattleResultEvent) {
			e.Settlements[0].Pets[0].ProtoReflect().SetUnknown([]byte{0xf8, 0x07, 0x01})
		},
		func(e *kafkapb.BattleResultEvent) { e.FledPlayerIds = []uint64{999} },
	} {
		event := completeResult()
		edit(event)
		s := &Store{DB: unreachableDB(t)}
		req := &pb.CommitBattleOutcomeRequest{BattleId: 901, PlacementOperationId: "original", TargetInstanceId: "original", RawResultPayload: resultBytes(t, event)}
		_, err := s.CommitBattleOutcome(context.Background(), req)
		require.ErrorIs(t, err, ErrBattleOutcomeOriginal)
		require.ErrorIs(t, err, errUnreachableStore, "确实去复读过既有终局")
	}
	s := &Store{DB: new(sql.DB)}
	_, err := s.CommitBattleOutcome(context.Background(), &pb.CommitBattleOutcomeRequest{BattleId: 901, RawResultPayload: resultBytes(t, completeResult())})
	require.ErrorIs(t, err, ErrBattleOutcomeOriginal, "缺 operation / 实例身份,不碰 SQL 直接拒绝")
}

func TestTerminalTiDBCompleteKeepsBothOutboxesAndReplayBytes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, r := terminalResultFixture(t, s, false)
	d, err := s.CommitBattleOutcome(ctx, r)
	require.NoError(t, err)
	require.Equal(t, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE, d)
	d, err = s.CommitBattleOutcome(ctx, r)
	require.NoError(t, err)
	require.Equal(t, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE, d)
	changed := proto.Clone(r).(*pb.CommitBattleOutcomeRequest)
	changed.RawResultPayload = append(changed.RawResultPayload, 0xF8, 0x07, 0x01)
	_, err = s.CommitBattleOutcome(ctx, changed)
	require.Error(t, err, "同语义另字节不能重算替换")
	var pending int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_completion WHERE decision=1 AND result_published=0").Scan(&pending))
	require.Equal(t, 1, pending)
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE dispatch_state=1 AND owner_account='original-owner' AND owner_revision=1 AND issued_at_ms>0").Scan(&pending))
	require.Equal(t, 2, pending)
}

func TestTerminalTiDBObservedZeroCannotBePromotedByLaterReply(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	f, r := terminalResultFixture(t, s, true)
	require.NoError(t, s.RecordBattleAdopted(ctx, f, f.TargetInstanceId, 0))
	observed, err := s.Formation(ctx, f.BattleId)
	require.NoError(t, err)
	require.True(t, observed.AdoptedOutcomeObserved)
	require.Zero(t, observed.AdoptedOutcomeProtocolVersion)
	require.Error(t, s.RecordBattleAdopted(ctx, f, f.TargetInstanceId, 1), "后一次1不能覆盖先前真实0")
	_, err = s.CommitBattleOutcome(ctx, r)
	require.Error(t, err, "明确0不能提交COMPLETE")
	tx, locked, _, err := s.terminalFormation(ctx, f.BattleId)
	require.NoError(t, err)
	defer tx.Rollback()
	// 即使原实例给出了「没有房间」的证据,原件不可裁决的局也不写 ABORT(证据只决定时机,不放宽原件判据)。
	d, verdict, err := s.abortTerminalTx(ctx, tx, locked, DeadlineEvidenceNoRoom)
	require.NoError(t, err)
	require.False(t, verdict.abort)
	require.Equal(t, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_UNKNOWN, d, "能力1不能追认明确采用0为安全ABORT")
}

func TestTerminalTiDBCancelledFormationDistinguishesUnissuedAndPersistedCreate(t *testing.T) {
	for _, kind := range []string{"发房前", "旧创建原件", "明确旧采用", "新协议原件"} {
		t.Run(kind, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			a, b := testJoin(t, s, 11), testJoin(t, s, 22)
			// 先正式撤销原queued票；直接开局只能接无占用角色，原探测档案和原票快照仍保留。
			for _, ticket := range []*pb.MatchAuthorityTicketRecord{a, b} {
				require.NoError(t, s.CancelIntent(ctx, ticket.PlayerId, ticket.Ticket, ticket.RequestId))
			}
			stamp, err := s.Now(ctx)
			require.NoError(t, err)
			f := &pb.MatchFormationRecord{BattleId: 901, OperationId: "original-cancel-op", PhysicalRegion: 1, TargetNodeId: 3, TargetInstanceId: "original-instance", TargetEndpoint: "endpoint", Mode: a.Mode, ConfigId: a.ConfigId}
			key := &pb.MatchDirectIntentRecord{Kind: 2, OwnerId: 44, RequestLow: 51}
			body := []byte("same-entire-original-start")
			_, err = s.ReserveDirect(ctx, key, body, f, []*pb.MatchAuthorityTicketRecord{a, b})
			require.NoError(t, err)
			work, err := s.AcquireWork(ctx, f.BattleId)
			require.NoError(t, err)
			if kind != "发房前" {
				// 完整原意图先持久才可能发房。deadline只调整本隔离夹具，模拟已过期。
				_, err = s.DB.ExecContext(ctx, "UPDATE match_formation SET created_ms=?,deadline_ms=? WHERE battle_id=?", stamp-terminalOutcomeGraceMs-2000, stamp-terminalOutcomeGraceMs-1000, f.BattleId)
				require.NoError(t, err)
				request := &battlepb.CreateBattleRequest{BattleId: f.BattleId, PlacementOperationId: f.OperationId, TargetInstanceId: f.TargetInstanceId, BattleConfigId: f.ConfigId, MatchMode: f.Mode, CreatedAtMs: stamp - terminalOutcomeGraceMs - 2000, DeadlineMs: stamp - terminalOutcomeGraceMs - 1000, Players: []*battlepb.BattlePlayerSnapshot{{PlayerId: a.PlayerId}, {PlayerId: b.PlayerId}}}
				newProtocol := kind == "新协议原件" || kind == "明确旧采用"
				if newProtocol {
					request.OutcomeProtocolVersion = 1
				}
				raw, marshalErr := proto.Marshal(request)
				require.NoError(t, marshalErr)
				if newProtocol {
					_, err = s.SaveSupportedIntent(ctx, work, raw, &battlepb.QueryBattleCreationResponse{State: battlepb.BattleCreationState_BATTLE_CREATION_ABSENT, TargetInstanceId: f.TargetInstanceId, SupportedOutcomeProtocolVersion: 1})
				} else {
					_, err = s.SaveIntent(ctx, work, raw)
				}
				require.NoError(t, err)
				if kind == "明确旧采用" {
					require.NoError(t, s.RecordBattleAdopted(ctx, work, f.TargetInstanceId, 0))
				}
			}
			if kind == "发房前" {
				require.NoError(t, s.Finish(ctx, work, false))
			} else {
				require.ErrorContains(t, s.Finish(ctx, work, false), "single SQL terminal outcome", "新流程不能再生成缺终局的state5")
				// 仅此历史兼容夹具显式重放旧版已经写出的5；不经新入口制造该危险状态。
				_, err = s.DB.ExecContext(ctx, "UPDATE match_formation SET state=5 WHERE battle_id=?", f.BattleId)
				require.NoError(t, err)
			}
			before, err := s.Formation(ctx, f.BattleId)
			require.NoError(t, err)
			beforeDirect, err := s.DirectAdmission(ctx, key)
			require.NoError(t, err)
			var beforeTickets []*pb.MatchAuthorityTicketRecord
			for _, player := range []uint64{a.PlayerId, b.PlayerId} {
				ticket, readErr := s.Ticket(ctx, player)
				require.NoError(t, readErr)
				beforeTickets = append(beforeTickets, ticket)
			}
			receipt, err := s.CancelActivity(ctx, key, body)
			terminal, readErr := readTerminal(ctx, s.DB, f.BattleId)
			require.NoError(t, readErr)
			// 2026-11-06 起「新协议原件」也一样拒绝:缺终局的 state 5 只来自旧代码,截止 ABORT 与到期恢复同一判据
			// (autoTerminalOriginal 要求在途),不再给它补签 ABORT(原先会补)。项目未上线,不兼容旧状态。
			if kind != "发房前" {
				require.Error(t, err, "旧state5不能冒SQL ABORT签发安全取消收据")
				require.Nil(t, receipt)
				require.Nil(t, terminal)
				after, readErr := s.Formation(ctx, f.BattleId)
				require.NoError(t, readErr)
				require.True(t, proto.Equal(before, after), "拒绝时保原持久成局不变")
				afterDirect, readErr := s.DirectAdmission(ctx, key)
				require.NoError(t, readErr)
				require.True(t, proto.Equal(beforeDirect, afterDirect), "拒绝时保原直接意图不变")
				for _, ticket := range beforeTickets {
					afterTicket, readErr := s.Ticket(ctx, ticket.PlayerId)
					require.NoError(t, readErr)
					require.True(t, proto.Equal(ticket, afterTicket), "拒绝时保全部原玩家票据不变")
				}
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, 5, receipt.FormationState)
			require.Nil(t, terminal)
			require.Equal(t, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_UNKNOWN, receipt.TerminalDecision)
		})
	}
}

func TestTerminalTiDBPersonalConflictRollsBackEntireComplete(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	f, r := terminalResultFixture(t, s, false)
	_, err := s.DB.ExecContext(ctx, "INSERT INTO match_battle_settlement_source(battle_id,player_id,settlement_proto,payload_digest,archived_ms) VALUES(901,22,?,?,1)", []byte("original-conflict"), []byte("digest"))
	require.NoError(t, err)
	_, err = s.CommitBattleOutcome(ctx, r)
	require.Error(t, err)
	row, err := readTerminal(ctx, s.DB, f.BattleId)
	require.NoError(t, err)
	require.Nil(t, row, "不能只提交整局决定而少一人成员")
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE battle_id=901 AND player_id=11").Scan(&count))
	require.Zero(t, count)
}

func TestTerminalTiDBAbortAndCompleteHaveOneWinner(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	f, r := terminalResultFixture(t, s, true)
	_, err := s.DB.ExecContext(ctx, "UPDATE match_formation SET retry_at_ms=0 WHERE battle_id=?", f.BattleId)
	require.NoError(t, err)
	f, err = s.Formation(ctx, f.BattleId)
	require.NoError(t, err)
	start := make(chan struct{})
	complete := make(chan error, 1)
	aborted := make(chan error, 1)
	go func() { <-start; _, err := s.CommitBattleOutcome(ctx, r); complete <- err }()
	go func() {
		<-start
		_, err := s.RecoverExpiredOutcome(ctx, f)
		aborted <- err
	}()
	close(start)
	completeErr, abortErr := <-complete, <-aborted
	if completeErr != nil && abortErr != nil {
		t.Fatalf("竞争至少一方应持久成功: %v / %v", completeErr, abortErr)
	}
	row, err := readTerminal(ctx, s.DB, f.BattleId)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Contains(t, []pb.BattleOutcomeDecision{pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT}, row.Decision)
	var people int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE battle_id=?", f.BattleId).Scan(&people))
	if row.Decision == pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT {
		// ABORT 也给每名成员写一份作废结算(battle-instance-loss-early-abort.md §5.1),不是 COMPLETE 的个人原件。
		require.Equal(t, 2, people)
		requireVoidSettlementSources(t, s, f, "original-owner", 1)
		d, err := s.CommitBattleOutcome(ctx, r)
		require.NoError(t, err)
		require.Equal(t, row.Decision, d)
	} else {
		require.Equal(t, 2, people)
	}
}

func TestTerminalAbortGraceUsesOverflowSafeBoundary(t *testing.T) {
	const deadline uint64 = 100000
	require.False(t, terminalAbortDue(deadline, deadline-1))
	require.False(t, terminalAbortDue(deadline, deadline))
	require.False(t, terminalAbortDue(deadline, deadline+terminalOutcomeGraceMs-1))
	require.True(t, terminalAbortDue(deadline, deadline+terminalOutcomeGraceMs))
	require.False(t, terminalAbortDue(0, ^uint64(0)))
	require.False(t, terminalAbortDue(^uint64(0)-1, ^uint64(0)), "临近uint64上界不能因加法溢出提前ABORT")
}

func TestTerminalTiDBDeadlineGraceKeepsOriginalComplete(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(map[bool]string{false: "截止同时恢复", true: "首次提交失败后原件重投"}[retry], func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			f, req := terminalResultFixtureWithDeadline(t, s, -1000)
			if retry {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				_, err := s.CommitBattleOutcome(cancelled, req)
				require.Error(t, err)
			}
			_, err := s.DB.ExecContext(ctx, "UPDATE match_formation SET retry_at_ms=0 WHERE battle_id=?", f.BattleId)
			require.NoError(t, err)
			f, err = s.Formation(ctx, f.BattleId)
			require.NoError(t, err)
			// 正式候选页和锁内恢复都不能在宽限内抢ABORT。
			_, _, err = s.RecoverExpiredOutcomes(ctx, 0, 0)
			require.NoError(t, err)
			row, err := readTerminal(ctx, s.DB, f.BattleId)
			require.NoError(t, err)
			require.Nil(t, row)
			start := make(chan struct{})
			result := make(chan error, 1)
			go func() { <-start; _, err := s.RecoverExpiredOutcome(ctx, f); result <- err }()
			close(start)
			decision, err := s.CommitBattleOutcome(ctx, req)
			require.NoError(t, err)
			require.Equal(t, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE, decision)
			require.NoError(t, <-result)
			row, err = readTerminal(ctx, s.DB, f.BattleId)
			require.NoError(t, err)
			require.Equal(t, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE, row.Decision)
		})
	}
}

type terminalInboxFixture struct {
	inboxpb.PlayerInboxClient
	state      inboxpb.PlayerInboxItemState
	failPlayer uint64
	seen       []uint64
	enqueues   int
	lookups    int
	onLookup   func()
	mutate     func(*inboxpb.BattleSettlementInboxResponse) // 签名前改答复,摆「角色已删除」等结局
}

func (c *terminalInboxFixture) response(method string, r *inboxpb.BattleSettlementInboxRequest) (*inboxpb.BattleSettlementInboxResponse, error) {
	c.seen = append(c.seen, r.PlayerId)
	if c.failPlayer == r.PlayerId {
		return nil, errors.New("fixture离线")
	}
	digest, err := serviceauth.Digest(r)
	if err != nil {
		return nil, err
	}
	// 与收件箱写库同一份摘要实现(字节布局由 shared/inboxcontract 的 golden 用例钉住)。
	content := inboxcontract.ContentSHA256(uint32(inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_BATTLE_SETTLEMENT), r.IssuedAtMs, r.SettlementPayload)
	out := &inboxpb.BattleSettlementInboxResponse{PlayerId: r.PlayerId, BattleId: r.BattleId, Seq: r.PlayerId + 100, State: c.state, ContentSha256: content, RequestDigest: digest}
	if c.mutate != nil {
		c.mutate(out)
	}
	err = serviceauth.Sign(method+"/reply", out, "inbox", terminalFixtureSecret, uint64(time.Now().UnixMilli()))
	return out, err
}
func (c *terminalInboxFixture) EnqueueBattleSettlement(_ context.Context, r *inboxpb.BattleSettlementInboxRequest, _ ...grpc.CallOption) (*inboxpb.BattleSettlementInboxResponse, error) {
	c.enqueues++
	return c.response(inboxpb.PlayerInbox_EnqueueBattleSettlement_FullMethodName, r)
}
func (c *terminalInboxFixture) LookupBattleSettlement(_ context.Context, r *inboxpb.BattleSettlementInboxRequest, _ ...grpc.CallOption) (*inboxpb.BattleSettlementInboxResponse, error) {
	c.lookups++
	if c.onLookup != nil {
		c.onLookup()
	}
	return c.response(inboxpb.PlayerInbox_LookupBattleSettlement_FullMethodName, r)
}

func TestTerminalPersonalDeliveryUsesLookupAndBoundedBackoff(t *testing.T) {
	client := &terminalInboxFixture{state: inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING}
	resolve := func(context.Context) (inboxpb.PlayerInboxClient, error) { return client, nil }
	r := &pb.MatchBattleSettlementSourceRecord{BattleId: 901, PlayerId: 11, OwnerAccount: "original", OwnerRevision: 1, IssuedAtMs: 10, SettlementProto: []byte{1}}
	seq, _, err := deliverBattleOriginal(context.Background(), r, resolve, terminalFixtureSecret)
	require.NoError(t, err)
	require.Equal(t, 1, client.enqueues)
	require.Zero(t, client.lookups)
	r.InboxSeq = seq
	_, _, err = deliverBattleOriginal(context.Background(), r, resolve, terminalFixtureSecret)
	require.NoError(t, err)
	require.Equal(t, 1, client.enqueues, "已入箱只查询，不重复取得Inbox P做Enqueue")
	require.Equal(t, 1, client.lookups)
	last := uint64(0)
	for _, stamp := range []uint64{10, 5010, 20010, 1000010, ^uint64(0)} {
		delay := pendingSettlementDelayMs(10, stamp)
		require.GreaterOrEqual(t, delay, uint64(5000))
		require.LessOrEqual(t, delay, uint64(300000))
		require.GreaterOrEqual(t, delay, last)
		last = delay
	}
}

func TestTerminalTiDBFirstDeliveryHasBudgetDespiteOlderPending(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, request := terminalResultFixture(t, s, false)
	_, err := s.CommitBattleOutcome(ctx, request)
	require.NoError(t, err)
	for battle := uint64(800); battle < 812; battle++ {
		body, marshalErr := proto.Marshal(&battlepb.BattleSettlementData{BattleId: battle, PlayerId: 11, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_DRAW})
		require.NoError(t, marshalErr)
		digest := sha256.Sum256(body)
		_, err = s.DB.ExecContext(ctx, "INSERT INTO match_battle_settlement_source(battle_id,player_id,settlement_proto,payload_digest,archived_ms,owner_account,owner_revision,issued_at_ms,inbox_seq,inbox_state,dispatch_state,next_retry_ms) VALUES(?,11,?,?,1,'original-owner',1,1,111,1,1,0)", battle, body, digest[:])
		require.NoError(t, err)
	}
	client := &terminalInboxFixture{state: inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING}
	resolve := func(context.Context) (inboxpb.PlayerInboxClient, error) { return client, nil }
	require.NoError(t, s.PublishBattleOutcomesOnce(ctx, resolve, terminalFixtureSecret, func(context.Context, uint64, []byte) error { return nil }))
	require.Equal(t, 2, client.enqueues, "更早的等待APPLIED页不能占掉本局两人首投")
	require.Equal(t, 4, client.lookups, "等待页仍有独立有限预算")
	var waiting int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE battle_id=901 AND inbox_seq>0 AND dispatch_state=1").Scan(&waiting))
	require.Equal(t, 2, waiting, "PENDING不能误成APPLIED或放票")
}

func TestTerminalTiDBOnDemandLookupRunsBeforePlayerLockAndKeepsNewTicket(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(map[bool]string{false: "原票", true: "查询期间换新票"}[replaced], func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			_, request := terminalResultFixture(t, s, false)
			_, err := s.CommitBattleOutcome(ctx, request)
			require.NoError(t, err)
			client := &terminalInboxFixture{state: inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING}
			resolve := func(context.Context) (inboxpb.PlayerInboxClient, error) { return client, nil }
			require.NoError(t, s.PublishBattleOutcomesOnce(ctx, resolve, terminalFixtureSecret, func(context.Context, uint64, []byte) error { return nil }))
			ticket, err := s.Ticket(ctx, 11)
			require.NoError(t, err)
			guardEntered := false
			s.roleGuard = func(context.Context, *sql.Tx, []*pb.MatchAuthorityTicketRecord) error {
				guardEntered = true
				return nil
			}
			client.state = inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED
			client.onLookup = func() {
				require.False(t, guardEntered, "跨服务Lookup必须先于P锁")
				if replaced {
					_, err := s.DB.ExecContext(ctx, "UPDATE match_authority_ticket SET ticket='new-current-ticket' WHERE player_id=11")
					require.NoError(t, err)
				}
			}
			require.NoError(t, s.RefreshBattleSettlementReceipt(ctx, ticket, resolve, terminalFixtureSecret))
			require.Equal(t, 2, client.enqueues, "按需确认只Lookup，不再次Enqueue")
			released, err := s.ReleaseCompletedReady(ctx, ticket)
			require.NoError(t, err)
			require.True(t, guardEntered)
			require.Equal(t, !replaced, released)
			if replaced {
				current, err := s.Ticket(ctx, 11)
				require.NoError(t, err)
				require.Equal(t, "new-current-ticket", current.Ticket)
				require.EqualValues(t, 3, current.State, "旧观察不能释放后来票据")
			}
		})
	}
}

func TestTerminalTiDBOfflineRecipientDoesNotBlockLaterAndAppliedOnly(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, r := terminalResultFixture(t, s, false)
	_, err := s.CommitBattleOutcome(ctx, r)
	require.NoError(t, err)
	client := &terminalInboxFixture{state: inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING, failPlayer: 11}
	resolve := func(context.Context) (inboxpb.PlayerInboxClient, error) { return client, nil }
	var published []byte
	publish := func(_ context.Context, _ uint64, raw []byte) error {
		published = append([]byte(nil), raw...)
		return nil
	}
	require.Error(t, s.PublishBattleOutcomesOnce(ctx, resolve, terminalFixtureSecret, publish))
	require.Equal(t, r.RawResultPayload, published)
	require.Contains(t, client.seen, uint64(22), "离线首项不能挡后项")
	var state uint32
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT dispatch_state FROM match_battle_settlement_source WHERE battle_id=901 AND player_id=22").Scan(&state))
	require.Equal(t, uint32(1), state, "入箱但未APPLIED不销账")
	client.failPlayer = 0
	client.state = inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED
	_, err = s.DB.ExecContext(ctx, "UPDATE match_battle_settlement_source SET next_retry_ms=0")
	require.NoError(t, err)
	require.NoError(t, s.PublishBattleOutcomesOnce(ctx, resolve, terminalFixtureSecret, publish))
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE dispatch_state=2 AND inbox_state=2 AND inbox_seq>0").Scan(&count))
	require.Equal(t, 2, count)
	// 销账即清空个人原件与账号,摘要留作收据(2026-12-09 容量审计「外围表清理」)。
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE dispatch_state=2 AND settlement_proto='' AND owner_account='' AND owner_revision>0 AND LENGTH(payload_digest)=32").Scan(&count))
	require.Equal(t, 2, count, "已入账的个人原件与账号应清空、摘要与归属修订号保留")
}

func TestCompletionValidationRejectsIncompleteOrInconsistentSources(t *testing.T) {
	cases := []struct {
		name string
		edit func(*kafkapb.BattleResultEvent)
	}{
		{"空原字节", func(e *kafkapb.BattleResultEvent) { *e = kafkapb.BattleResultEvent{} }},
		{"未知版本", func(e *kafkapb.BattleResultEvent) { e.SettlementFormatVersion = 2 }},
		{"旧版携带新个人原件", func(e *kafkapb.BattleResultEvent) { e.SettlementFormatVersion = 0 }},
		{"无对局", func(e *kafkapb.BattleResultEvent) { e.BattleId = 0 }},
		{"未结束", func(e *kafkapb.BattleResultEvent) { e.Outcome = battlepb.EBattleOutcome_BATTLE_OUTCOME_ONGOING }},
		{"未知终局", func(e *kafkapb.BattleResultEvent) { e.Outcome = 99 }},
		{"无队伍", func(e *kafkapb.BattleResultEvent) { e.Teams = nil }},
		{"空队伍", func(e *kafkapb.BattleResultEvent) { e.Teams[0].PlayerIds = nil }},
		{"重复队伍", func(e *kafkapb.BattleResultEvent) { e.Teams[1].TeamIndex = 0 }},
		{"空成员", func(e *kafkapb.BattleResultEvent) { e.Teams[0].PlayerIds[0] = 0 }},
		{"重复成员", func(e *kafkapb.BattleResultEvent) { e.Teams[1].PlayerIds[0] = 11 }},
		{"缺少个人原件", func(e *kafkapb.BattleResultEvent) { e.Settlements = e.Settlements[:1] }},
		{"重复个人原件", func(e *kafkapb.BattleResultEvent) { e.Settlements[1].PlayerId = 11 }},
		{"空个人玩家", func(e *kafkapb.BattleResultEvent) { e.Settlements[1].PlayerId = 0 }},
		{"多出非成员", func(e *kafkapb.BattleResultEvent) { e.Settlements[1].PlayerId = 33 }},
		{"个人局号不符", func(e *kafkapb.BattleResultEvent) { e.Settlements[0].BattleId++ }},
		{"个人终局不符", func(e *kafkapb.BattleResultEvent) {
			e.Settlements[0].Outcome = battlepb.EBattleOutcome_BATTLE_OUTCOME_DRAW
		}},
		{"个人队伍不符", func(e *kafkapb.BattleResultEvent) { e.Settlements[0].PlayerTeamIndex = 1 }},
		{"个人回合数不符", func(e *kafkapb.BattleResultEvent) { e.Settlements[0].TotalRounds++ }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			e := completeResult()
			test.edit(e)
			require.Error(t, (&Store{}).ArchiveCompletion(context.Background(), e, resultBytes(t, e), "results", 0, 3))
		})
	}
}

func TestCompletionValidationLegacyAndPVE(t *testing.T) {
	legacy := &kafkapb.BattleResultEvent{BattleId: 1}
	require.NoError(t, (*Store)(nil).ArchiveCompletion(context.Background(), legacy, resultBytes(t, legacy), "", 0, 0), "旧结果不冒造完整来源，也不依赖新数据库")
	e := completeResult()
	e.Teams = e.Teams[:1]
	e.Settlements = e.Settlements[:1]
	require.NoError(t, validateCompletion(e, resultBytes(t, e)), "PVE只有玩家队伍，怪物不能被当作缺失玩家")
	require.Error(t, validateCompletion(nil, nil))
	require.Error(t, validateCompletion(e, make([]byte, maxCompletionBytes+1)))
	require.Error(t, validateCompletion(e, []byte{255}))
	other := proto.Clone(e).(*kafkapb.BattleResultEvent)
	other.FinishedAtMs++
	require.Error(t, validateCompletion(e, resultBytes(t, other)))
	for _, metadata := range []struct {
		topic string
		part  int
		off   int64
	}{{"", 0, 1}, {"results", -1, 1}, {"results", 0, -1}, {"results", 1 << 31, 1}} {
		require.Error(t, (&Store{}).ArchiveCompletion(context.Background(), e, resultBytes(t, e), metadata.topic, metadata.part, metadata.off))
	}
}

func TestCompletionTiDBPreservesOriginalBytesAndIdempotentReplay(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	e := completeResult()
	// 重复的标量字段仍是合法protobuf；必须原样保全，不能用重序列化抹掉原始字节差别。
	raw := protowire.AppendTag(resultBytes(t, e), 1, protowire.VarintType)
	raw = protowire.AppendVarint(raw, e.BattleId)
	require.NoError(t, s.ArchiveCompletion(ctx, e, raw, "match-results-g1", 2, 15))
	require.NoError(t, s.ArchiveCompletion(ctx, e, raw, "match-results-g1", 1, 99), "提交响应丢失后按原消息重放，保留首次来源位点")
	var archived, digest []byte
	var part int
	var offset int64
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT raw_payload,payload_digest,source_partition,source_offset FROM match_battle_completion WHERE battle_id=?", e.BattleId).Scan(&archived, &digest, &part, &offset))
	require.Equal(t, raw, archived)
	expected := sha256.Sum256(raw)
	require.Equal(t, expected[:], digest)
	require.Equal(t, 2, part)
	require.Equal(t, int64(15), offset)
	require.Error(t, s.ArchiveCompletion(ctx, e, resultBytes(t, e), "match-results-g1", 2, 16), "语义相同但原字节不同，也必须拒绝")
	for _, settlement := range e.Settlements {
		var personal, personalDigest []byte
		require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT settlement_proto,payload_digest FROM match_battle_settlement_source WHERE battle_id=? AND player_id=?", e.BattleId, settlement.PlayerId).Scan(&personal, &personalDigest))
		decoded := &battlepb.BattleSettlementData{}
		require.NoError(t, proto.Unmarshal(personal, decoded))
		require.True(t, proto.Equal(settlement, decoded), "经验/金币/掉落/消耗/宠物/任务事实必须全部保全")
		want := sha256.Sum256(personal)
		require.Equal(t, want[:], personalDigest)
	}
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_completion").Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_settlement_source").Scan(&count))
	require.Equal(t, 2, count)
}

func TestCompletionTiDBPersonalFailureRollsBackWholeSource(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	e := completeResult()
	_, err := s.DB.ExecContext(ctx, "INSERT INTO match_battle_settlement_source(battle_id,player_id,settlement_proto,payload_digest,archived_ms) VALUES(?,?,?,?,?)", e.BattleId, 22, []byte("preexisting"), []byte("conflict"), 1)
	require.NoError(t, err)
	require.Error(t, s.ArchiveCompletion(ctx, e, resultBytes(t, e), "match-results-g1", 0, 1))
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_completion WHERE battle_id=?", e.BattleId).Scan(&count))
	require.Zero(t, count, "后续个人原件失败，整局来源必须回滚")
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_settlement_source WHERE battle_id=? AND player_id=11", e.BattleId).Scan(&count))
	require.Zero(t, count, "不能留下只保存一部分玩家的来源")
}

func TestCompletionTiDBConcurrentSameBattleArchivesOnce(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	e := completeResult()
	raw := resultBytes(t, e)
	start := make(chan struct{})
	results := make(chan error, 8)
	var group sync.WaitGroup
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			results <- s.ArchiveCompletion(ctx, e, raw, "match-results-g1", 0, 1)
		}()
	}
	close(start)
	group.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_completion").Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_battle_settlement_source").Scan(&count))
	require.Equal(t, 2, count)
	changed := proto.Clone(e).(*kafkapb.BattleResultEvent)
	changed.Settlements[0].GoldGain++
	require.Error(t, s.ArchiveCompletion(ctx, changed, resultBytes(t, changed), "match-results-g1", 0, 2))
}

// 已发布的 COMPLETE 原件过了保留期清空、next_retry_ms 归零,摘要留作收据;成局表里的建房原件与冻结的开局上下文同一步清空,成局行留着;
// 清空之后同一局原件重放仍认作同一终局(只核摘要);还在保留期内的不清,清过的行不再被扫到(2026-12-09 容量审计「外围表清理」)。
func TestTerminalTiDBPublishedCompletionPayloadClearedAfterRetention(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, r := terminalResultFixture(t, s, false)
	_, err := s.CommitBattleOutcome(ctx, r)
	require.NoError(t, err)
	client := &terminalInboxFixture{state: inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_APPLIED}
	resolve := func(context.Context) (inboxpb.PlayerInboxClient, error) { return client, nil }
	publish := func(context.Context, uint64, []byte) error { return nil }
	require.NoError(t, s.PublishBattleOutcomesOnce(ctx, resolve, terminalFixtureSecret, publish))
	const retention = 30 * 24 * time.Hour
	clearPage := func() int64 {
		t.Helper()
		_, cleared, err := s.ClearPublishedCompletionPayloads(ctx, retention, CompletionPayloadCursor{}, 100)
		require.NoError(t, err)
		return cleared
	}
	freezeFormationContexts(t, s, r.BattleId)
	require.Zero(t, clearPage(), "刚发布的原件还在保留期内")
	require.NotZero(t, formationCreateRequestBytes(t, s, r.BattleId))
	require.Equal(t, 4, formationContextsLeft(t, s, r.BattleId))

	_, err = s.DB.ExecContext(ctx, "UPDATE match_battle_completion SET next_retry_ms=1000 WHERE battle_id=?", r.BattleId)
	require.NoError(t, err)
	require.EqualValues(t, 1, clearPage())
	require.Zero(t, formationCreateRequestBytes(t, s, r.BattleId), "建房原件与终局原件同一步清空")
	require.Zero(t, formationContextsLeft(t, s, r.BattleId), "带着队员名字的开局上下文也一起清")
	completed, err := s.Formation(ctx, r.BattleId)
	require.NoError(t, err)
	require.True(t, FormationOutcomeDecided(completed), "成局行留作收据,终局状态不动")
	var raw, digest []byte
	var retry uint64
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT raw_payload,payload_digest,next_retry_ms FROM match_battle_completion WHERE battle_id=?", r.BattleId).Scan(&raw, &digest, &retry))
	require.Empty(t, raw)
	sum := sha256.Sum256(r.RawResultPayload)
	require.Equal(t, sum[:], digest, "摘要留作收据")
	require.Zero(t, retry, "清过的行落在扫描区间之外")

	decision, err := s.CommitBattleOutcome(ctx, r)
	require.NoError(t, err, "原件清空之后同一局原件重放仍认作同一终局")
	require.Equal(t, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE, decision)
	require.Zero(t, clearPage(), "清过的行不再被扫到")
}

// ABORT 的局没有终局原件:终局行记下落定时刻,过了保留期只清成局表里的建房原件,之后不再被扫到;还在保留期内的不动。
// ABORT 排在 COMPLETE 之后扫,扫完位置回到零值。
func TestTerminalTiDBAbortedFormationCreateRequestClearedAfterRetention(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const battleID = 2411
	abortedExpiredFormation(t, s, battleID)
	freezeFormationContexts(t, s, battleID)
	var settledMs uint64
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT next_retry_ms FROM match_battle_completion WHERE battle_id=?", battleID).Scan(&settledMs))
	require.NotZero(t, settledMs, "ABORT 落库时记下落定时刻")
	const retention = 30 * 24 * time.Hour
	abortRange := CompletionPayloadCursor{Decision: pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT}
	next, cleared, err := s.ClearPublishedCompletionPayloads(ctx, retention, CompletionPayloadCursor{}, 100)
	require.NoError(t, err)
	require.Zero(t, cleared)
	require.Equal(t, abortRange, next, "COMPLETE 扫完接着扫 ABORT")
	next, cleared, err = s.ClearPublishedCompletionPayloads(ctx, retention, abortRange, 100)
	require.NoError(t, err)
	require.Zero(t, cleared, "刚作废的局还在保留期内")
	require.Equal(t, CompletionPayloadCursor{}, next, "两种终局都扫完,位置回到零值")
	require.NotZero(t, formationCreateRequestBytes(t, s, battleID))
	require.Equal(t, 4, formationContextsLeft(t, s, battleID))

	_, err = s.DB.ExecContext(ctx, "UPDATE match_battle_completion SET next_retry_ms=1000 WHERE battle_id=?", battleID)
	require.NoError(t, err)
	_, cleared, err = s.ClearPublishedCompletionPayloads(ctx, retention, abortRange, 100)
	require.NoError(t, err)
	require.EqualValues(t, 1, cleared)
	require.Zero(t, formationCreateRequestBytes(t, s, battleID))
	require.Zero(t, formationContextsLeft(t, s, battleID))
	aborted, err := s.Formation(ctx, battleID)
	require.NoError(t, err)
	require.EqualValues(t, 5, aborted.State, "成局行留作收据")
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT next_retry_ms FROM match_battle_completion WHERE battle_id=?", battleID).Scan(&settledMs))
	require.Zero(t, settledMs, "处置过的行落在扫描区间之外")
	_, cleared, err = s.ClearPublishedCompletionPayloads(ctx, retention, abortRange, 100)
	require.NoError(t, err)
	require.Zero(t, cleared, "清过的行不再被扫到")
}

func formationCreateRequestBytes(t *testing.T, s *Store, battleID uint64) int {
	t.Helper()
	var size int
	require.NoError(t, s.DB.QueryRowContext(context.Background(), "SELECT LENGTH(create_request) FROM match_formation WHERE battle_id=?", battleID).Scan(&size))
	return size
}

// freezeFormationContexts 给这一局摆上四份冻结的开局上下文(真实的局至多有一份,清理不分玩法,一起断言)。
func freezeFormationContexts(t *testing.T, s *Store, battleID uint64) {
	t.Helper()
	_, err := s.DB.ExecContext(context.Background(), "UPDATE match_formation SET ranked_context='r',tournament_context='t',jianghu_duel_context='j',tactical_puzzle_context='p' WHERE battle_id=?", battleID)
	require.NoError(t, err)
}

// formationContextsLeft 回这一局还留着几份冻结的开局上下文。
func formationContextsLeft(t *testing.T, s *Store, battleID uint64) int {
	t.Helper()
	var left int
	require.NoError(t, s.DB.QueryRowContext(context.Background(), "SELECT (ranked_context<>'')+(tournament_context<>'')+(jianghu_duel_context<>'')+(tactical_puzzle_context<>'') FROM match_formation WHERE battle_id=?", battleID).Scan(&left))
	return left
}
