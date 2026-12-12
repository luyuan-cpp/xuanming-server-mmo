package team

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"match/internal/config"
	"match/internal/pkg/ctxkeys"

	base "proto/common/base"
	teampb "proto/team"

	"github.com/stretchr/testify/require"
)

func TestSignWechatVoIPChatOfficialVector(t *testing.T) {
	// 微信小游戏官方文档标准向量:
	// appId='wx20afc706a711eefc', groupId='1559129713_672975982',
	// nonceStr='8AP6DT9ybtniUJfb', timeStamp=1559129714, session_key='gDyVgzwa0mFz9uUP7M6GQQ=='
	got := signWechatVoIPChat(
		"wx20afc706a711eefc",
		"1559129713_672975982",
		"8AP6DT9ybtniUJfb",
		1559129714,
		"gDyVgzwa0mFz9uUP7M6GQQ==",
	)
	require.Equal(t, "b002b824688dd8593a6079e11d8c5e8734fbcb39a6d5906eb347bfbcad79c617", got)
}

func TestLiveKitVoiceIssuerAndTwirpRevocation(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	var lastAuth string
	var lastBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		calls = append(calls, r.URL.Path)
		lastAuth = r.Header.Get("Authorization")
		lastBody = body
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	provider := newLiveKitVoiceProvider(config.TeamVoiceLiveKitConf{
		ServerURL: "wss://voice.example.com",
		HttpURL:   srv.URL,
		ApiKey:    "LK_TEST_KEY",
		ApiSecret: "LK_TEST_SECRET_0123456789",
	}, srv.Client())

	now := time.Unix(1_760_000_000, 0).UTC()
	resp, code := provider.Issue(context.Background(), voiceIssueInput{
		PlayerID:        1001,
		TeamID:          90001,
		MembershipEpoch: 7,
		RoomName:        "tv_90001_abcdef012345",
		Identity:        "p_1001",
		DisplayName:     "清风道友",
		Now:             now,
		TTL:             10 * time.Minute,
	})
	require.Zero(t, code)
	require.NotNil(t, resp)
	lk := resp.GetLivekit()
	require.NotNil(t, lk)
	require.Equal(t, "wss://voice.example.com", lk.GetServerUrl())
	require.Equal(t, "tv_90001_abcdef012345", lk.GetRoomName())
	require.Equal(t, "p_1001", lk.GetParticipantIdentity())

	// 解码并独立核验 HS256 JWT 签名与声明。
	parts := strings.Split(lk.GetAccessToken(), ".")
	require.Len(t, parts, 3)
	mac := hmac.New(sha256.New, []byte("LK_TEST_SECRET_0123456789"))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	require.Equal(t, base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), parts[2])

	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims liveKitJWTClaims
	require.NoError(t, json.Unmarshal(payloadRaw, &claims))
	require.Equal(t, "LK_TEST_KEY", claims.Issuer)
	require.Equal(t, "p_1001", claims.Subject)
	require.Equal(t, "清风道友", claims.Name)
	require.Equal(t, now.Add(10*time.Minute).Unix(), claims.ExpiresAt)
	require.True(t, claims.Video.RoomJoin)
	require.Equal(t, "tv_90001_abcdef012345", claims.Video.Room)
	require.NotNil(t, claims.Video.CanPublish)
	require.True(t, *claims.Video.CanPublish)
	require.NotNil(t, claims.Video.CanSubscribe)
	require.True(t, *claims.Video.CanSubscribe)
	require.NotNil(t, claims.Video.CanPublishData)
	require.False(t, *claims.Video.CanPublishData)
	require.Equal(t, []string{"microphone"}, claims.Video.CanPublishSources)

	// 验证 Twirp 踢人与删房撤权调用。
	require.NoError(t, provider.RemoveParticipant(context.Background(), "tv_90001_abcdef012345", "p_1001"))
	mu.Lock()
	require.Equal(t, []string{"/twirp/livekit.RoomService/RemoveParticipant"}, calls)
	require.True(t, strings.HasPrefix(lastAuth, "Bearer "))
	require.Equal(t, "tv_90001_abcdef012345", lastBody["room"])
	require.Equal(t, "p_1001", lastBody["identity"])
	mu.Unlock()

	require.NoError(t, provider.DeleteRoom(context.Background(), "tv_90001_abcdef012345"))
	mu.Lock()
	require.Equal(t, []string{
		"/twirp/livekit.RoomService/RemoveParticipant",
		"/twirp/livekit.RoomService/DeleteRoom",
	}, calls)
	require.Equal(t, "tv_90001_abcdef012345", lastBody["room"])
	mu.Unlock()
}

