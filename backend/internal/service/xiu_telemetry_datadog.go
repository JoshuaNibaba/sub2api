package service

// Optional secondary telemetry sink. No built-in project key is trusted;
// configuration supplies a verified intake key and account proxy routing.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
)

const (
	xiuDatadogEndpoint  = "https://http-intake.logs.us5.datadoghq.com/api/v2/logs"
	xiuDatadogUserAgent = "axios/1.15.2"
)

// Reconciliation events verified in the official Datadog whitelist. Other
// locally generated events stay in the primary sink unless explicitly reviewed.
var xiuDatadogWhitelist = map[string]struct{}{
	"tengu_api_success": {},
	"tengu_api_error":   {},
}

// xiuBuildDatadogLineFromEvent 从已入队的 event_logging 事件里取公共字段，拼成 Datadog 日志行。
// 为什么反向取而不是重算：两路上报的 model / betas / session / process 必须是同一次观测的值，
// 各算一遍就会出现「同一时刻两路数字不一致」—— 那比少发一路更可疑。
func xiuBuildDatadogLineFromEvent(eventName string, data gjson.Result) map[string]any {
	env := data.Get("env")
	proc := data.Get("process")
	line := map[string]any{
		"ddsource":               "nodejs",
		"message":                eventName,
		"service":                "claude-code",
		"hostname":               "claude-code",
		"env":                    "external",
		"model":                  data.Get("model").String(),
		"session_id":             data.Get("session_id").String(),
		"user_type":              "external",
		"betas":                  data.Get("betas").String(),
		"is_claude_ai_auth":      true,
		"entrypoint":             "cli",
		"is_interactive":         "true",
		"client_type":            "cli",
		"swe_bench_run_id":       "",
		"swe_bench_instance_id":  "",
		"swe_bench_task_id":      "",
		"platform":               env.Get("platform").String(),
		"platform_raw":           env.Get("platform").String(),
		"arch":                   env.Get("arch").String(),
		"node_version":           env.Get("node_version").String(),
		"terminal":               env.Get("terminal").String(),
		"shell":                  env.Get("shell").String(),
		"package_managers":       "",
		"runtimes":               "",
		"is_running_with_bun":    true,
		"is_ci":                  false,
		"is_claubbit":            false,
		"is_claude_code_remote":  false,
		"is_local_agent_mode":    false,
		"is_conductor":           false,
		"is_github_action":       false,
		"is_claude_code_action":  false,
		"version":                env.Get("version").String(),
		"version_base":           env.Get("version").String(),
		"build_time":             env.Get("build_time").String(),
		"deployment_environment": env.Get("deployment_environment").String(),
		"user_bucket":            xiuUserBucket(data.Get("device_id").String()),
	}
	env.ForEach(func(k, v gjson.Result) bool {
		line[k.String()] = v.Value()
		return true
	})
	if proc.Type == gjson.String {
		if raw, err := base64.StdEncoding.DecodeString(proc.String()); err == nil && json.Valid(raw) {
			line["process_metrics"] = gjson.ParseBytes(raw).Value()
		}
	}
	// Private event properties are encoded in 1P telemetry, not in event_data's
	// top level. Decode once so request/token/timing facts survive this projection.
	if raw, err := base64.StdEncoding.DecodeString(data.Get("additional_metadata").String()); err == nil && json.Valid(raw) {
		gjson.ParseBytes(raw).ForEach(func(k, v gjson.Result) bool {
			key := xiuDatadogSnakeCase(k.String())
			// Props must not overwrite transport identity or tags.
			switch key {
			case "ddsource", "ddtags", "message", "service", "hostname", "env", "session_id", "device_id", "user_bucket", "process_metrics":
				return true
			}
			line[key] = v.Value()
			return true
		})
	}
	if status, ok := line["status"]; ok {
		value := fmt.Sprint(status)
		line["http_status"] = value
		if len(value) > 0 && value[0] >= '1' && value[0] <= '5' {
			line["http_status_range"] = value[:1] + "xx"
		}
		delete(line, "status")
	}
	if kernel := env.Get("linux_kernel").String(); kernel != "" {
		line["linux_kernel"] = kernel
		line["linux_distro_id"] = env.Get("linux_distro_id").String()
		line["linux_distro_version"] = env.Get("linux_distro_version").String()
	}
	line["ddtags"] = xiuDatadogTagsFrom(eventName, line)
	return line
}

