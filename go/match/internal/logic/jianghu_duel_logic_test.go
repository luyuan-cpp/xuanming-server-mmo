package logic

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"match/internal/authority"
	"match/internal/constants"
	"match/internal/pkg/ctxkeys"
	"match/internal/svc"

	battlepb "proto/battle"
	chatpb "proto/chat"
	base "proto/common/base"
	kafkapb "proto/contracts/kafka"
	dspb "proto/data_service"
	friendpb "proto/friend"
	guildpb "proto/guild"
	mailpb "proto/mail"
	matchpb "proto/match"
	"shared/roleidentity"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type fakeJianghuStore struct {
	mu            sync.Mutex
	teamMu        sync.Mutex
	invites       map[uint64]*matchpb.MatchJianghuDuelInvitationRecord
	cooldownUntil map[[2]uint64]uint64
	dailyCount    map[uint64]struct {
		day   uint32
		count uint32
	}
	teams map[uint64]struct {
		teamID   uint64
		leaderID uint64
		members  []uint64
	}
	grudges       map[[3]uint64]*matchpb.JianghuGrudgeEntry
	dismissed     map[[3]uint64]bool
	appliedBattle map[uint64]bool
	teamErr       error // 非空时读队伍一律失败
}

func newFakeJianghuStore() *fakeJianghuStore {
	return &fakeJianghuStore{
		invites:       make(map[uint64]*matchpb.MatchJianghuDuelInvitationRecord),
		cooldownUntil: make(map[[2]uint64]uint64),
		dailyCount: make(map[uint64]struct {
			day   uint32
			count uint32
		}),
		teams: make(map[uint64]struct {
			teamID   uint64
			leaderID uint64
			members  []uint64
		}),
		grudges:       make(map[[3]uint64]*matchpb.JianghuGrudgeEntry),
		dismissed:     make(map[[3]uint64]bool),
		appliedBattle: make(map[uint64]bool),
	}
}

func (f *fakeJianghuStore) setTeam(teamID uint64, members ...uint64) {
	f.teamMu.Lock()
	defer f.teamMu.Unlock()
	cp := append([]uint64(nil), members...)
	var leader uint64
	if len(cp) > 0 {
		leader = cp[0]
	}
	for _, pid := range cp {
		f.teams[pid] = struct {
			teamID   uint64
			leaderID uint64
			members  []uint64
		}{teamID: teamID, leaderID: leader, members: cp}
	}
}

func (f *fakeJianghuStore) CreateJianghuDuelInvite(_ context.Context, rec *matchpb.MatchJianghuDuelInvitationRecord, sameTargetCooldownMs uint64, dailyUnmatchedLimit uint32, nowMs uint64) (*matchpb.MatchJianghuDuelInvitationRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cdKey := [2]uint64{rec.ChallengerCaptainId, rec.TargetCaptainId}
	if until := f.cooldownUntil[cdKey]; until > nowMs {
		return nil, authority.ErrJianghuSameTargetCooldown
	}
	day := authority.JianghuGameDayKey(nowMs)
	dc := f.dailyCount[rec.ChallengerCaptainId]
	if dc.day == day && dailyUnmatchedLimit > 0 && dc.count >= dailyUnmatchedLimit {
		return nil, authority.ErrJianghuDailyInviteLimitReached
	}
	for _, existing := range f.invites {
		if existing.TargetCaptainId == rec.TargetCaptainId &&
			(existing.State == uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET) ||
				existing.State == uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_TARGET_TEAM)) &&
			existing.ExpiresMs > nowMs {
			return nil, authority.ErrJianghuInvitePending
		}
	}
	cp := proto.Clone(rec).(*matchpb.MatchJianghuDuelInvitationRecord)
	f.invites[rec.DuelInviteId] = cp
	f.cooldownUntil[cdKey] = nowMs + sameTargetCooldownMs
	if dc.day == day {
		dc.count++
	} else {
		dc.day = day
		dc.count = 1
	}
	f.dailyCount[rec.ChallengerCaptainId] = dc
	return proto.Clone(cp).(*matchpb.MatchJianghuDuelInvitationRecord), nil
}

func (f *fakeJianghuStore) GetJianghuDuelInvite(_ context.Context, duelInviteID uint64) (*matchpb.MatchJianghuDuelInvitationRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.invites[duelInviteID]
	if !ok {
		return nil, authority.ErrJianghuInviteNotFound
	}
	return proto.Clone(rec).(*matchpb.MatchJianghuDuelInvitationRecord), nil
}

func (f *fakeJianghuStore) UpdateJianghuDuelInvite(_ context.Context, rec *matchpb.MatchJianghuDuelInvitationRecord, expectedState uint32) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.invites[rec.DuelInviteId]
	if !ok || cur.State != expectedState {
		return false, nil
	}
	f.invites[rec.DuelInviteId] = proto.Clone(rec).(*matchpb.MatchJianghuDuelInvitationRecord)
	return true, nil
}

func (f *fakeJianghuStore) MutateJianghuDuelInvite(ctx context.Context, duelInviteID uint64, mutate func(*matchpb.MatchJianghuDuelInvitationRecord, authority.JianghuInviteTx) (bool, error)) (*matchpb.MatchJianghuDuelInvitationRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.invites[duelInviteID]
	if !ok {
		return nil, authority.ErrJianghuInviteNotFound
	}
	cp := proto.Clone(cur).(*matchpb.MatchJianghuDuelInvitationRecord)
	checkBusy := func(targetCaptainID, nowMs uint64) (bool, error) {
		for _, ex := range f.invites {
			if ex.DuelInviteId != duelInviteID && ex.TargetCaptainId == targetCaptainID &&
				(ex.State == uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET) ||
					ex.State == uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_TARGET_TEAM)) &&
				ex.ExpiresMs > nowMs {
				return true, nil
			}
		}
		return false, nil
	}
	commit, err := mutate(cp, authority.JianghuInviteTx{TargetBusy: checkBusy, TeamMembers: func(captainID uint64) (uint64, uint64, []uint64, error) {
		return f.LoadTeamMemberIDs(ctx, captainID)
	}})
	if err != nil {
		return proto.Clone(cp).(*matchpb.MatchJianghuDuelInvitationRecord), err
	}
	if commit {
		f.invites[duelInviteID] = proto.Clone(cp).(*matchpb.MatchJianghuDuelInvitationRecord)
	}
	return proto.Clone(cp).(*matchpb.MatchJianghuDuelInvitationRecord), nil
}

