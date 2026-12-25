package logic

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"match/generated/pb/game"
	"match/internal/authority"
	"match/internal/constants"
	"match/internal/discovery"
	"match/internal/svc"

	battlepb "proto/battle"
	chatpb "proto/chat"
	base "proto/common/base"
	kafkapb "proto/contracts/kafka"
	dspb "proto/data_service"
	friendpb "proto/friend"
	guildpb "proto/guild"
	matchpb "proto/match"
	scenepb "proto/scene"
	smpb "proto/scene_manager"
	"shared/generated/table"
	"shared/roleidentity"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"
)

type jianghuRuleConfig struct {
	enabled                  bool
	silverWritCost           uint64
	goldWritItemID           uint32
	inviteTTLMs              uint64
	teamConfirmMs            uint64
	sameTargetCooldownMs     uint64
	dailyUnmatchedLimit      uint32
	duelRoundLimit           uint32
	streakHighlightThreshold uint32
}

// loadJianghuRule 读取 JianghuRule 表 id=1；表未加载时返回与一期配置一致的默认值，表显式设 enabled=0 时 fail-closed 关闭。
func loadJianghuRule() jianghuRuleConfig {
	cfg := jianghuRuleConfig{
		enabled:                  true,
		silverWritCost:           500,
		goldWritItemID:           3415,
		inviteTTLMs:              60_000,
		teamConfirmMs:            30_000,
		sameTargetCooldownMs:     300_000,
		dailyUnmatchedLimit:      20,
		duelRoundLimit:           30,
		streakHighlightThreshold: 3,
	}
	row, ok := table.JianghuRuleTableManagerInstance.FindById(1)
	if !ok || row == nil {
		return cfg
	}
	cfg.enabled = row.GetEnabled() != 0
	if row.GetSilverWritCost() > 0 {
		cfg.silverWritCost = row.GetSilverWritCost()
	}
	if row.GetGoldWritItemId() > 0 {
		cfg.goldWritItemID = row.GetGoldWritItemId()
	}
	if row.GetInviteTtlSec() > 0 {
		cfg.inviteTTLMs = uint64(row.GetInviteTtlSec()) * 1000
	}
	if row.GetTeamConfirmSec() > 0 {
		cfg.teamConfirmMs = uint64(row.GetTeamConfirmSec()) * 1000
	}
	if row.GetSameTargetCooldownSec() > 0 {
		cfg.sameTargetCooldownMs = uint64(row.GetSameTargetCooldownSec()) * 1000
	}
	if row.GetDailyUnmatchedInviteLimit() > 0 {
		cfg.dailyUnmatchedLimit = row.GetDailyUnmatchedInviteLimit()
	}
	if row.GetDuelRoundLimit() > 0 {
		cfg.duelRoundLimit = row.GetDuelRoundLimit()
	}
	if row.GetStreakHighlightThreshold() > 0 {
		cfg.streakHighlightThreshold = row.GetStreakHighlightThreshold()
	}
	return cfg
}

// 包级可替换测试桩，生产走真实 gRPC/Redis/成局管线，单测可无外部依赖注入验证。
var (
	jianghuNowMsFn                 = func() uint64 { return uint64(time.Now().UnixMilli()) }
	checkJianghuEligibilityRPCFn   = checkJianghuEligibilityRPC
	checkJianghuPlayersAvailableFn = checkJianghuPlayersAvailableDefault
	checkJianghuPlayerOnlineFn     = checkJianghuPlayerOnlineDefault
	pushJianghuToPlayerFn          = pushToPlayer
	launchJianghuBattleFn          = launchJianghuDuelFormationDefault
)

func checkJianghuEligibilityRPC(ctx context.Context, endpoint string, req *scenepb.CheckJianghuDuelEligibilityRequest) (*scenepb.CheckJianghuDuelEligibilityResponse, error) {
	conn, err := discovery.DialEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return smpb.NewSceneNodeGrpcClient(conn).CheckJianghuDuelEligibility(callCtx, req)
}

func checkJianghuPlayerOnlineDefault(svcCtx *svc.ServiceContext, playerID uint64) bool {
	if svcCtx == nil || svcCtx.PlayerRedis == nil || playerID == 0 {
		return false
	}
	session, err := loadPlayerSession(svcCtx, playerID)
	return err == nil && isSessionOnline(session)
}

func checkJianghuPlayersAvailableDefault(svcCtx *svc.ServiceContext, sideA, sideB []uint64) uint32 {
	if svcCtx == nil || svcCtx.PlayerRedis == nil {
		return 0
	}
	for _, pid := range append(append([]uint64(nil), sideA...), sideB...) {
		locked, err := isPlayerBattleLocked(svcCtx, pid)
		if err != nil {
			return constants.ErrJianghuServiceBusy
		}
		if locked {
			return constants.ErrChallengeTargetBusy
		}
		session, err := loadPlayerSession(svcCtx, pid)
		if err != nil {
			return constants.ErrJianghuServiceBusy
		}
		if !isSessionOnline(session) {
			return constants.ErrChallengeTargetOffline
		}
	}
	return 0
}

func jianghuStoreOf(svcCtx *svc.ServiceContext) authority.JianghuStore {
	if svcCtx == nil {
		return nil
	}
	if svcCtx.JianghuStore != nil {
		return svcCtx.JianghuStore
	}
	if svcCtx.Authority != nil {
		return svcCtx.Authority
	}
	return nil
}

// JianghuLogic 实现江湖恩怨与天墉生死状一期客户端 RPC(548..554)。
type JianghuLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
}

func NewJianghuLogic(ctx context.Context, svcCtx *svc.ServiceContext) *JianghuLogic {
	return &JianghuLogic{
		ctx:    ctx,
		svcCtx: svcCtx,
		Logger: logx.WithContext(ctx),
	}
}

