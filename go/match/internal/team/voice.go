package team

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"match/internal/config"

	teampb "proto/team"
	"shared/generated/pb/table"

	"github.com/zeromicro/go-zero/core/logx"
)

// 组队实时语音签发与撤权编排(docs/design/team-voice-channel.md)。
//
// 策略隔离:
//   - PC / iOS / Android / 标准 WebGL → LiveKit (HS256 JWT + Twirp 退队撤权);
//   - 微信小游戏 → wx.joinVoIPChat (jscode2session 现换现弃 session_key + HMAC-SHA256);
//   - 抖音小游戏 → tt.getRtcEngine() (火山引擎 RTC 001 AccessToken)。
//
// 零数据库 Schema 变更:房间标识由永久唯一 team_id + 服务端 RoomSalt 经 HMAC-SHA256 确定性派生,
// 既保证全副本算号一致与解散后撤权可定位,又防止外部凭数字 team_id 枚举他队语音房。

const (
	errVoiceFeatureUnavailable = uint32(table.CommonError_kFeatureUnavailable)
	errVoiceInvalidParameter   = uint32(table.CommonError_kInvalidParameter)
	voiceHTTPTimeout           = 2500 * time.Millisecond
)

type voiceIssueInput struct {
	PlayerID          uint64
	TeamID            uint64
	MembershipEpoch   uint64
	RoomName          string
	Identity          string
	DisplayName       string
	MinigameLoginCode string
	Now               time.Time
	TTL               time.Duration
}

type voiceIssuer interface {
	Platform() teampb.TeamVoicePlatform
	Issue(ctx context.Context, in voiceIssueInput) (*teampb.RequestTeamVoiceTokenResponse, uint32)
}

type voiceRevoker interface {
	RemoveParticipant(ctx context.Context, roomName, identity string) error
	DeleteRoom(ctx context.Context, roomName string) error
}

type teamVoiceManager struct {
	cfg     config.TeamVoiceConf
	issuers map[teampb.TeamVoicePlatform]voiceIssuer
	revoker voiceRevoker
	clock   func() time.Time
}

func newTeamVoiceManager(cfg config.TeamVoiceConf) *teamVoiceManager {
	return newTeamVoiceManagerWithDeps(cfg, &http.Client{Timeout: voiceHTTPTimeout}, time.Now)
}

func newTeamVoiceManagerWithDeps(cfg config.TeamVoiceConf, httpClient *http.Client, clock func() time.Time) *teamVoiceManager {
	if clock == nil {
		clock = time.Now
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: voiceHTTPTimeout}
	}
	mgr := &teamVoiceManager{
		cfg:     cfg,
		issuers: make(map[teampb.TeamVoicePlatform]voiceIssuer, 3),
		clock:   clock,
	}
	if !cfg.Enabled {
		return mgr
	}
	if cfg.LiveKit.Usable() {
		lk := newLiveKitVoiceProvider(cfg.LiveKit, httpClient)
		mgr.issuers[teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_LIVEKIT] = lk
		mgr.revoker = lk
	}
	if cfg.Wechat.Usable() {
		mgr.issuers[teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_WECHAT_MINIGAME] = newWechatVoiceProvider(cfg.Wechat, httpClient)
	}
	if cfg.Douyin.Usable() {
		mgr.issuers[teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_DOUYIN_MINIGAME] = newDouyinVoiceProvider(cfg.Douyin)
	}
	return mgr
}

func (m *teamVoiceManager) supported() bool {
	return m != nil && m.cfg.Enabled && len(m.issuers) > 0
}

func (m *teamVoiceManager) roomName(teamID uint64) string {
	return deriveVoiceRoomName(m.cfg.EffectiveRoomPrefix(), m.cfg.RoomSalt, teamID)
}

// deriveVoiceRoomName 派生 URL/房间名安全的确定性语音房号(≤ 64 字符,匹配 LiveKit / 微信 / 火山三端规范)。
func deriveVoiceRoomName(prefix, salt string, teamID uint64) string {
	cleanPrefix := sanitizeRoomPrefix(prefix)
	base := cleanPrefix + "_" + strconv.FormatUint(teamID, 10)
	trimmedSalt := strings.TrimSpace(salt)
	if trimmedSalt == "" {
		return base
	}
	mac := hmac.New(sha256.New, []byte(trimmedSalt))
	mac.Write([]byte("team-voice-room:v1:"))
	mac.Write([]byte(strconv.FormatUint(teamID, 10)))
	digest := hex.EncodeToString(mac.Sum(nil))
	return base + "_" + digest[:12]
}

func sanitizeRoomPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "tv"
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed) && b.Len() < 16; i++ {
		ch := trimmed[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		}
	}
	if b.Len() == 0 {
		return "tv"
	}
	return b.String()
}

