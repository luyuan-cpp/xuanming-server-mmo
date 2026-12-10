package team

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"sort"
	"strings"

	"match/internal/config"

	teampb "proto/team"
)

// 抖音小游戏 tt.getRtcEngine()（火山引擎 RTC）AccessToken 001 签发实现(纯 Go 标准库):
//   Token = "001" + AppID(24 chars) + Base64(packBytes(packMsg) + packBytes(HMAC-SHA256(AppKey, packMsg)))
//   权限仅授予音频推流(PrivPublishStream + PrivPublishAudioStream)与订阅(PrivSubscribeStream),
//   显式不授予视频推流与数据流推流,防止客户端滥发视频消耗带宽。

const (
	volcRtcTokenVersion         = "001"
	volcRtcPrivPublishStream    = uint16(0)
	volcRtcPrivPublishAudio     = uint16(1)
	volcRtcPrivPublishVideo     = uint16(2)
	volcRtcPrivPublishData      = uint16(3)
	volcRtcPrivSubscribeStream  = uint16(4)
)

type douyinVoiceProvider struct {
	appID  string
	appKey string
}

func newDouyinVoiceProvider(cfg config.TeamVoiceDouyinConf) *douyinVoiceProvider {
	return &douyinVoiceProvider{
		appID:  strings.TrimSpace(cfg.AppID),
		appKey: strings.TrimSpace(cfg.AppKey),
	}
}

func (p *douyinVoiceProvider) Platform() teampb.TeamVoicePlatform {
	return teampb.TeamVoicePlatform_TEAM_VOICE_PLATFORM_DOUYIN_MINIGAME
}

func (p *douyinVoiceProvider) Issue(_ context.Context, in voiceIssueInput) (*teampb.RequestTeamVoiceTokenResponse, uint32) {
	var nonceBuf [4]byte
	if _, err := rand.Read(nonceBuf[:]); err != nil {
		return nil, ErrInternal
	}
	nonce := binary.LittleEndian.Uint32(nonceBuf[:])
	issuedAt := uint32(in.Now.Unix())
	expireAt := uint32(in.Now.Add(in.TTL).Unix())
	privileges := map[uint16]uint32{
		volcRtcPrivPublishStream:   expireAt,
		volcRtcPrivPublishAudio:    expireAt,
		volcRtcPrivSubscribeStream: expireAt,
	}
	token, err := signVolcRtcToken001(p.appID, p.appKey, in.RoomName, in.Identity, nonce, issuedAt, expireAt, privileges)
	if err != nil {
		return nil, ErrInternal
	}
	return &teampb.RequestTeamVoiceTokenResponse{
		ExpireAtMs: in.Now.Add(in.TTL).UnixMilli(),
		Credentials: &teampb.RequestTeamVoiceTokenResponse_Douyin{
			Douyin: &teampb.TeamVoiceDouyinCredentials{
				AppId:     p.appID,
				ChannelId: in.RoomName,
				UserId:    in.Identity,
				Token:     token,
			},
		},
	}, 0
}

func signVolcRtcToken001(appID, appKey, roomID, userID string, nonce, issuedAt, expireAt uint32, privileges map[uint16]uint32) (string, error) {
	if len(appID) != 24 || appKey == "" || roomID == "" || userID == "" {
		return "", errors.New("volc rtc token: invalid parameters")
	}
	msg := packVolcRtcMsg(nonce, issuedAt, expireAt, roomID, userID, privileges)
	mac := hmac.New(sha256.New, []byte(appKey))
	mac.Write(msg)
	sig := mac.Sum(nil)

	content := new(bytes.Buffer)
	packVolcBytes(content, msg)
	packVolcBytes(content, sig)
	return volcRtcTokenVersion + appID + base64.StdEncoding.EncodeToString(content.Bytes()), nil
}

func packVolcRtcMsg(nonce, issuedAt, expireAt uint32, roomID, userID string, privileges map[uint16]uint32) []byte {
	buf := new(bytes.Buffer)
	_ = binary.Write(buf, binary.LittleEndian, nonce)
	_ = binary.Write(buf, binary.LittleEndian, issuedAt)
	_ = binary.Write(buf, binary.LittleEndian, expireAt)
	packVolcBytes(buf, []byte(roomID))
	packVolcBytes(buf, []byte(userID))

	keys := make([]uint16, 0, len(privileges))
	for k := range privileges {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	_ = binary.Write(buf, binary.LittleEndian, uint16(len(keys)))
	for _, k := range keys {
		_ = binary.Write(buf, binary.LittleEndian, k)
		_ = binary.Write(buf, binary.LittleEndian, privileges[k])
	}
	return buf.Bytes()
}

func packVolcBytes(buf *bytes.Buffer, data []byte) {
	_ = binary.Write(buf, binary.LittleEndian, uint16(len(data)))
	_, _ = buf.Write(data)
}

type parsedVolcRtcToken struct {
	AppID      string
	Nonce      uint32
	IssuedAt   uint32
	ExpireAt   uint32
	RoomID     string
	UserID     string
	Privileges map[uint16]uint32
	Signature  []byte
	RawMsg     []byte
}

func parseAndVerifyVolcRtcToken001(rawToken, appKey string) (*parsedVolcRtcToken, error) {
	if len(rawToken) <= len(volcRtcTokenVersion)+24 || !strings.HasPrefix(rawToken, volcRtcTokenVersion) {
		return nil, errors.New("volc rtc token: bad version prefix")
	}
	appID := rawToken[len(volcRtcTokenVersion) : len(volcRtcTokenVersion)+24]
	decoded, err := base64.StdEncoding.DecodeString(rawToken[len(volcRtcTokenVersion)+24:])
	if err != nil {
		return nil, err
	}
	r := bytes.NewReader(decoded)
	rawMsg, err := unpackVolcBytes(r)
	if err != nil {
		return nil, err
	}
	sig, err := unpackVolcBytes(r)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, []byte(appKey))
	mac.Write(rawMsg)
	if !hmac.Equal(mac.Sum(nil), sig) {
		return nil, errors.New("volc rtc token: hmac mismatch")
	}
	mr := bytes.NewReader(rawMsg)
	out := &parsedVolcRtcToken{
		AppID:      appID,
		Privileges: make(map[uint16]uint32),
		Signature:  sig,
		RawMsg:     rawMsg,
	}
	if err := binary.Read(mr, binary.LittleEndian, &out.Nonce); err != nil {
		return nil, err
	}
	if err := binary.Read(mr, binary.LittleEndian, &out.IssuedAt); err != nil {
		return nil, err
	}
	if err := binary.Read(mr, binary.LittleEndian, &out.ExpireAt); err != nil {
		return nil, err
	}
	roomBytes, err := unpackVolcBytes(mr)
	if err != nil {
		return nil, err
	}
	userBytes, err := unpackVolcBytes(mr)
	if err != nil {
		return nil, err
	}
	out.RoomID = string(roomBytes)
	out.UserID = string(userBytes)
	var privCount uint16
	if err := binary.Read(mr, binary.LittleEndian, &privCount); err != nil {
		return nil, err
	}
	for i := 0; i < int(privCount); i++ {
		var k uint16
		var v uint32
		if err := binary.Read(mr, binary.LittleEndian, &k); err != nil {
			return nil, err
		}
		if err := binary.Read(mr, binary.LittleEndian, &v); err != nil {
			return nil, err
		}
		out.Privileges[k] = v
	}
	return out, nil
}

func unpackVolcBytes(r *bytes.Reader) ([]byte, error) {
	var n uint16
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	if _, err := r.Read(buf); err != nil {
		return nil, err
	}
	return buf, nil
}