func (l *JianghuLogic) CreateJianghuDuelInvite(in *matchpb.CreateJianghuDuelInviteRequest) (*matchpb.CreateJianghuDuelInviteResponse, error) {
	rule := loadJianghuRule()
	if !rule.enabled {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuDuelDisabled)}, nil
	}
	callerID := authoritativePlayerID(l.ctx, 0)
	if callerID == 0 {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	targetID := in.GetTargetPlayerId()
	if targetID == 0 || targetID == callerID {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrChallengeSelf)}, nil
	}
	writTier := in.GetWritTier()
	if writTier != matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_SILVER && writTier != matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_GOLD_ITEM {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuInsufficientWritOrSilver)}, nil
	}
	store := jianghuStoreOf(l.svcCtx)
	if store == nil {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}

	// 1. 按权威队伍核验双侧成员列表（严禁客户端伪造未组队成员或跨队成员）。
	sideA, errCode := l.resolveAuthoritativeSide(store, callerID, in.GetChallengerMemberIds())
	if errCode != 0 {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(errCode)}, nil
	}
	sideB, errCode := l.resolveAuthoritativeSide(store, targetID, in.GetTargetMemberIds())
	if errCode != 0 {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(errCode)}, nil
	}
	if len(sideA) == 0 || len(sideA) > kMaxBattleTeamSize || len(sideA) != len(sideB) {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuTeamSizeMismatch)}, nil
	}
	if hasPlayerOverlap(sideA, sideB) {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuTeamSizeMismatch)}, nil
	}

	// 2. 校验全员在线与空闲（未处于战斗中）。
	if code := checkJianghuPlayersAvailableFn(l.svcCtx, sideA, sideB); code != 0 {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(code)}, nil
	}

	// 3. 校验拉黑与好友关系（任意一对单向/双向拉黑拒绝；全体互为好友可绕过闭关免战；缺失 FriendClient 一律 fail-closed）。
	if l.svcCtx == nil || l.svcCtx.FriendClient == nil {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	fCtx, fCancel := context.WithTimeout(l.ctx, 2*time.Second)
	relResp, relErr := l.svcCtx.FriendClient.BatchCheckSocialRelations(fCtx, &friendpb.BatchCheckSocialRelationsRequest{
		SideAPlayerIds: sideA,
		SideBPlayerIds: sideB,
	})
	fCancel()
	if relErr != nil || relResp.GetErrorMessage().GetId() != 0 {
		l.Errorf("[jianghu] BatchCheckSocialRelations failed caller=%d target=%d err=%v tip=%d", callerID, targetID, relErr, relResp.GetErrorMessage().GetId())
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	if relResp.GetHasAnyBlock() {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuBlockedByPeer)}, nil
	}
	allAreFriends := relResp.GetAllAreFriends()

	// 4. 校验闭关免战开关与发起方队长资费预检（只读，不扣费）。
	if code := l.checkSceneEligibility(sideA, sideB, callerID, writTier, rule, allAreFriends); code != 0 {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(code)}, nil
	}

	// 5. 生成永久战书 ID、解析权威昵称与纯同帮小队归属。
	inviteID, err := l.nextID()
	if err != nil {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	names := l.resolveDisplayNames(append(append([]uint64(nil), sideA...), sideB...))
	sideAGuildID, sideAGuildName, sideAErr := l.resolvePureGuild(sideA)
	sideBGuildID, sideBGuildName, sideBErr := l.resolvePureGuild(sideB)
	if err := errors.Join(sideAErr, sideBErr); err != nil {
		l.Errorf("[jianghu] Resolve guilds of both sides failed caller=%d target=%d: %v", callerID, targetID, err)
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}

	challengerViews := make([]*matchpb.JianghuDuelMemberView, 0, len(sideA))
	for _, pid := range sideA {
		challengerViews = append(challengerViews, &matchpb.JianghuDuelMemberView{
			PlayerId:  pid,
			Name:      names[pid],
			Confirmed: pid == callerID,
		})
	}
	targetViews := make([]*matchpb.JianghuDuelMemberView, 0, len(sideB))
	for _, pid := range sideB {
		targetViews = append(targetViews, &matchpb.JianghuDuelMemberView{
			PlayerId:  pid,
			Name:      names[pid],
			Confirmed: false,
		})
	}
	membersPayload, err := authority.EncodeMembersSnapshot(challengerViews, targetViews)
	if err != nil {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}

	nowMs := jianghuNowMsFn()
	state := uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET)
	expiresMs := nowMs + rule.inviteTTLMs
	confirmDeadlineMs := uint64(0)
	if len(sideA) > 1 {
		state = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_CHALLENGER_TEAM)
		confirmDeadlineMs = nowMs + rule.teamConfirmMs
		expiresMs = confirmDeadlineMs + rule.inviteTTLMs
	}

	challengerAcc, challengerRev := l.ownerIdentity(callerID)
	targetAcc, targetRev := l.ownerIdentity(targetID)
	rec := &matchpb.MatchJianghuDuelInvitationRecord{
		DuelInviteId:        inviteID,
		WritTier:            uint32(writTier),
		TeamSize:            uint32(len(sideA)),
		State:               state,
		ChallengerCaptainId: callerID,
		TargetCaptainId:     targetID,
		ChallengerAccount:   challengerAcc,
		ChallengerRevision:  challengerRev,
		TargetAccount:       targetAcc,
		TargetRevision:      targetRev,
		SideAGuildId:        sideAGuildID,
		SideAGuildName:      sideAGuildName,
		SideBGuildId:        sideBGuildID,
		SideBGuildName:      sideBGuildName,
		MembersPayload:      membersPayload,
		CreatedMs:           nowMs,
		ExpiresMs:           expiresMs,
		ConfirmDeadlineMs:   confirmDeadlineMs,
	}
	saved, err := store.CreateJianghuDuelInvite(l.ctx, rec, rule.sameTargetCooldownMs, rule.dailyUnmatchedLimit, nowMs)
	if err != nil {
		return &matchpb.CreateJianghuDuelInviteResponse{ErrorMessage: mapJianghuStoreError(err)}, nil
	}
	view := buildJianghuInviteView(saved, nowMs)

	// 6. 下行推送：1V1 立即推给目标队长；2-5 人先推给发起方本队队员确认。
	if saved.State == uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET) {
		l.pushInvite(targetID, view)
	} else {
		for _, pid := range sideA {
			if pid != callerID {
				l.pushInvite(pid, view)
			}
		}
	}
	return &matchpb.CreateJianghuDuelInviteResponse{Invite: view}, nil
}

