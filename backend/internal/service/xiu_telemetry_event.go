package service

// API facts take precedence. With simulation enabled, client-local events and
// fields use a conventional interactive CC scenario. These are estimates and
// are not evidence that a real client performed the reported local action.

import (
	"encoding/base64"
	"encoding/json"
	"time"
)

const xiuTelemetryEventType = "ClaudeCodeInternalEvent"

// xiuTelemetryInput 是一次推理捕获的事实（capture 阶段填充，worker 阶段消费）。
type xiuTelemetryInput struct {
	Agent                      xiuAgentContext
	AccountID                  int64
	SessionID                  string
	DeviceID                   string
	AccountUUID                string
	OrgUUID                    string
	Model                      string
	RequestID                  string // 响应头 x-request-id
	ClientReqID                string // 请求头 x-client-request-id
	Betas                      string // 实际发出的 anthropic-beta
	QuerySource                string // repl_main_thread / generate_session_title / quota_check ...
	StartupSteps               map[string]xiuStartupStepObservation
	Simulate                   bool
	Facts                      xiuSimulationFacts
	MessageID                  string
	SawText                    bool
	MessageCount               int
	InputTokens                int
	OutputTokens               int
	CacheRead                  int
	CacheCreate                int
	CacheSplit                 *xiuCacheSplit // original upstream TTL split, before billing overrides
	Attempt                    int
	DurationIncludingRetriesMs int64
	Process                    *xiuTelemetryProcessMetrics // optional measured client metrics only
	TTFTMs                     int64
	DurationMs                 int64
	CostUSD                    float64
	QueryAtMs                  int64 // 请求发出时刻
	SuccessAtMs                int64 // 收到响应时刻
	HasLifecycle               bool
	UptimeSec                  float64

	// 以下几项供派生事件使用（都来自我方自己的决策与观测，不是编的）。
	PromptID    string // 与 billing 的 cc_prompt_id / 头同值；空则不带
	StopReason2 string // 响应 stop_reason（真实值，空表示没采到）
}

// xiuTelemetryEnv 构造事件 env 公共字段（profile + 按号身份驱动）。
func xiuTelemetryEnv(id XiuIdentityProfile, cli XiuCLIProfile) map[string]any {
	env := map[string]any{
		"platform":               id.Platform,
		"arch":                   id.Arch,
		"shell":                  id.Shell,
		"terminal":               xiuTerminalFor(id.Platform),
		"node_version":           cli.StainlessRuntimeVersion,
		"is_running_with_bun":    true,
		"version":                cli.Version,
		"build_time":             cli.BuildTime,            // 抓包 Datadog 行确认随版本走
		"deployment_environment": "unknown-" + id.Platform, // 绝不填 docker（会暴露），见调研 §5.1
		"is_ci":                  false,
		"is_github_action":       false,
		"is_claubbit":            false,
		"is_claude_code_remote":  false,
		"is_local_agent_mode":    false,
		"is_conductor":           false,
		"is_claude_code_action":  false,
		"is_claude_ai_auth":      true,
		"platform_raw":           id.Platform,
		"version_base":           cli.Version,
		"package_managers":       "",
		"runtimes":               "",
	}
	if id.Platform == "linux" && id.LinuxDistroID != "" {
		env["linux_distro_id"] = id.LinuxDistroID
		env["linux_distro_version"] = id.LinuxDistroVer
		env["linux_kernel"] = id.LinuxKernel()
	}
	if cli.BuildTime == "" {
		delete(env, "build_time")
	}
	return env
}

// xiuBuildTelemetryEventData 构造 event_data 公共部分（不含 additional_metadata）。
func xiuBuildTelemetryEventData(eventName string, tsMs int64, in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) map[string]any {
	data := map[string]any{
		"event_id":   generateRandomUUID(),
		"event_name": eventName,
		// 真 CC 发的是 ISO8601 字符串（抓包 "2026-10-17T00:25:15.095Z"），不是毫秒数字。
		"client_timestamp": time.UnixMilli(tsMs).UTC().Format("2006-01-02T15:04:05.000Z"),
		"device_id":        in.DeviceID,
		"session_id":       in.SessionID,
		// 以下五项抓包里在 event_data 顶层（不在 additional_metadata），之前漏了。
		"model":          in.Model,
		"user_type":      "external",
		"betas":          in.Betas,
		"entrypoint":     "cli",
		"is_interactive": true,
		"client_type":    "cli",
		"auth": map[string]any{
			"account_uuid":      in.AccountUUID,
			"organization_uuid": in.OrgUUID,
		},
		"env": xiuTelemetryEnv(id, cli),
	}
	if in.Agent.ID != "" {
		data["agent_id"] = in.Agent.ID
	}
	if in.Agent.Type != "" {
		data["agent_type"] = in.Agent.Type
	}
	if in.Agent.ParentSessionID != "" {
		data["parent_session_id"] = in.Agent.ParentSessionID
	}
	// A gateway cannot measure the client's CC process. Never substitute virtual
	// process estimates or server metrics; the protocol permits this field absent.
	if in.Process != nil {
		if raw, err := json.Marshal(in.Process); err == nil {
			data["process"] = base64.StdEncoding.EncodeToString(raw)
		}
	}
	return data
}

