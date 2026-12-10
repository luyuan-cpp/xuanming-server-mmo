package team

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"match/internal/config"

	teampb "proto/team"
)

// LiveKit 实时语音签发与 Twirp 撤权实现(纯 Go 标准库,零外部依赖):
//   - 客户端加入凭证:标准 RFC 7519 HS256 JWT,严格限制仅本房间纯语音(canPublishSources=["microphone"], canPublishData=false);
//   - 服务端退队/踢人/解散撤权:LiveKit Twirp HTTP API (/twirp/livekit.RoomService/RemoveParticipant & DeleteRoom)。

type liveKitVoiceProvider struct {
	serverURL  string
	httpURL    string
	apiKey     string
	apiSecret  string
	httpClient *http.Client
}

type liveKitVideoGrant struct {
	Room              string   `json:"room,omitempty"`
	RoomJoin          bool     `json:"roomJoin,omitempty"`
	RoomAdmin         bool     `json:"roomAdmin,omitempty"`
	RoomCreate        bool     `json:"roomCreate,omitempty"`
	CanPublish        *bool    `json:"canPublish,omitempty"`
	CanSubscribe      *bool    `json:"canSubscribe,omitempty"`
	CanPublishData    *bool    `json:"canPublishData,omitempty"`
	CanPublishSources []string `json:"canPublishSources,omitempty"`
}

type liveKitJWTClaims struct {
	Issuer    string            `json:"iss"`
	Subject   string            `json:"sub,omitempty"`
	JWTID     string            `json:"jti"`
	NotBefore int64             `json:"nbf"`
	ExpiresAt int64             `json:"exp"`
	Name      string            `json:"name,omitempty"`
	Video     liveKitVideoGrant `json:"video"`
}

func newLiveKitVoiceProvider(cfg config.TeamVoiceLiveKitConf, httpClient *http.Client) *liveKitVoiceProvider {
	serverURL := strings.TrimSpace(cfg.ServerURL)
	httpURL := strings.TrimRight(strings.TrimSpace(cfg.HttpURL), "/")
	if httpURL == "" {
		httpURL = deriveLiveKitHTTPBase(serverURL)
	}
	return &liveKitVoiceProvider{
		serverURL:  serverURL,
		httpURL:    httpURL,
		apiKey:     strings.TrimSpace(cfg.ApiKey),
		apiSecret:  strings.TrimSpace(cfg.ApiSecret),
		httpClient: httpClient,
	}
}

func deriveLiveKitHTTPBase(wsURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(wsURL), "/")
	switch {
	case strings.HasPrefix(trimmed, "wss://"):
		return "https://" + strings.TrimPrefix(trimmed, "wss://")
	case strings.HasPrefix(trimmed, "ws://"):
		return "http://" + strings.TrimPrefix(trimmed, "ws://")
	default:
		return trimmed
	}
}

func (p *liveKitVoiceProvider) Platform() teampb.TeamVoicePlatform {
	return teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_LIVEKIT
}

func (p *liveKitVoiceProvider) Issue(_ context.Context, in voiceIssueInput) (*teampb.RequestTeamVoiceTokenResponse, uint32) {
	jti, err := randomHexToken(12)
	if err != nil {
		return nil, ErrInternal
	}
	allow := true
	deny := false
	claims := liveKitJWTClaims{
		Issuer:    p.apiKey,
		Subject:   in.Identity,
		JWTID:     jti,
		NotBefore: in.Now.Add(-5 * time.Second).Unix(),
		ExpiresAt: in.Now.Add(in.TTL).Unix(),
		Name:      in.DisplayName,
		Video: liveKitVideoGrant{
			Room:              in.RoomName,
			RoomJoin:          true,
			CanPublish:        &allow,
			CanSubscribe:      &allow,
			CanPublishData:    &deny,
			CanPublishSources: []string{"microphone"},
		},
	}
	token, err := signLiveKitHS256JWT(claims, p.apiSecret)
	if err != nil {
		return nil, ErrInternal
	}
	return &teampb.RequestTeamVoiceTokenResponse{
		ExpireAtMs: in.Now.Add(in.TTL).UnixMilli(),
		Credentials: &teampb.RequestTeamVoiceTokenResponse_Livekit{
			Livekit: &teampb.TeamVoiceLiveKitCredentials{
				ServerUrl:           p.serverURL,
				RoomName:            in.RoomName,
				ParticipantIdentity: in.Identity,
				AccessToken:         token,
			},
		},
	}, 0
}

func (p *liveKitVoiceProvider) RemoveParticipant(ctx context.Context, roomName, identity string) error {
	payload := map[string]string{
		"room":     roomName,
		"identity": identity,
	}
	return p.callTwirp(ctx, "/twirp/livekit.RoomService/RemoveParticipant", roomName, payload, true)
}

func (p *liveKitVoiceProvider) DeleteRoom(ctx context.Context, roomName string) error {
	payload := map[string]string{
		"room": roomName,
	}
	return p.callTwirp(ctx, "/twirp/livekit.RoomService/DeleteRoom", roomName, payload, false)
}

func (p *liveKitVoiceProvider) callTwirp(ctx context.Context, path, roomName string, body map[string]string, roomAdmin bool) error {
	if p.httpURL == "" || p.httpClient == nil {
		return nil
	}
	jti, err := randomHexToken(8)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	grant := liveKitVideoGrant{Room: roomName, RoomAdmin: roomAdmin, RoomCreate: !roomAdmin}
	adminToken, err := signLiveKitHS256JWT(liveKitJWTClaims{
		Issuer:    p.apiKey,
		JWTID:     jti,
		NotBefore: now.Add(-5 * time.Second).Unix(),
		ExpiresAt: now.Add(60 * time.Second).Unix(),
		Video:     grant,
	}, p.apiSecret)
	if err != nil {
		return err
	}
	rawBody, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.httpURL+path, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	// 房间或参与者本就不在 LiveKit(玩家尚未开麦或已自行退房)按幂等成功处理。
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("livekit twirp %s status=%d body=%s", path, resp.StatusCode, strings.TrimSpace(string(respBytes)))
}

func signLiveKitHS256JWT(claims liveKitJWTClaims, secret string) (string, error) {
	headerJSON := `{"alg":"HS256","typ":"JWT"}`
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString([]byte(headerJSON)) + "." + enc.EncodeToString(payloadBytes)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signingInput))
	return signingInput + "." + enc.EncodeToString(mac.Sum(nil)), nil
}

func randomHexToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