func (f *fakeJianghuStore) SetJianghuDuelInviteBattleID(_ context.Context, duelInviteID, battleID uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cur, ok := f.invites[duelInviteID]; ok && cur.State == uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_MATCHED) {
		cur.BattleId = battleID
	}
	return nil
}

func (f *fakeJianghuStore) AbortMatchedJianghuDuelInvite(_ context.Context, duelInviteID uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cur, ok := f.invites[duelInviteID]; ok && cur.State == uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_MATCHED) && cur.BattleId == 0 {
		cur.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED)
	}
	return nil
}

func (f *fakeJianghuStore) DecrementDailyUnmatchedOnMatch(_ context.Context, challengerID uint64, nowMs uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	day := authority.JianghuGameDayKey(nowMs)
	dc := f.dailyCount[challengerID]
	if dc.day == day && dc.count > 0 {
		dc.count--
		f.dailyCount[challengerID] = dc
	}
	return nil
}

func (f *fakeJianghuStore) ListActiveJianghuDuelInvitesForPlayer(_ context.Context, playerID uint64, nowMs uint64) ([]*matchpb.MatchJianghuDuelInvitationRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*matchpb.MatchJianghuDuelInvitationRecord
	for _, r := range f.invites {
		if (r.ChallengerCaptainId == playerID || r.TargetCaptainId == playerID) &&
			(r.State == 1 || r.State == 2 || r.State == 3) && r.ExpiresMs > nowMs {
			out = append(out, proto.Clone(r).(*matchpb.MatchJianghuDuelInvitationRecord))
		}
	}
	return out, nil
}

func (f *fakeJianghuStore) ApplyJianghuDuelBattleResult(_ context.Context, event *kafkapb.BattleResultEvent, ownerRevs map[uint64]uint64) (authority.JianghuBattleGrudgeSummary, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var summary authority.JianghuBattleGrudgeSummary
	if f.appliedBattle[event.GetBattleId()] {
		return summary, false, nil
	}
	ctxDuel := event.GetJianghuDuelContext()
	if ctxDuel == nil || event.GetTotalRounds() == 0 || event.GetOutcome() == battlepb.EBattleOutcome_BATTLE_OUTCOME_VOID {
		return summary, false, nil
	}
	f.appliedBattle[event.GetBattleId()] = true
	capA, capB := ctxDuel.GetChallengerCaptainId(), ctxDuel.GetTargetCaptainId()
	var outA, outB uint32
	switch event.GetOutcome() {
	case battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN:
		outA, outB = 1, 2
		summary.WinnerPlayerID, summary.LoserPlayerID = capA, capB
	case battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN:
		outA, outB = 2, 1
		summary.WinnerPlayerID, summary.LoserPlayerID = capB, capA
	case battlepb.EBattleOutcome_BATTLE_OUTCOME_DRAW:
		outA, outB = 3, 3
		summary.IsDraw = true
	default:
		return summary, false, nil
	}
	updateSide := func(pid, peer uint64, peerName string, outcome uint32) {
		key := [3]uint64{pid, ownerRevs[pid], peer}
		e, ok := f.grudges[key]
		if !ok {
			e = &matchpb.JianghuGrudgeEntry{PeerPlayerId: peer, PeerName: peerName}
			f.grudges[key] = e
		}
		e.PeerName = peerName
		e.LastBattleMs = event.GetFinishedAtMs()
		f.dismissed[key] = false
		prevWin := e.WinStreak
		switch outcome {
		case 1:
			e.Wins++
			e.WinStreak++
			e.LoseStreak = 0
			if pid == summary.WinnerPlayerID {
				summary.WinnerNewWinStreak = e.WinStreak
			}
		case 2:
			e.Losses++
			e.WinStreak = 0
			e.LoseStreak++
			if pid == summary.LoserPlayerID {
				summary.LoserPrevWinStreak = prevWin
			}
		case 3:
			e.Draws++
		}
		e.RecentLogs = append([]*matchpb.JianghuGrudgeBattleLogEntry{{
			BattleId:       event.GetBattleId(),
			OutcomeForSelf: outcome,
			TotalRounds:    event.GetTotalRounds(),
			WritTier:       matchpb.JianghuWritTier(ctxDuel.GetWritTier()),
			TeamSize:       ctxDuel.GetTeamSize(),
			FinishedAtMs:   event.GetFinishedAtMs(),
		}}, e.RecentLogs...)
	}
	updateSide(capA, capB, ctxDuel.GetTargetCaptainName(), outA)
	updateSide(capB, capA, ctxDuel.GetChallengerCaptainName(), outB)
	return summary, true, nil
}

func (f *fakeJianghuStore) ListJianghuGrudges(_ context.Context, playerID, ownerRevision uint64) ([]*matchpb.JianghuGrudgeEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*matchpb.JianghuGrudgeEntry
	for k, v := range f.grudges {
		if k[0] == playerID && k[1] == ownerRevision && !f.dismissed[k] {
			out = append(out, proto.Clone(v).(*matchpb.JianghuGrudgeEntry))
		}
	}
	return out, nil
}

func (f *fakeJianghuStore) DismissJianghuGrudge(_ context.Context, playerID, ownerRevision, peerPlayerID uint64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := [3]uint64{playerID, ownerRevision, peerPlayerID}
	if _, ok := f.grudges[key]; !ok || f.dismissed[key] {
		return false, nil
	}
	f.dismissed[key] = true
	return true, nil
}

