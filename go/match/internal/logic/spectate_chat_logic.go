package logic

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"match/internal/authority"
	"match/internal/constants"
	"match/internal/spectatechat"
	"match/internal/svc"

	battlepb "proto/battle"
	base "proto/common/base"
	cgpb "proto/content_guard"
	matchpb "proto/match"

	"shared/contentguard"
	"shared/generated/pb/table"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"
)

// spectateChatRoomInfo 是从权威成局原件提取的不可变房间事实，供观战交流与喝彩共同执法。
type spectateChatRoomInfo struct {
	battleID     uint64
	tournament   bool // 锦标赛对局（含热身），只有它能喝彩
	visibility   battlepb.ESpectateVisibility
	chatEnabled  bool
	ended        bool
	deadlineMs   uint64
	participants map[uint64]struct{}
}

// loadSpectateChatRoomFn 读 SQL 权威成局原件；单测可替换而不起 TiDB（与 loadSpectateBattleFn 同一接缝）。
var loadSpectateChatRoomFn = loadSpectateChatRoom

func loadSpectateChatRoom(ctx context.Context, svcCtx *svc.ServiceContext, battleID uint64, now uint64) (*spectateChatRoomInfo, error) {
	if svcCtx == nil || svcCtx.Authority == nil {
		return nil, nil
	}
	f, err := svcCtx.Authority.Formation(ctx, battleID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(f.CreateRequest) == 0 {
		return nil, nil
	}
	create := &battlepb.CreateBattleRequest{}
	if err := proto.Unmarshal(f.CreateRequest, create); err != nil {
		return nil, err
	}
	participants := make(map[uint64]struct{}, len(create.Players))
	for _, p := range create.Players {
		if p != nil && !p.GetAiControlled() && p.GetPlayerId() != 0 {
			participants[p.GetPlayerId()] = struct{}{}
		}
	}
	ended := authority.FormationOutcomeDecided(f) || (f.DeadlineMs > 0 && now > f.DeadlineMs)
	return &spectateChatRoomInfo{
		battleID:     f.BattleId,
		tournament:   matchpb.MatchMode(create.GetMatchMode()) == matchpb.MatchMode_MATCH_MODE_SEASON_TOURNAMENT,
		visibility:   create.GetSpectateVisibility(),
		chatEnabled:  create.GetSpectateChatEnabled(),
		ended:        ended,
		deadlineMs:   f.DeadlineMs,
		participants: participants,
	}, nil
}

// loadSpectateCached 经本副本的按场短缓存读一场的数据,同一场同一时刻只有一个请求回源。结果由多个请求共用,只读。
// 回源用不随请求取消的 ctx、上限 3 秒:等着同一次回源的别的观众,不因为第一个请求断开而一起失败。
func loadSpectateCached[T any](ctx context.Context, cache *svc.SpectateRoomCache, battleID uint64, fetch func(context.Context) (*T, error)) (*T, error) {
	value, err := cache.Load(battleID, func() (any, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return fetch(fetchCtx)
	})
	if err != nil {
		return nil, err
	}
	result, ok := value.(*T)
	if !ok {
		return nil, errors.New("spectate fetch returned no result")
	}
	return result, nil
}

// loadSpectateRoom 读房间事实,经本副本的 2 秒缓存(svc.SpectateRooms)。
// 缓存里的 ended 最多旧 2 秒,截止时刻按本次调用的时刻再判一次。
func loadSpectateRoom(ctx context.Context, svcCtx *svc.ServiceContext, battleID uint64, now uint64) (*spectateChatRoomInfo, error) {
	var rooms *svc.SpectateRoomCache
	if svcCtx != nil {
		rooms = svcCtx.SpectateRooms
	}
	room, err := loadSpectateCached(ctx, rooms, battleID, func(fetchCtx context.Context) (*spectateChatRoomInfo, error) {
		return loadSpectateChatRoomFn(fetchCtx, svcCtx, battleID, now)
	})
	if err != nil {
		return nil, err
	}
	if room != nil && !room.ended && room.deadlineMs > 0 && now > room.deadlineMs {
		expired := *room
		expired.ended = true
		room = &expired
	}
	return room, nil
}

type SpectateChatLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewSpectateChatLogic(ctx context.Context, svcCtx *svc.ServiceContext) *SpectateChatLogic {
	return &SpectateChatLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func spectateChatTip(code uint32) *base.TipInfoMessage {
	if code == 0 {
		return nil
	}
	return &base.TipInfoMessage{Id: code}
}

// SendBattleSpectateChat 局外人观战交流发言：
//   - 权威判定成局冻结开关（spectate_chat_enabled == false 时硬拒绝，但绝不影响正常观战）；
//   - 全房唯一公开室，服务端按参战者集合标注 role（参战者 / 观战者）；
//   - 自由文本强过 ContentGuard（fail-closed：不可达或命禁拒发，辱骂打码后放行）；
//   - 单槽 Redis Lua（或单测内存兜底）实施个人冷却与单房每秒总流速封顶。
func (l *SpectateChatLogic) SendBattleSpectateChat(in *matchpb.SendBattleSpectateChatRequest) (*matchpb.SendBattleSpectateChatResponse, error) {
	now := nowMs()
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil {
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrInternal),
			ServerTimeMs: now,
		}, nil
	}
	battleID := in.GetBattleId()
	cfg := l.svcCtx.Config.SpectateChat
	trimmed := strings.TrimSpace(in.GetContent())
	if battleID == 0 || trimmed == "" || !utf8.ValidString(trimmed) || len(trimmed) > cfg.EffectiveMaxContentBytes() {
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(uint32(table.CommonError_kInvalidParameter)),
			BattleId:     battleID,
			ServerTimeMs: now,
		}, nil
	}
	if !cfg.IsEnabled() {
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrSpectateChatDisabled),
			BattleId:     battleID,
			Enabled:      false,
			ServerTimeMs: now,
		}, nil
	}
	room, err := loadSpectateRoom(l.ctx, l.svcCtx, battleID, now)
	if err != nil {
		l.Errorf("[spectate_chat] load formation failed battle=%d: %v", battleID, err)
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrInternal),
			BattleId:     battleID,
			ServerTimeMs: now,
		}, nil
	}
	if room == nil {
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrBattleNotWatchable),
			BattleId:     battleID,
			BattleEnded:  true,
			ServerTimeMs: now,
		}, nil
	}
	if !isSpectatePublic(room.visibility) || !room.chatEnabled {
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrSpectateChatDisabled),
			BattleId:     battleID,
			Enabled:      false,
			BattleEnded:  room.ended,
			ServerTimeMs: now,
		}, nil
	}
	if room.ended {
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrSpectateChatEnded),
			BattleId:     battleID,
			Enabled:      true,
			BattleEnded:  true,
			ServerTimeMs: now,
		}, nil
	}

	// 自由文本强制走内容安全审核（fail-closed）：仅放行 Pass 与有效 Masked。
	finalContent := trimmed
	if l.svcCtx.ContentGuard != nil {
		res := l.svcCtx.ContentGuard.Check(l.ctx, cgpb.TextScene_TEXT_SCENE_CHAT_WORLD, playerID, trimmed)
		switch res.Verdict {
		case contentguard.Pass:
		case contentguard.Masked:
			if strings.TrimSpace(res.Masked) == "" || len(res.Masked) > cfg.EffectiveMaxContentBytes() {
				return &matchpb.SendBattleSpectateChatResponse{
					ErrorMessage: spectateChatTip(constants.ErrSpectateChatContentRejected),
					BattleId:     battleID,
					Enabled:      true,
					ServerTimeMs: now,
				}, nil
			}
			finalContent = res.Masked
		case contentguard.Unavailable:
			return &matchpb.SendBattleSpectateChatResponse{
				ErrorMessage: spectateChatTip(constants.ErrSpectateChatCheckUnavailable),
				BattleId:     battleID,
				Enabled:      true,
				ServerTimeMs: now,
			}, nil
		default:
			return &matchpb.SendBattleSpectateChatResponse{
				ErrorMessage: spectateChatTip(constants.ErrSpectateChatContentRejected),
				BattleId:     battleID,
				Enabled:      true,
				ServerTimeMs: now,
			}, nil
		}
	}

	role := matchpb.BattleSpectateChatRole_BATTLE_SPECTATE_CHAT_ROLE_SPECTATOR
	cooldownMs := cfg.EffectiveSpectatorCooldownMs()
	if _, isParticipant := room.participants[playerID]; isParticipant {
		role = matchpb.BattleSpectateChatRole_BATTLE_SPECTATE_CHAT_ROLE_PARTICIPANT
		cooldownMs = cfg.EffectiveParticipantCooldownMs()
	}
	ttlSec := spectateTTLSeconds
	if room.deadlineMs > now {
		remain := int((room.deadlineMs-now)/1000) + 300
		if remain > 60 && remain < ttlSec {
			ttlSec = remain
		}
	}
	senderName := challengePublicName(l.ctx, l.svcCtx, playerID)
	sendRes, err := l.svcCtx.ActiveSpectateChat().Send(
		l.ctx, battleID, playerID, senderName, role, finalContent, now, ttlSec, cooldownMs, cfg.EffectiveRoomRateLimitPerSec(),
	)
	if err != nil {
		l.Errorf("[spectate_chat] store send failed battle=%d player=%d: %v", battleID, playerID, err)
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrInternal),
			BattleId:     battleID,
			Enabled:      true,
			ServerTimeMs: now,
		}, nil
	}
	if sendRes.RoomClosed {
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrSpectateChatEnded),
			BattleId:     battleID,
			Enabled:      true,
			BattleEnded:  true,
			ServerTimeMs: now,
		}, nil
	}
	if sendRes.HitCooldown {
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage:    spectateChatTip(constants.ErrSpectateChatCooldown),
			BattleId:        battleID,
			Enabled:         true,
			CooldownUntilMs: sendRes.CooldownUntilMs,
			ServerTimeMs:    now,
		}, nil
	}
	if sendRes.HitRoomBusy {
		return &matchpb.SendBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrSpectateChatRoomBusy),
			BattleId:     battleID,
			Enabled:      true,
			ServerTimeMs: now,
		}, nil
	}
	return &matchpb.SendBattleSpectateChatResponse{
		BattleId:        battleID,
		Enabled:         true,
		BattleEnded:     false,
		CooldownUntilMs: sendRes.CooldownUntilMs,
		Message:         sendRes.Message,
		ServerTimeMs:    now,
	}, nil
}