// xiuWrapTelemetryEvent 套上 event_type 外壳并把自定义 props 编成 additional_metadata(base64 JSON)。
func xiuWrapTelemetryEvent(eventData map[string]any, props map[string]any) map[string]any {
	if raw, err := json.Marshal(props); err == nil {
		eventData["additional_metadata"] = base64.StdEncoding.EncodeToString(raw)
	}
	return map[string]any{
		"event_type": xiuTelemetryEventType,
		"event_data": eventData,
	}
}

// xiuBuildAPIQueryEvent 构造 tengu_api_query 的完整 envelope 元素。
func xiuBuildAPIQueryEvent(in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) map[string]any {
	data := xiuBuildTelemetryEventData("tengu_api_query", in.QueryAtMs, in, id, cli)
	props := map[string]any{
		"model":          in.Model,
		"provider":       "firstParty",
		"querySource":    in.QuerySource,
		"betas":          in.Betas,
		"messagesLength": in.MessageCount,
	}
	if in.PromptID != "" {
		props["cc_prompt_id"] = in.PromptID
	}
	if in.Facts.Effort != "" {
		props["effortValue"] = in.Facts.Effort
	}
	return xiuWrapTelemetryEvent(data, props)
}

// xiuBuildAPISuccessEvent 构造 tengu_api_success（含对账键 requestId + clientRequestId）。
func xiuBuildAPISuccessEvent(in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) map[string]any {
	data := xiuBuildTelemetryEventData("tengu_api_success", in.SuccessAtMs, in, id, cli)
	props := map[string]any{
		"model":               in.Model,
		"provider":            "firstParty",
		"querySource":         in.QuerySource,
		"betas":               in.Betas,
		"inputTokens":         in.InputTokens,
		"outputTokens":        in.OutputTokens,
		"cachedInputTokens":   in.CacheRead,
		"uncachedInputTokens": in.CacheCreate,
		"durationMs":          in.DurationMs,
		"ttftMs":              in.TTFTMs,
	}
	if in.RequestID != "" {
		props["requestId"] = in.RequestID
	}
	if in.ClientReqID != "" {
		props["clientRequestId"] = in.ClientReqID
	}
	if in.PromptID != "" {
		props["cc_prompt_id"] = in.PromptID
	}
	if in.CacheSplit != nil {
		props["cache_creation_5m_input_tokens"] = in.CacheSplit.Write5m
		props["cache_creation_1h_input_tokens"] = in.CacheSplit.Write1h
	}
	if in.Attempt > 0 {
		props["attempt"] = in.Attempt
		props["durationMsIncludingRetries"] = in.DurationIncludingRetriesMs
	}
	if in.Facts.Effort != "" {
		props["effort_level"] = in.Facts.Effort
	}
	stop := in.StopReason2
	if stop == "" && in.Simulate {
		stop = "end_turn"
	}
	if stop != "" {
		props["stop_reason"] = stop
	}
	// 0 = 模型不在价表里（见 xiu_telemetry_cost.go）：恒发 0 是指纹，省略更像「没算出来」。
	if in.CostUSD > 0 {
		props["costUSD"] = in.CostUSD
	}
	return xiuWrapTelemetryEvent(data, props)
}

func xiuTerminalFor(platform string) string {
	switch platform {
	case "darwin":
		return "Apple_Terminal"
	case "linux":
		return "tmux"
	default:
		return "vscode"
	}
}

// xiuQuerySourceCategory 把 querySource 归到真 CC 的 sourceCategory（main / auxiliary）。
func xiuQuerySourceCategory(querySource string) string {
	if querySource == "repl_main_thread" {
		return "main"
	}
	return "auxiliary"
}