func TestWechatVoiceIssuerExchangesCodeAndSignsWithoutLeakingSecret(t *testing.T) {
	const testAppID = "wx20afc706a711eefc"
	const testAppSecret = "wx-secret-never-return"
	const testSessionKey = "gDyVgzwa0mFz9uUP7M6GQQ=="

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/sns/jscode2session", r.URL.Path)
		q := r.URL.Query()
		require.Equal(t, testAppID, q.Get("appid"))
		require.Equal(t, testAppSecret, q.Get("secret"))
		require.Equal(t, "authorization_code", q.Get("grant_type"))
		switch q.Get("js_code") {
		case "valid-code":
			_, _ = w.Write([]byte(`{"openid":"o-1","session_key":"` + testSessionKey + `"}`))
		case "bad-code":
			_, _ = w.Write([]byte(`{"errcode":40029,"errmsg":"invalid code"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	provider := newWechatVoiceProvider(config.TeamVoiceWechatConf{
		AppID:     testAppID,
		AppSecret: testAppSecret,
		APIBase:   srv.URL,
	}, srv.Client())

	now := time.Unix(1_760_000_000, 0).UTC()
	// 缺少 wx.login code 直接拒绝。
	_, code := provider.Issue(context.Background(), voiceIssueInput{
		PlayerID: 1001, TeamID: 88, RoomName: "tv_88_abc", Now: now, TTL: 5 * time.Minute,
	})
	require.Equal(t, errVoiceInvalidParameter, code)

	// 无效 code 返回参数错误。
	_, code = provider.Issue(context.Background(), voiceIssueInput{
		PlayerID: 1001, TeamID: 88, RoomName: "tv_88_abc", MinigameLoginCode: "bad-code", Now: now, TTL: 5 * time.Minute,
	})
	require.Equal(t, errVoiceInvalidParameter, code)

	// 有效 code 签发准确签名。
	resp, code := provider.Issue(context.Background(), voiceIssueInput{
		PlayerID: 1001, TeamID: 88, RoomName: "tv_88_abc", MinigameLoginCode: "valid-code", Now: now, TTL: 5 * time.Minute,
	})
	require.Zero(t, code)
	wx := resp.GetWechat()
	require.NotNil(t, wx)
	require.Equal(t, "tv_88_abc", wx.GetGroupId())
	require.Equal(t, now.Unix(), wx.GetTimeStamp())
	require.NotEmpty(t, wx.GetNonceStr())
	expectedSig := signWechatVoIPChat(testAppID, wx.GetGroupId(), wx.GetNonceStr(), wx.GetTimeStamp(), testSessionKey)
	require.Equal(t, expectedSig, wx.GetSignature())
	require.NotContains(t, wx.GetSignature(), testSessionKey)
}

func TestDouyinVolcRtcToken001RoundtripAndTamperCheck(t *testing.T) {
	const appID = "65ab12cd34ef567890abcdef"
	const appKey = "volc-rtc-app-key-0123456789abcdef"

	provider := newDouyinVoiceProvider(config.TeamVoiceDouyinConf{
		AppID:  appID,
		AppKey: appKey,
	})
	now := time.Unix(1_760_000_000, 0).UTC()
	resp, code := provider.Issue(context.Background(), voiceIssueInput{
		PlayerID: 2002,
		TeamID:   777,
		RoomName: "tv_777_1234567890ab",
		Identity: "p_2002",
		Now:      now,
		TTL:      10 * time.Minute,
	})
	require.Zero(t, code)
	dy := resp.GetDouyin()
	require.NotNil(t, dy)
	require.Equal(t, appID, dy.GetAppId())
	require.Equal(t, "tv_777_1234567890ab", dy.GetChannelId())
	require.Equal(t, "p_2002", dy.GetUserId())

	parsed, err := parseAndVerifyVolcRtcToken001(dy.GetToken(), appKey)
	require.NoError(t, err)
	require.Equal(t, appID, parsed.AppID)
	require.Equal(t, "tv_777_1234567890ab", parsed.RoomID)
	require.Equal(t, "p_2002", parsed.UserID)
	require.Equal(t, uint32(now.Unix()), parsed.IssuedAt)
	require.Equal(t, uint32(now.Add(10*time.Minute).Unix()), parsed.ExpireAt)
	require.Contains(t, parsed.Privileges, volcRtcPrivPublishStream)
	require.Contains(t, parsed.Privileges, volcRtcPrivPublishAudio)
	require.Contains(t, parsed.Privileges, volcRtcPrivSubscribeStream)
	require.NotContains(t, parsed.Privileges, volcRtcPrivPublishVideo)
	require.NotContains(t, parsed.Privileges, volcRtcPrivPublishData)

	// 错误密钥验签失败。
	_, err = parseAndVerifyVolcRtcToken001(dy.GetToken(), "wrong-key")
	require.Error(t, err)
}

func TestDeriveVoiceRoomNameDeterministicAndSalted(t *testing.T) {
	unsalted := deriveVoiceRoomName("tv", "", 12345)
	require.Equal(t, "tv_12345", unsalted)

	saltedA := deriveVoiceRoomName("tv", "secret-salt-0123456789", 12345)
	saltedB := deriveVoiceRoomName("tv", "secret-salt-0123456789", 12345)
	saltedOtherTeam := deriveVoiceRoomName("tv", "secret-salt-0123456789", 12346)
	require.Equal(t, saltedA, saltedB)
	require.NotEqual(t, unsalted, saltedA)
	require.NotEqual(t, saltedA, saltedOtherTeam)
	require.True(t, strings.HasPrefix(saltedA, "tv_12345_"))
}

func TestRequestTeamVoiceTokenServerAuthorizationAndFailClosed(t *testing.T) {
	h := newServiceHarness(t)
	srv := NewServer(h.service)

	// 1. 缺 session 直接 fail-closed 回 ErrPlayerId。
	noSessResp, err := srv.RequestTeamVoiceToken(context.Background(), &teampb.RequestTeamVoiceTokenRequest{
		ExpectedTeamId: 100,
		Platform:       teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_LIVEKIT,
	})
	require.NoError(t, err)
	require.Equal(t, ErrPlayerId, noSessResp.GetErrorMessage().GetId())

	// 2. 默认关闭语音开关:返回 kFeatureUnavailable,且 TeamView.voice_supported 为 false。
	ctx := ctxkeys.WithSessionDetails(context.Background(), &base.SessionDetails{PlayerId: 101})
	disabledResp, err := srv.RequestTeamVoiceToken(ctx, &teampb.RequestTeamVoiceTokenRequest{
		ExpectedTeamId: 100,
		Platform:       teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_LIVEKIT,
	})
	require.NoError(t, err)
	require.Equal(t, errVoiceFeatureUnavailable, disabledResp.GetErrorMessage().GetId())

	view := &teampb.TeamView{TeamId: 100}
	h.service.markFillSupported(view)
	require.False(t, view.GetVoiceSupported())

	// 3. 开启语音并配置 LiveKit 后:TeamView.voice_supported 变为 true;但未配置微信端时请求微信回 kFeatureUnavailable。
	h.service.voice = newTeamVoiceManager(config.TeamVoiceConf{
		Enabled:  true,
		RoomSalt: "salt-0123456789abcdef",
		LiveKit: config.TeamVoiceLiveKitConf{
			ServerURL: "wss://voice.example.com",
			ApiKey:    "LK_KEY",
			ApiSecret: "LK_SECRET_0123456789",
		},
	})
	h.service.markFillSupported(view)
	require.True(t, view.GetVoiceSupported())

	unconfiguredPlatform, err := srv.RequestTeamVoiceToken(ctx, &teampb.RequestTeamVoiceTokenRequest{
		ExpectedTeamId:    100,
		Platform:          teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_WECHAT_MINIGAME,
		MinigameLoginCode: "code-1",
	})
	require.NoError(t, err)
	require.Equal(t, errVoiceFeatureUnavailable, unconfiguredPlatform.GetErrorMessage().GetId())

	// 4. expected_team_id=0 拒绝。
	zeroTeam, err := srv.RequestTeamVoiceToken(ctx, &teampb.RequestTeamVoiceTokenRequest{
		ExpectedTeamId: 0,
		Platform:       teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_LIVEKIT,
	})
	require.NoError(t, err)
	require.Equal(t, ErrNoTeam, zeroTeam.GetErrorMessage().GetId())
}

type recordingVoiceRevoker struct {
	mu      sync.Mutex
	removed []string
	deleted []string
}

func (r *recordingVoiceRevoker) RemoveParticipant(_ context.Context, roomName, identity string) error {
	r.mu.Lock()
	r.removed = append(r.removed, roomName+":"+identity)
	r.mu.Unlock()
	return nil
}

func (r *recordingVoiceRevoker) DeleteRoom(_ context.Context, roomName string) error {
	r.mu.Lock()
	r.deleted = append(r.deleted, roomName)
	r.mu.Unlock()
	return nil
}

func TestRevokeVoiceAfterCommitHandlesKickAndDisband(t *testing.T) {
	h := newServiceHarness(t)
	rec := &recordingVoiceRevoker{}
	h.service.voice = &teamVoiceManager{
		cfg:     config.TeamVoiceConf{Enabled: true, RoomPrefix: "tv", RoomSalt: "salt-0123456789abcdef"},
		revoker: rec,
	}
	room := h.service.voice.roomName(5001)

	// 踢人 / 离队:逐个 RemoveParticipant。
	h.service.revokeVoiceAfterCommit(context.Background(), &CommitResult{
		TeamId: 5001,
		Decision: Decision{
			Reason: teampb.TeamChangeReason_TEAM_CHANGE_REASON_MEMBER_KICKED,
			Left:   []uint64{201, 202},
		},
	})
	require.Equal(t, []string{room + ":p_201", room + ":p_202"}, rec.removed)
	require.Empty(t, rec.deleted)

	// 解散:直接 DeleteRoom。
	h.service.revokeVoiceAfterCommit(context.Background(), &CommitResult{
		TeamId: 5001,
		Decision: Decision{
			Reason: teampb.TeamChangeReason_TEAM_CHANGE_REASON_DISBANDED,
			Left:   []uint64{200, 201},
		},
	})
	require.Equal(t, []string{room}, rec.deleted)
}