func (f *fakeJianghuStore) LoadTeamMemberIDs(_ context.Context, captainID uint64) (uint64, uint64, []uint64, error) {
	f.teamMu.Lock()
	defer f.teamMu.Unlock()
	if f.teamErr != nil {
		return 0, 0, nil, f.teamErr
	}
	if t, ok := f.teams[captainID]; ok {
		return t.teamID, t.leaderID, append([]uint64(nil), t.members...), nil
	}
	return 0, captainID, []uint64{captainID}, nil
}

type fakeFriendClient struct {
	friendpb.ClientPlayerFriendClient
	hasBlock   bool
	allFriends bool
}

func (f *fakeFriendClient) BatchCheckSocialRelations(_ context.Context, _ *friendpb.BatchCheckSocialRelationsRequest, _ ...grpc.CallOption) (*friendpb.BatchCheckSocialRelationsResponse, error) {
	return &friendpb.BatchCheckSocialRelationsResponse{
		HasAnyBlock:   f.hasBlock,
		AllAreFriends: f.allFriends,
	}, nil
}

// fakeGuildClient 按 guildOf 回每个人的帮会,不在里面的回「未入帮」提示码(与帮会服一致:只有查询失败才是 gRPC 错误)。
type fakeGuildClient struct {
	guildpb.GuildServiceClient
	guildOf map[uint64]uint64
	err     error
}

func (f *fakeGuildClient) GetPlayerGuild(_ context.Context, in *guildpb.GetPlayerGuildRequest, _ ...grpc.CallOption) (*guildpb.GetPlayerGuildResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	guildID := f.guildOf[in.GetPlayerId()]
	if guildID == 0 {
		return &guildpb.GetPlayerGuildResponse{ErrorMessage: tipErr(1)}, nil
	}
	return &guildpb.GetPlayerGuildResponse{Guild: &guildpb.GuildInfo{GuildId: guildID}}, nil
}

type fakeChatClient struct {
	chatpb.ClientPlayerChatClient
	notices []*chatpb.PublishSystemWorldNoticeRequest
}

func (f *fakeChatClient) PublishSystemWorldNotice(_ context.Context, in *chatpb.PublishSystemWorldNoticeRequest, _ ...grpc.CallOption) (*chatpb.PublishSystemWorldNoticeResponse, error) {
	f.notices = append(f.notices, proto.Clone(in).(*chatpb.PublishSystemWorldNoticeRequest))
	return &chatpb.PublishSystemWorldNoticeResponse{}, nil
}

type fakeMailAdminClient struct {
	mailpb.MailAdminClient
	sent    []*mailpb.SendMailRequest
	failErr error
}

func (f *fakeMailAdminClient) SendPersonalMail(_ context.Context, in *mailpb.SendMailRequest, _ ...grpc.CallOption) (*mailpb.SendMailResponse, error) {
	if f.failErr != nil {
		return nil, f.failErr
	}
	f.sent = append(f.sent, proto.Clone(in).(*mailpb.SendMailRequest))
	return &mailpb.SendMailResponse{MailId: uint64(9000 + len(f.sent))}, nil
}

type seqIDGen struct {
	next uint64
}

func (g *seqIDGen) Generate() (uint64, error) {
	g.next++
	return g.next, nil
}

func withPlayerSession(playerID uint64) context.Context {
	return ctxkeys.WithSessionDetails(context.Background(), &base.SessionDetails{
		PlayerId: playerID,
	})
}

// withOwnedPlayerSession 造一个带会话与原角色归属的请求上下文,与生产入口准入(roleidentity.EntryInterceptor)放进 ctx 的一致。
// 恩怨录的读与勾销按这份归属里的修订号选桶。
func withOwnedPlayerSession(playerID, ownerRevision uint64) context.Context {
	owned, err := roleidentity.Capture(withPlayerSession(playerID), &dspb.AccountRoleOwnership{
		Account:       fmt.Sprintf("account-%d-%d", playerID, ownerRevision),
		OwnerRevision: ownerRevision,
		Role:          &base.AccountSimplePlayer{PlayerId: playerID},
	})
	if err != nil {
		panic(err)
	}
	return owned
}