// Matches the official per-uppercase-character conversion, including acronyms.
func xiuDatadogSnakeCase(key string) string {
	var b strings.Builder
	for _, r := range key {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// xiuDatadogTagsFrom 按抓包规则拼 ddtags：event 在最前，其余按 key 字母序。
func xiuDatadogTagsFrom(eventName string, line map[string]any) string {
	rest := map[string]string{
		"arch":         fmt.Sprint(line["arch"]),
		"client_type":  "cli",
		"entrypoint":   "cli",
		"model":        fmt.Sprint(line["model"]),
		"platform":     fmt.Sprint(line["platform"]),
		"user_bucket":  fmt.Sprint(line["user_bucket"]),
		"user_type":    "external",
		"version":      fmt.Sprint(line["version"]),
		"version_base": fmt.Sprint(line["version_base"]),
	}
	for _, key := range []string{"provider", "error_type", "http_status", "http_status_range", "session_kind"} {
		if value, ok := line[key]; ok {
			rest[key] = fmt.Sprint(value)
		}
	}
	keys := make([]string, 0, len(rest))
	for k := range rest {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("event:")
	b.WriteString(eventName)
	for _, k := range keys {
		b.WriteString(",")
		b.WriteString(k)
		b.WriteString(":")
		b.WriteString(rest[k])
	}
	return b.String()
}

// Official bucket: SHA256(deviceID), first 32 bits, modulo 30.
func xiuUserBucket(deviceID string) int {
	if deviceID == "" {
		return 0
	}
	sum := sha256.Sum256([]byte(deviceID))
	return int(binary.BigEndian.Uint32(sum[:4]) % 30)
}

// xiuSendDatadog 把一批日志打到 Datadog。经账号代理 + axios 的 TLS 画像出站。
func (s *GatewayService) xiuSendDatadog(ctx context.Context, account *Account, lines []map[string]any) {
	if !xiuFeatureEnabled(account, "xiu_datadog_enabled") || len(lines) == 0 {
		return
	}
	// No unverified built-in project key. Operators supply a verified intake key.
	key := account.GetExtraString("xiu_datadog_api_key")
	if len(key) < 16 || len(key) > 128 || strings.ContainsAny(key, "\r\n ") {
		return
	}
	// Datadog accepts at most the selected 100-row client batches here; keep
	// the existing bounded side-channel context across all chunks.
	for start := 0; start < len(lines); start += 100 {
		end := start + 100
		if end > len(lines) {
			end = len(lines)
		}
		if ctx.Err() != nil {
			return
		}
		s.xiuSendDatadogBatch(ctx, account, key, lines[start:end])
	}
}

func (s *GatewayService) xiuSendDatadogBatch(ctx context.Context, account *Account, key string, lines []map[string]any) {
	proxyURL, proxyErr := xiuSideRequestProxyURL(account)
	if proxyErr != nil {
		slog.Warn("xiu.telemetry.datadog_proxy_unavailable", "account_id", account.ID)
		return
	}
	payload, err := json.Marshal(lines)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(WithHTTPUpstreamRedirectsDisabled(ctx), http.MethodPost, xiuDatadogEndpoint, bytes.NewReader(payload))
	if err != nil {
		return
	}
	xiuSetHeaderWire(req.Header, "accept", "application/json")
	xiuSetHeaderWire(req.Header, "content-type", "application/json")
	xiuSetHeaderWire(req.Header, "dd-api-key", key)
	xiuSetHeaderWire(req.Header, "user-agent", xiuDatadogUserAgent)

	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency,
		xiuTLSTelemetryProfile())
	if err != nil {
		slog.Warn("xiu.telemetry.datadog_failed", "account_id", account.ID, "error", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		slog.Warn("xiu.telemetry.datadog_rejected", "account_id", account.ID, "status", resp.StatusCode)
	}
}
