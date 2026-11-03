package service

import "testing"

// 非 Anthropic OAuth/SetupToken 账号不重放启动链。
func TestXiuStartupReplaySkipsNonOAuth(t *testing.T) {
	svc := &GatewayService{}

	apiKey := &Account{ID: 78, Platform: PlatformAnthropic, Type: AccountTypeAPIKey}
	svc.xiuStartupReplay(apiKey, "sess-1", "claude-sonnet-5-5") // 必须立即返回，不起 goroutine
	svc.xiuStartupReplay(nil, "sess-1", "claude-sonnet-5-5")

	if xiuMimicIdentityActive(apiKey, true) {
		t.Error("API Key 账号不该进伪装路径")
	}
	oauth := &Account{ID: 77, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "t"}, Status: StatusActive}
	if !xiuMimicIdentityActive(oauth, true) {
		t.Error("OAuth mimic 请求应进伪装路径")
	}
	// 原生透传不启用推理伪装；启动链只由自身开关控制。
	if xiuMimicIdentityActive(oauth, false) {
		t.Error("透传路径不该重放启动链")
	}
}

// UA 与推理那条不同：启动链是 claude-code/<ver>（无括号后缀），抓包 flow_0002~0005 确认。
func TestXiuStartupUserAgent(t *testing.T) {
	if got := xiuStartupUserAgent(xiuDefaultCLIProfile()); got != "claude-code/2.1.302" {
		t.Errorf("启动链 UA 错：%q", got)
	}
}