func TestJianghuDuel_1v1InviteAcceptAndCooldown(t *testing.T) {
	origNow := jianghuNowMsFn
	origAvail := checkJianghuPlayersAvailableFn
	origPush := pushJianghuToPlayerFn
	origLaunch := launchJianghuBattleFn
	defer func() {
		jianghuNowMsFn = origNow
		checkJianghuPlayersAvailableFn = origAvail
		pushJianghuToPlayerFn = origPush
		launchJianghuBattleFn = origLaunch
	}()

	now := uint64(1_730_000_000_000)
	jianghuNowMsFn = func() uint64 { return now }
	checkJianghuPlayersAvailableFn = func(*svc.ServiceContext, []uint64, []uint64) uint32 { return 0 }
	var pushed []uint64
	pushJianghuToPlayerFn = func(_ context.Context, _ *svc.ServiceContext, pid uint64, _ uint32, _ proto.Message) error {
		pushed = append(pushed, pid)
		return nil
	}
	var launchedBattle uint64
	launchJianghuBattleFn = func(_ context.Context, _ *svc.ServiceContext, _ *matchpb.MatchJianghuDuelInvitationRecord, sideA, sideB []uint64, duelCtx *battlepb.JianghuDuelBattleContext) (uint64, error) {
		if len(sideA) != 1 || len(sideB) != 1 || duelCtx.GetRoundLimitOverride() != 30 {
			t.Fatalf("unexpected launch sides/context: %v vs %v ctx=%+v", sideA, sideB, duelCtx)
		}
		launchedBattle = 88001
		return launchedBattle, nil
	}

	store := newFakeJianghuStore()
	svcCtx := &svc.ServiceContext{
		JianghuStore: store,
		FriendClient: &fakeFriendClient{},
		BattleIDGen:  &seqIDGen{next: 100},
	}

	// 1. 发起 1V1 金帖战书
	createResp, err := NewJianghuLogic(withPlayerSession(1001), svcCtx).CreateJianghuDuelInvite(&matchpb.CreateJianghuDuelInviteRequest{
		TargetPlayerId: 2001,
		WritTier:       matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_GOLD_ITEM,
	})
	if err != nil {
		t.Fatalf("CreateJianghuDuelInvite err: %v", err)
	}
	if createResp.GetErrorMessage().GetId() != 0 {
		t.Fatalf("unexpected error: %v", createResp.GetErrorMessage())
	}
	if createResp.GetInvite().GetState() != matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET {
		t.Fatalf("expected PENDING_TARGET, got %v", createResp.GetInvite().GetState())
	}

	// 2. 同目标 5 分钟冷却拦截二次下帖
	cdResp, _ := NewJianghuLogic(withPlayerSession(1001), svcCtx).CreateJianghuDuelInvite(&matchpb.CreateJianghuDuelInviteRequest{
		TargetPlayerId: 2001,
		WritTier:       matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER,
	})
	if cdResp.GetErrorMessage().GetId() != constants.ErrJianghuSameTargetCooldown {
		t.Fatalf("expected cooldown error %d, got %d", constants.ErrJianghuSameTargetCooldown, cdResp.GetErrorMessage().GetId())
	}

	// 3. 目标应战 -> 直接成局并释放未成局计数
	respResp, err := NewJianghuLogic(withPlayerSession(2001), svcCtx).RespondJianghuDuelInvite(&matchpb.RespondJianghuDuelInviteRequest{
		DuelInviteId: createResp.GetInvite().GetDuelInviteId(),
		Accept:       true,
	})
	if err != nil || respResp.GetErrorMessage().GetId() != 0 {
		t.Fatalf("RespondJianghuDuelInvite failed: err=%v msg=%v", err, respResp.GetErrorMessage())
	}
	if respResp.GetInvite().GetState() != matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_MATCHED || respResp.GetInvite().GetBattleId() != 88001 {
		t.Fatalf("expected MATCHED battle=88001, got state=%v battle=%d", respResp.GetInvite().GetState(), respResp.GetInvite().GetBattleId())
	}
	if store.dailyCount[1001].count != 0 {
		t.Fatalf("matched invite should decrement unmatched daily count to 0, got %d", store.dailyCount[1001].count)
	}
	if len(pushed) < 3 {
		t.Fatalf("expected invite + matched pushes, got %v", pushed)
	}
}

func TestJianghuDuel_3v3TwoStageTeamConfirmAndDeclineAbort(t *testing.T) {
	origNow := jianghuNowMsFn
	origAvail := checkJianghuPlayersAvailableFn
	origPush := pushJianghuToPlayerFn
	origLaunch := launchJianghuBattleFn
	defer func() {
		jianghuNowMsFn = origNow
		checkJianghuPlayersAvailableFn = origAvail
		pushJianghuToPlayerFn = origPush
		launchJianghuBattleFn = origLaunch
	}()

	now := uint64(1_730_000_000_000)
	jianghuNowMsFn = func() uint64 { return now }
	checkJianghuPlayersAvailableFn = func(*svc.ServiceContext, []uint64, []uint64) uint32 { return 0 }
	pushJianghuToPlayerFn = func(context.Context, *svc.ServiceContext, uint64, uint32, proto.Message) error { return nil }
	launchCount := 0
	launchJianghuBattleFn = func(context.Context, *svc.ServiceContext, *matchpb.MatchJianghuDuelInvitationRecord, []uint64, []uint64, *battlepb.JianghuDuelBattleContext) (uint64, error) {
		launchCount++
		return 99001, nil
	}

	store := newFakeJianghuStore()
	store.setTeam(10, 1001, 1002, 1003)
	store.setTeam(20, 2001, 2002, 2003)
	svcCtx := &svc.ServiceContext{
		JianghuStore: store,
		FriendClient: &fakeFriendClient{},
		BattleIDGen:  &seqIDGen{next: 200},
	}

	// 1. 发起 3V3 -> 先进入发起方本队确认 AWAITING_CHALLENGER_TEAM
	cResp, _ := NewJianghuLogic(withPlayerSession(1001), svcCtx).CreateJianghuDuelInvite(&matchpb.CreateJianghuDuelInviteRequest{
		TargetPlayerId: 2001,
		WritTier:       matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER,
	})
	if cResp.GetErrorMessage().GetId() != 0 || cResp.GetInvite().GetState() != matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_CHALLENGER_TEAM {
		t.Fatalf("expected AWAITING_CHALLENGER_TEAM, got err=%v state=%v", cResp.GetErrorMessage(), cResp.GetInvite().GetState())
	}
	invID := cResp.GetInvite().GetDuelInviteId()

	// 2. 1002 & 1003 确认 -> 自动流转至 PENDING_TARGET
	r1, _ := NewJianghuLogic(withPlayerSession(1002), svcCtx).ConfirmJianghuDuelMember(&matchpb.ConfirmJianghuDuelMemberRequest{DuelInviteId: invID, Agree: true})
	if r1.GetInvite().GetState() != matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_CHALLENGER_TEAM {
		t.Fatalf("should still wait for 1003, got %v", r1.GetInvite().GetState())
	}
	r2, _ := NewJianghuLogic(withPlayerSession(1003), svcCtx).ConfirmJianghuDuelMember(&matchpb.ConfirmJianghuDuelMemberRequest{DuelInviteId: invID, Agree: true})
	if r2.GetInvite().GetState() != matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET {
		t.Fatalf("expected PENDING_TARGET after side A confirms, got %v", r2.GetInvite().GetState())
	}

	// 3. 目标队长 2001 应战 -> 进入目标队 30s 确认 AWAITING_TARGET_TEAM（绝不直接开打）
	aResp, _ := NewJianghuLogic(withPlayerSession(2001), svcCtx).RespondJianghuDuelInvite(&matchpb.RespondJianghuDuelInviteRequest{DuelInviteId: invID, Accept: true})
	if aResp.GetInvite().GetState() != matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_TARGET_TEAM || launchCount != 0 {
		t.Fatalf("expected AWAITING_TARGET_TEAM with 0 launches, got state=%v launches=%d", aResp.GetInvite().GetState(), launchCount)
	}

	// 4. 目标队 2002 拒绝 -> 整单 ABORTED（0 开局、0 扣费）
	dResp, _ := NewJianghuLogic(withPlayerSession(2002), svcCtx).ConfirmJianghuDuelMember(&matchpb.ConfirmJianghuDuelMemberRequest{DuelInviteId: invID, Agree: false})
	if dResp.GetInvite().GetState() != matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED || launchCount != 0 {
		t.Fatalf("expected ABORTED on teammate decline, got state=%v launches=%d", dResp.GetInvite().GetState(), launchCount)
	}
}

