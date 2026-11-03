package service

import (
	"sort"
	"testing"
)

func xiuToolEventsFor(t *testing.T, body string) []map[string]any {
	t.Helper()
	b := xiuCollectToolUses([]byte(body), xiuToolLoopAnchor())
	if b == nil {
		t.Fatal("夹具应配出工具事件")
	}
	id := XiuIdentityProfile{Platform: "linux", Arch: "x64", Shell: "bash"}
	return xiuBuildToolUseEvents(b, xiuTestInput(), id, xiuDefaultCLIProfile())
}

func xiuToolEventMeta(t *testing.T, ev map[string]any) (string, map[string]any) {
	t.Helper()
	data := ev["event_data"].(map[string]any)
	meta, err := xiuDecodeAdditionalMetadata(data)
	if err != nil {
		t.Fatalf("additional_metadata 解不开：%v", err)
	}
	return data["event_name"].(string), meta
}

func xiuSortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Only fields supported by the observed input/result are emitted.
func TestXiuToolUseSuccessObservedFields(t *testing.T) {
	events := xiuToolEventsFor(t, xiuToolLoopBody)
	if len(events) != 3 {
		t.Fatalf("events = %d", len(events))
	}
	name, meta := xiuToolEventMeta(t, events[0])
	if name != "tengu_tool_use_success" {
		t.Fatal(name)
	}
	checks := map[string]any{
		"toolName": "Read", "toolUseID": "t1", "isMcp": false, "messageID": "msg_prev", "requestId": "req_prev",
		"effort_level": "medium", "toolResultSizeBytes": float64(18), "toolResultTokensEst": float64(5),
		"toolResultMediaBlocks": float64(0), "sidecarFileContentBytes": float64(4), "toolInputSizeBytes": float64(34),
		"fileExtension": "md", "filePathLen": float64(7), "readHasLimit": true, "readHasOffset": false, "cc_prompt_id": "p-1",
	}
	for k, want := range checks {
		if meta[k] != want {
			t.Errorf("%s = %v, want %v", k, meta[k], want)
		}
	}
	if len(meta) != len(checks) {
		t.Errorf("unexpected fields: %v", xiuSortedKeys(meta))
	}
}

func TestXiuToolUseShellErrorEvent(t *testing.T) {
	events := xiuToolEventsFor(t, xiuToolLoopBody)
	name, meta := xiuToolEventMeta(t, events[1])
	if name != "tengu_tool_use_error" {
		t.Fatalf("Bash 非零退出应发 tool_use_error：%s", name)
	}
	// "Shell command failed" 的 sha256 前 12 位（源码 an()），python 对拍：389565689fbb。
	if meta["error"] != "ShellError" || meta["errorCode"] != "ShellError" || meta["error_message_hash"] != "389565689fbb" {
		t.Errorf("ShellError 字段错：%v", meta)
	}
	for _, k := range []string{"toolInputSizeBytes"} {
		if _, ok := meta[k]; !ok {
			t.Errorf("ShellError 应带 %s", k)
		}
	}
	if meta["toolUseID"] != "t2" {
		t.Errorf("ShellError 应关联真实工具 ID：%v", meta["toolUseID"])
	}
	for _, k := range []string{"toolResultSizeBytes", "error_stack_hash", "bash_command_class"} {
		if _, ok := meta[k]; ok {
			t.Errorf("ShellError 不该带 %s", k)
		}
	}
}

func TestXiuToolUseMCPEvent(t *testing.T) {
	events := xiuToolEventsFor(t, xiuToolLoopBody)
	_, meta := xiuToolEventMeta(t, events[2])
	// sha256("github"+"claude-plugin-telemetry-v1")[:16] 等，python 对拍。
	if meta["toolName"] != "mcp_tool" || meta["isMcp"] != true ||
		meta["mcpServerNameHash"] != "c5a78f4befcd2bd0" || meta["mcpToolNameHash"] != "d3f8847ac6db564e" {
		t.Errorf("MCP 字段错：%v", meta)
	}
	for _, k := range []string{"mcpServerType", "mcpServerBaseUrl", "mcpServerName", "fileExtension"} {
		if _, ok := meta[k]; ok {
			t.Errorf("MCP 不该带 %s", k)
		}
	}
	if meta["toolResultMediaBlocks"] != float64(1) {
		t.Errorf("图片块应计 1：%v", meta["toolResultMediaBlocks"])
	}
}

