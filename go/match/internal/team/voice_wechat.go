package team

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"match/internal/config"

	teampb "proto/team"

	"github.com/zeromicro/go-zero/core/logx"
)

// 微信小游戏 wx.joinVoIPChat 语音签名实现(纯 Go 标准库):
//   1. 用前端当次 wx.login() 取得的一次性 code 调 /sns/jscode2session 现换 session_key;
//   2. 按微信官方文档将 [appId, groupId, nonceStr, timeStamp] 字典序升序拼接,
//      再以 session_key 计算 HMAC-SHA256 十六进制小写签名;
//   3. session_key 现用现弃,严禁落库、落盘、打日志或下发客户端。

const defaultWechatVoiceAPIBase = "https://api.weixin.qq.com"

type wechatVoiceProvider struct {
	appID      string
	appSecret  string
	apiBase    string
	httpClient *http.Client
}

type wechatCode2SessionReply struct {
	OpenID     string `json:"openid"`
	SessionKey string `json:"session_key"`
	ErrCode    int    `json:"errcode"`
	ErrMsg     string `json:"errmsg"`
}

func newWechatVoiceProvider(cfg config.TeamVoiceWechatConf, httpClient *http.Client) *wechatVoiceProvider {
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if apiBase == "" {
		apiBase = defaultWechatVoiceAPIBase
	}
	return &wechatVoiceProvider{
		appID:      strings.TrimSpace(cfg.AppID),
		appSecret:  strings.TrimSpace(cfg.AppSecret),
		apiBase:    apiBase,
		httpClient: httpClient,
	}
}

func (p *wechatVoiceProvider) Platform() teampb.TeamVoicePlatform {
	return teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_WECHAT_MINIGAME
}

func (p *wechatVoiceProvider) Issue(ctx context.Context, in voiceIssueInput) (*teampb.RequestTeamVoiceTokenResponse, uint32) {
	if in.MinigameLoginCode == "" || len(in.MinigameLoginCode) > 256 {
		return nil, errVoiceInvalidParameter
	}
	sessionKey, errCode, err := p.exchangeSessionKey(ctx, in.MinigameLoginCode)
	if err != nil {
		// 严禁把 AppSecret 或 code 打进日志。
		logx.WithContext(ctx).Errorf("[team] Wechat jscode2session failed player=%d team=%d errcode=%d: %v",
			in.PlayerID, in.TeamID, errCode, err)
		if errCode == 40029 || errCode == 40163 {
			return nil, errVoiceInvalidParameter
		}
		return nil, ErrInternal
	}
	nonceStr, err := randomHexToken(16)
	if err != nil {
		return nil, ErrInternal
	}
	ts := in.Now.Unix()
	signature := signWechatVoIPChat(p.appID, in.RoomName, nonceStr, ts, sessionKey)
	return &teampb.RequestTeamVoiceTokenResponse{
		ExpireAtMs: in.Now.Add(in.TTL).UnixMilli(),
		Credentials: &teampb.RequestTeamVoiceTokenResponse_Wechat{
			Wechat: &teampb.TeamVoiceWechatCredentials{
				GroupId:   in.RoomName,
				NonceStr:  nonceStr,
				TimeStamp: ts,
				Signature: signature,
			},
		},
	}, 0
}

func (p *wechatVoiceProvider) exchangeSessionKey(ctx context.Context, code string) (string, int, error) {
	query := url.Values{
		"appid":      {p.appID},
		"secret":     {p.appSecret},
		"js_code":    {code},
		"grant_type": {"authorization_code"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiBase+"/sns/jscode2session?"+query.Encode(), nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, errUnexpectedStatus(resp.StatusCode)
	}
	var parsed wechatCode2SessionReply
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", 0, err
	}
	if parsed.ErrCode != 0 {
		return "", parsed.ErrCode, errWechatAPI(parsed.ErrCode, parsed.ErrMsg)
	}
	if strings.TrimSpace(parsed.SessionKey) == "" {
		return "", 0, errEmptySessionKey
	}
	return parsed.SessionKey, 0, nil
}

// signWechatVoIPChat 微信小游戏官方 wx.joinVoIPChat 签名算法:
// hex(HMAC-SHA256(key=session_key, data=sort([appId, groupId, nonceStr, timeStamp]).join("")))。
func signWechatVoIPChat(appID, groupID, nonceStr string, timeStamp int64, sessionKey string) string {
	parts := []string{appID, groupID, nonceStr, strconv.FormatInt(timeStamp, 10)}
	sort.Strings(parts)
	mac := hmac.New(sha256.New, []byte(sessionKey))
	mac.Write([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(mac.Sum(nil))
}

type statusError int

func (e statusError) Error() string { return "http status " + strconv.Itoa(int(e)) }

func errUnexpectedStatus(code int) error { return statusError(code) }

type wechatAPIError struct {
	code int
	msg  string
}

func (e wechatAPIError) Error() string {
	return "wechat api errcode=" + strconv.Itoa(e.code) + " errmsg=" + e.msg
}

func errWechatAPI(code int, msg string) error { return wechatAPIError{code: code, msg: msg} }

var errEmptySessionKey = wechatAPIError{code: -1, msg: "empty session_key"}