// 确认时读队伍失败:战书原样留着,回「服务繁忙」,再点一次照常确认。原来当成「队伍变了」,一次读失败就把战书作废。
func TestJianghuDuel_TeamReadFailureKeepsTheInvite(t *testing.T) {
	origNow, origAvail, origPush := jianghuNowMsFn, checkJianghuPlayersAvailableFn, pushJianghuToPlayerFn
	defer func() {
		jianghuNowMsFn, checkJianghuPlayersAvailableFn, pushJianghuToPlayerFn = origNow, origAvail, origPush
	}()
	jianghuNowMsFn = func() uint64 { return 1_730_000_000_000 }
	checkJianghuPlayersAvailableFn = func(*svc.ServiceContext, []uint64, []uint64) uint32 { return 0 }
	pushJianghuToPlayerFn = func(context.Context, *svc.ServiceContext, uint64, uint32, proto.Message) error { return nil }
	store := newFakeJianghuStore()
	store.setTeam(10, 1001, 1002, 1003)
	store.setTeam(20, 2001, 2002, 2003)
	svcCtx := &svc.ServiceContext{JianghuStore: store, FriendClient: &fakeFriendClient{}, BattleIDGen: &seqIDGen{next: 100}}
	created, _ := NewJianghuLogic(withPlayerSession(1001), svcCtx).CreateJianghuDuelInvite(&matchpb.CreateJianghuDuelInviteRequest{
		TargetPlayerId: 2001, WritTier: matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER,
	})
	if created.GetErrorMessage().GetId() != 0 {
		t.Fatalf("create: %v", created.GetErrorMessage())
	}
	confirm := func() uint32 {
		resp, _ := NewJianghuLogic(withPlayerSession(1002), svcCtx).ConfirmJianghuDuelMember(&matchpb.ConfirmJianghuDuelMemberRequest{
			DuelInviteId: created.GetInvite().GetDuelInviteId(), Agree: true,
		})
		return resp.GetErrorMessage().GetId()
	}
	store.teamErr = errors.New("team table unreachable")
	if got := confirm(); got != constants.ErrJianghuServiceBusy {
		t.Fatalf("team read failure: got tip %d, want service busy", got)
	}
	store.teamErr = nil
	if got := confirm(); got != 0 {
		t.Fatalf("the invite must survive a failed read, got tip %d", got)
	}
}

// 帮会冻结在战书里,帮派恩怨只按它记:全员同帮才记,没入帮或不同帮是 0;帮会服查不通时这封不发,不能当成没有帮会。
func TestJianghuDuel_GuildReadFailureSendsNoInvite(t *testing.T) {
	origNow, origAvail, origPush := jianghuNowMsFn, checkJianghuPlayersAvailableFn, pushJianghuToPlayerFn
	defer func() {
		jianghuNowMsFn, checkJianghuPlayersAvailableFn, pushJianghuToPlayerFn = origNow, origAvail, origPush
	}()
	jianghuNowMsFn = func() uint64 { return 1_730_000_000_000 }
	checkJianghuPlayersAvailableFn = func(*svc.ServiceContext, []uint64, []uint64) uint32 { return 0 }
	pushJianghuToPlayerFn = func(context.Context, *svc.ServiceContext, uint64, uint32, proto.Message) error { return nil }
	store := newFakeJianghuStore()
	guilds := &fakeGuildClient{guildOf: map[uint64]uint64{1001: 7, 1002: 7, 1003: 8}, err: errors.New("guild service unreachable")}
	svcCtx := &svc.ServiceContext{JianghuStore: store, FriendClient: &fakeFriendClient{}, GuildClient: guilds, BattleIDGen: &seqIDGen{next: 100}}
	invite := func() *matchpb.CreateJianghuDuelInviteResponse {
		resp, _ := NewJianghuLogic(withPlayerSession(1001), svcCtx).CreateJianghuDuelInvite(&matchpb.CreateJianghuDuelInviteRequest{
			TargetPlayerId: 2001, WritTier: matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER,
		})
		return resp
	}
	if got := invite().GetErrorMessage().GetId(); got != constants.ErrJianghuServiceBusy || len(store.invites) != 0 {
		t.Fatalf("guild read failure: got tip %d and %d invites, want service busy and none", got, len(store.invites))
	}
	guilds.err = nil
	created := invite()
	if created.GetErrorMessage().GetId() != 0 {
		t.Fatalf("create: %v", created.GetErrorMessage())
	}
	if rec := store.invites[created.GetInvite().GetDuelInviteId()]; rec.GetSideAGuildId() != 7 || rec.GetSideBGuildId() != 0 {
		t.Fatalf("frozen guilds = %d and %d, want 7 and 0", rec.GetSideAGuildId(), rec.GetSideBGuildId())
	}
	logic := NewJianghuLogic(context.Background(), svcCtx)
	for want, members := range map[uint64][]uint64{7: {1001, 1002}, 0: {1001, 1003}} {
		if got, _, err := logic.resolvePureGuild(members); err != nil || got != want {
			t.Fatalf("resolvePureGuild(%v) = %d, %v, want %d", members, got, err, want)
		}
	}
}