func (l *JianghuLogic) ConfirmJianghuDuelMember(in *matchpb.ConfirmJianghuDuelMemberRequest) (*matchpb.ConfirmJianghuDuelMemberResponse, error) {
	rule := loadJianghuRule()
	if !rule.enabled {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(constants.ErrJianghuDuelDisabled)}, nil
	}
	callerID := authoritativePlayerID(l.ctx, 0)
	if callerID == 0 {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	store := jianghuStoreOf(l.svcCtx)
	if store == nil {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	nowMs := jianghuNowMsFn()
	var (
		tipCode          uint32
		pushReason       string
		pushToAll        bool
		pushToTargetCap  bool
		pushSide         []*matchpb.JianghuDuelMemberView
		readyToFinalize  bool
		finalChallengers []*matchpb.JianghuDuelMemberView
		finalTargets     []*matchpb.JianghuDuelMemberView
		finalExpected    uint32
	)
	updated, err := store.MutateJianghuDuelInvite(l.ctx, in.GetDuelInviteId(), func(rec *matchpb.MatchJianghuDuelInvitationRecord, tx authority.JianghuInviteTx) (bool, error) {
		state := matchpb.JianghuDuelInviteState(rec.State)
		if state != matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_CHALLENGER_TEAM &&
			state != matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_TARGET_TEAM {
			tipCode = constants.ErrJianghuInvitePendingOrExpired
			return false, nil
		}
		challengers, targets, decErr := authority.DecodeMembersSnapshot(rec.MembersPayload)
		if decErr != nil {
			l.Errorf("[jianghu] DecodeMembersSnapshot failed invite=%d: %v", in.GetDuelInviteId(), decErr)
			tipCode = constants.ErrInternal
			return false, nil
		}
		finalChallengers, finalTargets = challengers, targets
		if rec.ConfirmDeadlineMs > 0 && nowMs > rec.ConfirmDeadlineMs {
			rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED)
			tipCode = constants.ErrJianghuInvitePendingOrExpired
			pushToAll, pushReason = true, "expired"
			return true, nil
		}
		activeSide := challengers
		activeCaptain := rec.ChallengerCaptainId
		if state == matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_TARGET_TEAM {
			activeSide = targets
			activeCaptain = rec.TargetCaptainId
		}
		memberIdx := -1
		for i, m := range activeSide {
			if m.GetPlayerId() == callerID {
				memberIdx = i
				break
			}
		}
		if memberIdx < 0 {
			tipCode = constants.ErrJianghuNotInviteParticipant
			return false, nil
		}
		if !in.GetAgree() {
			rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED)
			pushToAll, pushReason = true, "member_declined"
			return true, nil
		}
		unchanged, rosterErr := jianghuRosterUnchanged(tx, activeCaptain, memberIDsOf(activeSide))
		if rosterErr != nil {
			return false, rosterErr
		}
		if !unchanged {
			rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED)
			tipCode = constants.ErrJianghuTeamChangedAborted
			pushToAll, pushReason = true, "team_changed"
			return true, nil
		}

		activeSide[memberIdx].Confirmed = true
		allConfirmed := true
		for _, m := range activeSide {
			if !m.GetConfirmed() {
				allConfirmed = false
				break
			}
		}
		payload, encErr := authority.EncodeMembersSnapshot(challengers, targets)
		if encErr != nil {
			l.Errorf("[jianghu] EncodeMembersSnapshot failed invite=%d: %v", in.GetDuelInviteId(), encErr)
			tipCode = constants.ErrInternal
			return false, nil
		}
		rec.MembersPayload = payload

		if !allConfirmed {
			pushSide, pushReason = activeSide, "member_confirmed"
			return true, nil
		}

		if state == matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_CHALLENGER_TEAM {
			busy, bErr := tx.TargetBusy(rec.TargetCaptainId, nowMs)
			if bErr != nil {
				return false, bErr
			}
			if busy {
				rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED)
				tipCode = constants.ErrJianghuInvitePendingOrExpired
				pushToAll, pushReason = true, "aborted"
				return true, nil
			}
			rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET)
			rec.ConfirmDeadlineMs = 0
			rec.ExpiresMs = nowMs + rule.inviteTTLMs
			pushToTargetCap = true
			pushSide, pushReason = challengers, "sent_to_target"
			return true, nil
		}

		// AWAITING_TARGET_TEAM 全员确认完毕：先核发起方名册未变，落盘最终确认态后由 finalizeMatchFromInvite 原子抢占 MATCHED 开局。
		unchanged, rosterErr = jianghuRosterUnchanged(tx, rec.ChallengerCaptainId, memberIDsOf(challengers))
		if rosterErr != nil {
			return false, rosterErr
		}
		if !unchanged {
			rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED)
			tipCode = constants.ErrJianghuTeamChangedAborted
			pushToAll, pushReason = true, "team_changed"
			return true, nil
		}
		readyToFinalize = true
		finalExpected = uint32(state)
		return true, nil
	})
	if err != nil {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: mapJianghuStoreError(err)}, nil
	}
	view := buildJianghuInviteView(updated, nowMs)
	if pushToAll {
		l.pushStatusToAll(finalChallengers, finalTargets, view, pushReason)
	} else {
		if pushToTargetCap {
			l.pushInvite(updated.TargetCaptainId, view)
		}
		if len(pushSide) > 0 {
			l.pushStatusToMembers(pushSide, view, pushReason)
		}
	}
	if tipCode != 0 {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(tipCode), Invite: view}, nil
	}
	if readyToFinalize {
		return l.finalizeMatchFromInvite(store, updated, finalChallengers, finalTargets, finalExpected, rule, nowMs)
	}
	return &matchpb.ConfirmJianghuDuelMemberResponse{Invite: view}, nil
}

func (l *JianghuLogic) RespondJianghuDuelInvite(in *matchpb.RespondJianghuDuelInviteRequest) (*matchpb.RespondJianghuDuelInviteResponse, error) {
	rule := loadJianghuRule()
	if !rule.enabled {
		return &matchpb.RespondJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuDuelDisabled)}, nil
	}
	callerID := authoritativePlayerID(l.ctx, 0)
	if callerID == 0 {
		return &matchpb.RespondJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	store := jianghuStoreOf(l.svcCtx)
	if store == nil {
		return &matchpb.RespondJianghuDuelInviteResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	nowMs := jianghuNowMsFn()
	var (
		tipCode          uint32
		pushReason       string
		pushToAll        bool
		pushTargetTeam   bool
		readyToFinalize  bool
		finalChallengers []*matchpb.JianghuDuelMemberView
		finalTargets     []*matchpb.JianghuDuelMemberView
	)
	updated, err := store.MutateJianghuDuelInvite(l.ctx, in.GetDuelInviteId(), func(rec *matchpb.MatchJianghuDuelInvitationRecord, tx authority.JianghuInviteTx) (bool, error) {
		if rec.TargetCaptainId != callerID {
			tipCode = constants.ErrJianghuNotInviteParticipant
			return false, nil
		}
		if rec.State != uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET) {
			tipCode = constants.ErrJianghuInvitePendingOrExpired
			return false, nil
		}
		challengers, targets, decErr := authority.DecodeMembersSnapshot(rec.MembersPayload)
		if decErr != nil {
			l.Errorf("[jianghu] DecodeMembersSnapshot failed invite=%d: %v", in.GetDuelInviteId(), decErr)
			tipCode = constants.ErrInternal
			return false, nil
		}
		finalChallengers, finalTargets = challengers, targets
		if rec.ExpiresMs > 0 && nowMs > rec.ExpiresMs {
			rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED)
			tipCode = constants.ErrJianghuInvitePendingOrExpired
			pushToAll, pushReason = true, "expired"
			return true, nil
		}
		if !in.GetAccept() {
			rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_DECLINED)
			pushToAll, pushReason = true, "declined"
			return true, nil
		}
		unchanged, rosterErr := jianghuRosterUnchanged(tx, rec.ChallengerCaptainId, memberIDsOf(challengers))
		if rosterErr == nil && unchanged {
			unchanged, rosterErr = jianghuRosterUnchanged(tx, rec.TargetCaptainId, memberIDsOf(targets))
		}
		if rosterErr != nil {
			return false, rosterErr
		}
		if !unchanged {
			rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED)
			tipCode = constants.ErrJianghuTeamChangedAborted
			pushToAll, pushReason = true, "team_changed"
			return true, nil
		}
		for _, m := range targets {
			if m.GetPlayerId() == callerID {
				m.Confirmed = true
			}
		}
		payload, encErr := authority.EncodeMembersSnapshot(challengers, targets)
		if encErr != nil {
			l.Errorf("[jianghu] EncodeMembersSnapshot failed invite=%d: %v", in.GetDuelInviteId(), encErr)
			tipCode = constants.ErrInternal
			return false, nil
		}
		rec.MembersPayload = payload
		if rec.TeamSize > 1 {
			rec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_TARGET_TEAM)
			rec.ConfirmDeadlineMs = nowMs + rule.teamConfirmMs
			rec.ExpiresMs = rec.ConfirmDeadlineMs
			pushTargetTeam = true
			return true, nil
		}
		readyToFinalize = true
		return true, nil
	})
	if err != nil {
		return &matchpb.RespondJianghuDuelInviteResponse{ErrorMessage: mapJianghuStoreError(err)}, nil
	}
	view := buildJianghuInviteView(updated, nowMs)
	if pushToAll {
		l.pushStatusToAll(finalChallengers, finalTargets, view, pushReason)
	} else if pushTargetTeam {
		for _, m := range finalTargets {
			if m.GetPlayerId() != callerID {
				l.pushInvite(m.GetPlayerId(), view)
			}
		}
		l.pushStatusToMembers(finalChallengers, view, "awaiting_target_team")
	}
	if tipCode != 0 {
		return &matchpb.RespondJianghuDuelInviteResponse{ErrorMessage: tipErr(tipCode), Invite: view}, nil
	}
	if readyToFinalize {
		confirmResp, fErr := l.finalizeMatchFromInvite(store, updated, finalChallengers, finalTargets,
			uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET), rule, nowMs)
		if fErr != nil {
			return nil, fErr
		}
		return &matchpb.RespondJianghuDuelInviteResponse{
			ErrorMessage: confirmResp.ErrorMessage,
			Invite:       confirmResp.Invite,
		}, nil
	}
	return &matchpb.RespondJianghuDuelInviteResponse{Invite: view}, nil
}

