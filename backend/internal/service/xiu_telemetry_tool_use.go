package service

// 为什么：真 CC 每执行完一个工具就发一条 tengu_tool_use_success / tengu_tool_use_error
// （chunk-hqtnbrjd.js:107693 / 106852 / 106921 / 108056）。工具跑在下游客户端，我们看不见执行过程；
// 但下一轮请求里的 tool_result 就是「它跑完了、结果如何」的铁证。推理侧有 tool_use → tool_result、
// 遥测侧却一条工具事件都没有，对账一比就穿。
//
// 配对：只看最后一条 user 消息里的 tool_result，且必须能在它之前最近的 assistant 消息里找到同 id 的
// tool_use、工具名也在上轮我方观测到的响应里（anchor.ToolNames）—— 上轮不是这个号答的，
// 这个号就不该冒出它的工具事件。
//
// is_error 的结果按 tool_result 文本认出是源码哪个构造点产生的（文本模板都是源码写死的）：
//   <tool_use_error>InputValidationError: …could not be parsed as JSON… → JSON_PARSE
//   <tool_use_error>InputValidationError: …                           → ZOD_VALIDATION
//   Bash 且以 "Exit code " 开头                                        → tool.call 抛 ShellError
// 其余（validateInput 拒绝、权限拒绝、用户中断、MCP 调用失败…）字段里有我们算不出的
// errorCode / 堆栈哈希，或者真 CC 根本不发 tool_use_error —— 一律沉默。
//
// 事件构造见 xiu_telemetry_tool_events.go；Bash 命令解析见 xiu_telemetry_bash.go。

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// xiuToolOutcome 是一次工具调用在源码里落到的构造点。
type xiuToolOutcome int

const (
	xiuToolSucceeded     xiuToolOutcome = iota // tengu_tool_use_success
	xiuToolShellError                          // tengu_tool_use_error，tool.call 抛 ShellError
	xiuToolInputInvalid                        // tengu_tool_use_error，ZOD_VALIDATION
	xiuToolInputUnparsed                       // tengu_tool_use_error，JSON_PARSE
)

// xiuToolUseFact 是一对「上轮 tool_use ↔ 本轮 tool_result」能推出的全部事实。
type xiuToolUseFact struct {
	ToolName         string // tool_use.name（线上名）
	ToolUseID        string // 精确配对，并用于已核实的成功和执行错误事件关联
	Outcome          xiuToolOutcome
	ClientDurationMs *int64 // optional client execution measurement, uniquely matched by name

	MCPServer string // 非空 = MCP 工具（mcp__<server>__<tool>）
	MCPTool   string

	InputBytes    int // toolInputSizeBytes：JSON.stringify(input).length
	ResultBytes   int // toolResultSizeBytes：tool_result.content 的长度（字符串）或 JSON 长度（数组）
	MediaBlocks   int // toolResultMediaBlocks
	FileExtension string
	FilePathLen   int
	IsRead        bool
	ReadHasLimit  bool
	ReadHasOffset bool
	ReadFileChars int // sidecarFileContentBytes；-1 = 推不出就不带
	Bash          *xiuBashFacts

	ErrorDetails       string // ZOD：InputValidationError: 之后的原文 → errorDetailsHash
	ZodIssueCodes      string // ZOD：从原文反推的 issue code，推不出为空
	UnparsedInputBytes int    // JSON_PARSE：错误文本里报的原始输入字节数
}

// xiuToolUseBatch 是本轮要补发的全部工具事件共用的上下文。
type xiuToolUseBatch struct {
	Timing    *xiuToolTimingEstimate // simulation only; nil means no usable observation window
	Facts     []xiuToolUseFact
	MessageID string // 发起这些 tool_use 的上轮 assistant message.id → messageID
	RequestID string // 上轮响应的 x-request-id → requestId
	Effort    string // 本轮 output_config.effort → effort_level
}

// xiuFilePathTools 是源码里取 file_path 算 fileExtension / filePathLen 的工具（Qe/dt/qt/Ji）。
var xiuFilePathTools = map[string]string{
	"Read":         "file_path",
	"Edit":         "file_path",
	"Write":        "file_path",
	"NotebookEdit": "notebook_path",
}

const (
	xiuInputErrorOpen  = "<tool_use_error>InputValidationError: "
	xiuInputErrorClose = "</tool_use_error>"
	xiuJSONParseMarker = " was called with input that could not be parsed as JSON."
)

