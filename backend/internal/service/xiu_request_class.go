package service

// 为什么：真 CC 按 request-class 发不同的 anthropic-beta 子集、不同的 x-claude-code-request-class
// 头。sub2api 现在对所有 mimic 请求发同一套固定 beta，恒发条件 beta、漏发十余个，是整批可识别点。
//
// 路由和出站共用显式 class 优先的解析规则。没有有效显式 class 时才按正文推断，
// 不从正文臆造 subagent/workflow/side_reply。

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type xiuRequestClass int

const (
	xiuClassMain     xiuRequestClass = iota // 主线对话（含续轮、compaction）
	xiuClassAuxTitle                        // 生成标题等结构化输出的 auxiliary
	xiuClassAuxProbe                        // 额度探针（max_tokens=1）
	xiuClassAuxOther
	xiuClassAuxFork // 提示建议等从主线 transcript 分叉的 auxiliary
	xiuClassSubagent
	xiuClassWorkflow
	xiuClassCompaction
	xiuClassSideReply
)

// Cache classification before body normalization so headers, beta and telemetry agree.
const xiuRequestClassKey = "xiu_request_class"

// xiuRequestClassFor 取本请求的 class：ctx 里有就用，没有（count_tokens 等独立入口）就现算。
func xiuRequestClassFor(c *gin.Context, body []byte, modelID string) xiuRequestClass {
	if c != nil {
		if v, ok := c.Get(xiuRequestClassKey); ok {
			if class, ok := v.(xiuRequestClass); ok {
				return class
			}
		}
	}
	return xiuResolveRequestClass(xiuExplicitRequestClass(c), body, modelID)
}

// xiuStoreRequestClass 在 buildUpstreamRequest 进门时归类一次并存进 ctx。
func xiuStoreRequestClass(c *gin.Context, body []byte, modelID string) xiuRequestClass {
	class := xiuResolveRequestClass(xiuExplicitRequestClass(c), body, modelID)
	if c != nil {
		c.Set(xiuRequestClassKey, class)
	}
	return class
}

func xiuExplicitRequestClass(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	return getHeaderRaw(c.Request.Header, "x-claude-code-request-class")
}

// Use the same precedence before routing and before request normalization.
// Auxiliary subtypes still come from the body, but cannot override an explicit
// main/subagent/workflow/compaction/side_reply classification.
func xiuResolveRequestClass(explicit string, body []byte, modelID string) xiuRequestClass {
	class := xiuClassifyRequest(body, modelID)
	switch explicit {
	case "main":
		return xiuClassMain
	case "auxiliary":
		if class == xiuClassMain {
			return xiuClassAuxOther
		}
	case "subagent":
		return xiuClassSubagent
	case "workflow":
		return xiuClassWorkflow
	case "compaction":
		return xiuClassCompaction
	case "side_reply":
		return xiuClassSideReply
	}
	return class
}

// xiuRequestClass 仅看 body 归类。判定只用不会被 sanitizeAnthropicBodyForBetaTokens 删掉的字段，
// 保证 header 的 class 与实际发出的 beta 一致。
func xiuClassifyRequest(body []byte, modelID string) xiuRequestClass {
	// 探针：max_tokens==1（真 CC 的额度探针，内容 "quota"、无 system）。
	if gjson.GetBytes(body, "max_tokens").Int() == 1 {
		return xiuClassAuxProbe
	}

	// 标题类 auxiliary：无 tools + 结构化输出(json_schema) + haiku 模型。
	tools := gjson.GetBytes(body, "tools")
	noTools := tools.Get("#").Int() == 0 // 只数个数，不把大 schema 解析成切片
	jsonSchema := gjson.GetBytes(body, "output_config.format.type").String() == "json_schema"
	if noTools && jsonSchema && xiuIsHaikuModel(modelID) {
		return xiuClassAuxTitle
	}

	// 提示建议：真 CC 从主线分叉，末条 user 是写死的 SUGGESTION MODE 指令（抓包 flow_0024）。
	if xiuBodyLastUserHasMarker(body, xiuSuggestionModeMarker) {
		return xiuClassAuxFork
	}

	return xiuClassMain
}

// xiuSuggestionModeMarker 是提示建议请求末条 user 消息的固定前缀（抓包 flow_0024）。
const xiuSuggestionModeMarker = "[SUGGESTION MODE:"

// xiuBodyLastUserHasMarker 判断最后一条 user 消息的文本是否含 marker。倒序扫，命中第一条 user 即停。
func xiuBodyLastUserHasMarker(body []byte, marker string) bool {
	arr := gjson.GetBytes(body, "messages").Array()
	for i := len(arr) - 1; i >= 0; i-- {
		if arr[i].Get("role").String() != "user" {
			continue
		}
		content := arr[i].Get("content")
		if content.Type == gjson.String {
			return strings.Contains(content.String(), marker)
		}
		hit := false
		content.ForEach(func(_, blk gjson.Result) bool {
			if strings.Contains(blk.Get("text").String(), marker) {
				hit = true
				return false
			}
			return true
		})
		return hit
	}
	return false
}

// xiuRequestClassWire 返回 x-claude-code-request-class 头的值。
// Preserve explicit supported CC classes; title/probe/fork are auxiliary.
func xiuRequestClassWire(c xiuRequestClass) string {
	switch c {
	case xiuClassMain:
		return "main"
	case xiuClassSubagent:
		return "subagent"
	case xiuClassWorkflow:
		return "workflow"
	case xiuClassCompaction:
		return "compaction"
	case xiuClassSideReply:
		return "side_reply"
	}
	return "auxiliary"
}

func xiuIsHaikuModel(modelID string) bool {
	return strings.Contains(strings.ToLower(modelID), "haiku")
}
