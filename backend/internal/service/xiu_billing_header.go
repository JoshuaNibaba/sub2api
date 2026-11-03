package service

// 为什么：真 CC 直连 api.anthropic.com 时 billing 块除 cc_version/cc_entrypoint 外还带一组「首方字段」；
// base_url 指向中转站时这组字段一个都不发。要「像直连 CC」就得由我方合成。
//
// 2.1.301 抓包（flow_0018/0019/0022/0023/0024）确认的形状：
//   - 顺序：cch; [cc_prev_req;] [cc_prompt_id; cc_turn_origin; cc_prompt_index; cc_turn_index;]
//   - cch：5 位 hex，每请求都变（Bun.hash 的 cache-hash）。算不出就整组不发 —— 全有或全无，
//     只发部分是真 CC 从不产生的组合。算法见 xiuComputeCCH。
//   - cc_prev_req：仅在精确工具父 ID 可匹配时带上父响应 request-id；不猜测纯文本分支。
//   - prompt 四件套只在 main 上发：cc_prompt_id 每个用户输入一个、工具循环内不变，且与
//     x-claude-code-prompt-id 头同值；cc_prompt_index / cc_turn_index 从 1 起，抓包里两者恒等。
//
// 挂载点：xiu_selected_billing.go（只保存父请求引用）；本文件只放纯函数。

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// xiuFirstPartyBilling 是一次请求要追加的首方字段。CCH 为空 = 整组不发。
type xiuFirstPartyBilling struct {
	CCH           string
	Class         xiuRequestClass
	PrevRequestID string
	PromptID      string
	PromptIndex   int
}

// xiuCCHSupported 报告该 CLI 版本的 cch 能不能算出来。
// 算不出来就整组首方字段都不发 —— 只发一半是真 CC 从不产生的组合。算法见 xiu_cch.go。
func xiuCCHSupported(version string) bool {
	_, ok := xiuCCHRuleFor(version)
	return ok
}

// xiuDerivePromptID 由 (session, 用户输入序号, 输入文本) 确定性派生 uuid v4 形态串：
// 同一 prompt 的工具循环续发结果不变，新 prompt 必换新值；无需跨请求存状态。
func xiuDerivePromptID(sessionID, promptText string, promptIndex int) string {
	return generateUUIDFromSeed("xiu-prompt-id|" + sessionID + "|" + strconv.Itoa(promptIndex) + "|" + promptText)
}

// xiuLastUserPrompt 返回最后一个「用户输入」的文本与它的序号（从 1 起）。
// 用户输入 = 带非 tool_result 块的 user 消息；纯 tool_result 的 user 消息属于同一 prompt 的工具循环
// （抓包 flow_0022/0023 的 cc_prompt_id 相同、cc_prompt_index 也相同）。
// 文本取该消息最后一个 text 块：前面的块通常是 system-reminder 注入，不是用户真正打的字。
func xiuLastUserPrompt(body []byte) (text string, index int) {
	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		if msg.Get("role").String() != "user" {
			return true
		}
		content := msg.Get("content")
		if content.Type == gjson.String {
			index++
			text = content.String()
			return true
		}
		isPrompt, last := false, ""
		content.ForEach(func(_, blk gjson.Result) bool {
			if blk.Get("type").String() == "tool_result" {
				return true
			}
			isPrompt = true
			if blk.Get("type").String() == "text" {
				last = blk.Get("text").String()
			}
			return true
		})
		if isPrompt {
			index++
			text = last
		}
		return true
	})
	return text, index
}

// xiuAugmentBillingInSystem 找到 system 里的 billing 文本块并追加首方字段（纯函数）。
// 这里写入的是 cch=00000 **占位**：真值要对最终字节算（见 xiuSignCCH），而 body 在本钩子之后
// 还会被能力净化等步骤改写。CCH 为空时原样返回。
func xiuAugmentBillingInSystem(body []byte, in xiuFirstPartyBilling) []byte {
	if in.CCH == "" {
		return body
	}
	sys := gjson.GetBytes(body, "system")
	if !sys.IsArray() {
		return body
	}
	for i, blk := range sys.Array() {
		text := blk.Get("text").String()
		if !strings.HasPrefix(text, claudeCodeBillingHeaderPrefix+":") {
			continue
		}
		augmented := xiuAppendFirstPartyBilling(text, in)
		if augmented == text {
			return body
		}
		if next, ok := setJSONValueBytes(body, fmt.Sprintf("system.%d.text", i), augmented); ok {
			return next
		}
		return body
	}
	return body
}

// xiuAppendFirstPartyBilling 在 base billing 文本（…cc_entrypoint=cli;）后按抓包顺序追加首方字段。纯函数。
func xiuAppendFirstPartyBilling(text string, in xiuFirstPartyBilling) string {
	// 幂等：重试路径会重进本函数。
	if in.CCH == "" || strings.Contains(text, " cch=") {
		return text
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, " cch=%s;", in.CCH)
	if in.PrevRequestID != "" && !strings.Contains(text, " cc_prev_req=") {
		fmt.Fprintf(&b, " cc_prev_req=%s;", in.PrevRequestID)
	}
	if in.Class == xiuClassMain && in.PromptID != "" && !strings.Contains(text, " cc_prompt_id=") {
		fmt.Fprintf(&b, " cc_prompt_id=%s; cc_turn_origin=human; cc_prompt_index=%d; cc_turn_index=%d;",
			in.PromptID, in.PromptIndex, in.PromptIndex)
	}
	return b.String()
}