// 昵称没查到时服务端不拼兜底名:战书里留空,占位由客户端显示;全服公告一份正文发给所有人、补不了占位,缺名字就不播。
func TestJianghuDuel_MissingNamesStayEmptyAndSkipWorldNotice(t *testing.T) {
	if name := NewJianghuLogic(context.Background(), &svc.ServiceContext{}).resolveDisplayNames([]uint64{1001})[1001]; name != "" {
		t.Fatalf("server must not invent a display name, got %q", name)
	}
	views := []*matchpb.JianghuDuelMemberView{{PlayerId: 1001}, {PlayerId: 1002, Name: "QingFeng"}}
	if memberNameOf(views, 1001) != "" || memberNameOf(views, 9999) != "" || memberNameOf(views, 1002) != "QingFeng" {
		t.Fatalf("memberNameOf must return the stored name or an empty string")
	}

	chat := &fakeChatClient{}
	svcCtx := &svc.ServiceContext{ChatClient: chat}
	duel := &battlepb.JianghuDuelBattleContext{ChallengerCaptainId: 1002, ChallengerCaptainName: "QingFeng", TargetCaptainId: 2001, TeamSize: 1}
	publishJianghuDuelStartNotice(svcCtx, 77, duel)
	if len(chat.notices) != 0 {
		t.Fatalf("a duel with an unknown captain name must not be announced, got %+v", chat.notices)
	}
	duel.TargetCaptainName = "MoYuan"
	publishJianghuDuelStartNotice(svcCtx, 77, duel)
	if len(chat.notices) != 1 {
		t.Fatalf("expected one start notice once both names are known, got %d", len(chat.notices))
	}
}

func TestJianghuDuel_BlockRejectedStreakNoticesAndNoMatchRefundMail(t *testing.T) {
	origNow := jianghuNowMsFn
	origAvail := checkJianghuPlayersAvailableFn
	defer func() {
		jianghuNowMsFn = origNow
		checkJianghuPlayersAvailableFn = origAvail
	}()
	jianghuNowMsFn = func() uint64 { return 1_730_000_000_000 }
	checkJianghuPlayersAvailableFn = func(*svc.ServiceContext, []uint64, []uint64) uint32 { return 0 }

	store := newFakeJianghuStore()
	chat := &fakeChatClient{}
	mail := &fakeMailAdminClient{}
	svcCtx := &svc.ServiceContext{
		JianghuStore: store,
		FriendClient: &fakeFriendClient{hasBlock: true},
		ChatClient:   chat,
		MailAdmin:    mail,
		MailSecret:   "0123456789abcdef0123456789abcdef",
		BattleIDGen:  &seqIDGen{next: 300},
	}

	// 1. 拉黑直接拒接
	blkResp, _ := NewJianghuLogic(withPlayerSession(1001), svcCtx).CreateJianghuDuelInvite(&matchpb.CreateJianghuDuelInviteRequest{
		TargetPlayerId: 2001,
		WritTier:       matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER,
	})
	if blkResp.GetErrorMessage().GetId() != constants.ErrJianghuBlockedByPeer {
		t.Fatalf("expected blocked error %d, got %d", constants.ErrJianghuBlockedByPeer, blkResp.GetErrorMessage().GetId())
	}

	// 2. 连胜 3 场触发高光播报，第 4 场对手翻盘触发终结连胜播报 + 一笔勾销后再交手自动重现
	makeResult := func(battleID uint64, outcome battlepb.EBattleOutcome, rounds uint32) *kafkapb.BattleResultEvent {
		return &kafkapb.BattleResultEvent{
			BattleId:     battleID,
			MatchMode:    uint32(matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL),
			Outcome:      outcome,
			TotalRounds:  rounds,
			FinishedAtMs: 1_730_000_000_000 + battleID,
			JianghuDuelContext: &battlepb.JianghuDuelBattleContext{
				DuelInviteId:          500 + battleID,
				WritTier:              uint32(matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER),
				ChallengerCaptainId:   1001,
				ChallengerCaptainName: "QingFeng",
				TargetCaptainId:       2001,
				TargetCaptainName:     "MoYuan",
				TeamSize:              1,
				// 成局时冻结的双方归属修订号:恩怨录按它入账,下面按同一修订号的会话读取。
				ChallengerCaptainOwnerRevision: 1,
				TargetCaptainOwnerRevision:     1,
			},
		}
	}
	for i := uint64(1); i <= 3; i++ {
		out, err := ApplyBattleResult(svcCtx, makeResult(i, battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN, 6))
		if err != nil || out != ratingOutcomeApplied {
			t.Fatalf("battle %d apply failed: out=%s err=%v", i, out, err)
		}
	}
	// 第 3 胜触发 WIN_SILVER + STREAK_MILESTONE
	foundMilestone := false
	for _, n := range chat.notices {
		if n.GetTemplateId() == chatpb.SystemWorldNoticeTemplate_SYSTEM_WORLD_NOTICE_JIANGHU_DUEL_STREAK_MILESTONE && n.GetStreakCount() == 3 {
			foundMilestone = true
		}
	}
	if !foundMilestone {
		t.Fatalf("expected streak milestone notice at 3 wins, got %+v", chat.notices)
	}

	// 一笔勾销后 1001 看不到 2001，但 2001 仍看到 1001；再次交手(第 4 场 2001 胜) 1001 侧自动重现并触发 STREAK_BROKEN
	dResp, _ := NewJianghuLogic(withOwnedPlayerSession(1001, 1), svcCtx).DismissJianghuGrudge(&matchpb.DismissJianghuGrudgeRequest{PeerPlayerId: 2001})
	if dResp.GetErrorMessage().GetId() != 0 {
		t.Fatalf("dismiss failed: %v", dResp.GetErrorMessage())
	}
	l1, _ := NewJianghuLogic(withOwnedPlayerSession(1001, 1), svcCtx).ListJianghuGrudges(&matchpb.ListJianghuGrudgesRequest{})
	l2, _ := NewJianghuLogic(withOwnedPlayerSession(2001, 1), svcCtx).ListJianghuGrudges(&matchpb.ListJianghuGrudgesRequest{})
	if len(l1.GetGrudges()) != 0 || len(l2.GetGrudges()) != 1 {
		t.Fatalf("one-way dismiss broken: l1=%d l2=%d", len(l1.GetGrudges()), len(l2.GetGrudges()))
	}

	out4, err := ApplyBattleResult(svcCtx, makeResult(4, battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN, 8))
	if err != nil || out4 != ratingOutcomeApplied {
		t.Fatalf("battle 4 apply failed: %s %v", out4, err)
	}
	l1After, _ := NewJianghuLogic(withOwnedPlayerSession(1001, 1), svcCtx).ListJianghuGrudges(&matchpb.ListJianghuGrudgesRequest{})
	if len(l1After.GetGrudges()) != 1 || l1After.GetGrudges()[0].GetWins() != 3 || l1After.GetGrudges()[0].GetLosses() != 1 {
		t.Fatalf("expected rematch to revive grudge (3-1), got %+v", l1After.GetGrudges())
	}
	foundBreak := false
	for _, n := range chat.notices {
		if n.GetTemplateId() == chatpb.SystemWorldNoticeTemplate_SYSTEM_WORLD_NOTICE_JIANGHU_DUEL_STREAK_BROKEN && n.GetStreakCount() == 3 {
			foundBreak = true
		}
	}
	if !foundBreak {
		t.Fatalf("expected streak broken notice, got %+v", chat.notices)
	}

	// 3. 普通战书银两只由 scene 退(数据覆写审计 r2 第 4 轮):发件装配齐全时,match 处理生死状的战果也一封邮件都不发。
	// 原来这里断言「邮件超时返回 false、允许 scene 在线退」,那正是双退的路径:邮件可能已建,scene 又退一次。
	if len(mail.sent) != 0 {
		t.Fatalf("match must not send jianghu refund mail any more, got %d", len(mail.sent))
	}
}

