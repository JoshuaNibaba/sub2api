package service

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func xiuGJSON(s string) gjson.Result { return gjson.Parse(s) }

// xiuToolUseFactUse 造一个 tool_use 块。
func xiuToolUseFactUse(name, input string) string {
	return `{"type":"tool_use","id":"u1","name":"` + name + `","input":` + input + `}`
}

// 一轮典型的工具回灌：Read 成功、Bash 非零退出、MCP 带图、Write 上轮没观测到、还有一个找不到配对的孤儿。
const xiuToolLoopBody = `{"output_config":{"effort":"medium"},"messages":[
	{"role":"user","content":[{"type":"tool_result","tool_use_id":"old","content":"更早一轮的结果，不该算"}]},
	{"role":"assistant","content":[
		{"type":"text","text":"看看"},
		{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/a/b.MD","limit":10}},
		{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"ls | wc -l"}},
		{"type":"tool_use","id":"t3","name":"mcp__github__create_issue","input":{"title":"x"}},
		{"type":"tool_use","id":"t4","name":"Write","input":{"file_path":"/a/c.go","content":"x"}}
	]},
	{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"t1","content":"     1\tab\n     2\tc"},
		{"type":"tool_result","tool_use_id":"t2","is_error":true,"content":"Exit code 1\nboom"},
		{"type":"tool_result","tool_use_id":"t3","content":[{"type":"text","text":"ok"},{"type":"image","source":{"type":"base64","data":"AA=="}}]},
		{"type":"tool_result","tool_use_id":"t4","content":"done"},
		{"type":"tool_result","tool_use_id":"nobody","content":"孤儿"},
		{"type":"text","text":"继续"}
	]}
]}`

func xiuToolLoopAnchor() xiuConvAnchor {
	return xiuConvAnchor{
		RequestID: "req_prev", MessageID: "msg_prev", EndedAtMs: 10_000,
		ToolUseIDs: []string{"t1", "t2", "t3"},
		ToolNames:  []string{"Read", "Bash", "mcp__github__create_issue"}, // 没有 Write：上轮不是我们看到它发起的
	}
}

func TestXiuToolUseCollectPairing(t *testing.T) {
	b := xiuCollectToolUses([]byte(xiuToolLoopBody), xiuToolLoopAnchor())
	if b == nil {
		t.Fatal("应配出工具事件")
	}
	if b.MessageID != "msg_prev" || b.RequestID != "req_prev" || b.Effort != "medium" {
		t.Errorf("批上下文错：%+v", b)
	}
	if len(b.Facts) != 3 {
		t.Fatalf("应只配出 t1/t2/t3（Write 未观测、孤儿无配对、旧轮不算），实际 %d：%+v", len(b.Facts), b.Facts)
	}

	read := b.Facts[0]
	if read.ToolName != "Read" || read.Outcome != xiuToolSucceeded || read.ToolUseID != "t1" {
		t.Errorf("Read 事实错：%+v", read)
	}
	if read.FileExtension != "md" || read.FilePathLen != 7 || !read.IsRead || !read.ReadHasLimit || read.ReadHasOffset {
		t.Errorf("Read 文件字段错：%+v", read)
	}
	// "     1\tab\n     2\tc"：长度 18；还原原文 "ab\nc" 长度 4。
	if read.ResultBytes != 18 || read.ReadFileChars != 4 {
		t.Errorf("Read 结果长度错：size=%d file=%d", read.ResultBytes, read.ReadFileChars)
	}
	if read.InputBytes != len(`{"file_path":"/a/b.MD","limit":10}`) {
		t.Errorf("toolInputSizeBytes 应为紧凑 JSON 长度，实际 %d", read.InputBytes)
	}

	if bash := b.Facts[1]; bash.ToolName != "Bash" || bash.Outcome != xiuToolShellError {
		t.Errorf("Bash 非零退出应识别为 ShellError：%+v", bash)
	}

	mcp := b.Facts[2]
	if mcp.MCPServer != "github" || mcp.MCPTool != "create_issue" || mcp.MediaBlocks != 1 || mcp.Outcome != xiuToolSucceeded {
		t.Errorf("MCP 事实错：%+v", mcp)
	}
	if mcp.FileExtension != "" || mcp.IsRead || mcp.Bash != nil {
		t.Errorf("MCP 不该带内置工具字段：%+v", mcp)
	}
	wantSize := xiuJSLen(`[{"type":"text","text":"ok"},{"type":"image","source":{"type":"base64","data":"AA=="}}]`)
	if mcp.ResultBytes != wantSize {
		t.Errorf("数组 content 应取 JSON 长度 %d，实际 %d", wantSize, mcp.ResultBytes)
	}
}