var (
	xiuUnparsedBytesPattern = regexp.MustCompile(`\(first \d+ of (\d+) bytes\)`)
	xiuZodHeaderPattern     = regexp.MustCompile(`failed due to the following issues?:$`)
	xiuReadLinePattern      = regexp.MustCompile(`^\s*\d+\t`)
)

// xiuCollectToolUses 从（已做完工具名规范化的）请求体里配出本轮该补发的工具事件。
// 拿不到精确的上轮 ID/工具名锚点时返回 nil，避免为编辑过的历史误报工具事件。
func xiuCollectToolUses(body []byte, anchor xiuConvAnchor) *xiuToolUseBatch {
	if anchor.EndedAtMs <= 0 || len(anchor.ToolNames) == 0 || len(anchor.ToolUseIDs) != len(anchor.ToolNames) {
		return nil
	}
	msgs := gjson.GetBytes(body, "messages").Array()
	userIdx := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Get("role").String() == "user" {
			userIdx = i
			break
		}
	}
	if userIdx <= 0 {
		return nil
	}
	toolUses := map[string]gjson.Result{}
	for i := userIdx - 1; i >= 0; i-- {
		if msgs[i].Get("role").String() != "assistant" {
			continue
		}
		msgs[i].Get("content").ForEach(func(_, blk gjson.Result) bool {
			if blk.Get("type").String() == "tool_use" {
				toolUses[blk.Get("id").String()] = blk
			}
			return true
		})
		break
	}
	observed := make(map[string]string, len(anchor.ToolUseIDs))
	for i, id := range anchor.ToolUseIDs {
		if id == "" || observed[id] != "" {
			return nil
		}
		observed[id] = anchor.ToolNames[i]
	}

	var facts []xiuToolUseFact
	msgs[userIdx].Get("content").ForEach(func(_, blk gjson.Result) bool {
		if blk.Get("type").String() != "tool_result" {
			return true
		}
		use, ok := toolUses[blk.Get("tool_use_id").String()]
		if !ok {
			return true
		}
		name := use.Get("name").String()
		if name == "" || observed[blk.Get("tool_use_id").String()] != name {
			return true
		}
		// 真 CC 只有内置工具与 mcp__ 工具，遥测里从不出现别的名字；下游自定义工具（canonical
		// 映射不到的）上报出去就是「这台 CC 有个不存在的工具」，宁可这一条不发。
		if _, builtin := xiuCanonicalCCTools[name]; !builtin {
			if _, _, isMCP := xiuSplitMCPName(name); !isMCP {
				return true
			}
		}
		if fact, ok := xiuToolUseFactOf(name, use, blk); ok {
			facts = append(facts, fact)
		}
		return true
	})
	if len(facts) == 0 {
		return nil
	}
	return &xiuToolUseBatch{
		Facts:     facts,
		MessageID: anchor.MessageID,
		RequestID: anchor.RequestID,
		Effort:    gjson.GetBytes(body, "output_config.effort").String(),
	}
}

// xiuToolUseFactOf 推出一对 tool_use / tool_result 的事实；ok=false 表示该沉默。
func xiuToolUseFactOf(name string, use, result gjson.Result) (xiuToolUseFact, bool) {
	input, content := use.Get("input"), result.Get("content")
	f := xiuToolUseFact{ToolName: name, ToolUseID: use.Get("id").String(), ReadFileChars: -1}
	if server, tool, ok := xiuSplitMCPName(name); ok {
		f.MCPServer, f.MCPTool = server, tool
	}
	var compact bytes.Buffer
	if json.Compact(&compact, []byte(input.Raw)) == nil {
		f.InputBytes = xiuJSLen(compact.String())
	}
	text := extractTextFromContentRaw(content)

	if result.Get("is_error").Bool() {
		switch {
		case strings.HasPrefix(text, xiuInputErrorOpen) && strings.HasSuffix(text, xiuInputErrorClose):
			details := strings.TrimSuffix(strings.TrimPrefix(text, xiuInputErrorOpen), xiuInputErrorClose)
			if strings.HasPrefix(details, name+xiuJSONParseMarker) {
				m := xiuUnparsedBytesPattern.FindStringSubmatch(details)
				if m == nil {
					return f, false
				}
				f.Outcome = xiuToolInputUnparsed
				f.UnparsedInputBytes, _ = strconv.Atoi(m[1])
				return f, true
			}
			f.Outcome, f.ErrorDetails, f.ZodIssueCodes = xiuToolInputInvalid, details, xiuZodIssueCodes(details)
			return f, true
		case name == "Bash" && strings.HasPrefix(text, "Exit code "):
			f.Outcome = xiuToolShellError
			return f, true
		}
		return f, false
	}

	// 源码 Kr：content 是字符串取长度，否则取 JSON.stringify 长度。
	if content.Type == gjson.String {
		f.ResultBytes = xiuJSLen(content.String())
	} else if content.Exists() {
		var raw bytes.Buffer
		if json.Compact(&raw, []byte(content.Raw)) == nil {
			f.ResultBytes = xiuJSLen(raw.String())
		}
		content.ForEach(func(_, blk gjson.Result) bool {
			if t := blk.Get("type").String(); t == "image" || t == "document" {
				f.MediaBlocks++
			}
			return true
		})
	}
	if f.MCPServer != "" {
		return f, true // MCP 工具没有下面这些内置工具专属字段
	}
	if key, ok := xiuFilePathTools[name]; ok {
		if path := input.Get(key).String(); path != "" {
			f.FilePathLen = xiuJSLen(path)
			f.FileExtension = xiuFileExtensionTag(path)
		}
	}
	switch name {
	case "Read":
		f.IsRead = true
		f.ReadHasLimit = input.Get("limit").Exists()
		f.ReadHasOffset = input.Get("offset").Exists()
		f.ReadFileChars = xiuReadFileChars(text)
	case "Bash":
		if cmd := input.Get("command"); cmd.Type == gjson.String {
			facts := xiuBashFactsOf(cmd.String())
			f.Bash = &facts
		}
	}
	return f, true
}