// 个人恩怨录记在对局时刻的主人名下,读与勾销按调用者会话的归属修订号选桶(数据覆写审计 r2 第 5 轮):
//   - 角色过户之后(修订号变大),新主人读不到、也勾销不到前任的恩怨录;前任那一桶原样留着;
//   - 没有冻结归属的遗留结果不入账,也不碰入账闸门;
//   - 会话里没有原角色归属的请求直接拒绝,不按 0 号桶读。
func TestJianghuDuel_GrudgeBookFollowsFrozenBattleTimeOwner(t *testing.T) {
	origNow := jianghuNowMsFn
	defer func() { jianghuNowMsFn = origNow }()
	jianghuNowMsFn = func() uint64 { return 1_730_000_000_000 }

	store := newFakeJianghuStore()
	svcCtx := &svc.ServiceContext{JianghuStore: store, ChatClient: &fakeChatClient{}}
	duelResult := func(battleID, challengerRevision, targetRevision uint64) *kafkapb.BattleResultEvent {
		return &kafkapb.BattleResultEvent{
			BattleId:     battleID,
			MatchMode:    uint32(matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL),
			Outcome:      battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN,
			TotalRounds:  5,
			FinishedAtMs: 1_730_000_000_000 + battleID,
			JianghuDuelContext: &battlepb.JianghuDuelBattleContext{
				DuelInviteId:                   700 + battleID,
				WritTier:                       uint32(matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER),
				ChallengerCaptainId:            1001,
				ChallengerCaptainName:          "QingFeng",
				TargetCaptainId:                2001,
				TargetCaptainName:              "MoYuan",
				TeamSize:                       1,
				ChallengerCaptainOwnerRevision: challengerRevision,
				TargetCaptainOwnerRevision:     targetRevision,
			},
		}
	}
	listed := func(ctx context.Context) *matchpb.ListJianghuGrudgesResponse {
		resp, err := NewJianghuLogic(ctx, svcCtx).ListJianghuGrudges(&matchpb.ListJianghuGrudgesRequest{})
		if err != nil {
			t.Fatalf("list grudges: %v", err)
		}
		return resp
	}

	// 对局时 1001 的修订号是 1,2001 是 3。
	if out, err := ApplyBattleResult(svcCtx, duelResult(1, 1, 3)); err != nil || out != ratingOutcomeApplied {
		t.Fatalf("apply duel result: out=%s err=%v", out, err)
	}
	if got := listed(withOwnedPlayerSession(1001, 1)).GetGrudges(); len(got) != 1 || got[0].GetWins() != 1 {
		t.Fatalf("battle-time owner must see the grudge, got %+v", got)
	}
	if got := listed(withOwnedPlayerSession(2001, 3)).GetGrudges(); len(got) != 1 || got[0].GetLosses() != 1 {
		t.Fatalf("battle-time opponent must see the mirrored grudge, got %+v", got)
	}

	// 1001 过户,新主人的修订号是 2:读到空恩怨录,也勾销不到前任的记录。
	if got := listed(withOwnedPlayerSession(1001, 2)).GetGrudges(); len(got) != 0 {
		t.Fatalf("new owner must not inherit the previous owner's grudges, got %+v", got)
	}
	dismissed, _ := NewJianghuLogic(withOwnedPlayerSession(1001, 2), svcCtx).DismissJianghuGrudge(&matchpb.DismissJianghuGrudgeRequest{PeerPlayerId: 2001})
	if dismissed.GetErrorMessage().GetId() != constants.ErrJianghuGrudgeNotFound {
		t.Fatalf("new owner must not dismiss the previous owner's grudge, tip=%d", dismissed.GetErrorMessage().GetId())
	}
	if got := listed(withOwnedPlayerSession(1001, 1)).GetGrudges(); len(got) != 1 {
		t.Fatalf("previous owner's bucket must stay untouched, got %+v", got)
	}

	// 没有冻结归属的遗留结果:不入账,闸门也不占。
	if out, err := ApplyBattleResult(svcCtx, duelResult(2, 0, 3)); err != nil || out != ratingOutcomeIgnored {
		t.Fatalf("result without frozen owner must be ignored: out=%s err=%v", out, err)
	}
	if store.appliedBattle[2] {
		t.Fatal("result without frozen owner must not reach the grudge store")
	}

	// 会话没有原角色归属:拒绝。
	if resp := listed(withPlayerSession(1001)); resp.GetErrorMessage().GetId() != constants.ErrInternal {
		t.Fatalf("request without original role identity must be rejected, tip=%d", resp.GetErrorMessage().GetId())
	}
}