// PullBattleSpectateChat 增量拉取指定战斗公开观战交流室的消息（按 seq > after_seq）。
func (l *SpectateChatLogic) PullBattleSpectateChat(in *matchpb.PullBattleSpectateChatRequest) (*matchpb.PullBattleSpectateChatResponse, error) {
	now := nowMs()
	playerID := authoritativePlayerID(l.ctx, 0)
	if l.svcCtx == nil {
		return &matchpb.PullBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrInternal),
			ServerTimeMs: now,
		}, nil
	}
	battleID := in.GetBattleId()
	if battleID == 0 {
		return &matchpb.PullBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(uint32(table.CommonError_kInvalidParameter)),
			ServerTimeMs: now,
		}, nil
	}
	cfg := l.svcCtx.Config.SpectateChat
	if !cfg.IsEnabled() {
		return &matchpb.PullBattleSpectateChatResponse{
			BattleId:     battleID,
			Enabled:      false,
			ServerTimeMs: now,
		}, nil
	}
	room, err := loadSpectateRoom(l.ctx, l.svcCtx, battleID, now)
	if err != nil {
		l.Errorf("[spectate_chat] pull load formation failed battle=%d: %v", battleID, err)
		return &matchpb.PullBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrInternal),
			BattleId:     battleID,
			ServerTimeMs: now,
		}, nil
	}
	if room == nil {
		return &matchpb.PullBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrBattleNotWatchable),
			BattleId:     battleID,
			BattleEnded:  true,
			ServerTimeMs: now,
		}, nil
	}
	if !isSpectatePublic(room.visibility) || !room.chatEnabled {
		return &matchpb.PullBattleSpectateChatResponse{
			BattleId:     battleID,
			Enabled:      false,
			BattleEnded:  room.ended,
			ServerTimeMs: now,
		}, nil
	}
	hub := l.svcCtx.ActiveSpectateChat()
	feed, err := loadSpectateCached(l.ctx, l.svcCtx.SpectateChatFeeds, battleID, func(ctx context.Context) (*spectatechat.Room, error) {
		return hub.Room(ctx, battleID)
	})
	var cooldownUntilMs uint64
	if err == nil && playerID != 0 && in.GetAfterSeq() == 0 && len(feed.Messages) > 0 {
		// 本人的冷却只在刚进场时读:之后每次发言的应答都带着它,客户端自己倒数。还没人说过话,就没有人在冷却。
		cooldownUntilMs, err = hub.Cooldown(l.ctx, battleID, playerID, now)
	}
	if err != nil {
		l.Errorf("[spectate_chat] store pull failed battle=%d: %v", battleID, err)
		return &matchpb.PullBattleSpectateChatResponse{
			ErrorMessage: spectateChatTip(constants.ErrInternal),
			BattleId:     battleID,
			Enabled:      true,
			BattleEnded:  room.ended,
			ServerTimeMs: now,
		}, nil
	}
	return &matchpb.PullBattleSpectateChatResponse{
		BattleId:        battleID,
		Enabled:         true,
		BattleEnded:     room.ended || feed.Closed,
		CooldownUntilMs: cooldownUntilMs,
		LatestSeq:       feed.LatestSeq(),
		Messages:        feed.After(in.GetAfterSeq(), int(in.GetLimit())),
		ServerTimeMs:    now,
	}, nil
}
