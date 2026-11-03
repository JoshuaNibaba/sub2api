package service

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func xiuTestInput() xiuTelemetryInput {
	return xiuTelemetryInput{
		AccountID: 7, SessionID: "sess-x", DeviceID: "dev-1", AccountUUID: "acc-u", OrgUUID: "org-u",
		Model: "claude-sonnet-5-5", RequestID: "req_abc", ClientReqID: "cli_xyz",
		Betas: "oauth-2025-04-20", QuerySource: "repl_main_thread",
		MessageCount: 4, InputTokens: 100, OutputTokens: 50, TTFTMs: 800, DurationMs: 2000, CostUSD: 0.01,
		QueryAtMs: 1000, SuccessAtMs: 3000, UptimeSec: 30,
		PromptID:    "p-1",
		StopReason2: "end_turn",
	}
}

func TestXiuBuildAPISuccessEnvelope(t *testing.T) {
	id := XiuIdentityProfile{Platform: "linux", Arch: "x64", Shell: "bash", OSVersion: "Linux 6.1.0-18-amd64", LinuxDistroID: "debian", LinuxDistroVer: "12"}
	ev := xiuBuildAPISuccessEvent(xiuTestInput(), id, xiuDefaultCLIProfile())

	if ev["event_type"] != "ClaudeCodeInternalEvent" {
		t.Fatalf("event_type 错：%v", ev["event_type"])
	}
	data, ok := ev["event_data"].(map[string]any)
	if !ok {
		t.Fatal("缺 event_data")
	}
	if data["event_name"] != "tengu_api_success" {
		t.Errorf("event_name 错：%v", data["event_name"])
	}
	if data["session_id"] != "sess-x" || data["device_id"] != "dev-1" {
		t.Errorf("公共字段错：%v", data)
	}
	env := data["env"].(map[string]any)
	if env["deployment_environment"] != "unknown-linux" {
		t.Errorf("deployment_environment 不能是 docker：%v", env["deployment_environment"])
	}
	if env["linux_kernel"] != "6.1.0-18-amd64" {
		t.Errorf("linux 内核缺失：%v", env)
	}
	// 对账键在 additional_metadata(base64 JSON) 里
	meta, err := xiuDecodeAdditionalMetadata(data)
	if err != nil {
		t.Fatalf("additional_metadata 解码失败：%v", err)
	}
	if meta["requestId"] != "req_abc" || meta["clientRequestId"] != "cli_xyz" {
		t.Errorf("对账键错：%v", meta)
	}
	if meta["stop_reason"] != "end_turn" {
		t.Errorf("stop_reason 观测错：%v", meta["stop_reason"])
	}
}

func TestXiuTelemetryDarwinNoLinuxFields(t *testing.T) {
	id := XiuIdentityProfile{Platform: "darwin", Arch: "arm64", Shell: "zsh", OSVersion: "Darwin 24.3.0"}
	ev := xiuBuildAPIQueryEvent(xiuTestInput(), id, xiuDefaultCLIProfile())
	data := ev["event_data"].(map[string]any)
	env := data["env"].(map[string]any)
	if _, ok := env["linux_kernel"]; ok {
		t.Error("darwin 不应带 linux_kernel")
	}
	if env["deployment_environment"] != "unknown-darwin" {
		t.Errorf("darwin deployment_environment 错：%v", env["deployment_environment"])
	}
}

// xiuDecodeAdditionalMetadata 测试辅助：解出 additional_metadata 的 JSON。
func xiuDecodeAdditionalMetadata(eventData map[string]any) (map[string]any, error) {
	s, _ := eventData["additional_metadata"].(string)
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	return out, nil
}

// querySource 按 request-class 枚举还原：title 与 probe 不能因 wire 头同为 auxiliary 而混淆。
func TestXiuQuerySource(t *testing.T) {
	cases := map[xiuRequestClass]string{
		xiuClassMain:     "repl_main_thread",
		xiuClassAuxTitle: "generate_session_title",
		xiuClassAuxProbe: "quota_check",
	}
	for class, want := range cases {
		if got := xiuQuerySource(class); got != want {
			t.Errorf("class=%d 应 %s，实际 %s", class, want, got)
		}
	}
	if got := xiuQuerySourceFromContext(nil); got != "repl_main_thread" {
		t.Errorf("无 ctx 应按主线，实际 %s", got)
	}
}

// 一次请求该发哪几条事件：只发「我方确实观测到触发点」的那几种，顺序即真 CC 的时间顺序。
func TestXiuBuildRequestEvents(t *testing.T) {
	id := XiuIdentityProfile{Platform: "linux", Arch: "x64", Shell: "bash", OSVersion: "Linux 6.1.0-18-amd64"}
	cli := xiuDefaultCLIProfile()

	events := xiuBuildRequestEvents(xiuTestInput(), id, cli)
	got := make([]string, 0, len(events))
	for _, ev := range events {
		got = append(got, ev["event_data"].(map[string]any)["event_name"].(string))
	}
	want := []string{"tengu_api_query", "tengu_api_success"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("事件序列不符：\n got: %v\nwant: %v", got, want)
	}

}

// event_data 顶层字段与时间戳形状对齐抓包：client_timestamp 是 ISO8601 字符串而不是毫秒数字，
// 且 model / betas / user_type / entrypoint / is_interactive / client_type 都在顶层。
func TestXiuTelemetryEventDataTopLevelShape(t *testing.T) {
	in := xiuTestInput()
	ev := xiuBuildAPISuccessEvent(in, XiuIdentityProfile{Platform: "linux"}, xiuDefaultCLIProfile())
	data := ev["event_data"].(map[string]any)

	ts, ok := data["client_timestamp"].(string)
	if !ok {
		t.Fatalf("client_timestamp 应为 ISO 字符串，实际 %T", data["client_timestamp"])
	}
	if !strings.HasSuffix(ts, "Z") || len(ts) != 24 {
		t.Errorf("client_timestamp 形状错：%q", ts)
	}
	for key, want := range map[string]any{
		"model": in.Model, "betas": in.Betas, "user_type": "external",
		"entrypoint": "cli", "is_interactive": true, "client_type": "cli",
	} {
		if data[key] != want {
			t.Errorf("顶层 %s 应 %v，实际 %v", key, want, data[key])
		}
	}
}
