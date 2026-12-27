package logic

import (
	"context"
	"errors"

	"match/generated/pb/game"
	"match/internal/authority"
	"match/internal/constants"
	"match/internal/metrics"
	"match/internal/svc"
	battlepb "proto/battle"
	pb "proto/match"
	"shared/rolefence"

	"google.golang.org/protobuf/proto"
)

const (
	rankedRematchMaxTTLSeconds = 15
	// rankedRematchMaxWindowMs 限制「不服再战」只能在原 1V1 论剑终局后 10 分钟内发起，防止重放陈年旧局骚扰对手。
	rankedRematchMaxWindowMs uint64 = 10 * 60 * 1000
	// openChallengeShareTTLMs 开放式 1V1 好友切磋分享票有效期（10 分钟）。
	openChallengeShareTTLMs uint64 = 10 * 60 * 1000
)

func challengeTTLSecondsFor(baseSeconds int, rules *battlepb.CustomDuelRules) int {
	if rules != nil && rules.GetRematchSourceBattleId() != 0 && (baseSeconds <= 0 || baseSeconds > rankedRematchMaxTTLSeconds) {
		return rankedRematchMaxTTLSeconds
	}
	return baseSeconds
}

func (l *ChallengeLogic) createGlobalChallenge(in *pb.ChallengePlayerRequest, challenger uint64) (*pb.ChallengePlayerResponse, error) {
	if rules := in.GetCustomRules(); rules != nil && rules.GetRematchSourceBattleId() != 0 {
		if err := l.svcCtx.Authority.ValidateRankedRematchSource(l.ctx, rules.GetRematchSourceBattleId(), challenger, in.TargetPlayerId, rankedRematchMaxWindowMs); err != nil {
			if errors.Is(err, authority.ErrRankedRematchInvalid) {
				metrics.ObserveChallenge("invite", "rematch_invalid")
				return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrChallengeExpired)}, nil
			}
			l.Errorf("[challenge] Failed to verify ranked rematch source battle=%d challenger=%d target=%d: %v",
				rules.GetRematchSourceBattleId(), challenger, in.TargetPlayerId, err)
			return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
		}
	}
	if in.GetOpenShareTicket() {
		if rules := in.GetCustomRules(); rules != nil && rules.GetRematchSourceBattleId() != 0 {
			return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrChallengeExpired)}, nil
		}
		locked, err := isPlayerBattleLocked(l.svcCtx, challenger)
		if err != nil {
			return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
		}
		if locked {
			return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrChallengeSelfBusy)}, nil
		}
		id, err := l.svcCtx.BattleIDGen.Generate()
		if err != nil {
			return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
		}
		var rulesPayload []byte
		if rules := in.GetCustomRules(); rules != nil {
			rulesPayload, err = proto.MarshalOptions{Deterministic: true}.Marshal(rules)
			if err != nil {
				return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
			}
		}
		invitation, err := l.svcCtx.Authority.CreateOpenChallengeWithRules(l.ctx, id, challenger, in.BattleConfigId, openChallengeShareTTLMs, rulesPayload)
		if err != nil {
			return l.globalChallengeCreateFailure(err), nil
		}
		metrics.ObserveChallenge("invite", "open_share_ok")
		return &pb.ChallengePlayerResponse{ChallengeId: invitation.ChallengeId}, nil
	}
	blocker, err := l.duelBlocker(challenger, in.TargetPlayerId)
	if err != nil {
		return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	if blocker != 0 {
		return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(blocker)}, nil
	}
	id, err := l.svcCtx.BattleIDGen.Generate()
	if err != nil {
		return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	var rulesPayload []byte
	if rules := in.GetCustomRules(); rules != nil {
		rulesPayload, err = proto.MarshalOptions{Deterministic: true}.Marshal(rules)
		if err != nil {
			return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
		}
	}
	ttlSeconds := challengeTTLSecondsFor(l.challengeTTL(), in.GetCustomRules())
	invitation, err := l.svcCtx.Authority.CreateChallengeWithRules(l.ctx, id, challenger, in.TargetPlayerId, in.BattleConfigId, uint64(ttlSeconds)*1000, rulesPayload)
	if err != nil {
		return l.globalChallengeCreateFailure(err), nil
	}
	challengerName := challengePublicName(l.ctx, l.svcCtx, challenger)
	notification := globalChallengeInvitationNotice(invitation, challengerName)
	if err = pushToPlayer(l.ctx, l.svcCtx, invitation.TargetPlayerId, uint32(game.MatchServiceNotifyChallengeInviteMessageId), notification); err != nil {
		// 通知失败不撤销已提交原件；同正文重试会重推原编号且不刷新有效期。
		metrics.ObserveChallenge("invite", "push_failed")
		return &pb.ChallengePlayerResponse{ChallengeId: invitation.ChallengeId, ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	metrics.ObserveChallenge("invite", "ok")
	return &pb.ChallengePlayerResponse{ChallengeId: invitation.ChallengeId}, nil
}

// duelBlocker 是这场切磋现在打不成的原因,回给 self 看的 tip 码,打得成回 0:自己在别的战斗里、对方在别的战斗里、对方不在线。
// 发起和应战共用:开放约战票十分钟内有效,应战时发起人可能早就去打别的、或者下线了。
func (l *ChallengeLogic) duelBlocker(self, other uint64) (uint32, error) {
	for _, player := range []uint64{self, other} {
		locked, err := isPlayerBattleLocked(l.svcCtx, player)
		if err != nil {
			return 0, err
		}
		if locked && player == self {
			return constants.ErrChallengeSelfBusy, nil
		}
		if locked {
			return constants.ErrChallengeTargetBusy, nil
		}
	}
	session, err := loadPlayerSession(l.svcCtx, other)
	if err != nil {
		return 0, err
	}
	if !isSessionOnline(session) {
		return constants.ErrChallengeTargetOffline, nil
	}
	return 0, nil
}

// globalChallengeCreateFailure 把发起切磋的失败映射成客户端结论。
//
// 自愈读不到目录时事务已回滚,邀请确定没写。回故障 tip 的话排空证明会被打成 Hold(规格 §3.6),所以回非故障的 tip,玩家重新发起就行。
// 只有走到提交的失败才是「尚未确认」。
func (l *ChallengeLogic) globalChallengeCreateFailure(err error) *pb.ChallengePlayerResponse {
	switch {
	case errors.Is(err, authority.ErrChallengePending):
		return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrChallengePending)}
	case errors.Is(err, authority.ErrOriginalPlayer), errors.Is(err, authority.ErrChallengeExpired):
		return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrChallengeExpired)}
	case errors.Is(err, rolefence.ErrUnavailable):
		return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrChallengeExpired)}
	default:
		l.Error("global challenge invite original commit unconfirmed")
		return &pb.ChallengePlayerResponse{ErrorMessage: tipErr(constants.ErrInternal)}
	}
}