func TestXiuToolUseCollectSilentCases(t *testing.T) {
	anchor := xiuToolLoopAnchor()
	body := []byte(xiuToolLoopBody)
	if b := xiuCollectToolUses(body, xiuConvAnchor{}); b != nil {
		t.Error("没有上轮锚点不该发")
	}
	if b := xiuCollectToolUses(body, xiuConvAnchor{EndedAtMs: 1, ToolNames: nil}); b != nil {
		t.Error("上轮没发起工具不该发")
	}
	// 末条 user 不是工具结果（新输入）→ 即使更早的消息里有 tool_result 也不发。
	fresh := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"x"}]},
		{"role":"assistant","content":"好"},
		{"role":"user","content":"下一个问题"}
	]}`)
	if b := xiuCollectToolUses(fresh, anchor); b != nil {
		t.Errorf("只看末条 user：%+v", b)
	}
	// 只有一条 user（没有前序 assistant）→ 不发。
	if b := xiuCollectToolUses([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), anchor); b != nil {
		t.Error("首轮不该发")
	}
	// 配对只认最近的 assistant：更早 assistant 里的 tool_use 不算。
	stale := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]},
		{"role":"user","content":"嗯"},
		{"role":"assistant","content":"好"},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"x"}]}
	]}`)
	if b := xiuCollectToolUses(stale, anchor); b != nil {
		t.Errorf("跨轮配对不该成立：%+v", b)
	}
}

// 三类 tool_use_error 按源码写死的文本模板识别；其余 is_error 一律沉默。
func TestXiuToolUseErrorClassification(t *testing.T) {
	read := xiuToolUseFactUse("Read", `{"file_path":"/x"}`)
	bash := xiuToolUseFactUse("Bash", `{"command":"false"}`)
	cases := []struct {
		name    string
		use     string
		content string
		ok      bool
		outcome xiuToolOutcome
	}{
		{"zod", read, `"<tool_use_error>InputValidationError: Read failed due to the following issue:\nThe required parameter ` + "`file_path`" + ` is missing</tool_use_error>"`, true, xiuToolInputInvalid},
		{"json", read, `"<tool_use_error>InputValidationError: Read was called with input that could not be parsed as JSON.\nYou sent (first 10 of 57 bytes): {\"file_pa</tool_use_error>"`, true, xiuToolInputUnparsed},
		{"json 缺字节数就沉默", read, `"<tool_use_error>InputValidationError: Read was called with input that could not be parsed as JSON.</tool_use_error>"`, false, 0},
		{"shell", bash, `"Exit code 2\nerr"`, true, xiuToolShellError},
		{"shell 数组形态", bash, `[{"type":"text","text":"Exit code 1"}]`, true, xiuToolShellError},
		{"非 Bash 的 Exit code 不认", read, `"Exit code 1"`, false, 0},
		{"validateInput 拒绝沉默", read, `"<tool_use_error>File does not exist.</tool_use_error>"`, false, 0},
		{"权限拒绝沉默", bash, `"The user doesn't want to proceed with this tool use."`, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := `{"type":"tool_result","tool_use_id":"u","is_error":true,"content":` + tc.content + `}`
			f, ok := xiuToolUseFactOf(gjson.Get(tc.use, "name").String(), xiuGJSON(tc.use), xiuGJSON(result))
			if ok != tc.ok {
				t.Fatalf("ok=%v，期望 %v（%+v）", ok, tc.ok, f)
			}
			if ok && f.Outcome != tc.outcome {
				t.Errorf("outcome=%d，期望 %d", f.Outcome, tc.outcome)
			}
		})
	}
	// JSON_PARSE 的输入字节数取自错误文本，不是我们看到的 input。
	f, _ := xiuToolUseFactOf("Read", xiuGJSON(read), xiuGJSON(`{"is_error":true,"content":"<tool_use_error>InputValidationError: Read was called with input that could not be parsed as JSON.\nYou sent (first 10 of 57 bytes): x</tool_use_error>"}`))
	if f.UnparsedInputBytes != 57 {
		t.Errorf("JSON_PARSE 字节数应为 57，实际 %d", f.UnparsedInputBytes)
	}
}