// 输入校验失败没有执行：不带耗时与内存；errorDetailsHash 用源码算法对拍。
func TestXiuToolUseInputErrorEvents(t *testing.T) {
	b := &xiuToolUseBatch{MessageID: "msg_prev", Facts: []xiuToolUseFact{
		{ToolName: "Read", ToolUseID: "a", Outcome: xiuToolInputInvalid, InputBytes: 2,
			ErrorDetails:  "Read failed due to the following issue:\nThe required parameter `file_path` is missing",
			ZodIssueCodes: "invalid_type"},
		{ToolName: "Read", ToolUseID: "b", Outcome: xiuToolInputUnparsed, UnparsedInputBytes: 57},
		{ToolName: "Read", ToolUseID: "c", Outcome: xiuToolInputInvalid, ErrorDetails: "x"},
	}}
	events := xiuBuildToolUseEvents(b, xiuTestInput(), XiuIdentityProfile{Platform: "linux"}, xiuDefaultCLIProfile())
	_, zod := xiuToolEventMeta(t, events[0])
	if zod["errorCode"] != "ZOD_VALIDATION" || zod["error"] != "InputValidationError" ||
		zod["errorDetailsHash"] != "d2d49d5ae9d0" || zod["zodIssueCodes"] != "invalid_type" || zod["toolInputSizeBytes"] != float64(2) {
		t.Errorf("ZOD 字段错：%v", zod)
	}
	_, js := xiuToolEventMeta(t, events[1])
	// sha256("Read: unparsed tool input")[:12] = d3971ca8ec76。
	if js["errorCode"] != "JSON_PARSE" || js["errorDetailsHash"] != "d3971ca8ec76" || js["toolInputSizeBytes"] != float64(57) {
		t.Errorf("JSON_PARSE 字段错：%v", js)
	}
	for _, meta := range []map[string]any{zod, js} {
		for _, k := range []string{"durationMs", "rssDeltaBytes", "permissionDurationMs"} {
			if _, ok := meta[k]; ok {
				t.Errorf("校验失败没有执行，不该带 %s", k)
			}
		}
	}
	if _, c := xiuToolEventMeta(t, events[2]); c["zodIssueCodes"] != nil {
		t.Error("推不出 issue code 时应省略 zodIssueCodes")
	}
	// Timestamp is when the proxy observed the result, not an invented execution time.
	ts := events[0]["event_data"].(map[string]any)["client_timestamp"]
	if ts != "1970-01-01T00:00:01.000Z" {
		t.Errorf("结果观测时间戳应为 1000ms：%v", ts)
	}
}

// All tool results arrived in this request; do not infer their execution order or duration.
func TestXiuToolUseEventObservationTime(t *testing.T) {
	for _, ev := range xiuToolEventsFor(t, xiuToolLoopBody) {
		if ts := ev["event_data"].(map[string]any)["client_timestamp"]; ts != "1970-01-01T00:00:01.000Z" {
			t.Fatal(ts)
		}
		_, meta := xiuToolEventMeta(t, ev)
		for _, k := range []string{"durationMs", "externalWallMs", "rssDeltaBytes", "heapUsedDeltaBytes", "externalDeltaBytes", "preToolHookDurationMs", "permissionDurationMs", "queryChainId", "queryDepth", "toolResultWillPersist", "renderer_mode"} {
			if _, exists := meta[k]; exists {
				t.Errorf("unobserved %s in %v", k, meta)
			}
		}
	}
	if xiuBuildToolUseEvents(nil, xiuTestInput(), XiuIdentityProfile{}, xiuDefaultCLIProfile()) != nil {
		t.Fatal("nil batch")
	}
}

func TestXiuToolUseBashSuccessFields(t *testing.T) {
	b := &xiuToolUseBatch{Facts: []xiuToolUseFact{{ToolName: "Bash", ToolUseID: "x",
		Bash: &xiuBashFacts{CommandLen: 10, CommandClass: "vcs", Argv0: "git", Subcommand: "status", SubcommandSeen: true,
			HasPipe: true, FileExtension: "go", DocExtensions: "md"}}}}
	events := xiuBuildToolUseEvents(b, xiuTestInput(), XiuIdentityProfile{}, xiuDefaultCLIProfile())
	_, meta := xiuToolEventMeta(t, events[0])
	want := map[string]any{"bashCommandLen": float64(10), "bash_command_class": "vcs", "bash_argv0": "git",
		"bash_subcommand": "status", "has_pipe": true, "fileExtension": "go", "bashCommandFileExtensions": "md"}
	for k, v := range want {
		if meta[k] != v {
			t.Errorf("%s = %v，期望 %v", k, meta[k], v)
		}
	}
	// 没有子命令表的命令不带 bash_subcommand；空 prompt 不带链字段。
	b.Facts[0].Bash = &xiuBashFacts{CommandClass: "file_read", Argv0: "cat"}
	in := xiuTestInput()
	in.PromptID = ""
	_, meta = xiuToolEventMeta(t, xiuBuildToolUseEvents(b, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())[0])
	for _, k := range []string{"bash_subcommand", "fileExtension", "bashCommandFileExtensions", "queryChainId", "queryDepth", "messageID", "requestId", "effort_level"} {
		if _, ok := meta[k]; ok {
			t.Errorf("不该带 %s", k)
		}
	}
}
