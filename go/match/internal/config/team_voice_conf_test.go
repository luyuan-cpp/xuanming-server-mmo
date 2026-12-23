package config

import (
	"strings"
	"testing"
)

func TestValidateTeamVoiceDisabledAllowsEmpty(t *testing.T) {
	var c Config
	c.Mode = "pro"
	if err := c.validateTeamVoice(); err != nil {
		t.Fatalf("disabled team voice must pass validation: %v", err)
	}
	if c.Team.Voice.AnyProviderUsable() {
		t.Fatal("disabled team voice must not report AnyProviderUsable")
	}
}

func TestValidateTeamVoiceDefersNamedSecretsAndResolves(t *testing.T) {
	var c Config
	c.Mode = "pro"
	c.Team.Voice = TeamVoiceConf{
		Enabled:         true,
		TokenTTLSeconds: 600,
		RoomSaltEnv:     "MMORPG_TEAM_VOICE_SALT",
		LiveKit: TeamVoiceLiveKitConf{
			ServerURL:    "wss://voice.example.com",
			ApiKey:       "APIKEY123456",
			ApiSecretEnv: "MMORPG_LIVEKIT_SECRET",
		},
		Wechat: TeamVoiceWechatConf{
			AppID:        "wx20afc706a711eefc",
			AppSecretEnv: "MMORPG_WECHAT_SECRET",
		},
		Douyin: TeamVoiceDouyinConf{
			AppID:     "0123456789abcdef01234567",
			AppKeyEnv: "MMORPG_DOUYIN_RTC_KEY",
		},
	}
	if err := c.validateTeamVoice(); err != nil {
		t.Fatalf("pending env secrets must pass load-time validateTeamVoice: %v", err)
	}
	err := c.ResolveTeamVoiceSecrets(spectateEnv(map[string]string{
		"MMORPG_TEAM_VOICE_SALT": "salt-value-at-least-16-bytes",
		"MMORPG_LIVEKIT_SECRET":  "livekit-secret-value-0123456789",
		"MMORPG_WECHAT_SECRET":   "wechat-app-secret-0123456789",
		"MMORPG_DOUYIN_RTC_KEY":  "douyin-volc-rtc-key-0123456789",
	}))
	if err != nil {
		t.Fatalf("ResolveTeamVoiceSecrets: %v", err)
	}
	if !c.Team.Voice.AnyProviderUsable() || !c.Team.Voice.LiveKit.Usable() || !c.Team.Voice.Wechat.Usable() || !c.Team.Voice.Douyin.Usable() {
		t.Fatal("all three voice providers must report usable after secret resolution")
	}
}

func TestValidateTeamVoiceRejectsInsecureProdURLAndBadDouyinAppID(t *testing.T) {
	var c Config
	c.Mode = "pro"
	c.Team.Voice = TeamVoiceConf{
		Enabled:  true,
		RoomSalt: "0123456789abcdef",
		LiveKit: TeamVoiceLiveKitConf{
			ServerURL: "ws://insecure.example.com",
			ApiKey:    "k",
			ApiSecret: "s",
		},
	}
	if err := c.validateTeamVoice(); err == nil || !strings.Contains(err.Error(), "wss://") {
		t.Fatalf("expected wss:// rejection in pro mode, got %v", err)
	}

	c.Team.Voice.LiveKit = TeamVoiceLiveKitConf{}
	c.Team.Voice.Douyin = TeamVoiceDouyinConf{AppID: "too-short", AppKey: "secret"}
	if err := c.validateTeamVoice(); err == nil || !strings.Contains(err.Error(), "24") {
		t.Fatalf("expected 24-char Douyin AppID rejection, got %v", err)
	}
}

func TestResolveTeamVoiceDevEnvOverrideOnlyInDevMode(t *testing.T) {
	env := spectateEnv(map[string]string{
		"TEAM_VOICE_ENABLED":            "true",
		"TEAM_VOICE_ROOM_SALT":          "local-dev-voice-salt-0123456789",
		"TEAM_VOICE_LIVEKIT_SERVER_URL": "ws://127.0.0.1:7880",
		"TEAM_VOICE_LIVEKIT_HTTP_URL":   "http://127.0.0.1:7880",
		"TEAM_VOICE_LIVEKIT_API_KEY":    "devkey",
		"TEAM_VOICE_LIVEKIT_API_SECRET": "secret",
	})

	var devCfg Config
	devCfg.Mode = "dev"
	if err := devCfg.ResolveTeamVoiceSecrets(env); err != nil {
		t.Fatalf("dev env override failed: %v", err)
	}
	if !devCfg.Team.Voice.AnyProviderUsable() || !devCfg.Team.Voice.LiveKit.Usable() {
		t.Fatal("expected dev env override to enable LiveKit voice")
	}

	var proCfg Config
	proCfg.Mode = "pro"
	if err := proCfg.ResolveTeamVoiceSecrets(env); err != nil {
		t.Fatalf("pro mode must ignore dev env override: %v", err)
	}
	if proCfg.Team.Voice.Enabled || proCfg.Team.Voice.AnyProviderUsable() {
		t.Fatal("pro mode must remain fail-closed when YAML Enabled=false")
	}
}
