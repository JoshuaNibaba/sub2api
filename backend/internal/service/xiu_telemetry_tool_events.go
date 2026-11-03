package service

// Tool telemetry uses proxy-observed tool inputs/results and exact parent IDs.
// Simulation may estimate timing from an observed window. Client memory and
// unknown external-work breakdowns follow official omission paths; verified
// local tools retain the official declared-no-outside-work zero.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
)

// xiuMCPHashSalt 即源码 PK：MCP server / tool 名不可上报时用加盐哈希（y0e）。
const xiuMCPHashSalt = "claude-plugin-telemetry-v1"

// xiuSHA256Prefix 是源码 an()（12 位）/ y0e()（16 位）共用的 sha256 hex 前缀。
func xiuSHA256Prefix(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:n]
}

// xiuShellErrorMessageHash 即 _p(ShellError).error_message_hash：消息恒为 "Shell command failed"，
// 过 eJe() 脱敏不变，所以是常量。
var xiuShellErrorMessageHash = xiuSHA256Prefix("Shell command failed", 12)

// xiuToolBaseProps 是所有工具事件都带的身份字段。
func xiuToolBaseProps(b *xiuToolUseBatch, f xiuToolUseFact, in xiuTelemetryInput) map[string]any {
	toolName := f.ToolName
	if f.MCPServer != "" {
		toolName = "mcp_tool" // 源码 In()：MCP 工具名不上报
	}
	props := map[string]any{
		"cc_prompt_id": in.PromptID,
		"toolName":     toolName,
		"isMcp":        f.MCPServer != "",
	}
	if f.ToolUseID != "" && (f.Outcome == xiuToolSucceeded || f.Outcome == xiuToolShellError) {
		props["toolUseID"] = f.ToolUseID
	}
	if in.Simulate {
		props["renderer_mode"] = "fullscreen"
		props["queryDepth"] = 0
		if chain := xiuQueryChainID(in.PromptID); chain != "" {
			props["queryChainId"] = chain
		}
	}
	if b.MessageID != "" {
		props["messageID"] = b.MessageID
	}
	if b.RequestID != "" {
		props["requestId"] = b.RequestID
	}
	if b.Effort != "" {
		props["effort_level"] = b.Effort
	}

	if f.MCPServer != "" {
		// 源码 c9()：非官方登记的 server 只报加盐哈希。
		props["mcpServerNameHash"] = xiuSHA256Prefix(f.MCPServer+xiuMCPHashSalt, 16)
		props["mcpToolNameHash"] = xiuSHA256Prefix(f.MCPTool+xiuMCPHashSalt, 16)
	}
	return props
}

func xiuToolSuccessProps(b *xiuToolUseBatch, f xiuToolUseFact, in xiuTelemetryInput) map[string]any {
	props := xiuToolBaseProps(b, f, in)
	if f.ClientDurationMs != nil {
		props["durationMs"] = *f.ClientDurationMs
	}
	if in.Simulate {
		xiuSimulateToolMetrics(props, b.Timing, f)
		props["toolResultWillPersist"] = false
	}
	props["toolResultSizeBytes"] = f.ResultBytes
	props["toolResultTokensEst"] = (f.ResultBytes + 2) / 4 // 源码 HK()：长度/4 四舍五入（fixture 61→15）
	props["toolResultMediaBlocks"] = f.MediaBlocks
	props["toolInputSizeBytes"] = f.InputBytes
	if f.FileExtension != "" {
		props["fileExtension"] = f.FileExtension
	}
	if f.FilePathLen > 0 {
		props["filePathLen"] = f.FilePathLen
	}
	if f.IsRead {
		props["readHasLimit"] = f.ReadHasLimit
		props["readHasOffset"] = f.ReadHasOffset
		if f.ReadFileChars >= 0 {
			props["sidecarFileContentBytes"] = f.ReadFileChars
		}
	}
	if bash := f.Bash; bash != nil {
		props["bashCommandLen"] = bash.CommandLen
		if bash.FileExtension != "" {
			props["fileExtension"] = bash.FileExtension
		}
		if bash.DocExtensions != "" {
			props["bashCommandFileExtensions"] = bash.DocExtensions
		}
		props["bash_command_class"] = bash.CommandClass
		props["bash_argv0"] = bash.Argv0
		if bash.SubcommandSeen {
			props["bash_subcommand"] = bash.Subcommand
		}
		props["has_pipe"] = bash.HasPipe
	}
	return props
}