// fl()：去重、排序、逗号连接；出现落到通用分支的句子就推不出。
func TestXiuToolUseZodIssueCodes(t *testing.T) {
	cases := map[string]string{
		"Read failed due to the following issue:\nThe required parameter `file_path` is missing":                                                                          "invalid_type",
		"Read failed due to the following issues:\nAn unexpected parameter `x` was provided\nThe parameter `limit` type is expected as `number` but provided as `string`": "invalid_type,unrecognized_keys",
		"Read failed due to the following issues:\nThe required parameter `a` is missing\nThe required parameter `b` is missing":                                          "invalid_type",
		"Read failed due to the following issue:\nThe parameter `x` is invalid":                                                                                           "",
		"steer 文本\n\nRead failed due to the following issue:\nAn unexpected parameter `x` was provided\n\n延迟 schema 附言":                                                   "unrecognized_keys",
		`[{"code":"custom"}]`: "", // JD 退回 zod 原文：没有表头
	}
	for in, want := range cases {
		if got := xiuZodIssueCodes(in); got != want {
			t.Errorf("zodIssueCodes(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestXiuToolUseSplitMCPName(t *testing.T) {
	cases := []struct {
		in, server, tool string
		ok               bool
	}{
		{"mcp__github__create_issue", "github", "create_issue", true},
		{"mcp__srv__a__b", "srv", "a__b", true}, // tool 部分可再含 __
		{"mcp__srv", "", "", false},
		{"mcp____x", "", "", false},
		{"mcp__srv__", "", "", false},
		{"Read", "", "", false},
	}
	for _, tc := range cases {
		s, tl, ok := xiuSplitMCPName(tc.in)
		if s != tc.server || tl != tc.tool || ok != tc.ok {
			t.Errorf("%s → %q %q %v", tc.in, s, tl, ok)
		}
	}
}

func TestXiuToolUseReadFileChars(t *testing.T) {
	cases := map[string]int{
		"     1\tab\n     2\tc":   4,
		"     1\tab\n     2\tc\n": 4, // 尾随换行不计
		"     1\t你好":              2,
		"":                        -1,
		"<system-reminder>空文件</system-reminder>": -1,
		"     1\tab\n额外提醒":                       -1,
	}
	for in, want := range cases {
		if got := xiuReadFileChars(in); got != want {
			t.Errorf("xiuReadFileChars(%q) = %d，期望 %d", in, got, want)
		}
	}
}

// Bash 成功时挂上命令解析结果；input.command 不是字符串就不带。
func TestXiuToolUseBashFacts(t *testing.T) {
	use := xiuToolUseFactUse("Bash", `{"command":"git status | cat"}`)
	f, ok := xiuToolUseFactOf("Bash", xiuGJSON(use), xiuGJSON(`{"content":"x"}`))
	if !ok || f.Bash == nil || f.Bash.Argv0 != "git" || !f.Bash.HasPipe {
		t.Errorf("Bash 成功应带解析结果：%+v", f.Bash)
	}
	use = xiuToolUseFactUse("Bash", `{"command":123}`)
	if f, _ := xiuToolUseFactOf("Bash", xiuGJSON(use), xiuGJSON(`{"content":"x"}`)); f.Bash != nil {
		t.Error("command 非字符串不该解析")
	}
	// tool_result 没有 content：长度 0，不炸。
	if f, ok := xiuToolUseFactOf("Glob", xiuGJSON(xiuToolUseFactUse("Glob", `{}`)), xiuGJSON(`{}`)); !ok || f.ResultBytes != 0 {
		t.Errorf("缺 content 应为 0：%+v", f)
	}
	if !strings.Contains(use, `"name":"Bash"`) {
		t.Fatal("测试夹具自检")
	}
}