// xiuSplitMCPName 即源码 Cle()：mcp__<server>__<tool>，tool 部分可再含 __。
func xiuSplitMCPName(name string) (server, tool string, ok bool) {
	if !strings.HasPrefix(name, "mcp__") {
		return "", "", false
	}
	parts := strings.Split(name, "__")
	if len(parts) < 3 || parts[1] == "" {
		return "", "", false
	}
	tool = strings.Join(parts[2:], "__")
	if tool == "" {
		return "", "", false
	}
	return parts[1], tool, true
}

// xiuZodIssueCodes 从源码 JD() 拼出的错误文本反推 zod issue code（源码 fl()：去重、排序、逗号连接）。
// 只认 JD 里三种固定句式；出现「is invalid」等落到通用分支的句子就推不出具体 code，返回空（省略字段）。
func xiuZodIssueCodes(details string) string {
	lines := strings.Split(details, "\n")
	start := -1
	for i, line := range lines {
		if xiuZodHeaderPattern.MatchString(line) {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return ""
	}
	seen := map[string]bool{}
	for _, line := range lines[start:] {
		if line == "" {
			break // 后面是 steer / 延迟 schema 附言，不属于 issue 列表
		}
		switch {
		case strings.HasPrefix(line, "The required parameter `") && strings.HasSuffix(line, "` is missing"):
			seen["invalid_type"] = true
		case strings.HasPrefix(line, "An unexpected parameter `"):
			seen["unrecognized_keys"] = true
		case strings.HasPrefix(line, "The parameter `") && strings.Contains(line, "` type is expected as `"):
			seen["invalid_type"] = true
		default:
			return ""
		}
	}
	if len(seen) == 0 {
		return ""
	}
	codes := make([]string, 0, len(seen))
	for _, code := range []string{"invalid_type", "unrecognized_keys"} { // 已按字典序
		if seen[code] {
			codes = append(codes, code)
		}
	}
	return strings.Join(codes, ",")
}

// xiuReadFileChars 从 Read 的 cat -n 式输出还原文件内容长度（源码 sidecarFileContentBytes = file.content.length）：
// 每行去掉「行号\t」前缀，行间补回换行。有任何一行不是这个形状（空文件提示、截断说明、附加提醒）就放弃。
func xiuReadFileChars(text string) int {
	if text == "" {
		return -1
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	total := 0
	for i, line := range lines {
		loc := xiuReadLinePattern.FindStringIndex(line)
		if loc == nil {
			return -1
		}
		total += xiuJSLen(line[loc[1]:])
		if i > 0 {
			total++
		}
	}
	return total
}

// Telemetry recognition only; no tool-name or schema rewriting.
var xiuCanonicalCCTools = map[string]struct{}{
	"Agent": {}, "Artifact": {}, "AskUserQuestion": {}, "Bash": {}, "Edit": {},
	"ListAgents": {}, "Read": {}, "ReportFindings": {}, "ScheduleWakeup": {},
	"SendFeedback": {}, "Skill": {}, "ToolSearch": {}, "Workflow": {},
	"DeferredToolPlaceholder": {}, "Write": {},
}
