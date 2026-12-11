package auth

import "testing"

// 金样:登录方式名是客户端协议的一部分,已发布的包里写死,同时是指标 label。上线后只能加新名字,已有的不能改名
// (docs/design/launch-irreversible-parameters.md §3.3;passport 另见 official-passport-registration.md)。
// 别处的单测都引用这几个常量,常量改名时照样通过;wechat、qq、satoken、access_token 在注册处就是字面量,不用再钉。
func TestAuthTypeNamesGolden(t *testing.T) {
	for got, want := range map[string]string{
		AppleAuthType:          "apple",
		GoogleAuthType:         "google",
		WeChatMiniGameAuthType: "wechat_minigame",
		DouyinMiniGameAuthType: "douyin_minigame",
		PassportAuthType:       "passport",
	} {
		if got != want {
			t.Fatalf("auth type %q must stay %q: published clients send it verbatim", got, want)
		}
	}
}