func (l *JianghuLogic) ListJianghuGrudges(in *matchpb.ListJianghuGrudgesRequest) (*matchpb.ListJianghuGrudgesResponse, error) {
	callerID := authoritativePlayerID(l.ctx, 0)
	if callerID == 0 {
		return &matchpb.ListJianghuGrudgesResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	store := jianghuStoreOf(l.svcCtx)
	if store == nil {
		return &matchpb.ListJianghuGrudgesResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	ownerRev, owned := l.callerOwnerRevision(callerID)
	if !owned {
		return &matchpb.ListJianghuGrudgesResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	entries, err := store.ListJianghuGrudges(l.ctx, callerID, ownerRev)
	if err != nil {
		return &matchpb.ListJianghuGrudgesResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	for _, entry := range entries {
		// 仅暴露布尔在线状态，绝不暴露和平玩家所在地图或坐标。
		entry.PeerOnline = checkJianghuPlayerOnlineFn(l.svcCtx, entry.GetPeerPlayerId())
	}
	nowMs := jianghuNowMsFn()
	queryIDs := []uint64{callerID}
	_, _, teamMembers, err := store.LoadTeamMemberIDs(l.ctx, callerID)
	if err != nil {
		return &matchpb.ListJianghuGrudgesResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	for _, pid := range teamMembers {
		if pid != callerID {
			queryIDs = append(queryIDs, pid)
		}
	}
	seenInvites := make(map[uint64]struct{})
	activeViews := make([]*matchpb.JianghuDuelInviteView, 0, 4)
	for _, qid := range queryIDs {
		activeRecs, aErr := store.ListActiveJianghuDuelInvitesForPlayer(l.ctx, qid, nowMs)
		if aErr != nil {
			return &matchpb.ListJianghuGrudgesResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
		}
		for _, r := range activeRecs {
			if _, dup := seenInvites[r.DuelInviteId]; dup {
				continue
			}
			view := buildJianghuInviteView(r, nowMs)
			if !inviteContainsPlayer(view, callerID) {
				continue
			}
			seenInvites[r.DuelInviteId] = struct{}{}
			activeViews = append(activeViews, view)
		}
	}
	return &matchpb.ListJianghuGrudgesResponse{
		Grudges:       entries,
		ActiveInvites: activeViews,
		ServerTimeMs:  nowMs,
	}, nil
}

func (l *JianghuLogic) DismissJianghuGrudge(in *matchpb.DismissJianghuGrudgeRequest) (*matchpb.DismissJianghuGrudgeResponse, error) {
	callerID := authoritativePlayerID(l.ctx, 0)
	if callerID == 0 {
		return &matchpb.DismissJianghuGrudgeResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	if in.GetPeerPlayerId() == 0 {
		return &matchpb.DismissJianghuGrudgeResponse{ErrorMessage: tipErr(constants.ErrJianghuGrudgeNotFound)}, nil
	}
	store := jianghuStoreOf(l.svcCtx)
	if store == nil {
		return &matchpb.DismissJianghuGrudgeResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	ownerRev, owned := l.callerOwnerRevision(callerID)
	if !owned {
		return &matchpb.DismissJianghuGrudgeResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	found, err := store.DismissJianghuGrudge(l.ctx, callerID, ownerRev, in.GetPeerPlayerId())
	if err != nil {
		return &matchpb.DismissJianghuGrudgeResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	if !found {
		return &matchpb.DismissJianghuGrudgeResponse{ErrorMessage: tipErr(constants.ErrJianghuGrudgeNotFound)}, nil
	}
	return &matchpb.DismissJianghuGrudgeResponse{}, nil
}

func (l *JianghuLogic) NotifyJianghuDuelInvite(in *matchpb.JianghuDuelInviteS2C) (*base.Empty, error) {
	return &base.Empty{}, nil
}

func (l *JianghuLogic) NotifyJianghuDuelStatus(in *matchpb.JianghuDuelStatusS2C) (*base.Empty, error) {
	return &base.Empty{}, nil
}

func (l *JianghuLogic) finalizeMatchFromInvite(
	store authority.JianghuStore,
	rec *matchpb.MatchJianghuDuelInvitationRecord,
	challengers []*matchpb.JianghuDuelMemberView,
	targets []*matchpb.JianghuDuelMemberView,
	expectedState uint32,
	rule jianghuRuleConfig,
	nowMs uint64,
) (*matchpb.ConfirmJianghuDuelMemberResponse, error) {
	sideA := memberIDsOf(challengers)
	sideB := memberIDsOf(targets)
	if code := checkJianghuPlayersAvailableFn(l.svcCtx, sideA, sideB); code != 0 {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(code)}, nil
	}
	if l.svcCtx == nil || l.svcCtx.FriendClient == nil {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	fCtx, fCancel := context.WithTimeout(l.ctx, 2*time.Second)
	relResp, relErr := l.svcCtx.FriendClient.BatchCheckSocialRelations(fCtx, &friendpb.BatchCheckSocialRelationsRequest{
		SideAPlayerIds: sideA,
		SideBPlayerIds: sideB,
	})
	fCancel()
	if relErr != nil || relResp.GetErrorMessage().GetId() != 0 {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy)}, nil
	}
	if relResp.GetHasAnyBlock() {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(constants.ErrJianghuBlockedByPeer)}, nil
	}

	// 先在 SQL FOR UPDATE 锁内原子抢占 MATCHED 终态，确认独占成功后再调用 launchJianghuBattleFn，彻底杜绝并发拒战/超时与已发房竞态。
	claimed := false
	claimedRec, mErr := store.MutateJianghuDuelInvite(l.ctx, rec.DuelInviteId, func(cur *matchpb.MatchJianghuDuelInvitationRecord, _ authority.JianghuInviteTx) (bool, error) {
		if cur.State != expectedState {
			return false, nil
		}
		if cur.ConfirmDeadlineMs > 0 && nowMs > cur.ConfirmDeadlineMs {
			return false, nil
		}
		if cur.ExpiresMs > 0 && nowMs > cur.ExpiresMs {
			return false, nil
		}
		cur.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_MATCHED)
		cur.ConfirmDeadlineMs = 0
		claimed = true
		return true, nil
	})
	if mErr != nil {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: mapJianghuStoreError(mErr)}, nil
	}
	if !claimed {
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(constants.ErrJianghuInvitePendingOrExpired)}, nil
	}

	duelCtx := &battlepb.JianghuDuelBattleContext{
		DuelInviteId:          claimedRec.DuelInviteId,
		WritTier:              claimedRec.WritTier,
		ChallengerCaptainId:   claimedRec.ChallengerCaptainId,
		ChallengerCaptainName: memberNameOf(challengers, claimedRec.ChallengerCaptainId),
		TargetCaptainId:       claimedRec.TargetCaptainId,
		TargetCaptainName:     memberNameOf(targets, claimedRec.TargetCaptainId),
		SideAGuildId:          claimedRec.SideAGuildId,
		SideAGuildName:        claimedRec.SideAGuildName,
		SideBGuildId:          claimedRec.SideBGuildId,
		SideBGuildName:        claimedRec.SideBGuildName,
		RoundLimitOverride:    rule.duelRoundLimit,
		TeamSize:              claimedRec.TeamSize,
	}
	battleID, err := launchJianghuBattleFn(l.ctx, l.svcCtx, claimedRec, sideA, sideB, duelCtx)
	if err != nil {
		l.Errorf("[jianghu] Failed to launch jianghu duel formation invite=%d: %v", claimedRec.DuelInviteId, err)
		if abortErr := store.AbortMatchedJianghuDuelInvite(l.ctx, claimedRec.DuelInviteId); abortErr != nil {
			l.Errorf("[jianghu] Closing invite=%d failed, it stays matched without a battle: %v", claimedRec.DuelInviteId, abortErr)
		}
		claimedRec.State = uint32(matchpb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_ABORTED)
		view := buildJianghuInviteView(claimedRec, nowMs)
		l.pushStatusToAll(challengers, targets, view, "aborted")
		return &matchpb.ConfirmJianghuDuelMemberResponse{ErrorMessage: tipErr(constants.ErrJianghuServiceBusy), Invite: view}, nil
	}
	claimedRec.BattleId = battleID
	// 局已经开了,下面两笔没写成只记日志:战书上少一个局号,或当天少一次下帖次数。
	if err := store.SetJianghuDuelInviteBattleID(l.ctx, claimedRec.DuelInviteId, battleID); err != nil {
		l.Errorf("[jianghu] Recording battle=%d on invite=%d failed: %v", battleID, claimedRec.DuelInviteId, err)
	}
	// 成局不计入“每日未成局 20 次”防骚扰上限。
	if err := store.DecrementDailyUnmatchedOnMatch(l.ctx, claimedRec.ChallengerCaptainId, nowMs); err != nil {
		l.Errorf("[jianghu] Giving back the daily invite count of captain=%d failed invite=%d: %v", claimedRec.ChallengerCaptainId, claimedRec.DuelInviteId, err)
	}
	view := buildJianghuInviteView(claimedRec, nowMs)
	l.pushStatusToAll(challengers, targets, view, "matched")
	return &matchpb.ConfirmJianghuDuelMemberResponse{Invite: view}, nil
}

func launchJianghuDuelFormationDefault(
	ctx context.Context,
	svcCtx *svc.ServiceContext,
	rec *matchpb.MatchJianghuDuelInvitationRecord,
	sideA, sideB []uint64,
	duelCtx *battlepb.JianghuDuelBattleContext,
) (uint64, error) {
	if svcCtx == nil || svcCtx.Authority == nil {
		return 0, errors.New("match authority unavailable")
	}
	members := make([]uint64, 0, len(sideA)+len(sideB))
	memberTeams := make(map[uint64]uint32, len(sideA)+len(sideB))
	for _, pid := range sideA {
		members = append(members, pid)
		memberTeams[pid] = 0
	}
	for _, pid := range sideB {
		members = append(members, pid)
		memberTeams[pid] = 1
	}
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(duelCtx)
	if err != nil {
		return 0, err
	}
	key := &matchpb.MatchDirectIntentRecord{
		Kind:        authority.DirectKindJianghuDuel,
		OwnerId:     rec.ChallengerCaptainId,
		RequestHigh: rec.DuelInviteId,
		RequestLow:  1,
	}
	f, err := reserveGlobalDirect(ctx, svcCtx, key, payload, matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL, 0, members, directOptions{
		memberTeams:        memberTeams,
		jianghuDuelContext: duelCtx,
	})
	if err != nil {
		return 0, err
	}
	if f != nil && f.State < 4 {
		launchGlobalFormation(svcCtx, f)
	}
	return f.GetBattleId(), nil
}

func (l *JianghuLogic) resolveAuthoritativeSide(store authority.JianghuStore, captainID uint64, requested []uint64) ([]uint64, uint32) {
	teamID, leaderID, authMembers, err := store.LoadTeamMemberIDs(l.ctx, captainID)
	if err != nil {
		l.Errorf("[jianghu] LoadTeamMemberIDs failed captain=%d: %v", captainID, err)
		return nil, constants.ErrJianghuServiceBusy
	}
	if leaderID != captainID {
		return nil, constants.ErrJianghuNotInviteParticipant
	}
	normAuth, ok := authority.NormalizeJianghuTeamIDs(captainID, authMembers)
	if !ok {
		return nil, constants.ErrJianghuTeamSizeMismatch
	}
	if teamID == 0 {
		// 单人无队状态：拒绝客户端夹带额外队员。
		if len(requested) > 1 || (len(requested) == 1 && requested[0] != captainID) {
			return nil, constants.ErrJianghuTeamSizeMismatch
		}
		return []uint64{captainID}, 0
	}
	// 组队状态：若客户端显式传入成员清单，须与权威队伍一致（防过时视图）。
	if len(requested) > 0 {
		normReq, reqOK := authority.NormalizeJianghuTeamIDs(captainID, requested)
		if !reqOK || !samePlayerSet(normAuth, normReq) {
			return nil, constants.ErrJianghuTeamChangedAborted
		}
	}
	return normAuth, 0
}

// jianghuRosterUnchanged 核队长还是他、人还是下战书时那几个;没有队伍的人就是他自己一个。读失败回错误,不能当成「队伍变了」把战书作废。
func jianghuRosterUnchanged(tx authority.JianghuInviteTx, captainID uint64, expected []uint64) (bool, error) {
	_, leaderID, members, err := tx.TeamMembers(captainID)
	return err == nil && leaderID == captainID && samePlayerSet(expected, members), err
}

func (l *JianghuLogic) checkSceneEligibility(
	sideA, sideB []uint64,
	payerID uint64,
	writTier matchpb.JianghuWritTier,
	rule jianghuRuleConfig,
	allAreFriends bool,
) uint32 {
	if l.svcCtx == nil || l.svcCtx.SceneNodes == nil {
		return 0
	}
	byEndpoint := make(map[string][]uint64)
	sideASet := make(map[uint64]bool, len(sideA))
	for _, pid := range sideA {
		sideASet[pid] = true
	}
	allIDs := append(append([]uint64(nil), sideA...), sideB...)
	for _, pid := range allIDs {
		loc, err := loadPlayerLocation(l.svcCtx, pid)
		if err != nil {
			l.Errorf("[jianghu] loadPlayerLocation failed player=%d: %v", pid, err)
			return constants.ErrJianghuServiceBusy
		}
		if loc == nil {
			return constants.ErrChallengeTargetOffline
		}
		ep, err := l.svcCtx.SceneNodes.EndpointOf(loc.ZoneId, loc.NodeId)
		if err != nil || ep == "" {
			l.Errorf("[jianghu] scene endpoint unavailable zone=%d node=%d: %v", loc.ZoneId, loc.NodeId, err)
			return constants.ErrJianghuServiceBusy
		}
		byEndpoint[ep] = append(byEndpoint[ep], pid)
	}

	payerChecked := false
	for ep, pids := range byEndpoint {
		req := &scenepb.CheckJianghuDuelEligibilityRequest{
			PlayerIds: pids,
		}
		for _, pid := range pids {
			if pid == payerID {
				req.PayerPlayerId = payerID
				req.WritTier = uint32(writTier)
				if writTier == matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_GOLD_ITEM {
					req.ItemConfigId = rule.goldWritItemID
				} else {
					req.SilverCost = rule.silverWritCost
				}
				payerChecked = true
				break
			}
		}
		resp, err := checkJianghuEligibilityRPCFn(l.ctx, ep, req)
		if err != nil || resp.GetErrorMessage().GetId() != 0 {
			l.Errorf("[jianghu] CheckJianghuDuelEligibility failed ep=%s err=%v tip=%d", ep, err, resp.GetErrorMessage().GetId())
			return constants.ErrJianghuServiceBusy
		}
		if req.PayerPlayerId != 0 && resp.GetPayerSilverFeePending() {
			return constants.ErrJianghuDuelSilverFeePending
		}
		if req.PayerPlayerId != 0 && !resp.GetPayerHasSufficientFee() {
			return constants.ErrJianghuInsufficientWritOrSilver
		}
		for _, entry := range resp.GetPlayers() {
			if !entry.GetOnlineOnNode() {
				return constants.ErrChallengeTargetOffline
			}
			if entry.GetDuelRefuseStrangers() && !allAreFriends {
				if sideASet[entry.GetPlayerId()] {
					return constants.ErrJianghuSelfRefusesStrangers
				}
				return constants.ErrJianghuTargetRefusesStrangers
			}
		}
	}
	if !payerChecked {
		l.Errorf("[jianghu] payer eligibility not checked payer=%d", payerID)
		return constants.ErrJianghuServiceBusy
	}
	return 0
}

// resolveDisplayNames 批量取昵称。查不到的不在结果里:名字留空下发,客户端按 player_id 显示本地化占位,服务端不拼兜底名。
func (l *JianghuLogic) resolveDisplayNames(ids []uint64) map[uint64]string {
	if l.svcCtx == nil || l.svcCtx.DataServiceClient == nil || len(ids) == 0 {
		return nil
	}
	qCtx, cancel := context.WithTimeout(l.ctx, time.Second)
	defer cancel()
	resp, err := l.svcCtx.DataServiceClient.BatchGetPlayerName(qCtx, &dspb.BatchGetPlayerNameRequest{PlayerIds: ids})
	if err != nil {
		l.Errorf("[jianghu] Resolve display names failed, the invite goes out without names: players=%d err=%v", len(ids), err)
		return nil
	}
	return resp.GetNames()
}

// resolvePureGuild 校验一侧全员是否同属同一个帮会；仅当全员同帮时才返回非 0 guild_id。
// 查不出来返回错误:帮会冻结在战书里,帮派恩怨只按它记,当成「不是同帮小队」的话这一局永远算不到两帮头上。
func (l *JianghuLogic) resolvePureGuild(members []uint64) (uint64, string, error) {
	if l.svcCtx == nil || l.svcCtx.GuildClient == nil || len(members) == 0 {
		return 0, "", nil
	}
	var commonID uint64
	var commonName string
	for _, pid := range members {
		qCtx, cancel := context.WithTimeout(l.ctx, time.Second)
		resp, err := l.svcCtx.GuildClient.GetPlayerGuild(qCtx, &guildpb.GetPlayerGuildRequest{PlayerId: pid})
		cancel()
		if err != nil {
			return 0, "", fmt.Errorf("read guild of player %d: %w", pid, err)
		}
		gid := resp.GetGuild().GetGuildId() // 没入帮时回的是提示码,没有帮会
		if gid == 0 || (commonID != 0 && commonID != gid) {
			return 0, "", nil
		}
		commonID, commonName = gid, resp.GetGuild().GetName()
	}
	return commonID, commonName, nil
}

// callerOwnerRevision 取调用者本次会话的归属修订号,恩怨录的读与勾销按它选桶。
//
// 会话身份由入口准入放进 ctx(roleidentity.EntryInterceptor),并已按角色护栏副本核过它此刻仍是这名角色的主人
// (roleidentity.OwnershipInterceptor)。角色过户之后新主人拿到的一定是新修订号,读到的是自己的空恩怨录,
// 也勾销不到前任的记录。拿不到就拒绝,不猜一个值。
func (l *JianghuLogic) callerOwnerRevision(callerID uint64) (uint64, bool) {
	original, ok := roleidentity.Original(l.ctx)
	if !ok || original.GetRole().GetPlayerId() != callerID || original.GetOwnerRevision() == 0 {
		return 0, false
	}
	return original.GetOwnerRevision(), true
}

// ownerIdentity 读网络画像行里的归属,只用来给战书记录留一份发起时的参考值(ChallengerAccount 等四列,没有读者按它判断)。
// 画像行只在玩家请求地域探测计划时刷新:角色过户之后它仍是旧主人的值,没探测过的角色查不到。
// 任何要按归属隔离或授权的地方都不能用它:调用者本人用 callerOwnerRevision,对局双方用成局时冻结的修订号。
func (l *JianghuLogic) ownerIdentity(playerID uint64) (string, uint64) {
	if l.svcCtx != nil && l.svcCtx.Authority != nil {
		qCtx, cancel := context.WithTimeout(l.ctx, time.Second)
		p, _, err := l.svcCtx.Authority.Profile(qCtx, playerID)
		cancel()
		if err == nil && p != nil {
			return p.GetOwnerAccount(), p.GetOwnerRevision()
		}
	}
	return "", 0
}

// nextID 发战书号(battle 号段)。发号器没装配时拒绝,调用方回「服务忙」:不退回用当前毫秒当号,
// 毫秒值单调、同一毫秒会撞号,也违背主键打散的前提(docs/design/horizontal-scale-logical-db.md §8.6)。
// 同包别的入口(切磋卡、残局、赛事)在发号器缺失时同样直接拒绝。
func (l *JianghuLogic) nextID() (uint64, error) {
	if l.svcCtx == nil || l.svcCtx.BattleIDGen == nil {
		return 0, errors.New("jianghu duel: battle id generator is not configured")
	}
	return l.svcCtx.BattleIDGen.Generate()
}

func (l *JianghuLogic) pushInvite(toPlayerID uint64, view *matchpb.JianghuDuelInviteView) {
	if err := pushJianghuToPlayerFn(l.ctx, l.svcCtx, toPlayerID,
		uint32(game.MatchServiceNotifyJianghuDuelInviteMessageId),
		&matchpb.JianghuDuelInviteS2C{Invite: view}); err != nil && !errors.Is(err, errPlayerOffline) {
		l.Errorf("[jianghu] Push invite failed player=%d invite=%d: %v", toPlayerID, view.GetDuelInviteId(), err)
	}
}

func (l *JianghuLogic) pushStatusToMembers(members []*matchpb.JianghuDuelMemberView, view *matchpb.JianghuDuelInviteView, reason string) {
	msg := &matchpb.JianghuDuelStatusS2C{Invite: view, ReasonCode: reason}
	for _, m := range members {
		if m.GetPlayerId() == 0 {
			continue
		}
		if err := pushJianghuToPlayerFn(l.ctx, l.svcCtx, m.GetPlayerId(),
			uint32(game.MatchServiceNotifyJianghuDuelStatusMessageId), msg); err != nil && !errors.Is(err, errPlayerOffline) {
			l.Errorf("[jianghu] Push status failed player=%d invite=%d reason=%s: %v", m.GetPlayerId(), view.GetDuelInviteId(), reason, err)
		}
	}
}

func (l *JianghuLogic) pushStatusToAll(challengers, targets []*matchpb.JianghuDuelMemberView, view *matchpb.JianghuDuelInviteView, reason string) {
	l.pushStatusToMembers(challengers, view, reason)
	l.pushStatusToMembers(targets, view, reason)
}

func buildJianghuInviteView(rec *matchpb.MatchJianghuDuelInvitationRecord, nowMs uint64) *matchpb.JianghuDuelInviteView {
	if rec == nil {
		return nil
	}
	challengers, targets, _ := authority.DecodeMembersSnapshot(rec.MembersPayload)
	return &matchpb.JianghuDuelInviteView{
		DuelInviteId:          rec.DuelInviteId,
		WritTier:              matchpb.JianghuWritTier(rec.WritTier),
		TeamSize:              rec.TeamSize,
		State:                 matchpb.JianghuDuelInviteState(rec.State),
		ChallengerCaptainId:   rec.ChallengerCaptainId,
		ChallengerCaptainName: memberNameOf(challengers, rec.ChallengerCaptainId),
		TargetCaptainId:       rec.TargetCaptainId,
		TargetCaptainName:     memberNameOf(targets, rec.TargetCaptainId),
		SideAGuildId:          rec.SideAGuildId,
		SideAGuildName:        rec.SideAGuildName,
		SideBGuildId:          rec.SideBGuildId,
		SideBGuildName:        rec.SideBGuildName,
		ChallengerMembers:     challengers,
		TargetMembers:         targets,
		CreatedAtMs:           rec.CreatedMs,
		ExpiresAtMs:           rec.ExpiresMs,
		ConfirmDeadlineMs:     rec.ConfirmDeadlineMs,
		BattleId:              rec.BattleId,
		ServerTimeMs:          nowMs,
	}
}

func mapJianghuStoreError(err error) *base.TipInfoMessage {
	switch {
	case errors.Is(err, authority.ErrJianghuSameTargetCooldown):
		return tipErr(constants.ErrJianghuSameTargetCooldown)
	case errors.Is(err, authority.ErrJianghuDailyInviteLimitReached):
		return tipErr(constants.ErrJianghuDailyInviteLimitReached)
	case errors.Is(err, authority.ErrJianghuInvitePending), errors.Is(err, authority.ErrJianghuInviteNotFound),
		errors.Is(err, authority.ErrOriginalPlayer): // 有一方队长已注销、冻结或换主:正常的拒绝,不能落到标了故障的「服务繁忙」
		return tipErr(constants.ErrJianghuInvitePendingOrExpired)
	default:
		return tipErr(constants.ErrJianghuServiceBusy)
	}
}

func memberIDsOf(views []*matchpb.JianghuDuelMemberView) []uint64 {
	out := make([]uint64, 0, len(views))
	for _, m := range views {
		if m.GetPlayerId() != 0 {
			out = append(out, m.GetPlayerId())
		}
	}
	return out
}

// memberNameOf 取战书快照里的昵称;发战书时没查到就是空串。
func memberNameOf(views []*matchpb.JianghuDuelMemberView, pid uint64) string {
	for _, m := range views {
		if m.GetPlayerId() == pid {
			return m.GetName()
		}
	}
	return ""
}

func samePlayerSet(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	sa := append([]uint64(nil), a...)
	sb := append([]uint64(nil), b...)
	sort.Slice(sa, func(i, j int) bool { return sa[i] < sa[j] })
	sort.Slice(sb, func(i, j int) bool { return sb[i] < sb[j] })
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

func hasPlayerOverlap(a, b []uint64) bool {
	set := make(map[uint64]struct{}, len(a))
	for _, id := range a {
		set[id] = struct{}{}
	}
	for _, id := range b {
		if _, ok := set[id]; ok {
			return true
		}
	}
	return false
}

func inviteContainsPlayer(view *matchpb.JianghuDuelInviteView, playerID uint64) bool {
	if view == nil || playerID == 0 {
		return false
	}
	if view.GetChallengerCaptainId() == playerID || view.GetTargetCaptainId() == playerID {
		return true
	}
	for _, m := range view.GetChallengerMembers() {
		if m.GetPlayerId() == playerID {
			return true
		}
	}
	for _, m := range view.GetTargetMembers() {
		if m.GetPlayerId() == playerID {
			return true
		}
	}
	return false
}

// ---- 开战播报与战果结算（供 gather.go / rating.go 复用）----
// 普通战书银两的退还只有 scene 一条通道(2026-11-26,数据覆写审计 r2 第 4 轮,群仙问道赛设计 V1 第七节「生死状退费」):
// scene 预扣时把待退标记随存档原子落盘,取消备战一律按标记在线退、作废由 scene 按 SQL 终局复核退;match 不发退费邮件,
// 取消也从不要求 scene 跳过退还,两条通道叠加成双退的路径因此不存在。

func publishJianghuWorldNotice(svcCtx *svc.ServiceContext, req *chatpb.PublishSystemWorldNoticeRequest) {
	if svcCtx == nil || svcCtx.ChatClient == nil || req == nil {
		return
	}
	// 公告正文一次成文、全服共用一份,补不了「按各人语种显示的占位名」;缺名字就不播,chat 也会拒收。
	if req.GetActorAName() == "" || req.GetActorBName() == "" {
		logx.Infof("[jianghu] World notice skipped: a captain name is unknown notice_id=%s template=%d",
			req.GetNoticeId(), req.GetTemplateId())
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := svcCtx.ChatClient.PublishSystemWorldNotice(ctx, req)
	if err != nil || resp.GetErrorMessage().GetId() != 0 {
		logx.Errorf("[jianghu] PublishSystemWorldNotice failed notice_id=%s template=%d tip=%d err=%v",
			req.GetNoticeId(), req.GetTemplateId(), resp.GetErrorMessage().GetId(), err)
	}
}

func publishJianghuDuelStartNotice(svcCtx *svc.ServiceContext, battleID uint64, duelCtx *battlepb.JianghuDuelBattleContext) {
	if duelCtx == nil || battleID == 0 {
		return
	}
	tmpl := chatpb.SystemWorldNoticeTemplate_SYSTEM_WORLD_NOTICE_JIANGHU_DUEL_START_SILVER
	if duelCtx.GetWritTier() == uint32(matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_GOLD_ITEM) {
		tmpl = chatpb.SystemWorldNoticeTemplate_SYSTEM_WORLD_NOTICE_JIANGHU_DUEL_START_GOLD
	}
	publishJianghuWorldNotice(svcCtx, &chatpb.PublishSystemWorldNoticeRequest{
		NoticeId:   fmt.Sprintf("jh_duel:%d:start", battleID),
		TemplateId: tmpl,
		BattleId:   battleID,
		ActorAName: duelCtx.GetChallengerCaptainName(),
		ActorBName: duelCtx.GetTargetCaptainName(),
		TeamSize:   duelCtx.GetTeamSize(),
	})
}

// jianghuFrozenCaptainOwners 取成局时冻结进上下文的双方队长归属修订号,按 player_id 索引。任一方缺失回 false。
func jianghuFrozenCaptainOwners(duelCtx *battlepb.JianghuDuelBattleContext) (map[uint64]uint64, bool) {
	challengerRevision := duelCtx.GetChallengerCaptainOwnerRevision()
	targetRevision := duelCtx.GetTargetCaptainOwnerRevision()
	if challengerRevision == 0 || targetRevision == 0 {
		return nil, false
	}
	return map[uint64]uint64{
		duelCtx.GetChallengerCaptainId(): challengerRevision,
		duelCtx.GetTargetCaptainId():     targetRevision,
	}, true
}

func applyJianghuDuelResult(svcCtx *svc.ServiceContext, event *kafkapb.BattleResultEvent) (string, error) {
	duelCtx := event.GetJianghuDuelContext()
	if duelCtx == nil || event.GetBattleId() == 0 {
		return ratingOutcomeIgnored, nil
	}
	rule := loadJianghuRule()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// 作废局或 0 回合局：不写入恩怨录，普通战书银两由 scene 随收件箱原子退还（不在此处发重复邮件）。
	if event.GetOutcome() == battlepb.EBattleOutcome_BATTLE_OUTCOME_VOID || event.GetTotalRounds() == 0 {
		return ratingOutcomeIgnored, nil
	}

	store := jianghuStoreOf(svcCtx)
	if store == nil {
		return ratingOutcomeError, errors.New("jianghu store unavailable")
	}
	// 个人恩怨录记在对局时刻的主人名下:只认成局提交点冻结进上下文的两个归属修订号(freezeJianghuCaptainOwners),这里不查任何表。
	// 原来在结果到达时读网络画像行(match_network_profile):那一行只在玩家请求探测计划时刷新,角色过户之后仍是旧主人的修订号,
	// 查不到时还按 0 记进没人读的桶,而入账闸门已经提交、无法补记(数据覆写审计 r2 第 5 轮)。
	ownerRevs, ok := jianghuFrozenCaptainOwners(duelCtx)
	if !ok {
		// 没有冻结归属的只会是这次修改之前成局的遗留对局。重试也不会变出归属,不能回错误卡住结果分区;记到谁名下都可能是错的,所以不记。
		logx.Errorf("[jianghu] Duel result carries no frozen captain owner revision; personal grudge book skipped battle=%d invite=%d",
			event.GetBattleId(), duelCtx.GetDuelInviteId())
		return ratingOutcomeIgnored, nil
	}

	summary, applied, err := store.ApplyJianghuDuelBattleResult(ctx, event, ownerRevs)
	if err != nil {
		return ratingOutcomeError, err
	}
	if !applied {
		return ratingOutcomeDuplicate, nil
	}
	if summary == (authority.JianghuBattleGrudgeSummary{}) {
		return ratingOutcomeApplied, nil // 有一方在入账之前就注销了:不播报,免得把他的名字又发到世界频道
	}

	// 战果系统模板播报 + 宿敌连胜/终结高光播报。
	winnerName, loserName := duelCtx.GetChallengerCaptainName(), duelCtx.GetTargetCaptainName()
	if event.GetOutcome() == battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN {
		winnerName, loserName = duelCtx.GetTargetCaptainName(), duelCtx.GetChallengerCaptainName()
	}
	if summary.IsDraw {
		publishJianghuWorldNotice(svcCtx, &chatpb.PublishSystemWorldNoticeRequest{
			NoticeId:    fmt.Sprintf("jh_duel:%d:end", event.GetBattleId()),
			TemplateId:  chatpb.SystemWorldNoticeTemplate_SYSTEM_WORLD_NOTICE_JIANGHU_DUEL_DRAW,
			BattleId:    event.GetBattleId(),
			ActorAName:  duelCtx.GetChallengerCaptainName(),
			ActorBName:  duelCtx.GetTargetCaptainName(),
			TotalRounds: event.GetTotalRounds(),
			TeamSize:    duelCtx.GetTeamSize(),
		})
		return ratingOutcomeApplied, nil
	}

	endTmpl := chatpb.SystemWorldNoticeTemplate_SYSTEM_WORLD_NOTICE_JIANGHU_DUEL_WIN_SILVER
	if duelCtx.GetWritTier() == uint32(matchpb.JianghuWritTier_JIANGHU_WRIT_TIER_GOLD_ITEM) {
		endTmpl = chatpb.SystemWorldNoticeTemplate_SYSTEM_WORLD_NOTICE_JIANGHU_DUEL_WIN_GOLD
	}
	publishJianghuWorldNotice(svcCtx, &chatpb.PublishSystemWorldNoticeRequest{
		NoticeId:    fmt.Sprintf("jh_duel:%d:end", event.GetBattleId()),
		TemplateId:  endTmpl,
		BattleId:    event.GetBattleId(),
		ActorAName:  winnerName,
		ActorBName:  loserName,
		TotalRounds: event.GetTotalRounds(),
		TeamSize:    duelCtx.GetTeamSize(),
	})

	if summary.WinnerNewWinStreak >= rule.streakHighlightThreshold {
		publishJianghuWorldNotice(svcCtx, &chatpb.PublishSystemWorldNoticeRequest{
			NoticeId:    fmt.Sprintf("jh_duel:%d:streak", event.GetBattleId()),
			TemplateId:  chatpb.SystemWorldNoticeTemplate_SYSTEM_WORLD_NOTICE_JIANGHU_DUEL_STREAK_MILESTONE,
			BattleId:    event.GetBattleId(),
			ActorAName:  winnerName,
			ActorBName:  loserName,
			StreakCount: summary.WinnerNewWinStreak,
			TeamSize:    duelCtx.GetTeamSize(),
		})
	}
	if summary.LoserPrevWinStreak >= rule.streakHighlightThreshold {
		publishJianghuWorldNotice(svcCtx, &chatpb.PublishSystemWorldNoticeRequest{
			NoticeId:    fmt.Sprintf("jh_duel:%d:streak_break", event.GetBattleId()),
			TemplateId:  chatpb.SystemWorldNoticeTemplate_SYSTEM_WORLD_NOTICE_JIANGHU_DUEL_STREAK_BROKEN,
			BattleId:    event.GetBattleId(),
			ActorAName:  winnerName,
			ActorBName:  loserName,
			StreakCount: summary.LoserPrevWinStreak,
			TeamSize:    duelCtx.GetTeamSize(),
		})
	}
	return ratingOutcomeApplied, nil
}