// 冻结归属写进成局原件的副本,不改调用方的原件:原件的确定性序列化是点名成局意图的幂等载荷,重试时必须逐字节相同。
func TestFreezeJianghuCaptainOwners(t *testing.T) {
	intent := &battlepb.JianghuDuelBattleContext{DuelInviteId: 9, ChallengerCaptainId: 1001, TargetCaptainId: 2001, TeamSize: 2}
	intentBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	profiles := map[uint64]*matchpb.MatchNetworkProfile{
		1001: {OwnerAccount: "a", OwnerRevision: 4},
		1002: {OwnerAccount: "b", OwnerRevision: 1},
		2001: {OwnerAccount: "c", OwnerRevision: 7},
	}
	frozen, err := freezeJianghuCaptainOwners(intent, profiles)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if frozen.GetChallengerCaptainOwnerRevision() != 4 || frozen.GetTargetCaptainOwnerRevision() != 7 {
		t.Fatalf("frozen revisions = (%d, %d), want (4, 7)", frozen.GetChallengerCaptainOwnerRevision(), frozen.GetTargetCaptainOwnerRevision())
	}
	after, err := proto.MarshalOptions{Deterministic: true}.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(intentBytes) {
		t.Fatal("freezing must not change the caller's intent payload")
	}

	delete(profiles, 2001)
	if _, err = freezeJianghuCaptainOwners(intent, profiles); err == nil {
		t.Fatal("a captain without a verified owner revision must fail the formation")
	}
}

func TestJianghuDuel_Concurrent3v3ConfirmNoLostUpdateAndNonLeaderRejected(t *testing.T) {
	origNow := jianghuNowMsFn
	origAvail := checkJianghuPlayersAvailableFn
	origPush := pushJianghuToPlayerFn
	defer func() {
		jianghuNowMsFn = origNow
		checkJianghuPlayersAvailableFn = origAvail
		pushJianghuToPlayerFn = origPush
	}()
	jianghuNowMsFn = func() uint64 { return 1_730_000_000_000 }
	checkJianghuPlayersAvailableFn = func(*svc.ServiceContext, []uint64, []uint64) uint32 { return 0 }
	pushJianghuToPlayerFn = func(context.Context, *svc.ServiceContext, uint64, uint32, proto.Message) error { return nil }

	store := newFakeJianghuStore()
	store.setTeam(10, 1001, 1002, 1003) // leader=1001
	store.setTeam(20, 2001, 2002, 2003) // leader=2001
	svcCtx := &svc.ServiceContext{
		JianghuStore: store,
		FriendClient: &fakeFriendClient{},
		BattleIDGen:  &seqIDGen{next: 400},
	}

	// 非队长 1002 发起小队战书 -> 拒绝
	nonLeaderResp, _ := NewJianghuLogic(withPlayerSession(1002), svcCtx).CreateJianghuDuelInvite(&matchpb.CreateJianghuDuelInviteRequest{
		TargetPlayerId: 2001,
		WritTier:       matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER,
	})
	if nonLeaderResp.GetErrorMessage().GetId() != constants.ErrJianghuNotInviteParticipant {
		t.Fatalf("expected non-leader rejection %d, got %d", constants.ErrJianghuNotInviteParticipant, nonLeaderResp.GetErrorMessage().GetId())
	}

	// 队长 1001 发起 3V3 -> 1002 与 1003 并发确认，不得丢更新，最终进入 PENDING_TARGET
	cResp, _ := NewJianghuLogic(withPlayerSession(1001), svcCtx).CreateJianghuDuelInvite(&matchpb.CreateJianghuDuelInviteRequest{
		TargetPlayerId: 2001,
		WritTier:       matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER,
	})
	if cResp.GetErrorMessage().GetId() != 0 {
		t.Fatalf("create failed: %v", cResp.GetErrorMessage())
	}
	invID := cResp.GetInvite().GetDuelInviteId()

	var wg sync.WaitGroup
	wg.Add(2)
	for _, memberID := range []uint64{1002, 1003} {
		pid := memberID
		go func() {
			defer wg.Done()
			_, _ = NewJianghuLogic(withPlayerSession(pid), svcCtx).ConfirmJianghuDuelMember(&matchpb.ConfirmJianghuDuelMemberRequest{
				DuelInviteId: invID,
				Agree:        true,
			})
		}()
	}
	wg.Wait()

	after, err := store.GetJianghuDuelInvite(context.Background(), invID)
	if err != nil {
		t.Fatalf("get invite err: %v", err)
	}
	if after.State != uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET) {
		t.Fatalf("expected PENDING_TARGET after concurrent 3v3 confirms (no lost update), got state=%d", after.State)
	}
}

// 发号器没装配时拒绝发战书号,不退回用毫秒当号(毫秒值单调、会撞号);装配了就用它发的号。
func TestJianghuNextIDRefusesWithoutGenerator(t *testing.T) {
	if id, err := NewJianghuLogic(context.Background(), &svc.ServiceContext{}).nextID(); err == nil {
		t.Fatalf("nextID without a generator must fail, got %d", id)
	}
	logic := NewJianghuLogic(context.Background(), &svc.ServiceContext{BattleIDGen: &seqIDGen{next: 7}})
	if id, err := logic.nextID(); err != nil || id != 8 {
		t.Fatalf("nextID = %d, %v; want 8 from the generator", id, err)
	}
}