// xiuBuildToolSearchDecisionEvent 构造 tengu_tool_search_mode_decision。
// Tool/MCP counts are observed; local mode and renderer values are estimates.
func xiuBuildToolSearchDecisionEvent(in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) map[string]any {
	reason := "tools_in_request"
	if in.Facts.ToolCount == 0 {
		reason = "no_tools_in_request"
	}
	data := xiuBuildTelemetryEventData("tengu_tool_search_mode_decision", in.QueryAtMs, in, id, cli)
	return xiuWrapTelemetryEvent(data, map[string]any{
		"renderer_mode":  "fullscreen",
		"cc_prompt_id":   in.PromptID,
		"enabled":        false, // 默认模拟未启用工具搜索
		"mode":           "tst",
		"reason":         reason,
		"checkedModel":   in.Model,
		"mcpToolCount":   in.Facts.MCPToolCount,
		"mcpNonBlocking": false,
		"userType":       "external",
	})
}

// xiuBuildTurnEndEvent 构造 tengu_turn_end。
func xiuBuildTurnEndEvent(in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) map[string]any {
	data := xiuBuildTelemetryEventData("tengu_turn_end", in.SuccessAtMs, in, id, cli)
	return xiuWrapTelemetryEvent(data, map[string]any{
		"renderer_mode":         "fullscreen",
		"cc_prompt_id":          in.PromptID,
		"terminal_reason":       xiuSimulatedTerminalReason(in.StopReason2),
		"is_error":              false,
		"is_subagent":           false,
		"goal_active":           false,
		"duration_ms":           in.DurationMs,
		"query_source":          in.QuerySource,
		"query_source_category": xiuQuerySourceCategory(in.QuerySource),
	})
}

// xiuBuildTurnFirstTextEvent 构造 tengu_turn_first_text。只在响应里真出现过文本时才发。
func xiuBuildTurnFirstTextEvent(in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) map[string]any {
	data := xiuBuildTelemetryEventData("tengu_turn_first_text", xiuFirstTextAt(in), in, id, cli)
	props := map[string]any{
		"renderer_mode":                   "fullscreen",
		"cc_prompt_id":                    in.PromptID,
		"first_text_wait_end":             "painted",
		"ttfvt_first_text_paint_ms":       in.TTFTMs,
		"first_text_path":                 "direct",
		"requests_before_first_text":      1,
		"tool_calls_before_first_text":    0,
		"first_text_assistant_message_id": in.MessageID,
		"first_text_request_id":           in.RequestID,
		"first_text_render_path":          "block_complete",
		"user_wait_before_first_text_ms":  0,
		"user_waits_before_first_text":    0,
		"query_source":                    in.QuerySource,
	}
	// Simulated local correlation; no upstream thread or transcript storage is created.
	if chain := xiuQueryChainID(in.PromptID); chain != "" {
		props["queryChainId"] = chain
	}
	return xiuWrapTelemetryEvent(data, props)
}

// Model responses ending in tool_use continue the same turn; never label them completed.
// Missing stop_reason is simulated as end_turn only when simulation is enabled.
func xiuBuildRequestEvents(in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) []map[string]any {
	events := []map[string]any{xiuBuildAPIQueryEvent(in, id, cli)}
	if in.Simulate {
		events = append(events, xiuBuildToolSearchDecisionEvent(in, id, cli))
	}
	if in.Simulate && in.SawText {
		events = append(events, xiuBuildTurnFirstTextEvent(in, id, cli))
	}
	events = append(events, xiuBuildAPISuccessEvent(in, id, cli))
	if in.Simulate {
		if in.QuerySource == "repl_main_thread" && (in.StopReason2 == "end_turn" || in.StopReason2 == "stop_sequence" || in.StopReason2 == "max_tokens" || in.StopReason2 == "") {
			events = append(events, xiuBuildTurnEndEvent(in, id, cli))
		}
	}
	return events
}
func xiuFirstTextAt(in xiuTelemetryInput) int64 {
	ts := in.QueryAtMs + in.TTFTMs
	if ts < in.QueryAtMs {
		ts = in.QueryAtMs
	}
	if ts > in.SuccessAtMs {
		ts = in.SuccessAtMs
	}
	return ts
}

func xiuSimulatedTerminalReason(stop string) string {
	if stop == "max_tokens" {
		return "max_tokens"
	}
	return "completed"
}
