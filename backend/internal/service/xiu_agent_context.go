package service

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// These CC context fields describe requests, never upstream authentication.
// Copy only values actually supplied by the client, including the mimic path
// whose generic header pass-through is intentionally disabled.
var xiuClientContextHeaders = []string{
	"x-claude-code-agent-id", "x-claude-code-parent-agent-id", "x-claude-code-agent-type",
	"x-claude-remote-container-id", "x-claude-remote-session-id", "x-claude-remote-session-origin",
	"traceparent", "tracestate",
}

func xiuContextValue(value string) string {
	if len(value) == 0 || len(value) > 256 {
		return ""
	}
	for _, ch := range value {
		if ch <= ' ' || ch >= 127 {
			return ""
		}
	}
	return value
}

func xiuCopyClientContextHeaders(c *gin.Context, req *http.Request) {
	if c == nil || c.Request == nil || req == nil {
		return
	}
	for _, name := range xiuClientContextHeaders {
		value := getHeaderRaw(c.Request.Header, name)
		// W3C tracestate permits internal spaces and up to 512 bytes.
		if name == "tracestate" {
			if len(value) > 512 || strings.ContainsAny(value, "\r\n") {
				value = ""
			}
		} else {
			value = xiuContextValue(value)
		}
		deleteHeaderAllForms(req.Header, name)
		if value != "" {
			xiuSetHeaderWire(req.Header, name, value)
		}
	}
	xiuCopyRequestStatusHeaders(c, req)
}

type xiuAgentContext struct {
	ID, ParentID, Type, ParentSessionID string
}

func xiuAgentFromRequest(req *http.Request, body []byte, class xiuRequestClass) xiuAgentContext {
	if req == nil {
		return xiuAgentContext{}
	}
	agent := xiuAgentContext{
		ID:       xiuContextValue(getHeaderRaw(req.Header, "x-claude-code-agent-id")),
		ParentID: xiuContextValue(getHeaderRaw(req.Header, "x-claude-code-parent-agent-id")),
	}
	if parent := gjson.Get(gjson.GetBytes(body, "metadata.user_id").String(), "parent_session_id"); parent.Type == gjson.String {
		agent.ParentSessionID = xiuContextValue(parent.String())
	}
	if agent.ID != "" && (class == xiuClassSubagent || class == xiuClassWorkflow) {
		agent.Type = "subagent"
		if getHeaderRaw(req.Header, "x-claude-code-agent-type") == "teammate" {
			agent.Type = "teammate"
		}
	}
	return agent
}

func xiuClassHasToolChain(class xiuRequestClass) bool {
	return class == xiuClassMain || class == xiuClassSubagent || class == xiuClassWorkflow
}

// Keep the existing main-state namespace; child agents have their own anchors,
// even when their session, prompt ID and upstream account are all shared.
func xiuToolStateHash(c *gin.Context, sticky string, class xiuRequestClass) string {
	base := xiuSelectedStateHash(c, sticky)
	if base == "" {
		return ""
	}
	agentID := ""
	if c != nil && c.Request != nil {
		agentID = xiuContextValue(getHeaderRaw(c.Request.Header, "x-claude-code-agent-id"))
	}
	if agentID != "" {
		return generateUUIDFromSeed("xiu-tool-agent-v1|" + base + "|" + agentID)
	}
	if class != xiuClassMain {
		return generateUUIDFromSeed("xiu-tool-class-v1|" + base + "|" + xiuRequestClassWire(class))
	}
	return base
}