func decodeCustomDuelRules(payload []byte) *battlepb.CustomDuelRules {
	if len(payload) == 0 {
		return nil
	}
	rules := &battlepb.CustomDuelRules{}
	if err := proto.Unmarshal(payload, rules); err != nil {
		return nil
	}
	return rules
}

func globalChallengeInvitationNotice(invitation *pb.MatchChallengeInvitationRecord, publicName string) *pb.ChallengeInviteS2C {
	return &pb.ChallengeInviteS2C{
		ChallengeId:    invitation.ChallengeId,
		ChallengerId:   invitation.ChallengerPlayerId,
		ChallengerName: publicName,
		BattleConfigId: invitation.ConfigId,
		ExpiresAtMs:    invitation.ExpiresMs,
		CustomRules:    decodeCustomDuelRules(invitation.CustomRulesPayload),
	}
}

func challengePublicName(ctx context.Context, s *svc.ServiceContext, player uint64) string {
	return s.PublicPlayerNames(ctx, []uint64{player})[player]
}

func (l *ChallengeLogic) globalChallengeFailure(err error) (*pb.RespondChallengeResponse, error) {
	switch {
	case errors.Is(err, authority.ErrChallengeNotTarget):
		return &pb.RespondChallengeResponse{ErrorMessage: tipErr(constants.ErrChallengeNotTarget)}, nil
	// 有一方还在排队或别的对局里。要排在「已过期」前面判:它同时也是 ErrDirectConflict,而这张战书其实还能用。
	case errors.Is(err, authority.ErrMatchEntryOccupied):
		return &pb.RespondChallengeResponse{ErrorMessage: tipErr(constants.ErrAlreadyQueued)}, nil
	// 眼下没有双方都合适的机房。应战人自己刚测过速,测速过期的只会是发起人那边(断网、客户端切到后台停了续测),等一会儿再点就行,不算故障。
	case errors.Is(err, authority.ErrNoRegionWithinLatency), errors.Is(err, authority.ErrProbeRequired):
		return &pb.RespondChallengeResponse{ErrorMessage: tipErr(constants.ErrNoRegionWithinLatency)}, nil
	case errors.Is(err, authority.ErrChallengeExpired), errors.Is(err, authority.ErrOriginalPlayer), errors.Is(err, authority.ErrDirectConflict), errors.Is(err, authority.ErrDirectCancelled):
		return &pb.RespondChallengeResponse{ErrorMessage: tipErr(constants.ErrChallengeExpired)}, nil
	default:
		l.Error("global challenge decision original commit unconfirmed")
		return &pb.RespondChallengeResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
}

func (l *ChallengeLogic) respondGlobalChallenge(in *pb.RespondChallengeRequest, responder uint64) (*pb.RespondChallengeResponse, error) {
	if !in.Accept {
		// 对尚未被认领的开放式分享票点「关闭/拒绝」仅本地收起预览，不把群聊共享约战票标成拒绝作废，以免其他群友点不开。
		preview, pErr := l.svcCtx.Authority.PreviewChallengeInvite(l.ctx, in.ChallengeId, responder)
		if pErr != nil && !errors.Is(pErr, authority.ErrChallengeExpired) && !errors.Is(pErr, authority.ErrChallengeNotTarget) {
			return l.globalChallengeFailure(pErr)
		}
		if pErr == nil && preview.GetTargetPlayerId() == 0 {
			return &pb.RespondChallengeResponse{}, nil
		}
	}
	invitation, err := l.svcCtx.Authority.ChallengeForActor(l.ctx, in.ChallengeId, responder)
	if err != nil {
		return l.globalChallengeFailure(err)
	}
	var formation *pb.MatchFormationRecord
	var group []*pb.MatchAuthorityTicketRecord
	if invitation.State == 1 && in.Accept {
		blocker, e := l.duelBlocker(responder, invitation.ChallengerPlayerId)
		if e != nil {
			return l.globalChallengeFailure(e)
		}
		if blocker != 0 {
			return &pb.RespondChallengeResponse{ErrorMessage: tipErr(blocker)}, nil
		}
		customRules := decodeCustomDuelRules(invitation.CustomRulesPayload)
		opts := directOptions{customDuelRules: customRules}
		if customRules != nil && customRules.GetUseFreePreset() {
			rankedCtx, presetErr := buildCustomDuelFreePresetContext(l.svcCtx, invitation.ChallengerPlayerId, invitation.TargetPlayerId, customRules, in.GetResponderCharacterPresetId(), in.GetResponderPetPresetId())
			if presetErr != nil {
				return &pb.RespondChallengeResponse{ErrorMessage: tipErr(constants.ErrRankedPresetInvalid)}, nil
			}
			opts.rankedContext = rankedCtx
		}
		formation, group, err = buildGlobalDirect(l.ctx, l.svcCtx, pb.MatchMode_MATCH_MODE_PVP_CHALLENGE, invitation.ConfigId, []uint64{invitation.ChallengerPlayerId, invitation.TargetPlayerId}, nil, opts)
		if err != nil {
			return l.globalChallengeFailure(err)
		}
	}
	formation, changed, err := l.svcCtx.Authority.DecideChallenge(l.ctx, invitation, in.Accept, formation, group)
	if err != nil {
		return l.globalChallengeFailure(err)
	}
	if changed {
		l.pushResult(invitation.ChallengerPlayerId, invitation.ChallengeId, in.Accept, responder)
		if in.Accept {
			l.pushResult(responder, invitation.ChallengeId, true, responder)
		}
	}
	if in.Accept && formation == nil {
		original, err := l.svcCtx.Authority.DirectAdmission(l.ctx, &pb.MatchDirectIntentRecord{Kind: 3, OwnerId: responder, RequestLow: invitation.ChallengeId})
		if err != nil {
			return l.globalChallengeFailure(err)
		}
		if original == nil || !original.ExitPrepared {
			return l.globalChallengeFailure(authority.ErrDirectConflict)
		}
		formation, err = resumeGlobalDirectAdmission(l.ctx, l.svcCtx, original)
		if err != nil {
			return l.globalChallengeFailure(err)
		}
	}
	if formation != nil && formation.State < 4 {
		launchGlobalFormation(l.svcCtx, formation)
	}
	return &pb.RespondChallengeResponse{}, nil
}

// buildCustomDuelFreePresetContext 为道友切磋坊公平 3×3 免费模板构建非计分上下文（season_id=0, use_free_preset=true）。
func buildCustomDuelFreePresetContext(s *svc.ServiceContext, challengerID, responderID uint64, rules *battlepb.CustomDuelRules, respChar, respPet uint32) (*battlepb.RankedMatchContext, error) {
	var ruleVersion uint32
	var fingerprint string
	var defChar, defPet uint32 = 101, 201
	var cat interface {
		RuleVersion() uint32
		Fingerprint() string
		DefaultPresets() (uint32, uint32)
		IsValidPair(uint32, uint32) bool
		IsAvailableForPvpTeamSize(uint32, uint32) bool
	}
	if s != nil && s.Authority != nil && s.Authority.RankedCatalog() != nil {
		cat = s.Authority.RankedCatalog()
		ruleVersion = cat.RuleVersion()
		fingerprint = cat.Fingerprint()
		defChar, defPet = cat.DefaultPresets()
	}
	cloneRule := rules.GetSkillCloneRule()
	chChar := rules.GetChallengerCharacterPresetId()
	if chChar == 0 || cloneRule != battlepb.SkillCloneRuleKind_SKILL_CLONE_NONE {
		chChar = defChar
	}
	chPet := rules.GetChallengerPetPresetId()
	if cloneRule != battlepb.SkillCloneRuleKind_SKILL_CLONE_NONE {
		chPet = 0
		respChar = defChar
		respPet = 0
	} else {
		if chPet == 0 {
			chPet = defPet
		}
		if respChar == 0 {
			respChar = defChar
		}
		if respPet == 0 {
			respPet = defPet
		}
		if cat != nil && (!cat.IsValidPair(chChar, chPet) || !cat.IsValidPair(respChar, respPet)) {
			return nil, authority.ErrRankedPresetInvalid
		}
		// 切磋坊每侧 1 人:支援预设(RankedPreset.min_pvp_team_size = 3 的守心、护主)不提供,场景快照还会再拦一次。
		if cat != nil {
			for _, presetID := range []uint32{chChar, chPet, respChar, respPet} {
				if !cat.IsAvailableForPvpTeamSize(presetID, 1) {
					return nil, authority.ErrRankedPresetInvalid
				}
			}
		}
	}
	return &battlepb.RankedMatchContext{
		SeasonId:          0,
		RuleVersion:       ruleVersion,
		TeamSize:          1,
		ConfigFingerprint: fingerprint,
		UseFreePreset:     true,
		SkillCloneRule:    cloneRule,
		Members: []*battlepb.RankedMemberLoadout{
			{
				PlayerId: challengerID,
				Presets:  &battlepb.RankedPresetSelection{CharacterPresetId: chChar, PetPresetId: chPet},
			},
			{
				PlayerId: responderID,
				Presets:  &battlepb.RankedPresetSelection{CharacterPresetId: respChar, PetPresetId: respPet},
			},
		},
	}, nil
}