func voiceParticipantIdentity(playerID uint64) string {
	return "p_" + strconv.FormatUint(playerID, 10)
}

func (s *Service) voiceSupported() bool {
	return s.voice != nil && s.voice.supported()
}

// RequestTeamVoiceToken 校验调用者权威在队状态后,按客户端运行形态签发短期组队实时语音凭证。
func (s *Service) RequestTeamVoiceToken(ctx context.Context, caller uint64, in *teampb.RequestTeamVoiceTokenRequest) *teampb.RequestTeamVoiceTokenResponse {
	if caller == 0 {
		return &teampb.RequestTeamVoiceTokenResponse{ErrorMessage: tipOf(ErrPlayerId, 0)}
	}
	if in == nil || in.GetPlatform() == teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_UNSPECIFIED {
		return &teampb.RequestTeamVoiceTokenResponse{ErrorMessage: tipOf(errVoiceInvalidParameter, 0)}
	}
	if in.GetExpectedTeamId() == 0 {
		return &teampb.RequestTeamVoiceTokenResponse{ErrorMessage: tipOf(ErrNoTeam, 0)}
	}
	if !s.voiceSupported() {
		return &teampb.RequestTeamVoiceTokenResponse{ErrorMessage: tipOf(errVoiceFeatureUnavailable, 0)}
	}
	issuer, ok := s.voice.issuers[in.GetPlatform()]
	if !ok {
		return &teampb.RequestTeamVoiceTokenResponse{ErrorMessage: tipOf(errVoiceFeatureUnavailable, 0)}
	}

	snap, err := s.readFree(ctx, methodRequestTeamVoiceToken, caller)
	if err != nil {
		return &teampb.RequestTeamVoiceTokenResponse{ErrorMessage: tipOf(ErrInternal, 0)}
	}
	if snap == nil || snap.PlayerTeamId == 0 || snap.PlayerTeamId != in.GetExpectedTeamId() ||
		snap.Record == nil || FindMember(snap.Record, caller) == nil {
		return &teampb.RequestTeamVoiceTokenResponse{ErrorMessage: tipOf(ErrNoTeam, 0)}
	}

	identity := voiceParticipantIdentity(caller)
	displayName := identity
	if dc := s.presence.loadDisplay(ctx, []uint64{caller}); dc != nil {
		if name := strings.TrimSpace(dc[caller].Name); name != "" {
			displayName = name
		}
	}

	now := s.voice.clock().UTC()
	ttl := s.voice.cfg.TokenTTL()
	resp, code := issuer.Issue(ctx, voiceIssueInput{
		PlayerID:          caller,
		TeamID:            snap.PlayerTeamId,
		MembershipEpoch:   snap.PlayerEpoch,
		RoomName:          s.voice.roomName(snap.PlayerTeamId),
		Identity:          identity,
		DisplayName:       displayName,
		MinigameLoginCode: strings.TrimSpace(in.GetMinigameLoginCode()),
		Now:               now,
		TTL:               ttl,
	})
	if code != 0 || resp == nil {
		if code == 0 {
			code = ErrInternal
		}
		return &teampb.RequestTeamVoiceTokenResponse{ErrorMessage: tipOf(code, 0)}
	}
	resp.Platform = in.GetPlatform()
	resp.TeamId = snap.PlayerTeamId
	resp.MembershipEpoch = snap.PlayerEpoch
	if resp.ExpireAtMs == 0 {
		resp.ExpireAtMs = now.Add(ttl).UnixMilli()
	}
	return resp
}

// revokeVoiceAfterCommit 在离队 / 踢人 / 解散提交后,复用 publish 现有异步接力上下文向 LiveKit 撤权。
// 失败仅打日志,绝不影响组队主流程或阻塞 RPC。
func (s *Service) revokeVoiceAfterCommit(ctx context.Context, c *CommitResult) {
	if c == nil || c.TeamId == 0 || s.voice == nil || s.voice.revoker == nil {
		return
	}
	d := c.Decision
	if d.Reason == teampb.TeamChangeReason_TEAM_CHANGE_REASON_DISBANDED {
		roomName := s.voice.roomName(c.TeamId)
		if err := s.voice.revoker.DeleteRoom(ctx, roomName); err != nil {
			logx.WithContext(ctx).Errorf("[team] LiveKit DeleteRoom failed team=%d room=%s: %v", c.TeamId, roomName, err)
		}
		return
	}
	if len(d.Left) == 0 {
		return
	}
	roomName := s.voice.roomName(c.TeamId)
	for _, pid := range uniqueIds(d.Left) {
		identity := voiceParticipantIdentity(pid)
		if err := s.voice.revoker.RemoveParticipant(ctx, roomName, identity); err != nil {
			logx.WithContext(ctx).Errorf("[team] LiveKit RemoveParticipant failed team=%d player=%d room=%s: %v", c.TeamId, pid, roomName, err)
		}
	}
}
