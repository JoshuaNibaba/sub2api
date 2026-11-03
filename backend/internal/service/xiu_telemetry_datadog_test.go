package service

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// Datadog 日志行的字段与 ddtags 形状对齐抓包 flow_0017。
// 关键约束：两路上报（event_logging 与 Datadog）的字段必须出自同一次观测 —— 所以是从
// 已构造好的事件里反向取，而不是重算一遍。
func TestXiuBuildDatadogLineFromEvent(t *testing.T) {
	id := XiuIdentityProfile{Platform: "linux", Arch: "x64", Shell: "bash",
		OSVersion: "Linux 5.14.0-687.el9.x86_64", LinuxDistroID: "debian", LinuxDistroVer: "12"}
	in := xiuTestInput()
	ev := xiuBuildAPISuccessEvent(in, id, xiuDefaultCLIProfile())

	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	data := gjson.GetBytes(raw, "event_data")
	line := xiuBuildDatadogLineFromEvent("tengu_api_success", data)

	for key, want := range map[string]any{
		"ddsource": "nodejs", "message": "tengu_api_success", "service": "claude-code",
		"hostname": "claude-code", "env": "external", "client_type": "cli",
		"platform": "linux", "arch": "x64", "shell": "bash",
		"version": "2.1.302", "version_base": "2.1.302", "build_time": "2026-10-16T15:52:41Z",
	} {
		if line[key] != want {
			t.Errorf("%s 应 %v，实际 %v", key, want, line[key])
		}
	}
	// 两路必须同源：model / session / betas 与事件里的一致。
	if line["model"] != in.Model || line["session_id"] != in.SessionID || line["betas"] != in.Betas {
		t.Errorf("与 event_logging 不同源：%v / %v / %v", line["model"], line["session_id"], line["betas"])
	}
	// 刻意偏离真 CC：不报 docker。
	if line["deployment_environment"] != "unknown-linux" {
		t.Errorf("deployment_environment 不该是 docker：%v", line["deployment_environment"])
	}
	// linux 专属字段只在 linux 号上出现。
	if line["linux_kernel"] != "5.14.0-687.el9.x86_64" {
		t.Errorf("linux_kernel 错：%v", line["linux_kernel"])
	}

	// ddtags：event 在最前，其余按 key 字母序。
	tags, _ := line["ddtags"].(string)
	if !strings.HasPrefix(tags, "event:tengu_api_success,") {
		t.Errorf("ddtags 应以 event 开头：%s", tags)
	}
	parts := strings.Split(tags, ",")[1:]
	for i := 1; i < len(parts); i++ {
		if parts[i-1] > parts[i] {
			t.Errorf("ddtags 未按字母序：%s", tags)
			break
		}
	}
}

// 白名单之外的事件不往 Datadog 漏（将来新增内部事件时这条是闸）。
func TestXiuDatadogWhitelist(t *testing.T) {
	for _, name := range []string{"tengu_api_error", "tengu_api_success"} {
		if _, ok := xiuDatadogWhitelist[name]; !ok {
			t.Errorf("%s 应在白名单里", name)
		}
	}
	if _, ok := xiuDatadogWhitelist["tengu_internal_whatever"]; ok {
		t.Error("未知事件不该在白名单里")
	}
	for _, name := range []string{"tengu_api_query", "tengu_turn_end", "tengu_turn_first_text", "tengu_tool_search_mode_decision"} {
		if _, ok := xiuDatadogWhitelist[name]; ok {
			t.Errorf("%s is absent from the official Datadog whitelist", name)
		}
	}
}

// 分桶按号稳定且有分布：全池同一个值本身就是聚合特征。
func TestXiuUserBucket(t *testing.T) {
	if xiuUserBucket("dev-1") != xiuUserBucket("dev-1") {
		t.Error("同 device_id 应稳定")
	}
	seen := map[int]bool{}
	for _, d := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		b := xiuUserBucket(d)
		if b < 0 || b >= 30 {
			t.Fatalf("分桶越界：%d", b)
		}
		seen[b] = true
	}
	if len(seen) < 4 {
		t.Errorf("分桶分布过于集中：%v", seen)
	}
	if xiuUserBucket("") != 0 {
		t.Error("空 device_id 应为 0")
	}
}

type xiuDatadogGuardRecorder struct {
	HTTPUpstream
	calls int
	err   error
}

func (r *xiuDatadogGuardRecorder) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	r.calls++
	if !HTTPUpstreamRedirectsDisabled(req.Context()) {
		r.err = errors.New("redirect guard missing")
		return nil, r.err
	}
	if getHeaderRaw(req.Header, "dd-api-key") != "verified-test-key-123456" || req.URL.Host != "http-intake.logs.us5.datadoghq.com" {
		r.err = errors.New("unexpected intake or key")
		return nil, r.err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
}
func TestXiuDatadogRequiresConfiguredKeyAndDisablesRedirects(t *testing.T) {
	r := &xiuDatadogGuardRecorder{}
	svc := &GatewayService{httpUpstream: r}
	a := xiuSelectedTestAccount()
	a.Extra["xiu_datadog_enabled"] = true
	lines := []map[string]any{{"message": "test"}}
	for _, key := range []string{"", "short", "untrusted-key-with\nnewline"} {
		a.Extra["xiu_datadog_api_key"] = key
		svc.xiuSendDatadog(context.Background(), a, lines)
	}
	if r.calls != 0 {
		t.Fatal("must not send without a valid configured key")
	}
	a.Extra["xiu_datadog_api_key"] = "verified-test-key-123456"
	svc.xiuSendDatadog(context.Background(), a, lines)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.calls != 1 {
		t.Fatal("expected one configured send")
	}
}