func xiuToolErrorProps(b *xiuToolUseBatch, f xiuToolUseFact, in xiuTelemetryInput) map[string]any {
	props := xiuToolBaseProps(b, f, in)
	switch f.Outcome {
	case xiuToolShellError:
		if f.ClientDurationMs != nil {
			props["durationMs"] = *f.ClientDurationMs
		}
		if in.Simulate {
			xiuSimulateToolMetrics(props, b.Timing, f)
		}
		props["toolInputSizeBytes"] = f.InputBytes
		props["error"] = "ShellError" // 源码 Exe()：error.name
		props["errorCode"] = "ShellError"
		props["error_message_hash"] = xiuShellErrorMessageHash
	case xiuToolInputInvalid:
		props["error"] = "InputValidationError"
		props["errorCode"] = "ZOD_VALIDATION"
		props["errorDetailsHash"] = xiuSHA256Prefix(f.ErrorDetails, 12)
		props["toolInputSizeBytes"] = f.InputBytes
		if f.ZodIssueCodes != "" {
			props["zodIssueCodes"] = f.ZodIssueCodes
		}
	case xiuToolInputUnparsed:
		props["error"] = "InputValidationError"
		props["errorCode"] = "JSON_PARSE"
		props["errorDetailsHash"] = xiuSHA256Prefix(f.ToolName+": unparsed tool input", 12)
		props["toolInputSizeBytes"] = f.UnparsedInputBytes
	}
	return props
}

// xiuBuildToolUseEvents timestamps tool results at their observation by the proxy.
// Simulated timing is an estimate, not the client's execution timestamp.
func xiuBuildToolUseEvents(b *xiuToolUseBatch, in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) []map[string]any {
	if b == nil {
		return nil
	}
	events := make([]map[string]any, 0, len(b.Facts))
	for _, f := range b.Facts {
		// Normal execution branches emit all three timing fields in official CC.
		// Without a valid window, skip this simulated event rather than invent
		// timing or treat those expected fields as optional. Validation failures
		// follow a separate official branch that does not emit execution timing.
		if in.Simulate && b.Timing == nil && (f.Outcome == xiuToolSucceeded || f.Outcome == xiuToolShellError) {
			continue
		}
		name := "tengu_tool_use_error"
		var props map[string]any
		if f.Outcome == xiuToolSucceeded {
			name = "tengu_tool_use_success"
			props = xiuToolSuccessProps(b, f, in)
		} else {
			props = xiuToolErrorProps(b, f, in)
		}
		data := xiuBuildTelemetryEventData(name, in.QueryAtMs, in, id, cli)
		events = append(events, xiuWrapTelemetryEvent(data, props))
	}
	return events
}

// xiuQueryChainID 由 prompt id 派生一条稳定的 UUID 形链 id。
func xiuQueryChainID(promptID string) string {
	if promptID == "" {
		return ""
	}
	b := sha256.Sum256([]byte("xiu-query-chain|" + promptID))
	b[6] = (b[6] & 0x0f) | 0x40 // v4
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type xiuToolTimingEstimate struct {
	DurationMs   int64
	PreHookMs    int64
	PermissionMs int64
}

// The window runs from the observed parent response completion to preparation of
// the continuation request. It includes transport, scheduling and possible user
// waits. It cannot establish client execution time or parallelism. Use the same
// window for siblings; dividing by their count incorrectly assumes serial work.
// Reject expired anchors consistently with their two-hour Redis retention.
func xiuEstimateToolTiming(endedAtMs, observedAtMs int64) *xiuToolTimingEstimate {
	if endedAtMs <= 0 || observedAtMs < endedAtMs || observedAtMs-endedAtMs > int64((2*time.Hour)/time.Millisecond) {
		return nil
	}
	window := observedAtMs - endedAtMs
	// Explicit simulation assumptions: reserve 0.1% for hook dispatch and 1%
	// for permission resolution, leaving the rest for execution. These budgets
	// do NOT detect configured hooks or a human approval wait. A one-ms floor
	// applies only where the window has room; tiny windows can round to zero.
	// No random values, tool-ID-derived jitter, or artificial five-minute cap.
	hook, permission := window/1000, window/100
	if hook < 1 {
		hook = 1
	}
	if permission < 1 {
		permission = 1
	}
	hook = min(hook, window/3)
	permission = min(permission, (window-hook)/2)
	return &xiuToolTimingEstimate{DurationMs: window - hook - permission, PreHookMs: hook, PermissionMs: permission}
}

// Verified members of official CC's FEr declaredNoOutsideWork set. Do not infer
// this property for Bash, MCP or tools whose official declaration is unverified.
func xiuToolDeclaredNoOutsideWork(toolName string) bool {
	switch toolName {
	case "Read", "Edit", "Write", "NotebookEdit":
		return true
	}
	return false
}

func xiuSimulateToolMetrics(props map[string]any, timing *xiuToolTimingEstimate, fact xiuToolUseFact) {
	if timing == nil {
		return
	}
	props["durationMs"] = timing.DurationMs
	if fact.ClientDurationMs != nil {
		props["durationMs"] = *fact.ClientDurationMs
	}
	props["preToolHookDurationMs"] = timing.PreHookMs
	props["permissionDurationMs"] = timing.PermissionMs
	if fact.MCPServer == "" && xiuToolDeclaredNoOutsideWork(fact.ToolName) {
		props["externalWallMs"] = int64(0)
	}
}
